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

// TestFromCoreResponse_UsageObjectIsAlwaysPresent pins the required-shape rule
// on the collected Messages wire: the strict SDK Message schema requires a usage
// object, so a Core response no verified source measured renders the required
// integers as zeros (an estimate) while a reported all-zero measurement stays a
// measurement with the same shape.
func TestFromCoreResponse_UsageObjectIsAlwaysPresent(t *testing.T) {
	adapter := NewAnthropicClientAdapter(format.CorePluginHooks{}.WithDefaults())
	base := &format.CoreResponse{
		ID: "resp_1", Status: "completed", Model: "m",
		Messages:   []format.CoreMessage{{Role: "assistant", Content: []format.CoreContentBlock{{Type: "text", Text: "hi"}}}},
		StopReason: "end_turn",
	}
	cases := []struct {
		name  string
		usage format.CoreUsage
		// wantCounts is a rendered count fragment, empty for a measured zero.
		wantCounts string
	}{
		// An absent report still renders a schema-valid usage object; the
		// required integers are the estimate the SDK schema demands.
		{name: "absent", usage: format.CoreUsage{}},
		// A measured all-zero report stays a measurement with the same shape.
		{name: "measured zero", usage: format.CoreUsage{Reported: true, Source: format.UsageProvenanceUpstream}},
		{name: "measured", usage: format.CoreUsage{InputTokens: 5, OutputTokens: 2, Reported: true, Source: format.UsageProvenanceUpstream}, wantCounts: `"input_tokens":5`},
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
			if strings.Contains(string(data), `"usage":null`) {
				t.Fatalf("usage rendered as null: %s", data)
			}
			if !strings.Contains(string(data), `"usage":{`) {
				t.Fatalf("no schema-valid usage object was rendered: %s", data)
			}
			if testCase.wantCounts != "" && !strings.Contains(string(data), testCase.wantCounts) {
				t.Fatalf("the measured counts are missing (%s): %s", testCase.wantCounts, data)
			}
		})
	}
}

// renderCoreStream marshals every emitted Anthropic frame of one canned Core
// stream to JSON, in order.
func renderCoreStream(t *testing.T, events ...format.CoreStreamEvent) ([]string, *AnthropicStreamResult) {
	t.Helper()
	adapter := NewAnthropicClientAdapter(format.CorePluginHooks{}.WithDefaults())
	ch := make(chan format.CoreStreamEvent, len(events))
	for _, event := range events {
		ch <- event
	}
	close(ch)
	streamAny, err := adapter.FromCoreStream(context.Background(), &format.CoreRequest{Model: "m"}, ch)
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
	return wire, result
}

// frameOfType returns the last frame whose JSON type is want.
func frameOfType(wire []string, want string) string {
	found := ""
	for _, frame := range wire {
		if strings.Contains(frame, `"type":"`+want+`"`) {
			found = frame
		}
	}
	return found
}

// requireUsageObject asserts a frame carries a usage OBJECT with the integers
// the official SDK schema requires. A missing usage, a null usage, or an object
// without the required integer field is a strict-SDK parse failure, not a
// cosmetic difference: message_start requires input_tokens AND output_tokens,
// message_delta requires output_tokens. The usage of message_start lives on the
// nested message object; every other event carries it at the top level.
func requireUsageObject(t *testing.T, frame string, where string, required ...string) {
	t.Helper()
	var raw json.RawMessage
	if where == "message_start" {
		var probe struct {
			Message struct {
				Usage json.RawMessage `json:"usage"`
			} `json:"message"`
		}
		if err := json.Unmarshal([]byte(frame), &probe); err != nil {
			t.Fatalf("%s frame is not JSON: %v (%s)", where, err, frame)
		}
		raw = probe.Message.Usage
	} else {
		var probe struct {
			Usage json.RawMessage `json:"usage"`
		}
		if err := json.Unmarshal([]byte(frame), &probe); err != nil {
			t.Fatalf("%s frame is not JSON: %v (%s)", where, err, frame)
		}
		raw = probe.Usage
	}
	trimmed := strings.TrimSpace(string(raw))
	if len(trimmed) == 0 {
		t.Fatalf("%s carries no usage object; the strict SDK schema requires one: %s", where, frame)
	}
	if trimmed == "null" {
		t.Fatalf("%s renders usage as null; the strict SDK schema requires a usage object: %s", where, frame)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("%s usage is not an object: %v (%s)", where, err, frame)
	}
	for _, field := range required {
		raw, ok := fields[field]
		if !ok {
			t.Fatalf("%s usage has no %q; the strict SDK schema requires it: %s", where, field, frame)
		}
		var count int
		if err := json.Unmarshal(raw, &count); err != nil {
			t.Fatalf("%s usage.%s is not an integer: %v (%s)", where, field, err, frame)
		}
	}
}

