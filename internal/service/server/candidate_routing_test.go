package server

import (
	"encoding/json"
	"testing"

	deepseekv4 "providerbridge/internal/extension/deepseek_v4"
	"providerbridge/internal/extension/plugin"
	"providerbridge/internal/format"
	"providerbridge/internal/protocol/anthropic"
	chat "providerbridge/internal/protocol/chat"
	openai "providerbridge/internal/protocol/openai"
	"providerbridge/internal/service/provider"
	"providerbridge/internal/service/stats"
	"providerbridge/internal/session"
)

func TestRequestHasImage(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  bool
	}{
		{"empty input", "", false},
		{"null input", "null", false},
		{"string input", `"hello"`, false},
		{"array without image", `[{"type":"input_text","text":"hello"}]`, false},
		{"array with input_image", `[{"type":"input_text","text":"hello"},{"type":"input_image","image_url":"data:image/png;base64,abc"}]`, true},
		{"array with image", `[{"type":"text","text":"hello"},{"type":"image","image_url":"data:image/png;base64,abc"}]`, true},
		{"array with image_url", `[{"type":"image_url","image_url":"https://example.com/img.png"}]`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := requestHasImage(json.RawMessage(tt.input))
			if got != tt.want {
				t.Errorf("requestHasImage(%q) = %v, want %v", tt.input, got, tt.want)
			}
		})
	}
}

func TestHasModalityImage(t *testing.T) {
	tests := []struct {
		name       string
		modalities []string
		want       bool
	}{
		{"nil list", nil, false},
		{"empty list", []string{}, false},
		{"only text", []string{"text"}, false},
		{"with image", []string{"text", "image"}, true},
		{"only image", []string{"image"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := hasModalityImage(tt.modalities)
			if got != tt.want {
				t.Errorf("hasModalityImage(%v) = %v, want %v", tt.modalities, got, tt.want)
			}
		})
	}
}

func TestFilterCandidatesByInputNoProviderMgr(t *testing.T) {
	srv := &Server{providerMgr: nil}
	candidates := []provider.ProviderCandidate{
		{ProviderKey: "p1", UpstreamModel: "model-a"},
	}
	filtered, _ := srv.filterCandidatesByInput(nil, candidates, json.RawMessage(`[{"type":"input_image","image_url":"data:image/png;base64,abc"}]`))
	if len(filtered) != 1 {
		t.Fatalf("without providerMgr, should return unchanged: got %d", len(filtered))
	}
}

func TestComputeCostWithProviderPricingNilStats(t *testing.T) {
	cost := computeCostWithProviderPricing(nil, nil, "model", "model", "provider", stats.BillingUsage{})
	if cost != 0 {
		t.Fatalf("nil stats should return 0, got %f", cost)
	}
}

func TestPrependCachedThinkingSkipsAssistantTextAndFallsBackForToolUse(t *testing.T) {
	sess := session.New()
	state := deepseekv4.NewState()
	sess.InitExtensions(map[string]any{
		"deepseek_v4": state,
	})

	req := &anthropic.MessageRequest{
		Messages: []anthropic.Message{
			{
				Role: "assistant",
				Content: []anthropic.ContentBlock{
					{Type: "text", Text: "plain assistant text"},
				},
			},
			{
				Role: "assistant",
				Content: []anthropic.ContentBlock{
					{Type: "tool_use", ID: "call-miss", Name: "exec_command", Input: json.RawMessage(`{}`)},
				},
			},
		},
	}

	prependCachedThinking(req, sess)

	if len(req.Messages[0].Content) != 1 || req.Messages[0].Content[0].Type != "text" {
		t.Fatalf("assistant text message should remain unchanged, got %+v", req.Messages[0].Content)
	}

	if len(req.Messages[1].Content) < 2 {
		t.Fatalf("tool_use message should receive fallback thinking block, got %+v", req.Messages[1].Content)
	}
	if req.Messages[1].Content[0].Type != "thinking" {
		t.Fatalf("first block should be thinking fallback, got %+v", req.Messages[1].Content[0])
	}
	if req.Messages[1].Content[1].Type != "tool_use" || req.Messages[1].Content[1].ID != "call-miss" {
		t.Fatalf("tool_use block misplaced after fallback prepend, got %+v", req.Messages[1].Content)
	}
}

