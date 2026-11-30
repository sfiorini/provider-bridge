// The upstream capture validates bounded response evidence without changing the
// body forwarded by the proxy.
package main

import (
	"bytes"
	"encoding/json"
	"strings"
)

const maxSniffedFrame = 256 << 10

// sseOutcomeSniffer classifies complete SSE events from the request's own wire.
type sseOutcomeSniffer struct {
	path       string
	line       []byte
	data       []byte
	event      string
	frameBytes int

	sawData     bool
	sawSemantic bool
	sawTerminal bool

	id           string
	messageEnd   bool
	chatFinish   bool
	blockIndex   *int
	blockType    string
	chatTools    map[int]*capturedTool
	chatFunction *capturedTool
}

type capturedTool struct{ id, kind, name, arguments string }

func (s *sseOutcomeSniffer) feed(p []byte) (string, bool) {
	for len(p) != 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			i = len(p) - 1
		}
		piece := p[:i+1]
		p = p[i+1:]
		s.frameBytes += len(piece)
		if s.frameBytes > maxSniffedFrame {
			return "SSE event exceeds the capture bound", true
		}
		s.line = append(s.line, piece...)
		if piece[len(piece)-1] != '\n' {
			continue
		}
		line := strings.TrimSuffix(string(s.line[:len(s.line)-1]), "\r")
		s.line = s.line[:0]
		if line != "" {
			field, value, _ := strings.Cut(line, ":")
			value = strings.TrimPrefix(value, " ")
			switch field {
			case "event":
				s.event = value
			case "data":
				s.data = append(s.data, value...)
				s.data = append(s.data, '\n')
			}
			continue
		}

		var reason string
		switch {
		case len(s.data) != 0:
			s.sawData = true
			reason = s.observe(bytes.TrimSpace(s.data))
		case s.event != "":
			reason = "SSE event has no data"
		}
		s.event = ""
		s.data = s.data[:0]
		s.frameBytes = 0
		if reason != "" {
			return reason, true
		}
	}
	return "", false
}

