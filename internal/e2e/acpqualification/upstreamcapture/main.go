// Command upstreamcapture is the runnable INDEPENDENT upstream capture producer
// the ACP wire qualification gate (TestRealAgentWires) requires.
//
// The gate needs to prove which provider/model actually generated each answer.
// The bridge's own log cannot prove that: it records what the bridge INTENDED.
// This reverse proxy sits on the agent's egress and records every generated
// request it forwards, from the request the AGENT sent:
//
//	POST /v1/messages, /v1/chat/completions, /v1/responses
//	  → forwards to -upstream and appends one JSONL line to -out:
//	    {"request_id","turn_id","provider","model","path","at"}
//
// Correlation is end to end and independent of the bridge: the gate embeds a
// unique marker (`qual-<16 hex>`) in the prompt of each request it sends, the
// agent forwards that prompt to the model, and the proxy recovers the marker
// from the upstream request body. A request whose body carries no marker is
// forwarded but NOT recorded — it cannot be attributed to a gate request. When
// -header is set, a correlation header takes precedence (a deployment that
// propagates request ids itself can use it).
//
// A single gate request may legitimately produce MORE THAN ONE generation: an
// agent that calls a tool (for example the read-only MCP nonce tool) makes a
// second model request with the tool result. Each one is a separate line with
// the same request_id, which is exactly what the gate's multi-generation
// assertion expects.
//
// The proxy never reads the bridge's log, never imports bridge code, and never
// writes anything except the capture file.
//
// Build/run:
//
//	go build -o /tmp/pb-upstream ./internal/e2e/acpqualification/upstreamcapture
//	/tmp/pb-upstream \
//	  -addr 127.0.0.1:8940 \
//	  -upstream https://opencode.ai/zen/go \
//	  -provider opencode-go \
//	  -out /var/log/pb-upstream-capture.jsonl
//
// Point the ACP profile's provider base URL (the endpoint the agent's vendor SDK
// talks to) at http://127.0.0.1:8940, and give the gate the same file:
//
//	PB_ACP_QUALIFY_UPSTREAM_CAPTURE=/var/log/pb-upstream-capture.jsonl
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

// maxCapturedBody bounds how much of a request body is inspected. A prompt that
// carries the marker near its start stays well inside it; anything larger is
// forwarded but not attributed rather than buffered without limit.
const maxCapturedBody = 4 << 20

// defaultMarkerPrefix is the token prefix the qualification gate embeds.
const defaultMarkerPrefix = "qual-"

// generationPaths are the upstream request paths that GENERATE tokens. Anything
// else (model listing, health checks, embeddings) is forwarded and never
// recorded: it cannot have served an answer.
var generationPaths = []string{
	"/messages",
	"/chat/completions",
	"/responses",
	"/completions",
}

