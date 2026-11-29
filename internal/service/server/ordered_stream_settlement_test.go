// Package server tests for managed ordered routing.
//
// This file closes the stream-settlement half of the integration audit on top of
// 23eb2d2:
//
//   - a managed Chat/Messages stream settles health and completion accounting at
//     the terminal the consumer ACTUALLY received, not at the commit, and the
//     half-open probe lease it took at admission is held until that settlement (or
//     a disconnect releases it);
//   - the staged Responses writer settles the FIRST terminal it forwards, rejects
//     a Chat [DONE] marker, requires a terminal to name the response the stream
//     opened with, and DISPATCHES a terminal that arrived without its blank line;
//   - the model-identity rewrite uses the same SSE reader as the terminal gate, so
//     `data:` without a space and a multi-line data payload keep the public alias.

package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"providerbridge/internal/config"
	"providerbridge/internal/protocol/openai"
	"providerbridge/internal/service/stats"
)

// ============================================================================
// Fixtures: streams that die after the commit
// ============================================================================

// truncatingProbe serves a truncated stream on its first call and a complete one
// afterwards, so one test can watch a failed turn and then a recovery.
type truncatingProbe struct {
	protocol string
	calls    int
	// block, when non-nil, parks the first request AFTER its content was written
	// and BEFORE any terminal: the attempt committed but has not settled.
	block chan struct{}
	// committed receives one value once the first content was handed to the
	// response writer.
	committed chan struct{}
}

// ServeHTTP implements http.Handler.
func (p *truncatingProbe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.calls++
	stream := strings.Contains(readBodyForStreamProbe(r), `"stream":true`)
	if !stream {
		http.Error(w, "the probe only serves streams", http.StatusBadRequest)
		return
	}
	first := p.calls == 1
	switch p.protocol {
	case config.ProtocolAnthropic:
		if first {
			w.Header().Set("Content-Type", "text/event-stream")
			writeRawSSE(w, anthropicPartialStream("m-anth"))
			p.signalCommitted()
			p.wait()
			return
		}
		writeRawSSE(w, anthropicStreamFrames("m-anth", "ok"))
	case config.ProtocolOpenAIChat:
		if first {
			w.Header().Set("Content-Type", "text/event-stream")
			writeRawSSE(w, chatPartialStream("m-chat"))
			p.signalCommitted()
			p.wait()
			return
		}
		writeRawSSE(w, chatStreamFrames("m-chat", "ok"))
	case config.ProtocolOpenAIResponse:
		if first {
			w.Header().Set("Content-Type", "text/event-stream")
			writeRawSSE(w, responsesPartialStream("m-raw"))
			p.signalCommitted()
			p.wait()
			return
		}
		writeRawSSE(w, responsesStreamFrames("m-raw", "ok"))
	default:
		http.Error(w, "unsupported protocol", http.StatusInternalServerError)
	}
}

// signalCommitted reports that the first content reached the writer.
func (p *truncatingProbe) signalCommitted() {
	if p.committed == nil {
		return
	}
	select {
	case p.committed <- struct{}{}:
	default:
	}
}

// wait parks the request between its commit and its terminal, when configured.
func (p *truncatingProbe) wait() {
	if p.block == nil {
		return
	}
	<-p.block
}

// anthropicPartialStream is a Messages stream that reaches content and then stops
// before message_delta/message_stop.
func anthropicPartialStream(model string) string {
	frames := []string{
		`event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"` + model + `","content":[],"stop_reason":null,"usage":{"input_tokens":3,"output_tokens":0}}}

`,
		`event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

`,
		`event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}

`,
	}
	return strings.Join(frames, "")
}

// chatPartialStream is a Chat stream that reaches content and then stops before
// any finish_reason chunk.
func chatPartialStream(model string) string {
	frames := []string{
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"` + model + `","choices":[{"index":0,"delta":{"role":"assistant"}}]}

`,
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"` + model + `","choices":[{"index":0,"delta":{"content":"partial"}}]}

`,
	}
	return strings.Join(frames, "")
}

// responsesPartialStream is a raw Responses stream that reaches content and then
// stops without a terminal.
func responsesPartialStream(model string) string {
	frames := []string{
		`event: response.created
data: {"type":"response.created","response":{"id":"resp_1","object":"response","status":"in_progress","model":"` + model + `"}}

`,
		`event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"partial"}

`,
	}
	return strings.Join(frames, "")
}

