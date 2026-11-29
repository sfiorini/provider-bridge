// Package server tests for the committed-body and bounded-memory halves of the
// integration audit on 2568e30.
//
// This file closes:
//
//   - the COLLECTED Responses body: a 200 whose body was cut short (a read that
//     failed, a truncated JSON object, an empty body) used to commit, so the
//     consumer received a response it could not parse and the fallback window was
//     spent on a broken answer. Nothing reached the client, so this is still the
//     fallback window; a stream that already DELIVERED its terminal stays the
//     success it was;
//   - the memory bound of a managed stream: a managed attempt no longer captures
//     its whole body for usage, bytes arriving after the frozen verdict are
//     discarded instead of buffered, and one post-commit frame that never ends is
//     bounded instead of growing without limit;
//   - the replay/tee channels: every send honours ctx and the stream STOPS at its
//     terminal, draining the rest so neither the relay nor the upstream producer
//     leaks;
//   - the synchronous health verdict: the half-open probe lease is held THROUGH
//     the verdict, so no competing request can take the probe between the release
//     and the report (which would make the report be ignored as a non-owner's).

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"providerbridge/internal/config"
	"providerbridge/internal/format"
)

// ============================================================================
// Collected (non-streaming) Responses body
// ============================================================================

// truncatedJSONUpstream answers a NON-STREAM Responses request with a 200 whose
// body is cut off exactly like a real upstream that died mid-answer.
func truncatedJSONUpstream(t *testing.T, declaredLength bool) http.HandlerFunc {
	t.Helper()
	partial := `{"id":"resp_trunc","object":"response","status":"completed","output":[`
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if declaredLength {
			// Declare more than is written: the client's read fails with
			// unexpected EOF, which is the io.Copy error path.
			w.Header().Set("Content-Length", "4096")
		}
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, partial)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	}
}

// TestOrderedCollectedResponsesDoesNotCommitATruncatedBody proves the collected
// body is validated BEFORE it commits, so the fallback window is still open: the
// wrapper's second member serves the request and the consumer receives a parseable
// answer, not the truncated bytes.
func TestOrderedCollectedResponsesDoesNotCommitATruncatedBody(t *testing.T) {
	for _, tc := range []struct {
		name           string
		declaredLength bool
	}{
		{name: "body ends cleanly inside the JSON", declaredLength: false},
		{name: "declared length was never delivered", declaredLength: true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			env := newOrderedEnv(t, orderedEnvConfig{
				Providers: []orderedProviderSpec{
					{Key: "broken", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-broken"},
						Handler: truncatedJSONUpstream(t, tc.declaredLength)},
					{Key: "good", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-good"}},
				},
				Routes: orderedWrapperRoutes("coding", []config.RouteMember{
					{Provider: "broken", Model: "m-broken"},
					{Provider: "good", Model: "m-good"},
				}),
			})

			recorder := env.doResponses(context.Background(),
				`{"model":"coding","store":false,"input":"Reply OK"}`)

			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 from the second member (body=%s)", recorder.Code, recorder.Body.String())
			}
			body := recorder.Body.String()
			if strings.Contains(body, `"resp_trunc"`) || strings.HasPrefix(strings.TrimSpace(body), `{"id":"resp_trunc"`) {
				t.Fatalf("the consumer received the truncated body (body=%s)", body)
			}
			var decoded map[string]any
			if err := json.Unmarshal([]byte(body), &decoded); err != nil {
				t.Fatalf("the consumer received unparseable JSON: %v (body=%s)", err, body)
			}
			if decoded["status"] != "completed" {
				t.Fatalf("the consumer received status %v, want the second member's completed response (body=%s)",
					decoded["status"], body)
			}
			if got := env.upstreams["broken"].Calls(); got != 1 {
				t.Fatalf("the broken member was attempted %d times, want exactly 1", got)
			}
			if got := env.upstreams["good"].Calls(); got != 1 {
				t.Fatalf("the fallback member was attempted %d times, want exactly 1 (the truncated body never committed)", got)
			}
			// The broken member's own failure is recorded, not silently dropped.
			offerKey, _, _ := env.scopeKeys("broken", "m-broken")
			if entry := env.healthEntry(offerKey); entry == nil {
				t.Fatal("the member that produced a truncated body was not cooled")
			}
		})
	}
}