func TestPrependCachedThinkingChecksAllToolUseBlocks(t *testing.T) {
	sess := session.New()
	state := deepseekv4.NewState()
	state.RememberForToolCalls(
		[]string{"call-hit"},
		format.CoreContentBlock{
			Type:               "reasoning",
			ReasoningText:      "replayed",
			ReasoningSignature: "sig-hit",
		},
	)
	sess.InitExtensions(map[string]any{
		"deepseek_v4": state,
	})

	req := &anthropic.MessageRequest{
		Messages: []anthropic.Message{
			{
				Role: "assistant",
				Content: []anthropic.ContentBlock{
					{Type: "tool_use", ID: "call-miss", Name: "exec_command", Input: json.RawMessage(`{}`)},
					{Type: "tool_use", ID: "call-hit", Name: "exec_command", Input: json.RawMessage(`{}`)},
				},
			},
		},
	}

	prependCachedThinking(req, sess)

	if len(req.Messages[0].Content) < 3 {
		t.Fatalf("assistant message should prepend cached thinking, got %+v", req.Messages[0].Content)
	}
	head := req.Messages[0].Content[0]
	if head.Type != "thinking" || head.Thinking != "replayed" || head.Signature != "sig-hit" {
		t.Fatalf("cached thinking block mismatch, got %+v", head)
	}
}

func TestPrependCachedReasoningForChatSkipsNonDeepSeekProvider(t *testing.T) {
	sess := session.New()
	state := deepseekv4.NewState()
	state.RememberForToolCalls(
		[]string{"call-1"},
		format.CoreContentBlock{
			Type:          "reasoning",
			ReasoningText: "cached thinking",
		},
	)
	sess.InitExtensions(map[string]any{
		"deepseek_v4": state,
	})

	req := &chat.ChatRequest{
		Messages: []chat.ChatMessage{{
			Role: "assistant",
			ToolCalls: []chat.ToolCall{
				{ID: "call-1", Type: "function"},
			},
		}},
	}

	prependCachedReasoningForChat(req, sess, "mistral")

	if req.Messages[0].ReasoningContent != "" {
		t.Fatalf("non-DeepSeek provider must not receive cached reasoning, got %q", req.Messages[0].ReasoningContent)
	}
	if req.Messages[0].EmitEmptyReasoningContent {
		t.Fatal("non-DeepSeek provider must not emit empty reasoning_content")
	}
}

func TestPrependCachedReasoningForChatReplaysForDeepSeek(t *testing.T) {
	sess := session.New()
	state := deepseekv4.NewState()
	state.RememberForToolCalls(
		[]string{"call-1"},
		format.CoreContentBlock{
			Type:          "reasoning",
			ReasoningText: "cached thinking",
		},
	)
	sess.InitExtensions(map[string]any{
		"deepseek_v4": state,
	})

	req := &chat.ChatRequest{
		Messages: []chat.ChatMessage{{
			Role: "assistant",
			ToolCalls: []chat.ToolCall{
				{ID: "call-1", Type: "function"},
			},
		}},
	}

	prependCachedReasoningForChat(req, sess, "deepseek")

	if req.Messages[0].ReasoningContent != "cached thinking" {
		t.Fatalf("DeepSeek should replay cached reasoning, got %q", req.Messages[0].ReasoningContent)
	}
}

func TestPrependCachedReasoningForChatEmitsEmptyForDeepSeek(t *testing.T) {
	sess := session.New()
	state := deepseekv4.NewState()
	sess.InitExtensions(map[string]any{
		"deepseek_v4": state,
	})

	req := &chat.ChatRequest{
		Messages: []chat.ChatMessage{{
			Role: "assistant",
			ToolCalls: []chat.ToolCall{
				{ID: "call-none", Type: "function"},
			},
		}},
	}

	prependCachedReasoningForChat(req, sess, "deepseek")

	if !req.Messages[0].EmitEmptyReasoningContent {
		t.Fatal("DeepSeek assistant tool-call message without cached reasoning must emit empty reasoning_content")
	}
	if req.Messages[0].ReasoningContent != "" {
		t.Fatalf("emitted reasoning must be empty string, got %q", req.Messages[0].ReasoningContent)
	}
}