// TestFromCoreStream_AbsentUsageStillCarriesSchemaValidUsageObjects pins the
// required-shape rule: a verified source that measured nothing is still rendered
// as a schema-valid usage OBJECT (required integers present), never as null and
// never with the field missing. The estimate is tracked separately — it is not a
// measurement — so billing must not read it as one.
func TestFromCoreStream_AbsentUsageStillCarriesSchemaValidUsageObjects(t *testing.T) {
	wire, result := renderCoreStream(t,
		format.CoreStreamEvent{Type: format.CoreEventCreated, Model: "m"},
		format.CoreStreamEvent{Type: format.CoreContentBlockStarted, Index: 0, ContentBlock: &format.CoreContentBlock{Type: "text"}},
		format.CoreStreamEvent{Type: format.CoreTextDelta, Index: 0, Delta: "hi"},
		format.CoreStreamEvent{Type: format.CoreContentBlockDone, Index: 0},
		format.CoreStreamEvent{Type: format.CoreEventCompleted, Status: "completed", StopReason: "end_turn"},
	)

	requireUsageObject(t, frameOfType(wire, "message_start"), "message_start", "input_tokens", "output_tokens")
	requireUsageObject(t, frameOfType(wire, "message_delta"), "message_delta", "output_tokens")

	// The absent report must not become a measurement: estimates are tracked
	// separately from billed usage.
	if usage := result.FinalUsage(); usage.Reported {
		t.Fatalf("an absent upstream report became a measured usage: %+v", usage)
	}
}

// TestFromCoreStream_CarriesUpstreamStartCounts proves the upstream's own
// message_start input count reaches the consumer's message_start instead of being
// dropped until the end of the stream.
func TestFromCoreStream_CarriesUpstreamStartCounts(t *testing.T) {
	start := &format.CoreUsage{InputTokens: 42, Reported: true, Source: format.UsageProvenanceUpstream}
	wire, _ := renderCoreStream(t,
		format.CoreStreamEvent{Type: format.CoreEventCreated, Model: "m", Usage: start},
		format.CoreStreamEvent{Type: format.CoreContentBlockStarted, Index: 0, ContentBlock: &format.CoreContentBlock{Type: "text"}},
		format.CoreStreamEvent{Type: format.CoreTextDelta, Index: 0, Delta: "hi"},
		format.CoreStreamEvent{Type: format.CoreContentBlockDone, Index: 0},
		format.CoreStreamEvent{Type: format.CoreEventCompleted, Status: "completed", StopReason: "end_turn",
			Usage: &format.CoreUsage{InputTokens: 42, OutputTokens: 7, Reported: true, Source: format.UsageProvenanceUpstream}},
	)

	startFrame := frameOfType(wire, "message_start")
	requireUsageObject(t, startFrame, "message_start", "input_tokens", "output_tokens")
	if !strings.Contains(startFrame, `"input_tokens":42`) {
		t.Fatalf("message_start lost the upstream input count: %s", startFrame)
	}
	deltaFrame := frameOfType(wire, "message_delta")
	requireUsageObject(t, deltaFrame, "message_delta", "output_tokens")
	if !strings.Contains(deltaFrame, `"output_tokens":7`) {
		t.Fatalf("message_delta lost the measured output count: %s", deltaFrame)
	}
	if !strings.Contains(deltaFrame, `"input_tokens":42`) {
		t.Fatalf("message_delta lost the upstream input count: %s", deltaFrame)
	}
}