func (s *sseOutcomeSniffer) observe(data []byte) string {
	isChat := strings.HasSuffix(s.path, "/completions")
	if isChat && string(data) == "[DONE]" && s.event == "" && s.chatFinish && !s.sawTerminal {
		s.sawTerminal = true
		return ""
	}

	var p generationPayload
	if !decodeGeneration(data, &p) {
		return "malformed SSE payload"
	}
	if reason := p.failure(); reason != "" {
		return reason
	}
	if s.event != "" && s.event != p.Type {
		return "SSE event and payload types disagree"
	}
	switch {
	case strings.HasSuffix(s.path, "/responses"):
		if s.sawTerminal {
			return "unexpected event after the Responses terminal"
		}
		switch p.Type {
		case "response.created", "response.in_progress":
			if p.Response == nil || strings.TrimSpace(p.Response.ID) == "" || (s.id != "" && p.Response.ID != s.id) {
				return "invalid Responses lifecycle snapshot"
			}
			s.id = p.Response.ID
		case "response.completed", "response.incomplete":
			status := strings.TrimPrefix(p.Type, "response.")
			if p.Response == nil || !p.Response.successfulResponse(status) || (s.id != "" && p.Response.ID != s.id) {
				return "invalid Responses terminal snapshot"
			}
			// The complete snapshot provides independent content evidence even if
			// the provider did not emit separate text or argument deltas.
			s.sawSemantic, s.sawTerminal = true, true
		case "response.output_text.delta", "response.refusal.delta", "response.function_call_arguments.delta",
			"response.reasoning_summary_text.delta":
			var delta *string
			if json.Unmarshal(p.Delta, &delta) != nil || delta == nil {
				return "invalid Responses text or arguments delta"
			}
		case "response.output_text.done", "response.reasoning_summary_text.done":
			if p.Text == nil {
				return "invalid Responses text done event"
			}
		case "response.function_call_arguments.done":
			if p.Arguments == nil {
				return "invalid Responses arguments done event"
			}
		case "response.output_item.done":
			if p.Item == nil || p.Item.Type == "" {
				return "invalid Responses item done event"
			}
		case "response.content_part.done":
			if p.Part == nil || p.Part.Type == "" {
				return "invalid Responses part done event"
			}
		default:
			if !strings.HasPrefix(p.Type, "response.") {
				return "unexpected event on the Responses wire"
			}
		}
	case strings.HasSuffix(s.path, "/messages"):
		if s.sawTerminal {
			return "unexpected event after the Messages terminal"
		}
		switch p.Type {
		case "ping":
		case "message_start":
			if s.id != "" || p.Message == nil || !p.Message.isMessage() {
				return "invalid Messages start snapshot"
			}
			s.id = p.Message.ID
		case "content_block_start":
			if s.id == "" || s.messageEnd || s.blockIndex != nil || p.Index == nil || *p.Index < 0 ||
				p.ContentBlock == nil || p.ContentBlock.Type == "" {
				return "invalid Messages content block"
			}
			s.blockIndex, s.blockType = p.Index, p.ContentBlock.Type
			s.sawSemantic = s.sawSemantic || p.ContentBlock.messageContent()
		case "content_block_delta":
			var delta generationContent
			if !s.matchesBlock(p.Index) || !decodeGeneration(p.Delta, &delta) || delta.Type == "" {
				return "invalid Messages content delta"
			}
			var raw map[string]json.RawMessage
			_ = json.Unmarshal(p.Delta, &raw)
			field := ""
			switch {
			case s.blockType == "text" && delta.Type == "text_delta":
				field = "text"
			case s.blockType == "thinking" && delta.Type == "thinking_delta":
				field = "thinking"
			case s.blockType == "thinking" && delta.Type == "signature_delta":
				field = "signature"
			case (s.blockType == "tool_use" || s.blockType == "server_tool_use") && delta.Type == "input_json_delta":
				field = "partial_json"
			default:
				return "Messages delta does not match content block"
			}
			var value string
			if len(raw[field]) == 0 || json.Unmarshal(raw[field], &value) != nil {
				return "invalid Messages delta field"
			}
			s.sawSemantic = s.sawSemantic || (s.blockType == "text" && delta.Type == "text_delta" && delta.Text != "") ||
				(s.blockType == "thinking" && delta.Type == "thinking_delta" && delta.Thinking != "")
		case "content_block_stop":
			if !s.matchesBlock(p.Index) {
				return "invalid Messages block stop"
			}
			s.blockIndex = nil
		case "message_delta":
			var delta generationPayload
			if s.id == "" || s.messageEnd || s.blockIndex != nil || !decodeGeneration(p.Delta, &delta) {
				return "invalid Messages terminal delta"
			}
			if delta.StopReason != "" {
				if !messageStop(delta.StopReason) {
					return "invalid Messages stop reason"
				}
				s.messageEnd = true
			}
		case "message_stop":
			if !s.messageEnd {
				return "Messages stop has no terminal delta"
			}
			s.sawTerminal = true
		default:
			return "unexpected event on the Messages wire"
		}
	case isChat:
		if s.sawTerminal || strings.TrimSpace(p.ID) == "" || (s.id != "" && p.ID != s.id) || p.Object != s.chatObject(true) || p.Choices == nil {
			return "invalid completion chunk"
		}
		s.id = p.ID
		if len(p.Choices) == 0 && s.chatFinish && p.Usage != nil {
			return ""
		}
		if len(p.Choices) != 1 || s.chatFinish {
			return "invalid completion choice sequence"
		}
		choice := p.Choices[0]
		isChatCompletions := p.Object == "chat.completion.chunk"
		if choice.Index == nil || *choice.Index != 0 || (isChatCompletions && choice.Delta == nil) {
			return "invalid completion choice"
		}
		if isChatCompletions {
			s.sawSemantic = s.sawSemantic || choice.Delta.hasContent()
			if s.chatTools == nil {
				s.chatTools = make(map[int]*capturedTool)
			}
			for _, call := range choice.Delta.ToolCalls {
				if call.Index == nil || *call.Index < 0 {
					return "invalid completion tool index"
				}
				t := s.chatTools[*call.Index]
				if t == nil {
					t = &capturedTool{}
					s.chatTools[*call.Index] = t
				}
				t.id += call.ID
				t.kind += call.Type
				t.name += call.Function.Name
				t.arguments += call.Function.Arguments
			}
			if f := choice.Delta.FunctionCall; f != nil {
				if s.chatFunction == nil {
					s.chatFunction = &capturedTool{}
				}
				s.chatFunction.name += f.Name
				s.chatFunction.arguments += f.Arguments
			}
		} else {
			s.sawSemantic = s.sawSemantic || choice.Text != ""
		}
		if choice.FinishReason != "" {
			if !completionStop(choice.FinishReason) {
				return "invalid completion finish reason"
			}
			for _, t := range s.chatTools {
				if t.kind != "function" || strings.TrimSpace(t.id) == "" || strings.TrimSpace(t.name) == "" || !validArguments(t.arguments) {
					return "invalid completion tool call"
				}
				s.sawSemantic = true
			}
			if s.chatFunction != nil {
				if strings.TrimSpace(s.chatFunction.name) == "" || !validArguments(s.chatFunction.arguments) {
					return "invalid completion function call"
				}
				s.sawSemantic = true
			}
			if choice.FinishReason == "tool_calls" && len(s.chatTools) == 0 || choice.FinishReason == "function_call" && s.chatFunction == nil {
				return "missing completion tool call"
			}
			s.chatFinish = true
		}
	}
	return ""
}

