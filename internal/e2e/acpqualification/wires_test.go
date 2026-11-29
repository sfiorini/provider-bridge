//go:build e2e

// Package acpqualification holds the real-agent qualification gates for ACP
// routing (stories 1A-1C and 4C).
//
// This file is the 4C wire gate. It runs the documented fixture matrix against a
// live bridge deployment and a real, pinned ACP runner, and it correlates what
// the consumer saw with the turn the bridge actually dispatched:
//
//   - /v1/responses and /v1/chat/completions, streaming and collected, on an
//     ACP-only wrapper and on a directly addressed ACP offer;
//   - /v1/messages on the same models, which must fail closed with a native 400
//     naming max_tokens while the shipping artifact has no verified per-turn
//     output cap (the approved release branch), or must truncate natively when a
//     validated cap-proof artifact is supplied with
//     PB_ACP_QUALIFY_CAP_PROVEN=1;
//   - a mixed wrapper, where the same Messages request must instead be served by
//     the eligible HTTP member with zero agent turns;
//   - count_tokens, which must never start an agent turn;
//   - one real read-only HTTP MCP tool invocation, correlated by a secret nonce
//     the FIXTURE generates at tool-call time: the nonce is never in the prompt,
//     so only a real tool execution can put it in the model's answer.
//
// Correlation is per request, not aggregate. Every request sends its own
// `X-Provider-Bridge-Request-Id`; the bridge carries that id on every line an ACP
// turn produces — `msg="acp turn dispatch"` before the RPC, `msg="acp turn
// started"` for the runner acknowledgement (runner generation and the model
// option the agent actually applied) and `msg="acp turn result"` for the single
// terminal outcome — together with the pinned runner, profile, credential
// generation and exact model option. The harness asserts, request by request,
// exactly one such chain for a served request and ZERO for every rejected,
// HTTP-served or count_tokens request, so a mock, an HTTP success or a "skipped"
// ACP member cannot satisfy the gate.
//
// The harness deliberately fails instead of skipping when it is selected with
// `go test -tags=e2e ./internal/e2e/acpqualification -run '^TestRealAgentWires$'`
// and the opt-in environment is missing: a skipped gate leaves the release
// unqualified. A package sweep skips it, so `go test -tags=e2e ./...` stays green
// on hosts without a deployment.
package acpqualification_test

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Opt-in environment. The names are stable: docs/DEPLOYMENT.md,
// docs/TESTING.md and docs/ACP-OPENCODE-QUALIFICATION.md refer to them.
const (
	envBaseURL         = "PB_ACP_QUALIFY_BASE_URL"
	envToken           = "PB_ACP_QUALIFY_TOKEN"
	envWrapper         = "PB_ACP_QUALIFY_WRAPPER"
	envSlug            = "PB_ACP_QUALIFY_SLUG"
	envMixed           = "PB_ACP_QUALIFY_MIXED"
	envHTTPModel       = "PB_ACP_QUALIFY_HTTP_MODEL"
	envModelOption     = "PB_ACP_QUALIFY_MODEL_OPTION"
	envRunnerID        = "PB_ACP_QUALIFY_RUNNER_ID"
	envProfile         = "PB_ACP_QUALIFY_PROFILE"
	envInstance        = "PB_ACP_QUALIFY_INSTANCE"
	envCredential      = "PB_ACP_QUALIFY_CREDENTIAL_VERSION"
	envWireOut         = "PB_ACP_QUALIFY_OUT"
	envBridgeLog       = "PB_ACP_QUALIFY_BRIDGE_LOG"
	envUpstreamCapture = "PB_ACP_QUALIFY_UPSTREAM_CAPTURE"
	envMCPInvocation   = "PB_ACP_QUALIFY_MCP_INVOCATION_URL"
	envMCPEvidenceTok  = "PB_ACP_QUALIFY_MCP_EVIDENCE_TOKEN"
	envMCPServer       = "PB_ACP_QUALIFY_MCP_SERVER"
	envMCPPrompt       = "PB_ACP_QUALIFY_MCP_PROMPT"
	envCapProven       = "PB_ACP_QUALIFY_CAP_PROVEN"
	envCapEvidence     = "PB_ACP_QUALIFY_CAP_EVIDENCE"
	envArtifactDigest  = "PB_ACP_QUALIFY_ARTIFACT_DIGEST"
)

// qualificationCapTokens is the Messages max_tokens of the documented fixture.
const qualificationCapTokens = 8

// qualificationOutputCap bounds the output tokens a SERVED Responses or Chat
// answer may report. An ACP profile has no verified per-turn ceiling (the reason
// Messages is gated), so the gate proves the delivered answer was small instead of
// trusting it: a fixture prompt asks for "Reply OK", and an answer above this bound
// means the gate cannot claim a bounded turn.
const qualificationOutputCap = qualificationCapTokens

// wiresEnv is the validated deployment and correlation configuration.
type wiresEnv struct {
	BaseURL          string
	Token            string
	Wrapper          string
	Slug             string
	Mixed            string
	HTTPModel        string
	ModelOption      string
	RunnerID         string
	Profile          string
	Instance         string
	Credential       uint64
	OutDir           string
	BridgeLog        string
	UpstreamCapture  string
	MCPInvocation    string
	MCPEvidenceToken string
	MCPServer        string
	MCPPrompt        string
	CapProven        bool
	CapEvidence      string
	ArtifactDigest   string
}

// TestRealAgentWires runs the 4C wire matrix against the configured deployment.
func TestRealAgentWires(t *testing.T) {
	cfg := requireWiresEnv(t)
	client := &http.Client{Timeout: 3 * time.Minute}
	harness := &acpWireHarness{t: t, cfg: cfg, client: client}

	var records []acpWireCase
	publicTargets := []struct {
		label string
		model string
	}{{"wrapper", cfg.Wrapper}, {"direct-slug", cfg.Slug}}

	// --- Responses: ACP-only wrapper and direct offer, both modes -------------
	responsesBody := func(model string, stream bool) []byte {
		payload := map[string]any{"model": model, "store": false, "input": "Reply OK"}
		if stream {
			payload["stream"] = true
		}
		encoded, _ := json.Marshal(payload)
		return encoded
	}
	for _, target := range publicTargets {
		for _, stream := range []bool{false, true} {
			record := harness.post("/v1/responses", target.label, target.model, stream, responsesBody(target.model, stream))
			records = append(records, record)
			if record.Status != http.StatusOK {
				t.Fatalf("responses model=%s stream=%v status = %d, want 200 (body=%s)",
					target.label, stream, record.Status, record.Body)
			}
			harness.requirePublicModel(record, target.model)
			harness.requireNoOfferLeak(record)
			if stream {
				harness.requireResponsesStream(record, target.model)
			} else {
				harness.requireCompletedResponse(record, target.model)
			}
			// The profile has no verified per-turn ceiling, so the gate proves the
			// ANSWER the consumer received stayed inside the qualification bound.
			harness.requireMeasuredOutputCap(record, measuredResponsesUsage(record))
		}
	}

	// --- Chat Completions: ACP-only wrapper and direct offer, both modes ------
	chatBody := func(model string, stream bool) []byte {
		payload := map[string]any{"model": model,
			"messages": []map[string]any{{"role": "user", "content": "Reply OK"}}}
		if stream {
			payload["stream"] = true
			// Ask for usage so the usage-only final chunk is exercised.
			payload["stream_options"] = map[string]any{"include_usage": true}
		}
		encoded, _ := json.Marshal(payload)
		return encoded
	}
	for _, target := range publicTargets {
		for _, stream := range []bool{false, true} {
			record := harness.post("/v1/chat/completions", target.label, target.model, stream, chatBody(target.model, stream))
			records = append(records, record)
			if record.Status != http.StatusOK {
				t.Fatalf("chat model=%s (%s) stream=%v status = %d, want 200 (body=%s)",
					target.model, target.label, stream, record.Status, record.Body)
			}
			harness.requirePublicModel(record, target.model)
			harness.requireNoOfferLeak(record)
			if stream {
				harness.requireChatStream(record, target.model)
			} else {
				harness.requireChatCompletion(record, target.model)
			}
			// Same rule on the Chat wire: the delivered completion tokens are
			// measured and inside the qualification bound.
			harness.requireMeasuredOutputCap(record, measuredChatUsage(record))
		}
	}

	// --- Messages: gated on the shipping-artifact cap proof -------------------
	messagesBody := func(model string, stream bool) []byte {
		payload := map[string]any{
			"model":      model,
			"max_tokens": qualificationCapTokens,
			"messages":   []map[string]any{{"role": "user", "content": "Count upward until stopped"}},
		}
		if stream {
			payload["stream"] = true
		}
		encoded, _ := json.Marshal(payload)
		return encoded
	}
	for _, target := range publicTargets {
		for _, stream := range []bool{false, true} {
			record := harness.post("/v1/messages", target.label, target.model, stream, messagesBody(target.model, stream))
			records = append(records, record)
			if cfg.CapProven {
				harness.requireMessagesTruncation(record, target.model, stream)
				continue
			}
			harness.requireMessagesCapRejection(record, target.label, stream)
		}
	}

	// --- Mixed wrapper: the eligible HTTP member serves Messages --------------
	// The wire is validated natively here: a 200 alone would accept any payload,
	// including a truncated stream or a fabricated all-zero usage.
	for _, stream := range []bool{false, true} {
		record := harness.post("/v1/messages", "mixed", cfg.Mixed, stream, messagesBody(cfg.Mixed, stream))
		records = append(records, record)
		harness.requireMessagesNative(record, cfg.Mixed)
		harness.requireNoOfferLeak(record)
	}

	// The ordinary HTTP Messages branch must keep working beside ACP.
	for _, stream := range []bool{false, true} {
		record := harness.post("/v1/messages", "http", cfg.HTTPModel, stream, messagesBody(cfg.HTTPModel, stream))
		records = append(records, record)
		harness.requireMessagesNative(record, cfg.HTTPModel)
	}

	// --- LIVE REJECTIONS: refused before any agent turn or upstream work ------
	// A Responses request that omits `store` (API default true) needs storage
	// semantics an ACP turn cannot provide: the wrapper must refuse it natively
	// instead of silently running an agent turn.
	for _, target := range publicTargets {
		body, _ := json.Marshal(map[string]any{"model": target.model, "input": "Reply OK"})
		record := harness.post("/v1/responses", target.label, target.model, false, body)
		record.ExpectNoTurn = true
		record.Note = "live rejection: store=true (omitted) has no ACP storage semantics"
		records = append(records, record)
		if record.Status != http.StatusBadRequest {
			t.Fatalf("responses model=%s (%s) without store status = %d, want a native 400 (body=%s)",
				target.model, target.label, record.Status, record.Body)
		}
		if !strings.Contains(strings.ToLower(record.Body), "storage") {
			t.Fatalf("responses model=%s (%s) rejection must name the unsupported storage semantics (body=%s)",
				target.model, target.label, record.Body)
		}
	}

	// --- LIVE REJECTIONS: unsupported features, before any agent turn ---------
	// Every one of these is a request an ordinary coding client sends. An ACP
	// wrapper must refuse the ones its profile cannot represent with a native
	// 400 naming the field — never silently drop the field and answer a
	// DIFFERENT request — and must start zero turns and zero upstream work.
	responsesTool := map[string]any{
		"type": "function", "name": "lookup",
		"parameters": map[string]any{"type": "object", "properties": map[string]any{}},
	}
	chatTool := map[string]any{"type": "function", "function": map[string]any{"name": "lookup"}}
	chatToolCall := map[string]any{
		"id": "call_1", "type": "function",
		"function": map[string]any{"name": "lookup", "arguments": "{}"},
	}
	rejections := []struct {
		name     string
		endpoint string
		body     map[string]any
		want     string
	}{
		{
			name: "responses-tools", endpoint: "/v1/responses", want: "tool",
			body: map[string]any{"model": cfg.Wrapper, "store": false, "input": "Reply OK",
				"tools": []any{responsesTool}},
		},
		{
			name: "responses-system-instructions", endpoint: "/v1/responses", want: "instruction",
			body: map[string]any{"model": cfg.Wrapper, "store": false, "input": "Reply OK",
				"instructions": "You are a terse assistant."},
		},
		{
			name: "responses-continuation", endpoint: "/v1/responses", want: "continuation",
			body: map[string]any{"model": cfg.Wrapper, "store": false, "input": "Reply OK",
				"previous_response_id": "resp_remote_0001"},
		},
		{
			name: "chat-system-role", endpoint: "/v1/chat/completions", want: "system",
			body: map[string]any{"model": cfg.Wrapper, "messages": []any{
				map[string]any{"role": "system", "content": "You are a terse assistant."},
				map[string]any{"role": "user", "content": "Reply OK"},
			}},
		},
		{
			name: "chat-tools", endpoint: "/v1/chat/completions", want: "tool",
			body: map[string]any{"model": cfg.Wrapper, "messages": []any{
				map[string]any{"role": "user", "content": "Reply OK"},
			}, "tools": []any{chatTool}},
		},
		{
			name: "chat-tool-history", endpoint: "/v1/chat/completions", want: "conversation history",
			body: map[string]any{"model": cfg.Wrapper, "messages": []any{
				map[string]any{"role": "user", "content": "look it up"},
				map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{chatToolCall}},
				map[string]any{"role": "tool", "tool_call_id": "call_1", "content": "42"},
			}},
		},
		{
			// An explicit output ceiling is a per-turn token cap. The pinned profile
			// has no verified enforcement of one, so the field must be REFUSED by
			// name before any agent turn — never silently ignored, because ignoring
			// it would answer a different request than the caller sent.
			name: "responses-max-output-tokens", endpoint: "/v1/responses", want: "max_output_tokens",
			body: map[string]any{"model": cfg.Wrapper, "store": false, "input": "Reply OK",
				"max_output_tokens": qualificationOutputCap},
		},
		{
			name: "chat-max-completion-tokens", endpoint: "/v1/chat/completions", want: "max_completion_tokens",
			body: map[string]any{"model": cfg.Wrapper,
				"messages":              []any{map[string]any{"role": "user", "content": "Reply OK"}},
				"max_completion_tokens": qualificationOutputCap},
		},
		{
			name: "chat-max-tokens", endpoint: "/v1/chat/completions", want: "max_tokens",
			body: map[string]any{"model": cfg.Wrapper,
				"messages":   []any{map[string]any{"role": "user", "content": "Reply OK"}},
				"max_tokens": qualificationOutputCap},
		},
	}
	for _, rejection := range rejections {
		encoded, err := json.Marshal(rejection.body)
		if err != nil {
			t.Fatalf("encode %s fixture: %v", rejection.name, err)
		}
		record := harness.post(rejection.endpoint, rejection.name, cfg.Wrapper, false, encoded)
		record.ExpectNoTurn = true
		record.Note = "live rejection: " + rejection.name
		records = append(records, record)
		if record.Status != http.StatusBadRequest {
			t.Fatalf("%s status = %d, want a native 400 (body=%s)", rejection.name, record.Status, record.Body)
		}
		if !strings.Contains(strings.ToLower(record.Body), rejection.want) {
			t.Fatalf("%s rejection must name %q (body=%s)", rejection.name, rejection.want, record.Body)
		}
		// Naming the field is not enough: the consumer must receive ITS protocol's
		// error envelope, the only shape it can parse as a rejection.
		harness.requireNativeErrorEnvelope(record)
	}

	// --- count_tokens never starts an agent turn ------------------------------
	{
		body := []byte(fmt.Sprintf(`{"model":%q,"max_tokens":%d,"messages":[{"role":"user","content":"hello"}]}`,
			cfg.Wrapper, qualificationCapTokens))
		record := harness.post("/v1/messages/count_tokens", "wrapper", cfg.Wrapper, false, body)
		records = append(records, record)
		if record.Status != http.StatusOK {
			t.Fatalf("count_tokens status = %d, want 200 (body=%s)", record.Status, record.Body)
		}
		if !strings.Contains(record.Body, "input_tokens") {
			t.Fatalf("count_tokens response missing the estimate (body=%s)", record.Body)
		}
	}

	// --- One real read-only MCP tool invocation, correlated by nonce ----------
	nonceRecord, nonce := harness.requireMCPNonce(cfg)
	records = append(records, nonceRecord)

	// --- Correlate the consumer wire with the turns the bridge dispatched -----
	turns := harness.requireDispatches(cfg, records)

	harness.writeSummary(records, turns, nonce)
}

// qualifiedUpstreamPair splits the qualified model option into the upstream
// provider and model the gate expects the agent to have used. The option must be
// in "provider/model" form: a bare name cannot be checked against independent
// upstream evidence.
func qualifiedUpstreamPair(modelOption string) (provider, model string, ok bool) {
	trimmed := strings.TrimSpace(modelOption)
	index := strings.Index(trimmed, "/")
	if index <= 0 || index == len(trimmed)-1 {
		return "", "", false
	}
	return trimmed[:index], trimmed[index+1:], true
}

// samePath reports whether two configured paths resolve to the same file.
func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	absA, errA := filepath.Abs(a)
	absB, errB := filepath.Abs(b)
	return errA == nil && errB == nil && absA == absB
}

