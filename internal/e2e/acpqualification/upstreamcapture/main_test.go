// Package main tests the runnable independent upstream capture producer.
//
// The producer is the gate's independent evidence, so these tests pin exactly
// what the gate relies on: a marker in the prompt becomes the request_id, the
// model comes from the upstream request body, a turn that generates twice
// produces two lines, and an unattributable request produces none.

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const messagesAnswer = `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn"}`
const chatAnswer = `{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`
const chatChunk = `{"id":"chatcmpl-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"hi"}}]}`
const chatFinish = `{"id":"chatcmpl-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`
const messagesStart = `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant"}}`
const messagesTextStart = `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`
const messagesBlockStop = `{"type":"content_block_stop","index":0}`
const messagesDelta = `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"OK"}}`
const messagesEnd = `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`

func sseData(payload string) string { return "data: " + payload + "\n\n" }

// testProxy starts the capture proxy in front of a fake upstream and returns the
// proxy URL, the capture path, and a recorder of what the upstream received.
func testProxy(t *testing.T, header string) (string, string, *upstreamRecorder) {
	t.Helper()
	recorder := &upstreamRecorder{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		recorder.mu.Lock()
		recorder.paths = append(recorder.paths, r.URL.Path)
		recorder.bodies = append(recorder.bodies, string(body))
		recorder.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/messages"):
			fmt.Fprint(w, messagesAnswer)
		case strings.HasSuffix(r.URL.Path, "/chat/completions"):
			fmt.Fprint(w, chatAnswer)
		default:
			fmt.Fprint(w, `{"ok":true}`)
		}
	}))
	t.Cleanup(upstream.Close)
	parsed, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatalf("parse upstream URL: %v", err)
	}
	capturePath := filepath.Join(t.TempDir(), "capture.jsonl")
	writer, err := newCaptureWriter(capturePath)
	if err != nil {
		t.Fatalf("newCaptureWriter: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	handler := proxyHandler(parsed, "opencode-go", header, markerPattern(defaultMarkerPrefix), writer)
	proxy := httptest.NewServer(handler)
	t.Cleanup(proxy.Close)
	return proxy.URL, capturePath, recorder
}

// upstreamRecorder records the requests the upstream received.
type upstreamRecorder struct {
	mu     sync.Mutex
	paths  []string
	bodies []string
}

// lines reads the capture file.
func readCapture(t *testing.T, path string) []captureLine {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open capture: %v", err)
	}
	defer file.Close()
	var out []captureLine
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var entry captureLine
		if err := json.Unmarshal(line, &entry); err != nil {
			t.Fatalf("decode capture line %q: %v", line, err)
		}
		out = append(out, entry)
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan capture: %v", err)
	}
	return out
}

// resolvedAttempts joins an attempt's start and outcome lines by attempt_id, the
// way the gate does: ONE entry per upstream attempt. An attempt with only a start
// line stays at phase "start" — its outcome is UNKNOWN (in flight, or killed), and
// the gate must never read it as a generation.
func resolvedAttempts(lines []captureLine) []captureLine {
	order := make([]string, 0, len(lines))
	byID := make(map[string]*captureLine, len(lines))
	for _, line := range lines {
		id := line.AttemptID
		if id == "" {
			// A producer without attempt ids wrote whole lines.
			copied := line
			id = fmt.Sprintf("#%d", len(order))
			byID[id] = &copied
			order = append(order, id)
			continue
		}
		entry, ok := byID[id]
		if !ok {
			copied := line
			byID[id] = &copied
			order = append(order, id)
			continue
		}
		if line.Phase == phaseOutcome {
			entry.Phase = line.Phase
			entry.Status = line.Status
			entry.Served = line.Served
			entry.Error = line.Error
			entry.At = line.At
		}
	}
	out := make([]captureLine, 0, len(order))
	for _, id := range order {
		out = append(out, *byID[id])
	}
	return out
}

