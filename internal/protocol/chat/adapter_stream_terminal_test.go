// Package chat_test: upstream stream TERMINAL tests for the Chat provider
// adapter.
//
// The adapter used to synthesize format.CoreEventCompleted for ANY channel close,
// even when the upstream never sent a finish_reason. A truncated upstream body
// therefore looked like a clean end of turn: the inbound adapter rendered a
// finish_reason chunk, the consumer saw a complete answer, and the bridge billed
// a generation the upstream never claimed. A completed event now requires the
// upstream's own finish_reason; EOF without one is a failure.
package chat_test

import (
	"context"
	"testing"

	"providerbridge/internal/format"
	"providerbridge/internal/protocol/chat"
)

// drainChatCoreEvents collects every Core event one source stream produces.
func drainChatCoreEvents(t *testing.T, src <-chan chat.ChatStreamChunk) []format.CoreStreamEvent {
	t.Helper()
	adapter := chat.NewChatProviderAdapter(0, nil, format.CorePluginHooks{})
	result, err := adapter.ToCoreStream(context.Background(), (<-chan chat.ChatStreamChunk)(src))
	if err != nil {
		t.Fatalf("ToCoreStream: %v", err)
	}
	var events []format.CoreStreamEvent
	for event := range result.Events {
		events = append(events, event)
	}
	return events
}

// lastEvent returns the final Core event, or a zero event for an empty stream.
func lastEvent(events []format.CoreStreamEvent) format.CoreStreamEvent {
	if len(events) == 0 {
		return format.CoreStreamEvent{}
	}
	return events[len(events)-1]
}

// countEventType counts the events of one type.
func countEventType(events []format.CoreStreamEvent, eventType format.CoreStreamEventType) int {
	count := 0
	for _, event := range events {
		if event.Type == eventType {
			count++
		}
	}
	return count
}

// TestToCoreStream_EOFWithoutFinishReasonFails proves an upstream body that ends
// after content but without a finish_reason is NOT a completed turn.
func TestToCoreStream_EOFWithoutFinishReasonFails(t *testing.T) {
	src := make(chan chat.ChatStreamChunk, 4)
	src <- chat.ChatStreamChunk{Choices: []chat.StreamChoice{{Index: 0, Delta: chat.Delta{Role: "assistant"}}}}
	src <- chat.ChatStreamChunk{Choices: []chat.StreamChoice{{Index: 0, Delta: chat.Delta{Content: "partial answer"}}}}
	// The body ends here: no finish_reason chunk, no usage, no [DONE].
	close(src)

	events := drainChatCoreEvents(t, src)
	if got := countEventType(events, format.CoreEventCompleted); got != 0 {
		t.Fatalf("EOF without a finish_reason produced %d completion(s): %+v", got, events)
	}
	if got := countEventType(events, format.CoreEventFailed); got != 1 {
		t.Fatalf("EOF without a finish_reason produced %d failure(s), want exactly 1: %+v", got, events)
	}
	last := lastEvent(events)
	if last.Type != format.CoreEventFailed {
		t.Fatalf("last event = %q, want a failure terminal", last.Type)
	}
	if last.Error == nil || last.Error.Message == "" {
		t.Fatalf("the failure terminal carried no message: %+v", last)
	}
}

// TestToCoreStream_FinishReasonCompletesEvenWithoutUsage proves the other half:
// a real finish_reason is the terminal claim, usage or not.
func TestToCoreStream_FinishReasonCompletesEvenWithoutUsage(t *testing.T) {
	src := make(chan chat.ChatStreamChunk, 4)
	src <- chat.ChatStreamChunk{Choices: []chat.StreamChoice{{Index: 0, Delta: chat.Delta{Role: "assistant"}}}}
	src <- chat.ChatStreamChunk{Choices: []chat.StreamChoice{{Index: 0, Delta: chat.Delta{Content: "complete answer"}}}}
	src <- chat.ChatStreamChunk{Choices: []chat.StreamChoice{{Index: 0, Delta: chat.Delta{}, FinishReason: "stop"}}}
	close(src)

	events := drainChatCoreEvents(t, src)
	if got := countEventType(events, format.CoreEventFailed); got != 0 {
		t.Fatalf("a finished stream reported %d failure(s): %+v", got, events)
	}
	if got := countEventType(events, format.CoreEventCompleted); got != 1 {
		t.Fatalf("a finished stream produced %d completion(s), want exactly 1: %+v", got, events)
	}
	if last := lastEvent(events); last.Type != format.CoreEventCompleted {
		t.Fatalf("last event = %q, want a completion terminal", last.Type)
	}
}

// TestToCoreStream_EmptyEOFIsNotASuccessfulEmptyAnswer proves an upstream that
// closes without any frame is a failure too: it never claimed a terminal, so it
// cannot be the "successful empty response" the commit rule allows.
func TestToCoreStream_EmptyEOFIsNotASuccessfulEmptyAnswer(t *testing.T) {
	src := make(chan chat.ChatStreamChunk)
	close(src)

	events := drainChatCoreEvents(t, src)
	if got := countEventType(events, format.CoreEventCompleted); got != 0 {
		t.Fatalf("an empty EOF produced %d completion(s): %+v", got, events)
	}
	if got := countEventType(events, format.CoreEventFailed); got != 1 {
		t.Fatalf("an empty EOF produced %d failure(s), want exactly 1: %+v", got, events)
	}
}