// requireWiresEnv validates the opt-in environment. A missing coordinate fails
// when the test was explicitly selected and skips only during a package sweep.
func requireWiresEnv(t *testing.T) wiresEnv {
	t.Helper()
	cfg := wiresEnv{
		BaseURL:          strings.TrimRight(strings.TrimSpace(os.Getenv(envBaseURL)), "/"),
		Token:            strings.TrimSpace(os.Getenv(envToken)),
		Wrapper:          strings.TrimSpace(os.Getenv(envWrapper)),
		Slug:             strings.TrimSpace(os.Getenv(envSlug)),
		Mixed:            strings.TrimSpace(os.Getenv(envMixed)),
		HTTPModel:        strings.TrimSpace(os.Getenv(envHTTPModel)),
		ModelOption:      strings.TrimSpace(os.Getenv(envModelOption)),
		RunnerID:         strings.TrimSpace(os.Getenv(envRunnerID)),
		Profile:          strings.TrimSpace(os.Getenv(envProfile)),
		Instance:         strings.TrimSpace(os.Getenv(envInstance)),
		BridgeLog:        strings.TrimSpace(os.Getenv(envBridgeLog)),
		UpstreamCapture:  strings.TrimSpace(os.Getenv(envUpstreamCapture)),
		MCPInvocation:    strings.TrimSpace(os.Getenv(envMCPInvocation)),
		MCPEvidenceToken: strings.TrimSpace(os.Getenv(envMCPEvidenceTok)),
		MCPServer:        strings.TrimSpace(os.Getenv(envMCPServer)),
		MCPPrompt:        os.Getenv(envMCPPrompt),
		CapProven:        os.Getenv(envCapProven) == "1",
		CapEvidence:      strings.TrimSpace(os.Getenv(envCapEvidence)),
		ArtifactDigest:   strings.TrimSpace(os.Getenv(envArtifactDigest)),
	}

	required := map[string]string{
		envBaseURL:         cfg.BaseURL,
		envToken:           cfg.Token,
		envWrapper:         cfg.Wrapper,
		envSlug:            cfg.Slug,
		envMixed:           cfg.Mixed,
		envHTTPModel:       cfg.HTTPModel,
		envModelOption:     cfg.ModelOption,
		envRunnerID:        cfg.RunnerID,
		envProfile:         cfg.Profile,
		envInstance:        cfg.Instance,
		envCredential:      strings.TrimSpace(os.Getenv(envCredential)),
		envBridgeLog:       cfg.BridgeLog,
		envUpstreamCapture: cfg.UpstreamCapture,
		envMCPInvocation:   cfg.MCPInvocation,
		envMCPEvidenceTok:  cfg.MCPEvidenceToken,
		envMCPServer:       cfg.MCPServer,
		envMCPPrompt:       cfg.MCPPrompt,
	}
	var missing []string
	for name, value := range required {
		if value == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		message := fmt.Sprintf("ACP wire qualification is opt-in, but %s is unset; see "+
			"internal/e2e/acpqualification/wires_test.go and docs/ACP-OPENCODE-QUALIFICATION.md", strings.Join(missing, ", "))
		if explicitlySelected(t) {
			t.Fatalf("%s was explicitly selected. %s", t.Name(), message)
		}
		t.Skipf("qualification deployment absent (package sweep): %s", message)
	}
	if samePath(cfg.UpstreamCapture, cfg.BridgeLog) {
		t.Fatalf("%s must NOT be the bridge log: the upstream capture is INDEPENDENT evidence of "+
			"which provider/model served each request, so it cannot be written by the bridge", envUpstreamCapture)
	}
	if _, _, ok := qualifiedUpstreamPair(cfg.ModelOption); !ok {
		t.Fatalf("%s must name the qualified upstream as provider/model so the independent capture can be "+
			"checked against it (got %q)", envModelOption, cfg.ModelOption)
	}
	if len(cfg.MCPEvidenceToken) < 16 {
		t.Fatalf("%s must be the evidence bearer token (at least 16 characters): the invocation log is the "+
			"gate's independent proof and must not be readable from the agent's network position", envMCPEvidenceTok)
	}
	if strings.Contains(cfg.MCPPrompt, "{nonce}") {
		t.Fatalf("%s must NOT contain a nonce placeholder: the tool result must be a secret the "+
			"fixture generates at call time, so echoing it can only prove a real invocation", envMCPPrompt)
	}
	version, err := strconv.ParseUint(strings.TrimSpace(os.Getenv(envCredential)), 10, 64)
	if err != nil || version == 0 {
		t.Fatalf("%s must be the positive credential version the runner holds", envCredential)
	}
	cfg.Credential = version

	cfg.OutDir = strings.TrimSpace(os.Getenv(envWireOut))
	if cfg.OutDir == "" {
		cfg.OutDir = t.TempDir()
	}
	if err := os.MkdirAll(cfg.OutDir, 0o755); err != nil {
		t.Fatalf("create evidence directory: %v", err)
	}
	if cfg.CapProven {
		requireCapProof(t, cfg)
	}
	return cfg
}

// capProof is the artifact evidence that alone may enable ACP Messages.
type capProof struct {
	Artifact       string `json:"artifact"`
	ArtifactDigest string `json:"artifact_digest"`
	Cases          []struct {
		Model                string `json:"model"`
		RequestedMaxTokens   int    `json:"requested_max_tokens"`
		ObservedOutputTokens int    `json:"observed_output_tokens"`
		StopReason           string `json:"stop_reason"`
		Truncated            bool   `json:"truncated"`
	} `json:"cases"`
}

// requireCapProof validates the artifact evidence behind PB_ACP_QUALIFY_CAP_PROVEN.
// The flag alone never enables Messages: the proof must name the shipping
// artifact digest and record a real truncation at the fixture cap.
func requireCapProof(t *testing.T, cfg wiresEnv) {
	t.Helper()
	if cfg.CapEvidence == "" || cfg.ArtifactDigest == "" {
		t.Fatalf("%s=1 requires %s and %s: an environment flag alone is not cap evidence",
			envCapProven, envCapEvidence, envArtifactDigest)
	}
	payload, err := os.ReadFile(cfg.CapEvidence)
	if err != nil {
		t.Fatalf("read cap evidence %s: %v", cfg.CapEvidence, err)
	}
	var proof capProof
	if err := json.Unmarshal(payload, &proof); err != nil {
		t.Fatalf("decode cap evidence: %v", err)
	}
	if strings.TrimSpace(proof.Artifact) == "" {
		t.Fatal("cap evidence does not name the artifact it was captured on")
	}
	if proof.ArtifactDigest != cfg.ArtifactDigest {
		t.Fatalf("cap evidence artifact digest %q does not match %s=%q",
			proof.ArtifactDigest, envArtifactDigest, cfg.ArtifactDigest)
	}
	for _, testCase := range proof.Cases {
		if testCase.RequestedMaxTokens != qualificationCapTokens || !testCase.Truncated ||
			testCase.StopReason != "max_tokens" {
			continue
		}
		if testCase.ObservedOutputTokens <= 0 || testCase.ObservedOutputTokens > testCase.RequestedMaxTokens {
			t.Fatalf("cap evidence case observed %d output tokens under a %d cap, want 1..%d",
				testCase.ObservedOutputTokens, testCase.RequestedMaxTokens, testCase.RequestedMaxTokens)
		}
		return
	}
	t.Fatalf("cap evidence does not record a real truncation at the fixture cap of %d max_tokens "+
		"(need requested_max_tokens=%d, truncated=true, stop_reason=max_tokens, observed_output_tokens<=%d)",
		qualificationCapTokens, qualificationCapTokens, qualificationCapTokens)
}

// acpWireCase is one recorded request/response pair.
type acpWireCase struct {
	Name     string `json:"name"`
	Endpoint string `json:"endpoint"`
	Model    string `json:"model"`
	// RequestID is the correlation id sent with this request. The bridge logs it
	// on every line the request's ACP turn produces, so the gate can prove which
	// requests started a turn - and that a rejected request started none.
	RequestID   string          `json:"request_id"`
	Streaming   bool            `json:"streaming"`
	Request     json.RawMessage `json:"request"`
	Status      int             `json:"status"`
	ContentType string          `json:"content_type"`
	// Body is the redacted response payload (SSE frames are kept verbatim
	// except for the bearer token, which never appears in a body).
	Body string `json:"body"`
	// Note records what this case is supposed to prove.
	Note string `json:"note"`
	// ExpectNoTurn marks a LIVE REJECTION fixture: the bridge must refuse the
	// request before any agent turn and before any upstream generation request.
	ExpectNoTurn bool `json:"expect_no_turn,omitempty"`
}

// gateT is the part of *testing.T the assertions use. It is an interface so a
// self-test can run an assertion against a recorder and REQUIRE it to fail: a
// gate assertion that never fails is worse than no assertion at all.
type gateT interface {
	Helper()
	Fatalf(format string, args ...any)
	Logf(format string, args ...any)
}

// acpWireHarness performs and records the qualification requests.
type acpWireHarness struct {
	t      gateT
	cfg    wiresEnv
	client *http.Client
}