// post sends one upstream-shaped request through the proxy.
func post(t *testing.T, proxyURL, path, body string, header http.Header) {
	t.Helper()
	request, err := http.NewRequest(http.MethodPost, proxyURL+path, strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	request.Header.Set("Content-Type", "application/json")
	for key, values := range header {
		for _, value := range values {
			request.Header.Set(key, value)
		}
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("proxy status = %d, want the upstream 200", response.StatusCode)
	}
}

// TestCaptureRecordsOneLinePerGeneration proves the marker in the prompt becomes
// the request id and the model comes from the forwarded body.
func TestCaptureRecordsOneLinePerGeneration(t *testing.T) {
	proxyURL, capturePath, recorder := testProxy(t, "")
	body := `{"model":"glm-5","messages":[{"role":"user","content":"hello qual-0123456789abcdef"}]}`
	post(t, proxyURL, "/v1/messages", body, nil)

	lines := resolvedAttempts(readCapture(t, capturePath))
	if len(lines) != 1 {
		t.Fatalf("capture lines = %d, want 1 (%+v)", len(lines), lines)
	}
	line := lines[0]
	if line.RequestID != "qual-0123456789abcdef" {
		t.Fatalf("request_id = %q, want the marker from the prompt", line.RequestID)
	}
	if line.Provider != "opencode-go" || line.Model != "glm-5" {
		t.Fatalf("capture line = %+v, want the configured provider and the forwarded model", line)
	}
	if line.Path != "/v1/messages" {
		t.Fatalf("path = %q, want the upstream path", line.Path)
	}
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	if len(recorder.bodies) != 1 || recorder.bodies[0] != body {
		t.Fatalf("the upstream received a different body than the agent sent: %+v", recorder.bodies)
	}
}

// TestCaptureSupportsMultipleGenerationsPerTurn proves a tool round trip (a
// second model request in the same turn) records one line per generation, all
// correlated to the same request id.
func TestCaptureSupportsMultipleGenerationsPerTurn(t *testing.T) {
	proxyURL, capturePath, _ := testProxy(t, "")
	first := `{"model":"glm-5","messages":[{"role":"user","content":"call the tool qual-aaaaaaaaaaaaaaaa"}]}`
	second := `{"model":"glm-5","messages":[{"role":"user","content":"call the tool qual-aaaaaaaaaaaaaaaa"},{"role":"assistant","content":null},{"role":"tool","content":"nonce"}]}`
	post(t, proxyURL, "/v1/messages", first, nil)
	post(t, proxyURL, "/chat/completions", second, nil)

	lines := resolvedAttempts(readCapture(t, capturePath))
	if len(lines) != 2 {
		t.Fatalf("capture lines = %d, want 2 (one per upstream generation): %+v", len(lines), lines)
	}
	for _, line := range lines {
		if line.RequestID != "qual-aaaaaaaaaaaaaaaa" {
			t.Fatalf("line %+v lost the turn correlation", line)
		}
		if line.Model != "glm-5" {
			t.Fatalf("line %+v has the wrong model", line)
		}
	}
}

// TestCaptureRecordsUnattributableAttempts proves the capture never invents an
// attribution, but never hides egress either: a generation request without a
// marker or without a parseable model is recorded with attributed=false (and the
// reason), while a non-generating path is not recorded at all. Without these
// lines "no evidence for this request" and "nothing reached the upstream" would
// be indistinguishable.
func TestCaptureRecordsUnattributableAttempts(t *testing.T) {
	proxyURL, capturePath, recorder := testProxy(t, "")
	post(t, proxyURL, "/v1/messages", `{"model":"glm-5","messages":[{"role":"user","content":"no marker here"}]}`, nil)
	post(t, proxyURL, "/v1/messages", `{"messages":[{"role":"user","content":"qual-bbbbbbbbbbbbbbbb"}]}`, nil)
	post(t, proxyURL, "/v1/models", `{"model":"glm-5"}`, nil)
	post(t, proxyURL, "/v1/messages", `not json qual-cccccccccccccccc`, nil)

	lines := resolvedAttempts(readCapture(t, capturePath))
	if len(lines) != 3 {
		t.Fatalf("capture lines = %d, want 3 unattributed attempts (the model listing is not a generation): %+v",
			len(lines), lines)
	}
	for _, line := range lines {
		if line.Attributed {
			t.Fatalf("line %+v claims an attribution it does not have", line)
		}
		if line.Attribution == "" {
			t.Fatalf("line %+v carries no reason for being unattributed", line)
		}
		if line.Error != "" {
			// The attribution note is NOT an outcome error: a served attempt that
			// carried it would contradict its own evidence.
			t.Fatalf("line %+v carries an outcome error beside its attribution note", line)
		}
	}
	if lines[0].Model != "glm-5" || lines[0].RequestID != "" {
		t.Fatalf("markerless attempt = %+v, want the model and no request id", lines[0])
	}
	for _, line := range lines[1:] {
		if line.Model != "" {
			t.Fatalf("line %+v has no parseable model, but the capture invented one", line)
		}
	}
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	if len(recorder.paths) != 4 {
		t.Fatalf("upstream saw %d requests, want all 4 forwarded (%v)", len(recorder.paths), recorder.paths)
	}
}

// TestCaptureUsesCorrelationHeaderWhenConfigured proves an explicit header takes
// precedence, so a deployment that propagates request ids does not depend on the
// prompt carrying a marker.
func TestCaptureUsesCorrelationHeaderWhenConfigured(t *testing.T) {
	proxyURL, capturePath, _ := testProxy(t, "X-Provider-Bridge-Request-Id")
	header := http.Header{}
	header.Set("X-Provider-Bridge-Request-Id", "qual-dddddddddddddddd")
	post(t, proxyURL, "/v1/chat/completions", `{"model":"glm-5","messages":[{"role":"user","content":"hello"}]}`, header)

	lines := resolvedAttempts(readCapture(t, capturePath))
	if len(lines) != 1 || lines[0].RequestID != "qual-dddddddddddddddd" {
		t.Fatalf("capture = %+v, want the request id from the correlation header", lines)
	}
}

// TestCaptureForwardErrorIsRecordedAsAFailedAttempt proves a failed forward is
// RECORDED as an attempt with served=false: the upstream is down, the proxy
// answers 502, and the gate can see that egress happened without producing an
// answer instead of the failure silently disappearing from the evidence.
func TestCaptureForwardErrorIsRecordedAsAFailedAttempt(t *testing.T) {
	parsed, err := url.Parse("http://127.0.0.1:1")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	capturePath := filepath.Join(t.TempDir(), "capture.jsonl")
	writer, err := newCaptureWriter(capturePath)
	if err != nil {
		t.Fatalf("newCaptureWriter: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	proxy := httptest.NewServer(proxyHandler(parsed, "opencode-go", "", markerPattern(defaultMarkerPrefix), writer))
	t.Cleanup(proxy.Close)
	request, err := http.NewRequest(http.MethodPost, proxy.URL+"/v1/messages",
		strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"qual-eeeeeeeeeeeeeeee"}]}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 when the upstream is unreachable", response.StatusCode)
	}
	lines := resolvedAttempts(readCapture(t, capturePath))
	if len(lines) != 1 {
		t.Fatalf("capture = %+v, want one recorded ATTEMPT for the failed forward", lines)
	}
	if lines[0].Served {
		t.Fatalf("a failed forward was recorded as a served generation: %+v", lines[0])
	}
	if lines[0].Status != http.StatusBadGateway || lines[0].Error == "" {
		t.Fatalf("failed attempt = %+v, want 502 and a reason", lines[0])
	}
}

