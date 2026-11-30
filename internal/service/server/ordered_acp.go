// Package server serves the Provider Bridge inbound wire protocols.
//
// This file is story 4C: the ACP member executor. A managed ACP offer is not an
// HTTP endpoint — it is a stateful agent turn executed by an isolated runner and
// reached over the private, mutually authenticated runner RPC. Keeping that
// difference in one place means the coordinator, the staging boundary and every
// existing wire adapter stay protocol-agnostic:
//
//   - Eligibility is decided before dispatch. A pinned ACP profile runs a single
//     user text turn, so tools, conversation history, system/developer roles,
//     sampling, stop sequences, reasoning controls, token caps, structured output
//     and stored-response semantics are all refused with the field name. Anything
//     not verified end to end fails closed instead of degrading silently.
//   - One turn per attempt, no nested retry. Runner updates become Core events,
//     so Responses and Chat Completions render through the same client adapters
//     and the same commit boundary the HTTP members use, in streaming and
//     collected mode.
//   - The prompt dispatch boundary closes the replay window. A failure to start
//     a turn (unknown profile, rejected credential, missing model option, runner
//     unavailable) is replay-safe and fails over to the next member. Once the
//     runner acknowledges the turn the prompt has been dispatched, so the attempt
//     is marked non-replayable and a later failure is terminal.
//   - Cancellation sends turn/cancel exactly once, drains to the runner's
//     terminal within a bounded grace, then closes the connection and reaps the
//     isolated process group (the runner owns the process).
//
// Anthropic Messages is deliberately ineligible: the approved release branch
// (story 1C) could not verify per-turn max_tokens enforcement on a shipping
// artifact, and Messages requires a positive max_tokens on every valid request.
// A Messages request served only by ACP members fails with a native 400 naming
// max_tokens; a mixed wrapper serves it through an eligible HTTP member without
// starting an agent turn.
package server

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"providerbridge/internal/acprunner"
	"providerbridge/internal/config"
	"providerbridge/internal/format"
	"providerbridge/internal/protocol/openai"
	"providerbridge/internal/service/provider"
	"providerbridge/internal/service/runtime"
)

// ============================================================================
// Tunables
// ============================================================================

const (
	// acpCancelDrainBound bounds how long the bridge waits for the runner's
	// terminal after turn/cancel. The runner itself bounds the agent grace and
	// the process reap; this is the gateway-side ceiling so a wedged runner
	// cannot hold the request open.
	acpCancelDrainBound = 45 * time.Second
	// acpTurnIDBytes is the entropy of an opaque turn identifier.
	acpTurnIDBytes = 16
)

// errACPRunnerProof reports that the runner presented a different credential
// store or TLS trust anchor than the one pinned at enrollment. Serving a turn
// there would inject a secret into a process the graph never verified.
var errACPRunnerProof = errors.New("acp runner does not match the recorded credential store and TLS trust anchor")

// ============================================================================
// Runner RPC seam
// ============================================================================

// acpTurnStream is the ordered update stream of one runner turn.
type acpTurnStream interface {
	Start() acprunner.TurnStart
	Events() <-chan acprunner.TurnEvent
	Cancel(ctx context.Context) (acprunner.CancelResult, error)
}

// acpTurnClient is the runner connection a turn needs. The management API owns
// enrollment and rotation; this is the turn half only.
type acpTurnClient interface {
	StartTurn(ctx context.Context, req acprunner.TurnRequest) (acpTurnStream, error)
	Close() error
}

// acpRunnerConnection adapts *acprunner.Client to the turn client interface.
type acpRunnerConnection struct{ client *acprunner.Client }

// StartTurn starts one turn on the runner.
func (c acpRunnerConnection) StartTurn(ctx context.Context, req acprunner.TurnRequest) (acpTurnStream, error) {
	stream, err := c.client.StartTurn(ctx, req)
	if err != nil {
		return nil, err
	}
	return stream, nil
}

// Close closes the RPC connection. The runner cancels every turn the connection
// owns, so closing is part of cancellation, never a way to acknowledge success.
func (c acpRunnerConnection) Close() error { return c.client.Close() }

// defaultACPTurnDial dials the runner bound to a provider's durable ACP
// reference and verifies the pinned credential store and TLS trust anchor.
func defaultACPTurnDial(ctx context.Context, acp config.ACPProviderConfig) (acpTurnClient, error) {
	if strings.TrimSpace(acp.RunnerID) == "" {
		return nil, errors.New("acp: an expected runner identity is required")
	}
	tlsCfg, err := acpTurnTLSConfig(acp)
	if err != nil {
		return nil, err
	}
	client, err := acprunner.Dial(ctx, acprunner.DialConfig{
		Address:  acp.Address,
		TLS:      tlsCfg,
		BridgeID: acp.BridgeID,
		RunnerID: acp.RunnerID,
		Logger:   slog.Default(),
	})
	if err != nil {
		return nil, err
	}
	if acp.StoreID != "" {
		handshake := client.Handshake()
		if handshake.CredentialStoreID != acp.StoreID || client.TrustAnchorPEM() != acp.TrustAnchor {
			_ = client.Close()
			return nil, errACPRunnerProof
		}
	}
	return acpRunnerConnection{client: client}, nil
}

// acpTurnTLSConfig builds the client TLS configuration from the durable
// reference: pinned trust anchor (or CA file), optional bridge client
// certificate, and the runner's identity as the server name.
func acpTurnTLSConfig(acp config.ACPProviderConfig) (*tls.Config, error) {
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if acp.ServerName != "" {
		tlsCfg.ServerName = acp.ServerName
	}
	roots := []byte(acp.TrustAnchor)
	if len(roots) == 0 && acp.CAFile != "" {
		pem, err := os.ReadFile(acp.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read acp ca_file: %w", err)
		}
		roots = pem
	}
	if len(roots) != 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(roots) {
			return nil, errors.New("acp trust configuration contains no certificates")
		}
		tlsCfg.RootCAs = pool
	}
	if acp.CertFile != "" || acp.KeyFile != "" {
		if acp.CertFile == "" || acp.KeyFile == "" {
			return nil, errors.New("acp cert_file and key_file must be set together")
		}
		cert, err := tls.LoadX509KeyPair(acp.CertFile, acp.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("load acp client certificate: %w", err)
		}
		tlsCfg.Certificates = []tls.Certificate{cert}
	}
	return tlsCfg, nil
}

// ============================================================================
// Member executor
// ============================================================================

// acpMemberExecutor runs managed ACP offers as agent turns. It implements the
// coordinator's member seam, so an ACP member is eligible exactly where the
// executor declares a wire contract.
type acpMemberExecutor struct{ srv *Server }

// newACPMemberExecutor builds the executor for one server.
func newACPMemberExecutor(s *Server) *acpMemberExecutor { return &acpMemberExecutor{srv: s} }