// TestStagedCollectedBodyValidation pins the writer's collected-body verdicts:
// complete JSON is not enough, the body must BE the native Response object a
// Responses client can decode before it commits.
func TestStagedCollectedBodyValidation(t *testing.T) {
	valid := `{"id":"resp_1","object":"response","status":"completed","output":[]}`
	for _, tc := range []struct {
		name       string
		body       string
		cutShort   error
		wantCommit bool
		wantIn     string
	}{
		{name: "complete JSON commits", body: valid, wantCommit: true},
		{name: "incomplete terminal commits", body: `{"id":"resp_1","object":"response","status":"incomplete","output":[]}`, wantCommit: true},
		{name: "truncated JSON never commits", body: `{"id":"resp_1","object":"respo`, wantIn: "truncated or invalid JSON"},
		{name: "empty body never commits", body: "", wantIn: "empty body"},
		{name: "cut-short read never commits", body: valid, cutShort: fmt.Errorf("unexpected EOF"), wantIn: "cut short"},
		{
			// A 200 that carries an upstream ERROR is not an answer, however
			// well-formed its JSON is.
			name:   "error envelope never commits",
			body:   `{"error":{"message":"overloaded","type":"server_error"}}`,
			wantIn: "error envelope",
		},
		{
			name:   "a Response object carrying an error never commits",
			body:   `{"id":"resp_1","object":"response","status":"completed","output":[],"error":{"message":"upstream exploded"}}`,
			wantIn: "error envelope",
		},
		{
			name:   "failed status never commits",
			body:   `{"id":"resp_1","object":"response","status":"failed","output":[],"error":{"message":"x","code":"upstream_error"}}`,
			wantIn: "error envelope",
		},
		{
			name:   "in-progress status never commits",
			body:   `{"id":"resp_1","object":"response","status":"in_progress","output":[]}`,
			wantIn: "status \"in_progress\" instead of a successful terminal",
		},
		{name: "a bare JSON array never commits", body: `[]`, wantIn: "not a JSON object"},
		{name: "null never commits", body: `null`, wantIn: "not a JSON object"},
		{name: "a JSON string never commits", body: `"completed"`, wantIn: "not a JSON object"},
		{name: "a foreign object never commits", body: `{"choices":[]}`, wantIn: "instead of \"response\""},
		{name: "numeric id", body: `{"id":123,"object":"response","status":"completed","output":[]}`, wantIn: "with no id"},
		{name: "boolean id", body: `{"id":true,"object":"response","status":"completed","output":[]}`, wantIn: "with no id"},
		{name: "blank id", body: `{"id":" ","object":"response","status":"completed","output":[]}`, wantIn: "with no id"},
		{name: "a Response with no id never commits", body: `{"object":"response","status":"completed","output":[]}`, wantIn: "with no id"},
		{name: "a Response with no output never commits", body: `{"id":"resp_1","object":"response","status":"completed"}`, wantIn: "no output array"},
		{name: "a Response with a non-array output never commits", body: `{"id":"resp_1","object":"response","status":"completed","output":null}`, wantIn: "no output array"},
		{name: "a Response with no status never commits", body: `{"id":"resp_1","object":"response","output":[]}`, wantIn: "no status"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			writer := newStagedAttemptWriter(recorder, stageJSONBody, nil, 0, 0, nil)
			writer.WriteHeader(http.StatusOK)
			if tc.body != "" {
				if _, err := writer.Write([]byte(tc.body)); err != nil {
					t.Fatalf("Write: %v", err)
				}
			}
			if tc.cutShort != nil {
				writer.noteUpstreamBodyError(tc.cutShort)
			}
			outcome := writer.Finish()
			if tc.wantCommit {
				if !outcome.Committed || outcome.Failure != nil {
					t.Fatalf("outcome = %+v, want a committed success", outcome)
				}
				if got := recorder.Body.String(); got != tc.body {
					t.Fatalf("committed body = %q, want %q", got, tc.body)
				}
				return
			}
			if outcome.Committed {
				t.Fatalf("a %s body committed: outcome=%+v body=%q", tc.name, outcome, recorder.Body.String())
			}
			if outcome.Failure == nil {
				t.Fatalf("a %s body produced no failure: outcome=%+v", tc.name, outcome)
			}
			if outcome.Failure.Kind != failureTransient {
				t.Fatalf("failure kind = %q, want a transient failure so a sibling may serve", outcome.Failure.Kind)
			}
			if !strings.Contains(outcome.Failure.Message, tc.wantIn) {
				t.Fatalf("failure = %q, want it to mention %q", outcome.Failure.Message, tc.wantIn)
			}
			if recorder.Body.Len() != 0 {
				t.Fatalf("bytes reached the client for a %s body: %q", tc.name, recorder.Body.String())
			}
		})
	}
}