// TestCaptureWriterIsAppendOnlyAndComplete proves two writers in sequence keep
// every line: the gate may start the producer before the run and read it after.
func TestCaptureWriterIsAppendOnlyAndComplete(t *testing.T) {
	path := filepath.Join(t.TempDir(), "capture.jsonl")
	for i := 0; i < 3; i++ {
		writer, err := newCaptureWriter(path)
		if err != nil {
			t.Fatalf("newCaptureWriter: %v", err)
		}
		if err := writer.append(captureLine{RequestID: fmt.Sprintf("qual-%016x", i), Provider: "p", Model: "m"}); err != nil {
			t.Fatalf("append: %v", err)
		}
		_ = writer.Close()
	}
	lines := readCapture(t, path)
	if len(lines) != 3 {
		t.Fatalf("capture lines = %d, want 3", len(lines))
	}
	for i, line := range lines {
		if line.RequestID != fmt.Sprintf("qual-%016x", i) {
			t.Fatalf("line %d = %+v, want the appended order", i, line)
		}
	}
}

// TestMarkerPattern pins the token shape the gate relies on.
func TestMarkerPattern(t *testing.T) {
	pattern := markerPattern(defaultMarkerPrefix)
	if got := pattern.FindString("prefix qual-0123456789abcdef suffix"); got != "qual-0123456789abcdef" {
		t.Fatalf("matched %q, want the 16-hex token", got)
	}
	if got := pattern.FindString("qual-xyz"); got != "" {
		t.Fatalf("matched %q, want no match for a non-hex token", got)
	}
}

// make sure the timestamp helper is exercised deterministically.
func TestCaptureLineCarriesTimestamp(t *testing.T) {
	writer := &captureWriter{now: func() time.Time { return time.Unix(0, 0).UTC() }}
	line := captureLine{RequestID: "qual-1", Provider: "p", Model: "m", At: writer.now().UTC().Format(time.RFC3339Nano)}
	if line.At != "1970-01-01T00:00:00Z" {
		t.Fatalf("timestamp = %q", line.At)
	}
}

// recordingUpstream is a fake upstream that answers with a chosen status and
// records the Host header it received.
type recordingUpstream struct {
	status int
	mu     sync.Mutex
	hosts  []string
	paths  []string
}

func (u *recordingUpstream) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.hosts = append(u.hosts, r.Host)
		u.paths = append(u.paths, r.URL.Path)
		u.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(u.status)
		fmt.Fprint(w, `{"ok":false}`)
	}
}