func (s *sseOutcomeSniffer) matchesBlock(index *int) bool {
	return s.blockIndex != nil && index != nil && *s.blockIndex == *index
}

func (s *sseOutcomeSniffer) chatObject(stream bool) string {
	if !strings.HasSuffix(s.path, "/chat/completions") {
		return "text_completion"
	}
	if stream {
		return "chat.completion.chunk"
	}
	return "chat.completion"
}

type generationPayload struct {
	Index             *int               `json:"index"`
	Text              *string            `json:"text"`
	Arguments         *string            `json:"arguments"`
	Item              *generationContent `json:"item"`
	Part              *generationContent `json:"part"`
	ID                string             `json:"id"`
	Type              string             `json:"type"`
	Object            string             `json:"object"`
	Status            string             `json:"status"`
	Role              string             `json:"role"`
	StopReason        string             `json:"stop_reason"`
	IncompleteDetails *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`

	Error        json.RawMessage     `json:"error"`
	Usage        map[string]any      `json:"usage"`
	Output       []generationContent `json:"output"`
	Content      []generationContent `json:"content"`
	ContentBlock *generationContent  `json:"content_block"`
	Delta        json.RawMessage     `json:"delta"`
	Message      *generationPayload  `json:"message"`
	Response     *generationPayload  `json:"response"`
	Choices      []struct {
		Index        *int               `json:"index"`
		Text         string             `json:"text"`
		FinishReason string             `json:"finish_reason"`
		Message      *completionContent `json:"message"`
		Delta        *completionContent `json:"delta"`
	} `json:"choices"`
}

type generationContent struct {
	Type      string              `json:"type"`
	ID        string              `json:"id"`
	CallID    string              `json:"call_id"`
	Name      string              `json:"name"`
	Role      string              `json:"role"`
	Text      string              `json:"text"`
	Thinking  string              `json:"thinking"`
	Refusal   string              `json:"refusal"`
	Input     json.RawMessage     `json:"input"`
	Arguments string              `json:"arguments"`
	Content   []generationContent `json:"content"`
	Summary   []generationContent `json:"summary"`
}

type completionContent struct {
	Role      string `json:"role"`
	Content   string `json:"content"`
	Reasoning string `json:"reasoning_content"`
	Refusal   string `json:"refusal"`
	ToolCalls []struct {
		Index    *int   `json:"index"`
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	} `json:"tool_calls"`
	FunctionCall *struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function_call"`
}

func (c *completionContent) hasContent() bool {
	if c == nil {
		return false
	}
	if c.Content != "" || c.Reasoning != "" || c.Refusal != "" ||
		(c.FunctionCall != nil && strings.TrimSpace(c.FunctionCall.Name) != "" && validArguments(c.FunctionCall.Arguments)) {
		return true
	}
	for _, call := range c.ToolCalls {
		if call.Type == "function" && strings.TrimSpace(call.ID) != "" && strings.TrimSpace(call.Function.Name) != "" && validArguments(call.Function.Arguments) {
			return true
		}
	}
	return false
}

func (c *completionContent) validCalls(reason string) bool {
	if c == nil {
		return false
	}
	for _, call := range c.ToolCalls {
		if call.Type != "function" || strings.TrimSpace(call.ID) == "" || strings.TrimSpace(call.Function.Name) == "" || !validArguments(call.Function.Arguments) {
			return false
		}
	}
	if c.FunctionCall != nil && (strings.TrimSpace(c.FunctionCall.Name) == "" || !validArguments(c.FunctionCall.Arguments)) {
		return false
	}
	return (reason != "tool_calls" || len(c.ToolCalls) != 0) && (reason != "function_call" || c.FunctionCall != nil)
}