// TestFromCoreStream_CachedInputsAreSplitForTheWire proves a Core report that
// folded cache reads into its total input is rendered the way Anthropic splits
// it: input_tokens is the fresh count and cache_read_input_tokens the cache hit.
func TestFromCoreStream_CachedInputsAreSplitForTheWire(t *testing.T) {
	wire, _ := renderCoreStream(t,
		format.CoreStreamEvent{Type: format.CoreEventCreated, Model: "m",
			Usage: &format.CoreUsage{InputTokens: 100, CachedInputTokens: 60, Reported: true, Source: format.UsageProvenanceUpstream}},
		format.CoreStreamEvent{Type: format.CoreEventCompleted, Status: "completed", StopReason: "end_turn",
			Usage: &format.CoreUsage{InputTokens: 100, CachedInputTokens: 60, OutputTokens: 5, Reported: true, Source: format.UsageProvenanceUpstream}},
	)
	startFrame := frameOfType(wire, "message_start")
	if !strings.Contains(startFrame, `"input_tokens":40`) || !strings.Contains(startFrame, `"cache_read_input_tokens":60`) {
		t.Fatalf("message_start did not split cached input: %s", startFrame)
	}
}

// TestFromCoreResponse_AbsentUsageIsASchemaValidObject pins the same rule on the
// collected response: the strict SDK Message schema requires a usage object, so
// an unmeasured response carries zeros rather than null while remaining an
// estimate for accounting.
func TestFromCoreResponse_AbsentUsageIsASchemaValidObject(t *testing.T) {
	adapter := NewAnthropicClientAdapter(format.CorePluginHooks{}.WithDefaults())
	out, err := adapter.FromCoreResponse(context.Background(), &format.CoreResponse{
		ID: "resp_1", Status: "completed", Model: "m",
		Messages:   []format.CoreMessage{{Role: "assistant", Content: []format.CoreContentBlock{{Type: "text", Text: "hi"}}}},
		StopReason: "end_turn",
	})
	if err != nil {
		t.Fatalf("FromCoreResponse: %v", err)
	}
	data, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	requireUsageObject(t, string(data), "collected message", "input_tokens", "output_tokens")
}

// TestStrictSDKAnthropicStreamShape validates EVERY emitted frame against the
// official SDK event schemas: each event type's required fields are present with
// the wire types the strict decoders demand, and no usage is null or missing.
func TestStrictSDKAnthropicStreamShape(t *testing.T) {
	cases := []struct {
		name   string
		create *format.CoreUsage
		final  *format.CoreUsage
	}{
		{name: "absent usage"},
		{name: "measured usage", final: &format.CoreUsage{InputTokens: 5, OutputTokens: 2, Reported: true, Source: format.UsageProvenanceUpstream}},
		{name: "start counts only", create: &format.CoreUsage{InputTokens: 9, Reported: true, Source: format.UsageProvenanceUpstream}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wire, _ := renderCoreStream(t,
				format.CoreStreamEvent{Type: format.CoreEventCreated, Model: "m", Usage: tc.create},
				format.CoreStreamEvent{Type: format.CoreContentBlockStarted, Index: 0, ContentBlock: &format.CoreContentBlock{Type: "text"}},
				format.CoreStreamEvent{Type: format.CoreTextDelta, Index: 0, Delta: "hi"},
				format.CoreStreamEvent{Type: format.CoreContentBlockDone, Index: 0},
				format.CoreStreamEvent{Type: format.CoreEventCompleted, Status: "completed", StopReason: "end_turn", Usage: tc.final},
			)
			validateStrictAnthropicFrames(t, wire)
		})
	}
}

// SDK wire contract mirror.
//
// These are the decode rules of the official Anthropic Go SDK's generated stream
// union (github.com/anthropics/anthropic-sdk-go, RawMessageStreamEventUnion) and
// its Message / MessageUsage / ContentBlock / delta unions. The real package is
// not a dependency of this module (it would drag AWS/OpenTelemetry modules into a
// deliberately small gateway), so the rules are mirrored here, including the
// failure modes: the SDK switches on `type`, decodes the matching variant, and
// silently produces NOTHING for an unknown type, a missing required field or a
// null where an object is required. A stream that trips any of these is one a
// strict client cannot consume.
var (
	sdkStreamEventTypes = map[string]bool{
		"message_start": true, "message_delta": true, "message_stop": true,
		"content_block_start": true, "content_block_delta": true, "content_block_stop": true,
		"ping": true,
	}
	sdkBlockTypes = map[string]bool{
		"text": true, "thinking": true, "tool_use": true,
	}
	sdkDeltaBlockTypes = map[string]string{
		"text_delta":       "text",
		"thinking_delta":   "thinking",
		"signature_delta":  "thinking",
		"input_json_delta": "tool_use",
		"citations_delta":  "text",
	}
	sdkMessageFields = []string{"id", "type", "role", "model", "content", "stop_reason", "stop_sequence", "usage"}
)