// startCaptureProxy starts the capture proxy in front of the given upstream URL
// and returns the proxy URL and the capture path.
func startCaptureProxy(t *testing.T, upstreamURL string) (string, string) {
	t.Helper()
	parsed, err := url.Parse(upstreamURL)
	if err != nil {
		t.Fatalf("parse upstream URL: %v", err)
	}
	capturePath := filepath.Join(t.TempDir(), "capture.jsonl")
	writer, err := newCaptureWriter(capturePath)
	if err != nil {
		t.Fatalf("newCaptureWriter: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	proxy := httptest.NewServer(proxyHandler(parsed, "opencode-go", "", markerPattern(defaultMarkerPrefix), writer))
	t.Cleanup(proxy.Close)
	return proxy.URL, capturePath
}

// TestCaptureRecordsRejectedAttempts proves a non-2xx answer is logged with
// served=false and its status, so the gate can distinguish "the agent never
// reached the upstream" from "the upstream rejected the generation".
func TestCaptureRecordsRejectedAttempts(t *testing.T) {
	upstream := &recordingUpstream{status: http.StatusTooManyRequests}
	server := httptest.NewServer(upstream.handler())
	t.Cleanup(server.Close)
	proxyURL, capturePath := startCaptureProxy(t, server.URL)

	body := `{"model":"glm-5","messages":[{"role":"user","content":"hello qual-0123456789abcdef"}]}`
	request, err := http.NewRequest(http.MethodPost, proxyURL+"/v1/messages", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("proxy status = %d, want the upstream 429", response.StatusCode)
	}

	lines := resolvedAttempts(readCapture(t, capturePath))
	if len(lines) != 1 {
		t.Fatalf("capture lines = %d, want the rejected attempt recorded: %+v", len(lines), lines)
	}
	if lines[0].Served || lines[0].Status != http.StatusTooManyRequests {
		t.Fatalf("rejected attempt = %+v, want served=false and status 429", lines[0])
	}
	if lines[0].RequestID != "qual-0123456789abcdef" || lines[0].Model != "glm-5" {
		t.Fatalf("rejected attempt lost its attribution: %+v", lines[0])
	}
	if lines[0].Error == "" {
		t.Fatalf("rejected attempt recorded no reason: %+v", lines[0])
	}
}

// TestCaptureKeepsEveryReasonOnAFailedUnattributedAttempt proves the two reasons
// a line can carry are not collapsed: an unattributed attempt that the upstream
// also rejected records BOTH the attribution failure and the upstream status, so
// the gate can tell an operator why its evidence is incomplete.
func TestCaptureKeepsEveryReasonOnAFailedUnattributedAttempt(t *testing.T) {
	upstream := &recordingUpstream{status: http.StatusTooManyRequests}
	server := httptest.NewServer(upstream.handler())
	t.Cleanup(server.Close)
	proxyURL, capturePath := startCaptureProxy(t, server.URL)

	// A model but no marker: attributable in shape, unattributable in fact.
	request, err := http.NewRequest(http.MethodPost, proxyURL+"/v1/messages",
		strings.NewReader(`{"model":"glm-5","messages":[{"role":"user","content":"hello"}]}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("proxy status = %d, want the upstream 429", response.StatusCode)
	}

	lines := resolvedAttempts(readCapture(t, capturePath))
	if len(lines) != 1 {
		t.Fatalf("capture lines = %d, want the unattributed attempt recorded: %+v", len(lines), lines)
	}
	line := lines[0]
	if line.Attributed || line.RequestID != "" {
		t.Fatalf("attempt without a marker claimed an attribution: %+v", line)
	}
	if line.Served || line.Status != http.StatusTooManyRequests {
		t.Fatalf("unattributed attempt = %+v, want served=false and the upstream 429", line)
	}
	// The two reasons are NOT collapsed: the attribution note explains why the
	// evidence cannot be tied to a request, while the outcome error carries what
	// the upstream answered.
	if !strings.Contains(line.Attribution, "no correlation marker") {
		t.Fatalf("unattributed rejected attempt lost its attribution reason: %+v", line)
	}
	if !strings.Contains(line.Error, "429") {
		t.Fatalf("unattributed rejected attempt lost the upstream status: %+v", line)
	}
}

// TestCapturePreservesUpstreamHost proves the upstream receives its OWN host, not
// the proxy's listen address: a virtual-hosted upstream (or one that checks the
// Host against its certificate/TLS name) would otherwise reject or misroute
// every generation.
func TestCapturePreservesUpstreamHost(t *testing.T) {
	upstream := &recordingUpstream{status: http.StatusOK}
	server := httptest.NewServer(upstream.handler())
	t.Cleanup(server.Close)
	proxyURL, _ := startCaptureProxy(t, server.URL)

	body := `{"model":"glm-5","messages":[{"role":"user","content":"hello qual-0123456789abcdef"}]}`
	post(t, proxyURL, "/v1/messages", body, nil)

	wantHost := strings.TrimPrefix(server.URL, "http://")
	upstream.mu.Lock()
	hosts := append([]string(nil), upstream.hosts...)
	upstream.mu.Unlock()
	if len(hosts) != 1 || hosts[0] != wantHost {
		t.Fatalf("upstream Host = %v, want %q (the proxy's own address must never be forwarded)", hosts, wantHost)
	}
}

// TestCaptureJoinsTheTargetPathExactlyOnce pins the documented routing: the
// vendor prefix lives in -upstream OR in the agent's base URL, never both.
func TestCaptureJoinsTheTargetPathExactlyOnce(t *testing.T) {
	upstream := &recordingUpstream{status: http.StatusOK}
	server := httptest.NewServer(upstream.handler())
	t.Cleanup(server.Close)
	proxyURL, _ := startCaptureProxy(t, server.URL+"/zen/go")

	body := `{"model":"glm-5","messages":[{"role":"user","content":"hello qual-0123456789abcdef"}]}`
	post(t, proxyURL, "/v1/messages", body, nil)

	upstream.mu.Lock()
	paths := append([]string(nil), upstream.paths...)
	upstream.mu.Unlock()
	if len(paths) != 1 || paths[0] != "/zen/go/v1/messages" {
		t.Fatalf("upstream paths = %v, want exactly one join: /zen/go/v1/messages", paths)
	}
}

// TestServedStatus pins the served rule the gate relies on.
func TestServedStatus(t *testing.T) {
	for status, want := range map[int]bool{
		200: true, 201: true, 204: true,
		301: false, 400: false, 401: false, 429: false, 500: false, 502: false,
	} {
		if got := servedStatus(status); got != want {
			t.Fatalf("servedStatus(%d) = %v, want %v", status, got, want)
		}
	}
}

// ============================================================================
// Two-line attempts: start BEFORE the forward, one outcome, 200 SSE errors
// ============================================================================

// TestCaptureWritesTheStartLineBeforeForwarding proves the attempt is recorded
// BEFORE the request reaches the upstream: while the request is in flight the
// capture already holds its start line and no outcome — the state a gate must be
// able to see, because an attempt whose result is unknown cannot be excluded from
// a zero-egress claim.
func TestCaptureWritesTheStartLineBeforeForwarding(t *testing.T) {
	var capturePath string
	release := make(chan struct{})
	var inFlight []captureLine
	var mu sync.Mutex
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		inFlight = resolvedAttempts(readCapture(t, capturePath))
		mu.Unlock()
		<-release
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, messagesAnswer)
	}))
	t.Cleanup(upstream.Close)
	proxyURL, path := startCaptureProxy(t, upstream.URL)
	capturePath = path

	done := make(chan struct{})
	go func() {
		defer close(done)
		request, err := http.NewRequest(http.MethodPost, proxyURL+"/v1/messages",
			strings.NewReader(`{"model":"glm-5","messages":[{"role":"user","content":"hello qual-0123456789abcdef"}]}`))
		if err != nil {
			return
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		observed := append([]captureLine(nil), inFlight...)
		mu.Unlock()
		if len(observed) > 0 {
			// The upstream saw the request, so the start line must already exist.
			attempt := observed[0]
			if attempt.Phase != phaseStart || attempt.AttemptID == "" {
				t.Fatalf("in-flight attempt = %+v, want a start line with an attempt id", attempt)
			}
			if attempt.RequestID != "qual-0123456789abcdef" || attempt.Model != "glm-5" {
				t.Fatalf("in-flight attempt lost its attribution: %+v", attempt)
			}
			if attempt.Status != 0 || attempt.Served {
				t.Fatalf("in-flight attempt claimed an outcome it does not have: %+v", attempt)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the capture held no start line while the request was in flight")
		}
		time.Sleep(2 * time.Millisecond)
	}

	close(release)
	<-done
	// The outcome follows, with the SAME attempt id, exactly once.
	attempts := resolvedAttempts(readCapture(t, capturePath))
	if len(attempts) != 1 {
		t.Fatalf("attempts = %d, want exactly 1 (%+v)", len(attempts), attempts)
	}
	if attempts[0].Phase != phaseOutcome || attempts[0].Status != http.StatusOK || !attempts[0].Served {
		t.Fatalf("attempt = %+v, want one served outcome", attempts[0])
	}
}

// TestCaptureRecordsAnInFlightAttemptWhenTheUpstreamNeverAnswers proves an
// attempt whose upstream never answers stays visible as a START-ONLY line: the
// gate sees an unresolved attempt instead of silence.
func TestCaptureRecordsAnInFlightAttemptWhenTheUpstreamNeverAnswers(t *testing.T) {
	block := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-block
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstream.Close)
	proxyURL, capturePath := startCaptureProxy(t, upstream.URL)
	// Registered AFTER the proxy: cleanups run LIFO, so the parked handler is
	// released before the servers are closed (a closed server waits for its
	// active handlers).
	t.Cleanup(func() { close(block) })

	request, err := http.NewRequest(http.MethodPost, proxyURL+"/v1/messages",
		strings.NewReader(`{"model":"glm-5","messages":[{"role":"user","content":"hello qual-0123456789abcdef"}]}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	request = request.WithContext(context.Background())
	go func() {
		response, err := http.DefaultClient.Do(request)
		if err == nil {
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
		}
	}()

	// Wait until the start line is on disk, then read the capture as a gate would.
	deadline := time.Now().Add(5 * time.Second)
	for {
		attempts := resolvedAttempts(readCapture(t, capturePath))
		if len(attempts) == 1 {
			if attempts[0].Phase != phaseStart {
				t.Fatalf("attempt = %+v, want a start line while the upstream is silent", attempts[0])
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("an unanswered attempt was never recorded")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestCaptureRecordsA200SSEErrorAsNotServed proves a 200 stream that carries an
// upstream ERROR is not a generation: the bytes are forwarded unchanged, but the
// outcome says served=false with the upstream's reason.
func TestCaptureRecordsA200SSEErrorAsNotServed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload string
		want    string
	}{
		{name: "openai error envelope", payload: `{"error":{"message":"overloaded","type":"server_error"}}`, want: "overloaded"},
		{name: "anthropic error event", payload: `{"type":"error","error":{"type":"overloaded_error","message":"try later"}}`, want: "try later"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				fmt.Fprint(w, sseData(messagesStart))
				fmt.Fprint(w, "data: "+tc.payload+"\n\n")
			}))
			t.Cleanup(upstream.Close)
			proxyURL, capturePath := startCaptureProxy(t, upstream.URL)

			request, err := http.NewRequest(http.MethodPost, proxyURL+"/v1/messages",
				strings.NewReader(`{"model":"glm-5","messages":[{"role":"user","content":"hello qual-0123456789abcdef"}]}`))
			if err != nil {
				t.Fatalf("build request: %v", err)
			}
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatalf("proxy request: %v", err)
			}
			body, _ := io.ReadAll(response.Body)
			_ = response.Body.Close()
			// The proxy is transparent: the agent still receives the upstream bytes.
			if !strings.Contains(string(body), tc.payload) {
				t.Fatalf("the proxy altered the forwarded body: %s", body)
			}

			attempts := resolvedAttempts(readCapture(t, capturePath))
			if len(attempts) != 1 {
				t.Fatalf("attempts = %+v, want exactly 1", attempts)
			}
			attempt := attempts[0]
			if attempt.Phase != phaseOutcome {
				t.Fatalf("attempt = %+v, want an outcome", attempt)
			}
			if attempt.Served {
				t.Fatalf("a 200 that carried an upstream error was recorded as a served generation: %+v", attempt)
			}
			if attempt.Status != http.StatusOK {
				t.Fatalf("status = %d, want the upstream's 200", attempt.Status)
			}
			if !strings.Contains(attempt.Error, tc.want) {
				t.Fatalf("error = %q, want the upstream's reason %q", attempt.Error, tc.want)
			}
		})
	}
}

// TestCaptureRecordsA200StreamAsServed proves the positive half: a 200 SSE body
// with content and no error envelope is a served generation.
func TestCaptureRecordsA200StreamAsServed(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, sseData(chatChunk)+sseData(chatFinish)+sseData("[DONE]"))
	}))
	t.Cleanup(upstream.Close)
	proxyURL, capturePath := startCaptureProxy(t, upstream.URL)

	request, err := http.NewRequest(http.MethodPost, proxyURL+"/v1/chat/completions",
		strings.NewReader(`{"model":"glm-5","messages":[{"role":"user","content":"hello qual-0123456789abcdef"}]}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()

	attempts := resolvedAttempts(readCapture(t, capturePath))
	if len(attempts) != 1 || !attempts[0].Served || attempts[0].Error != "" {
		t.Fatalf("attempts = %+v, want one served generation", attempts)
	}
}

// TestCaptureSSESnifferIsBounded proves the error scan cannot buffer the stream:
// a multi-megabyte body of ordinary deltas is scanned with bounded memory and left
// served.
func TestCaptureSSESnifferIsBounded(t *testing.T) {
	sniffer := sseOutcomeSniffer{path: "/chat/completions"}
	chunk := []byte(sseData(strings.Replace(chatChunk, "hi", strings.Repeat("x", 512), 1)))
	for i := 0; i < 4096; i++ {
		if message, found := sniffer.feed(chunk); found {
			t.Fatalf("a clean delta was read as an error: %q", message)
		}
	}
	if len(sniffer.line) > maxSniffedFrame {
		t.Fatalf("the sniffer retained %d bytes, want at most %d", len(sniffer.line), maxSniffedFrame)
	}
	if !sniffer.sawSemantic {
		t.Fatal("the sniffer lost the answer content it scanned")
	}
}

// ============================================================================
// Fail-closed start, answer-less 2xx bodies, oversized requests
// ============================================================================

// TestCaptureFailsClosedWhenTheStartLineCannotBeWritten proves the producer never
// forwards a generation it could not record: the attempt would be invisible in the
// evidence, so a refused request is the only honest answer.
func TestCaptureFailsClosedWhenTheStartLineCannotBeWritten(t *testing.T) {
	recorder := &upstreamRecorder{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		recorder.mu.Lock()
		recorder.paths = append(recorder.paths, r.URL.Path)
		recorder.bodies = append(recorder.bodies, string(body))
		recorder.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	}))
	t.Cleanup(upstream.Close)
	parsed, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatalf("parse upstream URL: %v", err)
	}
	capturePath := filepath.Join(t.TempDir(), "capture.jsonl")
	writer, err := newCaptureWriter(capturePath)
	if err != nil {
		t.Fatalf("newCaptureWriter: %v", err)
	}
	// A closed capture file cannot accept the start line.
	if err := writer.Close(); err != nil {
		t.Fatalf("close capture writer: %v", err)
	}
	proxy := httptest.NewServer(proxyHandler(parsed, "opencode-go", "", markerPattern(defaultMarkerPrefix), writer))
	t.Cleanup(proxy.Close)

	request, err := http.NewRequest(http.MethodPost, proxy.URL+"/v1/messages",
		strings.NewReader(`{"model":"glm-5","messages":[{"role":"user","content":"hello qual-0123456789abcdef"}]}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want the fail-closed 503", response.StatusCode)
	}
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	if len(recorder.paths) != 0 {
		t.Fatalf("the unrecordable attempt was forwarded anyway: %v", recorder.paths)
	}
}

