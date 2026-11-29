package chat

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"providerbridge/internal/format"
)

// TestInboundChatStreamToolCalls feeds a canned Core event sequence
// (tool_use block with argument deltas) through FromCoreStream and asserts
// the emitted Chat Completions chunks.
func TestInboundChatStreamToolCalls(t *testing.T) {
	adapter := NewChatClientAdapter(format.CorePluginHooks{}.WithDefaults())

	ci := 0
	events := make(chan format.CoreStreamEvent, 16)
	events <- format.CoreStreamEvent{Type: format.CoreEventCreated, Model: "test-model"}
	events <- format.CoreStreamEvent{
		Type: format.CoreContentBlockStarted, Index: 0, ChoiceIndex: &ci,
		ContentBlock: &format.CoreContentBlock{Type: "tool_use", ToolUseID: "call_01", ToolName: "get_weather"},
	}
	events <- format.CoreStreamEvent{
		Type: format.CoreToolCallArgsDelta, Index: 0, ChoiceIndex: &ci,
		Delta: `{"city": "Rome"}`,
	}
	events <- format.CoreStreamEvent{Type: format.CoreContentBlockDone, Index: 0, ChoiceIndex: &ci, StopReason: "tool_use"}
	events <- format.CoreStreamEvent{
		Type: format.CoreEventCompleted, Status: "completed", ChoiceIndex: &ci,
		Usage: &format.CoreUsage{InputTokens: 10, OutputTokens: 5},
	}
	close(events)

	coreReq := &format.CoreRequest{Model: "test-model"}

	streamAny, err := adapter.FromCoreStream(context.Background(), coreReq, events)
	if err != nil {
		t.Fatalf("FromCoreStream: %v", err)
	}
	result, ok := streamAny.(*ChatClientStreamResult)
	if !ok {
		t.Fatalf("unexpected stream result type %T", streamAny)
	}

	var chunks []ChatStreamChunk
	deadline := time.After(5 * time.Second)
collect:
	for {
		select {
		case chunk, more := <-result.Chan():
			if !more {
				break collect
			}
			chunks = append(chunks, chunk)
		case <-deadline:
			t.Fatal("timed out waiting for stream chunks")
		}
	}

	wire, _ := json.MarshalIndent(chunks, "", "  ")
	t.Logf("chunks:\n%s", wire)

	if len(chunks) != 3 {
		t.Fatalf("expected 3 chunks (tool call start + args + final), got %d", len(chunks))
	}
	first := chunks[0].Choices[0].Delta
	if len(first.ToolCalls) != 1 || first.ToolCalls[0].Function.Name != "get_weather" || first.ToolCalls[0].ID != "call_01" {
		t.Fatalf("first chunk missing tool call: %+v", first)
	}
	if first.ToolCalls[0].Function.Arguments == nil || string(first.ToolCalls[0].Function.Arguments) != `""` {
		t.Fatalf("first chunk arguments = %q, want empty JSON string", string(first.ToolCalls[0].Function.Arguments))
	}
	second := chunks[1].Choices[0].Delta
	// Arguments are JSON strings on the OpenAI wire ({"city": "Rome"} quoted).
	wantArgs, _ := json.Marshal(`{"city": "Rome"}`)
	if len(second.ToolCalls) != 1 || string(second.ToolCalls[0].Function.Arguments) != string(wantArgs) {
		t.Fatalf("args chunk arguments = %q, want %q", string(second.ToolCalls[0].Function.Arguments), string(wantArgs))
	}
	last := chunks[len(chunks)-1].Choices[0]
	if last.FinishReason != "tool_calls" {
		t.Fatalf("final chunk finish_reason = %q, want tool_calls", last.FinishReason)
	}
}

// collectChatStream drains a Chat stream result into chunks.
func collectChatStream(t *testing.T, req *format.CoreRequest, events <-chan format.CoreStreamEvent) []ChatStreamChunk {
	t.Helper()
	adapter := NewChatClientAdapter(format.CorePluginHooks{}.WithDefaults())
	streamAny, err := adapter.FromCoreStream(context.Background(), req, events)
	if err != nil {
		t.Fatalf("FromCoreStream: %v", err)
	}
	result := streamAny.(*ChatClientStreamResult)
	var chunks []ChatStreamChunk
	for chunk := range result.Chan() {
		chunks = append(chunks, chunk)
	}
	return chunks
}

