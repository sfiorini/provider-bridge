package anthropic

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"providerbridge/internal/format"
	"providerbridge/internal/protocol/chat"
)

// TestInboundToolHistoryToChatWire reproduces the Anthropic tool-use history
// conversion through Core into the upstream chat wire format and asserts the
// message order Mistral requires (assistant tool_calls followed by exactly
// one tool message per call).
func TestInboundToolHistoryToChatWire(t *testing.T) {
	inbound := `{
		"model": "mistral/codestral-latest",
		"max_tokens": 300,
		"tools": [{"name": "get_weather", "description": "Get weather", "input_schema": {"type": "object", "properties": {"city": {"type": "string"}}}}],
		"messages": [
			{"role": "user", "content": "Weather in Rome? Use the tool."},
			{"role": "assistant", "content": [{"type": "tool_use", "id": "tu_01", "name": "get_weather", "input": {"city": "Rome"}}]},
			{"role": "user", "content": [{"type": "tool_result", "tool_use_id": "tu_01", "content": "22C sunny"}]}
		]
	}`

	req, err := ParseMessageRequest([]byte(inbound))
	if err != nil {
		t.Fatalf("ParseMessageRequest: %v", err)
	}

	client := NewAnthropicClientAdapter(format.CorePluginHooks{}.WithDefaults())
	coreReq, err := client.ToCoreRequest(context.Background(), req)
	if err != nil {
		t.Fatalf("ToCoreRequest: %v", err)
	}

	t.Logf("core messages:")
	for i, m := range coreReq.Messages {
		types := make([]string, 0, len(m.Content))
		for _, b := range m.Content {
			types = append(types, b.Type+"("+b.ToolUseID+")")
		}
		t.Logf("  [%d] role=%s blocks=%v", i, m.Role, types)
	}
	if coreReq.Messages[2].Role != "tool" {
		t.Fatalf("expected tool_result message to map to Core role tool, got %q", coreReq.Messages[2].Role)
	}

	chatAdapter := chat.NewChatProviderAdapter(0, nil, format.CorePluginHooks{}.WithDefaults())
	chatReqAny, err := chatAdapter.FromCoreRequest(context.Background(), coreReq)
	if err != nil {
		t.Fatalf("FromCoreRequest: %v", err)
	}
	chatReq := chatReqAny.(*chat.ChatRequest)

	wire, _ := json.MarshalIndent(chatReq.Messages, "", "  ")
	t.Logf("chat wire messages:\n%s", wire)

	if len(chatReq.Messages) != 3 {
		t.Fatalf("expected 3 chat messages, got %d", len(chatReq.Messages))
	}
	if chatReq.Messages[2].Role != "tool" || chatReq.Messages[2].ToolCallID != "tu_01" {
		t.Fatalf("expected role=tool with tool_call_id tu_01, got role=%q tool_call_id=%q", chatReq.Messages[2].Role, chatReq.Messages[2].ToolCallID)
	}
}

