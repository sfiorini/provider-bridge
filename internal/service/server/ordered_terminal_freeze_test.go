// Package server tests for the managed Responses terminal gate.
//
// This file closes the TERMINAL-VERDICT audit:
//
//   - the verdict (wire, health and BILLING) is frozen at the FIRST delivered
//     terminal: a later frame — a foreign terminal, a malformed success, a
//     duplicate — must not change what the consumer received or what is billed.
//     Sealing after a DELIVERED success used to flip the billing verdict to "no
//     terminal delivered", so a turn the consumer received was recorded as an
//     error and never billed;
//   - an upstream error that is not a decodable Responses terminal (a generic
//     `error` event, a `response.failed` without a Response object, or one that
//     ends a different response) is NORMALIZED into the bridge's typed
//     response.failed frame: a strict client parses the event, so a raw foreign
//     frame is an undecodable terminal;
//   - the billing evidence is BOUNDED: the usage the delivered terminal carried is
//     frozen when it is forwarded, instead of retaining the whole streamed body;
//   - the completion record survives a trailing read error, so a turn that died
//     mid-body is recorded as the error it was rather than disappearing.

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"providerbridge/internal/config"
	"providerbridge/internal/format"
)

// stagedUsageTerminal is a validated success terminal carrying a measured usage.
func stagedUsageTerminal(id, model string, input, output int) string {
	return fmt.Sprintf(`{"type":"response.completed","response":{"id":%q,"status":"completed","model":%q,"usage":{"input_tokens":%d,"output_tokens":%d,"total_tokens":%d}}}`,
		id, model, input, output, input+output)
}

// decodedFailureTerminal decodes the ONE response.failed frame of a body.
func decodedFailureTerminal(t *testing.T, body string) map[string]any {
	t.Helper()
	if got := countOccurrences(body, "event: response.failed"); got != 1 {
		t.Fatalf("client received %d failure terminals, want exactly 1 (body=%s)", got, body)
	}
	idx := strings.Index(body, "event: response.failed")
	tail := body[idx:]
	dataIdx := strings.Index(tail, "data: ")
	if dataIdx < 0 {
		t.Fatalf("the failure terminal carried no data line (body=%s)", body)
	}
	payload := tail[dataIdx+len("data: "):]
	if end := strings.Index(payload, "\n\n"); end >= 0 {
		payload = payload[:end]
	}
	var event map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(payload)), &event); err != nil {
		t.Fatalf("the failure terminal is not decodable JSON (%v): %s", err, payload)
	}
	return event
}

// TestStagedWriterFreezesTheVerdictAtTheDeliveredTerminal proves a frame arriving
// AFTER the delivered success terminal cannot change the wire, the health verdict
// or the BILLING verdict.
func TestStagedWriterFreezesTheVerdictAtTheDeliveredTerminal(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	var got stagedDeliveredUsage
	var called bool
	writer.DeferCompletion(func(delivered stagedDeliveredUsage) {
		got = delivered
		called = true
	})

	if _, err := writer.Write([]byte(stagedFrame("response.created",
		`{"type":"response.created","response":{"id":"resp_1","model":"offer-model","status":"in_progress"}}`))); err != nil {
		t.Fatalf("Write lifecycle: %v", err)
	}
	if _, err := writer.Write([]byte(stagedFrame("response.output_text.delta", stagedDeltaPayload))); err != nil {
		t.Fatalf("Write delta: %v", err)
	}
	if _, err := writer.Write([]byte(stagedFrame("response.completed", stagedUsageTerminal("resp_1", "offer-model", 7, 3)))); err != nil {
		t.Fatalf("Write terminal: %v", err)
	}
	// Everything below arrives after the consumer already received a validated
	// success terminal and must be ignored completely.
	lateFrames := []string{
		// A malformed success terminal for another response.
		stagedFrame("response.completed", `{"type":"response.completed","response":{"id":"resp_9","status":"completed"}}`),
		// A foreign-protocol terminal.
		"data: [DONE]\n\n",
		// An upstream failure.
		stagedFrame("response.failed", stagedFailedPayload),
		// Extra content.
		stagedFrame("response.output_text.delta", `{"type":"response.output_text.delta","delta":"late"}`),
	}
	for _, frame := range lateFrames {
		if _, err := writer.Write([]byte(frame)); err != nil {
			t.Fatalf("Write late frame: %v", err)
		}
	}

	outcome := writer.Finish()
	if !outcome.Committed || outcome.Failure != nil || outcome.Rendered {
		t.Fatalf("outcome = %+v, want the committed success to stand", outcome)
	}
	body := recorder.Body.String()
	if strings.Contains(body, "response.failed") {
		t.Fatalf("a late frame appended a failure terminal (body=%s)", body)
	}
	if strings.Contains(body, "late") {
		t.Fatalf("content after the terminal reached the consumer (body=%s)", body)
	}
	if got := countOccurrences(body, "event: response.completed"); got != 1 {
		t.Fatalf("client received %d success terminals, want exactly 1 (body=%s)", got, body)
	}

	// The BILLING verdict is part of the frozen verdict: the delivered terminal
	// was a success with a measured usage, so the completion must say so.
	if !called {
		t.Fatal("the deferred completion never ran")
	}
	if !got.Delivered {
		t.Fatal("a delivered success terminal was recorded as undelivered: a later frame changed the billing verdict")
	}
	if !got.Present || got.Usage.InputTokens != 7 || got.Usage.OutputTokens != 3 {
		t.Fatalf("frozen usage = %+v (present=%v), want the delivered terminal's 7/3", got.Usage, got.Present)
	}
}