// TestCaptureClassifiesA200WithoutAnAnswer proves the four ways a 2xx produces no
// answer are recorded as served=false, with a reason: an empty body, an SSE body
// with no answer events, a Responses failure terminal, and a JSON error object.
func TestCaptureClassifiesA200WithoutAnAnswer(t *testing.T) {
	for _, tc := range []struct {
		name        string
		path        string
		contentType string
		body        string
		wantServed  bool
		wantReason  string
	}{
		{name: "empty 2xx body", contentType: "application/json", body: "", wantReason: "empty 2xx body"},
		{name: "empty SSE stream", contentType: "text/event-stream", body: "", wantReason: "empty 2xx body"},
		{name: "SSE with only keep-alives",
			contentType: "text/event-stream",
			body:        ": keepalive\n\n",
			wantReason:  "no answer events"},
		{name: "SSE chat error envelope",
			contentType: "text/event-stream",
			body:        "data: {\"error\":{\"message\":\"overloaded\"}}\n\n",
			wantReason:  "overloaded"},
		{name: "SSE responses failure terminal", path: "/v1/responses",
			contentType: "text/event-stream",
			body: "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r1\",\"status\":\"in_progress\"}}\n\n" +
				"event: response.failed\ndata: {\"type\":\"response.failed\",\"response\":{\"id\":\"r1\",\"status\":\"failed\",\"error\":{\"message\":\"model unavailable\"}}}\n\n",
			wantReason: "model unavailable"},
		{name: "SSE answer",
			contentType: "text/event-stream",
			body:        sseData(chatChunk) + sseData(chatFinish) + sseData("[DONE]"),
			wantServed:  true},
		{name: "JSON error object",
			contentType: "application/json",
			body:        `{"error":{"message":"no capacity","type":"server_error"}}`,
			wantReason:  "no capacity"},
		{name: "JSON answer",
			contentType: "application/json",
			body:        chatAnswer,
			wantServed:  true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(upstream.Close)
			proxyURL, capturePath := startCaptureProxy(t, upstream.URL)

			path := tc.path
			if path == "" {
				path = "/v1/chat/completions"
			}
			request, err := http.NewRequest(http.MethodPost, proxyURL+path,
				strings.NewReader(`{"model":"glm-5","messages":[{"role":"user","content":"hello qual-0123456789abcdef"}]}`))
			if err != nil {
				t.Fatalf("build request: %v", err)
			}
			response, err := http.DefaultClient.Do(request)
			if err != nil {
				t.Fatalf("proxy request: %v", err)
			}
			forwarded, _ := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if string(forwarded) != tc.body {
				t.Fatalf("the proxy altered the forwarded body: %q", forwarded)
			}

			attempts := resolvedAttempts(readCapture(t, capturePath))
			if len(attempts) != 1 || attempts[0].Phase != phaseOutcome {
				t.Fatalf("attempts = %+v, want one settled outcome", attempts)
			}
			attempt := attempts[0]
			if attempt.Served != tc.wantServed {
				t.Fatalf("served = %v, want %v (attempt=%+v)", attempt.Served, tc.wantServed, attempt)
			}
			if tc.wantReason != "" && !strings.Contains(attempt.Error, tc.wantReason) {
				t.Fatalf("error = %q, want it to mention %q", attempt.Error, tc.wantReason)
			}
			if tc.wantServed && attempt.Error != "" {
				t.Fatalf("a served generation carries an error reason: %+v", attempt)
			}
		})
	}
}

