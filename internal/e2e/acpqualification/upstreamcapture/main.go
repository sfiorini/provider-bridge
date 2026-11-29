// Command upstreamcapture is the runnable INDEPENDENT upstream capture producer
// the ACP wire qualification gate (TestRealAgentWires) requires.
//
// The gate needs to prove which provider/model actually generated each answer.
// The bridge's own log cannot prove that: it records what the bridge INTENDED.
// This reverse proxy sits on the agent's egress and records EVERY attributable
// generation attempt it forwards, from the request the AGENT sent:
//
//	POST /v1/messages, /v1/chat/completions, /v1/responses
//	  → forwards to -upstream and appends one JSONL line to -out:
//	    {"request_id","turn_id","provider","model","path","status","served","at"}
//
// An attempt is written in TWO lines that share one unique `attempt_id`:
//
//	{"attempt_id":"123-1","phase":"start", ...identity...}
//	{"attempt_id":"123-1","phase":"outcome","status":200,"served":true}
//
// The START line is written BEFORE the request is forwarded, so an attempt that
// is still in flight — or one whose process died before answering — is visible in
// the evidence. A single line written after the upstream answered could not
// express "an attempt exists whose outcome is unknown", which is exactly the state
// in which a zero-egress claim is unprovable. The OUTCOME line is written exactly
// once, from the answer (or the failure).
//
// A line is written for every attempt, including one the upstream REJECTED
// (HTTP 4xx/5xx) or that never reached it (forward error, recorded with the
// proxy's own 502). `served` is true only for a 2xx answer that produced a
// generation: a 2xx body that carries an upstream ERROR (the SSE error envelope a
// provider sends inside a 200 stream) is recorded as served=false with the reason,
// because it produced no answer. The gate can therefore tell a real generation
// from an egress attempt that failed instead of the failure silently vanishing
// from the evidence.
//
// Correlation is end to end and independent of the bridge: the gate embeds a
// unique marker (`qual-<16 hex>`) in the prompt of each request it sends, the
// agent forwards that prompt to the model, and the proxy recovers the marker
// from the upstream request body. When -header is set, a correlation header
// takes precedence (a deployment that propagates request ids itself can use it).
//
// A generation request whose body carries no marker, or whose model cannot be
// parsed, is still RECORDED (`attributed: false`, with the reason): it proves
// the agent reached the upstream, so a file with no attributable evidence for a
// request cannot be mistaken for a request that never left the agent. Such a
// line is never evidence FOR any request. Requests on a non-generating path
// (model listing, health) are forwarded and not recorded: they cannot have
// served an answer.
//
// A single gate request may produce MORE THAN ONE generation: an agent that calls
// a tool makes a second model request carrying the tool result. Each is a
// separate line with the same request_id. That is corroboration of a model round
// trip — it is NOT proof that an MCP tool was invoked; only the fixture's
// per-call nonce, found in the decoded assistant content, proves that.
//
// # Routing: exactly one hop, exactly one path prefix
//
// The proxy forwards each request to
//
//	target.scheme + "://" + target.host + joinPath(target.path, request.path)
//
// where joinPath never duplicates a slash. The upstream HOST header is set to
// target.host (never the proxy's own listen address), so virtual-host routing at
// the upstream keeps working.
//
// The vendor path prefix must therefore live in EXACTLY ONE of the two places:
//
//  1. in -upstream, leaving the agent's base URL at the proxy root:
//     -upstream https://opencode.ai/zen/go  +  base URL http://127.0.0.1:8940
//     → agent sends /v1/messages → upstream receives /zen/go/v1/messages
//  2. in the agent's base URL, leaving -upstream at the origin:
//     -upstream https://opencode.ai  +  base URL http://127.0.0.1:8940/zen/go
//     → agent sends /zen/go/v1/messages → upstream receives /zen/go/v1/messages
//
// Putting the prefix in BOTH produces /zen/go/zen/go/v1/messages and fails.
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
	"sync/atomic"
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