// TestStagedWriterNormalizesAGenericErrorFrame proves a generic SSE `error` event
// (which no Responses client can decode) reaches the consumer as ONE typed
// response.failed frame carrying this stream's identity.
func TestStagedWriterNormalizesAGenericErrorFrame(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	if _, err := writer.Write([]byte(stagedFrame("response.created",
		`{"type":"response.created","response":{"id":"resp_1","model":"offer-model","status":"in_progress"}}`) +
		stagedFrame("response.output_text.delta", stagedDeltaPayload))); err != nil {
		t.Fatalf("Write: %v", err)
	}
	generic := "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"server_error\",\"message\":\"upstream exploded\"}}\n\n"
	if _, err := writer.Write([]byte(generic)); err != nil {
		t.Fatalf("Write error frame: %v", err)
	}
	outcome := writer.Finish()
	if !outcome.Committed || outcome.Failure == nil {
		t.Fatalf("outcome = %+v, want a committed failure", outcome)
	}
	body := recorder.Body.String()
	if strings.Contains(body, "event: error") {
		t.Fatalf("the generic error event reached a Responses consumer (body=%s)", body)
	}
	event := decodedFailureTerminal(t, body)
	response, _ := event["response"].(map[string]any)
	if response == nil {
		t.Fatalf("the normalized terminal carried no Response object: %v", event)
	}
	if response["id"] != "resp_1" || response["status"] != "failed" || response["object"] != "response" {
		t.Fatalf("normalized response = %v, want the opened id and status failed", response)
	}
	if output, ok := response["output"].([]any); !ok || len(output) != 0 {
		t.Fatalf("normalized output = %v, want an empty array", response["output"])
	}
	errObject, _ := response["error"].(map[string]any)
	if message, _ := errObject["message"].(string); !strings.Contains(message, "upstream exploded") {
		t.Fatalf("normalized error = %v, want the upstream message", errObject)
	}
	if event["type"] != "response.failed" {
		t.Fatalf("normalized type = %v, want response.failed", event["type"])
	}
}

// TestStagedWriterNormalizesAMalformedResponseFailed proves a response.failed
// whose payload is not a typed terminal is normalized instead of forwarded.
func TestStagedWriterNormalizesAMalformedResponseFailed(t *testing.T) {
	cases := []struct {
		name    string
		payload string
	}{
		{name: "no response object", payload: `{"type":"response.failed"}`},
		{name: "wrong status", payload: `{"type":"response.failed","response":{"id":"resp_1","status":"completed","error":{"message":"boom"}}}`},
		{name: "no error object", payload: `{"type":"response.failed","response":{"id":"resp_1","status":"failed"}}`},
		{name: "another response", payload: `{"type":"response.failed","response":{"id":"resp_other","status":"failed","error":{"message":"boom"}}}`},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
			if _, err := writer.Write([]byte(stagedFrame("response.created",
				`{"type":"response.created","response":{"id":"resp_1","model":"offer-model","status":"in_progress"}}`) +
				stagedFrame("response.output_text.delta", stagedDeltaPayload))); err != nil {
				t.Fatalf("Write: %v", err)
			}
			if _, err := writer.Write([]byte(stagedFrame("response.failed", tc.payload))); err != nil {
				t.Fatalf("Write failure: %v", err)
			}
			outcome := writer.Finish()
			if !outcome.Committed || outcome.Failure == nil {
				t.Fatalf("outcome = %+v, want a committed failure", outcome)
			}
			body := recorder.Body.String()
			event := decodedFailureTerminal(t, body)
			response, _ := event["response"].(map[string]any)
			if response == nil || response["id"] != "resp_1" || response["status"] != "failed" {
				t.Fatalf("normalized response = %v, want the OPENED response with status failed (body=%s)", response, body)
			}
			if errObject, _ := response["error"].(map[string]any); errObject == nil {
				t.Fatalf("normalized terminal carried no error object: %v", response)
			}
		})
	}
}