// ============================================================================
// Managed Chat/Messages: health and accounting settle at the terminal
// ============================================================================

// TestOrderedMessagesCommittedStreamSettlesHealthAtTheTerminal proves a managed
// Messages stream that commits and then dies WITHOUT message_stop is a failed
// turn: the offer cools, the completion is an error (never a success), and the
// consumer receives the protocol-native error instead of a silent truncation.
func TestOrderedMessagesCommittedStreamSettlesHealthAtTheTerminal(t *testing.T) {
	probe := &truncatingProbe{protocol: config.ProtocolAnthropic}
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{{
			Key:      "anth",
			Protocol: config.ProtocolAnthropic,
			Models:   []string{"m-anth"},
			Handler:  probe.ServeHTTP,
		}},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "anth", Model: "m-anth"}}),
	})
	env.srv.stats = stats.NewSessionStats()
	capture, registry := captureCompletion()
	env.srv.pluginRegistry = registry

	recorder := env.doMessages(context.Background(),
		`{"model":"coding","max_tokens":8,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want the committed 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	if strings.Contains(body, "message_stop") {
		t.Fatalf("a stream without a terminal claimed message_stop (body=%s)", body)
	}
	if !strings.Contains(body, `"type":"error"`) {
		t.Fatalf("a committed stream that died did not deliver the native error (body=%s)", body)
	}
	if entries := env.healthEntriesWithPrefix("offer:anth/m-anth@"); len(entries) == 0 || entries[0].FailureCount == 0 {
		t.Fatalf("a committed Messages stream that never reached its terminal did not cool the offer: %+v", entries)
	}
	if !capture.called {
		t.Fatal("the failed turn produced no completion record")
	}
	if capture.result.Status != "error" {
		t.Fatalf("completion status = %q, want error for a stream that never reached its terminal", capture.result.Status)
	}
	if summary := env.srv.stats.Summary(); summary.Requests != 0 {
		t.Fatalf("a failed stream was billed as %d successful request(s)", summary.Requests)
	}
}

// TestOrderedMessagesSuccessTerminalClearsTheCooldown proves the other half: a
// committed stream that DOES reach its terminal settles the attempt as a success,
// clearing the cooldown a previous failure recorded.
func TestOrderedMessagesSuccessTerminalClearsTheCooldown(t *testing.T) {
	probe := &truncatingProbe{protocol: config.ProtocolAnthropic}
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{{
			Key:      "anth",
			Protocol: config.ProtocolAnthropic,
			Models:   []string{"m-anth"},
			Handler:  probe.ServeHTTP,
		}},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "anth", Model: "m-anth"}}),
	})
	env.srv.stats = stats.NewSessionStats()
	capture, registry := captureCompletion()
	env.srv.pluginRegistry = registry

	first := env.doMessages(context.Background(),
		`{"model":"coding","max_tokens":8,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d, want 200 (body=%s)", first.Code, first.Body.String())
	}
	if entries := env.healthEntriesWithPrefix("offer:anth/m-anth@"); len(entries) == 0 {
		t.Fatal("the interrupted turn cooled nothing")
	}

	// Move the cooldown into the past so the next turn is admitted as the
	// half-open probe, then let it succeed.
	rt := env.srv.orderedRuntimeFor()
	rt.health.now = func() time.Time { return time.Now().Add(time.Hour) }
	capture.called = false
	second := env.doMessages(context.Background(),
		`{"model":"coding","max_tokens":8,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if second.Code != http.StatusOK {
		t.Fatalf("second status = %d, want 200 (body=%s)", second.Code, second.Body.String())
	}
	if !strings.Contains(second.Body.String(), "message_stop") {
		t.Fatalf("the successful turn produced no terminal (body=%s)", second.Body.String())
	}
	if entries := env.healthEntriesWithPrefix("offer:anth/m-anth@"); len(entries) != 0 {
		t.Fatalf("a successful turn left its cooldown behind: %+v", entries)
	}
	if !capture.called || capture.result.Status != "success" {
		t.Fatalf("completion = %+v, want a recorded success", capture.result)
	}
	if summary := env.srv.stats.Summary(); summary.Requests != 1 {
		t.Fatalf("accounting recorded %d request(s), want exactly 1 for the delivered turn", summary.Requests)
	}
}

// chatMemberEnv builds a Chat inbound served by an ANTHROPIC member. The Chat
// upstream adapter synthesizes a finish_reason when its SSE body ends, so a
// truncated CHAT upstream is indistinguishable from a complete one; the failure
// this test needs is a Core stream that ends without a terminal, which a truncated
// Anthropic upstream produces faithfully.
func chatMemberEnv(t *testing.T, probe *truncatingProbe) *orderedEnv {
	t.Helper()
	return newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{{
			Key:      "anth",
			Protocol: config.ProtocolAnthropic,
			Models:   []string{"m-anth"},
			Handler:  probe.ServeHTTP,
		}},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "anth", Model: "m-anth"}}),
	})
}

// TestOrderedChatCommittedStreamSettlesHealthAtTheTerminal is the Chat half: a
// stream that never delivers a finish_reason is a failed turn, and the [DONE]
// marker is not written after an error envelope.
func TestOrderedChatCommittedStreamSettlesHealthAtTheTerminal(t *testing.T) {
	probe := &truncatingProbe{protocol: config.ProtocolAnthropic}
	env := chatMemberEnv(t, probe)
	env.srv.stats = stats.NewSessionStats()
	capture, registry := captureCompletion()
	env.srv.pluginRegistry = registry

	recorder := env.doChat(context.Background(),
		`{"model":"coding","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want the committed 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	if !strings.Contains(body, `"error"`) {
		t.Fatalf("a committed Chat stream that died did not deliver the error envelope (body=%s)", body)
	}
	if strings.Contains(body, "[DONE]") {
		t.Fatalf("a failed Chat stream still wrote the [DONE] success marker (body=%s)", body)
	}
	if entries := env.healthEntriesWithPrefix("offer:anth/m-anth@"); len(entries) == 0 || entries[0].FailureCount == 0 {
		t.Fatalf("a committed Chat stream that never reached its terminal did not cool the offer: %+v", entries)
	}
	if !capture.called || capture.result.Status != "error" {
		t.Fatalf("completion = %+v, want a recorded error", capture.result)
	}
	if summary := env.srv.stats.Summary(); summary.Requests != 0 {
		t.Fatalf("a failed Chat stream was billed as %d successful request(s)", summary.Requests)
	}
}

// TestOrderedChatSuccessTerminalClearsTheCooldown proves a Chat stream that does
// deliver its finish_reason settles the attempt as a success.
func TestOrderedChatSuccessTerminalClearsTheCooldown(t *testing.T) {
	probe := &truncatingProbe{protocol: config.ProtocolAnthropic}
	env := chatMemberEnv(t, probe)
	env.srv.stats = stats.NewSessionStats()
	capture, registry := captureCompletion()
	env.srv.pluginRegistry = registry

	first := env.doChat(context.Background(), `{"model":"coding","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d (body=%s)", first.Code, first.Body.String())
	}
	if entries := env.healthEntriesWithPrefix("offer:anth/m-anth@"); len(entries) == 0 {
		t.Fatal("the interrupted Chat turn cooled nothing")
	}

	rt := env.srv.orderedRuntimeFor()
	rt.health.now = func() time.Time { return time.Now().Add(time.Hour) }
	capture.called = false
	second := env.doChat(context.Background(), `{"model":"coding","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if second.Code != http.StatusOK {
		t.Fatalf("second status = %d (body=%s)", second.Code, second.Body.String())
	}
	if !strings.Contains(second.Body.String(), "finish_reason") || !strings.Contains(second.Body.String(), "[DONE]") {
		t.Fatalf("the successful Chat turn produced no terminal (body=%s)", second.Body.String())
	}
	if entries := env.healthEntriesWithPrefix("offer:anth/m-anth@"); len(entries) != 0 {
		t.Fatalf("a successful Chat turn left its cooldown behind: %+v", entries)
	}
	if !capture.called || capture.result.Status != "success" {
		t.Fatalf("completion = %+v, want a recorded success", capture.result)
	}
	if summary := env.srv.stats.Summary(); summary.Requests != 1 {
		t.Fatalf("accounting recorded %d request(s), want exactly 1", summary.Requests)
	}
}

// TestOrderedHalfOpenLeaseHeldUntilTheTerminal proves the half-open probe lease a
// committed stream takes at admission is NOT released at the commit: until the
// terminal settles the attempt, a second request may not probe the scope. The
// settlement releases it (and cools the scope for the failure).
func TestOrderedHalfOpenLeaseHeldUntilTheTerminal(t *testing.T) {
	probe := &truncatingProbe{
		protocol: config.ProtocolAnthropic,
		block:    make(chan struct{}),
	}
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{{
			Key:      "anth",
			Protocol: config.ProtocolAnthropic,
			Models:   []string{"m-anth"},
			Handler:  probe.ServeHTTP,
		}},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "anth", Model: "m-anth"}}),
	})
	rt := env.srv.orderedRuntimeFor()

	// Cool the offer, then move time past the cooldown so the scope is half-open.
	offerKey, _, _ := env.scopeKeys("anth", "m-anth")
	offerScope := healthScope{Kind: scopeOffer, Key: offerKey}
	rt.health.now = func() time.Time { return time.Unix(1_700_000_000, 0) }
	rt.health.reportTransient(offerScope, 0, "upstream 503")
	probeAt := time.Unix(1_700_000_000, 0).Add(transportCooldownCeiling + time.Minute)
	rt.health.now = func() time.Time { return probeAt }

	type result struct {
		code int
		body string
	}
	done := make(chan result, 1)
	go func() {
		recorder := env.doMessages(context.Background(),
			`{"model":"coding","max_tokens":8,"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		done <- result{code: recorder.Code, body: recorder.Body.String()}
	}()

	// Wait until the attempt took the half-open lease and committed its content.
	if !waitFor(t, 5*time.Second, func() bool {
		rt.health.mu.Lock()
		defer rt.health.mu.Unlock()
		lease, held := rt.health.leases[offerKey]
		return held && lease.Owner != ""
	}) {
		t.Fatal("the committed stream never took the half-open lease")
	}
	if !waitFor(t, 5*time.Second, func() bool {
		rt.health.mu.Lock()
		defer rt.health.mu.Unlock()
		_, held := rt.health.leases[offerKey]
		return held
	}) {
		t.Fatal("the attempt released its half-open lease before its terminal")
	}

	// The lease is the only evidence that a probe is in flight: a second request
	// must NOT be admitted while the terminal has not been rendered.
	if decision := rt.health.admit(offerScope, "competing-request"); decision.Allowed {
		t.Fatalf("a second request probed a scope whose first probe had not settled: %+v", decision)
	}

	// Let the handler finish: the stream still has no terminal, so this attempt is
	// a failure and the offer cools again.
	close(probe.block)
	got := <-done
	if got.code != http.StatusOK {
		t.Fatalf("status = %d, want the committed 200 (body=%s)", got.code, got.body)
	}
	if entries := env.healthEntriesWithPrefix("offer:anth/m-anth@"); len(entries) == 0 || entries[0].FailureCount == 0 {
		t.Fatalf("the failed stream did not cool the offer after settlement: %+v", entries)
	}
	// The lease itself was released by the settlement.
	rt.health.mu.Lock()
	_, leaseHeld := rt.health.leases[offerKey]
	rt.health.mu.Unlock()
	if leaseHeld {
		t.Fatal("a settled attempt left its half-open lease behind")
	}
}

// TestHealthSettlementAbandonReleasesTheLeaseWithoutAVerdict proves a downstream
// disconnect releases the probe lease (so a half-open scope is not blocked for
// its whole TTL) without recording a failure or clearing the entry.
func TestHealthSettlementAbandonReleasesTheLeaseWithoutAVerdict(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	rt := &orderedRuntime{health: newOrderedHealth(nil)}
	rt.health.now = func() time.Time { return now }
	scope := healthScope{Kind: scopeOffer, Key: "offer:p/m@g", Generation: "g"}
	rt.health.reportTransient(scope, 0, "upstream 503")
	now = now.Add(transportCooldownCeiling + time.Minute)
	if decision := rt.health.admit(scope, "probe"); !decision.Allowed || !decision.HalfOpen {
		t.Fatalf("expired scope admitted %+v, want one half-open probe", decision)
	}

	settlement := &healthSettlement{rt: rt, scopes: []healthScope{scope}, owner: "probe"}
	settlement.Abandon()

	rt.health.mu.Lock()
	_, leaseHeld := rt.health.leases[scope.Key]
	entry := rt.health.entries[scope.Key]
	rt.health.mu.Unlock()
	if leaseHeld {
		t.Fatal("an abandoned settlement kept the probe lease")
	}
	if entry == nil || entry.FailureCount == 0 {
		t.Fatalf("an abandoned settlement changed the recorded failure: %+v", entry)
	}
}

// ============================================================================
// Staged Responses writer: FIRST forwarded terminal, dispatch, identity
// ============================================================================

// TestStagedWriterDispatchesAValidUnterminatedTerminal proves a terminal that
// arrives without its blank line is still forwarded AS AN EVENT: SSE only
// dispatches when the blank line ends the frame, so a raw tail would leave the
// client with an invisible terminal and a truncated stream.
func TestStagedWriterDispatchesAValidUnterminatedTerminal(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	unterminated := "event: response.completed\ndata: " + stagedCompletedPayload
	if _, err := writer.Write([]byte(unterminated)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	outcome := writer.Finish()
	if !outcome.Committed || outcome.Failure != nil || outcome.Rendered {
		t.Fatalf("outcome = %+v, want a committed success", outcome)
	}
	body := recorder.Body.String()
	if !strings.HasSuffix(body, "\n\n") {
		t.Fatalf("the forwarded terminal was not dispatched (body=%q)", body)
	}
	if strings.Contains(body, "response.failed") {
		t.Fatalf("a valid terminal was followed by a failure terminal (body=%s)", body)
	}
}

// TestStagedWriterRejectsTheChatDoneMarker proves a Chat [DONE] on a Responses
// wire is a protocol violation, not a terminal: before the commit it aborts so a
// sibling member may serve, and after the commit it ends as ONE native failure.
func TestStagedWriterRejectsTheChatDoneMarker(t *testing.T) {
	// Before the commit: the attempt must not claim the request.
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	if _, err := writer.Write([]byte(stagedFrame("response.created",
		`{"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}`))); err != nil {
		t.Fatalf("Write lifecycle: %v", err)
	}
	if _, err := writer.Write([]byte("data: [DONE]\n\n")); err == nil {
		t.Fatal("[DONE] settled a pre-commit Responses attempt instead of aborting it")
	}
	if outcome := writer.Finish(); outcome.Committed || outcome.Failure == nil {
		t.Fatalf("outcome = %+v, want a non-committed failure so a sibling may serve", outcome)
	}

	// After the commit: the client gets exactly one native failure terminal and
	// never the [DONE] marker.
	recorder = httptest.NewRecorder()
	writer = newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	if _, err := writer.Write([]byte(stagedFrame("response.output_text.delta", stagedDeltaPayload))); err != nil {
		t.Fatalf("Write delta: %v", err)
	}
	if _, err := writer.Write([]byte("data: [DONE]\n\n")); err != nil {
		t.Fatalf("Write [DONE]: %v", err)
	}
	outcome := writer.Finish()
	if !outcome.Committed || !outcome.Rendered || outcome.Failure == nil {
		t.Fatalf("outcome = %+v, want a committed, rendered failure", outcome)
	}
	body := recorder.Body.String()
	// The native failure terminal's MESSAGE names the marker it rejected; what
	// must never reach the client is the marker FRAME itself.
	if strings.Contains(body, "data: [DONE]") {
		t.Fatalf("the Chat marker frame reached a Responses consumer (body=%s)", body)
	}
	if got := countOccurrences(body, "event: response.failed"); got != 1 {
		t.Fatalf("client received %d failure terminals, want exactly 1 (body=%s)", got, body)
	}
}

// TestStagedWriterRequiresTheTerminalToNameTheOpenedResponse proves a terminal
// that carries NO response id cannot settle a stream that opened with one: the
// identity is unproven, so it is not this request's terminal.
func TestStagedWriterRequiresTheTerminalToNameTheOpenedResponse(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	// Commit at the first content so the identity is already known.
	if _, err := writer.Write([]byte(stagedFrame("response.created",
		`{"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}`) +
		stagedFrame("response.output_text.delta", stagedDeltaPayload))); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if _, err := writer.Write([]byte(stagedFrame("response.completed",
		`{"type":"response.completed","response":{"status":"completed","model":"offer-model"}}`))); err != nil {
		t.Fatalf("Write terminal: %v", err)
	}
	outcome := writer.Finish()
	if !outcome.Committed || !outcome.Rendered || outcome.Failure == nil {
		t.Fatalf("outcome = %+v, want a committed, rendered failure", outcome)
	}
	body := recorder.Body.String()
	if got := countOccurrences(body, "event: response.completed"); got != 0 {
		t.Fatalf("an unidentified terminal reached the client %d time(s) (body=%s)", got, body)
	}
	if got := countOccurrences(body, "event: response.failed"); got != 1 {
		t.Fatalf("client received %d failure terminals, want exactly 1 (body=%s)", got, body)
	}
}

// TestStagedWriterSettlesTheFirstForwardedTerminal proves the settlement follows
// the FIRST terminal the client received. A late failure cannot undo a delivered
// success, and a late success cannot rescue a stream whose first terminal was
// dropped as invalid before it.
func TestStagedWriterSettlesTheFirstForwardedTerminal(t *testing.T) {
	// Invalid terminal first, valid one second: the invalid one is dropped, so the
	// client received a valid success and the attempt is a success.
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	if _, err := writer.Write([]byte(stagedFrame("response.output_text.delta", stagedDeltaPayload))); err != nil {
		t.Fatalf("Write delta: %v", err)
	}
	foreign := `{"type":"response.completed","response":{"id":"resp_9","status":"completed","model":"offer-model"}}`
	if _, err := writer.Write([]byte(stagedFrame("response.completed", foreign))); err != nil {
		t.Fatalf("Write foreign terminal: %v", err)
	}
	if _, err := writer.Write([]byte(stagedFrame("response.completed", stagedCompletedPayload))); err != nil {
		t.Fatalf("Write valid terminal: %v", err)
	}
	outcome := writer.Finish()
	if !outcome.Committed || outcome.Failure != nil {
		t.Fatalf("outcome = %+v, want the first FORWARDED (valid) terminal to settle a success", outcome)
	}
	if got := countOccurrences(recorder.Body.String(), "event: response.completed"); got != 1 {
		t.Fatalf("client received %d success terminals, want exactly 1 (body=%s)", got, recorder.Body.String())
	}

	// Valid terminal first, failure second: the client already holds the success,
	// so nothing may be appended and the attempt is a success.
	recorder = httptest.NewRecorder()
	writer = newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	if _, err := writer.Write([]byte(stagedFrame("response.output_text.delta", stagedDeltaPayload))); err != nil {
		t.Fatalf("Write delta: %v", err)
	}
	if _, err := writer.Write([]byte(stagedFrame("response.completed", stagedCompletedPayload))); err != nil {
		t.Fatalf("Write terminal: %v", err)
	}
	if _, err := writer.Write([]byte(stagedFrame("response.failed", stagedFailedPayload))); err != nil {
		t.Fatalf("Write failure: %v", err)
	}
	if outcome := writer.Finish(); !outcome.Committed || outcome.Failure != nil {
		t.Fatalf("outcome = %+v, want the delivered success to stand", outcome)
	}
	if strings.Contains(recorder.Body.String(), "response.failed") {
		t.Fatalf("a failure followed a delivered success (body=%s)", recorder.Body.String())
	}
}

// ============================================================================
// Model rewrite: one SSE reader for validation and rewriting
// ============================================================================

// TestRewriteModelFieldsUsesTheValidatorParser proves the rewrite reads SSE the
// same way the terminal gate does. A `data:` line does not require a space after
// the colon, and one event may spread its JSON over several data lines; both used
// to leak the upstream offer id to a consumer that asked for the public alias.
func TestRewriteModelFieldsUsesTheValidatorParser(t *testing.T) {
	payload := `{"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"offer-model"}}`
	cases := []struct {
		name  string
		input string
	}{
		{name: "space after data colon", input: "event: response.completed\ndata: " + payload + "\n\n"},
		{name: "no space after data colon", input: "event: response.completed\ndata:" + payload + "\n\n"},
		{name: "multi-line data", input: "event: response.completed\ndata: {\"type\":\"response.completed\",\ndata: \"response\":{\"id\":\"resp_1\",\"status\":\"completed\",\"model\":\"offer-model\"}}\n\n"},
		{name: "CRLF frames", input: "event: response.completed\r\ndata: " + payload + "\r\n\r\n"},
		{name: "unterminated final frame", input: "event: response.completed\ndata: " + payload},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			rewritten := string(rewriteModelFields([]byte(tc.input), "coding"))
			if !strings.Contains(rewritten, `"model":"coding"`) {
				t.Fatalf("the public alias was not written: %s", rewritten)
			}
			if strings.Contains(rewritten, "offer-model") {
				t.Fatalf("the upstream offer model leaked: %s", rewritten)
			}
			if !strings.Contains(rewritten, "event: response.completed") {
				t.Fatalf("the event line was lost: %s", rewritten)
			}
			if strings.Contains(tc.input, "\r\n") && !strings.Contains(rewritten, "\r\n") {
				t.Fatalf("CRLF frames were rewritten with LF: %q", rewritten)
			}
		})
	}

	// A non-streaming JSON body is still rewritten at the top level, even when its
	// text happens to contain the literal bytes "data:".
	body := `{"id":"resp_1","status":"completed","model":"offer-model","output_text":"data: not a frame"}`
	rewritten := string(rewriteModelFields([]byte(body), "coding"))
	if !strings.Contains(rewritten, `"model":"coding"`) {
		t.Fatalf("a JSON body containing \"data:\" lost the public alias: %s", rewritten)
	}
	if !strings.Contains(rewritten, `"output_text":"data: not a frame"`) {
		t.Fatalf("the JSON body was mangled by the SSE path: %s", rewritten)
	}

	// A frame that is already public is byte-stable, so a rewrite never churns a
	// stream needlessly.
	public := "event: response.completed\ndata: " +
		`{"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"coding"}}` + "\n\n"
	if got := string(rewriteModelFields([]byte(public), "coding")); got != public {
		t.Fatalf("an already-public frame changed: %q", got)
	}
}

