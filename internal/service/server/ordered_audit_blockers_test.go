// Package server tests for managed ordered routing.
//
// This file closes the INTEGRATION AUDIT of ef82379. Every test here proves a rule
// the audit found violated, at the layer where the violation happened:
//
//   - a deferred health settlement keeps its half-open probe lease alive (owner and
//     generation fenced) for as long as the stream is active, so a lease that
//     outlives the TTL is not stolen by a competing request;
//   - a Chat upstream body that ends without a finish_reason FAILS instead of
//     synthesizing a completion, and a rejected [DONE] write can never be recorded
//     as a delivered turn;
//   - the staged Responses classifier is protocol-specific (a Chat or Anthropic
//     terminal is rejected), an invalid terminal after the commit SEALS the stream
//     as a failure that a later valid terminal cannot undo, and the failure
//     terminal is the typed Responses event with the opened identity and sequence;
//   - Anthropic start/delta usage is merged for accounting, and a message_delta
//     with no usage keeps its stop reason;
//   - a managed raw Responses passthrough bills only a validated terminal the
//     consumer actually received, parsed from the frames that were forwarded.

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"providerbridge/internal/config"
	"providerbridge/internal/service/stats"
)

// ============================================================================
// P1: the half-open lease must survive the TTL while the stream is active
// ============================================================================

// TestHealthSettlementRenewsTheHalfOpenLeaseBeyondTheTTL proves a deferred
// settlement keeps its probe lease alive instead of letting it expire under a
// stream that is still running. Without renewal a competing request could take the
// lease after halfOpenLeaseTTL and the evidence about the scope would come from an
// attempt that no longer owns it.
func TestHealthSettlementRenewsTheHalfOpenLeaseBeyondTheTTL(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	rt := &orderedRuntime{health: newOrderedHealth(nil), now: func() time.Time { return now }}
	// A long renewal interval keeps the background ticker out of this test: the
	// renewal under test is the one a live stream performs.
	rt.leaseRenewInterval = time.Hour
	rt.health.now = func() time.Time { return now }
	scope := healthScope{Kind: scopeOffer, Key: "offer:p/m@g", Generation: "g"}
	rt.health.reportTransient(scope, 0, "upstream 503")

	// Move past the cooldown so the scope becomes half-open, and take the probe.
	now = now.Add(transportCooldownCeiling + time.Minute)
	if decision := rt.health.admit(scope, "probe-owner"); !decision.Allowed || !decision.HalfOpen {
		t.Fatalf("expired scope admitted %+v, want a single half-open probe", decision)
	}

	// The stream outlives the TTL: without renewal the lease is expired here.
	now = now.Add(halfOpenLeaseTTL + time.Second)
	if rt.health.renew(scope, "someone-else") {
		t.Fatal("a foreign owner renewed another request's probe lease")
	}
	if rt.health.renew(healthScope{Kind: scopeOffer, Key: "offer:p/m@other", Generation: "other"}, "probe-owner") {
		t.Fatal("a retired credential generation renewed a lease it does not own")
	}

	settlement := newHealthSettlement(rt, []healthScope{scope}, "probe-owner", attemptMember{})
	defer settlement.Abandon()
	settlement.renewProbes()

	// A competing request must still be refused: the owner is alive and renewing.
	if decision := rt.health.admit(scope, "competing-request"); decision.Allowed {
		t.Fatalf("a competing request took a lease its owner was still renewing: %+v", decision)
	}

	// Once the settlement releases the lease, the scope admits the competitor
	// again — renewal must not make a probe permanent.
	settlement.Abandon()
	if decision := rt.health.admit(scope, "competing-request"); !decision.Allowed || !decision.HalfOpen {
		t.Fatalf("a settled attempt kept the scope blocked: %+v", decision)
	}
}