func TestRememberAdapterResponseContentCachesDeepSeekThinkingForLaterReplay(t *testing.T) {
	registry := plugin.NewRegistry(nil)
	dsPlugin := deepseekv4.NewPlugin(func(string) bool { return true })
	registry.Register(dsPlugin)
	if err := registry.InitAll(nil); err != nil {
		t.Fatalf("InitAll() error = %v", err)
	}

	sess := session.New()
	sess.InitExtensions(registry.NewSessionData())

	resp := &format.CoreResponse{
		Messages: []format.CoreMessage{{
			Role: "assistant",
			Content: []format.CoreContentBlock{
				{
					Type:               "reasoning",
					ReasoningText:      "trace reasoning",
					ReasoningSignature: "sig-trace",
				},
				{
					Type:      "tool_use",
					ToolUseID: "call-trace",
					ToolName:  "exec_command",
					ToolInput: json.RawMessage(`{"cmd":"pwd"}`),
				},
				{
					Type: "text",
					Text: "assistant tool turn",
				},
			},
		}},
	}

	rememberAdapterResponseContent(registry, sess, "deepseek-v4-flash", resp)

	req := &anthropic.MessageRequest{
		Messages: []anthropic.Message{{
			Role: "assistant",
			Content: []anthropic.ContentBlock{
				{Type: "tool_use", ID: "call-trace", Name: "exec_command", Input: json.RawMessage(`{"cmd":"pwd"}`)},
			},
		}},
	}

	prependCachedThinking(req, sess)

	if len(req.Messages[0].Content) < 2 {
		t.Fatalf("assistant message should prepend cached thinking, got %+v", req.Messages[0].Content)
	}
	head := req.Messages[0].Content[0]
	if head.Type != "thinking" || head.Thinking != "trace reasoning" || head.Signature != "sig-trace" {
		t.Fatalf("prepended thinking block mismatch, got %+v", head)
	}
}

func TestStreamReplayCachesDeepSeekThinkingForLaterReplay(t *testing.T) {
	registry := plugin.NewRegistry(nil)
	dsPlugin := deepseekv4.NewPlugin(func(string) bool { return true })
	registry.Register(dsPlugin)
	if err := registry.InitAll(nil); err != nil {
		t.Fatalf("InitAll() error = %v", err)
	}

	sess := session.New()
	sess.InitExtensions(registry.NewSessionData())

	states := registry.NewStreamStates("deepseek-v4-flash")
	if states == nil {
		t.Fatal("NewStreamStates() returned nil")
	}

	streamEvents := []plugin.StreamEvent{
		{
			Type:  "block_start",
			Index: 0,
			Block: &format.CoreContentBlock{
				Type:               "reasoning",
				ReasoningText:      "",
				ReasoningSignature: "",
			},
		},
		{
			Type:  "block_delta",
			Index: 0,
			Delta: anthropic.StreamDelta{
				Type:     "thinking_delta",
				Thinking: "stream reasoning",
			},
		},
		{
			Type:  "block_delta",
			Index: 0,
			Delta: anthropic.StreamDelta{
				Type:      "signature_delta",
				Signature: "sig-stream",
			},
		},
		{
			Type:  "block_stop",
			Index: 0,
		},
		{
			Type:  "block_start",
			Index: 1,
			Block: &format.CoreContentBlock{
				Type:      "tool_use",
				ToolUseID: "call-stream",
				ToolName:  "exec_command",
			},
		},
	}

	for _, ev := range streamEvents {
		registry.OnStreamEvent("deepseek-v4-flash", ev, states)
	}
	registry.OnStreamComplete("deepseek-v4-flash", states, "", sess.ExtensionData)

	req := &anthropic.MessageRequest{
		Messages: []anthropic.Message{{
			Role: "assistant",
			Content: []anthropic.ContentBlock{
				{Type: "tool_use", ID: "call-stream", Name: "exec_command", Input: json.RawMessage(`{"cmd":"pwd"}`)},
			},
		}},
	}

	prependCachedThinking(req, sess)

	if len(req.Messages[0].Content) < 2 {
		t.Fatalf("assistant message should prepend cached thinking, got %+v", req.Messages[0].Content)
	}
	head := req.Messages[0].Content[0]
	if head.Type != "thinking" || head.Thinking != "stream reasoning" || head.Signature != "sig-stream" {
		t.Fatalf("prepended stream thinking block mismatch, got %+v", head)
	}
}