// Supports reports the upstream protocol this executor owns.
func (e *acpMemberExecutor) Supports(protocol string) bool {
	return protocol == config.ProtocolACP
}

// PinMemberRuntime pins the provider's durable runner/profile/credential
// reference for one request. Everything after this point — eligibility,
// execution and health scopes — reads the pinned copy, never the live graph.
//
// A reference without a profile, a bound credential generation or a runner
// identity yields a zero runtime: the member stays planned so the attempt fails
// closed with the credential/internal classification at execution, which keeps
// the aggregate 503 and the failover behavior an unusable member always had.
func (e *acpMemberExecutor) PinMemberRuntime(snap *runtime.ConfigSnapshot, candidate provider.ProviderCandidate) memberRuntime {
	var pm *provider.ProviderManager
	if snap != nil {
		pm = snap.ProviderMgr
	}
	if pm == nil {
		// No pinned snapshot (a deployment without a runtime): fall back to the
		// live manager, which is then also the only manager the request sees.
		pm = e.srv.activeProviderManager()
	}
	if pm == nil {
		return memberRuntime{
			Unusable:     fmt.Sprintf("provider %q has no ACP runner/profile reference", candidate.ProviderKey),
			UnusableKind: failureInternal,
		}
	}
	def, ok := pm.ProviderDefForKey(candidate.ProviderKey)
	if !ok || def.ACP == nil {
		return memberRuntime{
			Unusable:     fmt.Sprintf("provider %q has no ACP runner/profile reference", candidate.ProviderKey),
			UnusableKind: failureInternal,
		}
	}
	acp := *def.ACP
	acp.MCP = append([]string(nil), def.ACP.MCP...)
	switch {
	case strings.TrimSpace(acp.ProfileID) == "":
		return memberRuntime{
			Unusable:     fmt.Sprintf("provider %q has no installed ACP profile", candidate.ProviderKey),
			UnusableKind: failureInternal,
		}
	case acp.CredentialVersion == 0 || strings.TrimSpace(acp.CredentialInstance) == "":
		return memberRuntime{
			Unusable:     fmt.Sprintf("provider %q has no bound ACP credential generation", candidate.ProviderKey),
			UnusableKind: failureCredential,
		}
	case strings.TrimSpace(acp.RunnerID) == "":
		return memberRuntime{
			Unusable:     fmt.Sprintf("provider %q has no runner identity", candidate.ProviderKey),
			UnusableKind: failureInternal,
		}
	}
	return memberRuntime{ACP: &acp, Generation: acpCredentialGeneration(&acp)}
}

// Ineligible returns the first requested feature a pinned ACP turn cannot
// represent, or "" when the member may serve the request. The reason names the
// field so the aggregate 400 tells the caller what to change.
//
// The feature matrix does not depend on the pinned reference: a member whose
// reference is unusable is still evaluated here so a request that no ACP turn
// could honor is refused with the real field name, and an otherwise valid
// request reaches execution, where the unusable reference is reported and the
// next member may serve.
func (e *acpMemberExecutor) Ineligible(inbound inboundWire, member attemptMember, req orderedMemberRequest) string {
	switch inbound {
	case inboundMessages:
		// Story 1C: no shipping OpenCode artifact enforced a per-turn output
		// cap, so the profile supports zero Messages generation requests.
		return "Anthropic Messages needs verified max_tokens enforcement, which no qualified ACP profile provides"
	case inboundResponses:
		if req.Responses == nil {
			return "missing Responses request"
		}
		if reason := acpResponsesIneligibility(req.Responses); reason != "" {
			return reason
		}
		return acpUnmodeledResponsesField(req.RawBody)
	case inboundChat:
		if req.Core == nil {
			return "missing Core request"
		}
		// Validate the original wire payload first: Core conversion drops fields
		// and content parts it does not model, so a Core-only check would report a
		// misleading reason (or none at all) for a request the caller did not
		// send.
		if reason := acpUnsupportedChatPayload(req.RawBody); reason != "" {
			return reason
		}
		return acpCoreIneligibility(req.Core)
	default:
		return fmt.Sprintf("inbound %q has no ACP executor", inbound)
	}
}

// acpResponsesIneligibility reports the first Responses wire field the pinned
// ACP profile cannot represent. The check runs before dispatch, on the original
// wire fields, so a mixed wrapper can still route the request to an HTTP member.
//
// Label-only fields (metadata, client_metadata, user, prompt_cache_key and
// prompt_cache_retention) carry no generation semantics and are accepted: they
// are diagnostics on a stateless turn, not something the agent could honor
// differently.
func acpResponsesIneligibility(req *openai.ResponsesRequest) string {
	// Omitted store means the documented API default of true: stateless ACP can
	// never honor storage, ownership or retrieval semantics.
	if req.Store == nil || *req.Store {
		return "Responses storage semantics (store defaults to true; an ACP turn is stateless)"
	}
	if req.PreviousResponseID != "" {
		return "previous_response_id continuation"
	}
	if req.MaxOutputTokens > 0 {
		return "max_output_tokens (no ACP per-turn token cap is verified)"
	}
	if strings.TrimSpace(req.Instructions) != "" {
		return "instructions (system role)"
	}
	if len(req.Tools) > 0 {
		return "tool declarations"
	}
	if rawJSONPresent(req.ToolChoice) {
		return "tool_choice"
	}
	if req.ParallelToolCalls != nil {
		return "parallel_tool_calls"
	}
	if req.Temperature != nil {
		return "temperature"
	}
	if req.TopP != nil {
		return "top_p"
	}
	if rawJSONPresent(req.Stop) {
		return "stop sequences"
	}
	if len(req.Reasoning) > 0 {
		return "reasoning controls"
	}
	if len(req.Text) > 0 {
		return "structured output (text.format)"
	}
	if req.ServiceTier != "" {
		return "service_tier"
	}
	if len(req.Include) > 0 {
		return "include"
	}
	if _, reason := acpResponsesPrompt(req.Input); reason != "" {
		return reason
	}
	return ""
}

// acpKnownResponsesFields is the complete Responses wire surface a pinned ACP
// turn can represent, plus label-only fields that carry no generation semantics.
// Anything else is refused: silently ignoring a field a caller relied on (for
// example background execution or response truncation) would be a silent
// downgrade, not a capability.
var acpKnownResponsesFields = map[string]bool{
	"model":                  true,
	"input":                  true,
	"store":                  true,
	"stream":                 true,
	"metadata":               true,
	"client_metadata":        true,
	"user":                   true,
	"prompt_cache_key":       true,
	"prompt_cache_retention": true,
}