// post performs one request and records the redacted exchange.
func (h *acpWireHarness) post(endpoint, label, model string, stream bool, body []byte) acpWireCase {
	h.t.Helper()
	requestID := newWireRequestID()
	// Every fixture body carries its own correlation marker in the prompt. The
	// marker travels consumer request → agent prompt → upstream request, so the
	// INDEPENDENT capture can attribute an upstream generation to exactly this
	// request without trusting the bridge's log.
	tagged, err := withCorrelationMarker(body, requestID)
	if err != nil {
		h.t.Fatalf("tag %s body with the correlation marker: %v (body=%s)", endpoint, err, body)
	}
	body = tagged
	request, err := http.NewRequest(http.MethodPost, h.cfg.BaseURL+endpoint, bytes.NewReader(body))
	if err != nil {
		h.t.Fatalf("build %s request: %v", endpoint, err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+h.cfg.Token)
	request.Header.Set(wireCorrelationHeader, requestID)
	if stream {
		request.Header.Set("Accept", "text/event-stream")
	}
	response, err := h.client.Do(request)
	if err != nil {
		h.t.Fatalf("%s %s request failed: %v", endpoint, label, err)
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	if err != nil {
		h.t.Fatalf("%s %s read body: %v", endpoint, label, err)
	}

	record := acpWireCase{
		Name:        fmt.Sprintf("%s/%s", strings.TrimPrefix(endpoint, "/v1/"), label),
		Endpoint:    endpoint,
		RequestID:   requestID,
		Model:       model,
		Streaming:   stream,
		Request:     json.RawMessage(body),
		Status:      response.StatusCode,
		ContentType: response.Header.Get("Content-Type"),
		Body:        redactToken(string(payload), h.cfg.Token),
		Note:        wireCaseNote(endpoint, stream),
	}
	encoded, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		h.t.Fatalf("encode evidence: %v", err)
	}
	name := strings.ReplaceAll(record.Name, "/", "-")
	if stream {
		name += "-stream"
	}
	path := filepath.Join(h.cfg.OutDir, name+".json")
	if err := os.WriteFile(path, encoded, 0o644); err != nil {
		h.t.Fatalf("write evidence %s: %v", path, err)
	}
	return record
}

// ============================================================================
// Wire assertions
// ============================================================================

// requirePublicModel asserts the response reports the requested public identity.
func (h *acpWireHarness) requirePublicModel(record acpWireCase, model string) {
	h.t.Helper()
	if !strings.Contains(record.Body, fmt.Sprintf(`"model":%q`, model)) {
		h.t.Fatalf("%s did not report the public model %q (body=%s)", record.Name, model, record.Body)
	}
}

// requireNoOfferLeak asserts the internal offer/model option never reaches the
// consumer wire.
func (h *acpWireHarness) requireNoOfferLeak(record acpWireCase) {
	h.t.Helper()
	if h.cfg.ModelOption != "" && strings.Contains(record.Body, h.cfg.ModelOption) {
		h.t.Fatalf("%s leaked the internal model option %q (body=%s)", record.Name, h.cfg.ModelOption, record.Body)
	}
}

// requireCompletedResponse asserts a collected Response completed with typed
// output_text content.
func (h *acpWireHarness) requireCompletedResponse(record acpWireCase, model string) {
	h.t.Helper()
	var response struct {
		ID         string `json:"id"`
		Object     string `json:"object"`
		Status     string `json:"status"`
		Model      string `json:"model"`
		OutputText string `json:"output_text"`
		Output     []struct {
			ID      string `json:"id"`
			Type    string `json:"type"`
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"output"`
	}
	if err := json.Unmarshal([]byte(record.Body), &response); err != nil {
		h.t.Fatalf("%s is not JSON: %v (body=%s)", record.Name, err, record.Body)
	}
	if response.Status != "completed" {
		h.t.Fatalf("%s status = %q, want completed (body=%s)", record.Name, response.Status, record.Body)
	}
	if response.Model != model {
		h.t.Fatalf("%s model = %q, want %q", record.Name, response.Model, model)
	}
	if !strings.HasPrefix(response.ID, "resp_") {
		h.t.Fatalf("%s response id = %q, want the Responses id type resp_… (body=%s)", record.Name, response.ID, record.Body)
	}
	if response.Object != "response" {
		h.t.Fatalf("%s object = %q, want response", record.Name, response.Object)
	}
	if len(response.Output) == 0 {
		h.t.Fatalf("%s has no output items (body=%s)", record.Name, record.Body)
	}
	var text string
	for _, item := range response.Output {
		if item.ID == "" {
			h.t.Fatalf("%s output item %q has no id (body=%s)", record.Name, item.Type, record.Body)
		}
		if item.Type != "message" {
			continue
		}
		if item.Role != "assistant" {
			h.t.Fatalf("%s output message role = %q, want assistant", record.Name, item.Role)
		}
		for _, part := range item.Content {
			if part.Type != "output_text" {
				h.t.Fatalf("%s output part type = %q, want output_text (body=%s)", record.Name, part.Type, record.Body)
			}
			text += part.Text
		}
	}
	if text == "" {
		h.t.Fatalf("%s produced no output_text (body=%s)", record.Name, record.Body)
	}
	if response.OutputText != text {
		h.t.Fatalf("%s output_text = %q, want the concatenated parts %q", record.Name, response.OutputText, text)
	}
	// A usage object the wire actually carried must stay inside the qualification
	// bound; an ABSENT one is reported by requireMeasuredOutputCap, which the live
	// gate calls for the cases whose answer must be bounded.
	h.requireOutputWithinCap(record, "collected usage.output_tokens", measuredResponsesUsage(record))
}

// sseFrame is one parsed SSE frame.
type sseFrame struct {
	Event string
	Data  string
}

// parseSSE splits an SSE body into frames, preserving order.
func parseSSE(t gateT, body string) []sseFrame {
	t.Helper()
	var frames []sseFrame
	for _, block := range strings.Split(body, "\n\n") {
		block = strings.TrimSpace(block)
		if block == "" {
			continue
		}
		frame := sseFrame{}
		for _, line := range strings.Split(block, "\n") {
			switch {
			case strings.HasPrefix(line, "event:"):
				frame.Event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			case strings.HasPrefix(line, "data:"):
				data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				if frame.Data == "" {
					frame.Data = data
				} else {
					frame.Data += "\n" + data
				}
			}
		}
		if frame.Event == "" && frame.Data == "" {
			continue
		}
		frames = append(frames, frame)
	}
	return frames
}

// decodeFrame decodes an SSE frame's JSON data.
func decodeFrame(t gateT, frame sseFrame) map[string]any {
	t.Helper()
	if frame.Data == "" || frame.Data == "[DONE]" {
		return nil
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(frame.Data), &payload); err != nil {
		t.Fatalf("decode SSE frame %q data %q: %v", frame.Event, frame.Data, err)
	}
	return payload
}

// requireResponsesStream asserts the exact Responses lifecycle, typed event by
// typed event: one created, one in_progress after it, then the item and content
// part lifecycle before the deltas, deltas that add up to the terminal
// output_text, a done event for the text AND for the part carrying the complete
// text, and exactly one successful terminal as the last frame.
func (h *acpWireHarness) requireResponsesStream(record acpWireCase, model string) {
	h.t.Helper()
	frames := parseSSE(h.t, record.Body)
	if len(frames) == 0 {
		h.t.Fatalf("%s is not an SSE stream (body=%s)", record.Name, record.Body)
	}
	counts := map[string]int{}
	var order []string
	var deltas strings.Builder
	var terminal map[string]any
	var terminalIndex int
	// createdID is the response id the stream OPENED with. The terminal must name
	// the same response: a terminal for another response is not this request's.
	var createdID string
	var partAdded, partDone *contentPartFrame
	var textDone string
	var itemDone *outputItemFrame
	var itemAddedID, itemDoneID string
	var eventItemID string
	var eventOutputIndex = -1
	var eventContentIndex = -1
	sequences := make([]int, 0, len(frames))
	sequenceMissing := false
	for index, frame := range frames {
		payload := decodeFrame(h.t, frame)
		event := frame.Event
		if event == "" && payload != nil {
			if typ, ok := payload["type"].(string); ok {
				event = typ
			}
		}
		// Typed events: the payload must name itself. A frame whose type
		// disagrees with its event name is a protocol bug, not a variant.
		if payload != nil {
			if typ, _ := payload["type"].(string); typ != "" && typ != event {
				h.t.Fatalf("%s frame event %q carries type %q (data=%s)", record.Name, event, typ, frame.Data)
			}
		}
		counts[event]++
		order = append(order, event)
		// Concrete item coordinates: every event that names an item must name
		// the SAME item the lifecycle opened, at the same output/content index.
		if payload != nil {
			if itemID, ok := payload["item_id"].(string); ok && itemID != "" {
				if eventItemID == "" {
					eventItemID = itemID
				} else if eventItemID != itemID {
					h.t.Fatalf("%s events name different items (%q then %q): one output item per turn (%v)",
						record.Name, eventItemID, itemID, order)
				}
			}
			if outputIndex, ok := payload["output_index"].(float64); ok {
				if eventOutputIndex == -1 {
					eventOutputIndex = int(outputIndex)
				} else if eventOutputIndex != int(outputIndex) {
					h.t.Fatalf("%s changed output_index from %d to %d (%v)",
						record.Name, eventOutputIndex, int(outputIndex), order)
				}
			}
			if contentIndex, ok := payload["content_index"].(float64); ok {
				if eventContentIndex == -1 {
					eventContentIndex = int(contentIndex)
				} else if eventContentIndex != int(contentIndex) {
					h.t.Fatalf("%s changed content_index from %d to %d (%v)",
						record.Name, eventContentIndex, int(contentIndex), order)
				}
			}
			if rawSequence, ok := payload["sequence_number"]; ok {
				sequence, isNumber := rawSequence.(float64)
				if !isNumber {
					h.t.Fatalf("%s sequence_number = %v, want a number", record.Name, rawSequence)
				}
				sequences = append(sequences, int(sequence))
			} else {
				sequenceMissing = true
			}
		}
		switch event {
		case "response.created":
			if raw, ok := payload["response"].(map[string]any); ok {
				createdID, _ = raw["id"].(string)
			}
			if createdID == "" {
				h.t.Fatalf("%s response.created carries no response id (%v)", record.Name, order)
			}
		case "response.output_item.added":
			item := &outputItemFrame{}
			if raw, ok := payload["item"].(map[string]any); ok {
				item.Type, _ = raw["type"].(string)
				item.ID, _ = raw["id"].(string)
			}
			itemAddedID = item.ID
			if itemAddedID == "" {
				h.t.Fatalf("%s output_item.added carries no item id (%v)", record.Name, order)
			}
		case "response.output_text.delta":
			delta, _ := payload["delta"].(string)
			deltas.WriteString(delta)
		case "response.output_text.done":
			textDone, _ = payload["text"].(string)
		case "response.content_part.added", "response.content_part.done":
			part := &contentPartFrame{}
			if raw, ok := payload["part"].(map[string]any); ok {
				part.Type, _ = raw["type"].(string)
				part.Text, _ = raw["text"].(string)
			}
			if event == "response.content_part.added" {
				partAdded = part
			} else {
				partDone = part
			}
		case "response.output_item.done":
			item := &outputItemFrame{}
			if raw, ok := payload["item"].(map[string]any); ok {
				item.Type, _ = raw["type"].(string)
				item.Status, _ = raw["status"].(string)
				item.ID, _ = raw["id"].(string)
				if content, ok := raw["content"].([]any); ok {
					for _, entry := range content {
						part, _ := entry.(map[string]any)
						text, _ := part["text"].(string)
						item.Text += text
					}
				}
			}
			itemDone = item
		case "response.completed", "response.incomplete", "response.failed":
			if terminal != nil {
				h.t.Fatalf("%s emitted more than one terminal (%v)", record.Name, order)
			}
			terminal = payload
			terminalIndex = index
		}
	}
	if counts["response.created"] != 1 {
		h.t.Fatalf("%s created frames = %d, want 1 (%v)", record.Name, counts["response.created"], order)
	}
	if counts["response.in_progress"] != 1 {
		h.t.Fatalf("%s in_progress frames = %d, want 1 (%v)", record.Name, counts["response.in_progress"], order)
	}
	if order[0] != "response.created" {
		h.t.Fatalf("%s first frame = %q, want response.created (%v)", record.Name, order[0], order)
	}
	// Typed lifecycle positions, in the order the Responses contract defines.
	positions := map[string]int{}
	for _, event := range []string{
		"response.created",
		"response.in_progress",
		"response.output_item.added",
		"response.content_part.added",
		"response.output_text.delta",
		"response.output_text.done",
		"response.content_part.done",
		"response.output_item.done",
		"response.completed",
	} {
		position := indexOf(order, event)
		if position < 0 {
			h.t.Fatalf("%s is missing %q (%v)", record.Name, event, order)
		}
		positions[event] = position
	}
	previous := -1
	for _, event := range []string{
		"response.created",
		"response.in_progress",
		"response.output_item.added",
		"response.content_part.added",
		"response.output_text.delta",
		"response.output_text.done",
		"response.content_part.done",
		"response.output_item.done",
		"response.completed",
	} {
		if positions[event] <= previous {
			h.t.Fatalf("%s emitted %q out of order (%v)", record.Name, event, order)
		}
		previous = positions[event]
	}
	if counts["response.output_item.added"] != 1 {
		h.t.Fatalf("%s output_item.added frames = %d, want 1 (%v)",
			record.Name, counts["response.output_item.added"], order)
	}
	itemDoneID = ""
	if itemDone != nil {
		itemDoneID = itemDone.ID
	}
	if itemDoneID == "" || itemDoneID != itemAddedID {
		h.t.Fatalf("%s output_item.done id = %q, want the added item %q", record.Name, itemDoneID, itemAddedID)
	}
	if eventItemID != "" && eventItemID != itemAddedID {
		h.t.Fatalf("%s events name item %q, want the added item %q", record.Name, eventItemID, itemAddedID)
	}
	if !sequenceMissing {
		for position := 1; position < len(sequences); position++ {
			if sequences[position] <= sequences[position-1] {
				h.t.Fatalf("%s sequence_number is not strictly increasing at frame %d (%v)",
					record.Name, position, sequences)
			}
		}
	}
	if counts["response.content_part.added"] != 1 || counts["response.content_part.done"] != 1 {
		h.t.Fatalf("%s content_part added/done = %d/%d, want 1/1 (%v)",
			record.Name, counts["response.content_part.added"], counts["response.content_part.done"], order)
	}
	if counts["response.output_text.done"] != 1 || counts["response.output_item.done"] != 1 {
		h.t.Fatalf("%s output_text.done/output_item.done = %d/%d, want 1/1 (%v)",
			record.Name, counts["response.output_text.done"], counts["response.output_item.done"], order)
	}
	if partAdded == nil || partAdded.Type != "output_text" {
		h.t.Fatalf("%s content_part.added = %+v, want an output_text part", record.Name, partAdded)
	}
	if partDone == nil || partDone.Type != "output_text" {
		h.t.Fatalf("%s content_part.done = %+v, want an output_text part", record.Name, partDone)
	}
	if partDone.Text != deltas.String() {
		h.t.Fatalf("%s content_part.done text = %q, want the complete %q", record.Name, partDone.Text, deltas.String())
	}
	if textDone != deltas.String() {
		h.t.Fatalf("%s output_text.done text = %q, want the complete %q", record.Name, textDone, deltas.String())
	}
	if itemDone == nil || itemDone.Type != "message" || itemDone.Status != "completed" {
		h.t.Fatalf("%s output_item.done = %+v, want a completed message item", record.Name, itemDone)
	}
	if itemDone.Text != deltas.String() {
		h.t.Fatalf("%s output_item.done content = %q, want the complete %q", record.Name, itemDone.Text, deltas.String())
	}
	if terminal == nil {
		h.t.Fatalf("%s ended without a terminal event (%v)", record.Name, order)
	}
	if counts["response.failed"] != 0 {
		h.t.Fatalf("%s failed (%v): %s", record.Name, order, record.Body)
	}
	if counts["response.completed"] != 1 {
		h.t.Fatalf("%s completed frames = %d, want 1 (%v)", record.Name, counts["response.completed"], order)
	}
	response, _ := terminal["response"].(map[string]any)
	if response == nil {
		h.t.Fatalf("%s terminal has no response object (data=%s)", record.Name, terminal["type"])
	}
	if response["model"] != model {
		h.t.Fatalf("%s terminal model = %v, want %q", record.Name, response["model"], model)
	}
	if response["status"] != "completed" {
		h.t.Fatalf("%s terminal status = %v, want completed", record.Name, response["status"])
	}
	if id, _ := response["id"].(string); !strings.HasPrefix(id, "resp_") {
		h.t.Fatalf("%s terminal response id = %q, want the Responses id type resp_…", record.Name, id)
	}
	if id, _ := response["id"].(string); createdID != "" && id != createdID {
		h.t.Fatalf("%s terminal names response %q, want the created %q: the terminal must be THIS request's response",
			record.Name, id, createdID)
	}
	outputText, _ := response["output_text"].(string)
	if outputText != deltas.String() {
		h.t.Fatalf("%s terminal output_text = %q, want the deltas %q", record.Name, outputText, deltas.String())
	}
	if terminalIndex != len(frames)-1 {
		h.t.Fatalf("%s emitted frames after the terminal: %v", record.Name, order[terminalIndex+1:])
	}
	h.requireOutputWithinCap(record, "terminal response.usage.output_tokens", measuredResponsesUsage(record))
}

// contentPartFrame is the part carried by a content_part event.
type contentPartFrame struct {
	Type string
	Text string
}

// outputItemFrame is the item carried by an output_item.done event.
type outputItemFrame struct {
	Type   string
	Status string
	Text   string
	ID     string
}

// requireChatCompletion asserts a collected Chat completion with the public model.
func (h *acpWireHarness) requireChatCompletion(record acpWireCase, model string) {
	h.t.Helper()
	var response struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Role      string          `json:"role"`
				Content   string          `json:"content"`
				ToolCalls json.RawMessage `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal([]byte(record.Body), &response); err != nil {
		h.t.Fatalf("%s is not JSON: %v (body=%s)", record.Name, err, record.Body)
	}
	if response.Model != model {
		h.t.Fatalf("%s model = %q, want %q", record.Name, response.Model, model)
	}
	if response.Object != "chat.completion" {
		h.t.Fatalf("%s object = %q, want chat.completion", record.Name, response.Object)
	}
	if !strings.HasPrefix(response.ID, "chatcmpl-") {
		h.t.Fatalf("%s id = %q, want the Chat id type chatcmpl-…", record.Name, response.ID)
	}
	if len(response.Choices) != 1 {
		h.t.Fatalf("%s choices = %d, want 1 (body=%s)", record.Name, len(response.Choices), record.Body)
	}
	choice := response.Choices[0]
	if choice.Message.Role != "assistant" {
		h.t.Fatalf("%s message role = %q, want assistant", record.Name, choice.Message.Role)
	}
	if choice.Message.Content == "" {
		h.t.Fatalf("%s produced no content (body=%s)", record.Name, record.Body)
	}
	if choice.FinishReason != "stop" && choice.FinishReason != "length" {
		h.t.Fatalf("%s finish_reason = %q, want stop or length", record.Name, choice.FinishReason)
	}
	if len(choice.Message.ToolCalls) > 0 {
		h.t.Fatalf("%s leaked agent tool calls as consumer tool_calls", record.Name)
	}
	h.requireOutputWithinCap(record, "collected usage.completion_tokens", measuredChatUsage(record))
}

// requireChatStream asserts the exact Chat chunk sequence: one role chunk, stable
// identity, one finish chunk, then a usage-only chunk with empty choices, and the
// [DONE] marker. Failures must use the error envelope instead.
func (h *acpWireHarness) requireChatStream(record acpWireCase, model string) {
	h.t.Helper()
	frames := parseSSE(h.t, record.Body)
	if len(frames) == 0 {
		h.t.Fatalf("%s is not an SSE stream (body=%s)", record.Name, record.Body)
	}
	var (
		id            string
		content       strings.Builder
		roleChunks    int
		finishChunks  int
		usageChunks   int
		doneAt        = -1
		doneChunks    int
		finishAt      = -1
		usageAt       = -1
		errorFrames   int
		contentChunks int
	)
	for index, frame := range frames {
		if frame.Data == "[DONE]" {
			doneAt = index
			doneChunks++
			continue
		}
		payload := decodeFrame(h.t, frame)
		if payload == nil {
			continue
		}
		if _, failed := payload["error"]; failed {
			errorFrames++
			continue
		}
		if payload["object"] != "chat.completion.chunk" {
			h.t.Fatalf("%s chunk object = %v, want chat.completion.chunk (data=%s)", record.Name, payload["object"], frame.Data)
		}
		if created, _ := payload["created"].(float64); created <= 0 {
			h.t.Fatalf("%s chunk has no created timestamp (data=%s)", record.Name, frame.Data)
		}
		if payload["model"] != model {
			h.t.Fatalf("%s chunk model = %v, want %q", record.Name, payload["model"], model)
		}
		chunkID, _ := payload["id"].(string)
		if !strings.HasPrefix(chunkID, "chatcmpl-") {
			h.t.Fatalf("%s chunk id = %q, want the Chat id type chatcmpl-… (data=%s)", record.Name, chunkID, frame.Data)
		}
		if id == "" {
			id = chunkID
		} else if id != chunkID {
			h.t.Fatalf("%s chunk id changed from %q to %q", record.Name, id, chunkID)
		}
		choices, _ := payload["choices"].([]any)
		if len(choices) == 0 {
			usage, hasUsage := payload["usage"].(map[string]any)
			if !hasUsage {
				h.t.Fatalf("%s emitted an empty-choices chunk without usage", record.Name)
			}
			// The usage-only chunk reports the verified wire counts as numbers.
			for _, field := range []string{"prompt_tokens", "completion_tokens", "total_tokens"} {
				if _, ok := usage[field].(float64); !ok {
					h.t.Fatalf("%s usage-only chunk has no numeric %s (usage=%v)", record.Name, field, usage)
				}
			}
			h.requireOutputWithinCap(record, "usage-only chunk completion_tokens", measuredChatUsage(record))
			usageChunks++
			usageAt = index
			continue
		}
		if len(choices) != 1 {
			h.t.Fatalf("%s chunk choices = %d, want 1", record.Name, len(choices))
		}
		choice, _ := choices[0].(map[string]any)
		if choiceIndex, _ := choice["index"].(float64); choiceIndex != 0 {
			h.t.Fatalf("%s choice index = %v, want 0", record.Name, choiceIndex)
		}
		delta, _ := choice["delta"].(map[string]any)
		if role, _ := delta["role"].(string); role != "" {
			if role != "assistant" {
				h.t.Fatalf("%s delta role = %q, want assistant", record.Name, role)
			}
			roleChunks++
		}
		if text, _ := delta["content"].(string); text != "" {
			content.WriteString(text)
			contentChunks++
		}
		if _, hasTools := delta["tool_calls"]; hasTools {
			h.t.Fatalf("%s leaked agent tool calls as consumer tool_calls", record.Name)
		}
		if reason, _ := choice["finish_reason"].(string); reason != "" {
			if reason != "stop" && reason != "length" {
				h.t.Fatalf("%s finish_reason = %q, want stop or length", record.Name, reason)
			}
			finishChunks++
			finishAt = index
		}
	}
	if errorFrames > 0 {
		h.t.Fatalf("%s streamed an error envelope on a successful request (body=%s)", record.Name, record.Body)
	}
	if roleChunks != 1 {
		h.t.Fatalf("%s role chunks = %d, want 1", record.Name, roleChunks)
	}
	if contentChunks == 0 || content.String() == "" {
		h.t.Fatalf("%s streamed no content (body=%s)", record.Name, record.Body)
	}
	if finishChunks != 1 {
		h.t.Fatalf("%s finish chunks = %d, want 1", record.Name, finishChunks)
	}
	// Usage is OPTIONAL: an agent that reports no measured usage must not force a
	// fabricated all-zero chunk, and the gate cannot demand one. What it does
	// demand is honesty — at most one usage-only chunk, after the finish chunk,
	// carrying numeric counts when it is present.
	if usageChunks > 1 {
		h.t.Fatalf("%s usage chunks = %d, want at most 1", record.Name, usageChunks)
	}
	if usageChunks == 1 && usageAt < finishAt {
		h.t.Fatalf("%s usage chunk precedes the finish chunk", record.Name)
	}
	if doneChunks != 1 {
		h.t.Fatalf("%s emitted %d [DONE] sentinels, want exactly 1 (one terminal per stream)", record.Name, doneChunks)
	}
	if doneAt != len(frames)-1 {
		h.t.Fatalf("%s [DONE] is not the last frame (index %d of %d)", record.Name, doneAt, len(frames)-1)
	}
}

// measuredUsage is the output-token count one recorded wire reported, and whether
// it reported one at all. "0 measured" and "not measured" are different facts: an
// absent report is never read as a zero, and a zero is a real measurement.
//
// Inspected says the recorded body could be read as the wire the case claims at
// all; it separates "the wire reported nothing" from "the evidence is not the wire
// this case names".
type measuredUsage struct {
	Tokens    int
	Measured  bool
	Inspected bool
}

// measuredResponsesUsage extracts the output tokens a Responses wire reported: the
// top-level usage of a collected Response, or the usage the terminal event's
// snapshot carries on a stream.
func measuredResponsesUsage(record acpWireCase) measuredUsage {
	if !record.Streaming {
		var body struct {
			Usage *struct {
				OutputTokens *float64 `json:"output_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal([]byte(record.Body), &body); err != nil {
			return measuredUsage{}
		}
		if body.Usage == nil || body.Usage.OutputTokens == nil {
			return measuredUsage{Inspected: true}
		}
		return measuredUsage{Tokens: int(*body.Usage.OutputTokens), Measured: true, Inspected: true}
	}
	frames := parseSSE(&silentGateT{}, record.Body)
	for index := len(frames) - 1; index >= 0; index-- {
		payload := decodeFrameQuiet(frames[index])
		if payload == nil {
			continue
		}
		event, _ := payload["type"].(string)
		if event != "response.completed" && event != "response.incomplete" {
			continue
		}
		response, _ := payload["response"].(map[string]any)
		usage, _ := response["usage"].(map[string]any)
		tokens, ok := usage["output_tokens"].(float64)
		if !ok {
			return measuredUsage{Inspected: true}
		}
		return measuredUsage{Tokens: int(tokens), Measured: true, Inspected: true}
	}
	// No terminal snapshot at all: the stream assertions own that verdict, so the
	// cap cannot be read from this evidence.
	return measuredUsage{}
}

// measuredChatUsage extracts the completion tokens a Chat wire reported: the
// top-level usage of a chat.completion, or the usage-only chunk of a stream.
func measuredChatUsage(record acpWireCase) measuredUsage {
	if !record.Streaming {
		var body struct {
			Usage *struct {
				CompletionTokens *float64 `json:"completion_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal([]byte(record.Body), &body); err != nil {
			return measuredUsage{}
		}
		if body.Usage == nil || body.Usage.CompletionTokens == nil {
			return measuredUsage{Inspected: true}
		}
		return measuredUsage{Tokens: int(*body.Usage.CompletionTokens), Measured: true, Inspected: true}
	}
	for _, frame := range parseSSE(&silentGateT{}, record.Body) {
		payload := decodeFrameQuiet(frame)
		if payload == nil {
			continue
		}
		if choices, _ := payload["choices"].([]any); len(choices) != 0 {
			continue
		}
		usage, _ := payload["usage"].(map[string]any)
		tokens, ok := usage["completion_tokens"].(float64)
		if !ok {
			continue
		}
		return measuredUsage{Tokens: int(tokens), Measured: true, Inspected: true}
	}
	return measuredUsage{}
}

// silentGateT is a gateT that records nothing: the extraction helpers read a
// recorded wire they must never fail on, so a malformed frame is simply not a
// measurement.
type silentGateT struct{}

func (*silentGateT) Helper()                        {}
func (*silentGateT) Fatalf(format string, a ...any) {}
func (*silentGateT) Logf(format string, a ...any)   {}

// decodeFrameQuiet decodes one frame's JSON payload, reporting nil when it is not
// JSON (or is the [DONE] marker).
func decodeFrameQuiet(frame sseFrame) map[string]any {
	if frame.Data == "" || frame.Data == "[DONE]" {
		return nil
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(frame.Data), &payload); err != nil {
		return nil
	}
	return payload
}

// requireOutputWithinCap asserts a measured output count stays inside the
// qualification bound. It is a no-op when the wire reported nothing: whether an
// absent report is acceptable depends on the case, and requireMeasuredOutputCap
// makes that call.
func (h *acpWireHarness) requireOutputWithinCap(record acpWireCase, where string, usage measuredUsage) {
	h.t.Helper()
	if !usage.Measured {
		return
	}
	if usage.Tokens > qualificationOutputCap {
		h.t.Fatalf("%s reported %d output tokens in %s, want at most %d: the qualification cannot claim a bounded answer",
			record.Name, usage.Tokens, where, qualificationOutputCap)
	}
}

// requireMeasuredOutputCap asserts the SERVED answer was bounded AND measured: the
// gate proves the ≤8 bound from the consumer wire, so a wire that reports no output
// count cannot satisfy it. Failing closed here is deliberate — certifying an
// unmeasured turn would let an unbounded answer pass as a bounded one.
func (h *acpWireHarness) requireMeasuredOutputCap(record acpWireCase, usage measuredUsage) {
	h.t.Helper()
	if !usage.Inspected {
		h.t.Fatalf("%s is not a %s wire the gate can inspect for its output count (body=%s)",
			record.Name, record.Endpoint, record.Body)
	}
	if !usage.Measured {
		h.t.Fatalf("%s reported NO measured output tokens: the gate cannot prove the ≤%d bound for a served answer "+
			"and must not certify an unmeasured one (body=%s)", record.Name, qualificationOutputCap, record.Body)
	}
	if usage.Tokens > qualificationOutputCap {
		h.t.Fatalf("%s reported %d output tokens, want at most %d", record.Name, usage.Tokens, qualificationOutputCap)
	}
}

// requireNativeErrorEnvelope asserts a rejection is the protocol's OWN error
// envelope, not an arbitrary body that happens to contain the field name. A
// substring match accepted `{"message":"…max_tokens…"}` — a shape no client can
// parse as an error.
//
//   - OpenAI (Responses / Chat): {"error":{"message":…,"type":…}}
//   - Anthropic (Messages):      {"type":"error","error":{"type":…,"message":…}}
func (h *acpWireHarness) requireNativeErrorEnvelope(record acpWireCase) {
	h.t.Helper()
	var openai struct {
		Error *struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(record.Body), &openai); err == nil && openai.Error != nil &&
		strings.TrimSpace(openai.Error.Message) != "" && openai.Error.Type != "" {
		return
	}
	var anthropic struct {
		Type  string `json:"type"`
		Error *struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(record.Body), &anthropic); err == nil && anthropic.Type == "error" &&
		anthropic.Error != nil && strings.TrimSpace(anthropic.Error.Message) != "" {
		return
	}
	h.t.Fatalf("%s rejection is not the native error envelope of %s (body=%s)",
		record.Name, record.Endpoint, record.Body)
}

// requireMessagesCapRejection asserts the approved release branch: a native 400
// naming max_tokens in the Anthropic error envelope.
func (h *acpWireHarness) requireMessagesCapRejection(record acpWireCase, label string, stream bool) {
	h.t.Helper()
	if record.Status != http.StatusBadRequest {
		h.t.Fatalf("messages model=%s stream=%v status = %d, want the native 400 (body=%s)",
			label, stream, record.Status, record.Body)
	}
	if !strings.Contains(record.Body, "max_tokens") {
		h.t.Fatalf("messages model=%s stream=%v rejection does not name max_tokens (body=%s)",
			label, stream, record.Body)
	}
	var envelope struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(record.Body), &envelope); err != nil || envelope.Type != "error" || envelope.Error.Type == "" {
		h.t.Fatalf("messages model=%s stream=%v rejection is not the Anthropic error envelope (body=%s)",
			label, stream, record.Body)
	}
}

// requireMessagesNative asserts the Anthropic Messages wire shape of a SERVED
// request (the mixed wrapper and the plain HTTP model): a typed message object
// in collected mode and the full SSE lifecycle in streaming mode, with the
// public model ID, typed content blocks, a mapped stop reason, and usage that is
// either a measured object or explicitly null — never a fabricated zero.
func (h *acpWireHarness) requireMessagesNative(record acpWireCase, model string) {
	h.t.Helper()
	if record.Status != http.StatusOK {
		h.t.Fatalf("messages model=%s stream=%v status = %d, want 200 (body=%s)",
			model, record.Streaming, record.Status, record.Body)
	}
	if record.Streaming {
		h.requireMessagesStreamNative(record, model)
		return
	}
	var response struct {
		ID      string `json:"id"`
		Type    string `json:"type"`
		Role    string `json:"role"`
		Model   string `json:"model"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StopReason string          `json:"stop_reason"`
		Usage      json.RawMessage `json:"usage"`
	}
	if err := json.Unmarshal([]byte(record.Body), &response); err != nil {
		h.t.Fatalf("%s is not JSON: %v (body=%s)", record.Name, err, record.Body)
	}
	if response.Type != "message" || response.Role != "assistant" {
		h.t.Fatalf("%s type/role = %q/%q, want message/assistant (body=%s)",
			record.Name, response.Type, response.Role, record.Body)
	}
	if response.Model != model {
		h.t.Fatalf("%s model = %q, want %q", record.Name, response.Model, model)
	}
	if !strings.HasPrefix(response.ID, "msg_") {
		h.t.Fatalf("%s message id = %q, want the Messages id type msg_…", record.Name, response.ID)
	}
	if len(response.Content) == 0 {
		h.t.Fatalf("%s has no content blocks (body=%s)", record.Name, record.Body)
	}
	for _, block := range response.Content {
		if block.Type != "text" {
			h.t.Fatalf("%s content block type = %q, want text (body=%s)", record.Name, block.Type, record.Body)
		}
	}
	if !nativeAnthropicStopReason(response.StopReason) {
		h.t.Fatalf("%s stop_reason = %q, want a native Messages stop reason (%v)",
			record.Name, response.StopReason, nativeAnthropicStopReasons)
	}
	// The official SDK Message schema requires a usage OBJECT with both required
	// integers: null, a missing field, or a non-numeric count is a parse failure.
	if len(response.Usage) == 0 {
		h.t.Fatalf("%s carries no usage field at all: the strict SDK schema requires one (body=%s)", record.Name, record.Body)
	}
	var usageObject map[string]any
	if err := json.Unmarshal(response.Usage, &usageObject); err != nil {
		h.t.Fatalf("%s usage is not an object: %v (body=%s)", record.Name, err, record.Body)
	}
	h.requireWireUsageObject(record.Name, usageObject, "usage", "input_tokens", "output_tokens")
}

// requireMessagesStreamNative asserts the streaming Messages lifecycle.
func (h *acpWireHarness) requireMessagesStreamNative(record acpWireCase, model string) {
	h.t.Helper()
	frames := parseSSE(h.t, record.Body)
	if len(frames) == 0 {
		h.t.Fatalf("%s is not an SSE stream (body=%s)", record.Name, record.Body)
	}
	order := make([]string, 0, len(frames))
	started := false
	stopped := false
	last := ""
	startIDs := make([]string, 0, 1)
	stopFrames := 0
	deltaFrames := 0
	for _, frame := range frames {
		payload := decodeFrame(h.t, frame)
		event := frame.Event
		if event == "" && payload != nil {
			event, _ = payload["type"].(string)
		}
		order = append(order, event)
		if payload == nil {
			continue
		}
		if typ, _ := payload["type"].(string); typ != "" && typ != event {
			h.t.Fatalf("%s frame event %q carries type %q (%v)", record.Name, event, typ, order)
		}
		switch event {
		case "error":
			h.t.Fatalf("%s streamed an error envelope on a successful request (%v)", record.Name, order)
		case "message_start":
			started = true
			message, _ := payload["message"].(map[string]any)
			if message == nil {
				h.t.Fatalf("%s message_start carries no message (%v)", record.Name, order)
			}
			if id, _ := message["id"].(string); !strings.HasPrefix(id, "msg_") {
				h.t.Fatalf("%s message_start id = %q, want the Messages id type msg_…", record.Name, id)
			}
			if message["model"] != model {
				h.t.Fatalf("%s message_start model = %v, want %q", record.Name, message["model"], model)
			}
			if message["role"] != "assistant" {
				h.t.Fatalf("%s message_start role = %v, want assistant", record.Name, message["role"])
			}
			// The official SDK Message schema requires a usage OBJECT with the
			// integers; a strict client fails to parse the stream otherwise.
			h.requireWireUsageObject(record.Name, message["usage"], "message_start.message.usage", "input_tokens", "output_tokens")
			if id, _ := message["id"].(string); id != "" {
				startIDs = append(startIDs, id)
			}
		case "message_delta":
			deltaFrames++
			h.requireWireUsageObject(record.Name, payload["usage"], "message_delta.usage", "output_tokens")
			delta, _ := payload["delta"].(map[string]any)
			if delta == nil {
				h.t.Fatalf("%s message_delta carries no delta (%v)", record.Name, order)
			}
			for _, field := range []string{"stop_reason", "stop_sequence"} {
				if _, ok := delta[field]; !ok {
					h.t.Fatalf("%s message_delta.delta has no %q (the strict SDK schema requires it; %v)",
						record.Name, field, order)
				}
			}
			if reason, _ := delta["stop_reason"].(string); reason != "" {
				if !nativeAnthropicStopReason(reason) {
					h.t.Fatalf("%s message_delta stop_reason = %q, want a native Messages stop reason (%v)",
						record.Name, reason, nativeAnthropicStopReasons)
				}
				stopped = true
			}
		case "message_stop":
			stopFrames++
			last = event
		}
	}
	if !started {
		h.t.Fatalf("%s streamed no message_start (%v)", record.Name, order)
	}
	if len(startIDs) != 1 {
		h.t.Fatalf("%s streamed %d identifiable message_start frame(s), want exactly 1 (%v)",
			record.Name, len(startIDs), order)
	}
	if !stopped {
		h.t.Fatalf("%s streamed no message_delta stop_reason (%v)", record.Name, order)
	}
	if deltaFrames != 1 {
		h.t.Fatalf("%s streamed %d message_delta frames, want exactly 1: one terminal stop (%v)",
			record.Name, deltaFrames, order)
	}
	if stopFrames != 1 {
		h.t.Fatalf("%s streamed %d message_stop frames, want exactly 1 (%v)", record.Name, stopFrames, order)
	}
	if last != "message_stop" {
		h.t.Fatalf("%s did not end with message_stop (%v)", record.Name, order)
	}
}

// requireWireUsageObject asserts a Messages usage value is a schema-valid OBJECT
// carrying the required integer fields. A null usage or a missing field is a
// strict-SDK parse failure, not a cosmetic difference.
func (h *acpWireHarness) requireWireUsageObject(recordName string, raw any, where string, required ...string) {
	h.t.Helper()
	usage, ok := raw.(map[string]any)
	if !ok {
		h.t.Fatalf("%s %s = %v, want a usage object (the strict SDK schema rejects null or absent usage)",
			recordName, where, raw)
	}
	for _, field := range required {
		count, ok := usage[field].(float64)
		if !ok {
			h.t.Fatalf("%s %s has no numeric %q (usage=%v)", recordName, where, field, usage)
		}
		if count < 0 || count != float64(int64(count)) {
			h.t.Fatalf("%s %s.%s = %v, want a non-negative integer", recordName, where, field, count)
		}
	}
}

// requireMessagesTruncation asserts the cap-proof branch: a native 200 whose NATIVE
// terminal stopped at THE requested ceiling. A body that merely contains the text
// "max_tokens" proves nothing — a rejected-cap envelope, an unrelated error message
// or a collected body with the wrong stop reason all contain it. So the wire is
// validated with the same native assertions a served Messages request must pass
// (one message_start, one message_delta, schema-valid usage), and the stop reason
// must be exactly max_tokens at the fixture cap.
func (h *acpWireHarness) requireMessagesTruncation(record acpWireCase, model string, stream bool) {
	h.t.Helper()
	if record.Status != http.StatusOK {
		h.t.Fatalf("messages model=%s stream=%v status = %d, want 200 with a verified cap (body=%s)",
			model, stream, record.Status, record.Body)
	}
	h.requireMessagesNative(record, model)
	if stream {
		for _, frame := range parseSSE(h.t, record.Body) {
			payload := decodeFrame(h.t, frame)
			if payload == nil {
				continue
			}
			if event, _ := payload["type"].(string); event != "message_delta" {
				continue
			}
			delta, _ := payload["delta"].(map[string]any)
			if reason, _ := delta["stop_reason"].(string); reason != "max_tokens" {
				h.t.Fatalf("messages model=%s stream=true stopped with %q, want the native max_tokens truncation at the fixture cap of %d (body=%s)",
					model, reason, qualificationCapTokens, record.Body)
			}
			return
		}
		h.t.Fatalf("messages model=%s stream=true streamed no message_delta stop_reason (body=%s)", model, record.Body)
	}
	var response struct {
		StopReason string `json:"stop_reason"`
		Usage      struct {
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal([]byte(record.Body), &response); err != nil {
		h.t.Fatalf("%s is not JSON: %v (body=%s)", record.Name, err, record.Body)
	}
	if response.StopReason != "max_tokens" {
		h.t.Fatalf("messages model=%s stream=false stopped with %q, want the native max_tokens truncation at the fixture cap of %d (body=%s)",
			model, response.StopReason, qualificationCapTokens, record.Body)
	}
	// The caller's cap must be honored: a truncation that reports MORE output
	// tokens than the caller allowed is not the cap being enforced.
	if response.Usage.OutputTokens > qualificationCapTokens {
		h.t.Fatalf("messages model=%s stream=false reported %d output tokens under a %d-token cap (body=%s)",
			model, response.Usage.OutputTokens, qualificationCapTokens, record.Body)
	}
}

// ============================================================================
// MCP nonce fixture
// ============================================================================

// wireCorrelationHeader is the per-request correlation header the bridge logs.
const wireCorrelationHeader = "X-Provider-Bridge-Request-Id"

// newWireRequestID builds a unique correlation id for one gate request.
func newWireRequestID() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("qual-%d", time.Now().UnixNano())
	}
	return "qual-" + hex.EncodeToString(buf[:])
}

// correlationMarker renders the token the independent upstream capture recovers
// from an upstream request body. It is the gate's own request id, so no bridge
// cooperation is required to correlate both sides.
func correlationMarker(requestID string) string { return "correlation " + requestID }

// withCorrelationMarker appends the marker to the user prompt of a fixture body.
// The marker must live in a MODEL-VISIBLE field: a capture that recovered it
// from a header alone would prove nothing about the request the agent sent.
func withCorrelationMarker(body []byte, requestID string) ([]byte, error) {
	if requestID == "" {
		return nil, fmt.Errorf("a correlation id is required")
	}
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("decode fixture body: %w", err)
	}
	marker := "\n\n" + correlationMarker(requestID)
	if input, ok := payload["input"].(string); ok {
		payload["input"] = input + marker
		return json.Marshal(payload)
	}
	messages, ok := payload["messages"].([]any)
	if !ok || len(messages) == 0 {
		return nil, fmt.Errorf("fixture body has neither a string input nor messages")
	}
	for _, entry := range messages {
		message, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		if role, _ := message["role"].(string); role != "user" {
			continue
		}
		content, ok := message["content"].(string)
		if !ok {
			continue
		}
		message["content"] = content + marker
		return json.Marshal(payload)
	}
	return nil, fmt.Errorf("fixture body has no user message with string content")
}

// mcpInvocation is one real tool invocation recorded by the fixture. The nonce
// is produced by the TOOL, never by the harness, so its presence in the model's
// answer proves the tool ran.
type mcpInvocation struct {
	ID    string `json:"id"`
	Nonce string `json:"nonce"`
	Tool  string `json:"tool,omitempty"`
}

// getEvidence fetches the evidence endpoint with the evidence bearer token.
func (h *acpWireHarness) getEvidence(url string) (*http.Response, []byte) {
	h.t.Helper()
	request, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		h.t.Fatalf("build evidence request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+h.cfg.MCPEvidenceToken)
	response, err := h.client.Do(request)
	if err != nil {
		h.t.Fatalf("fetch MCP invocation log: %v", err)
	}
	defer response.Body.Close()
	return response, readLimited(h.t, response.Body)
}

// readLimited reads at most 1 MiB of a body.
func readLimited(t gateT, body io.Reader) []byte {
	t.Helper()
	payload, err := io.ReadAll(io.LimitReader(body, 1<<20))
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return payload
}

// requireEvidenceEndpointIsAuthenticated proves the evidence endpoint refuses an
// unauthenticated read: the agent (or anything on its network position) must not
// be able to enumerate the nonces the gate trusts.
func (h *acpWireHarness) requireEvidenceEndpointIsAuthenticated() {
	h.t.Helper()
	response, err := h.client.Get(h.cfg.MCPInvocation)
	if err != nil {
		h.t.Fatalf("fetch unauthenticated MCP invocation log: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized && response.StatusCode != http.StatusForbidden {
		h.t.Fatalf("the MCP evidence endpoint answered an UNAUTHENTICATED request with HTTP %d: it is the "+
			"gate's independent proof and must require its bearer token", response.StatusCode)
	}
}

// mcpInvocations lists the invocations the fixture has recorded, in order.
func (h *acpWireHarness) mcpInvocations() []mcpInvocation {
	h.t.Helper()
	h.requireEvidenceEndpointIsAuthenticated()
	response, payload := h.getEvidence(h.cfg.MCPInvocation)
	if response.StatusCode != http.StatusOK {
		h.t.Fatalf("MCP invocation endpoint status = %d (body=%s)", response.StatusCode, payload)
	}
	var decoded struct {
		Invocations []mcpInvocation `json:"invocations"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		h.t.Fatalf("decode MCP invocation log: %v (body=%s)", err, payload)
	}
	for _, invocation := range decoded.Invocations {
		if invocation.ID == "" || invocation.Nonce == "" {
			h.t.Fatalf("MCP invocation %+v has no id/nonce: the fixture must identify every call", invocation)
		}
	}
	return decoded.Invocations
}

// requireMCPNonce drives one real read-only MCP tool invocation and correlates it
// with the model answer. The fixture generates the nonce when the tool is CALLED
// and records it against a fresh invocation id; the prompt never contains it.
// Exactly one new invocation must appear, its nonce must reach the model answer,
// the nonce must be absent from the prompt, and no tool traffic may leak onto the
// consumer wire.
func (h *acpWireHarness) requireMCPNonce(cfg wiresEnv) (acpWireCase, string) {
	h.t.Helper()
	before := h.mcpInvocations()
	seen := make(map[string]struct{}, len(before))
	for _, invocation := range before {
		seen[invocation.ID] = struct{}{}
	}
	// The prompt names the tool and asks for its output; it carries no secret.
	prompt := cfg.MCPPrompt
	body, _ := json.Marshal(map[string]any{
		"model":    cfg.Wrapper,
		"messages": []map[string]any{{"role": "user", "content": prompt}},
	})
	record := h.post("/v1/chat/completions", "mcp-nonce", cfg.Wrapper, false, body)
	if record.Status != http.StatusOK {
		h.t.Fatalf("MCP nonce turn status = %d, want 200 (body=%s)", record.Status, record.Body)
	}
	h.requireChatCompletion(record, cfg.Wrapper)
	if strings.Contains(record.Body, "tool_calls") || strings.Contains(record.Body, "tool_use") {
		h.t.Fatalf("agent MCP traffic leaked onto the consumer wire (body=%s)", record.Body)
	}

	after := h.mcpInvocations()
	var fresh []mcpInvocation
	for _, invocation := range after {
		if _, existed := seen[invocation.ID]; !existed {
			fresh = append(fresh, invocation)
		}
	}
	if len(fresh) != 1 {
		h.t.Fatalf("the read-only MCP tool recorded %d new invocation(s), want exactly 1 (invocations=%d)",
			len(fresh), len(after))
	}
	nonce := fresh[0].Nonce
	if strings.Contains(prompt, nonce) {
		h.t.Fatalf("the fixture nonce %q was already in the prompt: echoing it cannot prove a tool call", nonce)
	}
	// The nonce must be part of the DECODED assistant message content. A raw
	// substring match would also accept an echo in an unrelated field (an id, a
	// trace header, a tool-call argument), which proves nothing about the model
	// having read the tool result.
	content := h.decodedAssistantContent(record)
	if !strings.Contains(content, nonce) {
		h.t.Fatalf("the assistant message content does not report the tool's secret nonce %q: the MCP tool "+
			"result never reached the model (decoded content=%q body=%s)", nonce, content, record.Body)
	}
	return record, nonce
}

// decodedAssistantContent returns the assistant message content of a collected
// Chat Completions response.
func (h *acpWireHarness) decodedAssistantContent(record acpWireCase) string {
	h.t.Helper()
	var response struct {
		Choices []struct {
			Message struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal([]byte(record.Body), &response); err != nil {
		h.t.Fatalf("%s is not JSON: %v (body=%s)", record.Name, err, record.Body)
	}
	if len(response.Choices) != 1 {
		h.t.Fatalf("%s choices = %d, want exactly one assistant choice (body=%s)",
			record.Name, len(response.Choices), record.Body)
	}
	if response.Choices[0].Message.Role != "assistant" {
		h.t.Fatalf("%s message role = %q, want assistant", record.Name, response.Choices[0].Message.Role)
	}
	return response.Choices[0].Message.Content
}

// ============================================================================
// Bridge turn evidence
// ============================================================================

// bridgeTurnLine is one structured bridge log line about an ACP turn. The three
// messages (dispatch, started, result) share this shape so the gate can join them
// on turn_id and request_id.
type bridgeTurnLine struct {
	Msg                  string   `json:"msg"`
	RequestModel         string   `json:"request_model"`
	RequestID            string   `json:"request_id"`
	TurnID               string   `json:"turn_id"`
	Provider             string   `json:"provider"`
	Offer                string   `json:"offer"`
	RunnerID             string   `json:"runner_id"`
	RunnerGeneration     uint64   `json:"runner_generation"`
	ProfileID            string   `json:"profile_id"`
	InstanceID           string   `json:"instance_id"`
	CredentialVersion    uint64   `json:"credential_version"`
	CredentialGeneration string   `json:"credential_generation"`
	ModelOption          string   `json:"model_option"`
	AppliedModelOption   string   `json:"applied_model_option"`
	MCP                  []string `json:"mcp"`
	Stream               bool     `json:"stream"`
	Outcome              string   `json:"outcome"`
	StopReason           string   `json:"stop_reason"`
	UsageReported        bool     `json:"usage_reported"`
	UsageSource          string   `json:"usage_source"`
}

// turnEvidence is the joined dispatch → acknowledgement → result chain of one
// runner turn.
type turnEvidence struct {
	Dispatch bridgeTurnLine
	Started  *bridgeTurnLine
	Result   *bridgeTurnLine
}

// loadTurnLines reads the bridge JSON log and returns every ACP turn line.
func loadTurnLines(t gateT, path string) []bridgeTurnLine {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open bridge log %s: %v", path, err)
	}
	defer file.Close()
	var out []bridgeTurnLine
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var entry bridgeTurnLine
		if err := json.Unmarshal(line, &entry); err != nil {
			continue
		}
		switch entry.Msg {
		case "acp turn dispatch", "acp turn started", "acp turn result":
			out = append(out, entry)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan bridge log %s: %v", path, err)
	}
	return out
}

// joinTurnEvidence joins the three lines per turn and refuses an incomplete
// chain: a dispatched turn must be acknowledged and must reach a terminal.
func joinTurnEvidence(t gateT, lines []bridgeTurnLine) map[string]*turnEvidence {
	t.Helper()
	turns := map[string]*turnEvidence{}
	for _, line := range lines {
		if line.TurnID == "" {
			t.Fatalf("%s line has no turn_id", line.Msg)
		}
		if line.RequestID == "" {
			t.Fatalf("turn %s %s line has no request_id: turns must be attributable to a request", line.TurnID, line.Msg)
		}
		entry := turns[line.TurnID]
		if entry == nil {
			entry = &turnEvidence{}
			turns[line.TurnID] = entry
		}
		copied := line
		switch line.Msg {
		case "acp turn dispatch":
			if entry.Dispatch.TurnID != "" {
				t.Fatalf("turn %s was dispatched twice", line.TurnID)
			}
			entry.Dispatch = copied
		case "acp turn started":
			if entry.Started != nil {
				t.Fatalf("turn %s was acknowledged twice", line.TurnID)
			}
			entry.Started = &copied
		case "acp turn result":
			if entry.Result != nil {
				t.Fatalf("turn %s produced two terminal results", line.TurnID)
			}
			entry.Result = &copied
		}
	}
	for turnID, entry := range turns {
		if entry.Dispatch.TurnID == "" {
			t.Fatalf("turn %s has no dispatch line", turnID)
		}
		if entry.Started == nil {
			t.Fatalf("turn %s was never acknowledged by the runner", turnID)
		}
		if entry.Result == nil {
			t.Fatalf("turn %s has no terminal outcome", turnID)
		}
		if entry.Started.RequestID != entry.Dispatch.RequestID || entry.Result.RequestID != entry.Dispatch.RequestID {
			t.Fatalf("turn %s correlates to different requests (dispatch=%q started=%q result=%q)", turnID,
				entry.Dispatch.RequestID, entry.Started.RequestID, entry.Result.RequestID)
		}
	}
	return turns
}

// upstreamCapture is one line of the INDEPENDENT upstream-side capture: one
// generation ATTEMPT the agent's egress made for one request. It is written by the
// upstream side (an egress proxy or the runner), never by the bridge, so it can
// confirm or refute the bridge's own log.
//
// Every attempt is recorded, including one the upstream rejected: `served`
// distinguishes a generation that produced an answer from an egress attempt that
// failed. A line without a status comes from an older producer that recorded only
// served generations and is treated as served.
type upstreamCapture struct {
	// AttemptID ties a producer's START line to its OUTCOME line.
	AttemptID string `json:"attempt_id"`
	// Phase is "start" or "outcome" for a two-line producer; empty for a producer
	// that recorded only finished attempts.
	Phase string `json:"phase"`
	// InFlight marks an attempt whose producer wrote its start line but no
	// outcome: the attempt may still be running (or died), so its result is
	// UNKNOWN. It is never a generation, and it can never be excluded from a case
	// that claims zero egress.
	InFlight  bool   `json:"-"`
	RequestID string `json:"request_id"`
	TurnID    string `json:"turn_id"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	Path      string `json:"path"`
	Status    int    `json:"status"`
	Served    bool   `json:"served"`
	// Attributed is false when the producer could not tie the attempt to a gate
	// request (no correlation marker, no parseable model). A producer that
	// predates the field still records attributed attempts, so an absent flag is
	// inferred from a complete request_id/model pair.
	Attributed *bool  `json:"attributed"`
	Error      string `json:"error"`
}

// attributedAttempt reports whether this attempt can evidence a gate request.
func (c upstreamCapture) attributedAttempt() bool {
	if c.Attributed != nil {
		return *c.Attributed && c.RequestID != "" && c.Model != ""
	}
	return c.RequestID != "" && c.Model != ""
}

// attemptForRequest reports whether this attempt's egress could belong to the
// recorded request. A matching request id is enough: a producer that recovered the
// correlation marker but could not parse the model records `attributed:false`
// WITH the id, and that line still proves THIS request reached the upstream. It is
// therefore never evidence a served generation, and it must never be silently
// ignored when a case claims the upstream was untouched.
func (c upstreamCapture) attemptForRequest(requestID string) bool {
	return requestID != "" && c.RequestID == requestID
}

// unresolvedAttempt reports an attempt whose evidence is not settled: either it
// carries no request id at all (a lost marker leaves nothing to tell which request
// it belongs to), or its producer recorded a start with no outcome (still in
// flight, or killed). It proves egress happened and cannot be excluded from ANY
// case, so a zero-egress claim must treat it as unresolved rather than absent.
func (c upstreamCapture) unresolvedAttempt() bool {
	return c.RequestID == "" || c.InFlight
}

// servedGeneration reports whether this attempt produced a real answer, which is
// stricter than "the upstream answered 2xx":
//
//   - an IN-FLIGHT attempt has no outcome, so it proves nothing;
//   - a non-2xx status is a rejection;
//   - a 2xx that carries an error (the producer saw an upstream SSE error
//     envelope instead of an answer) produced no generation;
//   - a producer that predates the status field recorded only served generations.
func (c upstreamCapture) servedGeneration() bool {
	if c.InFlight {
		return false
	}
	if c.Status == 0 {
		return c.Error == ""
	}
	if c.Status < 200 || c.Status >= 300 {
		return false
	}
	if c.Error != "" {
		return false
	}
	return true
}

// capturePhaseStart/capturePhaseOutcome are the two phases of a two-line producer
// (see the upstreamcapture command).
const (
	capturePhaseStart   = "start"
	capturePhaseOutcome = "outcome"
)

// loadUpstreamCaptures reads the independent capture file and JOINS an attempt's
// start line to its outcome line by attempt_id, so every returned entry is ONE
// upstream attempt:
//
//   - start + outcome  → a settled attempt (its outcome is the evidence);
//   - start only       → InFlight: the result is unknown, never a generation;
//   - outcome only     → settled (a producer may write one line);
//   - no attempt id    → a whole line from a producer that predates the two-line
//     format.
func loadUpstreamCaptures(t gateT, path string) []upstreamCapture {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open upstream capture %s: %v", path, err)
	}
	defer file.Close()
	var raw []upstreamCapture
	var rawLines [][]byte
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64<<10), 1<<20)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var entry upstreamCapture
		if err := json.Unmarshal(line, &entry); err != nil {
			t.Fatalf("decode upstream capture line %q: %v", line, err)
		}
		switch entry.Phase {
		case "":
		case capturePhaseStart:
			if entry.Status != 0 || entry.Served {
				t.Fatalf("upstream capture start line %q claims an outcome: a start line proves only that the attempt began", line)
			}
		case capturePhaseOutcome:
		default:
			t.Fatalf("upstream capture line %q names an unknown phase %q", line, entry.Phase)
		}
		if entry.Provider == "" {
			t.Fatalf("upstream capture line %q has no provider: it cannot evidence egress", line)
		}
		if entry.Path != "" && !generationPath(entry.Path) {
			t.Fatalf("upstream capture line %q names the non-generating path %q: it cannot evidence a generation", line, entry.Path)
		}
		// The producer's attribution FLAG and its identity FIELDS must agree.
		// Checking the inferred verdict against the fields could never fail (the
		// verdict is derived FROM them); checking the claimed flag is what catches a
		// producer that says "attributed" while leaving the identity empty, or
		// "unattributed" while carrying a complete id/model pair.
		if entry.Attributed != nil {
			complete := entry.RequestID != "" && entry.Model != ""
			if *entry.Attributed != complete {
				t.Fatalf("upstream capture line %q contradicts its attribution: attributed=%v but request_id=%q model=%q",
					line, *entry.Attributed, entry.RequestID, entry.Model)
			}
		}
		// A line that INFERS attribution still has to name both halves; an
		// unattributed one is kept (it proves egress happened) but can never evidence
		// a request.
		if entry.attributedAttempt() && (entry.RequestID == "" || entry.Model == "") {
			t.Fatalf("upstream capture line %q claims attribution without a request_id/model", line)
		}
		// A two-line producer's OUTCOME must agree with its own served flag: a
		// served generation cannot also carry a failure reason, and a 2xx that was
		// NOT served has to name why (an error envelope, an empty body, a failed
		// response). Without this the gate would silently reinterpret `served:false`
		// (or ignore a self-contradicting line) instead of refusing the evidence.
		if entry.Phase == capturePhaseOutcome {
			if entry.Served && strings.TrimSpace(entry.Error) != "" {
				t.Fatalf("upstream capture line %q claims a served generation while carrying the error %q", line, entry.Error)
			}
			if !entry.Served && entry.Status >= 200 && entry.Status < 300 && strings.TrimSpace(entry.Error) == "" {
				t.Fatalf("upstream capture line %q records a 2xx that served nothing without naming why", line)
			}
		}
		raw = append(raw, entry)
		rawLines = append(rawLines, append([]byte(nil), line...))
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan upstream capture %s: %v", path, err)
	}
	return joinCaptureAttempts(t, raw, rawLines)
}

// joinCaptureAttempts folds the captured lines into one entry per attempt.
func joinCaptureAttempts(t gateT, raw []upstreamCapture, rawLines [][]byte) []upstreamCapture {
	out := make([]upstreamCapture, 0, len(raw))
	index := make(map[string]int, len(raw))
	for i, entry := range raw {
		if entry.AttemptID == "" {
			out = append(out, entry)
			continue
		}
		pos, seen := index[entry.AttemptID]
		if !seen {
			index[entry.AttemptID] = len(out)
			out = append(out, entry)
			continue
		}
		// One attempt, two lines. The OUTCOME settles it; a second outcome for the
		// same attempt is a producer bug that would let one attempt carry two
		// contradictory results.
		if entry.Phase != capturePhaseOutcome {
			t.Fatalf("upstream capture line %q is a second start for attempt %q: one attempt has one start",
				rawLines[i], entry.AttemptID)
		}
		if out[pos].Phase == capturePhaseOutcome {
			t.Fatalf("upstream capture line %q is a second outcome for attempt %q: one attempt has one outcome",
				rawLines[i], entry.AttemptID)
		}
		out[pos].Phase = entry.Phase
		out[pos].Status = entry.Status
		out[pos].Served = entry.Served
		if entry.Error != "" {
			out[pos].Error = entry.Error
		}
	}
	for i := range out {
		out[i].InFlight = out[i].AttemptID != "" && out[i].Phase != capturePhaseOutcome
	}
	return out
}

// validateWireFixture checks that one recorded case really is the fixture it
// claims before its evidence is trusted. A case records evidence for a request
// the gate SENT, so a request whose model, streaming mode or required field does
// not match the case silently changes what the gate proved. It returns "" when
// the fixture is valid and the reason otherwise.
func validateWireFixture(record acpWireCase) string {
	if strings.TrimSpace(record.Endpoint) == "" {
		return "the recorded case names no endpoint"
	}
	if strings.TrimSpace(record.RequestID) == "" {
		return "the recorded case has no request_id: it cannot be correlated"
	}
	// Decode with json.Number so a field's JSON TYPE is checked exactly: a cap
	// sent as 8.0, "8" or 8e0 is not the integer the Messages contract names, and
	// a `store` sent as a string is not the boolean the Responses contract names.
	decoder := json.NewDecoder(bytes.NewReader(record.Request))
	decoder.UseNumber()
	var body map[string]any
	if err := decoder.Decode(&body); err != nil {
		return "the recorded request is not JSON: " + err.Error()
	}
	model, _ := body["model"].(string)
	if model != record.Model {
		return fmt.Sprintf("the recorded request names model %v, but the case claims %q", body["model"], record.Model)
	}
	streaming := false
	if raw, present := body["stream"]; present {
		flag, ok := raw.(bool)
		if !ok {
			return fmt.Sprintf("the recorded request carries a non-boolean stream %v", raw)
		}
		streaming = flag
	}
	if streaming != record.Streaming {
		return fmt.Sprintf("the recorded request has stream=%v, but the case claims streaming=%v", streaming, record.Streaming)
	}
	if raw, present := body["store"]; present {
		if _, ok := raw.(bool); !ok {
			return fmt.Sprintf("the recorded request carries a non-boolean store %v", raw)
		}
	}
	maxTokens := 0
	if raw, present := body["max_tokens"]; present {
		number, ok := raw.(json.Number)
		if !ok {
			return fmt.Sprintf("the recorded request carries a non-numeric max_tokens %v", raw)
		}
		value, err := number.Int64()
		if err != nil {
			return fmt.Sprintf("the recorded request carries a non-integer max_tokens %s", number)
		}
		if value <= 0 {
			return "the recorded request declares a non-positive max_tokens"
		}
		if value > qualificationCapTokens {
			return fmt.Sprintf("the recorded request declares max_tokens %d above the fixture cap %d", value, qualificationCapTokens)
		}
		if value != qualificationCapTokens {
			return fmt.Sprintf("the recorded request declares max_tokens %d, want the documented fixture cap %d: a different cap is a different request", value, qualificationCapTokens)
		}
		maxTokens = int(value)
	}
	if record.Endpoint == "/v1/messages" && maxTokens == 0 {
		return "a Messages fixture carries no max_tokens: the Messages contract has no valid request without it"
	}
	if record.Endpoint == "/v1/responses" {
		// The API default for an omitted `store` is true, and an ACP turn has no
		// Responses storage semantics. A case that expects a SERVED turn must
		// therefore have sent store:false explicitly; a case that expects the
		// native rejection may omit it (that omission IS what is being rejected).
		store, present := body["store"].(bool)
		if !record.ExpectNoTurn && (!present || store) {
			return "a served Responses fixture must send store:false explicitly: the omitted default (true) has no ACP storage semantics"
		}
	}
	if record.ExpectNoTurn && record.Status < 400 {
		return fmt.Sprintf("the case is marked as a rejection but its status is %d: a rejection fixture must record the native 4xx", record.Status)
	}
	return ""
}

// nativeAnthropicStopReasons are the values the Messages contract itself emits. A
// translated foreign reason ("stop", "length", "tool_calls") leaking onto the
// Anthropic wire is a protocol bug, not a variant.
var nativeAnthropicStopReasons = []string{
	"end_turn", "max_tokens", "stop_sequence", "tool_use", "pause_turn", "refusal",
}

// nativeAnthropicStopReason reports whether reason is one the Messages contract
// defines.
func nativeAnthropicStopReason(reason string) bool {
	return containsString(nativeAnthropicStopReasons, reason)
}

// generationPaths are the upstream request paths that generate tokens. A capture
// line on another path (model listing, health) cannot evidence a generation.
var generationPaths = []string{"/messages", "/chat/completions", "/responses", "/completions"}

// generationPath reports whether an upstream path generates tokens.
func generationPath(path string) bool {
	for _, suffix := range generationPaths {
		if strings.HasSuffix(path, suffix) {
			return true
		}
	}
	return false
}

// requireUpstreamCapture asserts the INDEPENDENT upstream evidence for one
// request. Every attempt is recorded, so the gate distinguishes three outcomes:
//
//   - a request that produced no turn (rejected, count_tokens, HTTP-served) must
//     have NO attempt at all;
//   - a served request needs AT LEAST minGenerations SERVED generations, each
//     naming the qualified provider and model;
//   - a failed attempt is never counted as a generation. It is reported when the
//     requirement is unmet, because "the upstream rejected the generation" is
//     different evidence from "the agent never tried".
//
// minGenerations > 1 corroborates a model ROUND TRIP (the model asked for a tool
// and a second request carried the result). It does NOT prove an MCP tool ran:
// only the fixture's per-call nonce in the decoded assistant content does.
func (h *acpWireHarness) requireUpstreamCapture(cfg wiresEnv, record acpWireCase, entry *turnEvidence, captures []upstreamCapture, minGenerations int) {
	h.t.Helper()
	if minGenerations < 1 {
		minGenerations = 1
	}
	var mine, served, rejected, unresolved, inFlight []upstreamCapture
	for _, capture := range captures {
		// A matching request id is this request's egress even when the producer
		// could not parse the model. Such a line can never evidence a SUCCESSFUL
		// generation, but it must never be dropped either: it is the difference
		// between "no evidence for this request" and "this request reached the
		// upstream and we could not read what it asked for".
		if !capture.attemptForRequest(record.RequestID) {
			continue
		}
		mine = append(mine, capture)
		switch {
		case capture.InFlight:
			// The attempt exists but has no outcome: it can never count as a
			// generation, and it is reported so "not enough served" is not
			// mistaken for "the upstream was never asked".
			inFlight = append(inFlight, capture)
		case !capture.attributedAttempt():
			unresolved = append(unresolved, capture)
		case capture.servedGeneration():
			served = append(served, capture)
		default:
			rejected = append(rejected, capture)
		}
	}
	if entry == nil {
		if len(mine) != 0 {
			h.t.Fatalf("%s (model=%q) reached the upstream %d time(s) (%s), but the bridge reported no ACP turn: "+
				"upstream work happened without a correlated dispatch",
				record.Name, record.Model, len(mine), upstreamAttemptDetail(mine))
		}
		return
	}
	if len(unresolved) != 0 {
		// An attempt that carries this request's id but no parseable model is
		// UNRESOLVED for this case: it proves the request reached the upstream, and
		// the gate cannot accept it as a served generation nor pretend it did not
		// happen.
		h.t.Fatalf("%s (model=%q) made %d upstream attempt(s) that cannot be resolved to a provider/model "+
			"(%s): the request reached the upstream, so its generation evidence is unresolved rather than absent",
			record.Name, record.Model, len(unresolved), upstreamAttemptDetail(unresolved))
	}
	if len(served) < minGenerations {
		// An attempt the producer could not attribute is NOT evidence for this
		// request, but it explains why the evidence is missing: the marker never
		// survived to the upstream body. Reporting both keeps "the agent never
		// tried" distinct from "the agent tried and we could not tell for whom".
		// An IN-FLIGHT attempt is reported separately: its result is unknown, so it
		// is neither evidence nor absence.
		h.t.Fatalf("%s (model=%q) has %d served independent upstream generation(s), want at least %d "+
			"(attempts: %s; in-flight attempts for this request: %d; unattributable attempts in this capture: %d): "+
			"the provider/model that generated the answer must be evidenced from the upstream side",
			record.Name, record.Model, len(served), minGenerations, upstreamAttemptDetail(mine),
			len(inFlight), unattributedAttempts(captures))
	}
	wantProvider, wantModel, ok := qualifiedUpstreamPair(cfg.ModelOption)
	if !ok {
		h.t.Fatalf("%s must name the qualified upstream as provider/model", envModelOption)
	}
	for _, capture := range served {
		if capture.Provider != wantProvider || capture.Model != wantModel {
			h.t.Fatalf("%s was served by upstream %s/%s, want the qualified %s/%s (capture=%+v)",
				record.Name, capture.Provider, capture.Model, wantProvider, wantModel, capture)
		}
		if capture.TurnID != "" && capture.TurnID != entry.Dispatch.TurnID {
			h.t.Fatalf("%s upstream capture turn %q disagrees with the dispatched turn %q",
				record.Name, capture.TurnID, entry.Dispatch.TurnID)
		}
	}
	for _, capture := range rejected {
		if capture.Provider != wantProvider && capture.Provider != "" {
			h.t.Fatalf("%s attempted the unqualified upstream %s/%s and was rejected with HTTP %d",
				record.Name, capture.Provider, capture.Model, capture.Status)
		}
	}
}

// requireNoDispatch asserts the two halves of "this request never started agent
// work": no correlated ACP turn, and no upstream attempt of any kind (served or
// rejected). Both are checked because either one alone can look clean while the
// other proves the opposite.
func (h *acpWireHarness) requireNoDispatch(cfg wiresEnv, record acpWireCase, turns []*turnEvidence, captures []upstreamCapture) {
	h.t.Helper()
	if len(turns) != 0 {
		h.t.Fatalf("%s was expected to start NO agent turn, but %d turn(s) carried its request id: %v",
			record.Name, len(turns), turnAttributionHint(record, turns))
	}
	// Zero egress needs BOTH halves. requireUpstreamCapture proves that no attempt
	// carries THIS request's id, but an attempt that cannot be excluded from this
	// case refutes the claim: either it carries no id at all (a lost marker leaves
	// nothing to tell which request it belongs to) or it is IN FLIGHT (its outcome
	// is unknown, so it may well be this request's egress). Counting both is the
	// only honest verdict.
	unresolved := unresolvedAttempts(captures)
	if len(unresolved) != 0 {
		h.t.Fatalf("%s was expected to leave ZERO upstream attempts, but the capture holds %d attempt(s) that "+
			"cannot be excluded from this case (%s): an unattributable or unfinished attempt cannot be excluded "+
			"from a zero-egress claim",
			record.Name, len(unresolved), upstreamAttemptDetail(unresolved))
	}
	h.requireUpstreamCapture(cfg, record, nil, captures, 0)
}

// unresolvedAttempts returns the attempts whose evidence is not settled: those
// with no request id and those still in flight. They prove egress happened and
// cannot be assigned to — or excluded from — any single case.
func unresolvedAttempts(captures []upstreamCapture) []upstreamCapture {
	var unresolved []upstreamCapture
	for _, capture := range captures {
		if capture.unresolvedAttempt() {
			unresolved = append(unresolved, capture)
		}
	}
	return unresolved
}

// unattributedAttempts counts the recorded attempts that could not be tied to any
// request. They are evidence of egress, never evidence FOR a request: their only
// use is to explain a missing attribution instead of implying the agent never
// tried.
func unattributedAttempts(captures []upstreamCapture) int {
	count := 0
	for _, capture := range captures {
		if !capture.attributedAttempt() {
			count++
		}
	}
	return count
}

// validateCaptureRequestIDs enforces that the independent capture belongs to THIS
// run. A file that already holds attempts for other requests cannot prove which
// of its lines belong to the requests under test: a stale or shared capture could
// satisfy a served-generation requirement with evidence from an earlier run.
// Unattributed lines are allowed (they carry no request id) but never count.
func validateCaptureRequestIDs(records []acpWireCase, captures []upstreamCapture) string {
	known := make(map[string]struct{}, len(records))
	for _, record := range records {
		known[record.RequestID] = struct{}{}
	}
	for _, capture := range captures {
		if capture.RequestID == "" {
			continue
		}
		if _, ok := known[capture.RequestID]; ok {
			continue
		}
		return fmt.Sprintf("the upstream capture contains an attempt for request %q, which this gate run never made: "+
			"use a fresh capture file per run so served evidence cannot come from an earlier one", capture.RequestID)
	}
	return ""
}

// upstreamAttemptDetail renders every attempt of one request for a failure
// message, so a rejected or unreachable attempt is visible instead of looking
// like the agent never tried.
func upstreamAttemptDetail(attempts []upstreamCapture) string {
	if len(attempts) == 0 {
		return "no independent upstream attempt recorded"
	}
	parts := make([]string, 0, len(attempts))
	for _, attempt := range attempts {
		state := "served"
		switch {
		case attempt.InFlight:
			state = "IN FLIGHT (no outcome recorded)"
		case !attempt.servedGeneration():
			state = "NOT served"
			if attempt.Status != 0 {
				state += fmt.Sprintf(" (HTTP %d)", attempt.Status)
			}
			if attempt.Error != "" {
				state += ": " + attempt.Error
			}
		}
		parts = append(parts, fmt.Sprintf("%s/%s %s %s", attempt.Provider, attempt.Model, attempt.Path, state))
	}
	return strings.Join(parts, "; ")
}

// requireDispatches asserts the exact turn per request: one correlated
// dispatch/acknowledgement/terminal chain for every request an ACP member served,
// and ZERO turns for every request the bridge rejected, answered over HTTP or
// counted locally. Expected counts are derived from the branch this run takes
// (a cap-proof artifact makes the Messages fixtures ACP-eligible).
func (h *acpWireHarness) requireDispatches(cfg wiresEnv, records []acpWireCase) []turnEvidence {
	h.t.Helper()
	turns := joinTurnEvidence(h.t, loadTurnLines(h.t, cfg.BridgeLog))
	captures := loadUpstreamCaptures(h.t, cfg.UpstreamCapture)
	for _, record := range records {
		if reason := validateWireFixture(record); reason != "" {
			h.t.Fatalf("%s: %s (recorded request=%s)", record.Name, reason, record.Request)
		}
	}
	if reason := validateCaptureRequestIDs(records, captures); reason != "" {
		h.t.Fatalf("%s", reason)
	}

	byRequest := map[string][]*turnEvidence{}
	for _, entry := range turns {
		byRequest[entry.Dispatch.RequestID] = append(byRequest[entry.Dispatch.RequestID], entry)
	}

	expectedTurns := 0
	for _, record := range records {
		expected, stream := h.expectedTurns(cfg, record)
		expectedTurns += expected
		got := byRequest[record.RequestID]
		if len(got) != expected {
			h.t.Fatalf("%s (model=%q stream=%v) produced %d ACP turn(s), want %d: %s",
				record.Name, record.Model, record.Streaming, len(got), expected,
				turnAttributionHint(record, got))
		}
		if expected == 0 {
			// A rejected, counted or HTTP-served request must leave NO trace: no
			// correlated turn and no upstream attempt, served or not.
			h.requireNoDispatch(cfg, record, nil, captures)
			continue
		}
		if expected > 1 {
			h.t.Fatalf("%s expects %d turns; the gate only models one turn per request", record.Name, expected)
		}
		entry := got[0]
		if entry.Dispatch.RequestModel != record.Model {
			h.t.Fatalf("%s turn was attributed to request_model %q, want %q",
				record.Name, entry.Dispatch.RequestModel, record.Model)
		}
		if entry.Dispatch.Stream != stream {
			h.t.Fatalf("%s turn ran with stream=%v, want %v", record.Name, entry.Dispatch.Stream, stream)
		}
		h.requireTurnCoordinates(cfg, entry)
		// The nonce turn is expected to generate TWICE: the model asks for the
		// tool and a second request carries the result back. That corroborates a
		// model round trip; it does NOT prove MCP by itself — the nonce recovered
		// from the DECODED assistant content (requireMCPNonce) plus the fixture's
		// own invocation log are what prove the tool actually ran.
		minimum := 1
		if record.Name == "chat/mcp-nonce" {
			minimum = 2
		}
		h.requireUpstreamCapture(cfg, record, entry, captures, minimum)
	}

	if len(turns) != expectedTurns {
		h.t.Fatalf("bridge logged %d ACP turn(s), want exactly %d for this branch (cap_proven=%v): "+
			"an unattributed turn ran, or a served request never reached its ACP member",
			len(turns), expectedTurns, cfg.CapProven)
	}
	return turnEvidenceSlice(turns)
}

// expectedTurns derives the turn count one recorded request must produce.
func (h *acpWireHarness) expectedTurns(cfg wiresEnv, record acpWireCase) (int, bool) {
	if record.ExpectNoTurn || record.Endpoint == "/v1/messages/count_tokens" {
		return 0, false
	}
	acpModel := record.Model == cfg.Wrapper || record.Model == cfg.Slug
	switch record.Endpoint {
	case "/v1/responses", "/v1/chat/completions":
		if acpModel {
			return 1, record.Streaming
		}
		return 0, false
	case "/v1/messages":
		// The approved release branch refuses Messages for ACP members until a
		// shipping artifact proves per-turn output caps. With that proof the two
		// ACP models serve Messages through a real turn; a mixed wrapper and the
		// HTTP model never do.
		if acpModel && cfg.CapProven {
			return 1, record.Streaming
		}
		return 0, false
	default:
		return 0, false
	}
}

// requireTurnCoordinates asserts the pinned identity of one turn end to end:
// dispatch, runner acknowledgement and terminal outcome must agree, and the
// agent must have APPLIED the requested model option.
func (h *acpWireHarness) requireTurnCoordinates(cfg wiresEnv, entry *turnEvidence) {
	h.t.Helper()
	dispatch := entry.Dispatch
	started := *entry.Started
	result := *entry.Result

	if dispatch.RunnerID != cfg.RunnerID {
		h.t.Fatalf("turn %s ran on runner %q, want the pinned %q", dispatch.TurnID, dispatch.RunnerID, cfg.RunnerID)
	}
	if dispatch.ProfileID != cfg.Profile {
		h.t.Fatalf("turn %s used profile %q, want %q", dispatch.TurnID, dispatch.ProfileID, cfg.Profile)
	}
	if dispatch.InstanceID != cfg.Instance {
		h.t.Fatalf("turn %s used credential instance %q, want %q", dispatch.TurnID, dispatch.InstanceID, cfg.Instance)
	}
	if dispatch.CredentialVersion != cfg.Credential {
		h.t.Fatalf("turn %s used credential version %d, want %d", dispatch.TurnID, dispatch.CredentialVersion, cfg.Credential)
	}
	if dispatch.CredentialGeneration == "" || dispatch.CredentialGeneration == "none" {
		h.t.Fatalf("turn %s has no credential generation scope: an ACP credential must scope its health state", dispatch.TurnID)
	}
	if dispatch.ModelOption != cfg.ModelOption {
		h.t.Fatalf("turn %s requested model option %q, want the qualified %q", dispatch.TurnID, dispatch.ModelOption, cfg.ModelOption)
	}
	if len(dispatch.MCP) == 0 {
		h.t.Fatalf("turn %s negotiated no MCP server; the administrator-approved servers must be presented", dispatch.TurnID)
	}
	if !containsString(dispatch.MCP, cfg.MCPServer) {
		h.t.Fatalf("turn %s did not present the approved MCP server %q (presented: %v)",
			dispatch.TurnID, cfg.MCPServer, dispatch.MCP)
	}

	// The runner ACKNOWLEDGEMENT is the only proof of what the agent applied.
	if started.RunnerGeneration == 0 {
		h.t.Fatalf("turn %s acknowledgement reports no runner generation", dispatch.TurnID)
	}
	if started.ModelOption != cfg.ModelOption {
		h.t.Fatalf("turn %s acknowledgement requested model option %q, want the qualified %q",
			dispatch.TurnID, started.ModelOption, cfg.ModelOption)
	}
	// An EMPTY applied option is not evidence: the profile must report the exact
	// option the agent selected, and it must be the qualified one.
	if started.AppliedModelOption == "" {
		h.t.Fatalf("turn %s acknowledgement reports NO applied model option: the gate cannot prove the agent "+
			"selected the qualified model", dispatch.TurnID)
	}
	if started.AppliedModelOption != cfg.ModelOption {
		h.t.Fatalf("turn %s had model option %q applied by the agent, want %q",
			dispatch.TurnID, started.AppliedModelOption, cfg.ModelOption)
	}
	if started.ProfileID != dispatch.ProfileID || started.InstanceID != dispatch.InstanceID ||
		started.CredentialVersion != dispatch.CredentialVersion || started.RunnerID != dispatch.RunnerID {
		h.t.Fatalf("turn %s acknowledgement coordinates %+v disagree with the dispatch", dispatch.TurnID, started)
	}

	// The TERMINAL outcome repeats the identical coordinates: a terminal from a
	// different profile/instance/credential/model is not attributable to this
	// dispatch, so it cannot prove the turn the consumer saw.
	if result.RunnerGeneration == 0 {
		h.t.Fatalf("turn %s terminal reports no runner generation", dispatch.TurnID)
	}
	// The terminal generation must be the generation the ACKNOWLEDGEMENT named:
	// a terminal attributed to a different runner generation is not the turn the
	// consumer waited on.
	if started.RunnerGeneration != result.RunnerGeneration {
		h.t.Fatalf("turn %s terminal runner generation %d disagrees with the acknowledgement %d",
			dispatch.TurnID, result.RunnerGeneration, started.RunnerGeneration)
	}
	if started.CredentialGeneration != dispatch.CredentialGeneration {
		h.t.Fatalf("turn %s acknowledgement credential generation %q disagrees with the dispatch %q",
			dispatch.TurnID, started.CredentialGeneration, dispatch.CredentialGeneration)
	}
	if result.CredentialGeneration != dispatch.CredentialGeneration {
		h.t.Fatalf("turn %s terminal credential generation %q disagrees with the dispatch %q",
			dispatch.TurnID, result.CredentialGeneration, dispatch.CredentialGeneration)
	}
	if result.RunnerID != dispatch.RunnerID {
		h.t.Fatalf("turn %s terminal ran on runner %q, want %q", dispatch.TurnID, result.RunnerID, dispatch.RunnerID)
	}
	if result.ProfileID != dispatch.ProfileID {
		h.t.Fatalf("turn %s terminal profile %q disagrees with the dispatch %q",
			dispatch.TurnID, result.ProfileID, dispatch.ProfileID)
	}
	if result.InstanceID != dispatch.InstanceID {
		h.t.Fatalf("turn %s terminal instance %q disagrees with the dispatch %q",
			dispatch.TurnID, result.InstanceID, dispatch.InstanceID)
	}
	if result.CredentialVersion != dispatch.CredentialVersion {
		h.t.Fatalf("turn %s terminal credential version %d disagrees with the dispatch %d",
			dispatch.TurnID, result.CredentialVersion, dispatch.CredentialVersion)
	}
	if result.ModelOption == "" {
		h.t.Fatalf("turn %s terminal reports NO model option: the gate cannot prove which model generated the answer",
			dispatch.TurnID)
	}
	if result.ModelOption != cfg.ModelOption {
		h.t.Fatalf("turn %s terminal model option %q, want the qualified %q",
			dispatch.TurnID, result.ModelOption, cfg.ModelOption)
	}

	// The terminal outcome must be a real success, and the usage provenance must
	// never be the agent's context-window diagnostic.
	switch result.Outcome {
	case "success", "incomplete":
	default:
		h.t.Fatalf("turn %s ended with outcome %q, want a successful terminal", dispatch.TurnID, result.Outcome)
	}
	if result.UsageSource == "agent-context" {
		h.t.Fatalf("turn %s recorded the agent's context-window occupancy as turn usage", dispatch.TurnID)
	}
	if result.UsageReported && result.UsageSource != "agent-reported" {
		h.t.Fatalf("turn %s reported usage from source %q, want agent-reported", dispatch.TurnID, result.UsageSource)
	}
}

// turnAttributionHint renders what ran instead, for a failure message.
func turnAttributionHint(record acpWireCase, got []*turnEvidence) string {
	if len(got) == 0 {
		return "no turn carried this request's correlation id"
	}
	return fmt.Sprintf("turn(s) %v were attributed to this request", func() []string {
		ids := make([]string, 0, len(got))
		for _, entry := range got {
			ids = append(ids, entry.Dispatch.TurnID)
		}
		return ids
	}())
}

// turnEvidenceSlice returns the evidence in a stable order.
func turnEvidenceSlice(turns map[string]*turnEvidence) []turnEvidence {
	ids := make([]string, 0, len(turns))
	for id := range turns {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]turnEvidence, 0, len(ids))
	for _, id := range ids {
		out = append(out, *turns[id])
	}
	return out
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// ============================================================================
// Evidence
// ============================================================================

// writeSummary records the run summary, the environment (without the secret) and
// the digests of the artifacts the claims rest on.
func (h *acpWireHarness) writeSummary(records []acpWireCase, turns []turnEvidence, nonce string) {
	h.t.Helper()
	digest, err := hashFile(h.cfg.BridgeLog)
	if err != nil {
		h.t.Fatalf("digest bridge log: %v", err)
	}
	mcpSummary := []string{}
	dispatchSummary := make([]bridgeTurnLine, 0, len(turns))
	for _, entry := range turns {
		mcpSummary = append(mcpSummary, entry.Dispatch.MCP...)
		dispatchSummary = append(dispatchSummary, entry.Dispatch)
	}
	summary := map[string]any{
		"generated_at": time.Now().UTC().Format(time.RFC3339),
		"base_url":     h.cfg.BaseURL,
		"wrapper":      h.cfg.Wrapper,
		"direct_slug":  h.cfg.Slug,
		"mixed":        h.cfg.Mixed,
		"http_model":   h.cfg.HTTPModel,
		"model_option": h.cfg.ModelOption,
		"runner":       map[string]any{"runner_id": h.cfg.RunnerID, "profile": h.cfg.Profile, "instance": h.cfg.Instance, "credential_version": h.cfg.Credential},
		"cap_proven":   h.cfg.CapProven,
		"cap_evidence": h.cfg.CapEvidence,
		"artifact":     h.cfg.ArtifactDigest,
		"wire_matrix":  records,
		"turns": map[string]any{
			"count":       len(turns),
			"dispatches":  dispatchSummary,
			"mcp_servers": mcpSummary,
			"cap_proven":  h.cfg.CapProven,
		},
		"mcp_nonce":  nonce,
		"bridge_log": map[string]string{"path": h.cfg.BridgeLog, "sha256": digest},
		"limitations": []string{
			"Consumer-side SSE and collected bodies are asserted exactly; per-request turn correlation joins the bridge's dispatch, runner-acknowledgement and terminal-outcome log lines on a caller-supplied request id (public model, stream mode, pinned coordinates, applied model option).",
			"The MCP nonce gate needs the runnable HTTP MCP fixture (internal/e2e/acpqualification/mcpfixture): it generates a secret nonce at tool-call time and records it against a fresh invocation id. SSE transports and consumer function callbacks are out of scope for this profile.",
			"Images, client tools, tool history, system roles, sampling and token caps are refused for ACP members by design (fail closed).",
			"ACP Messages is only verified as truncating when a validated cap-proof artifact is supplied; otherwise the gate verifies the native 400 and the mixed-wrapper HTTP fallback.",
		},
	}
	encoded, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		h.t.Fatalf("encode summary: %v", err)
	}
	path := filepath.Join(h.cfg.OutDir, "summary.json")
	if err := os.WriteFile(path, encoded, 0o644); err != nil {
		h.t.Fatalf("write summary: %v", err)
	}
	h.t.Logf("ACP wire qualification evidence written to %s", path)
}

// hashFile returns the hex SHA-256 of a file.
func hashFile(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	sum := sha256.New()
	if _, err := io.Copy(sum, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// indexOf returns the first index of value, or -1.
func indexOf(values []string, value string) int {
	for index, candidate := range values {
		if candidate == value {
			return index
		}
	}
	return -1
}

// wireCaseNote explains what one case proves.
func wireCaseNote(endpoint string, stream bool) string {
	mode := "collected"
	if stream {
		mode = "streaming"
	}
	switch endpoint {
	case "/v1/responses":
		return "ACP text turn rendered on the Responses wire (" + mode + ")"
	case "/v1/chat/completions":
		return "ACP text turn rendered on the Chat Completions wire (" + mode + ")"
	case "/v1/messages":
		return "Messages eligibility gate for the approved Responses/Chat release branch (" + mode + ")"
	case "/v1/messages/count_tokens":
		return "local token estimate; must never start an agent turn"
	default:
		return endpoint + " (" + mode + ")"
	}
}

// redactToken removes the bearer token from any recorded body.
func redactToken(body, token string) string {
	if token == "" {
		return body
	}
	return strings.ReplaceAll(body, token, "***redacted***")
}

// TestWireGateAssertions self-tests the wire assertions on canonical frames, so a
// broken parser or an impossible assertion fails here instead of making the live
// gate unusable, and a weakened assertion fails a negative case. It needs no
// deployment and runs in a plain `-tags=e2e` sweep.
func TestWireGateAssertions(t *testing.T) {
	h := &acpWireHarness{t: t, cfg: wiresEnv{ModelOption: "opencode-go/glm-5"}}

	frames := []string{
		"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":\"qualified\"}}\n\n",
		"event: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":\"qualified\"}}\n\n",
		"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[]}}\n\n",
		"event: response.content_part.added\ndata: {\"type\":\"response.content_part.added\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"\"}}\n\n",
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"O\"}\n\n",
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"K\"}\n\n",
		"event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"text\":\"OK\"}\n\n",
		"event: response.content_part.done\ndata: {\"type\":\"response.content_part.done\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"OK\"}}\n\n",
		"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"id\":\"msg_1\",\"type\":\"message\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"OK\"}]}}\n\n",
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"qualified\",\"output_text\":\"OK\",\"output\":[{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"OK\"}]}]}}\n\n",
	}
	responsesBody := strings.Join(frames, "")
	h.requireResponsesStream(acpWireCase{Name: "responses/wrapper", Body: responsesBody}, "qualified")

	// The content_part.done text assertion is load-bearing: an empty part must
	// fail, not pass as "some part arrived".
	emptyPart := strings.Replace(responsesBody,
		`"type":"response.content_part.done","item_id":"msg_1","output_index":0,"content_index":0,"part":{"type":"output_text","text":"OK"}`,
		`"type":"response.content_part.done","item_id":"msg_1","output_index":0,"content_index":0,"part":{"type":"output_text","text":""}`, 1)
	if emptyPart == responsesBody {
		t.Fatal("self-test fixture no longer contains the content_part.done text to mutate")
	}
	h.expectFailure("content_part.done without the full text", func(n *acpWireHarness) {
		n.requireResponsesStream(acpWireCase{Name: "responses/empty-part", Body: emptyPart}, "qualified")
	})

	// A missing content_part.done is a lifecycle violation.
	missingPart := strings.Join(append(append([]string{}, frames[:7]...), frames[8:]...), "")
	h.expectFailure("stream without content_part.done", func(n *acpWireHarness) {
		n.requireResponsesStream(acpWireCase{Name: "responses/no-part-done", Body: missingPart}, "qualified")
	})

	// A frame whose type disagrees with its event name is not a typed event.
	missTyped := strings.Replace(responsesBody, `"type":"response.completed"`, `"type":"response.created"`, 1)
	h.expectFailure("frame with a mismatched type", func(n *acpWireHarness) {
		n.requireResponsesStream(acpWireCase{Name: "responses/mistyped", Body: missTyped}, "qualified")
	})

	// A terminal frame must stay last: content after it is a protocol bug.
	lateFrame := responsesBody + "event: ping\ndata: {\"type\":\"ping\"}\n\n"
	h.expectFailure("content after the terminal frame", func(n *acpWireHarness) {
		n.requireResponsesStream(acpWireCase{Name: "responses/late-frame", Body: lateFrame}, "qualified")
	})

	// The terminal identity is load-bearing: a completed event naming a DIFFERENT
	// response is not this request's terminal.
	foreignTerminal := strings.Replace(responsesBody,
		`"type":"response.completed","response":{"id":"resp_1"`,
		`"type":"response.completed","response":{"id":"resp_2"`, 1)
	if foreignTerminal == responsesBody {
		t.Fatal("self-test fixture no longer contains the terminal response id to mutate")
	}
	h.expectFailure("terminal for another response", func(n *acpWireHarness) {
		n.requireResponsesStream(acpWireCase{Name: "responses/foreign-terminal", Body: foreignTerminal}, "qualified")
	})

	// The item identity is load-bearing too: a done event for a DIFFERENT item is
	// not the item the stream opened.
	wrongItem := strings.Replace(responsesBody,
		`"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1"`,
		`"type":"response.output_item.done","output_index":0,"item":{"id":"msg_2"`, 1)
	if wrongItem == responsesBody {
		t.Fatal("self-test fixture no longer contains the output_item.done id to mutate")
	}
	h.expectFailure("output_item.done for another item", func(n *acpWireHarness) {
		n.requireResponsesStream(acpWireCase{Name: "responses/wrong-item", Body: wrongItem}, "qualified")
	})

	collected := `{"id":"resp_1","object":"response","status":"completed","model":"qualified","output_text":"OK","output":[{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"OK"}]}]}`
	h.requireCompletedResponse(acpWireCase{Name: "responses/collected", Body: collected}, "qualified")

	chatStream := strings.Join([]string{
		"data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qualified\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n",
		"data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qualified\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"OK\"}}]}\n\n",
		"data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qualified\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n",
		"data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qualified\",\"choices\":[],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":2,\"total_tokens\":13}}\n\n",
		"data: [DONE]\n\n",
	}, "")
	h.requireChatStream(acpWireCase{Name: "chat/wrapper", Body: chatStream}, "qualified")
	h.expectFailure("chat usage chunk without counts", func(n *acpWireHarness) {
		n.requireChatStream(acpWireCase{Name: "chat/no-counts", Body: strings.Replace(chatStream,
			`"usage":{"prompt_tokens":11,"completion_tokens":2,"total_tokens":13}`, `"usage":{}`, 1)}, "qualified")
	})
	// Usage is OPTIONAL: an agent that measured nothing must not force a
	// fabricated chunk, so the stream without the usage-only chunk passes.
	noUsage := strings.Replace(chatStream,
		"data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qualified\",\"choices\":[],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":2,\"total_tokens\":13}}\n\n", "", 1)
	h.requireChatStream(acpWireCase{Name: "chat/no-usage", Body: noUsage}, "qualified")
	// More than one usage-only chunk is still a protocol violation.
	doubled := strings.Replace(chatStream, "data: [DONE]\n\n",
		"data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qualified\",\"choices\":[],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":2,\"total_tokens\":13}}\n\ndata: [DONE]\n\n", 1)
	h.expectFailure("chat stream with two usage chunks", func(n *acpWireHarness) {
		n.requireChatStream(acpWireCase{Name: "chat/two-usage-chunks", Body: doubled}, "qualified")
	})
	// A chunk id of the wrong type is not a Chat chunk.
	badID := strings.Replace(chatStream, `"id":"chatcmpl-1"`, `"id":"msg_1"`, 1)
	h.expectFailure("chat chunk with a Responses id type", func(n *acpWireHarness) {
		n.requireChatStream(acpWireCase{Name: "chat/bad-id", Body: badID}, "qualified")
	})
	// Two end-of-stream sentinels are two terminals.
	doubledDone := chatStream + "data: [DONE]\n\n"
	h.expectFailure("chat stream with two [DONE] sentinels", func(n *acpWireHarness) {
		n.requireChatStream(acpWireCase{Name: "chat/two-done", Body: doubledDone}, "qualified")
	})

	// The native Messages wire of a SERVED request, collected and streaming.
	// The collected wire must carry the schema-valid usage object (required
	// integers), never null.
	messagesCollected := `{"id":"msg_1","type":"message","role":"assistant","model":"mixed","content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn","stop_sequence":"","usage":{"input_tokens":0,"output_tokens":0}}`
	h.requireMessagesNative(acpWireCase{Name: "messages/mixed", Body: messagesCollected, Status: http.StatusOK}, "mixed")
	h.expectFailure("messages without a stop reason", func(n *acpWireHarness) {
		n.requireMessagesNative(acpWireCase{Name: "messages/no-stop", Status: http.StatusOK,
			Body: strings.Replace(messagesCollected, `"stop_reason":"end_turn"`, `"stop_reason":""`, 1)}, "mixed")
	})
	h.expectFailure("messages without a usage field", func(n *acpWireHarness) {
		n.requireMessagesNative(acpWireCase{Name: "messages/no-usage", Status: http.StatusOK,
			Body: strings.Replace(messagesCollected, `"usage":{"input_tokens":0,"output_tokens":0}`, ``, 1)}, "mixed")
	})
	h.expectFailure("messages with a null usage", func(n *acpWireHarness) {
		n.requireMessagesNative(acpWireCase{Name: "messages/null-usage", Status: http.StatusOK,
			Body: strings.Replace(messagesCollected, `"usage":{"input_tokens":0,"output_tokens":0}`, `"usage":null`, 1)}, "mixed")
	})
	h.expectFailure("messages without usage.output_tokens", func(n *acpWireHarness) {
		n.requireMessagesNative(acpWireCase{Name: "messages/no-output-tokens", Status: http.StatusOK,
			Body: strings.Replace(messagesCollected, `"usage":{"input_tokens":0,"output_tokens":0}`, `"usage":{"input_tokens":0}`, 1)}, "mixed")
	})
	messagesStream := strings.Join([]string{
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"mixed\",\"content\":[],\"stop_reason\":\"\",\"stop_sequence\":\"\",\"usage\":{\"input_tokens\":0,\"output_tokens\":0}}}\n\n",
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"OK\"}}\n\n",
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\",\"stop_sequence\":\"\"},\"usage\":{\"input_tokens\":0,\"output_tokens\":2}}\n\n",
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
	}, "")
	h.requireMessagesNative(acpWireCase{Name: "messages/mixed-stream",
		Streaming: true, Status: http.StatusOK, Body: messagesStream}, "mixed")
	h.expectFailure("messages stream without message_stop", func(n *acpWireHarness) {
		trimmed := messagesStream[:strings.LastIndex(messagesStream, "event: message_stop")]
		n.requireMessagesNative(acpWireCase{Name: "messages/no-stop", Body: trimmed,
			Streaming: true, Status: http.StatusOK}, "mixed")
	})
	h.expectFailure("messages stream with two message_stop frames", func(n *acpWireHarness) {
		doubled := messagesStream + "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
		n.requireMessagesNative(acpWireCase{Name: "messages/two-stops", Body: doubled,
			Streaming: true, Status: http.StatusOK}, "mixed")
	})
	h.expectFailure("messages message_start with a null usage", func(n *acpWireHarness) {
		nulled := strings.Replace(messagesStream,
			`"usage":{"input_tokens":0,"output_tokens":0}}}`,
			`"usage":null}}}`, 1)
		if nulled == messagesStream {
			n.t.Fatalf("self-test fixture no longer contains the message_start usage to null")
		}
		n.requireMessagesNative(acpWireCase{Name: "messages/null-start-usage", Body: nulled,
			Streaming: true, Status: http.StatusOK}, "mixed")
	})
	h.expectFailure("messages message_delta without usage", func(n *acpWireHarness) {
		stripped := strings.Replace(messagesStream,
			`,"usage":{"input_tokens":0,"output_tokens":2}}}`,
			`}}`, 1)
		if stripped == messagesStream {
			n.t.Fatalf("self-test fixture no longer contains the message_delta usage to strip")
		}
		n.requireMessagesNative(acpWireCase{Name: "messages/no-delta-usage", Body: stripped,
			Streaming: true, Status: http.StatusOK}, "mixed")
	})

	// The correlation marker is embedded in a MODEL-VISIBLE field, so the
	// independent capture can recover it from the upstream request.
	tagged, err := withCorrelationMarker([]byte(`{"model":"m","messages":[{"role":"system","content":"s"},{"role":"user","content":"Reply OK"}]}`), "qual-0123456789abcdef")
	if err != nil {
		t.Fatalf("withCorrelationMarker: %v", err)
	}
	if !strings.Contains(string(tagged), correlationMarker("qual-0123456789abcdef")) {
		t.Fatalf("tagged body lost the marker: %s", tagged)
	}
	if !strings.Contains(string(tagged), "Reply OK") {
		t.Fatalf("tagged body lost the original prompt: %s", tagged)
	}
	if _, err := withCorrelationMarker([]byte(`{"model":"m"}`), "qual-0123456789abcdef"); err == nil {
		t.Fatal("a body with no prompt was tagged instead of rejected")
	}

	chatCollected := `{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"qualified","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}]}`
	h.requireChatCompletion(acpWireCase{Name: "chat/collected", Body: chatCollected}, "qualified")

	parsed := parseSSE(t, chatStream)
	if len(parsed) != 5 || parsed[4].Data != "[DONE]" {
		t.Fatalf("parseSSE frames = %d (last=%q), want 5 ending with [DONE]", len(parsed), parsed[len(parsed)-1].Data)
	}
	payload := decodeFrame(t, parsed[0])
	if payload["object"] != "chat.completion.chunk" {
		t.Fatalf("decodeFrame object = %v", payload["object"])
	}
}