// TestStagedSSEDeliveredTerminalSurvivesATrailingReadError proves the rule the
// collected check must NOT break: a stream whose validated terminal already
// reached the consumer is a delivered success, even when the upstream body broke
// immediately afterwards.
func TestStagedSSEDeliveredTerminalSurvivesATrailingReadError(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	writer.WriteHeader(http.StatusOK)
	frames := []string{
		stagedFrame("response.created",
			`{"type":"response.created","response":{"id":"resp_1","model":"offer-model","status":"in_progress"}}`),
		stagedFrame("response.output_text.delta", stagedDeltaPayload),
		stagedFrame("response.completed", stagedUsageTerminal("resp_1", "offer-model", 7, 3)),
	}
	for _, frame := range frames {
		if _, err := writer.Write([]byte(frame)); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}
	writer.noteUpstreamBodyError(fmt.Errorf("unexpected EOF"))
	outcome := writer.Finish()
	if !outcome.Committed || outcome.Failure != nil || outcome.Rendered {
		t.Fatalf("outcome = %+v, want the delivered success to stand", outcome)
	}
	if got := countOccurrences(recorder.Body.String(), "event: response.completed"); got != 1 {
		t.Fatalf("client received %d success terminals, want exactly 1 (body=%s)", got, recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), "response.failed") {
		t.Fatalf("a trailing read error appended a failure terminal (body=%s)", recorder.Body.String())
	}
}

// ============================================================================
// Bounded managed streaming memory
// ============================================================================

// TestStagedStreamDiscardsBytesAfterTheFrozenVerdict proves the writer stops
// buffering the moment the one terminal reached the consumer: a large trailing
// body is neither forwarded nor retained.
func TestStagedStreamDiscardsBytesAfterTheFrozenVerdict(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	writer.WriteHeader(http.StatusOK)
	if _, err := writer.Write([]byte(stagedFrame("response.output_text.delta", stagedDeltaPayload))); err != nil {
		t.Fatalf("Write delta: %v", err)
	}
	if _, err := writer.Write([]byte(stagedFrame("response.completed",
		stagedUsageTerminal("resp_1", "offer-model", 7, 3)))); err != nil {
		t.Fatalf("Write terminal: %v", err)
	}

	// A megabyte of trailing content in ONE unterminated frame: none of it may be
	// held, because no frame that starts after the verdict can ever be delivered.
	tail := strings.Repeat("x", 1<<20)
	if _, err := writer.Write([]byte(`data: {"type":"response.output_text.delta","delta":"` + tail)); err != nil {
		t.Fatalf("Write tail: %v", err)
	}
	if retained := writer.retainedBodyBytes(); retained != 0 {
		t.Fatalf("the writer retained %d bytes of a post-verdict frame, want 0", retained)
	}
	// A second megabyte in the same never-terminated frame: still nothing held.
	if _, err := writer.Write([]byte(tail)); err != nil {
		t.Fatalf("Write second tail: %v", err)
	}
	if retained := writer.retainedBodyBytes(); retained != 0 {
		t.Fatalf("the writer retained %d bytes after the verdict, want 0", retained)
	}
	outcome := writer.Finish()
	if !outcome.Committed || outcome.Failure != nil {
		t.Fatalf("outcome = %+v, want the delivered success to stand", outcome)
	}
	if strings.Contains(recorder.Body.String(), tail[:64]) {
		t.Fatal("content that arrived after the terminal reached the consumer")
	}
}