func validArguments(value string) bool {
	var obj map[string]any
	return decodeGeneration([]byte(value), &obj)
}

func decodeGeneration(data []byte, dst any) bool {
	trimmed := bytes.TrimSpace(data)
	return len(trimmed) != 0 && trimmed[0] == '{' && json.Unmarshal(trimmed, dst) == nil
}

func (p generationPayload) failure() string {
	raw := p.Error
	failed := p.Type == "error" || p.Type == "response.failed" || p.Status == "failed"
	if p.Response != nil {
		failed = failed || p.Response.Status == "failed"
		if !hasError(raw) {
			raw = p.Response.Error
		}
	}
	if !failed && !hasError(raw) {
		return ""
	}
	var errorObject struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &errorObject) == nil && strings.TrimSpace(errorObject.Message) != "" {
		return "upstream sent an error instead of an answer: " + errorObject.Message
	}
	return "upstream reported a failure instead of an answer"
}

func hasError(raw json.RawMessage) bool {
	return len(raw) != 0 && !bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func (p generationPayload) successfulResponse(status string) bool {
	if p.Object != "response" || strings.TrimSpace(p.ID) == "" || p.Status != status {
		return false
	}
	if status == "incomplete" && (p.IncompleteDetails == nil || strings.TrimSpace(p.IncompleteDetails.Reason) == "") {
		return false
	}
	for _, item := range p.Output {
		switch item.Type {
		case "message":
			for _, part := range item.Content {
				if item.Role == "assistant" && ((part.Type == "output_text" && part.Text != "") ||
					(part.Type == "refusal" && part.Refusal != "")) {
					return true
				}
			}
		case "reasoning":
			for _, part := range item.Summary {
				if part.Type == "summary_text" && part.Text != "" {
					return true
				}
			}
		case "function_call":
			var arguments map[string]any
			if strings.TrimSpace(item.CallID) != "" && strings.TrimSpace(item.Name) != "" &&
				decodeGeneration([]byte(item.Arguments), &arguments) {
				return true
			}
		}
	}
	return false
}

func (p generationPayload) isMessage() bool {
	return p.Type == "message" && p.Role == "assistant" && strings.TrimSpace(p.ID) != ""
}

func (c generationContent) messageContent() bool {
	switch c.Type {
	case "text":
		return c.Text != ""
	case "thinking":
		return c.Thinking != ""
	case "tool_use", "server_tool_use":
		var input map[string]any
		return strings.TrimSpace(c.ID) != "" && strings.TrimSpace(c.Name) != "" && decodeGeneration(c.Input, &input)
	}
	return false
}

func messageStop(reason string) bool {
	switch reason {
	case "end_turn", "max_tokens", "stop_sequence", "tool_use", "pause_turn", "refusal":
		return true
	}
	return false
}

func completionStop(reason string) bool {
	switch reason {
	case "stop", "length", "tool_calls", "function_call", "content_filter":
		return true
	}
	return false
}

func collectedEvidence(path string, data []byte) string {
	var p generationPayload
	if !decodeGeneration(data, &p) {
		return "upstream returned invalid JSON generation evidence"
	}
	if reason := p.failure(); reason != "" {
		return reason
	}
	switch {
	case strings.HasSuffix(path, "/responses"):
		if p.successfulResponse("completed") || p.successfulResponse("incomplete") {
			return ""
		}
	case strings.HasSuffix(path, "/messages"):
		if p.isMessage() && messageStop(p.StopReason) {
			for _, block := range p.Content {
				if block.messageContent() {
					return ""
				}
			}
		}
	case strings.HasSuffix(path, "/completions"):
		sniffer := sseOutcomeSniffer{path: path}
		if strings.TrimSpace(p.ID) != "" && p.Object == sniffer.chatObject(false) {
			for _, choice := range p.Choices {
				if choice.Index == nil || *choice.Index < 0 || !completionStop(choice.FinishReason) {
					continue
				}
				if p.Object == "text_completion" && choice.Text != "" {
					return ""
				}
				if p.Object == "chat.completion" && choice.Message != nil &&
					choice.Message.Role == "assistant" && choice.Message.validCalls(choice.FinishReason) && choice.Message.hasContent() {
					return ""
				}
			}
		}
	}
	return "upstream returned no validated generation content or terminal"
}