// acpKnownChatFields is the complete Chat Completions wire surface a pinned ACP
// turn can represent (and that the Chat DTO models), plus label-only fields.
// Anything else — response_format, n, seed, penalties, logprobs — is refused
// instead of silently ignored.
var acpKnownChatFields = map[string]bool{
	"model":                 true,
	"messages":              true,
	"stream":                true,
	"stream_options":        true,
	"metadata":              true,
	"user":                  true,
	"stop":                  true,
	"temperature":           true,
	"top_p":                 true,
	"max_tokens":            true,
	"max_completion_tokens": true,
	"tools":                 true,
	"tool_choice":           true,
	"parallel_tool_calls":   true,
	"reasoning_effort":      true,
}

// acpUnmodeledChatField returns the first raw Chat body field the ACP path cannot
// represent. Kept for the top-level allowlist; acpUnsupportedChatPayload adds the
// nested validation a shared DTO silently flattens.
func acpUnmodeledChatField(raw json.RawMessage) string {
	return acpUnmodeledField(raw, acpKnownChatFields)
}

// acpKnownChatMessageFields lists the message fields the ACP path can represent,
// per role. Every other field would be dropped by the shared DTO, so it is
// refused instead of silently changing the request.
var acpKnownChatMessageFields = map[string]map[string]bool{
	"user":      {"role": true, "content": true, "name": true},
	"assistant": {"role": true, "content": true, "name": true, "tool_calls": true},
	"system":    {"role": true, "content": true, "name": true},
	"developer": {"role": true, "content": true, "name": true},
	"tool":      {"role": true, "content": true, "tool_call_id": true},
}

// acpKnownChatContentPartFields lists the fields of one accepted content part.
var acpKnownChatContentPartFields = map[string]bool{"type": true, "text": true}

// acpKnownChatToolFields lists the fields of one function tool declaration.
var acpKnownChatToolFields = map[string]bool{"name": true, "description": true, "parameters": true, "strict": true}

