package main

import (
	"strconv"
	"testing"
)

func TestCaptureRejectsMismatchedMessageDelta(t *testing.T) {
	s := sseOutcomeSniffer{path: "/v1/messages"}
	for _, payload := range []string{
		`{"type":"message_start","message":{"id":"m","type":"message","role":"assistant"}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"answer"}}`,
	} {
		if why := s.observe([]byte(payload)); why != "" {
			t.Fatal(why)
		}
	}
	if why := s.observe([]byte(`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{}"}}`)); why == "" {
		t.Fatal("accepted mismatched block delta")
	}
}

func TestCaptureRejectsMalformedChatToolArguments(t *testing.T) {
	for _, args := range []string{"", "{broken"} {
		s := sseOutcomeSniffer{path: "/v1/chat/completions"}
		first := `{"id":"c","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call","type":"function","function":{"name":"tool","arguments":` + strconv.Quote(args) + `}}]}}]}`
		if why := s.observe([]byte(first)); why != "" {
			t.Fatal(why)
		}
		if why := s.observe([]byte(`{"id":"c","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`)); why == "" {
			t.Fatal("accepted invalid streamed arguments")
		}
	}
	if why := collectedEvidence("/v1/chat/completions", []byte(`{"id":"c","object":"chat.completion","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"call","type":"function","function":{"name":"tool","arguments":"oops"}}]}}]}`)); why == "" {
		t.Fatal("accepted invalid collected arguments")
	}
}

func TestCaptureAcceptsFragmentedChatToolArguments(t *testing.T) {
	s := sseOutcomeSniffer{path: "/v1/chat/completions"}
	for _, payload := range []string{
		`{"id":"c","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call","type":"function","function":{"name":"tool","arguments":"{\"a\":"}}]}}]}`,
		`{"id":"c","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}}]}`,
		`{"id":"c","object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
	} {
		if why := s.observe([]byte(payload)); why != "" {
			t.Fatal(why)
		}
	}
	if !s.sawSemantic || !s.chatFinish {
		t.Fatal("complete fragmented tool call was not recognized")
	}
}