// TestHealthLeaseRenewalIsGenerationAndOwnerFenced proves renewal cannot be used
// to keep (or take) a lease that belongs to another owner or generation: the token
// is the only proof of ownership, so a stale attempt must never extend a scope it
// no longer holds.
func TestHealthLeaseRenewalIsGenerationAndOwnerFenced(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	rt := &orderedRuntime{health: newOrderedHealth(nil)}
	rt.health.now = func() time.Time { return now }
	scope := healthScope{Kind: scopeOffer, Key: "offer:p/m@g1", Generation: "g1"}
	rt.health.reportTransient(scope, 0, "upstream 503")
	now = now.Add(transportCooldownCeiling + time.Minute)
	if decision := rt.health.admit(scope, "owner-a"); !decision.Allowed {
		t.Fatalf("the probe was not admitted: %+v", decision)
	}
	if rt.health.renew(scope, "owner-b") {
		t.Fatal("a non-owner renewed the probe lease")
	}
	// A rotated generation must not inherit (or renew) the old generation's lease.
	rotated := healthScope{Kind: scopeOffer, Key: "offer:p/m@g1", Generation: "g2"}
	if rt.health.renew(rotated, "owner-a") {
		t.Fatal("a rotated generation renewed the retired generation's lease")
	}
	if !rt.health.renew(scope, "owner-a") {
		t.Fatal("the current owner could not renew its own lease")
	}
}

// ============================================================================
// P1: a Chat upstream EOF without a finish_reason is a FAILED turn
// ============================================================================

// chatEofProbe serves a Chat Completions stream that reaches content and then ends
// without a finish_reason and without the [DONE] marker: a truncated generation.
type chatEofProbe struct {
	model string
	// crlf writes CRLF-framed events instead of LF ones.
	crlf bool
}

// ServeHTTP implements http.Handler.
func (p chatEofProbe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	frames := []string{
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"` + p.model + `","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"` + p.model + `","choices":[{"index":0,"delta":{"content":"partial answer"},"finish_reason":null}]}`,
	}
	for _, frame := range frames {
		separator := "\n\n"
		if p.crlf {
			separator = "\r\n\r\n"
		}
		if _, err := io.WriteString(w, frame+separator); err != nil {
			return
		}
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	}
	// The body ends here: no finish_reason chunk, no [DONE].
}