func TestRememberStreamResponseContentCachesDeepSeekThinkingForLaterReplay(t *testing.T) {
	registry := plugin.NewRegistry(nil)
	dsPlugin := deepseekv4.NewPlugin(func(string) bool { return true })
	registry.Register(dsPlugin)
	if err := registry.InitAll(nil); err != nil {
		t.Fatalf("InitAll() error = %v", err)
	}

	sess := session.New()
	sess.InitExtensions(registry.NewSessionData())

	streamResp := &openai.Response{
		Output: []openai.OutputItem{
			{
				Type:   "reasoning",
				Status: "completed",
				Summary: []openai.ReasoningItemSummary{{
					Type:      "text",
					Text:      "trace stream reasoning",
					Signature: "sig-trace-stream",
				}},
			},
			{
				Type:      "function_call",
				CallID:    "call-stream-trace",
				Name:      "exec_command",
				Arguments: `{"cmd":"pwd"}`,
				Status:    "completed",
			},
		},
	}

	if !rememberStreamResponseContent(registry, sess, "deepseek-v4-flash", streamResp) {
		t.Fatal("rememberStreamResponseContent() = false, want true")
	}

	req := &anthropic.MessageRequest{
		Messages: []anthropic.Message{{
			Role: "assistant",
			Content: []anthropic.ContentBlock{
				{Type: "tool_use", ID: "call-stream-trace", Name: "exec_command", Input: json.RawMessage(`{"cmd":"pwd"}`)},
			},
		}},
	}

	prependCachedThinking(req, sess)

	if len(req.Messages[0].Content) < 2 {
		t.Fatalf("assistant message should prepend cached thinking, got %+v", req.Messages[0].Content)
	}
	head := req.Messages[0].Content[0]
	if head.Type != "thinking" || head.Thinking != "trace stream reasoning" || head.Signature != "sig-trace-stream" {
		t.Fatalf("prepended stream-response thinking block mismatch, got %+v", head)
	}
}

func TestCandidateSupportsImage(t *testing.T) {
	t.Run("nil provider manager", func(t *testing.T) {
		srv := &Server{}
		if srv.candidateSupportsImage(provider.ProviderCandidate{}) {
			t.Fatal("candidateSupportsImage() = true, want false when no provider manager is active")
		}
	})

	t.Run("capability lookup via active provider manager", func(t *testing.T) {
		pm, err := provider.NewProviderManager(
			map[string]provider.ProviderConfig{
				"deepseek": {
					BaseURL: "https://deepseek.example.test",
					APIKey:  "key-deepseek",
					Models: map[string]provider.ModelMeta{
						"deepseek-vision": {InputModalities: []string{"text", "image"}},
					},
				},
			},
			nil,
		)
		if err != nil {
			t.Fatalf("NewProviderManager() error = %v", err)
		}
		srv := &Server{providerMgr: pm}

		imageCapable := provider.ProviderCandidate{ProviderKey: "deepseek", UpstreamModel: "deepseek-vision"}
		if !srv.candidateSupportsImage(imageCapable) {
			t.Fatal("candidateSupportsImage() = false, want true for image-capable candidate")
		}

		noMeta := provider.ProviderCandidate{ProviderKey: "deepseek", UpstreamModel: "deepseek-plain"}
		if srv.candidateSupportsImage(noMeta) {
			t.Fatal("candidateSupportsImage() = true, want false for candidate without metadata")
		}
	})
}