// TestToCoreRequest_ToolChoiceModeNameOnly pins the inbound tool_choice
// translation: CoreToolChoice carries Mode (+Name for forced tools) but Raw
// must stay nil. Raw is a lossless passthrough for inbounds whose clients
// already speak the OpenAI wire shape; chat-completions upstreams consume it
// verbatim, and the Anthropic shape ("type":"tool") would be rejected
// (Mistral 422).
func TestToCoreRequest_ToolChoiceModeNameOnly(t *testing.T) {
	tests := []struct {
		name     string
		choice   ToolChoice
		wantMode string
		wantName string
	}{
		{"forced tool", ToolChoice{Type: "tool", Name: "get_weather"}, "required", "get_weather"},
		{"any", ToolChoice{Type: "any"}, "any", ""},
		{"auto", ToolChoice{Type: "auto"}, "auto", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inbound := fmt.Sprintf(`{
				"model": "claude-sonnet-4-5",
				"max_tokens": 100,
				"tool_choice": {"type": %q, "name": %q},
				"messages": [{"role": "user", "content": "hi"}]
			}`, tt.choice.Type, tt.choice.Name)
			req, err := ParseMessageRequest([]byte(inbound))
			if err != nil {
				t.Fatalf("ParseMessageRequest: %v", err)
			}

			client := NewAnthropicClientAdapter(format.CorePluginHooks{}.WithDefaults())
			coreReq, err := client.ToCoreRequest(context.Background(), req)
			if err != nil {
				t.Fatalf("ToCoreRequest: %v", err)
			}

			if coreReq.ToolChoice == nil {
				t.Fatal("ToolChoice is nil")
			}
			if coreReq.ToolChoice.Mode != tt.wantMode {
				t.Errorf("Mode = %q, want %q", coreReq.ToolChoice.Mode, tt.wantMode)
			}
			if coreReq.ToolChoice.Name != tt.wantName {
				t.Errorf("Name = %q, want %q", coreReq.ToolChoice.Name, tt.wantName)
			}
			if coreReq.ToolChoice.Raw != nil {
				t.Errorf("Raw = %s, want nil (Anthropic-shaped Raw is forwarded verbatim by chat upstreams and rejected)", string(coreReq.ToolChoice.Raw))
			}
		})
	}
}

// ============================================================================
// Strict-SDK wire shape (Claude Code / @anthropic-ai/sdk zod validation)
// ============================================================================

// TestStreamEventMarshal_ContentBlockEventsAlwaysCarryIndex asserts that
// content_block_start/stop/delta SSE events always carry "index" — including
// index 0 — while non-content_block events (message_stop, ping) carry none.
func TestStreamEventMarshal_ContentBlockEventsAlwaysCarryIndex(t *testing.T) {
	start := StreamEvent{Type: "content_block_start", Index: 0, ContentBlock: &ContentBlock{Type: "text"}}
	data, err := json.Marshal(start)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"index":0`) {
		t.Errorf("content_block_start at index 0 missing \"index\":0: %s", data)
	}

	stop := StreamEvent{Type: "content_block_stop", Index: 0}
	data, err = json.Marshal(stop)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"index":0`) {
		t.Errorf("content_block_stop at index 0 missing \"index\":0: %s", data)
	}

	delta := StreamEvent{Type: "content_block_delta", Index: 0, Delta: StreamDelta{Type: "text_delta", Text: "hi"}}
	data, err = json.Marshal(delta)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"index":0`) {
		t.Errorf("content_block_delta at index 0 missing \"index\":0: %s", data)
	}

	for _, ev := range []StreamEvent{
		{Type: "message_stop"},
		{Type: "ping"},
		{Type: "message_start", Message: &MessageResponse{ID: "msg_1", Type: "message", Role: "assistant", Model: "m"}},
	} {
		data, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), `"index"`) {
			t.Errorf("%s event must not carry an index field: %s", ev.Type, data)
		}
	}
}

// TestContentBlockMarshal_TextAlwaysEmitsTextField asserts a text
// content_block_start carries "text":"" (Anthropic emits {"type":"text","text":""}).
func TestContentBlockMarshal_TextAlwaysEmitsTextField(t *testing.T) {
	data, err := json.Marshal(ContentBlock{Type: "text"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"text":""`) {
		t.Errorf("text content block must always emit the text field: %s", data)
	}
	// Thinking blocks are unchanged.
	data, err = json.Marshal(ContentBlock{Type: "thinking", Thinking: "hmm", Signature: "sig"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"thinking":"hmm"`) || strings.Contains(string(data), `"text"`) {
		t.Errorf("thinking block shape changed: %s", data)
	}
}

// TestMessageResponseMarshal_RequiredFields asserts the Message schema the
// strict SDK validates: id, type, role, content, model, stop_reason,
// stop_sequence, usage are always present.
func TestMessageResponseMarshal_RequiredFields(t *testing.T) {
	resp := MessageResponse{
		ID: "msg_1", Type: "message", Role: "assistant", Model: "mistral/zai-glm-5-3",
		Content: []ContentBlock{}, StopReason: "end_turn",
	}
	data, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"model":"mistral/zai-glm-5-3"`,
		`"stop_reason":"end_turn"`,
		`"stop_sequence":""`,
		`"content":[]`,
		`"usage"`,
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("MessageResponse missing required field %s: %s", want, data)
		}
	}
}