// TestStagedWriterForwardsADecodableNativeFailure proves the other side: a proper
// response.failed for THIS stream is forwarded verbatim (it already carries the
// upstream's identity and error), exactly once.
func TestStagedWriterForwardsADecodableNativeFailure(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	if _, err := writer.Write([]byte(stagedFrame("response.created",
		`{"type":"response.created","response":{"id":"resp_1","model":"offer-model","status":"in_progress"}}`) +
		stagedFrame("response.output_text.delta", stagedDeltaPayload))); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if _, err := writer.Write([]byte(stagedFrame("response.failed", stagedFailedPayload))); err != nil {
		t.Fatalf("Write failure: %v", err)
	}
	outcome := writer.Finish()
	if !outcome.Committed || !outcome.Rendered || outcome.Failure == nil {
		t.Fatalf("outcome = %+v, want a committed, rendered failure", outcome)
	}
	body := recorder.Body.String()
	if got := countOccurrences(body, "event: response.failed"); got != 1 {
		t.Fatalf("client received %d failure terminals, want exactly 1 (body=%s)", got, body)
	}
	if !strings.Contains(body, "upstream exploded") {
		t.Fatalf("the upstream's own failure was replaced instead of forwarded (body=%s)", body)
	}
}

// TestStagedWriterFreezesTheDeliveredUsage proves the billing evidence is the LAST
// report before the terminal, frozen at the terminal — never a report from a frame
// the gate dropped or that arrived afterwards.
func TestStagedWriterFreezesTheDeliveredUsage(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	var got stagedDeliveredUsage
	writer.DeferCompletion(func(delivered stagedDeliveredUsage) { got = delivered })

	// An in-progress frame carries a preliminary usage report.
	if _, err := writer.Write([]byte(stagedFrame("response.in_progress",
		`{"type":"response.in_progress","response":{"id":"resp_1","status":"in_progress","usage":{"input_tokens":99,"output_tokens":99}}}`))); err != nil {
		t.Fatalf("Write in_progress: %v", err)
	}
	if _, err := writer.Write([]byte(stagedFrame("response.output_text.delta", stagedDeltaPayload))); err != nil {
		t.Fatalf("Write delta: %v", err)
	}
	// The terminal's report is the one that describes the delivered answer.
	terminal := stagedFrame("response.completed", stagedUsageTerminal("resp_1", "offer-model", 5, 2))
	trailer := "data: " + strings.Repeat("x", postCommitFrameLimit) + "\n\n"
	if _, err := writer.Write([]byte(terminal + trailer)); err != nil {
		t.Fatalf("Write terminal: %v", err)
	}
	// A suppressed frame's usage must never reach the freeze.
	if _, err := writer.Write([]byte(stagedFrame("response.completed", stagedUsageTerminal("resp_1", "offer-model", 1000, 1000)))); err != nil {
		t.Fatalf("Write duplicate terminal: %v", err)
	}
	if outcome := writer.Finish(); !outcome.Committed || outcome.Failure != nil {
		t.Fatalf("outcome = %+v, want a committed success", outcome)
	}
	if !got.Delivered || !got.Present {
		t.Fatalf("delivered usage = %+v, want a delivered, measured report", got)
	}
	if got.Usage.InputTokens != 5 || got.Usage.OutputTokens != 2 {
		t.Fatalf("frozen usage = %+v, want the delivered terminal's 5/2", got.Usage)
	}
}

// TestStagedWriterKeepsNoStreamedBodyForBilling proves the writer's billing
// evidence is BOUNDED: a multi-megabyte stream leaves nothing behind but the
// frozen usage object.
func TestStagedWriterKeepsNoStreamedBodyForBilling(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	var got stagedDeliveredUsage
	writer.DeferCompletion(func(delivered stagedDeliveredUsage) { got = delivered })

	chunk := strings.Repeat("x", 1024)
	for i := 0; i < 2048; i++ {
		frame := stagedFrame("response.output_text.delta",
			`{"type":"response.output_text.delta","delta":"`+chunk+`"}`)
		if _, err := writer.Write([]byte(frame)); err != nil {
			t.Fatalf("Write delta %d: %v", i, err)
		}
	}
	if _, err := writer.Write([]byte(stagedFrame("response.completed", stagedUsageTerminal("resp_1", "offer-model", 4, 6)))); err != nil {
		t.Fatalf("Write terminal: %v", err)
	}
	if outcome := writer.Finish(); !outcome.Committed || outcome.Failure != nil {
		t.Fatalf("outcome = %+v, want a committed success", outcome)
	}
	if recorder.Body.Len() < 2<<20 {
		t.Fatalf("the test stream was not large enough to prove anything (%d bytes)", recorder.Body.Len())
	}
	if got.Usage.InputTokens != 4 || got.Usage.OutputTokens != 6 {
		t.Fatalf("frozen usage = %+v, want 4/6", got.Usage)
	}
	if retained := writer.retainedBodyBytes(); retained != 0 {
		t.Fatalf("the writer retained %d bytes of the streamed body for billing", retained)
	}
}

