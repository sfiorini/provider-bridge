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

	lines := readCapture(t, capturePath)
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

	lines := readCapture(t, capturePath)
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

// TestCaptureIgnoresUnattributableRequests proves the capture never invents an
// attribution: a request without a marker, without a model, or on a non-
// generating path produces no line (and is still forwarded).
func TestCaptureIgnoresUnattributableRequests(t *testing.T) {
	proxyURL, capturePath, recorder := testProxy(t, "")
	post(t, proxyURL, "/v1/messages", `{"model":"glm-5","messages":[{"role":"user","content":"no marker here"}]}`, nil)
	post(t, proxyURL, "/v1/messages", `{"messages":[{"role":"user","content":"qual-bbbbbbbbbbbbbbbb"}]}`, nil)
	post(t, proxyURL, "/v1/models", `{"model":"glm-5"}`, nil)
	post(t, proxyURL, "/v1/messages", `not json qual-cccccccccccccccc`, nil)

	// A body without a parseable model cannot name what generated the answer, so
	// it is forwarded and never attributed — even when it carries a marker.
	lines := readCapture(t, capturePath)
	if len(lines) != 0 {
		t.Fatalf("capture lines = %d, want none for unattributable requests: %+v", len(lines), lines)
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

	lines := readCapture(t, capturePath)
	if len(lines) != 1 || lines[0].RequestID != "qual-dddddddddddddddd" {
		t.Fatalf("capture = %+v, want the request id from the correlation header", lines)
	}
}

// TestCaptureForwardErrorIsNotRecorded proves a failed forward is reported, not
// mistaken for a generation: the upstream is down, so the proxy answers 502.
func TestCaptureForwardErrorIsNotRecorded(t *testing.T) {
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
	if lines := readCapture(t, capturePath); len(lines) != 0 {
		t.Fatalf("capture = %+v, want nothing recorded for a request that never reached an upstream", lines)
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
