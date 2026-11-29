// Package chat_test: the provider adapter must HONOR the reader's end marker.
//
// Before this, the adapter inferred the ending from the fact that the channel
// closed: a truncated body and a failed read were both accepted as the end of
// the turn, so a generation cut off after its finish_reason (or one whose body
// the reader could not finish) was reported to the consumer as a success.
package chat_test

import (
	"context"
	"strings"
	"testing"

	"providerbridge/internal/format"
	"providerbridge/internal/protocol/chat"
)

// contentChunk builds one upstream assistant-content chunk.
func contentChunk(text string) chat.ChatStreamChunk {
	return chat.ChatStreamChunk{Choices: []chat.StreamChoice{{Index: 0, Delta: chat.Delta{Content: text}}}}
}

// finishChunk builds the upstream's own terminal claim.
func finishChunk(reason string) chat.ChatStreamChunk {
	return chat.ChatStreamChunk{Choices: []chat.StreamChoice{{
		Index:        0,
		Delta:        chat.Delta{},
		FinishReason: reason,
	}}}
}

// streamChunks feeds chunks through the provider adapter and returns the Core
// events it produced.
func streamChunks(t *testing.T, chunks ...chat.ChatStreamChunk) []format.CoreStreamEvent {
	t.Helper()
	src := make(chan chat.ChatStreamChunk, len(chunks))
	for _, chunk := range chunks {
		src <- chunk
	}
	close(src)
	return drainChatCoreEvents(t, src)
}

// TestToCoreStream_ReaderErrorFailsEvenAfterAFinishReason proves a read failure
// OVERRIDES the terminal the upstream appeared to send: the body never finished,
// so nothing it carried can be presented as a completed answer.
func TestToCoreStream_ReaderErrorFailsEvenAfterAFinishReason(t *testing.T) {
	events := streamChunks(t,
		contentChunk("half an ans"),
		finishChunk("stop"),
		chat.ChatStreamChunk{End: chat.StreamEndError, EndError: "upstream chat stream read error: unexpected EOF"},
	)
	if got := countEventType(events, format.CoreEventCompleted); got != 0 {
		t.Fatalf("a failed read produced %d completion(s): %+v", got, events)
	}
	var failures []format.CoreStreamEvent
	for _, event := range events {
		if event.Type == format.CoreEventFailed {
			failures = append(failures, event)
		}
	}
	if len(failures) != 1 {
		t.Fatalf("a failed read produced %d failure(s), want exactly 1: %+v", len(failures), events)
	}
	if failures[0].Error == nil || !strings.Contains(failures[0].Error.Message, "unexpected EOF") {
		t.Fatalf("failure = %+v, want the reader's failure text", failures[0].Error)
	}
}

// TestToCoreStream_DoneWithAFinishReasonCompletes is the control: the upstream's
// own terminal claim plus its own end marker IS a completed turn.
func TestToCoreStream_DoneWithAFinishReasonCompletes(t *testing.T) {
	events := streamChunks(t,
		contentChunk("complete"),
		finishChunk("stop"),
		chat.ChatStreamChunk{End: chat.StreamEndDone},
	)
	if got := countEventType(events, format.CoreEventCompleted); got != 1 {
		t.Fatalf("a proper end produced %d completion(s), want exactly 1: %+v", got, events)
	}
	if got := countEventType(events, format.CoreEventFailed); got != 0 {
		t.Fatalf("a proper end produced %d failure(s): %+v", got, events)
	}
}

// TestToCoreStream_DoneWithoutAFinishReasonFails proves [DONE] alone is not a
// terminal claim: the upstream never named a finish reason, so the answer may be
// cut off.
func TestToCoreStream_DoneWithoutAFinishReasonFails(t *testing.T) {
	events := streamChunks(t,
		contentChunk("partial"),
		chat.ChatStreamChunk{End: chat.StreamEndDone},
	)
	if got := countEventType(events, format.CoreEventCompleted); got != 0 {
		t.Fatalf("[DONE] without a finish_reason produced %d completion(s)", got)
	}
	if got := countEventType(events, format.CoreEventFailed); got != 1 {
		t.Fatalf("[DONE] without a finish_reason produced %d failure(s), want 1", got)
	}
}

// TestToCoreStream_UpstreamErrorChunkFails proves a 200 body that carries an
// error object is an upstream FAILURE, not a turn: its choices must not be
// rendered and no completion may follow it.
func TestToCoreStream_UpstreamErrorChunkFails(t *testing.T) {
	errorChunk := chat.ChatStreamChunk{
		Choices: []chat.StreamChoice{{Index: 0, Delta: chat.Delta{Role: "assistant"}}},
		Error:   &chat.ChatStreamError{Message: "upstream overloaded", Type: "server_error", Code: "overloaded"},
	}
	events := streamChunks(t,
		errorChunk,
		contentChunk("something the upstream never authorized"),
		finishChunk("stop"),
		chat.ChatStreamChunk{End: chat.StreamEndDone},
	)
	if got := countEventType(events, format.CoreEventCompleted); got != 0 {
		t.Fatalf("an upstream error produced %d completion(s): %+v", got, events)
	}
	if got := countEventType(events, format.CoreEventFailed); got != 1 {
		t.Fatalf("an upstream error produced %d failure(s), want exactly 1: %+v", got, events)
	}
	if last := lastEvent(events); last.Type != format.CoreEventFailed || last.Error == nil ||
		last.Error.Message != "upstream overloaded" {
		t.Fatalf("last event = %+v, want the upstream's own error", last)
	}
	for _, event := range events {
		if event.Type == format.CoreTextDelta && event.Delta == "something the upstream never authorized" {
			t.Fatalf("content followed an upstream error: %+v", events)
		}
	}
}

// TestToCoreStream_EndMarkerIsNotBufferedForTraces proves the transport marker
// never reaches the provider stream buffer (the trace capture): it is not
// upstream content and its reader fields would confuse a reader of the trace.
func TestToCoreStream_EndMarkerIsNotBufferedForTraces(t *testing.T) {
	src := make(chan chat.ChatStreamChunk, 4)
	src <- contentChunk("ok")
	src <- finishChunk("stop")
	src <- chat.ChatStreamChunk{End: chat.StreamEndDone}
	close(src)

	adapter := chat.NewChatProviderAdapter(0, nil, format.CorePluginHooks{})
	result, err := adapter.ToCoreStream(context.Background(), (<-chan chat.ChatStreamChunk)(src))
	if err != nil {
		t.Fatalf("ToCoreStream: %v", err)
	}
	for range result.Events {
	}
	if result.StreamBuffer == nil {
		t.Fatal("the adapter produced no stream buffer")
	}
	for _, raw := range result.StreamBuffer() {
		chunk, ok := raw.(chat.ChatStreamChunk)
		if !ok {
			continue
		}
		if chunk.IsEndMarker() {
			t.Fatalf("the end marker was buffered for the trace: %+v", chunk)
		}
	}
}