// interruptingRawUpstream serves a managed raw Responses stream and then CUTS the
// connection inside the chunked framing, so the bridge's body read fails.
//
//   - frames == ""  → the stream dies mid-answer (content, no terminal);
//   - frames != ""  → the stream delivers those frames (a full answer including
//     its validated terminal) and THEN the read fails, which is the trailing
//     error that used to erase the delivered turn from accounting.
type interruptingRawUpstream struct {
	frames string
}

// ServeHTTP implements http.Handler.
func (u *interruptingRawUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking unsupported", http.StatusInternalServerError)
		return
	}
	conn, buffered, err := hijacker.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	fmt.Fprint(buffered, "HTTP/1.1 200 OK\r\n")
	fmt.Fprint(buffered, "Content-Type: text/event-stream\r\n")
	fmt.Fprint(buffered, "Transfer-Encoding: chunked\r\n\r\n")
	frames := u.frames
	if frames == "" {
		frames = stagedFrame("response.output_text.delta", stagedDeltaPayload)
	}
	fmt.Fprintf(buffered, "%x\r\n%s\r\n", len(frames), frames)
	_ = buffered.Flush()
	// The connection closes WITHOUT the terminating zero-length chunk: the
	// reader sees a truncated body.
}

// TestManagedRawCompletionSurvivesATrailingReadError proves a managed raw
// passthrough whose upstream body dies mid-stream still produces a completion
// record — as an ERROR, with nothing billed. The registration used to happen after
// io.Copy, so a trailing read error made the turn vanish from accounting.
func TestManagedRawCompletionSurvivesATrailingReadError(t *testing.T) {
	// A COMPLETE answer (content and its validated terminal), whose body then
	// breaks. The consumer received the whole turn, so the completion must price
	// it — a generic "copy upstream response" error with nothing billed is the
	// pre-fix outcome this asserts against.
	complete := stagedFrame("response.created",
		`{"type":"response.created","response":{"id":"resp_1","model":"m-raw","status":"in_progress"}}`) +
		stagedFrame("response.output_text.delta", stagedDeltaPayload) +
		stagedFrame("response.completed", stagedUsageTerminal("resp_1", "m-raw", 3, 2))
	upstream := &interruptingRawUpstream{frames: complete}
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{{
			Key:      "raw",
			Protocol: config.ProtocolOpenAIResponse,
			Models:   []string{"m-raw"},
			Handler:  upstream.ServeHTTP,
		}},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "raw", Model: "m-raw"}}),
	})
	capture, registry := captureCompletion()
	env.srv.pluginRegistry = registry

	recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", true, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want the committed 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	if !capture.called {
		t.Fatal("a turn whose upstream body died mid-stream recorded NO completion")
	}
	if capture.result.Status != "success" {
		t.Fatalf("completion status = %q, want success: the consumer received a validated terminal before the body broke",
			capture.result.Status)
	}
	if capture.result.InputTokens != 3 || capture.result.OutputTokens != 2 {
		t.Fatalf("billed %d/%d, want the delivered terminal's 3/2: a trailing read error lost the delivered usage",
			capture.result.InputTokens, capture.result.OutputTokens)
	}
	// The delivered terminal is the consumer's verdict: no failure terminal may
	// contradict it.
	if strings.Contains(recorder.Body.String(), "event: response.failed") {
		t.Fatalf("a delivered turn gained a failure terminal (body=%s)", recorder.Body.String())
	}
}

