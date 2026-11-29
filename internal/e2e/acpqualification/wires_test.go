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
//   - one real read-only HTTP MCP tool invocation, correlated by a fresh nonce
//     between the MCP fixture server and the model answer.
//
// Correlation uses the bridge's structured JSON log: every dispatched ACP turn
// logs `msg="acp turn dispatch"` with the pinned runner, profile, credential
// generation and the exact model option. The harness asserts the exact number
// and coordinates of those dispatches, so a mock, an HTTP success or a "skipped"
// ACP member cannot satisfy the gate, and a rejected request proves zero turns.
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
	envBaseURL        = "PB_ACP_QUALIFY_BASE_URL"
	envToken          = "PB_ACP_QUALIFY_TOKEN"
	envWrapper        = "PB_ACP_QUALIFY_WRAPPER"
	envSlug           = "PB_ACP_QUALIFY_SLUG"
	envMixed          = "PB_ACP_QUALIFY_MIXED"
	envHTTPModel      = "PB_ACP_QUALIFY_HTTP_MODEL"
	envModelOption    = "PB_ACP_QUALIFY_MODEL_OPTION"
	envRunnerID       = "PB_ACP_QUALIFY_RUNNER_ID"
	envProfile        = "PB_ACP_QUALIFY_PROFILE"
	envInstance       = "PB_ACP_QUALIFY_INSTANCE"
	envCredential     = "PB_ACP_QUALIFY_CREDENTIAL_VERSION"
	envWireOut        = "PB_ACP_QUALIFY_OUT"
	envBridgeLog      = "PB_ACP_QUALIFY_BRIDGE_LOG"
	envMCPNonceURL    = "PB_ACP_QUALIFY_MCP_NONCE_URL"
	envMCPInvocation  = "PB_ACP_QUALIFY_MCP_INVOCATION_URL"
	envMCPServer      = "PB_ACP_QUALIFY_MCP_SERVER"
	envMCPPrompt      = "PB_ACP_QUALIFY_MCP_PROMPT"
	envCapProven      = "PB_ACP_QUALIFY_CAP_PROVEN"
	envCapEvidence    = "PB_ACP_QUALIFY_CAP_EVIDENCE"
	envArtifactDigest = "PB_ACP_QUALIFY_ARTIFACT_DIGEST"
)

// qualificationCapTokens is the Messages max_tokens of the documented fixture.
const qualificationCapTokens = 8