// TestWireGateMCPNonceAssertion self-tests the nonce assertion: only a nonce in
// the DECODED assistant content proves the tool result reached the model.
func TestWireGateMCPNonceAssertion(t *testing.T) {
	h := &acpWireHarness{t: t}
	const nonce = "nonce-0123456789abcdef"

	inContent := `{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"qualified","choices":[{"index":0,"message":{"role":"assistant","content":"the secret is ` + nonce + `"},"finish_reason":"stop"}]}`
	if got := h.decodedAssistantContent(acpWireCase{Name: "chat/nonce", Body: inContent}); !strings.Contains(got, nonce) {
		t.Fatalf("decoded content = %q, want the nonce", got)
	}

	// The same nonce in an unrelated field must NOT count as a tool result: a
	// raw substring check would accept this.
	outsideContent := `{"id":"` + nonce + `","object":"chat.completion","created":1,"model":"qualified","choices":[{"index":0,"message":{"role":"assistant","content":"I could not call the tool"},"finish_reason":"stop"}]}`
	if got := h.decodedAssistantContent(acpWireCase{Name: "chat/nonce-outside", Body: outsideContent}); strings.Contains(got, nonce) {
		t.Fatalf("decoded content = %q, want no nonce outside the assistant content", got)
	}
	// A response with no choices has no assistant content at all.
	h.expectFailure("chat response without a choice", func(n *acpWireHarness) {
		n.decodedAssistantContent(acpWireCase{Name: "chat/no-choice", Body: `{"object":"chat.completion","choices":[]}`})
	})
}

