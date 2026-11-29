package openai_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"providerbridge/internal/format"
	"providerbridge/internal/protocol/openai"
)

func TestToCoreRequest_BasicText(t *testing.T) {
	adapter := openai.NewOpenAIAdapter(format.CorePluginHooks{})

	req := &openai.ResponsesRequest{
		Model: "gpt-4o",
		Input: json.RawMessage(`"hello"`),
	}

	result, err := adapter.ToCoreRequest(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}

	if result.Model != "gpt-4o" {
		t.Errorf("Model = %q", result.Model)
	}
	if len(result.Messages) != 1 {
		t.Fatalf("got %d messages", len(result.Messages))
	}
	if result.Messages[0].Role != "user" {
		t.Errorf("Role = %q", result.Messages[0].Role)
	}
	if len(result.Messages[0].Content) != 1 {
		t.Fatalf("got %d content blocks", len(result.Messages[0].Content))
	}
	if result.Messages[0].Content[0].Text != "hello" {
		t.Errorf("Text = %q", result.Messages[0].Content[0].Text)
	}
}

func TestToCoreRequest_WithInstructions(t *testing.T) {
	adapter := openai.NewOpenAIAdapter(format.CorePluginHooks{})

	req := &openai.ResponsesRequest{
		Model:        "gpt-4o",
		Input:        json.RawMessage(`"hello"`),
		Instructions: "Be concise.",
	}

	result, err := adapter.ToCoreRequest(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.System) == 0 {
		t.Fatal("expected system blocks")
	}
	if result.System[0].Text != "Be concise." {
		t.Errorf("System text = %q", result.System[0].Text)
	}
}

func TestToCoreRequest_FunctionCallPreservesNamespace(t *testing.T) {
	adapter := openai.NewOpenAIAdapter(format.CorePluginHooks{})

	req := &openai.ResponsesRequest{
		Model: "gpt-4o",
		Input: json.RawMessage(`[
			{
				"type":"function_call",
				"id":"fc_1",
				"call_id":"call_1",
				"name":"wait_agent",
				"namespace":"multi_agent_v1",
				"arguments":"{\"targets\":[\"a\"],\"timeout_ms\":1000}"
			}
		]`),
	}

	result, err := adapter.ToCoreRequest(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Messages) != 1 || len(result.Messages[0].Content) != 1 {
		t.Fatalf("unexpected messages: %+v", result.Messages)
	}
	block := result.Messages[0].Content[0]
	if block.ToolName != "wait_agent" || block.ToolNamespace != "multi_agent_v1" {
		t.Fatalf("tool fields = name %q namespace %q", block.ToolName, block.ToolNamespace)
	}
	if string(block.ToolInput) != `{"targets":["a"],"timeout_ms":1000}` {
		t.Fatalf("tool input = %s", block.ToolInput)
	}
}

func TestFromCoreResponse_FunctionCallEmitsNamespace(t *testing.T) {
	adapter := openai.NewOpenAIAdapter(format.CorePluginHooks{})
	coreResp := &format.CoreResponse{
		ID:     "resp_1",
		Status: "completed",
		Messages: []format.CoreMessage{{
			Role: "assistant",
			Content: []format.CoreContentBlock{{
				Type:          "tool_use",
				ToolUseID:     "call_1",
				ToolName:      "wait_agent",
				ToolNamespace: "multi_agent_v1",
				ToolInput:     json.RawMessage(`{"targets":["a"],"timeout_ms":1000}`),
			}},
		}},
	}

	raw, err := adapter.FromCoreResponse(context.Background(), coreResp)
	if err != nil {
		t.Fatal(err)
	}
	resp := raw.(*openai.Response)
	if len(resp.Output) != 1 {
		t.Fatalf("output len = %d", len(resp.Output))
	}
	item := resp.Output[0]
	if item.Type != "function_call" || item.Name != "wait_agent" || item.Namespace != "multi_agent_v1" {
		t.Fatalf("output item = %+v", item)
	}
	if item.Arguments != `{"targets":["a"],"timeout_ms":1000}` {
		t.Fatalf("arguments = %q", item.Arguments)
	}
}

