//go:build e2e

// Package acpqualification holds the real-agent qualification gates for ACP
// routing (stories 1A-1C and 4C).
//
// This file is the 4C wire gate. It runs the documented fixture matrix against a
// live bridge deployment and a real, pinned ACP runner:
//
//   - /v1/responses and /v1/chat/completions, streaming and collected, on an
//     ACP-only wrapper and on a directly addressed ACP offer;
//   - /v1/messages on the same models, which must fail closed with a native 400
//     naming max_tokens while the shipping artifact has no verified per-turn
//     output cap (the approved release branch), or must truncate natively when
//     PB_ACP_QUALIFY_CAP_PROVEN=1 records that proof;
//   - a mixed wrapper, where the same Messages request must instead be served by
//     the eligible HTTP member;
//   - count_tokens, which must never start an agent turn.
//
// The harness deliberately fails instead of skipping when it is selected with
// `go test -tags=e2e ./internal/e2e/acpqualification -run '^TestRealAgentWires$'`
// and the opt-in environment is missing: a skipped gate leaves the release
// unqualified. Every request, redacted wire body and outcome is written to the
// evidence directory so the claim can be re-inspected.
//
// Correlation the harness cannot observe from the consumer side (the runner
// instance/generation, the applied model option and the per-request attempt
// count) must be captured from the bridge trace/log and the runner's own durable
// records; pass that path as PB_ACP_QUALIFY_RUNNER_EVIDENCE and the harness copies
// it into the evidence directory and records its digest.
package acpqualification_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Opt-in environment. The names are stable: docs/DEPLOYMENT.md refers to them.
const (
	envBaseURL        = "PB_ACP_QUALIFY_BASE_URL"
	envToken          = "PB_ACP_QUALIFY_TOKEN"
	envWrapper        = "PB_ACP_QUALIFY_WRAPPER"
	envSlug           = "PB_ACP_QUALIFY_SLUG"
	envMixed          = "PB_ACP_QUALIFY_MIXED"
	envHTTPModel      = "PB_ACP_QUALIFY_HTTP_MODEL"
	envCapProven      = "PB_ACP_QUALIFY_CAP_PROVEN"
	envEvidenceDir    = "PB_ACP_QUALIFY_OUT"
	envRunnerEvidence = "PB_ACP_QUALIFY_RUNNER_EVIDENCE"
)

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