// wiresEnv is the validated deployment and correlation configuration.
type wiresEnv struct {
	BaseURL        string
	Token          string
	Wrapper        string
	Slug           string
	Mixed          string
	HTTPModel      string
	ModelOption    string
	RunnerID       string
	Profile        string
	Instance       string
	Credential     uint64
	OutDir         string
	BridgeLog      string
	MCPNonceURL    string
	MCPInvocation  string
	MCPServer      string
	MCPPrompt      string
	CapProven      bool
	CapEvidence    string
	ArtifactDigest string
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
	for _, stream := range []bool{false, true} {
		record := harness.post("/v1/messages", "mixed", cfg.Mixed, stream, messagesBody(cfg.Mixed, stream))
		records = append(records, record)
		if record.Status != http.StatusOK {
			t.Fatalf("mixed messages model=%s stream=%v status = %d, want 200 through the HTTP member (body=%s)",
				cfg.Mixed, stream, record.Status, record.Body)
		}
	}

	// The ordinary HTTP Messages branch must keep working beside ACP.
	for _, stream := range []bool{false, true} {
		record := harness.post("/v1/messages", "http", cfg.HTTPModel, stream, messagesBody(cfg.HTTPModel, stream))
		records = append(records, record)
		if record.Status != http.StatusOK {
			t.Fatalf("http messages model=%s stream=%v status = %d, want 200 (body=%s)",
				cfg.HTTPModel, stream, record.Status, record.Body)
		}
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
	dispatches := harness.requireDispatches(cfg)

	harness.writeSummary(records, dispatches, nonce)
}

// requireWiresEnv validates the opt-in environment. A missing coordinate fails
// when the test was explicitly selected and skips only during a package sweep.
func requireWiresEnv(t *testing.T) wiresEnv {
	t.Helper()
	cfg := wiresEnv{
		BaseURL:        strings.TrimRight(strings.TrimSpace(os.Getenv(envBaseURL)), "/"),
		Token:          strings.TrimSpace(os.Getenv(envToken)),
		Wrapper:        strings.TrimSpace(os.Getenv(envWrapper)),
		Slug:           strings.TrimSpace(os.Getenv(envSlug)),
		Mixed:          strings.TrimSpace(os.Getenv(envMixed)),
		HTTPModel:      strings.TrimSpace(os.Getenv(envHTTPModel)),
		ModelOption:    strings.TrimSpace(os.Getenv(envModelOption)),
		RunnerID:       strings.TrimSpace(os.Getenv(envRunnerID)),
		Profile:        strings.TrimSpace(os.Getenv(envProfile)),
		Instance:       strings.TrimSpace(os.Getenv(envInstance)),
		BridgeLog:      strings.TrimSpace(os.Getenv(envBridgeLog)),
		MCPNonceURL:    strings.TrimSpace(os.Getenv(envMCPNonceURL)),
		MCPInvocation:  strings.TrimSpace(os.Getenv(envMCPInvocation)),
		MCPServer:      strings.TrimSpace(os.Getenv(envMCPServer)),
		MCPPrompt:      os.Getenv(envMCPPrompt),
		CapProven:      os.Getenv(envCapProven) == "1",
		CapEvidence:    strings.TrimSpace(os.Getenv(envCapEvidence)),
		ArtifactDigest: strings.TrimSpace(os.Getenv(envArtifactDigest)),
	}

	required := map[string]string{
		envBaseURL:       cfg.BaseURL,
		envToken:         cfg.Token,
		envWrapper:       cfg.Wrapper,
		envSlug:          cfg.Slug,
		envMixed:         cfg.Mixed,
		envHTTPModel:     cfg.HTTPModel,
		envModelOption:   cfg.ModelOption,
		envRunnerID:      cfg.RunnerID,
		envProfile:       cfg.Profile,
		envInstance:      cfg.Instance,
		envCredential:    strings.TrimSpace(os.Getenv(envCredential)),
		envBridgeLog:     cfg.BridgeLog,
		envMCPNonceURL:   cfg.MCPNonceURL,
		envMCPInvocation: cfg.MCPInvocation,
		envMCPServer:     cfg.MCPServer,
		envMCPPrompt:     cfg.MCPPrompt,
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
	if !strings.Contains(cfg.MCPPrompt, "{nonce}") {
		t.Fatalf("%s must contain the {nonce} placeholder", envMCPPrompt)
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
	Name        string          `json:"name"`
	Endpoint    string          `json:"endpoint"`
	Model       string          `json:"model"`
	Streaming   bool            `json:"streaming"`
	Request     json.RawMessage `json:"request"`
	Status      int             `json:"status"`
	ContentType string          `json:"content_type"`
	// Body is the redacted response payload (SSE frames are kept verbatim
	// except for the bearer token, which never appears in a body).
	Body string `json:"body"`
	// Note records what this case is supposed to prove.
	Note string `json:"note"`
}

// acpWireHarness performs and records the qualification requests.
type acpWireHarness struct {
	t      *testing.T
	cfg    wiresEnv
	client *http.Client
}

// post performs one request and records the redacted exchange.
func (h *acpWireHarness) post(endpoint, label, model string, stream bool, body []byte) acpWireCase {
	h.t.Helper()
	request, err := http.NewRequest(http.MethodPost, h.cfg.BaseURL+endpoint, bytes.NewReader(body))
	if err != nil {
		h.t.Fatalf("build %s request: %v", endpoint, err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+h.cfg.Token)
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
		Status     string `json:"status"`
		Model      string `json:"model"`
		OutputText string `json:"output_text"`
		Output     []struct {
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
	if len(response.Output) == 0 {
		h.t.Fatalf("%s has no output items (body=%s)", record.Name, record.Body)
	}
	var text string
	for _, item := range response.Output {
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
}

// sseFrame is one parsed SSE frame.
type sseFrame struct {
	Event string
	Data  string
}

// parseSSE splits an SSE body into frames, preserving order.
func parseSSE(t *testing.T, body string) []sseFrame {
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
func decodeFrame(t *testing.T, frame sseFrame) map[string]any {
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

// requireResponsesStream asserts the exact Responses lifecycle: one created, one
// in_progress after it, item lifecycle before the deltas, deltas that add up to
// the terminal output_text, and exactly one successful terminal.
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
	for index, frame := range frames {
		payload := decodeFrame(h.t, frame)
		event := frame.Event
		if event == "" && payload != nil {
			if typ, ok := payload["type"].(string); ok {
				event = typ
			}
		}
		counts[event]++
		order = append(order, event)
		switch event {
		case "response.output_text.delta":
			delta, _ := payload["delta"].(string)
			deltas.WriteString(delta)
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
	createdAt := indexOf(order, "response.created")
	inProgressAt := indexOf(order, "response.in_progress")
	if inProgressAt < createdAt {
		h.t.Fatalf("%s in_progress precedes created (%v)", record.Name, order)
	}
	addedAt := indexOf(order, "response.output_item.added")
	deltaAt := indexOf(order, "response.output_text.delta")
	if addedAt < 0 || deltaAt < 0 {
		h.t.Fatalf("%s is missing item lifecycle or deltas (%v)", record.Name, order)
	}
	if addedAt > deltaAt {
		h.t.Fatalf("%s emitted text before the output item was added (%v)", record.Name, order)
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
	outputText, _ := response["output_text"].(string)
	if outputText != deltas.String() {
		h.t.Fatalf("%s terminal output_text = %q, want the deltas %q", record.Name, outputText, deltas.String())
	}
	if terminalIndex != len(frames)-1 {
		h.t.Fatalf("%s emitted frames after the terminal: %v", record.Name, order[terminalIndex+1:])
	}
}

// requireChatCompletion asserts a collected Chat completion with the public model.
func (h *acpWireHarness) requireChatCompletion(record acpWireCase, model string) {
	h.t.Helper()
	var response struct {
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
		finishAt      = -1
		usageAt       = -1
		errorFrames   int
		contentChunks int
	)
	for index, frame := range frames {
		if frame.Data == "[DONE]" {
			doneAt = index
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
			h.t.Fatalf("%s chunk object = %v, want chat.completion.chunk", record.Name, payload["object"])
		}
		if payload["model"] != model {
			h.t.Fatalf("%s chunk model = %v, want %q", record.Name, payload["model"], model)
		}
		chunkID, _ := payload["id"].(string)
		if chunkID == "" {
			h.t.Fatalf("%s chunk has no id", record.Name)
		}
		if id == "" {
			id = chunkID
		} else if id != chunkID {
			h.t.Fatalf("%s chunk id changed from %q to %q", record.Name, id, chunkID)
		}
		choices, _ := payload["choices"].([]any)
		if len(choices) == 0 {
			if _, hasUsage := payload["usage"]; !hasUsage {
				h.t.Fatalf("%s emitted an empty-choices chunk without usage", record.Name)
			}
			usageChunks++
			usageAt = index
			continue
		}
		if len(choices) != 1 {
			h.t.Fatalf("%s chunk choices = %d, want 1", record.Name, len(choices))
		}
		choice, _ := choices[0].(map[string]any)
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
	if usageChunks != 1 {
		h.t.Fatalf("%s usage chunks = %d, want 1 with stream_options.include_usage", record.Name, usageChunks)
	}
	if usageAt < finishAt {
		h.t.Fatalf("%s usage chunk precedes the finish chunk", record.Name)
	}
	if doneAt != len(frames)-1 {
		h.t.Fatalf("%s [DONE] is not the last frame (index %d of %d)", record.Name, doneAt, len(frames)-1)
	}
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

// requireMessagesTruncation asserts the cap-proof branch: a native 200 that
// stopped at the requested ceiling.
func (h *acpWireHarness) requireMessagesTruncation(record acpWireCase, model string, stream bool) {
	h.t.Helper()
	if record.Status != http.StatusOK {
		h.t.Fatalf("messages model=%s stream=%v status = %d, want 200 with a verified cap (body=%s)",
			model, stream, record.Status, record.Body)
	}
	if !strings.Contains(record.Body, "max_tokens") {
		h.t.Fatalf("messages model=%s stream=%v did not stop at the requested cap (body=%s)", model, stream, record.Body)
	}
}

// ============================================================================
// MCP nonce fixture
// ============================================================================

// mcpNonce fetches one fresh nonce from the MCP fixture server.
func (h *acpWireHarness) mcpNonce() string {
	h.t.Helper()
	response, err := h.client.Get(h.cfg.MCPNonceURL)
	if err != nil {
		h.t.Fatalf("fetch MCP nonce: %v", err)
	}
	defer response.Body.Close()
	payload, _ := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	if response.StatusCode != http.StatusOK {
		h.t.Fatalf("MCP nonce endpoint status = %d (body=%s)", response.StatusCode, payload)
	}
	var decoded struct {
		Nonce string `json:"nonce"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil || decoded.Nonce == "" {
		h.t.Fatalf("MCP nonce endpoint returned no nonce (body=%s)", payload)
	}
	return decoded.Nonce
}

// mcpInvocations lists the nonces the read-only MCP tool has been asked for.
func (h *acpWireHarness) mcpInvocations() []string {
	h.t.Helper()
	response, err := h.client.Get(h.cfg.MCPInvocation)
	if err != nil {
		h.t.Fatalf("fetch MCP invocation log: %v", err)
	}
	defer response.Body.Close()
	payload, _ := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode != http.StatusOK {
		h.t.Fatalf("MCP invocation endpoint status = %d (body=%s)", response.StatusCode, payload)
	}
	var decoded struct {
		Invocations []struct {
			Nonce string `json:"nonce"`
		} `json:"invocations"`
	}
	if err := json.Unmarshal(payload, &decoded); err != nil {
		h.t.Fatalf("decode MCP invocation log: %v (body=%s)", err, payload)
	}
	seen := make([]string, 0, len(decoded.Invocations))
	for _, invocation := range decoded.Invocations {
		if invocation.Nonce != "" {
			seen = append(seen, invocation.Nonce)
		}
	}
	return seen
}

// requireMCPNonce drives one real read-only MCP tool invocation and correlates it
// with the model answer: the tool must run exactly once for this nonce, the model
// must report the nonce it fetched, and no tool traffic may leak onto the
// consumer wire.
func (h *acpWireHarness) requireMCPNonce(cfg wiresEnv) (acpWireCase, string) {
	h.t.Helper()
	nonce := h.mcpNonce()
	before := h.mcpInvocations()
	prompt := strings.ReplaceAll(cfg.MCPPrompt, "{nonce}", nonce)
	body, _ := json.Marshal(map[string]any{
		"model":    cfg.Wrapper,
		"messages": []map[string]any{{"role": "user", "content": prompt}},
	})
	record := h.post("/v1/chat/completions", "mcp-nonce", cfg.Wrapper, false, body)
	if record.Status != http.StatusOK {
		h.t.Fatalf("MCP nonce turn status = %d, want 200 (body=%s)", record.Status, record.Body)
	}
	h.requireChatCompletion(record, cfg.Wrapper)
	if !strings.Contains(record.Body, nonce) {
		h.t.Fatalf("the model answer does not report the nonce %q: the MCP tool result never reached it (body=%s)",
			nonce, record.Body)
	}
	if strings.Contains(record.Body, "tool_calls") || strings.Contains(record.Body, "tool_use") {
		h.t.Fatalf("agent MCP traffic leaked onto the consumer wire (body=%s)", record.Body)
	}
	after := h.mcpInvocations()
	count := 0
	for _, seen := range after {
		if seen == nonce {
			count++
		}
	}
	previous := 0
	for _, seen := range before {
		if seen == nonce {
			previous++
		}
	}
	if count-previous != 1 {
		h.t.Fatalf("the read-only MCP tool ran for nonce %q %d times, want exactly 1 (invocations=%d)",
			nonce, count-previous, len(after))
	}
	return record, nonce
}

// ============================================================================
// Bridge turn evidence
// ============================================================================

// turnDispatch is one `acp turn dispatch` line from the bridge's JSON log.
type turnDispatch struct {
	Msg                  string   `json:"msg"`
	RequestModel         string   `json:"request_model"`
	TurnID               string   `json:"turn_id"`
	Provider             string   `json:"provider"`
	Offer                string   `json:"offer"`
	RunnerID             string   `json:"runner_id"`
	ProfileID            string   `json:"profile_id"`
	InstanceID           string   `json:"instance_id"`
	CredentialVersion    uint64   `json:"credential_version"`
	CredentialGeneration string   `json:"credential_generation"`
	ModelOption          string   `json:"model_option"`
	MCP                  []string `json:"mcp"`
	Stream               bool     `json:"stream"`
}

// loadDispatches reads the bridge JSON log and returns the ACP dispatches.
func loadDispatches(t *testing.T, path string) []turnDispatch {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open bridge log %s: %v", path, err)
	}
	defer file.Close()
	var out []turnDispatch
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 64<<10), 4<<20)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var entry turnDispatch
		if err := json.Unmarshal(line, &entry); err != nil {
			continue
		}
		if entry.Msg == "acp turn dispatch" {
			out = append(out, entry)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan bridge log %s: %v", path, err)
	}
	return out
}

// requireDispatches asserts the exact dispatches behind the wire matrix: one per
// ACP-eligible request, the pinned runner/profile/credential generation on every
// one, the exact model option, and zero turns for the rejected and mixed
// requests.
func (h *acpWireHarness) requireDispatches(cfg wiresEnv) []turnDispatch {
	h.t.Helper()
	dispatches := loadDispatches(h.t, cfg.BridgeLog)
	// The matrix sends, per public ACP target, a Responses and a Chat request in
	// both modes: 2 targets x 2 endpoints x 2 modes = 8 turns, plus the MCP nonce
	// turn. Rejected Messages requests, count_tokens and the mixed/HTTP fallbacks
	// must add zero.
	expected := map[string]map[bool]int{}
	add := func(model string, stream bool, count int) {
		if expected[model] == nil {
			expected[model] = map[bool]int{}
		}
		expected[model][stream] += count
	}
	add(cfg.Wrapper, false, 2) // Responses collected + Chat collected
	add(cfg.Wrapper, true, 2)  // Responses streaming + Chat streaming
	add(cfg.Slug, false, 2)
	add(cfg.Slug, true, 2)
	add(cfg.Wrapper, false, 1) // MCP nonce turn

	total := 0
	for _, modes := range expected {
		for _, count := range modes {
			total += count
		}
	}
	if len(dispatches) != total {
		h.t.Fatalf("bridge dispatched %d ACP turns, want exactly %d for this matrix: "+
			"a rejected or mixed/HTTP request started an agent turn, or a request never reached its ACP member",
			len(dispatches), total)
	}
	got := map[string]map[bool]int{}
	for _, dispatch := range dispatches {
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
		if dispatch.RequestModel == cfg.Mixed || dispatch.RequestModel == cfg.HTTPModel {
			h.t.Fatalf("turn %s ran for %q, which must be served by an HTTP member", dispatch.TurnID, dispatch.RequestModel)
		}
		// The MCP nonce turn is attributed to the wrapper in collected mode and
		// carries the approved MCP server; both are counted separately so the
		// per-model totals below stay exact.
		if got[dispatch.RequestModel] == nil {
			got[dispatch.RequestModel] = map[bool]int{}
		}
		got[dispatch.RequestModel][dispatch.Stream]++
	}
	for model, modes := range got {
		for stream, count := range modes {
			if expected[model][stream] != count {
				h.t.Fatalf("bridge dispatched %d turn(s) for model=%q stream=%v, want %d",
					count, model, stream, expected[model][stream])
			}
		}
	}
	approvedMCP := false
	for _, dispatch := range dispatches {
		for _, name := range dispatch.MCP {
			if name == cfg.MCPServer {
				approvedMCP = true
			}
		}
	}
	if !approvedMCP {
		h.t.Fatalf("no dispatch presented the administrator-approved MCP server %q (approved: %v)", cfg.MCPServer, mcpNames(dispatches))
	}
	return dispatches
}

// mcpNames lists every MCP server name any dispatch presented.
func mcpNames(dispatches []turnDispatch) []string {
	seen := map[string]struct{}{}
	var out []string
	for _, dispatch := range dispatches {
		for _, name := range dispatch.MCP {
			if _, dup := seen[name]; dup {
				continue
			}
			seen[name] = struct{}{}
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// ============================================================================
// Evidence
// ============================================================================

// writeSummary records the run summary, the environment (without the secret) and
// the digests of the artifacts the claims rest on.
func (h *acpWireHarness) writeSummary(records []acpWireCase, dispatches []turnDispatch, nonce string) {
	h.t.Helper()
	digest, err := hashFile(h.cfg.BridgeLog)
	if err != nil {
		h.t.Fatalf("digest bridge log: %v", err)
	}
	mcpSummary := []string{}
	for _, dispatch := range dispatches {
		mcpSummary = append(mcpSummary, dispatch.MCP...)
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
			"count":       len(dispatches),
			"dispatches":  dispatches,
			"mcp_servers": mcpSummary,
		},
		"mcp_nonce":  nonce,
		"bridge_log": map[string]string{"path": h.cfg.BridgeLog, "sha256": digest},
		"limitations": []string{
			"Consumer-side SSE and collected bodies are asserted exactly; per-request turn correlation uses the bridge's structured dispatch log (count, public model, stream mode, pinned coordinates, model option).",
			"The MCP nonce gate requires an HTTP MCP fixture that serves a fresh nonce and an invocation log; SSE transports and consumer function callbacks are out of scope for this profile.",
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
// gate unusable. It needs no deployment and runs in a plain `-tags=e2e` sweep.
func TestWireGateAssertions(t *testing.T) {
	h := &acpWireHarness{t: t, cfg: wiresEnv{ModelOption: "opencode-go/glm-5"}}

	responsesBody := strings.Join([]string{
		"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":\"qualified\"}}\n\n",
		"event: response.in_progress\ndata: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"in_progress\",\"model\":\"qualified\"}}\n\n",
		"event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"item\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[]}}\n\n",
		"event: response.content_part.added\ndata: {\"type\":\"response.content_part.added\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"part\":{\"type\":\"output_text\",\"text\":\"\"}}\n\n",
		"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"delta\":\"OK\"}\n\n",
		"event: response.output_text.done\ndata: {\"type\":\"response.output_text.done\",\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"text\":\"OK\"}\n\n",
		"event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"OK\"}]}}\n\n",
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"qualified\",\"output_text\":\"OK\",\"output\":[{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"OK\"}]}]}}\n\n",
	}, "")
	h.requireResponsesStream(acpWireCase{Name: "responses/wrapper", Body: responsesBody}, "qualified")
	collected := `{"object":"response","status":"completed","model":"qualified","output_text":"OK","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"OK"}]}]}`
	h.requireCompletedResponse(acpWireCase{Name: "responses/collected", Body: collected}, "qualified")

	chatStream := strings.Join([]string{
		"data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qualified\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"},\"finish_reason\":null}]}\n\n",
		"data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qualified\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"OK\"}}]}\n\n",
		"data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qualified\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n",
		"data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"qualified\",\"choices\":[],\"usage\":{\"prompt_tokens\":11,\"completion_tokens\":2,\"total_tokens\":13}}\n\n",
		"data: [DONE]\n\n",
	}, "")
	h.requireChatStream(acpWireCase{Name: "chat/wrapper", Body: chatStream}, "qualified")

	chatCollected := `{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"qualified","choices":[{"index":0,"message":{"role":"assistant","content":"OK"},"finish_reason":"stop"}]}`
	h.requireChatCompletion(acpWireCase{Name: "chat/collected", Body: chatCollected}, "qualified")

	frames := parseSSE(t, chatStream)
	if len(frames) != 5 || frames[4].Data != "[DONE]" {
		t.Fatalf("parseSSE frames = %d (last=%q), want 5 ending with [DONE]", len(frames), frames[len(frames)-1].Data)
	}
	payload := decodeFrame(t, frames[0])
	if payload["object"] != "chat.completion.chunk" {
		t.Fatalf("decodeFrame object = %v", payload["object"])
	}
}