// TestManagedRawCompletionRecordsAMidStreamDeath proves the other half: a body
// that dies BEFORE its terminal is an ERROR completion with nothing billed, and
// the consumer is told with one native failure terminal.
func TestManagedRawCompletionRecordsAMidStreamDeath(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{{
			Key:      "raw",
			Protocol: config.ProtocolOpenAIResponse,
			Models:   []string{"m-raw"},
			Handler:  (&interruptingRawUpstream{}).ServeHTTP,
		}},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "raw", Model: "m-raw"}}),
	})
	capture, registry := captureCompletion()
	env.srv.pluginRegistry = registry

	recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", true, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want the committed 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	if !capture.called {
		t.Fatal("a turn whose upstream body died mid-stream recorded NO completion")
	}
	if capture.result.Status != "error" {
		t.Fatalf("completion status = %q, want error (the consumer received no terminal)", capture.result.Status)
	}
	if capture.result.InputTokens != 0 || capture.result.OutputTokens != 0 || capture.result.Cost != 0 {
		t.Fatalf("an undelivered turn was billed: %+v", capture.result)
	}
	if !strings.Contains(recorder.Body.String(), "event: response.failed") {
		t.Fatalf("the consumer received no failure terminal (body=%s)", recorder.Body.String())
	}
}

// TestManagedRawCompletionBillsOnlyTheDeliveredTerminal proves the positive half:
// a managed raw passthrough bills the usage its DELIVERED terminal carried.
func TestManagedRawCompletionBillsOnlyTheDeliveredTerminal(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{{
			Key:      "raw",
			Protocol: config.ProtocolOpenAIResponse,
			Models:   []string{"m-raw"},
			Handler: func(w http.ResponseWriter, r *http.Request) {
				if !strings.Contains(readBodyForStreamProbe(r), `"stream":true`) {
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, responsesNonStreamBody("m-raw", "ok"))
					return
				}
				writeRawSSE(w, responsesStreamFrames("m-raw", "ok"))
			},
		}},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "raw", Model: "m-raw"}}),
	})
	capture, registry := captureCompletion()
	env.srv.pluginRegistry = registry

	recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", true, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d (body=%s)", recorder.Code, recorder.Body.String())
	}
	if !capture.called {
		t.Fatal("no completion was recorded")
	}
	if capture.result.Status != "success" {
		t.Fatalf("completion status = %q, want success", capture.result.Status)
	}
	if capture.result.InputTokens != 3 || capture.result.OutputTokens != 2 {
		t.Fatalf("billed %d/%d, want the delivered terminal's 3/2",
			capture.result.InputTokens, capture.result.OutputTokens)
	}
	// Wait for the HTTP handler to finish its bookkeeping.
	time.Sleep(10 * time.Millisecond)
}

// ============================================================================
// P2: the billed usage is frozen at the terminal the consumer received
// ============================================================================

// TestCoreStreamUsageFreezesAtTheTerminal proves a LATE usage report cannot alter
// what a delivered turn is billed for. An Anthropic upstream reports the prompt
// count on message_start and the output count on message_delta; an adapter that
// keeps emitting frames after the terminal (a duplicated delta, a late
// in_progress) used to be able to rewrite the merged report after the consumer's
// answer was already complete.
func TestCoreStreamUsageFreezesAtTheTerminal(t *testing.T) {
	outcome := &coreUpstreamOutcome{}
	events := make(chan format.CoreStreamEvent, 8)
	events <- format.CoreStreamEvent{Type: format.CoreEventInProgress,
		Usage: &format.CoreUsage{InputTokens: 11, CachedInputTokens: 0, Reported: true, Source: format.UsageProvenanceUpstream}}
	events <- format.CoreStreamEvent{Type: format.CoreEventCompleted, Status: "completed",
		Usage: &format.CoreUsage{OutputTokens: 2, Reported: true, Source: format.UsageProvenanceUpstream}}
	// Everything below arrives AFTER the terminal and must not be billed.
	events <- format.CoreStreamEvent{Type: format.CoreEventInProgress,
		Usage: &format.CoreUsage{InputTokens: 9999, OutputTokens: 9999, Reported: true, Source: format.UsageProvenanceUpstream}}
	events <- format.CoreStreamEvent{Type: format.CoreEventCompleted, Status: "completed",
		Usage: &format.CoreUsage{InputTokens: 9999, OutputTokens: 9999, Reported: true, Source: format.UsageProvenanceUpstream}}
	close(events)

	tee := teeCoreUsage(context.Background(), events, outcome)
	for range tee {
	}

	usage, reported := outcome.StreamUsage()
	if !reported {
		t.Fatal("no usage was recorded for a measured turn")
	}
	if usage.InputTokens != 11 || usage.OutputTokens != 2 {
		t.Fatalf("billed usage = %d/%d, want the delivered terminal's 11/2 (a late report changed it)",
			usage.InputTokens, usage.OutputTokens)
	}
}
