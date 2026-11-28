// Package server tests for managed ordered wrappers on the HTTP inbounds (story
// 4B).
//
// The suite covers all three inbounds — Responses, Anthropic Messages and Chat
// Completions — over mixed-protocol wrappers, and pins the contracts the design
// requires: native errors, both synthesized tool-argument forms, Chat usage-only
// chunks, Messages block order, Responses nested model identity, store handling
// and continuation affinity. Legacy single-target routes are verified unchanged.
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"providerbridge/internal/config"
	"providerbridge/internal/service/provider"
)

// orderedMessagesBody builds a minimal Anthropic Messages request body.
func orderedMessagesBody(model string, stream bool, extra map[string]any) string {
	body := map[string]any{
		"model":      model,
		"max_tokens": 64,
		"messages":   []map[string]any{{"role": "user", "content": "hello"}},
	}
	if stream {
		body["stream"] = true
	}
	for key, value := range extra {
		body[key] = value
	}
	encoded, _ := json.Marshal(body)
	return string(encoded)
}

// orderedChatBody builds a minimal Chat Completions request body.
func orderedChatBody(model string, stream bool, extra map[string]any) string {
	body := map[string]any{
		"model":    model,
		"messages": []map[string]any{{"role": "user", "content": "hello"}},
	}
	if stream {
		body["stream"] = true
	}
	for key, value := range extra {
		body[key] = value
	}
	encoded, _ := json.Marshal(body)
	return string(encoded)
}

// ============================================================================
// Responses inbound, mixed protocol
// ============================================================================

// TestOrderedRoutingResponsesMixedProtocol checks a wrapper whose first member is
// an anthropic upstream that fails and whose second is a raw Responses upstream:
// the raw member serves, the client sees the public wrapper ID everywhere, and
// billing keeps the actual offer.
func TestOrderedRoutingResponsesMixedProtocol(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "anth", Protocol: config.ProtocolAnthropic, Models: []string{"m-anth"},
				Handler: func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusInternalServerError)
					fmt.Fprint(w, `{"error":{"message":"boom"}}`)
				}},
			{Key: "raw", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-raw"}},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{
			{Provider: "anth", Model: "m-anth"},
			{Provider: "raw", Model: "m-raw"},
		}),
	})

	// store=false makes the anthropic member eligible; it fails, and the raw
	// member serves the request.
	recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	var response map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got := response["model"]; got != "coding" {
		t.Fatalf("response model = %v, want the public wrapper ID %q", got, "coding")
	}
	if env.upstreams["anth"].Calls() != 1 || env.upstreams["raw"].Calls() != 1 {
		t.Fatalf("calls = %d/%d, want 1/1", env.upstreams["anth"].Calls(), env.upstreams["raw"].Calls())
	}
	// The actual offer is still what the upstream saw.
	if !strings.Contains(env.upstreams["raw"].LastBody(), `"model":"m-raw"`) {
		t.Fatalf("upstream request lost the actual offer identity: %s", env.upstreams["raw"].LastBody())
	}
}

// TestOrderedRoutingResponsesNestedModelIdentity checks every nested model field
// of a raw Responses stream reports the public wrapper ID, including the nested
// response snapshots, while the lifecycle stays single.
func TestOrderedRoutingResponsesNestedModelIdentity(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "raw", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-raw"}},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "raw", Model: "m-raw"}}),
	})

	recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", true, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	if strings.Contains(body, `"m-raw"`) {
		t.Fatalf("upstream model identity leaked to the client:\n%s", body)
	}
	if !strings.Contains(body, `"model":"coding"`) {
		t.Fatalf("public wrapper identity missing:\n%s", body)
	}
	if strings.Count(body, "event: response.created") != 1 {
		t.Fatalf("expected exactly one lifecycle start:\n%s", body)
	}
}

