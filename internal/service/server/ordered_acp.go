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

// Ineligible returns the first requested feature a pinned ACP turn cannot
// represent, or "" when the member may serve the request. The reason names the
// field so the aggregate 400 tells the caller what to change.
func (e *acpMemberExecutor) Ineligible(inbound inboundWire, candidate provider.ProviderCandidate, req orderedMemberRequest) string {
	def, ok := e.srv.activeProviderManager().ProviderDefForKey(candidate.ProviderKey)
	if !ok || def.ACP == nil {
		return "provider has no ACP runner/profile reference"
	}
	if strings.TrimSpace(def.ACP.ProfileID) == "" {
		return "provider has no installed ACP profile"
	}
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
		if reason := acpCoreIneligibility(req.Core); reason != "" {
			return reason
		}
		return acpUnmodeledChatField(req.RawBody)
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
// represent.
func acpUnmodeledChatField(raw json.RawMessage) string {
	return acpUnmodeledField(raw, acpKnownChatFields)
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

// referenceFor returns the provider's durable ACP reference.
func (e *acpMemberExecutor) referenceFor(candidate provider.ProviderCandidate) (*config.ACPProviderConfig, *attemptFailure) {
	def, ok := e.srv.activeProviderManager().ProviderDefForKey(candidate.ProviderKey)
	if !ok || def.ACP == nil {
		return nil, &attemptFailure{Kind: failureInternal,
			Message: fmt.Sprintf("provider %q has no ACP runner/profile reference", candidate.ProviderKey)}
	}
	acp := *def.ACP
	if strings.TrimSpace(acp.ProfileID) == "" {
		return nil, &attemptFailure{Kind: failureInternal,
			Message: fmt.Sprintf("provider %q has no installed ACP profile", candidate.ProviderKey)}
	}
	if strings.TrimSpace(acp.CredentialInstance) == "" || acp.CredentialVersion == 0 {
		return nil, &attemptFailure{Kind: failureCredential,
			Message: fmt.Sprintf("provider %q has no bound ACP credential generation", candidate.ProviderKey)}
	}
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
	acp, failure := e.referenceFor(member.Candidate)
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
		TurnTimeout:    acpTurnTimeout(ctx),
	}
	stream, err := client.StartTurn(ctx, turnReq)
	if err != nil {
		_ = client.Close()
		return nil, classifyACPTurnStartFailure(err, ctx)
	}
	// The runner acknowledged the turn, which means the prompt has been (or is
	// about to be) dispatched to the agent. From here on a retry could duplicate
	// an external effect, so the attempt's replay window is closed.
	markAttemptSideEffects(ctx)

	started := stream.Start()
	if started.AppliedModelOption != "" && started.AppliedModelOption != turnReq.ModelOption {
		// The agent served a different model than the offer claims. Never label
		// unverified output with the requested identity.
		_ = client.Close()
		return nil, &attemptFailure{Kind: failureInternal,
			Message: fmt.Sprintf("runner applied model option %q instead of the requested %q", started.AppliedModelOption, turnReq.ModelOption)}
	}

	if !acpRequestStream(req) {
		outcome, failure := e.collectTurn(ctx, stream, member, model)
		_ = client.Close()
		return outcome, failure
	}

	events := make(chan format.CoreStreamEvent, 8)
	go e.streamTurn(ctx, client, stream, member, model, events)
	return &coreUpstreamOutcome{ModelAlias: model, Preferred: member.Candidate, CoreEvents: events}, nil
}

// collectTurn consumes the turn to its terminal result and returns one complete
// Core response.
func (e *acpMemberExecutor) collectTurn(ctx context.Context, stream acpTurnStream, member attemptMember, model string) (*coreUpstreamOutcome, *attemptFailure) {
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
					usage = mergeACPTurnUsage(usage, event.Update.Usage)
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
			usage = mergeACPTurnUsage(usage, terminal.Usage)
			return acpCoreOutcomeFor(terminal, member, model, text.String(), usage)
		}
	}
}