// acpUnsupportedChatPayload validates the original nested Chat body before an ACP
// dispatch. The shared Chat DTO models a subset of the wire: unknown content
// parts, unknown tool variants, unknown message fields and unknown stream
// options are dropped during Core conversion, so validating only the top-level
// field names (or only the converted Core request) would let an agent answer a
// different request than the one the caller sent.
func acpUnsupportedChatPayload(raw json.RawMessage) string {
	if !rawJSONPresent(raw) {
		return ""
	}
	if reason := acpUnmodeledChatField(raw); reason != "" {
		return reason
	}
	var body struct {
		Messages      []json.RawMessage `json:"messages"`
		Tools         []json.RawMessage `json:"tools"`
		StreamOptions json.RawMessage   `json:"stream_options"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return "unparsable request body"
	}
	if reason := acpChatStreamOptionsReason(body.StreamOptions); reason != "" {
		return reason
	}
	for index, rawMessage := range body.Messages {
		if reason := acpChatMessageReason(rawMessage, index); reason != "" {
			return reason
		}
	}
	for index, rawTool := range body.Tools {
		if reason := acpChatToolReason(rawTool, index); reason != "" {
			return reason
		}
	}
	return ""
}

// acpChatStreamOptionsReason validates stream_options. Only the documented
// include_usage flag exists; anything else would be ignored by both the adapter
// and the ACP path.
func acpChatStreamOptionsReason(raw json.RawMessage) string {
	if !rawJSONPresent(raw) {
		return ""
	}
	var options map[string]json.RawMessage
	if err := json.Unmarshal(raw, &options); err != nil {
		return "stream_options must be an object"
	}
	for key, value := range options {
		if key != "include_usage" {
			return fmt.Sprintf("stream_options.%s", key)
		}
		trimmed := strings.TrimSpace(string(value))
		if trimmed != "true" && trimmed != "false" {
			return "stream_options.include_usage must be a boolean"
		}
	}
	return ""
}

// acpChatMessageReason validates one message: its role, its own fields and its
// content parts.
func acpChatMessageReason(raw json.RawMessage, index int) string {
	var message map[string]json.RawMessage
	if err := json.Unmarshal(raw, &message); err != nil {
		return fmt.Sprintf("messages[%d] must be an object", index)
	}
	var role string
	if rawRole, ok := message["role"]; ok {
		_ = json.Unmarshal(rawRole, &role)
	}
	allowed, known := acpKnownChatMessageFields[role]
	if !known {
		return fmt.Sprintf("message role %q", role)
	}
	for field := range message {
		if !allowed[field] {
			return fmt.Sprintf("messages[%d].%s", index, field)
		}
	}
	return acpChatContentReason(message["content"], index)
}

// acpChatContentReason validates one message content value: a string, or an
// array of text parts. Images and unknown part types are refused, as is the
// object form the adapter would otherwise drop.
func acpChatContentReason(raw json.RawMessage, index int) string {
	if !rawJSONPresent(raw) {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return ""
	}
	var parts []json.RawMessage
	if err := json.Unmarshal(raw, &parts); err != nil {
		return fmt.Sprintf("messages[%d].content must be a string or an array of parts", index)
	}
	for partIndex, rawPart := range parts {
		var part map[string]json.RawMessage
		if err := json.Unmarshal(rawPart, &part); err != nil {
			return fmt.Sprintf("messages[%d].content[%d] must be an object", index, partIndex)
		}
		var partType string
		if rawType, ok := part["type"]; ok {
			_ = json.Unmarshal(rawType, &partType)
		}
		switch partType {
		case "text":
			for field := range part {
				if !acpKnownChatContentPartFields[field] {
					return fmt.Sprintf("messages[%d].content[%d].%s", index, partIndex, field)
				}
			}
		case "image_url", "input_image":
			return fmt.Sprintf("messages[%d].content[%d] is image input (images are not verified for this ACP profile)", index, partIndex)
		default:
			return fmt.Sprintf("messages[%d].content[%d] type %q", index, partIndex, partType)
		}
	}
	return ""
}

// acpChatToolReason validates one tool declaration. ACP members cannot execute
// consumer tools, so a function tool is refused later by the Core check; what
// matters here is that the shared DTO does not silently drop one. An unknown
// tool type or a nameless function would produce zero Core tools and look
// eligible.
func acpChatToolReason(raw json.RawMessage, index int) string {
	var tool map[string]json.RawMessage
	if err := json.Unmarshal(raw, &tool); err != nil {
		return fmt.Sprintf("tools[%d] must be an object", index)
	}
	var toolType string
	if rawType, ok := tool["type"]; ok {
		_ = json.Unmarshal(rawType, &toolType)
	}
	switch toolType {
	case "web_search", "web_search_preview":
		return ""
	case "function":
		var function map[string]json.RawMessage
		if err := json.Unmarshal(tool["function"], &function); err != nil {
			return fmt.Sprintf("tools[%d].function must be an object", index)
		}
		var name string
		_ = json.Unmarshal(function["name"], &name)
		if strings.TrimSpace(name) == "" {
			return fmt.Sprintf("tools[%d].function.name", index)
		}
		for field := range function {
			if !acpKnownChatToolFields[field] {
				return fmt.Sprintf("tools[%d].function.%s", index, field)
			}
		}
		return ""
	default:
		return fmt.Sprintf("tools[%d] type %q", index, toolType)
	}
}

// acpUnmodeledResponsesField returns the first raw body field the ACP path cannot
// represent, including fields the shared Responses DTO does not model at all.
func acpUnmodeledResponsesField(raw json.RawMessage) string {
	return acpUnmodeledField(raw, acpKnownResponsesFields)
}

// acpUnmodeledField returns the first raw body field outside the allowlist.
func acpUnmodeledField(raw json.RawMessage, allowed map[string]bool) string {
	if !rawJSONPresent(raw) {
		return ""
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return "unparsable request body"
	}
	for field := range fields {
		if !allowed[field] {
			return fmt.Sprintf("field %q", field)
		}
	}
	return ""
}

// acpCoreIneligibility reports the first Core request feature the pinned ACP
// profile cannot represent (used by the Chat Completions inbound, which converts
// to Core before member selection).
func acpCoreIneligibility(core *format.CoreRequest) string {
	if core == nil {
		return "missing Core request"
	}
	if core.MaxTokens > 0 {
		return "max_tokens/max_completion_tokens (no ACP per-turn token cap is verified)"
	}
	if len(core.System) > 0 {
		return "system/developer instructions"
	}
	if len(core.Tools) > 0 {
		return "tool declarations"
	}
	if core.ToolChoice != nil {
		return "tool_choice"
	}
	if core.Temperature != nil {
		return "temperature"
	}
	if core.TopP != nil {
		return "top_p"
	}
	if core.TopK != nil {
		return "top_k"
	}
	if len(core.StopSequences) > 0 {
		return "stop sequences"
	}
	if core.Thinking != nil {
		return "thinking controls"
	}
	if core.Output != nil {
		return "reasoning effort controls"
	}
	if core.CacheControl != nil {
		return "prompt caching"
	}
	if len(core.SafetySettings) > 0 {
		return "safety settings"
	}
	if len(core.GenerationConfig) > 0 {
		return "generation configuration"
	}
	if reason := acpUnsupportedExtension(core.Extensions); reason != "" {
		return reason
	}
	if _, reason := acpPromptFromCore(core); reason != "" {
		return reason
	}
	return ""
}

// acpUnsupportedExtension rejects protocol extensions that carry generation
// semantics. The only extension the ACP path honors is the Chat usage-chunk
// option, which is a wire concern the Chat adapter renders itself.
func acpUnsupportedExtension(extensions map[string]any) string {
	for key, value := range extensions {
		// The DeepSeek plugin injects this HTTP-upstream default during Chat
		// conversion, even for an ACP candidate. The original Chat payload is
		// checked first, so a client-supplied thinking field remains rejected.
		if key == "thinking" {
			if thinking, ok := value.(map[string]any); ok && len(thinking) == 1 {
				if _, ok := thinking["budget_tokens"].(int); ok {
					continue
				}
			}
		}
		if key == "chat" {
			chatExt, ok := value.(map[string]any)
			if !ok {
				return fmt.Sprintf("extension field %q", key)
			}
			for nested := range chatExt {
				if nested != "include_usage" {
					return fmt.Sprintf("extension field chat.%s", nested)
				}
			}
			continue
		}
		return fmt.Sprintf("extension field %q", key)
	}
	return ""
}

// rawJSONPresent reports whether a raw JSON field carries a value.
func rawJSONPresent(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return trimmed != "" && trimmed != "null"
}

// acpResponsesPrompt extracts the single user text turn from a Responses input,
// or explains why the input is not representable.
func acpResponsesPrompt(raw json.RawMessage) (string, string) {
	if !rawJSONPresent(raw) {
		return "", "empty input"
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", "unparsable input"
	}
	switch typed := value.(type) {
	case string:
		if strings.TrimSpace(typed) == "" {
			return "", "empty input"
		}
		return typed, ""
	case []any:
		if len(typed) != 1 {
			return "", "conversation history (an ACP turn is a single user message)"
		}
		item, ok := typed[0].(map[string]any)
		if !ok {
			return "", "unsupported input item"
		}
		if itemType, _ := item["type"].(string); itemType != "" && itemType != "message" {
			return "", fmt.Sprintf("input item type %q (conversation history or tool output)", itemType)
		}
		role, _ := item["role"].(string)
		if role != "user" {
			return "", fmt.Sprintf("%q role input (an ACP turn is a single user message)", role)
		}
		return acpInputContentText(item["content"])
	default:
		return "", "structured input (an ACP turn is a single user message)"
	}
}

// acpInputContentText flattens one Responses content value into prompt text.
func acpInputContentText(content any) (string, string) {
	switch typed := content.(type) {
	case nil:
		return "", "empty input"
	case string:
		if strings.TrimSpace(typed) == "" {
			return "", "empty input"
		}
		return typed, ""
	case []any:
		var builder strings.Builder
		for _, rawPart := range typed {
			part, ok := rawPart.(map[string]any)
			if !ok {
				return "", "unsupported input content part"
			}
			partType, _ := part["type"].(string)
			switch partType {
			case "input_text", "text", "":
				text, _ := part["text"].(string)
				builder.WriteString(text)
			case "input_image", "image_url":
				return "", "image input (images are not verified for this ACP profile)"
			default:
				return "", fmt.Sprintf("input content part type %q", partType)
			}
		}
		if strings.TrimSpace(builder.String()) == "" {
			return "", "empty input"
		}
		return builder.String(), ""
	default:
		return "", "unsupported input content"
	}
}

// acpPromptFromCore extracts the single user text turn from a Core request, or
// explains why the request is not representable.
func acpPromptFromCore(core *format.CoreRequest) (string, string) {
	if core == nil {
		return "", "missing Core request"
	}
	if len(core.Messages) != 1 {
		return "", fmt.Sprintf("conversation history (%d messages; an ACP turn is a single user message)", len(core.Messages))
	}
	message := core.Messages[0]
	if message.Role != "user" {
		return "", fmt.Sprintf("%q role input (an ACP turn is a single user message)", message.Role)
	}
	var builder strings.Builder
	for _, block := range message.Content {
		switch block.Type {
		case "text":
			builder.WriteString(block.Text)
		case "image":
			return "", "image input (images are not verified for this ACP profile)"
		case "tool_use":
			return "", "tool call history"
		case "tool_result":
			return "", "tool results"
		case "reasoning":
			return "", "assistant reasoning history"
		default:
			return "", fmt.Sprintf("content block type %q", block.Type)
		}
	}
	if strings.TrimSpace(builder.String()) == "" {
		return "", "empty input"
	}
	return builder.String(), ""
}

// acpRequestPrompt returns the prompt for whichever wire shape the member
// attempt carries.
func acpRequestPrompt(req orderedMemberRequest) (string, string) {
	if req.Responses != nil {
		return acpResponsesPrompt(req.Responses.Input)
	}
	if req.Core != nil {
		return acpPromptFromCore(req.Core)
	}
	return "", "missing request"
}

// acpMCPNames copies the administrator-approved MCP server names pinned on the
// provider reference into the turn request. The runner re-validates every name
// against the installed profile, so an unknown or removed server fails closed
// before the agent starts.
func acpMCPNames(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	out := make([]string, 0, len(names))
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			continue
		}
		if _, dup := seen[trimmed]; dup {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// acpRequestStream reports whether the member attempt must stream.
func acpRequestStream(req orderedMemberRequest) bool {
	if req.Responses != nil {
		return req.Responses.Stream
	}
	if req.Core != nil {
		return req.Core.Stream
	}
	return false
}

// ============================================================================
// Execution
// ============================================================================

// referenceFor returns the runtime pinned for this member. It never re-reads the
// graph: a commit during the request cannot swap the runner, profile or
// credential generation under an attempt that already passed eligibility.
func (e *acpMemberExecutor) referenceFor(member attemptMember) (*config.ACPProviderConfig, *attemptFailure) {
	if member.Runtime.ACP == nil {
		kind := member.Runtime.UnusableKind
		message := member.Runtime.Unusable
		if message == "" {
			kind = failureInternal
			message = fmt.Sprintf("provider %q has no pinned ACP runtime", member.Candidate.ProviderKey)
		}
		return nil, &attemptFailure{Kind: kind, Message: message}
	}
	acp := *member.Runtime.ACP
	acp.MCP = append([]string(nil), member.Runtime.ACP.MCP...)
	return &acp, nil
}

// dial returns the runner connection for one attempt.
func (e *acpMemberExecutor) dial(ctx context.Context, acp config.ACPProviderConfig) (acpTurnClient, error) {
	dial := e.srv.acpTurnDial
	if dial == nil {
		dial = defaultACPTurnDial
	}
	return dial(ctx, acp)
}

// ExecuteCoreMember runs one ACP member attempt and returns either a complete
// Core response (collected) or a Core event stream (streaming). The coordinator
// owns staging, commit and failover around it.
func (e *acpMemberExecutor) ExecuteCoreMember(ctx context.Context, req orderedMemberRequest, member attemptMember) (*coreUpstreamOutcome, *attemptFailure) {
	acp, failure := e.referenceFor(member)
	if failure != nil {
		return nil, failure
	}
	prompt, reason := acpRequestPrompt(req)
	if reason != "" {
		// Eligibility runs first; reaching here means the check was bypassed.
		// Fail closed instead of dispatching a turn that cannot represent it.
		return nil, &attemptFailure{Kind: failureDeterministic, Status: http.StatusBadRequest, Message: reason}
	}
	model := strings.TrimSpace(req.Model)
	if model == "" {
		model = member.Candidate.UpstreamModel
	}

	client, err := e.dial(ctx, *acp)
	if err != nil {
		return nil, classifyACPDialFailure(err)
	}

	turnID, err := acpTurnID()
	if err != nil {
		_ = client.Close()
		return nil, &attemptFailure{Kind: failureInternal, Message: "could not generate a turn identifier"}
	}
	turnReq := acprunner.TurnRequest{
		TurnID:            turnID,
		InstanceID:        acp.CredentialInstance,
		CredentialVersion: acp.CredentialVersion,
		ProfileID:         acp.ProfileID,
		ModelOption:       member.Candidate.UpstreamModel,
		Prompt:            prompt,
		// Consumer-declared tools are never injected into an ACP session, and
		// the profile default is to deny permission prompts. A request that
		// needs either is ineligible above.
		PermissionMode: acprunner.PermissionDeny,
		MCP:            acpMCPNames(acp.MCP),
		TurnTimeout:    acpTurnTimeout(ctx),
	}
	// turn/start is the RPC that authorizes the runner to execute the prompt, so
	// the retry window closes before the frame is written — not after the
	// acknowledgement. A lost acknowledgement, a runner crash during delivery or
	// any ambiguous transport outcome is therefore terminal, never a failover.
	// Only a determined rejection (a typed runner error frame, or a local
	// pre-write refusal) reopens the window.
	markAttemptSideEffects(ctx)
	// The dispatch is logged with the pinned coordinates and the exact model
	// option so an operator (and the live qualification gate) can correlate a
	// consumer request with the runner turn it produced. No prompt content and no
	// credential material is logged.
	correlation := requestCorrelationFrom(ctx)
	slog.Default().Info("acp turn dispatch",
		"request_model", req.Model,
		"request_id", correlation,
		"turn_id", turnID,
		"provider", member.Candidate.ProviderKey,
		"offer", member.Candidate.ModelSlug,
		"runner_id", acp.RunnerID,
		"profile_id", acp.ProfileID,
		"instance_id", acp.CredentialInstance,
		"credential_version", acp.CredentialVersion,
		"credential_generation", member.Runtime.Generation,
		"model_option", turnReq.ModelOption,
		"mcp", turnReq.MCP,
		"stream", acpRequestStream(req))
	stream, err := client.StartTurn(ctx, turnReq)
	if err != nil {
		_ = client.Close()
		failure := classifyACPTurnStartFailure(err, ctx)
		if acpStartConfirmedPrePrompt(err) {
			// The runner owns the contract that an error return means no
			// generation was dispatched; replaying is then safe.
			clearAttemptSideEffects(ctx, failure.Message)
		} else if failure.Kind != failureCanceled && failure.Kind != failureDeadline && ctx.Err() == nil {
			// Delivery is undetermined: keep the window closed and report the
			// attempt as ambiguous so the coordinator answers terminally. A client
			// cancellation or the request deadline keeps its own terminal
			// mapping; the coordinator resolves it before the retry decision.
			failure = ambiguousACPTurnStartFailure(failure, err)
		}
		return nil, failure
	}

	started := stream.Start()
	// The runner acknowledgement closes the dispatch story for this request: it
	// carries the runner generation and the model option the AGENT actually
	// applied, which is the only acceptable basis for claiming a model ran.
	slog.Default().Info("acp turn started",
		"request_model", req.Model,
		"request_id", correlation,
		"turn_id", turnID,
		"provider", member.Candidate.ProviderKey,
		"offer", member.Candidate.ModelSlug,
		"runner_id", acp.RunnerID,
		"runner_generation", started.RunnerGeneration,
		"profile_id", acp.ProfileID,
		"instance_id", acp.CredentialInstance,
		"credential_version", acp.CredentialVersion,
		"credential_generation", member.Runtime.Generation,
		"model_option", turnReq.ModelOption,
		"applied_model_option", started.AppliedModelOption,
		"mcp", turnReq.MCP,
		"stream", acpRequestStream(req))
	if started.AppliedModelOption != "" && started.AppliedModelOption != turnReq.ModelOption {
		// The agent served a different model than the offer claims. Never label
		// unverified output with the requested identity.
		_ = client.Close()
		return nil, &attemptFailure{Kind: failureInternal,
			Message: fmt.Sprintf("runner applied model option %q instead of the requested %q", started.AppliedModelOption, turnReq.ModelOption)}
	}

	if !acpRequestStream(req) {
		outcome, failure := e.collectTurn(ctx, stream, member, model, correlation)
		_ = client.Close()
		return outcome, failure
	}

	events := make(chan format.CoreStreamEvent, 8)
	outcome := &coreUpstreamOutcome{ModelAlias: model, Preferred: member.Candidate, CoreEvents: events}
	// streamTurn publishes the verified-usage marker on the outcome before it
	// closes the event channel, so a reader that observed the close also sees
	// whether usage was measured (a real zero) or absent.
	go e.streamTurn(ctx, client, stream, member, model, events, outcome, correlation)
	return outcome, nil
}

// collectTurn consumes the turn to its terminal result and returns one complete
// Core response.
func (e *acpMemberExecutor) collectTurn(ctx context.Context, stream acpTurnStream, member attemptMember, model string, correlation string) (*coreUpstreamOutcome, *attemptFailure) {
	var text strings.Builder
	var usage *format.CoreUsage
	for {
		select {
		case <-ctx.Done():
			e.cancelAndDrain(stream)
			return nil, canceledFailure(ctx)
		case event, ok := <-stream.Events():
			if !ok {
				// The runner connection closes a stream with a typed terminal
				// failure; an EOF without one is never a success.
				return nil, &attemptFailure{Kind: failureTransient,
					Message: "runner turn ended without a terminal result"}
			}
			if event.Update != nil {
				switch event.Update.Kind {
				case acprunner.UpdateText:
					text.WriteString(event.Update.Text)
				case acprunner.UpdateUsage:
					usage = mergeACPTurnUsage(usage, event.Update.Usage, model)
				case acprunner.UpdateReasoning:
					// Public reasoning is not negotiated for the baseline
					// profile, and signed thinking is never synthesized.
				default:
					logACPDiagnostic(event.Update, model)
				}
				continue
			}
			if event.Terminal == nil {
				continue
			}
			terminal := *event.Terminal
			usage = mergeACPTurnUsage(usage, terminal.Usage, model)
			logACPTurnResult(terminal, model, correlation, member.Runtime.ACP, member.Runtime.Generation)
			return acpCoreOutcomeFor(terminal, member, model, text.String(), usage)
		}
	}
}

// streamTurn converts ordered runner updates into Core stream events. It owns
// the runner connection and closes it when the stream ends.
func (e *acpMemberExecutor) streamTurn(ctx context.Context, client acpTurnClient, stream acpTurnStream, member attemptMember, model string, out chan<- format.CoreStreamEvent, outcome *coreUpstreamOutcome, correlation string) {
	defer close(out)
	defer func() { _ = client.Close() }()

	// Exactly one cancellation path: if the stream ends without a runner
	// terminal (client disconnect, attempt deadline, or a failed write), the turn
	// is cancelled once and drained before the connection closes.
	terminalSeen := false
	defer func() {
		if !terminalSeen {
			e.cancelAndDrain(stream)
		}
	}()

	send := func(event format.CoreStreamEvent) bool {
		select {
		case <-ctx.Done():
			return false
		case out <- event:
			return true
		}
	}

	if !send(format.CoreStreamEvent{Type: format.CoreEventCreated, Model: model, ItemID: acpResponseID()}) {
		return
	}
	// The Responses wire expects response.created then response.in_progress
	// before any item lifecycle; the Chat adapter ignores it.
	if !send(format.CoreStreamEvent{Type: format.CoreEventInProgress, Model: model}) {
		return
	}

	var usage *format.CoreUsage
	blockIndex := 0
	blockOpen := false
	openBlock := func() bool {
		if blockOpen {
			return true
		}
		if !send(format.CoreStreamEvent{
			Type:         format.CoreContentBlockStarted,
			Index:        blockIndex,
			ContentBlock: &format.CoreContentBlock{Type: "text"},
		}) {
			return false
		}
		blockOpen = true
		return true
	}

	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-stream.Events():
			if !ok {
				// The runner already closed the stream; there is no turn left to
				// cancel, but the client must still see a failure terminal.
				terminalSeen = true
				if blockOpen {
					send(format.CoreStreamEvent{Type: format.CoreContentBlockDone, Index: blockIndex})
				}
				send(format.CoreStreamEvent{
					Type:  format.CoreEventFailed,
					Error: &format.CoreError{Type: "upstream_error", Code: "runner_stream_incomplete", Message: "runner turn ended without a terminal result"},
				})
				return
			}
			if event.Update != nil {
				switch event.Update.Kind {
				case acprunner.UpdateText:
					if event.Update.Text == "" {
						continue
					}
					if !openBlock() {
						return
					}
					if !send(format.CoreStreamEvent{Type: format.CoreTextDelta, Index: blockIndex, Delta: event.Update.Text}) {
						return
					}
				case acprunner.UpdateUsage:
					usage = mergeACPTurnUsage(usage, event.Update.Usage, model)
				case acprunner.UpdateReasoning:
					// Not forwarded: see collectTurn.
				default:
					logACPDiagnostic(event.Update, model)
				}
				continue
			}
			if event.Terminal == nil {
				continue
			}
			terminal := *event.Terminal
			// The runner produced its single terminal result: nothing is left to
			// cancel, whatever happens while rendering it.
			terminalSeen = true
			usage = mergeACPTurnUsage(usage, terminal.Usage, model)
			logACPTurnResult(terminal, model, correlation, member.Runtime.ACP, member.Runtime.Generation)
			// Publish provenance before the terminal frame: an absent report must
			// reach accounting as absent, a reported zero as a measurement.
			outcome.OmitUsage = usage == nil || !usage.Reported
			switch terminal.Outcome {
			case acprunner.OutcomeSuccess, acprunner.OutcomeIncomplete:
				if blockOpen {
					if !send(format.CoreStreamEvent{Type: format.CoreContentBlockDone, Index: blockIndex}) {
						return
					}
				}
				if terminal.Outcome == acprunner.OutcomeSuccess {
					send(format.CoreStreamEvent{
						Type:       format.CoreEventCompleted,
						Status:     "completed",
						Model:      model,
						StopReason: "end_turn",
						Usage:      usage,
					})
					return
				}
				send(format.CoreStreamEvent{
					Type:       format.CoreEventIncomplete,
					Status:     "incomplete",
					Model:      model,
					StopReason: acpIncompleteReason(terminal.StopReason),
					Usage:      usage,
				})
				return
			case acprunner.OutcomeCancelled:
				send(format.CoreStreamEvent{
					Type:  format.CoreEventFailed,
					Error: &format.CoreError{Type: "upstream_error", Code: "agent_cancelled_unsolicited", Message: "runner cancelled the turn without a bridge cancellation"},
				})
				return
			default:
				send(format.CoreStreamEvent{
					Type:  format.CoreEventFailed,
					Error: acpTerminalCoreError(terminal),
				})
				return
			}
		}
	}
}

// cancelAndDrain sends turn/cancel exactly once, then drains to the runner's
// terminal within a bounded grace. The caller closes the connection afterwards,
// which cancels anything the runner did not finish.
func (e *acpMemberExecutor) cancelAndDrain(stream acpTurnStream) {
	if stream == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), acpCancelDrainBound)
	defer cancel()
	_, _ = stream.Cancel(ctx)
	for {
		select {
		case _, ok := <-stream.Events():
			if !ok {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

// acpCoreOutcomeFor maps a terminal turn result to a complete Core response.
func acpCoreOutcomeFor(terminal acprunner.TurnResult, member attemptMember, model, text string, usage *format.CoreUsage) (*coreUpstreamOutcome, *attemptFailure) {
	// The terminal result is the authoritative usage report; fold it in so a
	// caller cannot lose it.
	usage = mergeACPTurnUsage(usage, terminal.Usage, model)
	outcome := &coreUpstreamOutcome{ModelAlias: model, Preferred: member.Candidate}
	response := &format.CoreResponse{ID: acpResponseID(), Model: model}
	if usage != nil && usage.Reported {
		response.Usage = *usage
	} else {
		// No verified usage source: never record absent usage as measured zero.
		outcome.OmitUsage = true
	}

	switch terminal.Outcome {
	case acprunner.OutcomeSuccess:
		response.Status = "completed"
		response.StopReason = "end_turn"
	case acprunner.OutcomeIncomplete:
		response.Status = "incomplete"
		response.StopReason = acpIncompleteReason(terminal.StopReason)
	case acprunner.OutcomeCancelled:
		return nil, &attemptFailure{Kind: failureInternal,
			Message: "runner cancelled the turn without a bridge cancellation"}
	default:
		return nil, &attemptFailure{Kind: failureAmbiguous, Message: acpTerminalMessage(terminal)}
	}

	assistant := format.CoreMessage{Role: "assistant"}
	if text != "" {
		assistant.Content = append(assistant.Content, format.CoreContentBlock{Type: "text", Text: text})
	}
	response.Messages = []format.CoreMessage{assistant}
	outcome.CoreResp = response
	return outcome, nil
}

// acpIncompleteReason maps an ACP stop reason to the Core stop reason.
func acpIncompleteReason(stopReason string) string {
	switch stopReason {
	case "max_tokens":
		return "max_tokens"
	case "max_turn_requests":
		return "max_turn_requests"
	default:
		return "incomplete"
	}
}

// acpTerminalCoreError renders a terminal failure as a Core error.
func acpTerminalCoreError(terminal acprunner.TurnResult) *format.CoreError {
	err := &format.CoreError{Type: "upstream_error", Message: acpTerminalMessage(terminal)}
	if terminal.Failure != nil && terminal.Failure.Code != "" {
		err.Code = terminal.Failure.Code
	}
	return err
}

// acpTerminalMessage renders a sanitized terminal failure message. The runner
// already scrubs credentials from its diagnostics; a nil failure is still a
// failure, never a success.
func acpTerminalMessage(terminal acprunner.TurnResult) string {
	if terminal.Failure == nil {
		return "runner reported a failed turn without a cause"
	}
	message := terminal.Failure.Message
	if message == "" {
		message = "runner reported a failed turn"
	}
	if terminal.Failure.Code != "" {
		return fmt.Sprintf("%s: %s", terminal.Failure.Code, message)
	}
	return message
}

// logACPTurnResult records the single terminal outcome of one runner turn,
// correlated to the consumer request that caused it and to the turn the runner
// acknowledged. It repeats the DISPATCH coordinates the runner terminal does not
// carry (runner identity, credential generation) so the terminal line names the
// same runtime the dispatch and acknowledgement named, and the runner generation
// the acknowledgement reported. Usage is reported by PRESENCE and provenance,
// never as values that could be mistaken for a measured zero.
func logACPTurnResult(terminal acprunner.TurnResult, model string, correlation string, acp *config.ACPProviderConfig, credentialGeneration string) {
	usageSource := "none"
	if terminal.Usage != nil {
		usageSource = terminal.Usage.Source
		if usageSource == "" {
			usageSource = "unknown"
		}
	}
	runnerID := ""
	if acp != nil {
		runnerID = acp.RunnerID
	}
	slog.Default().Info("acp turn result",
		"request_model", model,
		"request_id", correlation,
		"turn_id", terminal.TurnID,
		"outcome", terminal.Outcome,
		"stop_reason", terminal.StopReason,
		"runner_id", runnerID,
		"runner_generation", terminal.RunnerGeneration,
		"credential_generation", credentialGeneration,
		"profile_id", terminal.ProfileID,
		"instance_id", terminal.InstanceID,
		"credential_version", terminal.CredentialVersion,
		"model_option", terminal.ModelOption,
		"usage_reported", terminal.Usage != nil,
		"usage_source", usageSource,
		"ended_at", terminal.EndedAt)
}

// logACPDiagnostic records an agent update that is diagnostic only: tool
// notifications, permission decisions and runner diagnostics never become
// consumer tool calls or wire content.
func logACPDiagnostic(update *acprunner.TurnUpdate, model string) {
	slog.Default().Info("acp turn diagnostic",
		"model", model, "kind", update.Kind, "seq", update.Seq,
		"tool", update.Tool, "permission", update.Permission, "diagnostic", update.Diagnostic)
}

// mergeACPTurnUsage merges one runner usage report into the accumulated Core
// usage. Provenance decides whether a report is billable at all:
//
//   - The agent's context-window occupancy (source "agent-context") is a
//     diagnostic: it says how full the window is, not how many tokens the turn
//     consumed. It is logged and never merged, so it can neither reach a
//     consumer as token usage nor be billed.
//   - A prompt-turn usage report (source "agent-reported") is verified and
//     billable. It is merged even when every count is zero: a reported zero is a
//     measurement, and must stay distinguishable from absent usage.
//
// Usage is only present in the result when a verified source reported it, which
// is what makes `absent` and `real zero` different wire outcomes downstream.
func mergeACPTurnUsage(dst *format.CoreUsage, usage *acprunner.TurnUsage, model string) *format.CoreUsage {
	if usage == nil {
		return dst
	}
	if !usage.Billable() {
		slog.Default().Info("acp usage diagnostic",
			"model", model, "source", usage.Source, "context_window_used", usage.TotalTokens)
		return dst
	}
	if dst == nil {
		dst = &format.CoreUsage{}
	}
	dst.Reported = true
	dst.Source = format.UsageProvenanceAgentPrompt
	dst.InputTokens = usage.InputTokens
	dst.OutputTokens = usage.OutputTokens
	if usage.TotalTokens > 0 {
		dst.TotalTokens = usage.TotalTokens
	} else {
		// A verified report without a total: the sum of its own verified counts
		// is the total, never an estimate of anything unmeasured.
		dst.TotalTokens = usage.InputTokens + usage.OutputTokens
	}
	return dst
}

// acpTurnTimeout tightens the runner turn bound to the attempt's remaining
// budget. The runner may shorten a turn but never widens its own ceiling.
func acpTurnTimeout(ctx context.Context) time.Duration {
	deadline, ok := ctx.Deadline()
	if !ok {
		return 0
	}
	remaining := time.Until(deadline)
	if remaining <= 0 {
		return time.Millisecond
	}
	return remaining
}

// acpTurnID returns an opaque turn identifier: unique per attempt, free of
// control characters, and bounded like the runner requires.
func acpTurnID() (string, error) {
	raw := make([]byte, acpTurnIDBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return "turn_" + hex.EncodeToString(raw), nil
}

// acpResponseID returns the public response identifier reported to the client.
func acpResponseID() string {
	raw := make([]byte, 12)
	if _, err := rand.Read(raw); err != nil {
		return "resp_acp"
	}
	return "resp_acp_" + hex.EncodeToString(raw)
}

// ============================================================================
// Failure classification
// ============================================================================

// classifyACPDialFailure maps a dial/handshake failure onto the attempt failure
// kinds. Dialing happens before any prompt is dispatched, so these failures are
// replay-safe.
func classifyACPDialFailure(err error) *attemptFailure {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		if errors.Is(err, context.DeadlineExceeded) {
			// A dial that TIMED OUT is not a property of one offer: the runner is
			// unreachable or too slow, so every profile it hosts must skip
			// together while it recovers.
			return &attemptFailure{Kind: failureRunner, Status: http.StatusGatewayTimeout,
				Message: "ACP runner dial timed out"}
		}
		return &attemptFailure{Kind: failureCanceled, Message: "ACP runner dial canceled"}
	}
	if errors.Is(err, errACPRunnerProof) {
		// The handshake proved this is NOT the runner the reference pins (wrong
		// credential store or trust anchor). That disqualifies the runner for
		// every profile, not the one credential generation that happened to be
		// addressed.
		return &attemptFailure{Kind: failureRunner, Message: err.Error()}
	}
	var rpcErr *acprunner.Error
	if errors.As(err, &rpcErr) {
		if rpcErr.Code == acprunner.CodeUnauthorized || rpcErr.Code == acprunner.CodeRevoked {
			return &attemptFailure{Kind: failureCredential, Message: rpcErr.Message}
		}
		// A typed runner error at dial time describes the runner's own state, so
		// it cools the runner scope.
		return &attemptFailure{Kind: failureRunner, Message: rpcErr.Message}
	}
	// A runner that is down, restarting or unreachable affects its profiles;
	// the next eligible member may still serve.
	return &attemptFailure{Kind: failureRunner, Message: err.Error()}
}

// acpStartConfirmedPrePrompt reports whether a turn/start failure provably
// happened before the runner could dispatch the prompt, which is the only case
// in which another member may serve the request.
//
// A typed error decoded from the runner's own error frame is a determined
// rejection: the runner guarantees that its turn/start handler returns an error
// only when no generation was dispatched. Local errors raised before the frame
// was written (closed connection, turn limit, duplicate turn id, unsupported
// request shape) are equally determined. Everything the client synthesized
// after the frame may have been written is undetermined delivery.
func acpStartConfirmedPrePrompt(err error) bool {
	if err == nil {
		return true
	}
	var rpcErr *acprunner.Error
	if errors.As(err, &rpcErr) {
		return !rpcErr.DeliveryUndetermined()
	}
	// StartTurn's remaining local refusals are all pre-write: net.ErrClosed,
	// ErrTurnLimit and ErrTurnDuplicate.
	return true
}

// ambiguousACPTurnStartFailure marks a turn/start failure whose delivery is
// undetermined. The prompt may be running at the runner, so the coordinator must
// terminate instead of replaying.
func ambiguousACPTurnStartFailure(failure *attemptFailure, err error) *attemptFailure {
	message := "ACP turn/start delivery could not be confirmed; the prompt may already have run"
	if failure != nil && failure.Message != "" {
		message = fmt.Sprintf("%s (%s)", message, failure.Message)
	} else if err != nil {
		message = fmt.Sprintf("%s (%s)", message, err.Error())
	}
	return &attemptFailure{Kind: failureAmbiguous, Status: http.StatusBadGateway, Message: message}
}

// classifyACPTurnStartFailure maps a turn/start failure. A determined rejection
// happens before any prompt reaches the agent, so it is replay-safe: an unknown
// profile, a rejected credential generation or a missing model option
// quarantines the affected scope and the next eligible member may serve. The
// caller reads acpStartConfirmedPrePrompt to know which case it holds.
func classifyACPTurnStartFailure(err error, ctx context.Context) *attemptFailure {
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return canceledFailure(ctx)
	}
	var rpcErr *acprunner.Error
	if errors.As(err, &rpcErr) {
		switch rpcErr.Code {
		case acprunner.CodeUnauthorized, acprunner.CodeRevoked:
			return &attemptFailure{Kind: failureCredential, Message: rpcErr.Message}
		case acprunner.CodeNotFound:
			// Profile, credential generation or offer is unusable here.
			return &attemptFailure{Kind: failureModelMissing, Message: rpcErr.Message}
		case acprunner.CodeUnavailable:
			// "Unavailable" is the runner's own state (restarting, overloaded,
			// no agent): it applies to every profile the runner hosts.
			return &attemptFailure{Kind: failureRunner, Message: rpcErr.Message}
		case acprunner.CodeLimitExceeded:
			return &attemptFailure{Kind: failureTransient, Message: rpcErr.Message}
		case acprunner.CodeCanceled:
			return &attemptFailure{Kind: failureCanceled, Message: rpcErr.Message}
		case acprunner.CodeConflict:
			// A conflict is another turn on the same runner: runner-scoped.
			return &attemptFailure{Kind: failureRunner, Message: rpcErr.Message}
		}
		if rpcErr.Retryable || rpcErr.Transport {
			// Retryable runner state, or a transport failure whose delivery the
			// runner itself is responsible for: runner-wide.
			return &attemptFailure{Kind: failureRunner, Message: rpcErr.Message}
		}
		return &attemptFailure{Kind: failureDeterministic, Status: http.StatusBadRequest, Message: rpcErr.Message}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return canceledFailure(ctx)
	}
	// Any other turn/start error is a broken runner connection: attribute it to
	// the runner so its profiles skip together.
	return &attemptFailure{Kind: failureRunner, Message: err.Error()}
}