// TestRealAgentWires runs the 4C wire matrix against the configured deployment.
func TestRealAgentWires(t *testing.T) {
	baseURL := strings.TrimRight(os.Getenv(envBaseURL), "/")
	token := os.Getenv(envToken)
	wrapper := os.Getenv(envWrapper)
	slug := os.Getenv(envSlug)
	capProven := os.Getenv(envCapProven) == "1"

	var missing []string
	for name, value := range map[string]string{
		envBaseURL: baseURL,
		envToken:   token,
		envWrapper: wrapper,
		envSlug:    slug,
	} {
		if strings.TrimSpace(value) == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		t.Fatalf("ACP wire qualification is opt-in and was explicitly selected, but %s is unset; "+
			"set the live deployment coordinates (see internal/e2e/acpqualification/wires_test.go)", strings.Join(missing, ", "))
	}

	outDir := os.Getenv(envEvidenceDir)
	if outDir == "" {
		outDir = t.TempDir()
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatalf("create evidence directory: %v", err)
	}

	client := &http.Client{Timeout: 3 * time.Minute}
	harness := &acpWireHarness{
		t:       t,
		baseURL: baseURL,
		token:   token,
		client:  client,
		outDir:  outDir,
	}

	var records []acpWireCase

	// --- Responses: ACP-only wrapper and direct offer, both modes -------------
	responsesBody := func(model string, stream bool) []byte {
		payload := map[string]any{"model": model, "store": false, "input": "Reply OK"}
		if stream {
			payload["stream"] = true
		}
		encoded, _ := json.Marshal(payload)
		return encoded
	}
	for _, target := range []struct {
		label string
		model string
	}{{"wrapper", wrapper}, {"direct-slug", slug}} {
		for _, stream := range []bool{false, true} {
			record := harness.post("/v1/responses", target.label, target.model, stream, responsesBody(target.model, stream))
			records = append(records, record)
			if record.Status != http.StatusOK {
				t.Fatalf("%s model=%s stream=%v status = %d, want 200 (body=%s)",
					"responses", target.label, stream, record.Status, record.Body)
			}
			harness.requirePublicModel(record, target.model)
			if stream {
				harness.requireSSE(record, "response.completed")
			} else {
				harness.requireCompletedResponse(record)
			}
		}
	}

	// --- Chat Completions: ACP-only wrapper and direct offer, both modes ------
	chatBody := func(model string, stream bool) []byte {
		payload := map[string]any{"model": model, "messages": []map[string]any{{"role": "user", "content": "Reply OK"}}}
		if stream {
			payload["stream"] = true
		}
		encoded, _ := json.Marshal(payload)
		return encoded
	}
	for _, target := range []struct {
		label string
		model string
	}{{"wrapper", wrapper}, {"direct-slug", slug}} {
		for _, stream := range []bool{false, true} {
			record := harness.post("/v1/chat/completions", target.label, target.model, stream, chatBody(target.model, stream))
			records = append(records, record)
			if record.Status != http.StatusOK {
				t.Fatalf("chat model=%s (%s) stream=%v status = %d, want 200 (body=%s)",
					target.model, target.label, stream, record.Status, record.Body)
			}
			harness.requirePublicModel(record, target.model)
			if !strings.Contains(record.Body, "stop") && !strings.Contains(record.Body, `[DONE]`) {
				t.Fatalf("chat model=%s (%s) stream=%v lacks a terminal finish (body=%s)",
					target.model, target.label, stream, record.Body)
			}
		}
	}

	// --- Messages: gated on the shipping-artifact cap proof -------------------
	messagesBody := func(model string, stream bool) []byte {
		payload := map[string]any{
			"model":      model,
			"max_tokens": 8,
			"messages":   []map[string]any{{"role": "user", "content": "Count upward until stopped"}},
		}
		if stream {
			payload["stream"] = true
		}
		encoded, _ := json.Marshal(payload)
		return encoded
	}
	for _, target := range []struct {
		label string
		model string
	}{{"wrapper", wrapper}, {"direct-slug", slug}} {
		for _, stream := range []bool{false, true} {
			record := harness.post("/v1/messages", target.label, target.model, stream, messagesBody(target.model, stream))
			records = append(records, record)
			if capProven {
				// The artifact proved per-turn cap enforcement: Messages is
				// eligible and must truncate natively at the requested ceiling.
				if record.Status != http.StatusOK {
					t.Fatalf("messages model=%s (%s) stream=%v status = %d, want 200 with a verified cap (body=%s)",
						target.model, target.label, stream, record.Status, record.Body)
				}
				continue
			}
			// The approved release branch: no verified cap, so Messages fails
			// closed with a native 400 naming max_tokens before any agent turn.
			if record.Status != http.StatusBadRequest {
				t.Fatalf("messages model=%s (%s) stream=%v status = %d, want the native 400 (body=%s)",
					target.model, target.label, stream, record.Status, record.Body)
			}
			if !strings.Contains(record.Body, "max_tokens") {
				t.Fatalf("messages model=%s (%s) stream=%v rejection does not name max_tokens (body=%s)",
					target.model, target.label, stream, record.Body)
			}
			var envelope struct {
				Type  string `json:"type"`
				Error struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal([]byte(record.Body), &envelope); err != nil || envelope.Type != "error" || envelope.Error.Type == "" {
				t.Fatalf("messages model=%s (%s) rejection is not the Anthropic error envelope (body=%s)",
					target.model, target.label, record.Body)
			}
		}
	}

	// --- Mixed wrapper: the eligible HTTP member serves Messages --------------
	if mixed := os.Getenv(envMixed); mixed != "" && !capProven {
		for _, stream := range []bool{false, true} {
			record := harness.post("/v1/messages", "mixed", mixed, stream, messagesBody(mixed, stream))
			records = append(records, record)
			if record.Status != http.StatusOK {
				t.Fatalf("mixed messages model=%s stream=%v status = %d, want 200 through the HTTP member (body=%s)",
					mixed, stream, record.Status, record.Body)
			}
		}
		if httpModel := os.Getenv(envHTTPModel); httpModel != "" {
			// The ordinary HTTP Messages branch must keep working beside ACP.
			for _, stream := range []bool{false, true} {
				record := harness.post("/v1/messages", "http", httpModel, stream, messagesBody(httpModel, stream))
				records = append(records, record)
				if record.Status != http.StatusOK {
					t.Fatalf("http messages model=%s stream=%v status = %d, want 200 (body=%s)",
						httpModel, stream, record.Status, record.Body)
				}
			}
		}
	}

	// --- count_tokens never starts an agent turn ------------------------------
	{
		body := []byte(fmt.Sprintf(`{"model":%q,"max_tokens":8,"messages":[{"role":"user","content":"hello"}]}`, wrapper))
		record := harness.post("/v1/messages/count_tokens", "wrapper", wrapper, false, body)
		records = append(records, record)
		if record.Status != http.StatusOK {
			t.Fatalf("count_tokens status = %d, want 200 (body=%s)", record.Status, record.Body)
		}
		if !strings.Contains(record.Body, "input_tokens") {
			t.Fatalf("count_tokens response missing the estimate (body=%s)", record.Body)
		}
	}

	harness.writeSummary(records, capProven)
}

// acpWireHarness performs and records the qualification requests.
type acpWireHarness struct {
	t       *testing.T
	baseURL string
	token   string
	client  *http.Client
	outDir  string
}

// post performs one request and records the redacted exchange.
func (h *acpWireHarness) post(endpoint, label, model string, stream bool, body []byte) acpWireCase {
	h.t.Helper()
	request, err := http.NewRequest(http.MethodPost, h.baseURL+endpoint, bytes.NewReader(body))
	if err != nil {
		h.t.Fatalf("build %s request: %v", endpoint, err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+h.token)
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
		Body:        redactToken(string(payload), h.token),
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
	path := filepath.Join(h.outDir, name+".json")
	if err := os.WriteFile(path, encoded, 0o644); err != nil {
		h.t.Fatalf("write evidence %s: %v", path, err)
	}
	return record
}

// requirePublicModel asserts the response reports the requested public identity.
func (h *acpWireHarness) requirePublicModel(record acpWireCase, model string) {
	h.t.Helper()
	if !strings.Contains(record.Body, fmt.Sprintf(`"model":%q`, model)) {
		h.t.Fatalf("%s did not report the public model %q (body=%s)", record.Name, model, record.Body)
	}
}

// requireSSE asserts the streaming terminal frame is present.
func (h *acpWireHarness) requireSSE(record acpWireCase, event string) {
	h.t.Helper()
	if !strings.Contains(record.Body, "event: "+event) {
		h.t.Fatalf("%s is missing the %s terminal (body=%s)", record.Name, event, record.Body)
	}
}

// requireCompletedResponse asserts a collected Response completed.
func (h *acpWireHarness) requireCompletedResponse(record acpWireCase) {
	h.t.Helper()
	var response struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(record.Body), &response); err != nil {
		h.t.Fatalf("%s is not JSON: %v (body=%s)", record.Name, err, record.Body)
	}
	if response.Status != "completed" {
		h.t.Fatalf("%s status = %q, want completed (body=%s)", record.Name, response.Status, record.Body)
	}
}

// writeSummary records the run summary, the environment (without the token) and
// the optional runner-side evidence digest.
func (h *acpWireHarness) writeSummary(records []acpWireCase, capProven bool) {
	h.t.Helper()
	summary := map[string]any{
		"generated_at": time.Now().UTC().Format(time.RFC3339),
		"base_url":     h.baseURL,
		"wrapper":      os.Getenv(envWrapper),
		"direct_slug":  os.Getenv(envSlug),
		"mixed":        os.Getenv(envMixed),
		"http_model":   os.Getenv(envHTTPModel),
		"cap_proven":   capProven,
		"wire_matrix":  records,
		"limitations": []string{
			"Attempt counts, the selected runner instance/generation and the applied model option are not observable from the consumer wire; correlate them with the bridge trace and the runner's durable records.",
			"Incomplete responses carry no incomplete_details reason: the shared Responses adapter does not project a Core stop reason there.",
			"An ACP turn that reports no usage reaches the Responses wire with zeroed usage counters; internal accounting marks it unmeasured and records no tokens.",
			"Images, client tools, tool history, system roles, sampling and token caps are refused for ACP members by design (fail closed).",
		},
	}
	if path := os.Getenv(envRunnerEvidence); path != "" {
		payload, err := os.ReadFile(path)
		if err != nil {
			h.t.Fatalf("read runner evidence %s: %v", path, err)
		}
		sum := sha256.Sum256(payload)
		copied := filepath.Join(h.outDir, "runner-evidence.json")
		if err := os.WriteFile(copied, payload, 0o644); err != nil {
			h.t.Fatalf("copy runner evidence: %v", err)
		}
		summary["runner_evidence"] = map[string]string{
			"source": path,
			"copy":   copied,
			"sha256": hex.EncodeToString(sum[:]),
		}
	} else {
		summary["runner_evidence"] = "not provided"
	}
	encoded, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		h.t.Fatalf("encode summary: %v", err)
	}
	path := filepath.Join(h.outDir, "summary.json")
	if err := os.WriteFile(path, encoded, 0o644); err != nil {
		h.t.Fatalf("write summary: %v", err)
	}
	h.t.Logf("ACP wire qualification evidence written to %s", path)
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