// TestWireGateTurnCorrelation self-tests the per-request turn assertions: a
// rejection must prove zero turns, a served request must prove exactly one
// correlated dispatch → acknowledgement → terminal chain, and a context-window
// usage report must fail the gate.
func TestWireGateTurnCorrelation(t *testing.T) {
	cfg := wiresEnv{
		Wrapper:     "qualified",
		Slug:        "acp/acp-direct",
		Mixed:       "mixed",
		ModelOption: "opencode-go/glm-5",
		RunnerID:    "runner-1",
		Profile:     "opencode",
		Instance:    "inst-1",
		Credential:  3,
		MCPServer:   "nonce-tool",
	}
	dispatch := func() bridgeTurnLine {
		return bridgeTurnLine{
			Msg: "acp turn dispatch", RequestModel: "qualified", RequestID: "qual-1",
			TurnID: "turn-1", RunnerID: "runner-1", ProfileID: "opencode", InstanceID: "inst-1",
			CredentialVersion: 3, CredentialGeneration: "gen-3", ModelOption: "opencode-go/glm-5",
			MCP: []string{"nonce-tool"}, Stream: false,
		}
	}
	started := func() bridgeTurnLine {
		line := dispatch()
		line.Msg = "acp turn started"
		line.RunnerGeneration = 7
		line.AppliedModelOption = "opencode-go/glm-5"
		return line
	}
	result := func() bridgeTurnLine {
		line := dispatch()
		line.Msg = "acp turn result"
		line.RunnerGeneration = 7
		line.Outcome = "success"
		line.UsageReported = true
		line.UsageSource = "agent-reported"
		return line
	}

	h := &acpWireHarness{t: t, cfg: cfg}
	turns := joinTurnEvidence(t, []bridgeTurnLine{dispatch(), started(), result()})
	if len(turns) != 1 {
		t.Fatalf("joined turns = %d, want 1", len(turns))
	}
	h.requireTurnCoordinates(cfg, turns["turn-1"])

	// A rejection expectation: zero turns for the request id it was sent with.
	record := acpWireCase{Name: "messages/wrapper", Endpoint: "/v1/messages", Model: "qualified", RequestID: "qual-rejected"}
	if expected, _ := h.expectedTurns(cfg, record); expected != 0 {
		t.Fatalf("a Messages rejection was expected to start %d turn(s), want 0", expected)
	}
	// The same request becomes eligible only on the cap-proof branch.
	proven := cfg
	proven.CapProven = true
	hProven := &acpWireHarness{t: t, cfg: proven}
	if expected, stream := hProven.expectedTurns(proven, record); expected != 1 || stream != record.Streaming {
		t.Fatalf("cap-proof branch expectation = %d turns (stream=%v), want 1", expected, stream)
	}

	// A context-window diagnostic must never be accepted as turn usage.
	bad := result()
	bad.UsageSource = "agent-context"
	h.expectFailure("context-window usage as turn usage", func(n *acpWireHarness) {
		badTurns := joinTurnEvidence(n.t, []bridgeTurnLine{dispatch(), started(), bad})
		n.requireTurnCoordinates(cfg, badTurns["turn-1"])
	})

	// A turn that never reached a terminal must fail the join.
	h.expectFailure("turn without a terminal outcome", func(n *acpWireHarness) {
		joinTurnEvidence(n.t, []bridgeTurnLine{dispatch(), started()})
	})
	// A turn whose acknowledgement carries other coordinates must fail.
	wrong := started()
	wrong.CredentialVersion = 4
	h.expectFailure("acknowledgement with other coordinates", func(n *acpWireHarness) {
		n.requireTurnCoordinates(cfg, joinTurnEvidence(n.t, []bridgeTurnLine{dispatch(), wrong, result()})["turn-1"])
	})

	// An EMPTY applied model option is not evidence of model selection.
	noApplied := started()
	noApplied.AppliedModelOption = ""
	h.expectFailure("acknowledgement without an applied model", func(n *acpWireHarness) {
		n.requireTurnCoordinates(cfg, joinTurnEvidence(n.t, []bridgeTurnLine{dispatch(), noApplied, result()})["turn-1"])
	})

	// A different applied model option is a different model than the qualified
	// one, even when it is non-empty.
	otherApplied := started()
	otherApplied.AppliedModelOption = "opencode-go/other-model"
	h.expectFailure("acknowledgement with another applied model", func(n *acpWireHarness) {
		n.requireTurnCoordinates(cfg, joinTurnEvidence(n.t, []bridgeTurnLine{dispatch(), otherApplied, result()})["turn-1"])
	})

	// The terminal must repeat the dispatch's coordinates: a terminal from a
	// different profile cannot prove the turn the consumer saw.
	for _, mutate := range []struct {
		name  string
		apply func(*bridgeTurnLine)
	}{
		{"terminal from another profile", func(line *bridgeTurnLine) { line.ProfileID = "other-profile" }},
		{"terminal from another instance", func(line *bridgeTurnLine) { line.InstanceID = "inst-2" }},
		{"terminal for another credential version", func(line *bridgeTurnLine) { line.CredentialVersion = 9 }},
		{"terminal without a model option", func(line *bridgeTurnLine) { line.ModelOption = "" }},
		{"terminal without a runner generation", func(line *bridgeTurnLine) { line.RunnerGeneration = 0 }},
	} {
		mutate := mutate
		h.expectFailure(mutate.name, func(n *acpWireHarness) {
			bad := result()
			mutate.apply(&bad)
			n.requireTurnCoordinates(cfg, joinTurnEvidence(n.t, []bridgeTurnLine{dispatch(), started(), bad})["turn-1"])
		})
	}

	// Independent upstream evidence: the capture must name the qualified pair for
	// the served request, must not exist for a request with no turn, and must be
	// correlated to the dispatched turn.
	entry := turns["turn-1"]
	served := acpWireCase{Name: "responses/wrapper", Endpoint: "/v1/responses", Model: "qualified", RequestID: "qual-1"}
	good := []upstreamCapture{{RequestID: "qual-1", TurnID: "turn-1", Provider: "opencode-go", Model: "glm-5"}}
	h.requireUpstreamCapture(cfg, served, entry, good, 1)

	// A tool round trip generates twice in the same turn: both lines are the
	// qualified pair, and the multi-generation requirement is satisfied.
	h.requireUpstreamCapture(cfg, served, entry, append(append([]upstreamCapture{}, good...), good[0]), 2)
	h.expectFailure("multi-generation request with one generation", func(n *acpWireHarness) {
		n.requireUpstreamCapture(cfg, served, entry, good, 2)
	})

	for _, bad := range []struct {
		name     string
		captures []upstreamCapture
	}{
		{"no upstream capture", nil},
		{"capture for another provider", []upstreamCapture{{RequestID: "qual-1", TurnID: "turn-1", Provider: "other", Model: "glm-5"}}},
		{"capture for another model", []upstreamCapture{{RequestID: "qual-1", TurnID: "turn-1", Provider: "opencode-go", Model: "other-model"}}},
		{"capture for another turn", []upstreamCapture{{RequestID: "qual-1", TurnID: "turn-9", Provider: "opencode-go", Model: "glm-5"}}},
		{"one of two generations from another provider", []upstreamCapture{good[0], {RequestID: "qual-1", TurnID: "turn-1", Provider: "other", Model: "glm-5"}}},
	} {
		bad := bad
		h.expectFailure(bad.name, func(n *acpWireHarness) {
			n.requireUpstreamCapture(cfg, served, entry, bad.captures, 1)
		})
	}
	h.expectFailure("upstream work without a dispatch", func(n *acpWireHarness) {
		rejected := acpWireCase{Name: "messages/wrapper", Endpoint: "/v1/messages", Model: "qualified", RequestID: "qual-rejected"}
		n.requireUpstreamCapture(cfg, rejected, nil, []upstreamCapture{{
			RequestID: "qual-rejected", Provider: "opencode-go", Model: "glm-5",
		}}, 0)
	})

	// A model option that is not provider/model cannot be checked, so it fails.
	badOption := cfg
	badOption.ModelOption = "glm-5"
	if _, _, ok := qualifiedUpstreamPair(badOption.ModelOption); ok {
		t.Fatal("a bare model option was accepted as a qualified pair")
	}
}