// TestOrderedRoutingResponsesStoreFlags checks store handling: omitted means
// true (raw member only), false admits every HTTP member, true admits only the
// member with verified storage semantics.
func TestOrderedRoutingResponsesStoreFlags(t *testing.T) {
	providers := []orderedProviderSpec{
		{Key: "anth", Protocol: config.ProtocolAnthropic, Models: []string{"m-anth"}},
		{Key: "raw", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-raw"}},
	}
	routes := orderedWrapperRoutes("coding", []config.RouteMember{
		{Provider: "anth", Model: "m-anth"},
		{Provider: "raw", Model: "m-raw"},
	})

	t.Run("omitted_is_true", func(t *testing.T) {
		env := newOrderedEnv(t, orderedEnvConfig{Providers: providers, Routes: routes})
		recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", false, nil))
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
		}
		if env.upstreams["anth"].Calls() != 0 {
			t.Fatalf("anthropic member served a store=true request (%d calls)", env.upstreams["anth"].Calls())
		}
		if env.upstreams["raw"].Calls() != 1 {
			t.Fatalf("raw calls = %d, want 1", env.upstreams["raw"].Calls())
		}
	})

	t.Run("explicit_false_admits_all", func(t *testing.T) {
		env := newOrderedEnv(t, orderedEnvConfig{Providers: providers, Routes: routes})
		recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{"store": false}))
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
		}
		if env.upstreams["anth"].Calls() != 1 {
			t.Fatalf("anthropic calls = %d, want 1 for store=false", env.upstreams["anth"].Calls())
		}
	})

	t.Run("explicit_true_requires_storage", func(t *testing.T) {
		env := newOrderedEnv(t, orderedEnvConfig{Providers: providers, Routes: routes})
		recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{"store": true}))
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
		}
		if env.upstreams["anth"].Calls() != 0 {
			t.Fatalf("anthropic calls = %d, want 0", env.upstreams["anth"].Calls())
		}
	})
}

// TestOrderedRoutingResponsesContinuationAffinity checks a previous_response_id
// never crosses members: an ambiguous wrapper is rejected natively, while a
// wrapper with exactly one storage member pins to it.
func TestOrderedRoutingResponsesContinuationAffinity(t *testing.T) {
	t.Run("ambiguous_wrapper_rejected", func(t *testing.T) {
		env := newOrderedEnv(t, orderedEnvConfig{
			Providers: []orderedProviderSpec{
				{Key: "raw-a", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-a"}},
				{Key: "raw-b", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-b"}},
			},
			Routes: orderedWrapperRoutes("coding", []config.RouteMember{
				{Provider: "raw-a", Model: "m-a"},
				{Provider: "raw-b", Model: "m-b"},
			}),
		})
		recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{
			"store":                false,
			"previous_response_id": "resp_prior",
		}))
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 (body=%s)", recorder.Code, recorder.Body.String())
		}
		if !strings.Contains(recorder.Body.String(), "previous_response_id") {
			t.Fatalf("400 must name the unsupported field: %s", recorder.Body.String())
		}
		if env.upstreams["raw-a"].Calls() != 0 || env.upstreams["raw-b"].Calls() != 0 {
			t.Fatal("no member may be dispatched without recorded affinity")
		}
	})

	t.Run("single_storage_member_pins", func(t *testing.T) {
		env := newOrderedEnv(t, orderedEnvConfig{
			Providers: []orderedProviderSpec{
				{Key: "anth", Protocol: config.ProtocolAnthropic, Models: []string{"m-anth"}},
				{Key: "raw", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-raw"}},
			},
			Routes: orderedWrapperRoutes("coding", []config.RouteMember{
				{Provider: "anth", Model: "m-anth"},
				{Provider: "raw", Model: "m-raw"},
			}),
		})
		recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{
			"store":                false,
			"previous_response_id": "resp_prior",
		}))
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
		}
		if env.upstreams["anth"].Calls() != 0 {
			t.Fatalf("anthropic calls = %d, want 0 (continuation stays on the storage domain)", env.upstreams["anth"].Calls())
		}
		if env.upstreams["raw"].Calls() != 1 {
			t.Fatalf("raw calls = %d, want 1", env.upstreams["raw"].Calls())
		}
	})
}

// ============================================================================
// Messages inbound
// ============================================================================

