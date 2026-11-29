// Package chat_test: a mid-stream error envelope must survive DECODING.
//
// The envelope's `code` field is not one JSON type on the wire. The documented
// shape is a string, but OpenAI-compatible upstreams routinely send a NUMBER
// ({"error":{"code":429}}) or null. Decoding into a strict string field made
// encoding/json reject the WHOLE chunk, so the reader dropped the error as an
// unparseable keep-alive line: the stream then continued and — after a
// finish_reason — was reported to the consumer as a completed turn that the
// upstream had already rejected. These tests drive the REAL HTTP path (reader +
// adapter) instead of hand-built chunks, because the defect lived in decoding.

package chat_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"providerbridge/internal/format"
	"providerbridge/internal/protocol/chat"
)

// sseUpstream serves one canned SSE body.
func sseUpstream(t *testing.T, body string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, body)
	}))
	t.Cleanup(server.Close)
	return server
}

// coreEventsFromHTTP streams one request through the client and the provider
// adapter, returning the Core events the bridge would render.
func coreEventsFromHTTP(t *testing.T, server *httptest.Server) []format.CoreStreamEvent {
	t.Helper()
	client := chat.NewClient(chat.ClientConfig{
		BaseURL: server.URL,
		APIKey:  "test-key",
		Client:  server.Client(),
	})
	stream, err := client.StreamChat(context.Background(), &chat.ChatRequest{
		Model:    "glm-5",
		Stream:   true,
		Messages: []chat.ChatMessage{{Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatalf("StreamChat: %v", err)
	}
	adapter := chat.NewChatProviderAdapter(1024, nil, format.CorePluginHooks{})
	result, err := adapter.ToCoreStream(context.Background(), stream)
	if err != nil {
		t.Fatalf("ToCoreStream: %v", err)
	}
	var events []format.CoreStreamEvent
	for event := range result.Events {
		events = append(events, event)
	}
	return events
}

// roleChunk / textChunk / finishChunk body lines used by the fixtures.
const (
	chatRoleLine = `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"glm-5","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}` + "\n\n"
	chatTextLine = `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"glm-5","choices":[{"index":0,"delta":{"content":"partial"},"finish_reason":null}]}` + "\n\n"
	chatStopLine = `data: {"id":"c1","object":"chat.completion.chunk","created":1,"model":"glm-5","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"
)

// TestNumericSSEErrorCodeFailsInsteadOfBeingDropped proves a numeric `code` is
// normalized instead of making the whole envelope undecodable: the turn FAILS with
// the upstream's message and the normalized code, and no completion is reported.
func TestNumericSSEErrorCodeFailsInsteadOfBeingDropped(t *testing.T) {
	body := chatRoleLine +
		chatTextLine +
		`data: {"error":{"message":"rate limited","type":"rate_limit_error","code":429}}` + "\n\n"
	events := coreEventsFromHTTP(t, sseUpstream(t, body))

	if got := countEventType(events, format.CoreEventCompleted); got != 0 {
		t.Fatalf("a numeric-code error envelope produced %d completion(s): %+v", got, events)
	}
	failures := eventsOfType(events, format.CoreEventFailed)
	if len(failures) != 1 {
		t.Fatalf("a numeric-code error envelope produced %d failure(s), want exactly 1: %+v", len(failures), events)
	}
	err := failures[0].Error
	if err == nil {
		t.Fatal("the failure event carries no error")
	}
	if !strings.Contains(err.Message, "rate limited") {
		t.Fatalf("failure message = %q, want the upstream's reason", err.Message)
	}
	if err.Code != "429" {
		t.Fatalf("failure code = %q, want the numeric code normalized to \"429\"", err.Code)
	}
	if err.Type != "rate_limit_error" {
		t.Fatalf("failure type = %q, want the upstream's type", err.Type)
	}
}

// TestSSEErrorAfterAFinishReasonFails proves the envelope is still TERMINAL when it
// arrives after the upstream already claimed a finish: the turn that the upstream
// rejected is never rendered as a completed answer.
func TestSSEErrorAfterAFinishReasonFails(t *testing.T) {
	body := chatRoleLine +
		chatTextLine +
		chatStopLine +
		`data: {"error":{"message":"upstream failed after finish","code":500}}` + "\n\n" +
		"data: [DONE]\n\n"
	events := coreEventsFromHTTP(t, sseUpstream(t, body))

	if got := countEventType(events, format.CoreEventCompleted); got != 0 {
		t.Fatalf("an error after the finish produced %d completion(s): %+v", got, events)
	}
	failures := eventsOfType(events, format.CoreEventFailed)
	if len(failures) != 1 {
		t.Fatalf("an error after the finish produced %d failure(s), want exactly 1: %+v", len(failures), events)
	}
	if failures[0].Error == nil || !strings.Contains(failures[0].Error.Message, "upstream failed after finish") {
		t.Fatalf("failure = %+v, want the upstream's reason", failures[0].Error)
	}
}

// TestStringAndNullSSEErrorCodesDecode is the control: a string code and a null
// code both keep the envelope, so the normalization did not trade one blind spot
// for another.
func TestStringAndNullSSEErrorCodesDecode(t *testing.T) {
	for _, tc := range []struct {
		name string
		line string
		want string
	}{
		{name: "string code", line: `data: {"error":{"message":"nope","type":"invalid_request_error","code":"context_length_exceeded"}}`, want: "context_length_exceeded"},
		{name: "null code", line: `data: {"error":{"message":"nope","type":"server_error","code":null}}`, want: ""},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			events := coreEventsFromHTTP(t, sseUpstream(t, chatRoleLine+tc.line+"\n\n"))
			failures := eventsOfType(events, format.CoreEventFailed)
			if len(failures) != 1 || failures[0].Error == nil {
				t.Fatalf("events = %+v, want exactly one failure", events)
			}
			if failures[0].Error.Code != tc.want {
				t.Fatalf("failure code = %q, want %q", failures[0].Error.Code, tc.want)
			}
		})
	}
}

// eventsOfType filters the events of one type.
func eventsOfType(events []format.CoreStreamEvent, eventType format.CoreStreamEventType) []format.CoreStreamEvent {
	var out []format.CoreStreamEvent
	for _, event := range events {
		if event.Type == eventType {
			out = append(out, event)
		}
	}
	return out
}