// TestCaptureForwardsAnOversizedRequestUnchanged proves a request body above the
// inspection bound is FORWARDED WHOLE (never truncated to the bound) and recorded
// as an unattributed attempt that names the reason.
func TestCaptureForwardsAnOversizedRequestUnchanged(t *testing.T) {
	filler := strings.Repeat("z", maxCapturedBody+4096)
	body := `{"model":"glm-5","messages":[{"role":"user","content":"` + filler + `"}]}`
	if len(body) <= maxCapturedBody {
		t.Fatalf("the fixture is only %d bytes, want more than the %d-byte bound", len(body), maxCapturedBody)
	}
	recorder := &upstreamRecorder{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received, _ := io.ReadAll(r.Body)
		recorder.mu.Lock()
		recorder.paths = append(recorder.paths, r.URL.Path)
		recorder.bodies = append(recorder.bodies, string(received))
		recorder.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, messagesAnswer)
	}))
	t.Cleanup(upstream.Close)
	proxyURL, capturePath := startCaptureProxy(t, upstream.URL)

	request, err := http.NewRequest(http.MethodPost, proxyURL+"/v1/messages", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("proxy request: %v", err)
	}
	_, _ = io.Copy(io.Discard, response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want the upstream's 200 (an oversized body must be forwarded, not refused)", response.StatusCode)
	}
	recorder.mu.Lock()
	received := recorder.bodies
	recorder.mu.Unlock()
	if len(received) != 1 {
		t.Fatalf("the upstream received %d bodies, want exactly 1", len(received))
	}
	if received[0] != body {
		t.Fatalf("the upstream received %d bytes, want the whole %d-byte request (truncated=%v)",
			len(received[0]), len(body), len(received[0]) != len(body))
	}

	attempts := resolvedAttempts(readCapture(t, capturePath))
	if len(attempts) != 1 || attempts[0].Phase != phaseOutcome {
		t.Fatalf("attempts = %+v, want one settled outcome", attempts)
	}
	if attempts[0].Attributed {
		t.Fatalf("an oversized (uninspectable) request was recorded as attributed: %+v", attempts[0])
	}
	if !strings.Contains(attempts[0].Attribution, "inspection bound") {
		t.Fatalf("attribution = %q, want it to name the inspection bound", attempts[0].Attribution)
	}
	if attempts[0].Error != "" {
		// A served attempt must not carry an outcome error: the start line's
		// attribution note is deliberately a separate field.
		t.Fatalf("a served oversized attempt carried an outcome error: %+v", attempts[0])
	}
	if !attempts[0].Served {
		t.Fatalf("a 2xx answer to an oversized request was recorded as unserved: %+v", attempts[0])
	}
}