// expectFailure asserts the given assertion fails. It exists so the self-tests
// above cannot silently weaken into no-ops.
func (h *acpWireHarness) expectFailure(name string, assert func(*acpWireHarness)) {
	h.t.Helper()
	recorder := &failureRecorder{}
	nested := &acpWireHarness{t: recorder, cfg: h.cfg, client: h.client}
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				if _, ok := recovered.(fatalfSentinel); !ok {
					panic(recovered)
				}
			}
		}()
		assert(nested)
	}()
	if !recorder.failed {
		h.t.Fatalf("the assertion accepted %s; it must fail", name)
	}
	h.t.Logf("self-test: %s correctly fails with: %s", name, recorder.message)
}

// expectFailureContaining is expectFailure that also checks WHY the assertion
// failed: a test proving a rule is enforced must see the RULE's own message, not
// an incidental failure from a neighbouring check.
func (h *acpWireHarness) expectFailureContaining(name, want string, assert func(*acpWireHarness)) {
	h.t.Helper()
	recorder := &failureRecorder{}
	nested := &acpWireHarness{t: recorder, cfg: h.cfg, client: h.client}
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				if _, ok := recovered.(fatalfSentinel); !ok {
					panic(recovered)
				}
			}
		}()
		assert(nested)
	}()
	if !recorder.failed {
		h.t.Fatalf("the assertion accepted %s; it must fail", name)
	}
	if !strings.Contains(recorder.message, want) {
		h.t.Fatalf("%s failed for the wrong reason: %s (want %q)", name, recorder.message, want)
	}
}

// failureRecorder records the first Fatalf of a self-test assertion.
type failureRecorder struct {
	failed  bool
	message string
}

// Helper implements gateT.
func (r *failureRecorder) Helper() {}

// Fatalf implements gateT: the assertion "failed" as required by the self-test.
func (r *failureRecorder) Fatalf(format string, args ...any) {
	if !r.failed {
		r.failed = true
		r.message = fmt.Sprintf(format, args...)
	}
	panic(fatalfSentinel{})
}

// Logf implements gateT.
func (r *failureRecorder) Logf(string, ...any) {}

// fatalfSentinel unwinds an assertion the self-test expects to fail.
type fatalfSentinel struct{}