// TestOrderedRoutingMessagesMixedProtocol checks a Messages request served by a
// mixed wrapper: the chat member fails, the anthropic member serves, the stream
// keeps the documented block order and the public model identity.
func TestOrderedRoutingMessagesMixedProtocol(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "chat", Protocol: config.ProtocolOpenAIChat, Models: []string{"m-chat"},
				Handler: func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusInternalServerError)
					fmt.Fprint(w, `{"error":{"message":"boom"}}`)
				}},
			{Key: "anth", Protocol: config.ProtocolAnthropic, Models: []string{"m-anth"}},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{
			{Provider: "chat", Model: "m-chat"},
			{Provider: "anth", Model: "m-anth"},
		}),
	})

	// Non-streaming.
	recorder := env.doMessages(context.Background(), orderedMessagesBody("coding", false, nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	var message map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &message); err != nil {
		t.Fatalf("decode message: %v", err)
	}
	if got := message["model"]; got != "coding" {
		t.Fatalf("message model = %v, want the public wrapper ID", got)
	}

	// Streaming: block order must be message_start, content_block_start,
	// content_block_delta(s), content_block_stop, message_delta, message_stop.
	streamed := env.doMessages(context.Background(), orderedMessagesBody("coding", true, nil))
	if streamed.Code != http.StatusOK {
		t.Fatalf("stream status = %d, want 200 (body=%s)", streamed.Code, streamed.Body.String())
	}
	order := []string{"message_start", "content_block_start", "content_block_delta",
		"content_block_stop", "message_delta", "message_stop"}
	position := 0
	for _, line := range strings.Split(streamed.Body.String(), "\n") {
		if !strings.HasPrefix(line, "event: ") {
			continue
		}
		name := strings.TrimPrefix(line, "event: ")
		if name == "ping" {
			// Keep-alive pings may appear anywhere in the sequence.
			continue
		}
		for position < len(order) && order[position] != name {
			position++
		}
		if position == len(order) {
			t.Fatalf("unexpected block order at %q:\n%s", name, streamed.Body.String())
		}
	}
	if position != len(order)-1 {
		t.Fatalf("incomplete Messages block sequence:\n%s", streamed.Body.String())
	}
	if strings.Contains(streamed.Body.String(), `"model":"m-anth"`) {
		t.Fatalf("actual offer leaked into message_start:\n%s", streamed.Body.String())
	}
	if !strings.Contains(streamed.Body.String(), `"model":"coding"`) {
		t.Fatalf("public identity missing from message_start:\n%s", streamed.Body.String())
	}
}

// TestOrderedRoutingMessagesCountTokensNoTurn checks count_tokens never starts an
// upstream attempt for a wrapper.
func TestOrderedRoutingMessagesCountTokensNoTurn(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "anth", Protocol: config.ProtocolAnthropic, Models: []string{"m-anth"}},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "anth", Model: "m-anth"}}),
	})
	body := orderedMessagesBody("coding", false, nil)
	req := newJSONRequest(t, "/v1/messages/count_tokens", body)
	recorder := recordRequest(t, env, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	if env.upstreams["anth"].Calls() != 0 {
		t.Fatalf("count_tokens dispatched %d upstream attempts, want 0", env.upstreams["anth"].Calls())
	}
}

// ============================================================================
// Chat inbound
// ============================================================================

// TestOrderedRoutingChatMixedProtocol checks a Chat request served by a mixed
// wrapper: the anthropic member fails, the chat member serves, the stream keeps
// its usage-only chunk, tool arguments are JSON strings and the model identity is
// the public wrapper ID.
func TestOrderedRoutingChatMixedProtocol(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "anth", Protocol: config.ProtocolAnthropic, Models: []string{"m-anth"},
				Handler: func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusInternalServerError)
					fmt.Fprint(w, `{"error":{"message":"boom"}}`)
				}},
			{Key: "chat", Protocol: config.ProtocolOpenAIChat, Models: []string{"m-chat"}},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{
			{Provider: "anth", Model: "m-anth"},
			{Provider: "chat", Model: "m-chat"},
		}),
	})

	// Non-streaming.
	recorder := env.doChat(context.Background(), orderedChatBody("coding", false, nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	var response map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got := response["model"]; got != "coding" {
		t.Fatalf("chat response model = %v, want the public wrapper ID", got)
	}

	// Streaming: usage-only chunk and public model on every chunk.
	streamed := env.doChat(context.Background(), orderedChatBody("coding", true, map[string]any{
		"stream_options": map[string]any{"include_usage": true},
	}))
	if streamed.Code != http.StatusOK {
		t.Fatalf("stream status = %d, want 200 (body=%s)", streamed.Code, streamed.Body.String())
	}
	body := streamed.Body.String()
	if !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("chat stream missing the terminal marker:\n%s", body)
	}
	if !strings.Contains(body, `"usage"`) {
		t.Fatalf("chat stream missing the usage-only chunk:\n%s", body)
	}
	if strings.Contains(body, `"model":"m-chat"`) {
		t.Fatalf("actual offer leaked into a chunk:\n%s", body)
	}
	if !strings.Contains(body, `"model":"coding"`) {
		t.Fatalf("public identity missing from chunks:\n%s", body)
	}
}