// ============================================================================
// Bounded classification and the semantic+terminal rule
// ============================================================================

// TestCaptureDoesNotCertifyAnUnclassifiableJSONBody proves the collected-body
// verdict fails CLOSED: a 2xx body larger than the bounded inspection window
// cannot be classified, so it is never certified as a generation.
//
// The defect this closes: the check parsed a truncated PREFIX with
// json.Unmarshal, which fails, which was read as "not an error envelope" — so a
// large JSON error (or any large body) was recorded served=true on the strength of
// a parse that never saw its end.
func TestCaptureDoesNotCertifyAnUnclassifiableJSONBody(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{
			name: "a large JSON error envelope",
			// The error object sits at the START, exactly the shape a prefix can
			// see; the point is that the body cannot be read to its end, so no
			// verdict about it may be trusted either way.
			body: `{"error":{"message":"` + strings.Repeat("e", maxJSONInspected) + `"}}`,
		},
		{
			name: "a large JSON answer",
			body: `{"id":"c1","choices":[{"index":0,"message":{"role":"assistant","content":"` +
				strings.Repeat("x", maxJSONInspected) + `"}}]}`,
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(upstream.Close)
			proxyURL, capturePath := startCaptureProxy(t, upstream.URL)

			response, err := http.Post(proxyURL+"/v1/chat/completions", "application/json",
				strings.NewReader(`{"model":"glm-5","messages":[{"role":"user","content":"hello qual-0123456789abcdef"}]}`))
			if err != nil {
				t.Fatalf("proxy request: %v", err)
			}
			forwarded, _ := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if string(forwarded) != tc.body {
				t.Fatalf("the proxy altered the forwarded body (%d bytes, want %d)", len(forwarded), len(tc.body))
			}

			attempts := resolvedAttempts(readCapture(t, capturePath))
			if len(attempts) != 1 || attempts[0].Phase != phaseOutcome {
				t.Fatalf("attempts = %+v, want one settled outcome", attempts)
			}
			if attempts[0].Served {
				t.Fatalf("a body above the %d-byte classification bound was certified as a generation: %+v",
					maxJSONInspected, attempts[0])
			}
			if !strings.Contains(attempts[0].Error, "classification bound") {
				t.Fatalf("error = %q, want it to name the classification bound", attempts[0].Error)
			}
		})
	}
}

// TestSSEOutcomeSnifferRequiresContentAndTerminal pins the sniffer's rule: a data
// payload is NOT an answer. Only content PLUS the wire's own success terminal
// proves a generation, so a stream that carried lifecycle bookkeeping (or content
// without an end) is never certified.
func TestSSEOutcomeSnifferRequiresContentAndTerminal(t *testing.T) {
	for _, tc := range []struct {
		name, path, body                        string
		wantSemantic, wantTerminal, wantFailure bool
	}{
		{"Messages start only", "/messages", sseData(messagesStart), false, false, false},
		{"Messages content without terminal", "/messages", sseData(messagesStart) + sseData(messagesTextStart) + sseData(messagesDelta) + sseData(messagesBlockStop), true, false, false},
		{"Messages stop without terminal delta", "/messages", sseData(messagesStart) + sseData(messagesTextStart) + sseData(messagesDelta) + sseData(messagesBlockStop) + sseData(`{"type":"message_stop"}`), true, false, true},
		{"Messages tool use", "/messages", sseData(messagesStart) + sseData(`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t1","name":"read","input":{}}}`) + sseData(messagesBlockStop) + sseData(strings.Replace(messagesEnd, "end_turn", "tool_use", 1)) + sseData(`{"type":"message_stop"}`), true, true, false},
		{"Chat content and finish", "/chat/completions", sseData(chatChunk) + sseData(chatFinish) + sseData("[DONE]"), true, true, false},
		{"Chat done without finish", "/chat/completions", sseData(chatChunk) + sseData("[DONE]"), true, false, true},
		{"Chat finish without done", "/chat/completions", sseData(chatChunk) + sseData(chatFinish), true, false, false},
		{"Chat empty tool call", "/chat/completions", sseData(strings.Replace(chatChunk, `"content":"hi"`, `"tool_calls":[{}]`, 1)) + sseData(chatFinish) + sseData("[DONE]"), false, false, true},
		{"Chat function invocation", "/chat/completions", sseData(strings.Replace(chatChunk, `"content":"hi"`, `"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"read","arguments":"{}"}}]`, 1)) + sseData(strings.Replace(chatFinish, "stop", "tool_calls", 1)) + sseData("[DONE]"), true, true, false},
		{"Foreign terminal", "/messages", sseData(messagesStart) + sseData(messagesTextStart) + sseData(messagesDelta) + sseData(messagesBlockStop) + sseData(chatFinish), true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sniffer := sseOutcomeSniffer{path: tc.path}
			// Exercise frame assembly when every field is split across reads.
			var reason string
			var failed bool
			for i := range len(tc.body) {
				reason, failed = sniffer.feed([]byte(tc.body[i : i+1]))
				if failed {
					break
				}
			}
			if failed != tc.wantFailure || sniffer.sawSemantic != tc.wantSemantic || sniffer.sawTerminal != tc.wantTerminal {
				t.Fatalf("failure=%v (%s), semantic=%v terminal=%v", failed, reason, sniffer.sawSemantic, sniffer.sawTerminal)
			}
		})
	}
}