// TestStagedStreamCapsOneUnterminatedPostCommitFrame proves a post-commit frame
// that never ends is bounded: the stream is sealed as a failure (one native
// failure terminal) instead of buffering the frame forever.
func TestStagedStreamCapsOneUnterminatedPostCommitFrame(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	writer.WriteHeader(http.StatusOK)
	if _, err := writer.Write([]byte(stagedFrame("response.created",
		`{"type":"response.created","response":{"id":"resp_1","model":"offer-model","status":"in_progress"}}`))); err != nil {
		t.Fatalf("Write lifecycle: %v", err)
	}
	// Commit with real content, then send a frame that never terminates.
	if _, err := writer.Write([]byte(stagedFrame("response.output_text.delta", stagedDeltaPayload))); err != nil {
		t.Fatalf("Write delta: %v", err)
	}
	chunk := []byte(strings.Repeat("y", 1<<20))
	for written := 0; written <= postCommitFrameLimit; written += len(chunk) {
		if _, err := writer.Write(chunk); err != nil {
			t.Fatalf("Write oversized frame: %v", err)
		}
	}
	if retained := writer.retainedBodyBytes(); retained > postCommitFrameLimit {
		t.Fatalf("the writer retained %d bytes of one unterminated frame, want at most %d", retained, postCommitFrameLimit)
	}
	outcome := writer.Finish()
	if !outcome.Committed {
		t.Fatalf("outcome = %+v, want the committed content to stand", outcome)
	}
	if outcome.Failure == nil {
		t.Fatal("an unbounded post-commit frame settled as a success")
	}
	body := recorder.Body.String()
	if got := countOccurrences(body, "event: response.failed"); got != 1 {
		t.Fatalf("client received %d failure terminals, want exactly 1 (body length %d)", got, len(body))
	}
}

// ============================================================================
// Replay / tee channels
// ============================================================================

// TestReplayCoreEventsStopsAtTheTerminal proves the replay forwards the terminal,
// stops there and DRAINS the rest of the upstream stream, so neither this relay
// nor the upstream producer is left blocked.
func TestReplayCoreEventsStopsAtTheTerminal(t *testing.T) {
	staged := []format.CoreStreamEvent{{Type: format.CoreTextDelta, Index: 0, Delta: "hi"}}
	rest := make(chan format.CoreStreamEvent)
	var released atomic.Int32
	replay := replayCoreEvents(context.Background(), staged, rest, func() { released.Add(1) })

	// The producer keeps writing: the staged delta, the terminal, then a late
	// event that must never be forwarded.
	go func() {
		rest <- format.CoreStreamEvent{Type: format.CoreEventCompleted, Status: "completed"}
		rest <- format.CoreStreamEvent{Type: format.CoreEventInProgress}
		close(rest)
	}()

	var got []format.CoreStreamEvent
	for event := range replay {
		got = append(got, event)
	}
	if len(got) != 2 {
		t.Fatalf("replay forwarded %d events (%+v), want the delta and the terminal", len(got), got)
	}
	if got[0].Type != format.CoreTextDelta || got[1].Type != format.CoreEventCompleted {
		t.Fatalf("replay order = %v, want the delta then the terminal", got)
	}
	if released.Load() != 1 {
		t.Fatalf("the attempt's cancellation was released %d times, want exactly 1", released.Load())
	}
}

// TestReplayCoreEventsHonoursCancellation proves a consumer that stops reading
// does not wedge the relay: a cancelled context ends the forwarding and the
// upstream stream is drained so its producer can finish.
func TestReplayCoreEventsHonoursCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	rest := make(chan format.CoreStreamEvent)
	replay := replayCoreEvents(ctx, nil, rest, nil)
	cancel()
	// Nothing reads from replay. The relay must give up and start draining, so
	// this send is received instead of blocking forever.
	sent := make(chan struct{})
	go func() {
		rest <- format.CoreStreamEvent{Type: format.CoreEventCompleted, Status: "completed"}
		close(sent)
	}()
	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		close(rest)
		t.Fatal("the replay never drained the upstream stream after cancellation")
	}
	for range replay {
	}
	close(rest)
}

// TestTeeCoreUsageStopsAtTheTerminal proves the tee forwards up to the terminal,
// freezes the usage there and stops: a late event is neither forwarded nor allowed
// to rewrite the bill, and the source is drained.
func TestTeeCoreUsageStopsAtTheTerminal(t *testing.T) {
	outcome := &coreUpstreamOutcome{}
	events := make(chan format.CoreStreamEvent)
	tee := teeCoreUsage(context.Background(), events, outcome)
	go func() {
		events <- format.CoreStreamEvent{Type: format.CoreEventInProgress,
			Usage: &format.CoreUsage{InputTokens: 11, Reported: true, Source: format.UsageProvenanceUpstream}}
		events <- format.CoreStreamEvent{Type: format.CoreEventCompleted, Status: "completed",
			Usage: &format.CoreUsage{OutputTokens: 2, Reported: true, Source: format.UsageProvenanceUpstream}}
		// After the terminal: must be drained, not forwarded, and never billed.
		events <- format.CoreStreamEvent{Type: format.CoreEventInProgress,
			Usage: &format.CoreUsage{InputTokens: 9999, OutputTokens: 9999, Reported: true, Source: format.UsageProvenanceUpstream}}
		close(events)
	}()
	var got []format.CoreStreamEvent
	for event := range tee {
		got = append(got, event)
	}
	if len(got) != 2 {
		t.Fatalf("tee forwarded %d events (%+v), want the in-progress report and the terminal", len(got), got)
	}
	if got[1].Type != format.CoreEventCompleted {
		t.Fatalf("tee did not forward the terminal: %+v", got)
	}
	usage, reported := outcome.StreamUsage()
	if !reported {
		t.Fatal("no usage was recorded")
	}
	if usage.InputTokens != 11 || usage.OutputTokens != 2 {
		t.Fatalf("billed usage = %d/%d, want the delivered terminal's 11/2", usage.InputTokens, usage.OutputTokens)
	}
}