// TestStreamDeltaMarshal_MessageDeltaCarriesBothStopFields asserts
// message_delta deltas always carry both stop_reason and stop_sequence,
// and content deltas keep their existing shape.
func TestStreamDeltaMarshal_MessageDeltaCarriesBothStopFields(t *testing.T) {
	data, err := json.Marshal(StreamDelta{StopReason: "end_turn"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"stop_reason":"end_turn"`) {
		t.Errorf("message_delta missing stop_reason: %s", data)
	}
	if !strings.Contains(string(data), `"stop_sequence":""`) {
		t.Errorf("message_delta missing stop_sequence: %s", data)
	}

	// Content delta shapes unchanged.
	cases := []struct {
		delta StreamDelta
		want  string
	}{
		{StreamDelta{Type: "text_delta", Text: "hi"}, `"type":"text_delta","text":"hi"`},
		{StreamDelta{Type: "thinking_delta", Thinking: "hmm"}, `"type":"thinking_delta","thinking":"hmm"`},
		{StreamDelta{Type: "input_json_delta", PartialJSON: `{"a":1}`}, `"type":"input_json_delta","partial_json":"{\"a\":1}"`},
		{StreamDelta{Type: "signature_delta", Signature: "sig"}, `"type":"signature_delta","signature":"sig"`},
	}
	for _, c := range cases {
		data, err := json.Marshal(c.delta)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), c.want) {
			t.Errorf("delta %+v shape changed: %s", c.delta, data)
		}
		if strings.Contains(string(data), "stop_reason") {
			t.Errorf("content delta must not carry stop_reason: %s", data)
		}
	}
}

// TestFromCoreStream_WireShapeForStrictSDK runs a canned Core stream through
// the inbound adapter and asserts the exact SSE JSON fields the strict SDK
// requires (message_start message fields, index on content_block events,
// message_delta stop fields, no index on message_stop).
func TestFromCoreStream_WireShapeForStrictSDK(t *testing.T) {
	adapter := NewAnthropicClientAdapter(format.CorePluginHooks{}.WithDefaults())
	ci := 0
	events := make(chan format.CoreStreamEvent, 8)
	events <- format.CoreStreamEvent{Type: format.CoreEventCreated, Model: "mistral/zai-glm-5-3"}
	events <- format.CoreStreamEvent{
		Type: format.CoreContentBlockStarted, Index: 0, ChoiceIndex: &ci,
		ContentBlock: &format.CoreContentBlock{Type: "text"},
	}
	events <- format.CoreStreamEvent{Type: format.CoreTextDelta, Index: 0, ChoiceIndex: &ci, Delta: "Hello"}
	events <- format.CoreStreamEvent{Type: format.CoreContentBlockDone, Index: 0, ChoiceIndex: &ci, StopReason: "end_turn"}
	events <- format.CoreStreamEvent{
		Type: format.CoreEventCompleted, Status: "completed", ChoiceIndex: &ci,
		Usage: &format.CoreUsage{InputTokens: 5, OutputTokens: 7},
	}
	close(events)

	coreReq := &format.CoreRequest{Model: "mistral/zai-glm-5-3"}
	streamAny, err := adapter.FromCoreStream(context.Background(), coreReq, events)
	if err != nil {
		t.Fatalf("FromCoreStream: %v", err)
	}
	result, ok := streamAny.(*AnthropicStreamResult)
	if !ok {
		t.Fatalf("unexpected stream result type %T", streamAny)
	}

	var wire []string
	for ev := range result.Chan() {
		data, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		wire = append(wire, string(data))
	}

	if len(wire) < 6 {
		t.Fatalf("got %d SSE events, want at least 6: %v", len(wire), wire)
	}
	// message_start: message must carry model, content:[], stop_reason, stop_sequence.
	msgStart := wire[0]
	for _, want := range []string{
		`"type":"message_start"`,
		`"model":"mistral/zai-glm-5-3"`,
		`"content":[]`,
		`"stop_reason"`,
		`"stop_sequence"`,
	} {
		if !strings.Contains(msgStart, want) {
			t.Errorf("message_start missing %s: %s", want, msgStart)
		}
	}
	// content_block_start at index 0 with text:"".
	if !strings.Contains(wire[1], `"index":0`) || !strings.Contains(wire[1], `"text":""`) {
		t.Errorf("content_block_start wire shape wrong: %s", wire[1])
	}
	// content_block_delta carries index.
	if !strings.Contains(wire[2], `"index":0`) || !strings.Contains(wire[2], `"text":"Hello"`) {
		t.Errorf("content_block_delta wire shape wrong: %s", wire[2])
	}
	// content_block_stop carries index.
	if !strings.Contains(wire[3], `"content_block_stop"`) || !strings.Contains(wire[3], `"index":0`) {
		t.Errorf("content_block_stop wire shape wrong: %s", wire[3])
	}
	// message_delta carries both stop fields.
	msgDelta := wire[4]
	if !strings.Contains(msgDelta, `"stop_reason"`) || !strings.Contains(msgDelta, `"stop_sequence"`) {
		t.Errorf("message_delta missing stop fields: %s", msgDelta)
	}
	// message_stop carries no index.
	msgStop := wire[5]
	if !strings.Contains(msgStop, `"message_stop"`) || strings.Contains(msgStop, `"index"`) {
		t.Errorf("message_stop wire shape wrong: %s", msgStop)
	}
}

// TestFromCoreResponse_RequiredFields asserts the non-streaming inbound
// response JSON carries the fields the strict SDK Message schema requires.
func TestFromCoreResponse_RequiredFields(t *testing.T) {
	adapter := NewAnthropicClientAdapter(format.CorePluginHooks{}.WithDefaults())
	coreResp := &format.CoreResponse{
		ID:     "resp_1",
		Status: "completed",
		Model:  "mistral/zai-glm-5-3",
		Messages: []format.CoreMessage{{
			Role:    "assistant",
			Content: []format.CoreContentBlock{{Type: "text", Text: "Hello"}},
		}},
		StopReason: "end_turn",
	}
	out, err := adapter.FromCoreResponse(context.Background(), coreResp)
	if err != nil {
		t.Fatalf("FromCoreResponse: %v", err)
	}
	data, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"model":"mistral/zai-glm-5-3"`,
		`"stop_reason":"end_turn"`,
		`"stop_sequence":""`,
		`"content":[{"type":"text","text":"Hello"}]`,
	} {
		if !strings.Contains(string(data), want) {
			t.Errorf("response missing %s: %s", want, data)
		}
	}
}

// TestFromCoreStream_EmptyToolCallArgsDoneEmitsNoPartialJson mirrors a live
// Claude Code capture: the chat upstream adapter emits CoreToolCallArgsDone
// with an EMPTY Delta as a lifecycle marker after the incremental
// CoreToolCallArgsDelta events. An input_json_delta without partial_json is
// malformed for the strict SDK, so the empty marker must emit nothing.
func TestFromCoreStream_EmptyToolCallArgsDoneEmitsNoPartialJson(t *testing.T) {
	adapter := NewAnthropicClientAdapter(format.CorePluginHooks{}.WithDefaults())
	ci := 0
	events := make(chan format.CoreStreamEvent, 16)
	events <- format.CoreStreamEvent{Type: format.CoreEventCreated, Model: "mistral/zai-glm-5-3"}
	events <- format.CoreStreamEvent{
		Type: format.CoreContentBlockStarted, Index: 0, ChoiceIndex: &ci,
		ContentBlock: &format.CoreContentBlock{Type: "text"},
	}
	events <- format.CoreStreamEvent{Type: format.CoreContentBlockDone, Index: 0, ChoiceIndex: &ci}
	events <- format.CoreStreamEvent{
		Type: format.CoreContentBlockStarted, Index: 1, ChoiceIndex: &ci,
		ContentBlock: &format.CoreContentBlock{Type: "reasoning"},
	}
	events <- format.CoreStreamEvent{Type: format.CoreTextDelta, Index: 1, ChoiceIndex: &ci, Delta: "thinking"}
	events <- format.CoreStreamEvent{
		Type: format.CoreContentBlockStarted, Index: 2, ChoiceIndex: &ci,
		ContentBlock: &format.CoreContentBlock{Type: "tool_use", ToolUseID: "tu_1", ToolName: "bash"},
	}
	events <- format.CoreStreamEvent{Type: format.CoreToolCallArgsDelta, Index: 2, ChoiceIndex: &ci, Delta: `{"cmd`}
	events <- format.CoreStreamEvent{Type: format.CoreToolCallArgsDelta, Index: 2, ChoiceIndex: &ci, Delta: `":"ls"}`}
	events <- format.CoreStreamEvent{Type: format.CoreContentBlockDone, Index: 1, ChoiceIndex: &ci}
	// Empty lifecycle marker — the args were already streamed via deltas.
	events <- format.CoreStreamEvent{Type: format.CoreToolCallArgsDone, Index: 2, ChoiceIndex: &ci, Delta: ""}
	events <- format.CoreStreamEvent{Type: format.CoreContentBlockDone, Index: 2, ChoiceIndex: &ci, StopReason: "tool_use"}
	events <- format.CoreStreamEvent{Type: format.CoreEventCompleted, Status: "completed", ChoiceIndex: &ci}
	close(events)

	coreReq := &format.CoreRequest{Model: "mistral/zai-glm-5-3"}
	streamAny, err := adapter.FromCoreStream(context.Background(), coreReq, events)
	if err != nil {
		t.Fatalf("FromCoreStream: %v", err)
	}
	result, ok := streamAny.(*AnthropicStreamResult)
	if !ok {
		t.Fatalf("unexpected stream result type %T", streamAny)
	}

	var wire []string
	for ev := range result.Chan() {
		data, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		wire = append(wire, string(data))
	}

	for _, w := range wire {
		if strings.Contains(w, `"input_json_delta"`) && !strings.Contains(w, `"partial_json"`) {
			t.Errorf("emitted malformed input_json_delta without partial_json: %s", w)
		}
	}
	var argsDeltas int
	for _, w := range wire {
		if strings.Contains(w, `"partial_json":"{\"cmd"`) || strings.Contains(w, `"partial_json":"\":\"ls\"}"`) {
			argsDeltas++
		}
	}
	if argsDeltas != 2 {
		t.Errorf("expected both real args deltas on the wire, got %d; wire: %v", argsDeltas, wire)
	}
}

// TestFromCoreResponse_AbsentUsageIsNull pins the absence rule on the Messages
// wire: a Core response no verified source measured renders `"usage": null`
// instead of a fabricated all-zero measurement, while a reported all-zero
// measurement keeps the usage object.
func TestFromCoreResponse_AbsentUsageIsNull(t *testing.T) {
	adapter := NewAnthropicClientAdapter(format.CorePluginHooks{}.WithDefaults())
	base := &format.CoreResponse{
		ID: "resp_1", Status: "completed", Model: "m",
		Messages:   []format.CoreMessage{{Role: "assistant", Content: []format.CoreContentBlock{{Type: "text", Text: "hi"}}}},
		StopReason: "end_turn",
	}
	cases := []struct {
		name      string
		usage     format.CoreUsage
		wantNull  bool
		wantUsage bool
		// wantCounts is the rendered input_tokens, empty for a measured zero.
		wantCounts string
	}{
		{name: "absent", usage: format.CoreUsage{}, wantNull: true},
		// A measured all-zero report stays a measurement: a usage OBJECT (the
		// zero fields are omitempty), never null.
		{name: "measured zero", usage: format.CoreUsage{Reported: true, Source: format.UsageProvenanceUpstream}, wantUsage: true},
		{name: "measured", usage: format.CoreUsage{InputTokens: 5, OutputTokens: 2, Reported: true, Source: format.UsageProvenanceUpstream}, wantUsage: true, wantCounts: `"input_tokens":5`},
	}
	for _, testCase := range cases {
		testCase := testCase
		t.Run(testCase.name, func(t *testing.T) {
			response := *base
			response.Usage = testCase.usage
			out, err := adapter.FromCoreResponse(context.Background(), &response)
			if err != nil {
				t.Fatalf("FromCoreResponse: %v", err)
			}
			data, err := json.Marshal(out)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			if testCase.wantNull && !strings.Contains(string(data), `"usage":null`) {
				t.Fatalf("absent usage did not render as null: %s", data)
			}
			if testCase.wantUsage {
				if strings.Contains(string(data), `"usage":null`) {
					t.Fatalf("a measured usage rendered as null: %s", data)
				}
				if !strings.Contains(string(data), `"usage":{`) {
					t.Fatalf("a measured usage rendered no usage object: %s", data)
				}
				if testCase.wantCounts != "" && !strings.Contains(string(data), testCase.wantCounts) {
					t.Fatalf("the measured counts are missing (%s): %s", testCase.wantCounts, data)
				}
			}
		})
	}
}

// TestFromCoreStream_AbsentUsageLeavesUsageOffTheStream proves the streaming
// half: with no verified Core usage the message_start usage is null and the
// message_delta carries no usage object at all (never a measured zero).
func TestFromCoreStream_AbsentUsageLeavesUsageOffTheStream(t *testing.T) {
	adapter := NewAnthropicClientAdapter(format.CorePluginHooks{}.WithDefaults())
	render := func(usage *format.CoreUsage) []string {
		events := make(chan format.CoreStreamEvent, 8)
		events <- format.CoreStreamEvent{Type: format.CoreEventCreated, Model: "m"}
		events <- format.CoreStreamEvent{Type: format.CoreContentBlockStarted, Index: 0,
			ContentBlock: &format.CoreContentBlock{Type: "text"}}
		events <- format.CoreStreamEvent{Type: format.CoreTextDelta, Index: 0, Delta: "hi"}
		events <- format.CoreStreamEvent{Type: format.CoreContentBlockDone, Index: 0}
		events <- format.CoreStreamEvent{Type: format.CoreEventCompleted, Status: "completed", StopReason: "end_turn", Usage: usage}
		close(events)
		streamAny, err := adapter.FromCoreStream(context.Background(), &format.CoreRequest{Model: "m"}, events)
		if err != nil {
			t.Fatalf("FromCoreStream: %v", err)
		}
		result, ok := streamAny.(*AnthropicStreamResult)
		if !ok {
			t.Fatalf("unexpected stream result type %T", streamAny)
		}
		var wire []string
		for ev := range result.Chan() {
			data, err := json.Marshal(ev)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			wire = append(wire, string(data))
		}
		return wire
	}

	absent := render(nil)
	if !strings.Contains(absent[0], `"usage":null`) {
		t.Fatalf("message_start usage was not null for absent usage: %s", absent[0])
	}
	var delta string
	for _, frame := range absent {
		if strings.Contains(frame, `"type":"message_delta"`) {
			delta = frame
		}
	}
	if delta == "" {
		t.Fatalf("no message_delta frame: %v", absent)
	}
	if strings.Contains(delta, `"usage"`) {
		t.Fatalf("absent usage produced a usage object on message_delta: %s", delta)
	}

	measured := render(&format.CoreUsage{InputTokens: 5, OutputTokens: 2, Reported: true, Source: format.UsageProvenanceUpstream})
	for _, frame := range measured {
		if strings.Contains(frame, `"type":"message_delta"`) {
			if !strings.Contains(frame, `"output_tokens":2`) {
				t.Fatalf("a measured report lost its counts on message_delta: %s", frame)
			}
			return
		}
	}
	t.Fatalf("no message_delta frame with a measured report: %v", measured)
}
