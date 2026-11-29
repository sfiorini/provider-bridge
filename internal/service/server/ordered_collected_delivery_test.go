// Package server tests for the integration audit of 937235b: the collected
// (buffered) delivery boundary and the post-commit frame bound.
//
// This file closes:
//
//   - the COLLECTED Responses body: complete JSON is not a Response object. A 200
//     carrying an error envelope, a failed status, a bare `[]` or `null` used to
//     commit as the attempt's answer, so the consumer received a "success" it
//     cannot decode and the fallback window was spent;
//   - the COLLECTED Core (Messages / Chat) delivery: health and accounting used to
//     settle at the commit, i.e. before the body was encoded and written. A write
//     that failed still cleared a cooldown and billed a turn the consumer never
//     received — a downstream disconnect is not evidence about the upstream;
//   - the post-commit frame bound: it applied only to the unterminated residue, so
//     an oversized frame that happened to be COMPLETE inside one write was
//     forwarded whole, and the bound depended on the upstream's write boundaries;
//   - the undelimited terminal: a terminal whose blank line never arrived was
//     promoted into a success even when the body had been CUT (io.ErrUnexpectedEOF),
//     so a truncated stream could settle as a delivered turn.

package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"providerbridge/internal/config"
	"providerbridge/internal/format"
	"providerbridge/internal/service/provider"
	"providerbridge/internal/service/stats"
)

// ============================================================================
// Collected Responses: the body must BE a Response object
// ============================================================================

// jsonBodyUpstream answers every request with a 200 and a fixed JSON body.
func jsonBodyUpstream(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, body)
	}
}

// TestOrderedCollectedResponsesRejectsANonResponseBody proves every 200 whose body
// is not a native Response object leaves the fallback window OPEN: the sibling
// member serves, and the member that answered with a non-answer is cooled instead
// of being reported as the request's success.
func TestOrderedCollectedResponsesRejectsANonResponseBody(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "error envelope", body: `{"error":{"message":"overloaded","type":"server_error"}}`},
		{name: "failed status", body: `{"id":"resp_bad","object":"response","status":"failed","output":[],"error":{"message":"exploded","code":"upstream_error"}}`},
		{name: "bare JSON array", body: `[]`},
		{name: "null", body: `null`},
		{name: "completed with no output", body: `{"id":"resp_bad","object":"response","status":"completed"}`},
		{name: "a foreign protocol object", body: `{"id":"chatcmpl-1","object":"chat.completion","choices":[]}`},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			env := newOrderedEnv(t, orderedEnvConfig{
				Providers: []orderedProviderSpec{
					{Key: "broken", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-broken"},
						Handler: jsonBodyUpstream(tc.body)},
					{Key: "good", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-good"}},
				},
				Routes: orderedWrapperRoutes("coding", []config.RouteMember{
					{Provider: "broken", Model: "m-broken"},
					{Provider: "good", Model: "m-good"},
				}),
			})

			recorder := env.doResponses(context.Background(), `{"model":"coding","store":false,"input":"Reply OK"}`)

			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 from the second member (body=%s)", recorder.Code, recorder.Body.String())
			}
			body := recorder.Body.String()
			if strings.Contains(body, "resp_bad") || strings.Contains(body, `"error"`) {
				t.Fatalf("the consumer received the rejected body (body=%s)", body)
			}
			if !strings.Contains(body, `"status":"completed"`) {
				t.Fatalf("the consumer did not receive the second member's completed response (body=%s)", body)
			}
			if got := env.upstreams["broken"].Calls(); got != 1 {
				t.Fatalf("the broken member was attempted %d times, want exactly 1", got)
			}
			if got := env.upstreams["good"].Calls(); got != 1 {
				t.Fatalf("the fallback member was attempted %d times, want exactly 1 (the non-answer never committed)", got)
			}
			// The failure belongs to the member that produced it: it is cooled, so
			// the next request starts with its sibling.
			offerKey, _, _ := env.scopeKeys("broken", "m-broken")
			if entry := env.healthEntry(offerKey); entry == nil {
				t.Fatal("the member that answered with a non-Response body was not cooled")
			}
		})
	}
}