// TestOrderedChatChatTruncationFailsAtTheConsumer proves a CHAT upstream that ends
// without a finish_reason is a failed turn on the consumer's wire: the adapter used
// to synthesize a completion at EOF, so a cut-off answer reached a Chat consumer as
// a finished one (with a [DONE] marker and a clean success completion).
func TestOrderedChatChatTruncationFailsAtTheConsumer(t *testing.T) {
	probe := chatEofProbe{model: "m-chat"}
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{{
			Key:      "chat",
			Protocol: config.ProtocolOpenAIChat,
			Models:   []string{"m-chat"},
			Handler:  probe.ServeHTTP,
		}},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "chat", Model: "m-chat"}}),
	})
	env.srv.stats = stats.NewSessionStats()
	capture, registry := captureCompletion()
	env.srv.pluginRegistry = registry

	recorder := env.doChat(context.Background(), `{"model":"coding","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want the committed 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	if strings.Contains(body, "finish_reason\":\"stop") || strings.Contains(body, "\"finish_reason\":\"") {
		t.Fatalf("a truncated Chat upstream produced a finish_reason: %s", body)
	}
	if strings.Contains(body, "data: [DONE]") {
		t.Fatalf("a truncated Chat turn still wrote the [DONE] success marker: %s", body)
	}
	if !strings.Contains(body, `"error"`) {
		t.Fatalf("a truncated Chat turn did not deliver the error envelope: %s", body)
	}
	if !capture.called || capture.result.Status != "error" {
		t.Fatalf("completion = %+v, want a recorded error", capture.result)
	}
	if summary := env.srv.stats.Summary(); summary.Requests != 0 {
		t.Fatalf("a truncated Chat turn was billed as %d successful request(s)", summary.Requests)
	}
	if entries := env.healthEntriesWithPrefix("offer:chat/m-chat@"); len(entries) == 0 || entries[0].FailureCount == 0 {
		t.Fatalf("the truncated offer did not cool: %+v", entries)
	}
}

// doneFailingWriter accepts every write except the Chat [DONE] marker, whose
// failure proves the end of the stream never reached the consumer.
type doneFailingWriter struct {
	*httptest.ResponseRecorder
}

// Write rejects the terminal marker only.
func (w *doneFailingWriter) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("data: [DONE]")) {
		return 0, fmt.Errorf("connection reset by peer")
	}
	return w.ResponseRecorder.Write(p)
}

// TestChatDoneWriteFailureIsNotASuccess proves a rejected [DONE] write cannot be
// reported as a delivered turn. The marker is part of the delivered stream, so a
// turn whose marker could not be written is a downstream disconnect: it is an error
// completion, it is not billed, and it does not penalize the offer.
func TestChatDoneWriteFailureIsNotASuccess(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{{
			Key:      "chat",
			Protocol: config.ProtocolOpenAIChat,
			Models:   []string{"m-chat"},
		}},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "chat", Model: "m-chat"}}),
	})
	env.srv.stats = stats.NewSessionStats()
	capture, registry := captureCompletion()
	env.srv.pluginRegistry = registry

	req := newJSONRequest(t, "/v1/chat/completions",
		`{"model":"coding","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	writer := &doneFailingWriter{ResponseRecorder: httptest.NewRecorder()}
	env.srv.ServeHTTP(writer, req)

	body := writer.Body.String()
	if strings.Contains(body, "data: [DONE]") {
		t.Fatalf("the [DONE] marker was written despite the failed write: %s", body)
	}
	if !capture.called {
		t.Fatal("no completion was recorded")
	}
	if capture.result.Status != "error" {
		t.Fatalf("completion status = %q, want error when the terminal marker never reached the consumer", capture.result.Status)
	}
	if summary := env.srv.stats.Summary(); summary.Requests != 0 {
		t.Fatalf("a turn whose [DONE] write failed was billed as %d successful request(s)", summary.Requests)
	}
	if entries := env.healthEntriesWithPrefix("offer:chat/m-chat@"); len(entries) != 0 {
		t.Fatalf("a downstream disconnect penalized the offer: %+v", entries)
	}
}

// ============================================================================
// P1: the staged Responses classifier is protocol-specific
// ============================================================================

// foreignTerminalFrames are terminals that belong to OTHER wire protocols. None of
// them may terminate (or commit) a managed Responses stream.
var foreignTerminalFrames = []struct {
	name  string
	frame string
	// forbidden is a fragment that must never reach a Responses consumer as a
	// forwarded frame.
	forbidden string
}{
	{name: "anthropic message_delta", frame: "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n", forbidden: "event: message_delta"},
	{name: "anthropic message_stop", frame: "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", forbidden: "event: message_stop"},
	{name: "chat finish chunk", frame: "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n", forbidden: "finish_reason"},
	{name: "chat usage-only chunk", frame: "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\n", forbidden: "completion_tokens"},
	{name: "chat done marker", frame: "data: [DONE]\n\n", forbidden: "data: [DONE]"},
}

// TestStagedWriterRejectsForeignProtocolTerminals proves a terminal from another
// wire protocol never settles a Responses attempt: before the commit it aborts so a
// sibling may serve, and after the commit it seals the stream as a failure.
func TestStagedWriterRejectsForeignProtocolTerminals(t *testing.T) {
	for _, tc := range foreignTerminalFrames {
		tc := tc
		t.Run(tc.name+"/before-commit", func(t *testing.T) {
			recorder := httptest.NewRecorder()
			writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
			if _, err := writer.Write([]byte(
				stagedFrame("response.created", `{"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}`))); err != nil {
				t.Fatalf("Write lifecycle: %v", err)
			}
			if _, err := writer.Write([]byte(tc.frame)); err == nil {
				t.Fatalf("a foreign terminal (%s) settled a Responses attempt", tc.name)
			}
			outcome := writer.Finish()
			if outcome.Committed {
				t.Fatalf("outcome = %+v, want an uncommitted attempt so a sibling may serve", outcome)
			}
			if outcome.Failure == nil || outcome.Failure.Kind != failureTransient {
				t.Fatalf("failure = %+v, want a transient failure", outcome.Failure)
			}
			if recorder.Body.Len() != 0 {
				t.Fatalf("body = %q, want nothing written before the commit", recorder.Body.String())
			}
		})
		t.Run(tc.name+"/after-commit", func(t *testing.T) {
			recorder := httptest.NewRecorder()
			writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
			if _, err := writer.Write([]byte(stagedFrame("response.output_text.delta", stagedDeltaPayload))); err != nil {
				t.Fatalf("Write delta: %v", err)
			}
			if _, err := writer.Write([]byte(tc.frame)); err != nil {
				t.Fatalf("Write foreign terminal: %v", err)
			}
			outcome := writer.Finish()
			if !outcome.Committed || !outcome.Rendered || outcome.Failure == nil {
				t.Fatalf("outcome = %+v, want a committed, rendered failure", outcome)
			}
			body := recorder.Body.String()
			if strings.Contains(body, tc.forbidden) {
				t.Fatalf("the foreign terminal (%s) reached a Responses consumer (body=%s)", tc.name, body)
			}
			if got := countOccurrences(body, "event: response.failed"); got != 1 {
				t.Fatalf("client received %d failure terminals, want exactly 1 (body=%s)", got, body)
			}
		})
	}
}

// TestStagedWriterSealedFailureCannotRecoverToSuccess proves an invalid terminal
// received AFTER the commit seals the stream as a failure: a later valid
// response.completed must neither be forwarded nor turn the verdict back into a
// success.
func TestStagedWriterSealedFailureCannotRecoverToSuccess(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	if _, err := writer.Write([]byte(stagedFrame("response.output_text.delta", stagedDeltaPayload))); err != nil {
		t.Fatalf("Write delta: %v", err)
	}
	// A Chat finish chunk on a Responses wire: a foreign terminal, which seals the
	// stream as a failure.
	if _, err := writer.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")); err != nil {
		t.Fatalf("Write foreign terminal: %v", err)
	}
	// A LATE, perfectly valid terminal must not undo the seal.
	if _, err := writer.Write([]byte(stagedFrame("response.completed", stagedCompletedPayload))); err != nil {
		t.Fatalf("Write late terminal: %v", err)
	}
	outcome := writer.Finish()
	if !outcome.Committed || outcome.Failure == nil || !outcome.Rendered {
		t.Fatalf("outcome = %+v, want a committed, rendered failure", outcome)
	}
	body := recorder.Body.String()
	if strings.Contains(body, "event: response.completed") {
		t.Fatalf("a sealed stream recovered to a success terminal (body=%s)", body)
	}
	if got := countOccurrences(body, "event: response.failed"); got != 1 {
		t.Fatalf("client received %d failure terminals, want exactly 1 (body=%s)", got, body)
	}
}