// validateStrictAnthropicFrames decodes one stream the way the official SDK would
// and fails on anything its generated types cannot consume.
func validateStrictAnthropicFrames(t *testing.T, wire []string) {
	t.Helper()
	if problem := strictAnthropicStreamProblem(wire); problem != "" {
		t.Fatalf("%s", problem)
	}
}

// strictAnthropicStreamProblem reports the first reason the official SDK could not
// decode this stream, or "" when it is decodable. It returns a reason (instead of
// failing) so the negative self-tests can assert the exact violation.
func strictAnthropicStreamProblem(wire []string) string {
	if len(wire) == 0 {
		return "stream produced no frames"
	}
	started := false
	deltaWithStop := 0
	stopped := 0
	blockTypes := map[int]string{}
	openBlocks := map[int]bool{}
	for i, frame := range wire {
		var envelope struct {
			Type  string          `json:"type"`
			Index *int            `json:"index"`
			Delta json.RawMessage `json:"delta"`
		}
		if err := json.Unmarshal([]byte(frame), &envelope); err != nil {
			return fmt.Sprintf("frame %d is not JSON: %v (%s)", i, err, frame)
		}
		if !sdkStreamEventTypes[envelope.Type] {
			// The SDK's AsAny() leaves an empty variant for an unknown type: the
			// client sees no event at all, so the stream stalls silently.
			return fmt.Sprintf("frame %d has type %q, which the SDK stream union does not decode: %s", i, envelope.Type, frame)
		}
		if stopped > 0 {
			return fmt.Sprintf("frame %d follows message_stop: nothing may follow the terminal: %s", i, frame)
		}
		if !started && envelope.Type != "message_start" {
			return fmt.Sprintf("frame %d is %q before message_start: the SDK state machine starts with message_start: %s",
				i, envelope.Type, frame)
		}
		switch envelope.Type {
		case "message_start":
			if i != 0 {
				return fmt.Sprintf("frame %d repeats message_start: exactly one opens the stream: %v", i, wire)
			}
			var start struct {
				Message map[string]json.RawMessage `json:"message"`
			}
			if err := json.Unmarshal([]byte(frame), &start); err != nil || start.Message == nil {
				return fmt.Sprintf("frame %d message_start is malformed: %v (%s)", i, err, frame)
			}
			for _, field := range sdkMessageFields {
				if _, ok := start.Message[field]; !ok {
					return fmt.Sprintf("message_start.message has no %q; the SDK Message schema requires it: %s", field, frame)
				}
			}
			var role string
			if rawRole, ok := start.Message["role"]; !ok || json.Unmarshal(rawRole, &role) != nil || role != "assistant" {
				return fmt.Sprintf("message_start.message.role = %v, want assistant: %s", start.Message["role"], frame)
			}
			var content []any
			if err := json.Unmarshal(start.Message["content"], &content); err != nil {
				return fmt.Sprintf("message_start.message.content is not an array: %s", frame)
			}
			if problem := usageObjectProblem(start.Message["usage"], "message_start.message.usage", "input_tokens", "output_tokens"); problem != "" {
				return problem + ": " + frame
			}
			started = true
		case "content_block_start":
			if envelope.Index == nil {
				return fmt.Sprintf("content_block_start has no index: %s", frame)
			}
			var block struct {
				ContentBlock map[string]any `json:"content_block"`
			}
			if err := json.Unmarshal([]byte(frame), &block); err != nil || block.ContentBlock == nil {
				return fmt.Sprintf("content_block_start carries no content_block: %s", frame)
			}
			kind, _ := block.ContentBlock["type"].(string)
			if !sdkBlockTypes[kind] {
				return fmt.Sprintf("content_block_start content_block.type = %q, which the SDK block union does not decode: %s", kind, frame)
			}
			// The SDK's per-block structs require their discriminator payload.
			switch kind {
			case "text":
				if _, ok := block.ContentBlock["text"].(string); !ok {
					return fmt.Sprintf("content_block_start text block has no text string: %s", frame)
				}
			case "thinking":
				if _, ok := block.ContentBlock["thinking"].(string); !ok {
					return fmt.Sprintf("content_block_start thinking block has no thinking string: %s", frame)
				}
			case "tool_use":
				if _, ok := block.ContentBlock["id"].(string); !ok {
					return fmt.Sprintf("content_block_start tool_use block has no id: %s", frame)
				}
				if _, ok := block.ContentBlock["name"].(string); !ok {
					return fmt.Sprintf("content_block_start tool_use block has no name: %s", frame)
				}
				if _, ok := block.ContentBlock["input"].(map[string]any); !ok {
					return fmt.Sprintf("content_block_start tool_use block has no input object: %s", frame)
				}
			}
			blockTypes[*envelope.Index] = kind
			openBlocks[*envelope.Index] = true
		case "content_block_delta":
			if envelope.Index == nil {
				return fmt.Sprintf("content_block_delta has no index: %s", frame)
			}
			var delta struct {
				Delta map[string]any `json:"delta"`
			}
			if err := json.Unmarshal([]byte(frame), &delta); err != nil || delta.Delta == nil {
				return fmt.Sprintf("content_block_delta carries no delta: %s", frame)
			}
			kind, _ := delta.Delta["type"].(string)
			wantBlock, ok := sdkDeltaBlockTypes[kind]
			if !ok {
				return fmt.Sprintf("content_block_delta delta.type = %q, which the SDK delta union does not decode: %s", kind, frame)
			}
			if !openBlocks[*envelope.Index] {
				return fmt.Sprintf("content_block_delta for index %d, which no content_block_start opened: %v", *envelope.Index, wire)
			}
			if got := blockTypes[*envelope.Index]; got != wantBlock {
				return fmt.Sprintf("content_block_delta %q on a %q block: the SDK decodes the delta against the block kind: %s",
					kind, got, frame)
			}
		case "content_block_stop":
			if envelope.Index == nil {
				return fmt.Sprintf("content_block_stop has no index: %s", frame)
			}
			if !openBlocks[*envelope.Index] {
				return fmt.Sprintf("content_block_stop for index %d, which no content_block_start opened: %v", *envelope.Index, wire)
			}
			delete(openBlocks, *envelope.Index)
		case "message_delta":
			var delta struct {
				Delta map[string]json.RawMessage `json:"delta"`
			}
			if err := json.Unmarshal([]byte(frame), &delta); err != nil || delta.Delta == nil {
				return fmt.Sprintf("message_delta is malformed: %v (%s)", i, frame)
			}
			for _, field := range []string{"stop_reason", "stop_sequence"} {
				if _, ok := delta.Delta[field]; !ok {
					return fmt.Sprintf("message_delta.delta has no %q: %s", field, frame)
				}
			}
			deltaWithStop++
			var deltaEnvelope struct {
				Usage json.RawMessage `json:"usage"`
			}
			if err := json.Unmarshal([]byte(frame), &deltaEnvelope); err != nil {
				return fmt.Sprintf("message_delta is malformed: %v (%s)", i, frame)
			}
			if problem := usageObjectProblem(deltaEnvelope.Usage, "message_delta.usage", "output_tokens"); problem != "" {
				return problem + ": " + frame
			}
		case "message_stop":
			stopped++
			if stopped > 1 {
				return fmt.Sprintf("stream emitted a second message_stop (frame %d): %v", i, wire)
			}
			if deltaWithStop == 0 {
				return fmt.Sprintf("message_stop arrived before any message_delta: %v", wire)
			}
			if len(openBlocks) != 0 {
				return fmt.Sprintf("message_stop arrived with %d content block(s) still open: %v", len(openBlocks), wire)
			}
		case "ping":
		}
	}
	if stopped != 1 {
		return fmt.Sprintf("stream produced %d message_stop frames, want exactly 1: %v", stopped, wire)
	}
	if deltaWithStop != 1 {
		return fmt.Sprintf("stream produced %d message_delta frames, want exactly 1: %v", deltaWithStop, wire)
	}
	return ""
}