// TestOrderedRoutingChatToolArgumentsAreJSONStrings checks both synthesized tool
// argument forms survive the ordered path: incremental deltas and the
// complete-arguments event, both as JSON strings.
func TestOrderedRoutingChatToolArgumentsAreJSONStrings(t *testing.T) {
	toolUpstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		frames := []string{
			`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"m-tools","choices":[{"index":0,"delta":{"role":"assistant","tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"lookup","arguments":""}}]},"finish_reason":null}]}

`,
			`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"m-tools","choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"q\":\"a\"}"}}]},"finish_reason":null}]}

`,
			`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"m-tools","choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}

`,
			"data: [DONE]\n\n",
		}
		for _, frame := range frames {
			fmt.Fprint(w, frame)
		}
	})

	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "tools", Protocol: config.ProtocolOpenAIChat, Models: []string{"m-tools"}, Handler: toolUpstream},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "tools", Model: "m-tools"}}),
	})

	tools := []map[string]any{{
		"type": "function",
		"function": map[string]any{
			"name":       "lookup",
			"parameters": map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"type": "string"}}},
		},
	}}
	recorder := env.doChat(context.Background(), orderedChatBody("coding", true, map[string]any{"tools": tools}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	if !strings.Contains(body, `"finish_reason":"tool_calls"`) {
		t.Fatalf("tool call finish reason missing:\n%s", body)
	}
	// Every emitted tool-call argument fragment must be a JSON string, never an
	// object: clients parse the string.
	for _, line := range strings.Split(body, "\n") {
		if !strings.Contains(line, `"arguments"`) {
			continue
		}
		if strings.Contains(line, `"arguments":{`) {
			t.Fatalf("tool arguments are not JSON strings:\n%s", line)
		}
	}
}

// ============================================================================
// Legacy paths stay unchanged
// ============================================================================

// TestOrderedRoutingLegacyRouteUnchanged checks a single-target route keeps the
// historical behavior: no ordered coordination, no model rewrite, and the
// existing candidate fallback semantics.
func TestOrderedRoutingLegacyRouteUnchanged(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "raw", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-raw"}},
		},
		Routes: map[string]provider.ModelRoute{
			"legacy": {Provider: "raw", Name: "m-raw"},
		},
	})

	recorder := env.doResponses(context.Background(), orderedResponsesBody("legacy", false, nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	var response map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if got := response["model"]; got != "m-raw" {
		t.Fatalf("legacy response model = %v, want the upstream model unchanged", got)
	}
	rt := env.srv.orderedRuntimeFor()
	if len(rt.health.entries) != 0 {
		t.Fatalf("legacy path recorded attempt health: %+v", rt.health.entries)
	}
}

// TestOrderedRoutingResponsesAdapterStreaming checks a mixed wrapper whose
// anthropic member serves a Responses stream through the adapter path: the
// lifecycle is single, the content arrives, and the nested model identity is the
// public wrapper ID.
func TestOrderedRoutingResponsesAdapterStreaming(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "anth", Protocol: config.ProtocolAnthropic, Models: []string{"m-anth"}},
			{Key: "raw", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-raw"},
				Handler: func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusInternalServerError)
					fmt.Fprint(w, `{"error":{"message":"boom"}}`)
				}},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{
			{Provider: "raw", Model: "m-raw"},
			{Provider: "anth", Model: "m-anth"},
		}),
	})

	recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", true, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	if !strings.Contains(body, "response.output_text.delta") || !strings.Contains(body, "response.completed") {
		t.Fatalf("adapter streaming produced no content lifecycle:\n%s", body)
	}
	if strings.Count(body, "event: response.created") != 1 {
		t.Fatalf("expected exactly one lifecycle start:\n%s", body)
	}
	if strings.Contains(body, `"model":"m-anth"`) {
		t.Fatalf("actual offer leaked into the stream:\n%s", body)
	}
	if !strings.Contains(body, `"model":"coding"`) {
		t.Fatalf("public identity missing from the stream:\n%s", body)
	}
	if env.upstreams["anth"].Calls() != 1 {
		t.Fatalf("anth calls = %d, want 1", env.upstreams["anth"].Calls())
	}
}