// typedFailureEvent is the wire shape the bridge's own failure terminal must carry.
type typedFailureEvent struct {
	Type           string `json:"type"`
	SequenceNumber *int64 `json:"sequence_number"`
	Response       *struct {
		ID     string          `json:"id"`
		Object string          `json:"object"`
		Status string          `json:"status"`
		Model  string          `json:"model"`
		Output json.RawMessage `json:"output"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	} `json:"response"`
}

// TestStagedWriterFailureTerminalIsTyped proves the native failure terminal is the
// TYPED Responses event: the sequence number continues the stream, and the Response
// object carries the id and model the stream OPENED with, the "response" object
// type and an EMPTY output array. A client parses the event, so an untyped frame is
// an undecodable terminal that loses the identity of the response it ends.
func TestStagedWriterFailureTerminalIsTyped(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	opened := stagedFrame("response.created",
		`{"type":"response.created","sequence_number":1,"response":{"id":"resp_1","object":"response","status":"in_progress","model":"offer-model"}}`) +
		stagedFrame("response.output_text.delta",
			`{"type":"response.output_text.delta","sequence_number":2,"delta":"hello"}`)
	if _, err := writer.Write([]byte(opened)); err != nil {
		t.Fatalf("Write opening frames: %v", err)
	}
	outcome := writer.Finish()
	if !outcome.Committed || outcome.Failure == nil || !outcome.Rendered {
		t.Fatalf("outcome = %+v, want a committed, rendered failure", outcome)
	}

	frame := lastSSEFrameWithEvent(recorder.Body.String(), "response.failed")
	if frame == "" {
		t.Fatalf("the stream carried no response.failed frame (body=%s)", recorder.Body.String())
	}
	var event typedFailureEvent
	if err := json.Unmarshal([]byte(frame), &event); err != nil {
		t.Fatalf("the failure terminal is not decodable JSON: %v (%s)", err, frame)
	}
	if event.Type != "response.failed" {
		t.Fatalf("event type = %q, want response.failed", event.Type)
	}
	if event.SequenceNumber == nil {
		t.Fatal("the failure terminal carried no sequence_number")
	}
	if *event.SequenceNumber <= 2 {
		t.Fatalf("sequence_number = %d, want one past the last event the stream carried (2)", *event.SequenceNumber)
	}
	if event.Response == nil {
		t.Fatal("the failure terminal carried no response object")
	}
	if event.Response.ID != "resp_1" {
		t.Fatalf("failure response id = %q, want the opened %q", event.Response.ID, "resp_1")
	}
	if event.Response.Object != "response" {
		t.Fatalf("failure response object = %q, want response", event.Response.Object)
	}
	if event.Response.Status != "failed" {
		t.Fatalf("failure response status = %q, want failed", event.Response.Status)
	}
	if event.Response.Model != "offer-model" {
		t.Fatalf("failure response model = %q, want the opened model", event.Response.Model)
	}
	if output := strings.TrimSpace(string(event.Response.Output)); output != "[]" {
		t.Fatalf("failure response output = %s, want an EMPTY array", output)
	}
	if event.Response.Error == nil || event.Response.Error.Message == "" {
		t.Fatalf("failure response carried no error: %+v", event.Response)
	}
}

// lastSSEFrameWithEvent returns the data payload of the last frame carried by the
// named event, or "" when the body has none.
func lastSSEFrameWithEvent(body, event string) string {
	payload := ""
	for _, frame := range strings.Split(body, "\n\n") {
		if !strings.Contains(frame, "event: "+event) {
			continue
		}
		for _, line := range strings.Split(frame, "\n") {
			if strings.HasPrefix(line, "data:") {
				payload = strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			}
		}
	}
	return payload
}

// ============================================================================
// P2: Anthropic start/delta usage is merged for accounting
// ============================================================================

// TestOrderedMessagesAccountingMergesStartAndDeltaUsage proves the measured prompt
// count from message_start is kept in accounting. The Anthropic message_delta
// reports OUTPUT tokens only, so keeping just the last report billed a measured
// prompt as zero input tokens.
func TestOrderedMessagesAccountingMergesStartAndDeltaUsage(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{{Key: "anth", Protocol: config.ProtocolAnthropic, Models: []string{"m-anth"}}},
		Routes:    orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "anth", Model: "m-anth"}}),
	})
	env.srv.stats = stats.NewSessionStats()
	capture, registry := captureCompletion()
	env.srv.pluginRegistry = registry

	// The default Anthropic fixture reports input_tokens:3 on message_start and only
	// output_tokens:2 on message_delta.
	recorder := env.doMessages(context.Background(),
		`{"model":"coding","max_tokens":8,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	if !capture.called {
		t.Fatal("no completion was recorded")
	}
	if capture.result.Status != "success" {
		t.Fatalf("completion status = %q, want success", capture.result.Status)
	}
	if capture.result.InputTokens != 3 {
		t.Fatalf("accounted input tokens = %d, want the measured message_start count 3", capture.result.InputTokens)
	}
	if capture.result.OutputTokens != 2 {
		t.Fatalf("accounted output tokens = %d, want the measured delta count 2", capture.result.OutputTokens)
	}
	if summary := env.srv.stats.Summary(); summary.InputTokens != 3 || summary.OutputTokens != 2 {
		t.Fatalf("recorded usage = %d/%d, want the merged 3/2", summary.InputTokens, summary.OutputTokens)
	}
}

// TestOrderedMessagesNullUsageStillDeliversTheStopReason proves a message_delta that
// carries `"usage": null` still delivers its stop reason, so the turn is a delivered
// success instead of a stream that ended without a terminal.
func TestOrderedMessagesNullUsageStillDeliversTheStopReason(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{{
			Key:      "anth",
			Protocol: config.ProtocolAnthropic,
			Models:   []string{"m-anth"},
			Handler: func(w http.ResponseWriter, r *http.Request) {
				writeRawSSE(w, strings.Join([]string{
					"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"m-anth\",\"content\":[],\"stop_reason\":null,\"usage\":{\"input_tokens\":4,\"output_tokens\":0}}}\n\n",
					"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n",
					"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n",
					"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n",
					// No usage at all, and an explicit null in another case below.
					"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\",\"stop_sequence\":null},\"usage\":null}\n\n",
					"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
				}, ""))
			},
		}},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "anth", Model: "m-anth"}}),
	})
	capture, registry := captureCompletion()
	env.srv.pluginRegistry = registry

	recorder := env.doMessages(context.Background(),
		`{"model":"coding","max_tokens":8,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	if !strings.Contains(body, `"stop_reason":"end_turn"`) {
		t.Fatalf("the usage-less message_delta delivered no stop reason (body=%s)", body)
	}
	if !strings.Contains(body, "message_stop") {
		t.Fatalf("the stream never reached message_stop (body=%s)", body)
	}
	if strings.Contains(body, `"type":"error"`) {
		t.Fatalf("a completed turn was closed as an error (body=%s)", body)
	}
	if !capture.called || capture.result.Status != "success" {
		t.Fatalf("completion = %+v, want a recorded success", capture.result)
	}
}

// ============================================================================
// P2: a managed raw Responses passthrough bills only a DELIVERED terminal
// ============================================================================

// rawBillingProbe serves a Responses stream whose terminal can be suppressed or
// CRLF-framed, so the test can prove what the passthrough bills.
type rawBillingProbe struct {
	// terminal controls whether the stream carries a success terminal at all.
	terminal bool
	// crlf frames the events with CRLF line endings.
	crlf bool
	// prematureUsage puts a usage object on an EARLY frame, so a naive parser finds
	// usage in a stream that never delivered a terminal.
	prematureUsage bool
}

// ServeHTTP implements http.Handler.
func (p rawBillingProbe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	frame := func(event, payload string) string {
		if p.crlf {
			return "event: " + event + "\r\ndata: " + payload + "\r\n\r\n"
		}
		return "event: " + event + "\ndata: " + payload + "\n\n"
	}
	frames := []string{
		frame("response.created", `{"type":"response.created","sequence_number":1,"response":{"id":"resp_1","object":"response","status":"in_progress","model":"m-raw"}}`),
	}
	if p.prematureUsage {
		frames = append(frames, frame("response.in_progress",
			`{"type":"response.in_progress","sequence_number":2,"response":{"id":"resp_1","object":"response","status":"in_progress","model":"m-raw","usage":{"input_tokens":7,"output_tokens":1,"total_tokens":8}}}`))
	}
	frames = append(frames, frame("response.output_text.delta",
		`{"type":"response.output_text.delta","sequence_number":3,"item_id":"msg_1","output_index":0,"content_index":0,"delta":"ok"}`))
	if p.terminal {
		frames = append(frames, frame("response.completed",
			`{"type":"response.completed","sequence_number":4,"response":{"id":"resp_1","object":"response","status":"completed","model":"m-raw","output":[{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":5,"output_tokens":2,"total_tokens":7}}}`))
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	for _, f := range frames {
		if _, err := io.WriteString(w, f); err != nil {
			return
		}
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
	}
}

// rawBillingEnv builds a managed wrapper over one raw Responses member.
func rawBillingEnv(t *testing.T, probe rawBillingProbe) (*orderedEnv, *completionRecorder) {
	t.Helper()
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{{
			Key:      "raw",
			Protocol: config.ProtocolOpenAIResponse,
			Models:   []string{"m-raw"},
			Handler:  probe.ServeHTTP,
		}},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "raw", Model: "m-raw"}}),
	})
	env.srv.stats = stats.NewSessionStats()
	capture, registry := captureCompletion()
	env.srv.pluginRegistry = registry
	return env, capture
}