// TestInboundChatStreamUsageOnlyFinalChunk pins the include_usage contract: the
// finish chunk carries no usage, and the measured usage follows in its own chunk
// with an empty choices array.
func TestInboundChatStreamUsageOnlyFinalChunk(t *testing.T) {
	events := make(chan format.CoreStreamEvent, 8)
	events <- format.CoreStreamEvent{Type: format.CoreEventCreated, Model: "m"}
	events <- format.CoreStreamEvent{Type: format.CoreEventInProgress, Model: "m"}
	events <- format.CoreStreamEvent{Type: format.CoreContentBlockStarted, Index: 0, ContentBlock: &format.CoreContentBlock{Type: "text"}}
	events <- format.CoreStreamEvent{Type: format.CoreTextDelta, Index: 0, Delta: "OK"}
	events <- format.CoreStreamEvent{Type: format.CoreEventCompleted, Status: "completed", Model: "m",
		StopReason: "end_turn", Usage: &format.CoreUsage{InputTokens: 11, OutputTokens: 2, TotalTokens: 13}}
	close(events)

	req := &format.CoreRequest{Model: "m", Extensions: map[string]any{"chat": map[string]any{"include_usage": true}}}
	chunks := collectChatStream(t, req, events)
	if len(chunks) < 2 {
		t.Fatalf("chunks = %d, want at least a finish and a usage chunk", len(chunks))
	}
	finish := chunks[len(chunks)-2]
	if len(finish.Choices) != 1 || finish.Choices[0].FinishReason != "stop" {
		t.Fatalf("finish chunk = %+v, want finish_reason stop", finish)
	}
	if finish.Usage != nil {
		t.Fatalf("finish chunk carried usage; it belongs in its own final chunk")
	}
	usage := chunks[len(chunks)-1]
	if len(usage.Choices) != 0 {
		t.Fatalf("usage chunk choices = %d, want an empty array", len(usage.Choices))
	}
	if usage.Usage == nil || usage.Usage.PromptTokens != 11 || usage.Usage.CompletionTokens != 2 {
		t.Fatalf("usage chunk = %+v, want the measured 11/2", usage.Usage)
	}
	encoded, err := json.Marshal(usage)
	if err != nil {
		t.Fatalf("marshal usage chunk: %v", err)
	}
	if !strings.Contains(string(encoded), `"choices":[]`) {
		t.Fatalf("usage chunk wire = %s, want an empty choices array", encoded)
	}
}

// TestInboundChatStreamErrorEnvelopeAndIncomplete pins the failure terminal and
// the incomplete mapping.
func TestInboundChatStreamErrorEnvelopeAndIncomplete(t *testing.T) {
	t.Run("failure envelope", func(t *testing.T) {
		events := make(chan format.CoreStreamEvent, 8)
		events <- format.CoreStreamEvent{Type: format.CoreEventCreated, Model: "m"}
		events <- format.CoreStreamEvent{Type: format.CoreContentBlockStarted, Index: 0, ContentBlock: &format.CoreContentBlock{Type: "text"}}
		events <- format.CoreStreamEvent{Type: format.CoreTextDelta, Index: 0, Delta: "partial"}
		events <- format.CoreStreamEvent{Type: format.CoreEventFailed,
			Error: &format.CoreError{Type: "upstream_error", Code: "runner_stream_incomplete", Message: "runner vanished"}}
		close(events)

		chunks := collectChatStream(t, &format.CoreRequest{Model: "m"}, events)
		last := chunks[len(chunks)-1]
		if last.Error == nil || last.Error.Message != "runner vanished" || last.Error.Code != "runner_stream_incomplete" {
			t.Fatalf("final chunk = %+v, want the error envelope", last)
		}
		encoded, err := json.Marshal(last)
		if err != nil {
			t.Fatalf("marshal error chunk: %v", err)
		}
		if !strings.Contains(string(encoded), `"error":{`) || strings.Contains(string(encoded), "choices") {
			t.Fatalf("error wire = %s, want the bare error envelope", encoded)
		}
	})

	t.Run("incomplete reports length", func(t *testing.T) {
		events := make(chan format.CoreStreamEvent, 8)
		events <- format.CoreStreamEvent{Type: format.CoreEventCreated, Model: "m"}
		events <- format.CoreStreamEvent{Type: format.CoreContentBlockStarted, Index: 0, ContentBlock: &format.CoreContentBlock{Type: "text"}}
		events <- format.CoreStreamEvent{Type: format.CoreTextDelta, Index: 0, Delta: "counted"}
		events <- format.CoreStreamEvent{Type: format.CoreEventIncomplete, Status: "incomplete", Model: "m", StopReason: "max_turn_requests"}
		close(events)

		chunks := collectChatStream(t, &format.CoreRequest{Model: "m"}, events)
		last := chunks[len(chunks)-1]
		if len(last.Choices) != 1 || last.Choices[0].FinishReason != "length" {
			t.Fatalf("incomplete finish = %+v, want length", last.Choices)
		}
	})
}