// streamTurn converts ordered runner updates into Core stream events. It owns
// the runner connection and closes it when the stream ends.
func (e *acpMemberExecutor) streamTurn(ctx context.Context, client acpTurnClient, stream acpTurnStream, member attemptMember, model string, out chan<- format.CoreStreamEvent) {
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
					usage = mergeACPTurnUsage(usage, event.Update.Usage)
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
			usage = mergeACPTurnUsage(usage, terminal.Usage)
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
	usage = mergeACPTurnUsage(usage, terminal.Usage)
	outcome := &coreUpstreamOutcome{ModelAlias: model, Preferred: member.Candidate}
	response := &format.CoreResponse{ID: acpResponseID(), Model: model}
	if usage != nil {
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

// logACPDiagnostic records an agent update that is diagnostic only: tool
// notifications, permission decisions and runner diagnostics never become
// consumer tool calls or wire content.
func logACPDiagnostic(update *acprunner.TurnUpdate, model string) {
	slog.Default().Info("acp turn diagnostic",
		"model", model, "kind", update.Kind, "seq", update.Seq,
		"tool", update.Tool, "permission", update.Permission, "diagnostic", update.Diagnostic)
}

// mergeACPTurnUsage merges one runner usage report into the accumulated Core
// usage. Absent fields stay absent instead of becoming measured zeros.
func mergeACPTurnUsage(dst *format.CoreUsage, usage *acprunner.TurnUsage) *format.CoreUsage {
	if usage == nil {
		return dst
	}
	if dst == nil {
		dst = &format.CoreUsage{}
	}
	if usage.InputTokens > 0 {
		dst.InputTokens = usage.InputTokens
	}
	if usage.OutputTokens > 0 {
		dst.OutputTokens = usage.OutputTokens
	}
	if usage.TotalTokens > 0 {
		dst.TotalTokens = usage.TotalTokens
	} else if dst.TotalTokens == 0 {
		dst.TotalTokens = dst.InputTokens + dst.OutputTokens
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
			return &attemptFailure{Kind: failureTransient, Status: http.StatusGatewayTimeout,
				Message: "ACP runner dial timed out"}
		}
		return &attemptFailure{Kind: failureCanceled, Message: "ACP runner dial canceled"}
	}
	if errors.Is(err, errACPRunnerProof) {
		return &attemptFailure{Kind: failureCredential, Message: err.Error()}
	}
	var rpcErr *acprunner.Error
	if errors.As(err, &rpcErr) {
		if rpcErr.Code == acprunner.CodeUnauthorized || rpcErr.Code == acprunner.CodeRevoked {
			return &attemptFailure{Kind: failureCredential, Message: rpcErr.Message}
		}
		if rpcErr.Retryable {
			return &attemptFailure{Kind: failureTransient, Message: rpcErr.Message}
		}
	}
	// A runner that is down, restarting or unreachable affects its profiles;
	// the next eligible member may still serve.
	return &attemptFailure{Kind: failureTransient, Message: err.Error()}
}

// classifyACPTurnStartFailure maps a turn/start failure. The call fails before
// any prompt reaches the agent, so these failures are replay-safe: an unknown
// profile, a rejected credential generation or a missing model option
// quarantines the affected scope and the next eligible member may serve.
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
			return &attemptFailure{Kind: failureTransient, Message: rpcErr.Message}
		case acprunner.CodeLimitExceeded:
			return &attemptFailure{Kind: failureTransient, Message: rpcErr.Message}
		case acprunner.CodeCanceled:
			return &attemptFailure{Kind: failureCanceled, Message: rpcErr.Message}
		case acprunner.CodeConflict:
			return &attemptFailure{Kind: failureTransient, Message: rpcErr.Message}
		}
		if rpcErr.Retryable {
			return &attemptFailure{Kind: failureTransient, Message: rpcErr.Message}
		}
		return &attemptFailure{Kind: failureDeterministic, Status: http.StatusBadRequest, Message: rpcErr.Message}
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return canceledFailure(ctx)
	}
	return &attemptFailure{Kind: failureTransient, Message: err.Error()}
}