// TestOrderedCollectedResponsesCommitsANativeObject is the negative control for
// the check above: a valid Response object still commits, exactly once, with no
// second member contacted.
func TestOrderedCollectedResponsesCommitsANativeObject(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "good", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-good"}},
			{Key: "spare", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-spare"}},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{
			{Provider: "good", Model: "m-good"},
			{Provider: "spare", Model: "m-spare"},
		}),
	})
	recorder := env.doResponses(context.Background(), `{"model":"coding","store":false,"input":"Reply OK"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	if got := env.upstreams["good"].Calls(); got != 1 {
		t.Fatalf("the serving member was attempted %d times, want exactly 1", got)
	}
	if got := env.upstreams["spare"].Calls(); got != 0 {
		t.Fatalf("the spare member was attempted %d times, want 0 (the valid body committed)", got)
	}
}

// ============================================================================
// Collected Core delivery: settle only after the body reached the consumer
// ============================================================================

// failingBodyWriter accepts headers and rejects every body write, the way a
// disconnect mid-body does.
type failingBodyWriter struct {
	*httptest.ResponseRecorder
	writeAttempts int
}

func (w *failingBodyWriter) Write(p []byte) (int, error) {
	w.writeAttempts++
	return 0, errors.New("broken pipe")
}

// TestOrderedCollectedMessagesWriteFailureIsADisconnect proves a collected
// Messages attempt whose body could not be written DOWNSTREAM is not a success:
// the cooling scope is NOT cleared (the upstream proved nothing) and the
// half-open probe lease is released instead of being held for its whole TTL.
func TestOrderedCollectedMessagesWriteFailureIsADisconnect(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{{
			Key:      "anth",
			Protocol: config.ProtocolAnthropic,
			Models:   []string{"m-anth"},
		}},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "anth", Model: "m-anth"}}),
	})
	rt := env.srv.orderedRuntimeFor()
	scope, _ := halfOpenScope(t, env, "anth", "m-anth")

	req := httptest.NewRequest(http.MethodPost, "/v1/messages",
		strings.NewReader(`{"model":"coding","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`))
	writer := &failingBodyWriter{ResponseRecorder: httptest.NewRecorder()}
	env.srv.ServeHTTP(writer, req)

	if writer.writeAttempts == 0 {
		t.Fatal("the handler never attempted to write the collected body")
	}
	if entry := env.healthEntry(scope.Key); entry == nil {
		t.Fatal("a downstream write failure CLEARED the cooling entry: health is settled before the body is delivered")
	}
	if _, held := leaseExpiry(rt, scope); held {
		t.Fatal("the abandoned attempt left its half-open lease behind")
	}
}

// TestSettleInboundCollectionSettlesOnlyADeliveredBody pins the helper's two
// branches directly: a write failure abandons the probe (no penalty), a delivered
// body settles success.
func TestSettleInboundCollectionSettlesOnlyADeliveredBody(t *testing.T) {
	newSettlement := func(t *testing.T) (*orderedEnv, healthScope, *healthSettlement) {
		t.Helper()
		env := newOrderedEnv(t, orderedEnvConfig{
			Providers: []orderedProviderSpec{{
				Key:      "anth",
				Protocol: config.ProtocolAnthropic,
				Models:   []string{"m-anth"},
			}},
			Routes: orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "anth", Model: "m-anth"}}),
		})
		scope, _ := halfOpenScope(t, env, "anth", "m-anth")
		settlement := newHealthSettlement(env.srv.orderedRuntimeFor(), []healthScope{scope}, "owner-1",
			attemptMember{Candidate: provider.ProviderCandidate{ProviderKey: "anth", ModelSlug: "m-anth"}})
		return env, scope, settlement
	}

	t.Run("write failure abandons without a verdict", func(t *testing.T) {
		env, scope, settlement := newSettlement(t)
		env.srv.settleInboundCollection(context.Background(), "coding", nil, settlement, format.CoreUsage{}, false,
			time.Now(), errors.New("write response body: broken pipe"))
		if entry := env.healthEntry(scope.Key); entry == nil {
			t.Fatal("a write failure cleared the cooldown")
		}
	})

	t.Run("delivered body settles success", func(t *testing.T) {
		env, scope, settlement := newSettlement(t)
		outcome := &coreUpstreamOutcome{Preferred: provider.ProviderCandidate{
			ProviderKey: "anth", UpstreamModel: "m-anth", Protocol: config.ProtocolAnthropic,
		}}
		env.srv.settleInboundCollection(context.Background(), "coding", outcome, settlement, format.CoreUsage{}, false, time.Now(), nil)
		if entry := env.healthEntry(scope.Key); entry != nil {
			t.Fatalf("a delivered body did not clear the cooldown: %+v", entry)
		}
	})
}