func TestToCoreRequest_AppendsInjectedTools(t *testing.T) {
	adapter := openai.NewOpenAIAdapter(format.CorePluginHooks{
		InjectTools: func(context.Context) []format.CoreTool {
			return []format.CoreTool{{
				Name:        "visual_brief",
				Description: "inspect attached image",
				InputSchema: map[string]any{"type": "object"},
			}}
		},
	})

	req := &openai.ResponsesRequest{
		Model: "gpt-4o",
		Input: json.RawMessage(`"describe the attached image"`),
	}

	result, err := adapter.ToCoreRequest(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Tools) != 1 {
		t.Fatalf("got %d tools, want 1: %+v", len(result.Tools), result.Tools)
	}
	if result.Tools[0].Name != "visual_brief" {
		t.Fatalf("tool name = %q, want visual_brief", result.Tools[0].Name)
	}
}

func TestToCoreRequest_FunctionCallOutputImage(t *testing.T) {
	adapter := openai.NewOpenAIAdapter(format.CorePluginHooks{})

	req := &openai.ResponsesRequest{
		Model: "gpt-4o",
		Input: json.RawMessage(`[
			{"type":"function_call","call_id":"call_view","name":"view_image","arguments":"{\"path\":\"dog.jpg\"}"},
			{"type":"function_call_output","call_id":"call_view","output":[
				{"type":"input_image","image_url":"data:image/jpeg;base64,abc123","detail":"original"}
			]}
		]`),
	}

	result, err := adapter.ToCoreRequest(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Messages) != 2 {
		t.Fatalf("messages = %d, want 2: %+v", len(result.Messages), result.Messages)
	}
	toolResult := result.Messages[1].Content[0]
	if toolResult.Type != "tool_result" || toolResult.ToolUseID != "call_view" {
		t.Fatalf("tool result = %+v", toolResult)
	}
	if len(toolResult.ToolResultContent) != 1 {
		t.Fatalf("tool result content = %+v", toolResult.ToolResultContent)
	}
	image := toolResult.ToolResultContent[0]
	if image.Type != "image" || image.ImageData != "data:image/jpeg;base64,abc123" || image.MediaType != "image/jpeg" {
		t.Fatalf("image block = %+v", image)
	}
}

func TestFromCoreResponse_Basic(t *testing.T) {
	adapter := openai.NewOpenAIAdapter(format.CorePluginHooks{})

	coreResp := &format.CoreResponse{
		ID:     "resp_123",
		Status: "completed",
		Model:  "gpt-4o",
		Messages: []format.CoreMessage{
			{Role: "assistant", Content: []format.CoreContentBlock{{Type: "text", Text: "Hello!"}}},
		},
		Usage: format.CoreUsage{InputTokens: 10, OutputTokens: 20, TotalTokens: 30},
	}

	result, err := adapter.FromCoreResponse(context.Background(), coreResp)
	if err != nil {
		t.Fatal(err)
	}

	resp, ok := result.(*openai.Response)
	if !ok {
		t.Fatal("expected *openai.Response")
	}

	if resp.ID != "resp_123" {
		t.Errorf("ID = %q", resp.ID)
	}
	if resp.Status != "completed" {
		t.Errorf("Status = %q", resp.Status)
	}
}

func TestFromCoreResponse_Error(t *testing.T) {
	adapter := openai.NewOpenAIAdapter(format.CorePluginHooks{})

	coreResp := &format.CoreResponse{
		Status: "failed",
		Error:  &format.CoreError{Message: "upstream error", Code: "api_error"},
	}

	result, err := adapter.FromCoreResponse(context.Background(), coreResp)
	if err != nil {
		t.Fatal(err)
	}
	resp := result.(*openai.Response)

	if resp.Status != "failed" {
		t.Errorf("Status = %q", resp.Status)
	}
	if resp.Error == nil {
		t.Fatal("expected error")
	}
	if resp.Error.Message != "upstream error" {
		t.Errorf("Error.Message = %q", resp.Error.Message)
	}
}