// TestFromCoreResponseUsageAbsentVersusRealZero pins the Chat usage contract:
// absent usage omits the object entirely, a verified zero report emits it.
func TestFromCoreResponseUsageAbsentVersusRealZero(t *testing.T) {
	adapter := NewChatClientAdapter(format.CorePluginHooks{}.WithDefaults())
	response := func(usage format.CoreUsage) *ChatResponse {
		t.Helper()
		rendered, err := adapter.FromCoreResponse(context.Background(), &format.CoreResponse{
			ID:     "chatcmpl-1",
			Status: "completed",
			Model:  "m",
			Usage:  usage,
			Messages: []format.CoreMessage{
				{Role: "assistant", Content: []format.CoreContentBlock{{Type: "text", Text: "OK"}}},
			},
		})
		if err != nil {
			t.Fatalf("FromCoreResponse: %v", err)
		}
		out, ok := rendered.(*ChatResponse)
		if !ok {
			t.Fatalf("unexpected response type %T", rendered)
		}
		return out
	}

	if got := response(format.CoreUsage{}); got.Usage != nil {
		t.Fatalf("absent usage rendered as %+v, want no usage object", got.Usage)
	}
	zero := response(format.CoreUsage{Reported: true, Source: format.UsageProvenanceAgentPrompt})
	if zero.Usage == nil {
		t.Fatal("a verified zero report was dropped, want an explicit zero usage object")
	}
	if zero.Usage.PromptTokens != 0 || zero.Usage.CompletionTokens != 0 || zero.Usage.TotalTokens != 0 {
		t.Fatalf("zero usage rendered as %+v, want zeros", zero.Usage)
	}
}

// TestFromCoreStreamUsageAbsentVersusRealZero pins the streamed counterpart: no
// accounting usage is produced for an absent report, and the usage-only chunk
// appears only for a measured one.
func TestFromCoreStreamUsageAbsentVersusRealZero(t *testing.T) {
	run := func(t *testing.T, usage *format.CoreUsage) []ChatStreamChunk {
		t.Helper()
		adapter := NewChatClientAdapter(format.CorePluginHooks{}.WithDefaults())
		events := make(chan format.CoreStreamEvent, 8)
		events <- format.CoreStreamEvent{Type: format.CoreEventCreated, Model: "m"}
		events <- format.CoreStreamEvent{Type: format.CoreContentBlockStarted, Index: 0, ContentBlock: &format.CoreContentBlock{Type: "text"}}
		events <- format.CoreStreamEvent{Type: format.CoreTextDelta, Index: 0, Delta: "OK"}
		events <- format.CoreStreamEvent{Type: format.CoreContentBlockDone, Index: 0}
		events <- format.CoreStreamEvent{Type: format.CoreEventCompleted, Status: "completed", Model: "m", StopReason: "end_turn", Usage: usage}
		close(events)

		request := &format.CoreRequest{Model: "m", Stream: true,
			Extensions: map[string]any{"chat": map[string]any{"include_usage": true}}}
		rendered, err := adapter.FromCoreStream(context.Background(), request, events)
		if err != nil {
			t.Fatalf("FromCoreStream: %v", err)
		}
		result, ok := rendered.(*ChatClientStreamResult)
		if !ok {
			t.Fatalf("unexpected stream result %T", rendered)
		}
		var chunks []ChatStreamChunk
		for chunk := range result.Chan() {
			chunks = append(chunks, chunk)
		}
		return chunks
	}

	absent := run(t, nil)
	for _, chunk := range absent {
		if chunk.Usage != nil || chunk.AccountingUsage != nil {
			t.Fatalf("absent usage reached a chunk: %+v", chunk)
		}
	}
	measured := run(t, &format.CoreUsage{Reported: true, Source: format.UsageProvenanceAgentPrompt})
	usageChunks := 0
	for _, chunk := range measured {
		if chunk.Usage != nil && len(chunk.Choices) == 0 {
			usageChunks++
		}
	}
	if usageChunks != 1 {
		t.Fatalf("measured zero emitted %d usage-only chunk(s), want 1", usageChunks)
	}
}