// TestCaptureDoesNotCertifyALifecycleOnlyOrTruncatedStream proves the rule end to
// end through the real proxy: a 200 SSE body that carried bookkeeping, or content
// without its terminal, is recorded served=false with the reason, while the
// positive control (content plus terminal) is served.
func TestCaptureDoesNotCertifyALifecycleOnlyOrTruncatedStream(t *testing.T) {
	for _, tc := range []struct {
		name     string
		body     string
		served   bool
		reasonIn string
	}{
		{
			name:     "message_start only",
			body:     sseData(messagesStart),
			reasonIn: "no answer content",
		},
		{
			name:     "content without a terminal",
			body:     sseData(messagesStart) + sseData(messagesTextStart) + sseData(messagesDelta) + sseData(messagesBlockStop),
			reasonIn: "without a validated success terminal",
		},
		{
			name:   "content and the terminal",
			body:   sseData(messagesStart) + sseData(messagesTextStart) + sseData(messagesDelta) + sseData(messagesBlockStop) + sseData(messagesEnd) + sseData(`{"type":"message_stop"}`),
			served: true,
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(upstream.Close)
			proxyURL, capturePath := startCaptureProxy(t, upstream.URL)

			response, err := http.Post(proxyURL+"/v1/messages", "application/json",
				strings.NewReader(`{"model":"glm-5","messages":[{"role":"user","content":"hello qual-0123456789abcdef"}]}`))
			if err != nil {
				t.Fatalf("proxy request: %v", err)
			}
			forwarded, _ := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if string(forwarded) != tc.body {
				t.Fatalf("the proxy altered the forwarded body: %q", forwarded)
			}
			attempts := resolvedAttempts(readCapture(t, capturePath))
			if len(attempts) != 1 || attempts[0].Phase != phaseOutcome {
				t.Fatalf("attempts = %+v, want one settled outcome", attempts)
			}
			if attempts[0].Served != tc.served {
				t.Fatalf("served = %v, want %v (%+v)", attempts[0].Served, tc.served, attempts[0])
			}
			if tc.reasonIn != "" && !strings.Contains(attempts[0].Error, tc.reasonIn) {
				t.Fatalf("error = %q, want it to mention %q", attempts[0].Error, tc.reasonIn)
			}
		})
	}
}

func TestCaptureRejectsInvalidGenerationEvidence(t *testing.T) {
	const responsesDelta = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\n"
	const responsesEnd = `{"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"OK"}]}]}}`
	for _, tc := range []struct {
		name, path, contentType, body string
		served                        bool
	}{
		{"invalid JSON", "/responses", "application/json", "{", false},
		{"empty object", "/responses", "application/json", "{}", false},
		{"failed response", "/responses", "application/json", `{"id":"resp_1","object":"response","status":"failed","output":[]}`, false},
		{"malformed SSE payload", "/responses", "text/event-stream", "data: junk\n\ndata: " + responsesEnd + "\n\n", false},
		{"no response snapshot", "/responses", "text/event-stream", responsesDelta + "data: {\"type\":\"response.completed\"}\n\n", false},
		{"empty response snapshot", "/responses", "text/event-stream", responsesDelta + "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"completed\",\"output\":[]}}\n\n", false},
		{"conflicting terminal status", "/responses", "text/event-stream", "data: " + strings.Replace(responsesEnd, `"status":"completed"`, `"status":"incomplete"`, 1) + "\n\n", false},
		{"unterminated SSE frame", "/responses", "text/event-stream", responsesDelta + "data: " + responsesEnd + "\n", false},
		{"empty done frame", "/responses", "text/event-stream", "data: {\"type\":\"response.output_text.done\"}\n\ndata: {\"type\":\"response.completed\"}\n\n", false},
		{"same frame has contradictory data", "/responses", "text/event-stream", "data: " + responsesEnd + "\ndata: {}\n\n", false},
		{"complete response snapshot", "/responses", "text/event-stream", "event: response.completed\r\ndata: " + responsesEnd + "\r\n\r\n", true},
		{"complete collected response", "/responses", "application/json", strings.TrimSuffix(strings.TrimPrefix(responsesEnd, `{"type":"response.completed","response":`), "}"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(upstream.Close)
			proxyURL, capturePath := startCaptureProxy(t, upstream.URL)
			response, err := http.Post(proxyURL+"/v1"+tc.path, "application/json",
				strings.NewReader(`{"model":"glm-5","input":"qual-0123456789abcdef"}`))
			if err != nil {
				t.Fatal(err)
			}
			forwarded, err := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if err != nil || string(forwarded) != tc.body {
				t.Fatalf("forwarded %q, error %v", forwarded, err)
			}
			attempts := resolvedAttempts(readCapture(t, capturePath))
			if len(attempts) != 1 || attempts[0].Served != tc.served {
				t.Fatalf("attempts = %+v, want one outcome with served=%v", attempts, tc.served)
			}
		})
	}
}