// TestOrderedCollectedChatWriteFailureIsADisconnect is the Chat half of the rule:
// the Chat collected body must also reach the consumer before health settles.
func TestOrderedCollectedChatWriteFailureIsADisconnect(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{{
			Key:      "chat",
			Protocol: config.ProtocolOpenAIChat,
			Models:   []string{"m-chat"},
		}},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "chat", Model: "m-chat"}}),
	})
	rt := env.srv.orderedRuntimeFor()
	scope, _ := halfOpenScope(t, env, "chat", "m-chat")

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"coding","messages":[{"role":"user","content":"hi"}]}`))
	writer := &failingBodyWriter{ResponseRecorder: httptest.NewRecorder()}
	env.srv.ServeHTTP(writer, req)

	if writer.writeAttempts == 0 {
		t.Fatal("the handler never attempted to write the collected body")
	}
	if entry := env.healthEntry(scope.Key); entry == nil {
		t.Fatal("a downstream write failure CLEARED the cooling entry on the Chat wire")
	}
	if _, held := leaseExpiry(rt, scope); held {
		t.Fatal("the abandoned Chat attempt left its half-open lease behind")
	}
}

// ============================================================================
// Post-commit frame bound: independent of write boundaries
// ============================================================================

// oversizedFrame renders ONE complete Responses frame larger than the post-commit
// frame bound, so the writer has to classify a frame it may not buffer.
func oversizedFrame(size int) string {
	payload := `{"type":"response.output_text.delta","delta":"` + strings.Repeat("y", size) + `"}`
	return stagedFrame("response.output_text.delta", payload)
}

// TestStagedStreamCapsACompleteOversizedFrame proves the frame bound is enforced
// on a frame the upstream ENDED inside one write. Before this, the bound was
// checked only on the unterminated residue, so a complete oversized frame was
// forwarded to the consumer (and buffered) regardless of its size.
func TestStagedStreamCapsACompleteOversizedFrame(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	writer.WriteHeader(http.StatusOK)
	if _, err := writer.Write([]byte(stagedFrame("response.output_text.delta", stagedDeltaPayload))); err != nil {
		t.Fatalf("Write delta: %v", err)
	}
	frame := oversizedFrame(postCommitFrameLimit)
	if _, err := writer.Write([]byte(frame)); err != nil {
		t.Fatalf("Write oversized frame: %v", err)
	}
	if retained := writer.retainedBodyBytes(); retained != 0 {
		t.Fatalf("the writer retained %d bytes of an oversized frame, want 0", retained)
	}
	body := recorder.Body.String()
	if strings.Contains(body, "yyyyyyyy") {
		t.Fatal("an oversized frame reached the consumer")
	}
	outcome := writer.Finish()
	if !outcome.Committed {
		t.Fatalf("outcome = %+v, want the committed content to stand", outcome)
	}
	if outcome.Failure == nil {
		t.Fatal("an oversized complete frame settled as a success")
	}
	if got := countOccurrences(recorder.Body.String(), "event: response.failed"); got != 1 {
		t.Fatalf("client received %d failure terminals, want exactly 1", got)
	}
}

// TestStagedStreamFrameBoundIsIndependentOfWriteBoundaries proves the SAME
// oversized frame is refused whether the upstream delivers it in one write or in
// many: the verdict may not depend on where the upstream's writes happen to end.
func TestStagedStreamFrameBoundIsIndependentOfWriteBoundaries(t *testing.T) {
	frame := oversizedFrame(postCommitFrameLimit)

	run := func(t *testing.T, chunk int) string {
		t.Helper()
		recorder := httptest.NewRecorder()
		writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
		writer.WriteHeader(http.StatusOK)
		if _, err := writer.Write([]byte(stagedFrame("response.output_text.delta", stagedDeltaPayload))); err != nil {
			t.Fatalf("Write delta: %v", err)
		}
		for offset := 0; offset < len(frame); offset += chunk {
			end := offset + chunk
			if end > len(frame) {
				end = len(frame)
			}
			if _, err := writer.Write([]byte(frame[offset:end])); err != nil {
				t.Fatalf("Write chunk: %v", err)
			}
		}
		outcome := writer.Finish()
		if outcome.Failure == nil {
			t.Fatalf("an oversized frame delivered in %d-byte chunks settled as a success", chunk)
		}
		return recorder.Body.String()
	}

	whole := run(t, len(frame))
	// A chunk size that is not aligned with the frame boundary: the frame is cut
	// inside its payload, exactly as a real upstream's writes can be.
	split := run(t, 1<<20)
	for _, body := range []string{whole, split} {
		if strings.Contains(body, "yyyyyyyy") {
			t.Fatal("an oversized frame reached the consumer in one of the write schedules")
		}
		if got := countOccurrences(body, "event: response.failed"); got != 1 {
			t.Fatalf("client received %d failure terminals, want exactly 1", got)
		}
	}
}

// ============================================================================
// The undelimited terminal after a CUT body
// ============================================================================

// TestStagedStreamDoesNotPromoteAnUndelimitedTailAfterACut proves a terminal that
// never reached its own frame boundary is not promoted into a success when the
// upstream body was CUT: the missing blank line is the truncation, so the terminal
// JSON may itself be incomplete. Before this, the tail was committed as the
// answer — the consumer received a success the upstream never finished sending.
func TestStagedStreamDoesNotPromoteAnUndelimitedTailAfterACut(t *testing.T) {
	terminal := `event: response.completed` + "\n" + `data: ` + stagedCompletedPayload

	t.Run("before the commit", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
		writer.WriteHeader(http.StatusOK)
		if _, err := writer.Write([]byte(stagedFrame("response.created",
			`{"type":"response.created","response":{"id":"resp_1","model":"offer-model","status":"in_progress"}}`))); err != nil {
			t.Fatalf("Write lifecycle: %v", err)
		}
		if _, err := writer.Write([]byte(terminal)); err != nil {
			t.Fatalf("Write unterminated terminal: %v", err)
		}
		writer.noteUpstreamBodyError(fmt.Errorf("read upstream response: %w", io.ErrUnexpectedEOF))
		outcome := writer.Finish()
		if outcome.Committed {
			t.Fatalf("a cut body committed: outcome=%+v body=%q", outcome, recorder.Body.String())
		}
		if outcome.Failure == nil || outcome.Failure.Kind != failureTransient {
			t.Fatalf("outcome = %+v, want a transient failure so a sibling may serve", outcome)
		}
		if recorder.Body.Len() != 0 {
			t.Fatalf("bytes reached the client for a cut body: %q", recorder.Body.String())
		}
	})

	t.Run("after the commit", func(t *testing.T) {
		recorder := httptest.NewRecorder()
		writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
		writer.WriteHeader(http.StatusOK)
		if _, err := writer.Write([]byte(stagedFrame("response.created",
			`{"type":"response.created","response":{"id":"resp_1","model":"offer-model","status":"in_progress"}}`))); err != nil {
			t.Fatalf("Write lifecycle: %v", err)
		}
		if _, err := writer.Write([]byte(stagedFrame("response.output_text.delta", stagedDeltaPayload))); err != nil {
			t.Fatalf("Write delta: %v", err)
		}
		if _, err := writer.Write([]byte(terminal)); err != nil {
			t.Fatalf("Write unterminated terminal: %v", err)
		}
		writer.noteUpstreamBodyError(io.ErrUnexpectedEOF)
		outcome := writer.Finish()
		if !outcome.Committed {
			t.Fatalf("outcome = %+v, want the committed content to stand", outcome)
		}
		if outcome.Failure == nil {
			t.Fatal("a cut body whose terminal never ended settled as a delivered success")
		}
		body := recorder.Body.String()
		if strings.Contains(body, "response.completed") {
			t.Fatalf("the cut, unterminated terminal was forwarded as a success (body=%s)", body)
		}
		if got := countOccurrences(body, "event: response.failed"); got != 1 {
			t.Fatalf("client received %d failure terminals, want exactly 1 (body=%s)", got, body)
		}
	})

	t.Run("a clean EOF still dispatches the tail", func(t *testing.T) {
		// The negative control: without a read error the upstream simply omitted its
		// final blank line, and the terminal IS the answer. It is forwarded (with the
		// missing terminator) exactly once.
		recorder := httptest.NewRecorder()
		writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
		writer.WriteHeader(http.StatusOK)
		if _, err := writer.Write([]byte(stagedFrame("response.created",
			`{"type":"response.created","response":{"id":"resp_1","model":"offer-model","status":"in_progress"}}`))); err != nil {
			t.Fatalf("Write lifecycle: %v", err)
		}
		if _, err := writer.Write([]byte(stagedFrame("response.output_text.delta", stagedDeltaPayload))); err != nil {
			t.Fatalf("Write delta: %v", err)
		}
		if _, err := writer.Write([]byte(terminal)); err != nil {
			t.Fatalf("Write unterminated terminal: %v", err)
		}
		outcome := writer.Finish()
		if !outcome.Committed || outcome.Failure != nil {
			t.Fatalf("outcome = %+v, want the undelimited terminal to be delivered", outcome)
		}
		body := recorder.Body.String()
		if got := countOccurrences(body, "event: response.completed"); got != 1 {
			t.Fatalf("client received %d success terminals, want exactly 1 (body=%s)", got, body)
		}
		if !strings.HasSuffix(body, "\n\n") {
			t.Fatalf("the dispatched tail was not terminated (body=%q)", body)
		}
		if strings.Contains(body, "response.failed") {
			t.Fatalf("a delivered tail was followed by a failure terminal (body=%s)", body)
		}
	})
}

// TestWriteCollectedJSONEncodesBeforeItWrites proves a payload that cannot be
// encoded never reaches the wire: the old path wrote the 200 status first, so a
// rendering failure left the consumer with a `200` and no body. The failure is
// reported as an ENCODE failure (nothing written), which the collected settlement
// distinguishes from a disconnect.
func TestWriteCollectedJSONEncodesBeforeItWrites(t *testing.T) {
	recorder := httptest.NewRecorder()
	err := writeCollectedJSON(context.Background(), recorder, http.StatusOK, map[string]any{"bad": func() {}})
	if err == nil {
		t.Fatal("an unencodable payload was reported as delivered")
	}
	if !errors.Is(err, errCollectedEncode) {
		t.Fatalf("error = %v, want an encode failure", err)
	}
	if recorder.Body.Len() != 0 {
		t.Fatalf("bytes reached the consumer for an unencodable payload: %q", recorder.Body.String())
	}
	if recorder.Header().Get("Content-Type") != "" {
		t.Fatalf("the response headers were written for an unencodable payload: %v", recorder.Header())
	}

	// The readable half: a normal payload is written whole.
	recorder = httptest.NewRecorder()
	if err := writeCollectedJSON(context.Background(), recorder, http.StatusOK, map[string]any{"ok": true}); err != nil {
		t.Fatalf("writeCollectedJSON: %v", err)
	}
	if recorder.Code != http.StatusOK || recorder.Body.String() != `{"ok":true}` {
		t.Fatalf("status/body = %d/%q, want 200 and the encoded payload", recorder.Code, recorder.Body.String())
	}
}

type interruptedCollectedWriter struct {
	*httptest.ResponseRecorder
	onWrite func()
	short   bool
	writes  int
}

func (w *interruptedCollectedWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.onWrite != nil {
		w.onWrite()
	}
	if w.short {
		p = p[:len(p)/2]
	}
	return w.ResponseRecorder.Write(p)
}

func TestOrderedCollectedDeliveryRequiresLiveConsumerAndWholeWrite(t *testing.T) {
	for _, wire := range []struct {
		path, body, provider, model, protocol string
	}{
		{"/v1/responses", `{"model":"coding","input":"hi","store":false}`, "raw", "m-raw", config.ProtocolOpenAIResponse},
		{"/v1/responses", `{"model":"coding","input":"hi","store":false}`, "adapted", "m-adapted", config.ProtocolOpenAIChat},
		{"/v1/chat/completions", `{"model":"coding","messages":[{"role":"user","content":"hi"}]}`, "chat", "m-chat", config.ProtocolOpenAIChat},
		{"/v1/messages", `{"model":"coding","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`, "anth", "m-anth", config.ProtocolAnthropic},
	} {
		for _, short := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/short_write_%v", wire.provider, short), func(t *testing.T) {
				env := newOrderedEnv(t, orderedEnvConfig{
					Providers: []orderedProviderSpec{{Key: wire.provider, Protocol: wire.protocol, Models: []string{wire.model}}},
					Routes:    orderedWrapperRoutes("coding", []config.RouteMember{{Provider: wire.provider, Model: wire.model}}),
				})
				capture, registry := captureCompletion()
				env.srv.pluginRegistry = registry
				env.srv.stats = stats.NewSessionStats()
				scope, _ := halfOpenScope(t, env, wire.provider, wire.model)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				writer := &interruptedCollectedWriter{ResponseRecorder: httptest.NewRecorder(), short: short}
				if !short {
					writer.onWrite = cancel
				}
				req := httptest.NewRequest(http.MethodPost, wire.path, strings.NewReader(wire.body)).WithContext(ctx)
				env.srv.ServeHTTP(writer, req)
				if writer.writes != 1 {
					t.Fatalf("body writes = %d, want one", writer.writes)
				}
				if entry := env.healthEntry(scope.Key); entry == nil {
					t.Fatal("a failed delivery cleared the cooldown")
				}
				if _, held := leaseExpiry(env.srv.orderedRuntimeFor(), scope); held {
					t.Fatal("a failed delivery left the probe lease behind")
				}
				if !capture.called || capture.result.Status != "error" {
					t.Fatalf("completion = %+v, want a delivery error", capture.result)
				}
				if capture.result.InputTokens != 0 || capture.result.OutputTokens != 0 || capture.result.Cost != 0 {
					t.Fatalf("failed delivery was billed: %+v", capture.result)
				}
				if summary := env.srv.stats.Summary(); summary.Requests != 0 {
					t.Fatalf("failed delivery recorded usage statistics: %+v", summary)
				}
			})
		}
	}
}

func TestWriteCollectedJSONWithCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	writer := &interruptedCollectedWriter{ResponseRecorder: httptest.NewRecorder()}
	err := writeCollectedJSON(ctx, writer, http.StatusOK, map[string]bool{"ok": true})
	if !errors.Is(err, context.Canceled) || writer.writes != 0 || writer.Header().Get("Content-Type") != "" {
		t.Fatalf("error=%v writes=%d headers=%v, want cancellation before headers or body", err, writer.writes, writer.Header())
	}
}