// ============================================================================
// Synchronous health settlement
// ============================================================================

// TestSynchronousVerdictKeepsTheHalfOpenLease proves a synchronous (non-streaming)
// verdict is recorded while the attempt STILL OWNS its half-open probe lease.
// Releasing first opened a window in which a competing request took the probe, and
// this attempt's own report was then ignored as a non-owner's — a successful probe
// that never cleared the scope.
func TestSynchronousVerdictKeepsTheHalfOpenLease(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{{
			Key:      "anth",
			Protocol: config.ProtocolAnthropic,
			Models:   []string{"m-ok"},
		}},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "anth", Model: "m-ok"}}),
	})
	rt := env.srv.orderedRuntimeFor()
	offerKey, _, _ := env.scopeKeys("anth", "m-ok")
	scope := healthScope{Kind: scopeOffer, Key: offerKey}
	start := time.Unix(1_700_000_000, 0)
	clock := newTestClock(start)
	clock.install(rt)
	rt.health.reportTransient(scope, 0, "upstream 503")
	clock.set(start.Add(transportCooldownCeiling + time.Minute))

	var (
		hookRan            atomic.Bool
		competitorAdmitted atomic.Bool
		entryBeforeVerdict atomic.Bool
	)
	// The seam runs at the START of the verdict: a competing request tries to take
	// the probe there, which is exactly the window a release-before-verdict opens.
	rt.health.verdictHook = func(reported healthScope) {
		if !hookRan.CompareAndSwap(false, true) {
			return
		}
		entryBeforeVerdict.Store(env.healthEntry(offerKey) != nil)
		competitorAdmitted.Store(rt.health.admit(reported, "competing-request").Allowed)
	}

	// A non-streaming request settles at the commit: no deferred settlement.
	recorder := env.doMessages(context.Background(),
		`{"model":"coding","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	if !hookRan.Load() {
		t.Fatal("the attempt never reached the coordinator's verdict")
	}
	if competitorAdmitted.Load() {
		t.Fatal("a competing request took the half-open lease before the synchronous verdict landed")
	}
	if !entryBeforeVerdict.Load() {
		t.Fatal("the cooling entry vanished before the verdict: the probe had nothing to clear")
	}
	if entry := env.healthEntry(offerKey); entry != nil {
		t.Fatalf("the successful probe did not clear its own cooldown: %+v", entry)
	}
	if _, held := leaseExpiry(rt, scope); held {
		t.Fatal("the settled attempt left its half-open lease behind")
	}
}

// TestCaptureStreamedBodySkipsManagedUsageOnly proves a managed attempt never
// captures its whole body for usage accounting: only tracing needs the bytes, so a
// large managed answer is not held in memory twice.
func TestCaptureStreamedBodySkipsManagedUsageOnly(t *testing.T) {
	for _, tc := range []struct {
		name         string
		trace        bool
		usage        bool
		managed      bool
		wantCaptured bool
	}{
		{name: "managed, usage only", usage: true, managed: true},
		{name: "managed, tracing", trace: true, managed: true, wantCaptured: true},
		{name: "managed, tracing and usage", trace: true, usage: true, managed: true, wantCaptured: true},
		{name: "unmanaged, usage only", usage: true, wantCaptured: true},
		{name: "unmanaged, tracing", trace: true, wantCaptured: true},
		{name: "nothing enabled", managed: true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			if got := captureStreamedBody(tc.trace, tc.usage, tc.managed); got != tc.wantCaptured {
				t.Fatalf("captureStreamedBody(trace=%v, usage=%v, managed=%v) = %v, want %v",
					tc.trace, tc.usage, tc.managed, got, tc.wantCaptured)
			}
		})
	}
}