// TestOrderedRawResponsesBillsOnlyADeliveredTerminal proves the managed raw
// passthrough bills the usage of the frames it DELIVERED: a delivered success
// terminal bills (CRLF-framed too), and a stream that never delivered one bills
// nothing even when an earlier frame carried a usage object the gate suppressed.
func TestOrderedRawResponsesBillsOnlyADeliveredTerminal(t *testing.T) {
	t.Run("crlf-terminated-success-bills", func(t *testing.T) {
		env, capture := rawBillingEnv(t, rawBillingProbe{terminal: true, crlf: true})
		recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", true, map[string]any{"store": false}))
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
		}
		if got := countOccurrences(recorder.Body.String(), "event: response.completed"); got != 1 {
			t.Fatalf("client received %d success terminals, want 1 (body=%s)", got, recorder.Body.String())
		}
		if !capture.called || capture.result.Status != "success" {
			t.Fatalf("completion = %+v, want a success", capture.result)
		}
		if capture.result.InputTokens != 5 || capture.result.OutputTokens != 2 {
			t.Fatalf("accounted usage = %d/%d, want the delivered terminal's 5/2",
				capture.result.InputTokens, capture.result.OutputTokens)
		}
		if summary := env.srv.stats.Summary(); summary.Requests != 1 || summary.InputTokens != 5 {
			t.Fatalf("recorded usage = %+v, want one billed request with 5 input tokens", summary)
		}
	})

	t.Run("truncated-stream-with-early-usage-bills-nothing", func(t *testing.T) {
		env, capture := rawBillingEnv(t, rawBillingProbe{terminal: false, prematureUsage: true})
		recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", true, map[string]any{"store": false}))
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want the committed 200 (body=%s)", recorder.Code, recorder.Body.String())
		}
		body := recorder.Body.String()
		if got := countOccurrences(body, "event: response.failed"); got != 1 {
			t.Fatalf("client received %d failure terminals, want exactly 1 (body=%s)", got, body)
		}
		if !capture.called || capture.result.Status != "error" {
			t.Fatalf("completion = %+v, want a recorded error", capture.result)
		}
		if capture.result.InputTokens != 0 || capture.result.OutputTokens != 0 {
			t.Fatalf("a stream that delivered no terminal was billed %d/%d tokens from a suppressed frame",
				capture.result.InputTokens, capture.result.OutputTokens)
		}
		if summary := env.srv.stats.Summary(); summary.Requests != 0 || summary.InputTokens != 0 {
			t.Fatalf("recorded usage = %+v, want nothing billed for an undelivered turn", summary)
		}
	})
}
