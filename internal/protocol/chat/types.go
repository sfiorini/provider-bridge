// Package chat implements the OpenAI Chat Completions ProviderAdapter for ProviderBridge.
package chat

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// ============================================================================
// Request DTOs
// ============================================================================

// ChatRequest maps to OpenAI Chat Completions request body.
// https://platform.openai.com/docs/api-reference/chat/create
type ChatRequest struct {
	Model             string          `json:"model"`
	Messages          []ChatMessage   `json:"messages"`
	Temperature       *float64        `json:"temperature,omitempty"`
	TopP              *float64        `json:"top_p,omitempty"`
	MaxTokens         int             `json:"max_completion_tokens,omitempty"`
	Stop              []string        `json:"stop,omitempty"`
	Stream            bool            `json:"stream,omitempty"`
	Tools             []ChatTool      `json:"tools,omitempty"`
	ToolChoice        json.RawMessage `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool           `json:"parallel_tool_calls,omitempty"`
	StreamOptions     *StreamOptions  `json:"stream_options,omitempty"`
	Metadata          map[string]any  `json:"metadata,omitempty"`
	User              string          `json:"user,omitempty"`
	// ReasoningEffort is the OpenAI Chat Completions reasoning_effort field
	// ("low" | "medium" | "high" | "minimal"). Populated from the inbound
	// OpenAI Responses request's reasoning.effort.
	ReasoningEffort string `json:"reasoning_effort,omitempty"`
}

// ChatMessage represents a single message in the conversation.
type ChatMessage struct {
	Role       string     `json:"role"`              // "system" | "user" | "assistant" | "tool"
	Content    any        `json:"content,omitempty"` // string or []ContentPart
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	Name       string     `json:"name,omitempty"`
	// ReasoningContent is a non-standard field used by providers like DeepSeek
	// to return chain-of-thought reasoning. When present, it must be echoed
	// back in follow-up assistant messages.
	ReasoningContent string `json:"reasoning_content,omitempty"`
	// EmitEmptyReasoningContent forces JSON serialization of reasoning_content
	// as an explicit empty string when ReasoningContent == "". This is used by
	// DeepSeek fallback replay for assistant tool-call messages.
	EmitEmptyReasoningContent bool `json:"-"`
}

// MarshalJSON preserves normal omitempty behavior, except when
// EmitEmptyReasoningContent is true — then reasoning_content is emitted as "".
func (message ChatMessage) MarshalJSON() ([]byte, error) {
	type alias ChatMessage
	base := struct {
		alias
		ReasoningContent *string `json:"reasoning_content,omitempty"`
	}{
		alias: alias(message),
	}
	base.alias.EmitEmptyReasoningContent = false
	if message.ReasoningContent != "" || message.EmitEmptyReasoningContent {
		value := message.ReasoningContent
		base.ReasoningContent = &value
	}
	return json.Marshal(base)
}

// ContentPart is a multimodal content part (text or image_url).
type ContentPart struct {
	Type     string    `json:"type"` // "text" | "image_url"
	Text     string    `json:"text,omitempty"`
	ImageURL *ImageURL `json:"image_url,omitempty"`
}

// ImageURL represents an image URL in a content part.
type ImageURL struct {
	URL    string `json:"url"`
	Detail string `json:"detail,omitempty"`
}

// ChatTool describes a tool that the model may call.
type ChatTool struct {
	Type     string      `json:"type"` // "function"
	Function FunctionDef `json:"function"`
}

// FunctionDef describes a function definition for tool calling.
type FunctionDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
	Strict      *bool          `json:"strict,omitempty"`
}

// ToolCall represents a tool call in a response or streaming delta.
type ToolCall struct {
	Index    *int         `json:"index,omitempty"` // tool call position in streaming deltas
	ID       string       `json:"id"`
	Type     string       `json:"type"` // "function"
	Function ToolCallFunc `json:"function"`
}

// ToolCallFunc contains the function name and arguments for a tool call.
type ToolCallFunc struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// StreamOptions controls streaming behavior.
type StreamOptions struct {
	IncludeUsage bool `json:"include_usage,omitempty"`
}

// ============================================================================
// Non-Streaming Response DTOs
// ============================================================================

// ChatResponse is the non-streaming response from the Chat Completions API.
type ChatResponse struct {
	ID      string   `json:"id"`
	Object  string   `json:"object"`
	Created int64    `json:"created"`
	Model   string   `json:"model"`
	Choices []Choice `json:"choices"`
	Usage   *Usage   `json:"usage,omitempty"`
}

// Choice represents a single completion choice in a non-streaming response.
type Choice struct {
	Index        int         `json:"index"`
	Message      ChatMessage `json:"message"`
	FinishReason string      `json:"finish_reason"`
}

// Usage reports token usage from the API response.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
	// PromptTokensDetails contains detailed breakdown of prompt_tokens.
	PromptTokensDetails *PromptTokensDetails `json:"prompt_tokens_details,omitempty"`
}

// PromptTokensDetails provides a breakdown of prompt token counts.
type PromptTokensDetails struct {
	// CachedTokens is the number of tokens retrieved from the prompt cache.
	// Maps to CoreUsage.CachedInputTokens.
	CachedTokens int `json:"cached_tokens,omitempty"`
}

// ============================================================================
// Streaming Response DTOs (SSE data payloads)
// ============================================================================

// ChatStreamChunk is the SSE data payload for each streaming chunk.
// Each data: line contains one ChatStreamChunk.
// The final chunk before the data: [DONE] marker may contain usage.
type ChatStreamChunk struct {
	ID      string         `json:"id"`
	Object  string         `json:"object"`
	Created int64          `json:"created"`
	Model   string         `json:"model"`
	Choices []StreamChoice `json:"choices"`
	Usage   *Usage         `json:"usage,omitempty"` // only on final chunk when stream_options.include_usage
	// Error is set on the terminal mid-stream failure payload. When present the
	// chunk marshals as the OpenAI SSE error envelope ({"error":{...}}) instead
	// of a completion chunk, because a failure must never be reported as a
	// successful finish.
	Error *ChatStreamError `json:"error,omitempty"`
	// AccountingUsage carries the measured usage for bridge-side accounting
	// even when the consumer did not ask for it on the wire. It is never
	// serialized, so a caller that omits stream_options.include_usage does not
	// receive usage it did not request.
	AccountingUsage *Usage `json:"-"`
	// End reports HOW the upstream HTTP body ended, and is set only on the ONE
	// marker chunk the stream reader emits after the last parsed chunk. A closed
	// channel cannot distinguish "the upstream said [DONE]" from "the body just
	// stopped" from "the read failed": all three look identical, so a cut-off
	// generation used to be reported (and billed) as a completed turn. It is
	// metadata about the transport, never wire content, so it is not serialized.
	End StreamEndKind `json:"-"`
	// EndError is the read/scan failure that ended the body when End is
	// StreamEndError. It is the UPSTREAM's failure text, never rendered to a
	// consumer verbatim.
	EndError string `json:"-"`
}

// StreamEndKind reports how an upstream Chat Completions HTTP body ended.
type StreamEndKind string

const (
	// StreamEndUnknown is the zero value: no marker was observed. It is what a
	// channel built in-process (a replay, a test, a synthesized stream) carries,
	// and the adapter treats it exactly like StreamEndEOF.
	StreamEndUnknown StreamEndKind = ""
	// StreamEndDone is the upstream's own `data: [DONE]` marker.
	StreamEndDone StreamEndKind = "done"
	// StreamEndEOF is a body that ended without `data: [DONE]`.
	StreamEndEOF StreamEndKind = "eof"
	// StreamEndError is a body whose read failed (a truncated chunked body, a
	// reset connection, an undecodable payload). The generation may have been
	// cut off mid-answer, so its content can never be presented as complete.
	StreamEndError StreamEndKind = "error"
)

// IsEndMarker reports whether this chunk is the reader's end marker rather than
// upstream content. A marker must never be forwarded, buffered for a trace, or
// serialized onto a consumer wire: it describes the HTTP body, not the answer.
func (c ChatStreamChunk) IsEndMarker() bool { return c.End != StreamEndUnknown }

// ChatStreamError is the OpenAI-compatible error object delivered inside an SSE
// stream after the response has already been committed.
type ChatStreamError struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	// Code is normalized to a STRING on the wire. Providers do not agree on its
	// type — the documented shape is a string, but plenty of OpenAI-compatible
	// upstreams send a NUMBER ({"code":429}) or null — and a strict string field
	// made encoding/json reject the WHOLE envelope, so a mid-stream failure was
	// dropped as an unparseable keep-alive line and the turn could be reported as
	// a success. Decoding therefore accepts any JSON scalar.
	Code string `json:"code,omitempty"`
}

// UnmarshalJSON decodes an error object whose `code` may be a string, a number,
// a boolean or null. Every scalar is normalized to its textual form; an absent or
// null code is empty.
func (e *ChatStreamError) UnmarshalJSON(data []byte) error {
	type alias ChatStreamError
	aux := struct {
		Code json.RawMessage `json:"code"`
		*alias
	}{alias: (*alias)(e)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	e.Code = normalizeStreamErrorCode(aux.Code)
	return nil
}

// normalizeStreamErrorCode renders an arbitrary JSON `code` value as the string
// the wire carries. A malformed value is kept as its literal text rather than
// dropping the envelope: an error the consumer cannot fully decode is still an
// error, never a successful finish.
func normalizeStreamErrorCode(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}
	if unquoted, err := strconv.Unquote(trimmed); err == nil {
		return unquoted
	}
	return trimmed
}

// MarshalJSON renders either a completion chunk or the SSE error envelope. A
// committed stream that fails must end with the error object alone: emitting a
// chunk with a synthetic finish_reason would tell the client the completion
// succeeded.
func (c ChatStreamChunk) MarshalJSON() ([]byte, error) {
	if c.Error != nil {
		return json.Marshal(struct {
			Error *ChatStreamError `json:"error"`
		}{Error: c.Error})
	}
	type alias ChatStreamChunk
	return json.Marshal(alias(c))
}

// StreamChoice represents a single streaming choice with delta content.
type StreamChoice struct {
	Index        int    `json:"index"`
	Delta        Delta  `json:"delta"`
	FinishReason string `json:"finish_reason,omitempty"`
}

// Delta contains the incremental content for a streaming choice.
type Delta struct {
	Role      string     `json:"role,omitempty"`
	Content   string     `json:"content,omitempty"`
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
	// ReasoningContent is used by providers like DeepSeek to stream
	// chain-of-thought reasoning. Must be passed back in follow-up messages.
	ReasoningContent string `json:"reasoning_content,omitempty"`
}

// UnmarshalJSON tolerates both shapes of delta.content: the plain string
// form and the block-array form some OpenAI-compatible upstreams emit.
// Text blocks concatenate into Content in wire order; thinking blocks
// (string or array form) concatenate into ReasoningContent. Unknown block
// types are skipped. Anything else returns an error — the stream reader
// drops that chunk with today's Warn+continue.
func (d *Delta) UnmarshalJSON(data []byte) error {
	type wireDelta struct {
		Role             string          `json:"role"`
		Content          json.RawMessage `json:"content"`
		ToolCalls        []ToolCall      `json:"tool_calls"`
		ReasoningContent string          `json:"reasoning_content"`
	}
	var w wireDelta
	if err := json.Unmarshal(data, &w); err != nil {
		return err
	}
	d.Role, d.ToolCalls, d.ReasoningContent, d.Content = w.Role, w.ToolCalls, w.ReasoningContent, ""
	if len(w.Content) == 0 || string(w.Content) == "null" {
		return nil
	}
	var s string
	if err := json.Unmarshal(w.Content, &s); err == nil {
		d.Content = s
		return nil
	}
	var blocks []map[string]json.RawMessage
	if err := json.Unmarshal(w.Content, &blocks); err != nil {
		return fmt.Errorf("delta content must be a string or an array of content blocks: %w", err)
	}
	for _, b := range blocks {
		var typ string
		if raw, ok := b["type"]; ok {
			_ = json.Unmarshal(raw, &typ)
		}
		switch typ {
		case "text":
			var text string
			if raw, ok := b["text"]; ok {
				_ = json.Unmarshal(raw, &text)
			}
			d.Content += text
		case "thinking":
			d.ReasoningContent += extractThinkingText(b["thinking"])
		}
	}
	return nil
}
