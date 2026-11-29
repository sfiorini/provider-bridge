// Package chat: the inbound Chat client adapter must stop at the FIRST terminal.
//
// A managed stream carries exactly one terminal. Emitting a finish chunk AFTER an
// error envelope (or an error envelope after a finish chunk) gives the consumer
// two contradictory verdicts in one turn — and a consumer that already received
// an upstream error would be told the completion succeeded.
package chat

import (
	"context"
	"testing"

	"providerbridge/internal/format"
)

// drainClientChunks renders one Core event stream on the Chat wire.
func drainClientChunks(t *testing.T, events ...format.CoreStreamEvent) []ChatStreamChunk {
	t.Helper()
	src := make(chan format.CoreStreamEvent, len(events))
	for _, event := range events {
		src <- event
	}
	close(src)
	adapter := NewChatClientAdapter(format.CorePluginHooks{}.WithDefaults())
	streamAny, err := adapter.FromCoreStream(context.Background(), &format.CoreRequest{Model: "m"}, src)
	if err != nil {
		t.Fatalf("FromCoreStream: %v", err)
	}
	var chunks []ChatStreamChunk
	for chunk := range streamAny.(*ChatClientStreamResult).Chan() {
		chunks = append(chunks, chunk)
	}
	return chunks
}

// hasFinishReason reports whether any chunk claims the turn ended successfully.
func hasFinishReason(chunks []ChatStreamChunk) bool {
	for _, chunk := range chunks {
		for _, choice := range chunk.Choices {
			if choice.FinishReason != "" {
				return true
			}
		}
	}
	return false
}

// TestInboundChatStreamStopsAfterAnErrorTerminal proves a failure terminal ends
// the wire: a completion event that follows it must never be rendered as a finish
// chunk (that would tell a consumer which already received an error that the turn
// succeeded).
func TestInboundChatStreamStopsAfterAnErrorTerminal(t *testing.T) {
	chunks := drainClientChunks(t,
		format.CoreStreamEvent{Type: format.CoreEventCreated, Model: "m"},
		format.CoreStreamEvent{Type: format.CoreContentBlockStarted, Index: 0,
			ContentBlock: &format.CoreContentBlock{Type: "text"}},
		format.CoreStreamEvent{Type: format.CoreTextDelta, Index: 0, Delta: "partial"},
		format.CoreStreamEvent{Type: format.CoreEventFailed,
			Error: &format.CoreError{Type: "upstream_error", Message: "connection reset"}},
		// A late completion must be dropped, not rendered.
		format.CoreStreamEvent{Type: format.CoreEventCompleted, Status: "completed", Model: "m",
			StopReason: "end_turn", Usage: &format.CoreUsage{InputTokens: 1, OutputTokens: 1, Reported: true}},
	)
	if hasFinishReason(chunks) {
		t.Fatalf("a finish chunk followed an error terminal: %+v", chunks)
	}
	var errors int
	for _, chunk := range chunks {
		if chunk.Error != nil {
			errors++
			if chunk.Error.Message != "connection reset" {
				t.Fatalf("error envelope = %+v, want the failure message", chunk.Error)
			}
		}
	}
	if errors != 1 {
		t.Fatalf("wire carried %d error envelopes, want exactly 1: %+v", errors, chunks)
	}
}

// TestInboundChatStreamStopsAfterTheSuccessTerminal proves the mirror case: a
// late failure cannot append an error envelope after the finish chunk the consumer
// already received.
func TestInboundChatStreamStopsAfterTheSuccessTerminal(t *testing.T) {
	chunks := drainClientChunks(t,
		format.CoreStreamEvent{Type: format.CoreEventCreated, Model: "m"},
		format.CoreStreamEvent{Type: format.CoreContentBlockStarted, Index: 0,
			ContentBlock: &format.CoreContentBlock{Type: "text"}},
		format.CoreStreamEvent{Type: format.CoreTextDelta, Index: 0, Delta: "complete"},
		format.CoreStreamEvent{Type: format.CoreEventCompleted, Status: "completed", Model: "m", StopReason: "end_turn"},
		format.CoreStreamEvent{Type: format.CoreEventFailed,
			Error: &format.CoreError{Type: "upstream_error", Message: "late failure"}},
	)
	if !hasFinishReason(chunks) {
		t.Fatalf("the success terminal was not rendered: %+v", chunks)
	}
	for _, chunk := range chunks {
		if chunk.Error != nil {
			t.Fatalf("an error envelope followed the delivered finish chunk: %+v", chunk)
		}
	}
}