func TestToCoreRequest_NilInput(t *testing.T) {
	adapter := openai.NewOpenAIAdapter(format.CorePluginHooks{})

	req := &openai.ResponsesRequest{
		Model: "gpt-4o",
		Input: nil,
	}

	_, err := adapter.ToCoreRequest(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
}

func TestToCoreRequest_ReasoningModelInjectsEmptyReasoningBeforeFunctionCall(t *testing.T) {
	adapter := openai.NewOpenAIAdapter(format.CorePluginHooks{})
	req := &openai.ResponsesRequest{
		Model: "o3-mini",
		Input: json.RawMessage(`[
			{"type":"function_call","id":"fc_1","call_id":"call_1","name":"get_weather","arguments":"{\"city\":\"Paris\"}"}
		]`),
	}
	result, err := adapter.ToCoreRequest(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Messages) != 1 {
		t.Fatalf("messages len=%d, want 1", len(result.Messages))
	}
	if len(result.Messages[0].Content) < 2 {
		t.Fatalf("assistant content len=%d, want >=2", len(result.Messages[0].Content))
	}
	if result.Messages[0].Content[0].Type != "reasoning" {
		t.Fatalf("first content type=%q, want reasoning", result.Messages[0].Content[0].Type)
	}
	if result.Messages[0].Content[1].Type != "tool_use" {
		t.Fatalf("second content type=%q, want tool_use", result.Messages[0].Content[1].Type)
	}
}

func TestToCoreRequest_KeepsToolUseAdjacentToToolResultWhenReasoningPrecedesOutput(t *testing.T) {
	adapter := openai.NewOpenAIAdapter(format.CorePluginHooks{})
	req := &openai.ResponsesRequest{
		Model: "gpt-5.4",
		Input: json.RawMessage(`[
			{"type":"function_call","id":"fc_1","call_id":"call_1","name":"tool_a","arguments":"{\"a\":1}"},
			{"type":"reasoning","summary":[{"type":"text","text":"thinking after tool call"}]},
			{"type":"function_call_output","call_id":"call_1","output":"ok"}
		]`),
	}

	result, err := adapter.ToCoreRequest(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Messages) != 2 {
		t.Fatalf("messages len=%d, want 2; got %+v", len(result.Messages), result.Messages)
	}

	assistant := result.Messages[0]
	if assistant.Role != "assistant" {
		t.Fatalf("messages[0].Role=%q, want assistant", assistant.Role)
	}
	if len(assistant.Content) != 2 {
		t.Fatalf("assistant content len=%d, want 2; got %+v", len(assistant.Content), assistant.Content)
	}
	if assistant.Content[0].Type != "reasoning" || assistant.Content[0].ReasoningText != "thinking after tool call" {
		t.Fatalf("assistant.Content[0]=%+v, want merged reasoning", assistant.Content[0])
	}
	if assistant.Content[1].Type != "tool_use" || assistant.Content[1].ToolUseID != "call_1" {
		t.Fatalf("assistant.Content[1]=%+v, want tool_use call_1", assistant.Content[1])
	}

	toolResult := result.Messages[1]
	if toolResult.Role != "tool" {
		t.Fatalf("messages[1].Role=%q, want tool", toolResult.Role)
	}
	if len(toolResult.Content) != 1 || toolResult.Content[0].Type != "tool_result" || toolResult.Content[0].ToolUseID != "call_1" {
		t.Fatalf("tool result message=%+v", toolResult)
	}
}

func TestToCoreRequest_BatchesCustomToolCallsAndOutputsIntoSingleRound(t *testing.T) {
	adapter := openai.NewOpenAIAdapter(format.CorePluginHooks{})
	req := &openai.ResponsesRequest{
		Model: "gpt-5.4",
		Input: json.RawMessage(`[
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"before tools"}]},
			{"type":"custom_tool_call","call_id":"call_a","name":"apply_patch","input":"patch a","arguments":"{\"input\":\"patch a\"}"},
			{"type":"custom_tool_call_output","call_id":"call_a","output":"ok a"},
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"between tools"}]},
			{"type":"custom_tool_call","call_id":"call_b","name":"apply_patch","input":"patch b","arguments":"{\"input\":\"patch b\"}"},
			{"type":"custom_tool_call_output","call_id":"call_b","output":"ok b"},
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"between tools 2"}]},
			{"type":"custom_tool_call","call_id":"call_c","name":"apply_patch","input":"patch c","arguments":"{\"input\":\"patch c\"}"},
			{"type":"custom_tool_call_output","call_id":"call_c","output":"ok c"},
			{"type":"message","role":"assistant","content":[{"type":"output_text","text":"after tools"}]}
		]`),
	}

	result, err := adapter.ToCoreRequest(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}

	if len(result.Messages) != 10 {
		t.Fatalf("messages len=%d, want 10; got %+v", len(result.Messages), result.Messages)
	}

	if result.Messages[0].Role != "assistant" || len(result.Messages[0].Content) != 1 || result.Messages[0].Content[0].Text != "before tools" {
		t.Fatalf("messages[0]=%+v, want pre-tool assistant text", result.Messages[0])
	}

	for i, want := range []struct {
		assistantTextIdx int
		msgIdx           int
		callID           string
		outcome          string
	}{
		{0, 1, "call_a", "ok a"},
		{3, 4, "call_b", "ok b"},
		{6, 7, "call_c", "ok c"},
	} {
		if result.Messages[want.assistantTextIdx].Role != "assistant" {
			t.Fatalf("assistant commentary turn %d = %+v", i, result.Messages[want.assistantTextIdx])
		}
		assistant := result.Messages[want.msgIdx]
		if assistant.Role != "assistant" || len(assistant.Content) != 1 || assistant.Content[0].Type != "tool_use" || assistant.Content[0].ToolUseID != want.callID {
			t.Fatalf("assistant tool turn %d = %+v", i, assistant)
		}
		toolResult := result.Messages[want.msgIdx+1]
		if toolResult.Role != "tool" || len(toolResult.Content) != 1 || toolResult.Content[0].Type != "tool_result" || toolResult.Content[0].ToolUseID != want.callID {
			t.Fatalf("tool result turn %d = %+v", i, toolResult)
		}
		if got := toolResult.Content[0].ToolResultContent[0].Text; got != want.outcome {
			t.Fatalf("tool result text turn %d = %q, want %q", i, got, want.outcome)
		}
	}

	if result.Messages[9].Role != "assistant" || len(result.Messages[9].Content) != 1 || result.Messages[9].Content[0].Text != "after tools" {
		t.Fatalf("messages[9]=%+v, want trailing assistant text", result.Messages[9])
	}
}

func TestFromCoreStream_NoDuplicateDoneForToolUse(t *testing.T) {
	adapter := openai.NewOpenAIAdapter(format.CorePluginHooks{})
	coreReq := &format.CoreRequest{Model: "gpt-4o"}
	evCh := make(chan format.CoreStreamEvent, 8)
	evCh <- format.CoreStreamEvent{
		Type:  format.CoreContentBlockStarted,
		Index: 5,
		ContentBlock: &format.CoreContentBlock{
			Type:      "tool_use",
			ToolUseID: "call_1",
			ToolName:  "exec_command",
		},
	}
	evCh <- format.CoreStreamEvent{Type: format.CoreToolCallArgsDelta, Index: 5, Delta: `{"cmd":"ls"}`}
	evCh <- format.CoreStreamEvent{Type: format.CoreToolCallArgsDone, Index: 5, Delta: `{"cmd":"ls"}`}
	evCh <- format.CoreStreamEvent{Type: format.CoreContentBlockDone, Index: 5}
	evCh <- format.CoreStreamEvent{Type: format.CoreEventCompleted, Status: "completed"}
	close(evCh)

	streamAny, err := adapter.FromCoreStream(context.Background(), coreReq, evCh)
	if err != nil {
		t.Fatal(err)
	}
	var stream <-chan openai.StreamEvent
	oaiResult, ok := streamAny.(*openai.OpenAIStreamResult)
	if ok {
		stream = oaiResult.Chan()
	} else {
		stream = streamAny.(<-chan openai.StreamEvent)
	}
	var argsDone int
	var itemDone int
	for ev := range stream {
		if ev.Event == "response.function_call_arguments.done" {
			argsDone++
		}
		if ev.Event == "response.output_item.done" {
			if data, ok := ev.Data.(openai.OutputItemEvent); ok && strings.HasPrefix(data.Item.CallID, "call_") {
				itemDone++
			}
		}
	}
	if argsDone != 1 {
		t.Fatalf("function_call_arguments.done count=%d, want 1", argsDone)
	}
	if itemDone != 1 {
		t.Fatalf("output_item.done (tool) count=%d, want 1", itemDone)
	}
}

// TestFromCoreStream_ContentPartDoneCarriesFullText proves
// response.content_part.done carries the complete finished part: a consumer that
// reads only the done events (never replaying deltas) must still have the text,
// and the part order must be added → deltas → output_text.done → part.done →
// item.done.
func TestFromCoreStream_ContentPartDoneCarriesFullText(t *testing.T) {
	adapter := openai.NewOpenAIAdapter(format.CorePluginHooks{})
	coreReq := &format.CoreRequest{Model: "m"}
	evCh := make(chan format.CoreStreamEvent, 8)
	evCh <- format.CoreStreamEvent{Type: format.CoreEventCreated, Model: "m", ItemID: "resp_1"}
	evCh <- format.CoreStreamEvent{Type: format.CoreEventInProgress, Model: "m"}
	evCh <- format.CoreStreamEvent{Type: format.CoreContentBlockStarted, Index: 0, ContentBlock: &format.CoreContentBlock{Type: "text"}}
	evCh <- format.CoreStreamEvent{Type: format.CoreTextDelta, Index: 0, Delta: "Reply "}
	evCh <- format.CoreStreamEvent{Type: format.CoreTextDelta, Index: 0, Delta: "OK"}
	evCh <- format.CoreStreamEvent{Type: format.CoreContentBlockDone, Index: 0}
	evCh <- format.CoreStreamEvent{Type: format.CoreEventCompleted, Status: "completed", Model: "m", StopReason: "end_turn"}
	close(evCh)

	streamAny, err := adapter.FromCoreStream(context.Background(), coreReq, evCh)
	if err != nil {
		t.Fatal(err)
	}
	oaiResult, ok := streamAny.(*openai.OpenAIStreamResult)
	if !ok {
		t.Fatalf("expected *openai.OpenAIStreamResult, got %T", streamAny)
	}

	var order []string
	var partAdded, partDone *openai.ContentPartEvent
	var textDoneEvent *openai.OutputTextDoneEvent
	for ev := range oaiResult.Chan() {
		order = append(order, ev.Event)
		switch ev.Event {
		case "response.content_part.added":
			data := ev.Data.(openai.ContentPartEvent)
			partAdded = &data
		case "response.content_part.done":
			data := ev.Data.(openai.ContentPartEvent)
			partDone = &data
		case "response.output_text.done":
			data := ev.Data.(openai.OutputTextDoneEvent)
			textDoneEvent = &data
		}
	}
	if partAdded == nil || partDone == nil || textDoneEvent == nil {
		t.Fatalf("missing content part lifecycle: %v", order)
	}
	if partDone.Part.Type != "output_text" {
		t.Fatalf("content_part.done part type = %q, want output_text", partDone.Part.Type)
	}
	if partDone.Part.Text != "Reply OK" {
		t.Fatalf("content_part.done text = %q, want the full text %q", partDone.Part.Text, "Reply OK")
	}
	if textDoneEvent.Text != "Reply OK" {
		t.Fatalf("output_text.done text = %q, want the full text", textDoneEvent.Text)
	}
	if partDone.ItemID != partAdded.ItemID || partDone.OutputIndex != partAdded.OutputIndex {
		t.Fatalf("content_part.done identity = %s/%d, want %s/%d",
			partDone.ItemID, partDone.OutputIndex, partAdded.ItemID, partAdded.OutputIndex)
	}
	// Typed ordering: the part is added before its deltas, done after the text
	// is final, and the item only completes after its part.
	addedAt := indexOfEvent(order, "response.content_part.added")
	deltaAt := indexOfEvent(order, "response.output_text.delta")
	doneAt := indexOfEvent(order, "response.content_part.done")
	textDoneAt := indexOfEvent(order, "response.output_text.done")
	itemDoneAt := indexOfEvent(order, "response.output_item.done")
	if !(addedAt < deltaAt && deltaAt < textDoneAt && textDoneAt < doneAt && doneAt < itemDoneAt) {
		t.Fatalf("content part lifecycle order = %v, want added<delta<text.done<part.done<item.done", order)
	}
}

func indexOfEvent(order []string, event string) int {
	for index, candidate := range order {
		if candidate == event {
			return index
		}
	}
	return -1
}

// TestFromCoreResponse_IncompleteCarriesReason proves a collected incomplete
// response states why it stopped and keeps its typed output_text content.
func TestFromCoreResponse_IncompleteCarriesReason(t *testing.T) {
	adapter := openai.NewOpenAIAdapter(format.CorePluginHooks{})
	coreResp := &format.CoreResponse{
		ID:         "resp_incomplete",
		Status:     "incomplete",
		Model:      "m",
		StopReason: "max_tokens",
		Messages: []format.CoreMessage{
			{Role: "assistant", Content: []format.CoreContentBlock{{Type: "text", Text: "counted"}}},
		},
	}
	result, err := adapter.FromCoreResponse(context.Background(), coreResp)
	if err != nil {
		t.Fatal(err)
	}
	resp := result.(*openai.Response)
	if resp.IncompleteDetails == nil || resp.IncompleteDetails.Reason != "max_output_tokens" {
		t.Fatalf("incomplete_details = %+v, want reason max_output_tokens", resp.IncompleteDetails)
	}
	if len(resp.Output) != 1 || len(resp.Output[0].Content) != 1 {
		t.Fatalf("output shape = %+v, want one message with one part", resp.Output)
	}
	if resp.Output[0].Content[0].Type != "output_text" || resp.Output[0].Content[0].Text != "counted" {
		t.Fatalf("output part = %+v, want typed output_text", resp.Output[0].Content[0])
	}
	if resp.OutputText != "counted" {
		t.Fatalf("output_text = %q, want counted", resp.OutputText)
	}
}

// TestFromCoreStream_IncompleteCarriesReason proves the streaming incomplete
// terminal states the reason and the accumulated output text.
func TestFromCoreStream_IncompleteCarriesReason(t *testing.T) {
	adapter := openai.NewOpenAIAdapter(format.CorePluginHooks{})
	coreReq := &format.CoreRequest{Model: "m"}
	evCh := make(chan format.CoreStreamEvent, 8)
	evCh <- format.CoreStreamEvent{Type: format.CoreEventCreated, Model: "m", ItemID: "resp_1"}
	evCh <- format.CoreStreamEvent{Type: format.CoreEventInProgress, Model: "m"}
	evCh <- format.CoreStreamEvent{Type: format.CoreContentBlockStarted, Index: 0, ContentBlock: &format.CoreContentBlock{Type: "text"}}
	evCh <- format.CoreStreamEvent{Type: format.CoreTextDelta, Index: 0, Delta: "counted"}
	evCh <- format.CoreStreamEvent{Type: format.CoreContentBlockDone, Index: 0}
	evCh <- format.CoreStreamEvent{Type: format.CoreEventIncomplete, Status: "incomplete", Model: "m", StopReason: "max_tokens"}
	close(evCh)

	streamAny, err := adapter.FromCoreStream(context.Background(), coreReq, evCh)
	if err != nil {
		t.Fatal(err)
	}
	oaiResult, ok := streamAny.(*openai.OpenAIStreamResult)
	if !ok {
		t.Fatal("expected *openai.OpenAIStreamResult")
	}
	var incomplete *openai.Response
	var order []string
	for ev := range oaiResult.Chan() {
		order = append(order, ev.Event)
		if ev.Event == "response.incomplete" {
			data := ev.Data.(openai.ResponseLifecycleEvent)
			response := data.Response
			incomplete = &response
		}
	}
	if incomplete == nil {
		t.Fatalf("no response.incomplete event: %v", order)
	}
	if incomplete.IncompleteDetails == nil || incomplete.IncompleteDetails.Reason != "max_output_tokens" {
		t.Fatalf("incomplete_details = %+v, want max_output_tokens", incomplete.IncompleteDetails)
	}
	if incomplete.OutputText != "counted" {
		t.Fatalf("output_text = %q, want counted", incomplete.OutputText)
	}
	if len(order) < 2 || order[0] != "response.created" || order[1] != "response.in_progress" {
		t.Fatalf("lifecycle order = %v, want created then in_progress", order)
	}
}

// TestFromCoreResponseUsageAbsentVersusRealZero pins the Responses usage
// contract: absent usage must not serialize as a zero-token measurement, while a
// verified zero report keeps its explicit usage object.
func TestFromCoreResponseUsageAbsentVersusRealZero(t *testing.T) {
	adapter := openai.NewOpenAIAdapter(format.CorePluginHooks{})
	render := func(usage format.CoreUsage) []byte {
		t.Helper()
		rendered, err := adapter.FromCoreResponse(context.Background(), &format.CoreResponse{
			ID:     "resp_1",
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
		response, ok := rendered.(*openai.Response)
		if !ok {
			t.Fatalf("unexpected response type %T", rendered)
		}
		encoded, err := json.Marshal(response)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		return encoded
	}

	var absent map[string]any
	if err := json.Unmarshal(render(format.CoreUsage{}), &absent); err != nil {
		t.Fatalf("unmarshal absent: %v", err)
	}
	if _, present := absent["usage"]; present {
		t.Fatalf("absent usage serialized as %v, want the field omitted", absent["usage"])
	}

	var zero map[string]any
	if err := json.Unmarshal(render(format.CoreUsage{Reported: true, Source: format.UsageProvenanceAgentPrompt}), &zero); err != nil {
		t.Fatalf("unmarshal zero: %v", err)
	}
	usage, ok := zero["usage"].(map[string]any)
	if !ok {
		t.Fatalf("verified zero usage serialized as %v, want an explicit object", zero["usage"])
	}
	if total, _ := usage["total_tokens"].(float64); total != 0 {
		t.Fatalf("verified zero usage total = %v, want 0", usage["total_tokens"])
	}
}