// captureLine is one recorded upstream generation.
type captureLine struct {
	RequestID string `json:"request_id"`
	TurnID    string `json:"turn_id,omitempty"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	Path      string `json:"path"`
	At        string `json:"at"`
}

// captureWriter appends lines to the capture file under one mutex.
type captureWriter struct {
	mu   sync.Mutex
	file *os.File
	now  func() time.Time
}

// newCaptureWriter opens (creating if needed) the capture file for append.
func newCaptureWriter(path string) (*captureWriter, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("a capture output path is required")
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open capture file: %w", err)
	}
	return &captureWriter{file: file, now: time.Now}, nil
}

// append writes one line and flushes it, so a gate reading the file immediately
// after the response sees it.
func (w *captureWriter) append(line captureLine) error {
	encoded, err := json.Marshal(line)
	if err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, err := w.file.Write(append(encoded, '\n')); err != nil {
		return err
	}
	return w.file.Sync()
}

// Close closes the capture file.
func (w *captureWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.file.Close()
}

// isGenerationPath reports whether an upstream path generates tokens.
func isGenerationPath(path string) bool {
	for _, suffix := range generationPaths {
		if strings.HasSuffix(path, suffix) {
			return true
		}
	}
	return false
}

// markerPattern builds the correlation-token matcher for one prefix.
func markerPattern(prefix string) *regexp.Regexp {
	return regexp.MustCompile(regexp.QuoteMeta(prefix) + `[0-9a-fA-F]{8,64}`)
}

// extractMarker returns the first correlation token in the body, if any.
func extractMarker(body []byte, pattern *regexp.Regexp) string {
	if pattern == nil || len(body) == 0 {
		return ""
	}
	return string(pattern.Find(body))
}

// requestModel reads the "model" field of an upstream request body.
func requestModel(body []byte) string {
	var probe struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		return ""
	}
	return strings.TrimSpace(probe.Model)
}

// pendingLineKey carries the capture line a request WOULD record. The line is
// appended only after the upstream answered successfully, so a request that never
// reached an upstream (dial failure, upstream 5xx/4xx) is never recorded as a
// generation.
type pendingLineKey struct{}

// proxyHandler builds the capture proxy handler.
func proxyHandler(upstream *url.URL, provider, headerName string, pattern *regexp.Regexp, writer *captureWriter) http.Handler {
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		log.Printf("upstream capture: forward failed: %v", err)
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
	}
	// Record only a generation the upstream actually served: a rejected or
	// unreachable request must never appear as evidence of one.
	proxy.ModifyResponse = func(response *http.Response) error {
		if response == nil || response.Request == nil {
			return nil
		}
		line, ok := response.Request.Context().Value(pendingLineKey{}).(captureLine)
		if !ok {
			return nil
		}
		if response.StatusCode < 200 || response.StatusCode >= 300 {
			return nil
		}
		if err := writer.append(line); err != nil {
			log.Printf("upstream capture: write capture line: %v", err)
		}
		return nil
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Buffer the body so the marker can be recovered and the upstream still
		// receives the exact bytes the agent sent.
		body, err := io.ReadAll(io.LimitReader(r.Body, maxCapturedBody))
		if err != nil {
			log.Printf("upstream capture: read request body: %v", err)
			http.Error(w, "request body unreadable", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))

		if isGenerationPath(r.URL.Path) {
			requestID := ""
			if headerName != "" {
				requestID = strings.TrimSpace(r.Header.Get(headerName))
			}
			if requestID == "" {
				requestID = extractMarker(body, pattern)
			}
			model := requestModel(body)
			if requestID != "" && model != "" {
				line := captureLine{
					RequestID: requestID,
					Provider:  provider,
					Model:     model,
					Path:      r.URL.Path,
					At:        writer.now().UTC().Format(time.RFC3339Nano),
				}
				r = r.WithContext(withPendingLine(r.Context(), line))
			}
		}
		proxy.ServeHTTP(w, r)
	})
}

// withPendingLine attaches the line to record once the upstream answers.
func withPendingLine(ctx context.Context, line captureLine) context.Context {
	return context.WithValue(ctx, pendingLineKey{}, line)
}

// main runs the capture proxy.
func main() {
	addr := flag.String("addr", "127.0.0.1:8940", "listen address")
	target := flag.String("upstream", "", "upstream base URL to forward to (required)")
	provider := flag.String("provider", "", "provider label recorded for every line (required)")
	out := flag.String("out", "", "JSONL capture file to append to (required)")
	header := flag.String("header", "", "optional correlation header that takes precedence over the body marker")
	markerPrefix := flag.String("marker-prefix", defaultMarkerPrefix, "correlation token prefix embedded in the prompt")
	flag.Parse()

	if strings.TrimSpace(*target) == "" || strings.TrimSpace(*provider) == "" || strings.TrimSpace(*out) == "" {
		log.Fatal("upstreamcapture: -upstream, -provider and -out are required")
	}
	parsed, err := url.Parse(*target)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		log.Fatalf("upstreamcapture: invalid -upstream %q: %v", *target, err)
	}
	writer, err := newCaptureWriter(*out)
	if err != nil {
		log.Fatalf("upstreamcapture: %v", err)
	}
	defer writer.Close()

	handler := proxyHandler(parsed, *provider, *header, markerPattern(*markerPrefix), writer)
	server := &http.Server{
		Addr:              *addr,
		Handler:           handler,
		ReadHeaderTimeout: 30 * time.Second,
	}
	log.Printf("upstream capture listening on %s → %s (provider %s, capture %s)", *addr, parsed.Redacted(), *provider, *out)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("upstreamcapture: %v", err)
	}
}