// ============================================================================
// Responses terminal validation (shared with the ACP renderer)
// ============================================================================

// TestValidateResponsesLifecycle pins the rules the ACP renderer applies before
// it forwards a success terminal: a snapshot is required, its status must match
// the event, an error disqualifies it, it must carry an id, and the id must be the
// one the stream opened with.
func TestValidateResponsesLifecycle(t *testing.T) {
	valid := &openai.Response{ID: "resp_1", Status: "completed"}
	if message, ok := validateResponsesLifecycle("response.completed", valid, "resp_1"); !ok {
		t.Fatalf("a valid terminal was rejected: %s", message)
	}
	if message, ok := validateResponsesLifecycle("response.completed", nil, "resp_1"); ok || !strings.Contains(message, "no Response object") {
		t.Fatalf("a terminal without a Response object was accepted: %q", message)
	}
	if message, ok := validateResponsesLifecycle("response.completed",
		&openai.Response{ID: "resp_1", Status: "in_progress"}, "resp_1"); ok || !strings.Contains(message, "status") {
		t.Fatalf("a terminal with the wrong status was accepted: %q", message)
	}
	if message, ok := validateResponsesLifecycle("response.completed",
		&openai.Response{Status: "completed"}, "resp_1"); ok || !strings.Contains(message, "no response id") {
		t.Fatalf("a terminal without an id was accepted: %q", message)
	}
	if message, ok := validateResponsesLifecycle("response.completed",
		&openai.Response{ID: "resp_2", Status: "completed"}, "resp_1"); ok || !strings.Contains(message, "want the opened") {
		t.Fatalf("a terminal for another response was accepted: %q", message)
	}
	if message, ok := validateResponsesLifecycle("response.completed",
		&openai.Response{ID: "resp_1", Status: "completed",
			Error: &openai.ErrorObject{Message: "boom"}}, "resp_1"); ok || !strings.Contains(message, "boom") {
		t.Fatalf("a terminal carrying an error was accepted: %q", message)
	}
}