// usageObjectProblem reports the first reason a usage value is not the object the
// SDK decodes: absent, null, non-object, or missing/non-integer required counts.
func usageObjectProblem(raw json.RawMessage, where string, required ...string) string {
	trimmed := strings.TrimSpace(string(raw))
	if len(trimmed) == 0 {
		return where + " carries no usage object; the strict SDK schema requires one"
	}
	if trimmed == "null" {
		return where + " renders usage as null; the strict SDK schema requires a usage object"
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return fmt.Sprintf("%s usage is not an object: %v", where, err)
	}
	for _, field := range required {
		fieldRaw, ok := fields[field]
		if !ok {
			return fmt.Sprintf("%s usage has no %q; the strict SDK schema requires it", where, field)
		}
		var count int
		if err := json.Unmarshal(fieldRaw, &count); err != nil {
			return fmt.Sprintf("%s usage.%s is not an integer: %v", where, field, err)
		}
	}
	return ""
}

// TestStrictSDKAnthropicStreamRejectsMalformedFrames is the negative half of the
// SDK-contract mirror: each mutation is a stream the official SDK's generated
// types cannot consume, so the validator must reject it WITH a reason. A validator
// that cannot fail would prove nothing about the positive cases.
func TestStrictSDKAnthropicStreamRejectsMalformedFrames(t *testing.T) {
	wire, _ := renderCoreStream(t,
		format.CoreStreamEvent{Type: format.CoreEventCreated, Model: "m"},
		format.CoreStreamEvent{Type: format.CoreContentBlockStarted, Index: 0, ContentBlock: &format.CoreContentBlock{Type: "text"}},
		format.CoreStreamEvent{Type: format.CoreTextDelta, Index: 0, Delta: "hi"},
		format.CoreStreamEvent{Type: format.CoreContentBlockDone, Index: 0},
		format.CoreStreamEvent{Type: format.CoreEventCompleted, Status: "completed", StopReason: "end_turn"},
	)
	if problem := strictAnthropicStreamProblem(wire); problem != "" {
		t.Fatalf("canonical stream rejected: %s", problem)
	}

	// editFrames re-encodes every frame whose type is want after edit, so a
	// mutation changes the DECODED shape rather than one exact byte sequence.
	editFrames := func(frames []string, want string, edit func(map[string]any)) []string {
		out := make([]string, 0, len(frames))
		for _, frame := range frames {
			var payload map[string]any
			if err := json.Unmarshal([]byte(frame), &payload); err != nil {
				t.Fatalf("decode frame: %v", err)
			}
			if payload["type"] == want {
				edit(payload)
				encoded, err := json.Marshal(payload)
				if err != nil {
					t.Fatalf("encode frame: %v", err)
				}
				frame = string(encoded)
			}
			out = append(out, frame)
		}
		return out
	}

	mutate := func(name string, mutated []string, want string) {
		t.Helper()
		problem := strictAnthropicStreamProblem(mutated)
		if problem == "" {
			t.Fatalf("%s: a stream the SDK cannot decode was accepted", name)
		}
		if !strings.Contains(problem, want) {
			t.Fatalf("%s: problem %q does not name %q", name, problem, want)
		}
	}

	mutate("delta usage without output_tokens",
		editFrames(wire, "message_delta", func(payload map[string]any) {
			usage, _ := payload["usage"].(map[string]any)
			if usage == nil {
				usage = map[string]any{}
			}
			delete(usage, "output_tokens")
			usage["input_tokens"] = float64(0)
			payload["usage"] = usage
		}), "output_tokens")

	mutate("null start usage",
		editFrames(wire, "message_start", func(payload map[string]any) {
			if message, ok := payload["message"].(map[string]any); ok {
				message["usage"] = nil
			}
		}), "null")

	mutate("unknown event type",
		editFrames(wire, "content_block_stop", func(payload map[string]any) { payload["type"] = "content_block_stop_v2" }),
		"does not decode")

	mutate("delta on a block that was never opened",
		editFrames(wire, "content_block_delta", func(payload map[string]any) { payload["index"] = float64(3) }),
		"no content_block_start opened")

	mutate("text delta on a thinking block", func() []string {
		frames := editFrames(wire, "content_block_start", func(payload map[string]any) {
			payload["content_block"] = map[string]any{"type": "thinking", "thinking": ""}
		})
		return frames
	}(), "on a \"thinking\" block")

	mutate("message_stop before the delta", func() []string {
		var stops, rest []string
		for _, frame := range wire {
			if strings.Contains(frame, `"message_stop"`) {
				stops = append(stops, frame)
				continue
			}
			rest = append(rest, frame)
		}
		return append(append([]string{}, rest[0]), append(stops, rest[1:]...)...)
	}(), "before any message_delta")

	mutate("block left open at message_stop", func() []string {
		var out []string
		for _, frame := range wire {
			if strings.Contains(frame, `"content_block_stop"`) {
				continue
			}
			out = append(out, frame)
		}
		return out
	}(), "still open")
}