// captureLine is one recorded upstream generation ATTEMPT. `served` distinguishes
// an attempt that produced an answer (2xx) from one the upstream rejected or that
// never arrived: both are recorded so a failure cannot masquerade as silence.
//
// `attributed` is the third distinction the gate needs. An attempt that reached
// the upstream but could not be tied to a gate request (no correlation marker in
// the body, or a body with no parseable model) is recorded too, with
// `attributed: false`. Omitting it would make "no evidence for this request" and
// "nothing ever reached the upstream" indistinguishable — the exact confusion the
// independent capture exists to prevent.
type captureLine struct {
	// AttemptID identifies ONE generation attempt across its start and outcome
	// lines. A start line with no outcome is an attempt whose result is unknown
	// (still in flight, or killed): the gate must never read it as a generation.
	AttemptID string `json:"attempt_id"`
	// Phase is "start" or "outcome". An empty phase marks a line from a producer
	// that predates the two-line format (it recorded only finished attempts).
	Phase     string `json:"phase,omitempty"`
	RequestID string `json:"request_id"`
	TurnID    string `json:"turn_id,omitempty"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	Path      string `json:"path"`
	// Status is the HTTP status the upstream answered with, or the proxy's own
	// status when the forward failed.
	Status int `json:"status"`
	// Served is true only for a 2xx upstream answer (a real generation).
	Served bool `json:"served"`
	// Attributed is false when this attempt could not be tied to a gate request.
	// Such a line is never evidence FOR a request; it is evidence that egress
	// happened without a usable correlation marker.
	Attributed bool `json:"attributed"`
	// Error records why a non-served or unattributed attempt failed.
	Error string `json:"error,omitempty"`
	At    string `json:"at"`
}

// servedStatus reports whether a status produced an answer.
func servedStatus(status int) bool { return status >= 200 && status < 300 }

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

const (
	// phaseStart is written BEFORE the request is forwarded.
	phaseStart = "start"
	// phaseOutcome is written exactly once, when the attempt's answer is known.
	phaseOutcome = "outcome"
)

// attemptIDCounter makes every attempt id unique within this process; the pid
// prefix keeps it unique across restarts and concurrent producers.
var attemptIDCounter atomic.Uint64

// newAttemptID returns the id that ties an attempt's start and outcome lines
// together.
func newAttemptID() string {
	return fmt.Sprintf("%d-%d", os.Getpid(), attemptIDCounter.Add(1))
}

// attemptRecordKey carries the mutable record of ONE generation attempt through
// the proxy: the handler starts it before forwarding, and ModifyResponse (or the
// error handler) settles it from the answer.
type attemptRecordKey struct{}

// attemptRecord is one generation attempt's capture state. It writes the START
// line before the forward and exactly ONE outcome line afterwards, so an attempt
// that never produces an answer (crash, in-flight, cancelled) stays visible as an
// unresolved attempt instead of disappearing.
type attemptRecord struct {
	writer *captureWriter
	line   captureLine
	once   sync.Once
}

// start writes the start line. It runs BEFORE the request is forwarded.
func (a *attemptRecord) start() {
	if a == nil {
		return
	}
	line := a.line
	line.Phase = phaseStart
	line.Status = 0
	line.Served = false
	if err := a.writer.append(line); err != nil {
		log.Printf("upstream capture: write start line: %v", err)
	}
}

// settle writes the outcome line exactly once. A later attempt to settle (a
// second callback, a close after EOF) is ignored, so one attempt can never produce
// two contradictory outcomes.
func (a *attemptRecord) settle(status int, served bool, reason string) {
	if a == nil {
		return
	}
	a.once.Do(func() {
		line := a.line
		line.Phase = phaseOutcome
		line.Status = status
		line.Served = served
		line.Error = joinReason(line.Error, reason)
		if err := a.writer.append(line); err != nil {
			log.Printf("upstream capture: write outcome line: %v", err)
		}
	})
}

// attemptFromContext returns the attempt record attached to a request, if any.
func attemptFromContext(ctx context.Context) *attemptRecord {
	if ctx == nil {
		return nil
	}
	record, _ := ctx.Value(attemptRecordKey{}).(*attemptRecord)
	return record
}

// withAttempt attaches the attempt record to a request context.
func withAttempt(ctx context.Context, record *attemptRecord) context.Context {
	return context.WithValue(ctx, attemptRecordKey{}, record)
}

// isEventStream reports whether a response is an SSE stream, which is the only
// 2xx body whose content can still prove that no generation happened (the
// upstream error envelope).
func isEventStream(response *http.Response) bool {
	return strings.Contains(strings.ToLower(response.Header.Get("Content-Type")), "text/event-stream")
}

// proxyHandler builds the capture proxy handler.
func proxyHandler(upstream *url.URL, provider, headerName string, pattern *regexp.Regexp, writer *captureWriter) http.Handler {
	proxy := httputil.NewSingleHostReverseProxy(upstream)
	// The reverse proxy rewrites URL.Scheme/URL.Host but leaves req.Host at the
	// PROXY's own address. Forwarding that would send Host: 127.0.0.1:8940 to a
	// virtual-hosted upstream and break routing/TLS-name checks, so the handler
	// pins the upstream host before the proxy clones the request.
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		log.Printf("upstream capture: forward failed: %v", err)
		// Record the attempt even though nothing was served: a dial/TLS failure is
		// evidence of egress that produced no answer, and it must not look like the
		// agent never tried.
		attemptFromContext(r.Context()).settle(http.StatusBadGateway, false, err.Error())
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
	}
	// Record EVERY attempt the upstream answered, served or not.
	proxy.ModifyResponse = func(response *http.Response) error {
		if response == nil || response.Request == nil {
			return nil
		}
		attempt := attemptFromContext(response.Request.Context())
		if attempt == nil {
			return nil
		}
		status := response.StatusCode
		if !servedStatus(status) {
			attempt.settle(status, false, strings.TrimSpace(response.Status))
			return nil
		}
		if isEventStream(response) {
			// A 200 SSE body is only a generation if it did not carry an upstream
			// error: the answer is known when the body ENDS (or when an error
			// envelope shows up in it).
			response.Body = &sseOutcomeBody{body: response.Body, attempt: attempt, status: status}
			return nil
		}
		attempt.settle(status, true, "")
		return nil
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Buffer the body so the marker can be recovered and the upstream still
		// receives the exact bytes the agent sent.
		body, err := io.ReadAll(io.LimitReader(r.Body, maxCapturedBody))
		if err != nil {
			log.Printf("upstream capture: read request body: %v", err)
			recordUnattributed(writer, r, provider, http.StatusBadRequest,
				"request body unreadable: "+err.Error())
			http.Error(w, "request body unreadable", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		// Preserve the upstream's Host (see proxyHandler).
		r.Host = upstream.Host

		if isGenerationPath(r.URL.Path) {
			requestID := ""
			if headerName != "" {
				requestID = strings.TrimSpace(r.Header.Get(headerName))
			}
			if requestID == "" {
				requestID = extractMarker(body, pattern)
			}
			model := requestModel(body)
			// EVERY generation path is recorded, attributable or not. An
			// attempt the proxy could not attribute is still proof that the
			// agent reached the upstream, so a zero-attempt file stays meaningful.
			line := captureLine{
				AttemptID:  newAttemptID(),
				RequestID:  requestID,
				Provider:   provider,
				Model:      model,
				Path:       r.URL.Path,
				Attributed: requestID != "" && model != "",
				At:         writer.now().UTC().Format(time.RFC3339Nano),
			}
			switch {
			case requestID == "":
				line.Error = "no correlation marker in the request body"
			case model == "":
				line.Error = "request body carries no parseable model field"
			}
			attempt := &attemptRecord{writer: writer, line: line}
			// The START line goes out BEFORE the request is forwarded: an attempt
			// that is still in flight (or whose process dies) must be visible as
			// an unresolved attempt, never as silence.
			attempt.start()
			r = r.WithContext(withAttempt(r.Context(), attempt))
		}
		proxy.ServeHTTP(w, r)
	})
}

// recordUnattributed writes one generation-path attempt that could not even be
// inspected (an unreadable body). It is recorded so a request that reached the
// proxy never disappears from the evidence.
func recordUnattributed(writer *captureWriter, r *http.Request, provider string, status int, reason string) {
	if r == nil || !isGenerationPath(r.URL.Path) {
		return
	}
	line := captureLine{
		AttemptID: newAttemptID(),
		Phase:     phaseOutcome,
		Provider:  provider,
		Path:      r.URL.Path,
		Status:    status,
		Error:     strings.TrimSpace(reason),
		At:        writer.now().UTC().Format(time.RFC3339Nano),
	}
	if err := writer.append(line); err != nil {
		log.Printf("upstream capture: write capture line: %v", err)
	}
}

// joinReason appends one reason to another without losing either.
func joinReason(existing, added string) string {
	existing, added = strings.TrimSpace(existing), strings.TrimSpace(added)
	switch {
	case existing == "":
		return added
	case added == "":
		return existing
	default:
		return existing + "; " + added
	}
}

// sseOutcomeBody forwards an upstream SSE body unchanged while deciding whether
// the 200 was a real generation. A provider can answer 200 and then send an ERROR
// envelope inside the stream (an overload, a rejected generation): the bytes exist,
// but no answer was produced, so such an attempt must not be counted as served.
type sseOutcomeBody struct {
	body    io.ReadCloser
	attempt *attemptRecord
	status  int
	sniffer sseErrorSniffer
	settled bool
}

// Read implements io.Reader.
func (b *sseOutcomeBody) Read(p []byte) (int, error) {
	n, err := b.body.Read(p)
	if n > 0 && !b.settled {
		if message, found := b.sniffer.feed(p[:n]); found {
			b.settled = true
			b.attempt.settle(b.status, false, "upstream sent an error instead of an answer: "+message)
		}
	}
	if err != nil && !b.settled {
		b.settled = true
		if errors.Is(err, io.EOF) {
			// The body ended normally: the upstream produced its answer.
			b.attempt.settle(b.status, true, "")
		} else {
			b.attempt.settle(b.status, false, "upstream response body read failed: "+err.Error())
		}
	}
	return n, err
}

// Close implements io.Closer. A body that is closed BEFORE it ended was
// abandoned (the client went away, the proxy stopped copying), so the generation
// is not known to have completed.
func (b *sseOutcomeBody) Close() error {
	if !b.settled {
		b.settled = true
		b.attempt.settle(b.status, false, "upstream stream was closed before it ended")
	}
	return b.body.Close()
}

// maxSniffedLine bounds the memory the error scan needs: only a single SSE LINE is
// ever held, never the stream.
const maxSniffedLine = 64 << 10

// sseErrorSniffer looks for an upstream ERROR inside a 200 SSE body by scanning
// its `data:` payloads line by line.
type sseErrorSniffer struct {
	line []byte
}

// feed consumes bytes and reports the first upstream error it sees.
func (s *sseErrorSniffer) feed(p []byte) (string, bool) {
	s.line = append(s.line, p...)
	for {
		idx := bytes.IndexByte(s.line, '\n')
		if idx < 0 {
			if len(s.line) > maxSniffedLine {
				// One absurdly long line: drop it rather than buffering the body.
				s.line = s.line[:0]
			}
			return "", false
		}
		line := string(s.line[:idx])
		s.line = s.line[idx+1:]
		if message, found := sseLineError(line); found {
			return message, true
		}
	}
}

// sseLineError reports the upstream error a single SSE line carries, if any.
func sseLineError(line string) (string, bool) {
	line = strings.TrimSpace(line)
	if !strings.HasPrefix(line, "data:") {
		return "", false
	}
	payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
	if payload == "" || payload == "[DONE]" {
		return "", false
	}
	var probe struct {
		Type  string `json:"type"`
		Error *struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(payload), &probe); err != nil {
		return "", false
	}
	if probe.Error != nil {
		message := strings.TrimSpace(probe.Error.Message)
		if message == "" {
			message = "upstream reported an error inside the stream"
		}
		return message, true
	}
	if probe.Type == "error" {
		return "upstream reported an error inside the stream", true
	}
	return "", false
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