// TestFromCoreStream_MergesStartInputIntoOutputOnlyDelta proves the message_delta
// usage keeps the prompt count message_start already measured. An Anthropic
// upstream's delta reports OUTPUT tokens only, so rendering the delta from its own
// report alone would make the last usage object a client sees claim a zero-token
// prompt.
func TestFromCoreStream_MergesStartInputIntoOutputOnlyDelta(t *testing.T) {
	start := &format.CoreUsage{InputTokens: 42, Reported: true, Source: format.UsageProvenanceUpstream}
	wire, _ := renderCoreStream(t,
		format.CoreStreamEvent{Type: format.CoreEventCreated, Model: "m", Usage: start},
		format.CoreStreamEvent{Type: format.CoreContentBlockStarted, Index: 0, ContentBlock: &format.CoreContentBlock{Type: "text"}},
		format.CoreStreamEvent{Type: format.CoreTextDelta, Index: 0, Delta: "hi"},
		format.CoreStreamEvent{Type: format.CoreContentBlockDone, Index: 0},
		format.CoreStreamEvent{Type: format.CoreEventCompleted, Status: "completed", StopReason: "end_turn",
			Usage: &format.CoreUsage{OutputTokens: 7, Reported: true, Source: format.UsageProvenanceUpstream}},
	)
	delta := frameOfType(wire, "message_delta")
	for _, want := range []string{`"input_tokens":42`, `"output_tokens":7`} {
		if !strings.Contains(delta, want) {
			t.Fatalf("message_delta lost %s from the merged measurement: %s", want, delta)
		}
	}

	// A delta report that measured the prompt itself wins over the opening count.
	wire, _ = renderCoreStream(t,
		format.CoreStreamEvent{Type: format.CoreEventCreated, Model: "m", Usage: start},
		format.CoreStreamEvent{Type: format.CoreContentBlockStarted, Index: 0, ContentBlock: &format.CoreContentBlock{Type: "text"}},
		format.CoreStreamEvent{Type: format.CoreTextDelta, Index: 0, Delta: "hi"},
		format.CoreStreamEvent{Type: format.CoreContentBlockDone, Index: 0},
		format.CoreStreamEvent{Type: format.CoreEventCompleted, Status: "completed", StopReason: "end_turn",
			Usage: &format.CoreUsage{InputTokens: 50, OutputTokens: 7, Reported: true, Source: format.UsageProvenanceUpstream}},
	)
	if delta := frameOfType(wire, "message_delta"); !strings.Contains(delta, `"input_tokens":50`) {
		t.Fatalf("message_delta ignored the measured delta input count: %s", delta)
	}
}

// TestUsageNullIsAbsence proves an explicit `"usage": null` is ABSENT usage, not a
// measured all-zero report: encoding/json routes null through UnmarshalJSON, and
// treating that as a report would bill an unmeasured turn as zero tokens.
func TestUsageNullIsAbsence(t *testing.T) {
	var response MessageResponse
	body := `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[],"stop_reason":"end_turn","stop_sequence":"","usage":null}`
	if err := json.Unmarshal([]byte(body), &response); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if response.Usage.Reported {
		t.Fatalf("a null usage was decoded as a measurement: %+v", response.Usage)
	}
	if response.Usage.InputTokens != 0 || response.Usage.OutputTokens != 0 {
		t.Fatalf("a null usage fabricated counts: %+v", response.Usage)
	}

	// A real object is still a report, including one that measured zeros.
	if err := json.Unmarshal([]byte(`{"usage":{"input_tokens":0,"output_tokens":0}}`), &response); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !response.Usage.Reported {
		t.Fatalf("a measured all-zero usage object stopped being reported: %+v", response.Usage)
	}
}
