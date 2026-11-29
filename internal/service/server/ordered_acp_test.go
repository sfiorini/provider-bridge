// Package server tests for the ACP member executor (story 4C).
//
// Every test name starts with TestOrderedACP so the story gate
// `go test -race ./internal/service/server -run TestOrderedACP` runs exactly this
// suite. The tests drive the real HTTP inbounds against a scripted runner, so
// the assertions are about the consumer wire and the runner RPC that produced it:
//
//   - Responses and Chat Completions in streaming and collected mode over an
//     ACP-only wrapper and a direct ACP slug, with public model identity on every
//     frame and the actual offer kept internally;
//   - unsupported fields (token caps, tools, history, system roles, sampling,
//     storage, images) rejected before any runner turn starts;
//   - Messages rejected with a native 400 naming max_tokens, and mixed wrappers
//     serving the same requests through an eligible HTTP member with zero agent
//     turns;
//   - the failover boundary: turn/start failures fail over, post-acknowledge
//     failures are terminal, and a client cancellation cancels the turn once and
//     closes the connection.
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"providerbridge/internal/acprunner"
	"providerbridge/internal/config"
	"providerbridge/internal/format"
	"providerbridge/internal/service/provider"
)

// ============================================================================
// Scripted runner
// ============================================================================

// orderedFakeRunner is one scripted ACP runner: it records every dial, turn and
// cancellation, and runs a per-test script for each turn it accepts.
type orderedFakeRunner struct {
	mu      sync.Mutex
	dials   int
	closes  int
	cancels int
	starts  []acprunner.TurnRequest
	// startErr makes turn/start fail before any prompt is dispatched.
	startErr error
	// appliedOverride replaces the acknowledged model option (a runner that
	// cannot confirm the requested selection).
	appliedOverride string
	// script drives one accepted turn. Nil uses the default success script.
	script func(stream *orderedFakeTurnStream)
}

// orderedFakeTurnStream is the ordered update stream of one scripted turn.
type orderedFakeTurnStream struct {
	turnID string
	runner *orderedFakeRunner

	mu        sync.Mutex
	applied   string
	closed    bool
	events    chan acprunner.TurnEvent
	cancelled chan struct{}
	cancelOnc sync.Once
}

// Start is the runner's acknowledgement; the applied option is always the
// requested one unless a test overrides it.
func (s *orderedFakeTurnStream) Start() acprunner.TurnStart {
	s.mu.Lock()
	defer s.mu.Unlock()
	return acprunner.TurnStart{
		TurnID:             s.turnID,
		RunnerGeneration:   1,
		AppliedModelOption: s.applied,
	}
}

// Events yields updates then exactly one terminal event.
func (s *orderedFakeTurnStream) Events() <-chan acprunner.TurnEvent { return s.events }

// Cancel records exactly one cancellation and resolves the turn as cancelled,
// like the runner does after draining the agent.
func (s *orderedFakeTurnStream) Cancel(ctx context.Context) (acprunner.CancelResult, error) {
	s.cancelOnc.Do(func() {
		s.runner.mu.Lock()
		s.runner.cancels++
		s.runner.mu.Unlock()
		close(s.cancelled)
	})
	s.terminal(acprunner.TurnResult{
		TurnID:  s.turnID,
		Outcome: acprunner.OutcomeCancelled,
		EndedAt: time.Now().UTC(),
	})
	return acprunner.CancelResult{TurnID: s.turnID, Found: true}, nil
}

// update sends one ordered update; it reports false once the stream is closed.
func (s *orderedFakeTurnStream) update(update acprunner.TurnUpdate) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	update.TurnID = s.turnID
	s.events <- acprunner.TurnEvent{Update: &update}
	return true
}

// terminal sends the single terminal result and closes the stream.
func (s *orderedFakeTurnStream) terminal(result acprunner.TurnResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	result.TurnID = s.turnID
	s.events <- acprunner.TurnEvent{Terminal: &result}
	close(s.events)
}

// dial returns a connection bound to this runner and counts the dial.
func (r *orderedFakeRunner) dial(ctx context.Context, acp config.ACPProviderConfig) (acpTurnClient, error) {
	r.mu.Lock()
	r.dials++
	r.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &orderedFakeRunnerConn{runner: r}, nil
}

// snapshot returns the recorded runner state.
func (r *orderedFakeRunner) snapshot() (dials, closes, cancels int, starts []acprunner.TurnRequest) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.dials, r.closes, r.cancels, append([]acprunner.TurnRequest(nil), r.starts...)
}

// setScript replaces the per-turn script.
func (r *orderedFakeRunner) setScript(script func(stream *orderedFakeTurnStream)) {
	r.mu.Lock()
	r.script = script
	r.mu.Unlock()
}

// orderedFakeRunnerConn is one runner connection.
type orderedFakeRunnerConn struct {
	runner *orderedFakeRunner
}

// StartTurn starts one scripted turn.
func (c *orderedFakeRunnerConn) StartTurn(ctx context.Context, req acprunner.TurnRequest) (acpTurnStream, error) {
	c.runner.mu.Lock()
	err := c.runner.startErr
	if err == nil {
		c.runner.starts = append(c.runner.starts, req)
	}
	script := c.runner.script
	applied := req.ModelOption
	if c.runner.appliedOverride != "" {
		applied = c.runner.appliedOverride
	}
	c.runner.mu.Unlock()
	if err != nil {
		return nil, err
	}
	stream := &orderedFakeTurnStream{
		turnID:    req.TurnID,
		runner:    c.runner,
		events:    make(chan acprunner.TurnEvent, 32),
		cancelled: make(chan struct{}),
		applied:   applied,
	}
	if script == nil {
		script = defaultACPTurnScript
	}
	go script(stream)
	return stream, nil
}

// Close records the connection close (the runner cancels the turns it owns).
func (c *orderedFakeRunnerConn) Close() error {
	c.runner.mu.Lock()
	c.runner.closes++
	c.runner.mu.Unlock()
	return nil
}

// defaultACPTurnScript answers "OK" with reported usage and a clean end_turn.
func defaultACPTurnScript(stream *orderedFakeTurnStream) {
	if !stream.update(acprunner.TurnUpdate{Kind: acprunner.UpdateText, Text: "OK"}) {
		return
	}
	stream.terminal(acprunner.TurnResult{
		Outcome:    acprunner.OutcomeSuccess,
		StopReason: "end_turn",
		Usage:      &acprunner.TurnUsage{InputTokens: 11, OutputTokens: 2, TotalTokens: 13, Source: "agent"},
		EndedAt:    time.Now().UTC(),
	})
}

// ============================================================================
// Environment
// ============================================================================

// acpOfferOption is the model option the scripted runner is bound to.
const acpOfferOption = "opencode-go/glm-5"

// acpProviderSpec returns the ACP provider spec for the harness.
func acpProviderSpec(key string) orderedProviderSpec {
	return orderedProviderSpec{
		Key:      key,
		Protocol: config.ProtocolACP,
		Models:   []string{"glm-5"},
		Managed:  true,
		Offers: []config.OfferEntry{{
			Model:        "glm-5",
			UpstreamName: acpOfferOption,
		}},
		AllowedOffers: []string{"glm-5"},
		ACP: &config.ACPProviderConfig{
			RunnerID:           "runner-1",
			Address:            "127.0.0.1:1",
			ProfileID:          "opencode",
			CredentialInstance: "inst-1",
			CredentialVersion:  3,
		},
	}
}

// newACPEnv builds a harness whose server dials the scripted runner.
func newACPEnv(t *testing.T, cfg orderedEnvConfig, runner *orderedFakeRunner) *orderedEnv {
	t.Helper()
	env := newOrderedEnv(t, cfg)
	env.srv.acpTurnDial = runner.dial
	return env
}

// ============================================================================
// Responses wire
// ============================================================================

// TestOrderedACPResponsesStreamingAndCollected pins the Responses contract on an
// ACP-only wrapper: a single agent turn per request, the public wrapper ID on
// every frame, the exact model option at the runner, and a complete terminal.
func TestOrderedACPResponsesStreamingAndCollected(t *testing.T) {
	runner := &orderedFakeRunner{}
	env := newACPEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{acpProviderSpec("acp")},
		Routes:    orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}),
	}, runner)

	// Collected.
	recorder := env.doResponses(context.Background(), orderedResponsesBody("qualified", false, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("collected status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	var response map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode collected response: %v", err)
	}
	if response["model"] != "qualified" {
		t.Fatalf("collected model = %v, want the public wrapper ID", response["model"])
	}
	if response["status"] != "completed" {
		t.Fatalf("collected status field = %v, want completed", response["status"])
	}
	if text, _ := response["output_text"].(string); text != "OK" {
		t.Fatalf("collected output_text = %q, want OK", text)
	}

	// Streaming.
	recorder = env.doResponses(context.Background(), orderedResponsesBody("qualified", true, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("streaming status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	for _, want := range []string{
		"event: response.created",
		"event: response.output_text.delta",
		`"delta":"OK"`,
		"event: response.output_item.done",
		"event: response.completed",
		`"model":"qualified"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("stream missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, acpOfferOption) {
		t.Fatalf("actual model option leaked onto the wire:\n%s", body)
	}
	if count := strings.Count(body, "event: response.completed"); count != 1 {
		t.Fatalf("response.completed frames = %d, want exactly 1", count)
	}

	dials, closes, _, starts := runner.snapshot()
	if dials != 2 {
		t.Fatalf("runner dials = %d, want 2 (one per request)", dials)
	}
	if closes != 2 {
		t.Fatalf("runner connection closes = %d, want 2", closes)
	}
	if len(starts) != 2 {
		t.Fatalf("runner turns = %d, want 2 (one per request)", len(starts))
	}
	for _, start := range starts {
		if start.ModelOption != acpOfferOption {
			t.Fatalf("runner model option = %q, want %q", start.ModelOption, acpOfferOption)
		}
		if start.ProfileID != "opencode" || start.InstanceID != "inst-1" || start.CredentialVersion != 3 {
			t.Fatalf("runner turn coordinates = %+v, want the provider's bound runtime", start)
		}
		if start.Prompt != "hello" {
			t.Fatalf("runner prompt = %q, want the single user turn", start.Prompt)
		}
		if start.PermissionMode != acprunner.PermissionDeny {
			t.Fatalf("runner permission mode = %q, want deny", start.PermissionMode)
		}
		if start.MaxTokens != nil || start.MaxCompletionTokens != nil || start.MaxOutputTokens != nil {
			t.Fatalf("runner turn carried a token cap: %+v", start)
		}
	}
}

// TestOrderedACPResponsesDirectSlug checks a directly addressed ACP offer takes
// the same ordered path and reports the requested slug as its public identity.
func TestOrderedACPResponsesDirectSlug(t *testing.T) {
	runner := &orderedFakeRunner{}
	env := newACPEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{acpProviderSpec("acp")},
	}, runner)

	recorder := env.doResponses(context.Background(), orderedResponsesBody("acp/glm-5", false, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	var response map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response["model"] != "acp/glm-5" {
		t.Fatalf("response model = %v, want the requested direct slug", response["model"])
	}
	if _, _, _, starts := runner.snapshot(); len(starts) != 1 {
		t.Fatalf("runner turns = %d, want 1", len(starts))
	}
}

// TestOrderedACPResponsesRejectsUnsupportedFields proves the eligibility matrix
// runs before dispatch: every unsupported field is refused with a native 400 that
// names it, and no runner turn starts.
func TestOrderedACPResponsesRejectsUnsupportedFields(t *testing.T) {
	runner := &orderedFakeRunner{}
	env := newACPEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{acpProviderSpec("acp")},
		Routes:    orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}),
	}, runner)

	cases := []struct {
		name string
		body map[string]any
		want string
	}{
		{"store omitted defaults to true", map[string]any{"model": "qualified", "input": "hello"}, "store"},
		{"store true", map[string]any{"model": "qualified", "store": true, "input": "hello"}, "storage"},
		{"previous_response_id", map[string]any{"model": "qualified", "store": false, "input": "hello", "previous_response_id": "resp_1"}, "previous_response_id"},
		{"instructions", map[string]any{"model": "qualified", "store": false, "input": "hello", "instructions": "be brief"}, "instructions"},
		{"tool declarations", map[string]any{"model": "qualified", "store": false, "input": "hello",
			"tools": []map[string]any{{"type": "function", "name": "lookup", "parameters": map[string]any{"type": "object"}}}}, "tool declarations"},
		{"tool_choice", map[string]any{"model": "qualified", "store": false, "input": "hello", "tool_choice": "auto"}, "tool_choice"},
		{"temperature", map[string]any{"model": "qualified", "store": false, "input": "hello", "temperature": 0.2}, "temperature"},
		{"top_p", map[string]any{"model": "qualified", "store": false, "input": "hello", "top_p": 0.9}, "top_p"},
		{"max_output_tokens", map[string]any{"model": "qualified", "store": false, "input": "hello", "max_output_tokens": 8}, "max_output_tokens"},
		{"stop sequences", map[string]any{"model": "qualified", "store": false, "input": "hello", "stop": []string{"\n"}}, "stop sequences"},
		{"reasoning controls", map[string]any{"model": "qualified", "store": false, "input": "hello", "reasoning": map[string]any{"effort": "high"}}, "reasoning controls"},
		{"structured output", map[string]any{"model": "qualified", "store": false, "input": "hello",
			"text": map[string]any{"format": map[string]any{"type": "json_schema"}}}, "structured output"},
		{"conversation history", map[string]any{"model": "qualified", "store": false, "input": []map[string]any{
			{"type": "message", "role": "user", "content": "hello"},
			{"type": "message", "role": "assistant", "content": "hi"},
		}}, "conversation history"},
		{"tool output item", map[string]any{"model": "qualified", "store": false, "input": []map[string]any{
			{"type": "function_call_output", "call_id": "c1", "output": "ok"},
		}}, "function_call_output"},
		{"background execution", map[string]any{"model": "qualified", "store": false, "input": "hello", "background": true}, "background"},
		{"response truncation", map[string]any{"model": "qualified", "store": false, "input": "hello", "truncation": "auto"}, "truncation"},
		{"conversation handle", map[string]any{"model": "qualified", "store": false, "input": "hello", "conversation": "conv_1"}, "conversation"},
		{"image input", map[string]any{"model": "qualified", "store": false, "input": []map[string]any{
			{"type": "message", "role": "user", "content": []map[string]any{
				{"type": "input_text", "text": "what is this"},
				{"type": "input_image", "image_url": "data:image/png;base64,AAAA"},
			}},
		}}, "image input"},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			encoded, err := json.Marshal(testCase.body)
			if err != nil {
				t.Fatalf("encode body: %v", err)
			}
			recorder := env.doResponses(context.Background(), string(encoded))
			if recorder.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body=%s)", recorder.Code, recorder.Body.String())
			}
			if !strings.Contains(recorder.Body.String(), testCase.want) {
				t.Fatalf("native 400 does not name %q:\n%s", testCase.want, recorder.Body.String())
			}
		})
	}

	if dials, _, _, starts := runner.snapshot(); dials != 0 || len(starts) != 0 {
		t.Fatalf("ineligible requests reached the runner: dials=%d turns=%d", dials, len(starts))
	}
}

// ============================================================================
// Chat Completions wire
// ============================================================================

// TestOrderedACPChatStreamingAndCollected pins the Chat Completions contract:
// collected message with finish_reason stop, streamed chunks with a stable model
// identity, and one agent turn per request.
func TestOrderedACPChatStreamingAndCollected(t *testing.T) {
	runner := &orderedFakeRunner{}
	env := newACPEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{acpProviderSpec("acp")},
		Routes:    orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}),
	}, runner)

	recorder := env.doChat(context.Background(), orderedChatBody("qualified", false, nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("collected status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	var chatResponse map[string]any
	if err := json.Unmarshal(recorder.Body.Bytes(), &chatResponse); err != nil {
		t.Fatalf("decode chat response: %v", err)
	}
	if chatResponse["model"] != "qualified" {
		t.Fatalf("collected model = %v, want the public wrapper ID", chatResponse["model"])
	}
	choices, _ := chatResponse["choices"].([]any)
	if len(choices) != 1 {
		t.Fatalf("choices = %d, want 1", len(choices))
	}
	choice, _ := choices[0].(map[string]any)
	if choice["finish_reason"] != "stop" {
		t.Fatalf("finish_reason = %v, want stop", choice["finish_reason"])
	}
	message, _ := choice["message"].(map[string]any)
	if message["content"] != "OK" {
		t.Fatalf("collected content = %v, want OK", message["content"])
	}
	usage, _ := chatResponse["usage"].(map[string]any)
	if usage == nil || usage["prompt_tokens"] != float64(11) || usage["completion_tokens"] != float64(2) {
		t.Fatalf("collected usage = %v, want the agent-reported 11/2", usage)
	}

	recorder = env.doChat(context.Background(), orderedChatBody("qualified", true, nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("streaming status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	if !strings.Contains(body, `"content":"OK"`) {
		t.Fatalf("stream missing the text delta:\n%s", body)
	}
	if !strings.Contains(body, `"finish_reason":"stop"`) {
		t.Fatalf("stream missing the terminal finish_reason:\n%s", body)
	}
	if strings.Contains(body, acpOfferOption) {
		t.Fatalf("actual model option leaked onto the Chat wire:\n%s", body)
	}
	if _, _, _, starts := runner.snapshot(); len(starts) != 2 {
		t.Fatalf("runner turns = %d, want 2", len(starts))
	}

	// A directly addressed ACP offer takes the same path and keeps the
	// requested slug as its public identity.
	recorder = env.doChat(context.Background(), orderedChatBody("acp/glm-5", false, nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("direct slug status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), `"model":"acp/glm-5"`) {
		t.Fatalf("direct slug lost its public identity:\n%s", recorder.Body.String())
	}
}

// TestOrderedACPChatRejectsUnsupportedFeatures proves the Chat eligibility matrix
// fails closed before dispatch for everything a single user text turn cannot
// represent.
func TestOrderedACPChatRejectsUnsupportedFeatures(t *testing.T) {
	runner := &orderedFakeRunner{}
	env := newACPEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{acpProviderSpec("acp")},
		Routes:    orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}),
	}, runner)

	cases := []struct {
		name     string
		messages []map[string]any
		extra    map[string]any
		want     string
	}{
		{
			name:     "system role",
			messages: []map[string]any{{"role": "system", "content": "be brief"}, {"role": "user", "content": "hello"}},
			want:     "system",
		},
		{
			name: "conversation history",
			messages: []map[string]any{
				{"role": "user", "content": "hello"},
				{"role": "assistant", "content": "hi"},
			},
			want: "conversation history",
		},
		{
			name:     "tool declarations",
			messages: []map[string]any{{"role": "user", "content": "hello"}},
			extra: map[string]any{"tools": []map[string]any{{"type": "function", "function": map[string]any{
				"name": "lookup", "parameters": map[string]any{"type": "object"},
			}}}},
			want: "tool declarations",
		},
		{
			name:     "reasoning effort",
			messages: []map[string]any{{"role": "user", "content": "hello"}},
			extra:    map[string]any{"reasoning_effort": "high"},
			want:     "reasoning effort",
		},
		{
			name:     "stop sequences",
			messages: []map[string]any{{"role": "user", "content": "hello"}},
			extra:    map[string]any{"stop": []string{"END"}},
			want:     "stop sequences",
		},
		{
			name:     "structured output",
			messages: []map[string]any{{"role": "user", "content": "hello"}},
			extra:    map[string]any{"response_format": map[string]any{"type": "json_object"}},
			want:     "response_format",
		},
		{
			name:     "multiple choices",
			messages: []map[string]any{{"role": "user", "content": "hello"}},
			extra:    map[string]any{"n": 2},
			want:     "field",
		},
		{
			name: "image input",
			messages: []map[string]any{{"role": "user", "content": []map[string]any{
				{"type": "text", "text": "what is this"},
				{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AAAA"}},
			}}},
			want: "image input",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			body := map[string]any{"model": "qualified", "messages": testCase.messages}
			for key, value := range testCase.extra {
				body[key] = value
			}
			encoded, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("encode body: %v", err)
			}
			recorder := env.doChat(context.Background(), string(encoded))
			if recorder.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body=%s)", recorder.Code, recorder.Body.String())
			}
			if !strings.Contains(recorder.Body.String(), testCase.want) {
				t.Fatalf("native 400 does not name %q:\n%s", testCase.want, recorder.Body.String())
			}
		})
	}
	if dials, _, _, starts := runner.snapshot(); dials != 0 || len(starts) != 0 {
		t.Fatalf("ineligible Chat requests reached the runner: dials=%d turns=%d", dials, len(starts))
	}
}

// TestOrderedACPCountTokensNeverStartsATurn proves the Messages estimator stays
// local: counting tokens for an ACP model returns the documented estimate and
// dispatches nothing to the runner.
func TestOrderedACPCountTokensNeverStartsATurn(t *testing.T) {
	runner := &orderedFakeRunner{}
	env := newACPEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{acpProviderSpec("acp")},
		Routes:    orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}),
	}, runner)

	body := `{"model":"qualified","max_tokens":8,"messages":[{"role":"user","content":"hello"}]}`
	req := newJSONRequest(t, "/v1/messages/count_tokens", body)
	recorder := recordRequest(t, env, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "input_tokens") {
		t.Fatalf("count_tokens response missing the estimate:\n%s", recorder.Body.String())
	}
	if dials, _, _, starts := runner.snapshot(); dials != 0 || len(starts) != 0 {
		t.Fatalf("count_tokens reached the runner: dials=%d turns=%d", dials, len(starts))
	}
}

// TestOrderedACPChatRejectsExplicitTokenCaps proves an explicit caller-supplied
// cap is refused before dispatch and names the field, because no ACP profile
// enforces one.
func TestOrderedACPChatRejectsExplicitTokenCaps(t *testing.T) {
	runner := &orderedFakeRunner{}
	env := newACPEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{acpProviderSpec("acp")},
		Routes:    orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}),
	}, runner)

	for _, field := range []string{"max_tokens", "max_completion_tokens"} {
		body := orderedChatBody("qualified", false, map[string]any{field: 16})
		recorder := env.doChat(context.Background(), body)
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d, want 400 (body=%s)", field, recorder.Code, recorder.Body.String())
		}
		if !strings.Contains(recorder.Body.String(), "max_tokens") {
			t.Fatalf("%s rejection does not name the cap:\n%s", field, recorder.Body.String())
		}
	}
	if dials, _, _, starts := runner.snapshot(); dials != 0 || len(starts) != 0 {
		t.Fatalf("capped requests reached the runner: dials=%d turns=%d", dials, len(starts))
	}
}

// ============================================================================
// Messages rejection and mixed fallback
// ============================================================================

// TestOrderedACPMessagesRejectedBeforeDispatch proves the approved release
// branch: Messages is ineligible on an ACP-only wrapper and on a direct ACP
// slug, the native 400 names max_tokens, and no agent turn runs.
func TestOrderedACPMessagesRejectedBeforeDispatch(t *testing.T) {
	runner := &orderedFakeRunner{}
	env := newACPEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{acpProviderSpec("acp")},
		Routes:    orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}),
	}, runner)

	for _, model := range []string{"qualified", "acp/glm-5"} {
		for _, stream := range []bool{false, true} {
			recorder := env.doMessages(context.Background(), orderedMessagesBody(model, stream, nil))
			if recorder.Code != http.StatusBadRequest {
				t.Fatalf("%s stream=%v status = %d, want 400 (body=%s)", model, stream, recorder.Code, recorder.Body.String())
			}
			body := recorder.Body.String()
			if !strings.Contains(body, "max_tokens") {
				t.Fatalf("%s stream=%v rejection does not name max_tokens:\n%s", model, stream, body)
			}
			if !strings.Contains(body, `"type":"error"`) {
				t.Fatalf("%s stream=%v rejection is not the Anthropic error shape:\n%s", model, stream, body)
			}
		}
	}
	if dials, _, _, starts := runner.snapshot(); dials != 0 || len(starts) != 0 {
		t.Fatalf("Messages requests reached the runner: dials=%d turns=%d", dials, len(starts))
	}
}

// TestOrderedACPMixedWrapperServesEligibleHTTP proves the matrix is per request:
// a wrapper whose first member is ACP serves Messages and capped Chat through its
// HTTP member, and an ACP-ineligible Responses request through its raw member,
// with zero agent turns.
func TestOrderedACPMixedWrapperServesEligibleHTTP(t *testing.T) {
	runner := &orderedFakeRunner{}
	env := newACPEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			acpProviderSpec("acp"),
			{Key: "hosted", Protocol: config.ProtocolOpenAIChat, Models: []string{"m-chat"}},
			{Key: "raw", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-raw"}},
		},
		Routes: map[string]provider.ModelRoute{
			"mixed": {Members: []config.RouteMember{
				{Provider: "acp", Model: "glm-5"},
				{Provider: "hosted", Model: "m-chat"},
			}},
			"mixed-responses": {Members: []config.RouteMember{
				{Provider: "acp", Model: "glm-5"},
				{Provider: "raw", Model: "m-raw"},
			}},
		},
	}, runner)

	// Messages always requires a positive max_tokens, so the ACP member is
	// ineligible and the HTTP member serves both modes.
	for _, stream := range []bool{false, true} {
		recorder := env.doMessages(context.Background(), orderedMessagesBody("mixed", stream, nil))
		if recorder.Code != http.StatusOK {
			t.Fatalf("Messages stream=%v status = %d, want 200 (body=%s)", stream, recorder.Code, recorder.Body.String())
		}
	}

	// An explicit Chat token cap is also ACP-ineligible.
	recorder := env.doChat(context.Background(), orderedChatBody("mixed", false, map[string]any{"max_tokens": 16}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("capped Chat status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}

	// store omitted (effective true) is ACP-ineligible; the raw member serves.
	recorder = env.doResponses(context.Background(), orderedResponsesBody("mixed-responses", false, nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("Responses status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), `"model":"mixed-responses"`) {
		t.Fatalf("Responses lost the public wrapper identity:\n%s", recorder.Body.String())
	}

	if dials, _, _, starts := runner.snapshot(); dials != 0 || len(starts) != 0 {
		t.Fatalf("mixed wrappers started agent turns: dials=%d turns=%d", dials, len(starts))
	}
	if env.upstreams["hosted"].Calls() != 3 {
		// Two Messages requests and one capped Chat request.
		t.Fatalf("hosted HTTP calls = %d, want 3", env.upstreams["hosted"].Calls())
	}
	if env.upstreams["raw"].Calls() != 1 {
		t.Fatalf("raw HTTP calls = %d, want 1", env.upstreams["raw"].Calls())
	}
}

// ============================================================================
// Failover, terminal and cancellation boundaries
// ============================================================================

// TestOrderedACPTurnStartFailureFailsOverBeforePrompt proves a turn/start
// failure happens before any prompt dispatch, so it is replay-safe: the next
// member serves and the ACP offer is cooled.
func TestOrderedACPTurnStartFailureFailsOverBeforePrompt(t *testing.T) {
	runner := &orderedFakeRunner{startErr: &acprunner.Error{
		Code:      acprunner.CodeUnavailable,
		Message:   "runner is restarting",
		Retryable: true,
	}}
	env := newACPEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			acpProviderSpec("acp"),
			{Key: "raw", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-raw"}},
		},
		Routes: map[string]provider.ModelRoute{
			"coding": {Members: []config.RouteMember{
				{Provider: "acp", Model: "glm-5"},
				{Provider: "raw", Model: "m-raw"},
			}},
		},
	}, runner)

	recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	if env.upstreams["raw"].Calls() != 1 {
		t.Fatalf("raw HTTP calls = %d, want 1", env.upstreams["raw"].Calls())
	}
	dials, _, _, starts := runner.snapshot()
	if dials != 1 || len(starts) != 0 {
		t.Fatalf("runner dials=%d turns=%d, want 1/0 (failure was before dispatch)", dials, len(starts))
	}
	if entry := env.healthEntry(offerScope(provider.ProviderCandidate{ProviderKey: "acp", ModelSlug: "glm-5"}).Key); entry == nil {
		t.Fatal("the failing ACP offer was not cooled after a transient start failure")
	}
}

// TestOrderedACPPostDispatchFailureIsTerminal proves the replay window closes
// when the runner acknowledges the turn: a later failure is terminal, the
// client sees the protocol-native failure terminal and no second member
// contributes.
func TestOrderedACPPostDispatchFailureIsTerminal(t *testing.T) {
	runner := &orderedFakeRunner{}
	runner.setScript(func(stream *orderedFakeTurnStream) {
		if !stream.update(acprunner.TurnUpdate{Kind: acprunner.UpdateText, Text: "partial"}) {
			return
		}
		stream.terminal(acprunner.TurnResult{
			Outcome: acprunner.OutcomeFailure,
			Failure: &acprunner.TurnError{Code: "agent_prompt_failed", Message: "provider rejected mid-turn"},
			EndedAt: time.Now().UTC(),
		})
	})
	env := newACPEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			acpProviderSpec("acp"),
			{Key: "raw", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-raw"}},
		},
		Routes: map[string]provider.ModelRoute{
			"coding": {Members: []config.RouteMember{
				{Provider: "acp", Model: "glm-5"},
				{Provider: "raw", Model: "m-raw"},
			}},
		},
	}, runner)

	recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", true, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 once the stream committed (body=%s)", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	if !strings.Contains(body, `"delta":"partial"`) {
		t.Fatalf("client did not receive the committed text:\n%s", body)
	}
	if strings.Contains(body, "event: response.completed") {
		t.Fatalf("a failed turn produced a successful terminal:\n%s", body)
	}
	if !strings.Contains(body, "event: response.failed") {
		t.Fatalf("a failed turn did not produce the native failure terminal:\n%s", body)
	}
	if env.upstreams["raw"].Calls() != 0 {
		t.Fatalf("a post-dispatch failure fell back to another member (calls=%d)", env.upstreams["raw"].Calls())
	}

	// Collected mode: the attempt never commits, but the dispatch boundary is
	// already crossed, so the request terminates instead of replaying.
	runner.setScript(func(stream *orderedFakeTurnStream) {
		stream.terminal(acprunner.TurnResult{
			Outcome: acprunner.OutcomeFailure,
			Failure: &acprunner.TurnError{Code: "agent_prompt_failed", Message: "provider rejected mid-turn"},
			EndedAt: time.Now().UTC(),
		})
	})
	recorder = env.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{"store": false}))
	if recorder.Code != http.StatusBadGateway {
		t.Fatalf("collected status = %d, want 502 (body=%s)", recorder.Code, recorder.Body.String())
	}
	if env.upstreams["raw"].Calls() != 0 {
		t.Fatalf("a post-dispatch collected failure fell back to another member (calls=%d)", env.upstreams["raw"].Calls())
	}
}

// TestOrderedACPCancellationCancelsTurnOnce proves a client cancellation reaches
// the runner exactly once as turn/cancel, the connection is closed, no successful
// terminal is emitted, and a cancellation is never answered with a terminal
// side-effect error.
func TestOrderedACPCancellationCancelsTurnOnce(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run("stream="+boolLabel(stream), func(t *testing.T) {
			runner := &orderedFakeRunner{}
			started := make(chan struct{})
			runner.setScript(func(turn *orderedFakeTurnStream) {
				turn.update(acprunner.TurnUpdate{Kind: acprunner.UpdateText, Text: "first"})
				close(started)
				// Hold the turn open until the bridge cancels it.
				select {
				case <-turn.cancelled:
				case <-time.After(5 * time.Second):
				}
			})

			env := newACPEnv(t, orderedEnvConfig{
				Providers: []orderedProviderSpec{acpProviderSpec("acp")},
				Routes:    orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}),
			}, runner)

			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan *responseRecorderResult, 1)
			go func() {
				recorder := env.doResponses(ctx, orderedResponsesBody("qualified", stream, map[string]any{"store": false}))
				done <- &responseRecorderResult{code: recorder.Code, body: recorder.Body.String()}
			}()

			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("the scripted turn never started")
			}
			cancel()

			result := <-done
			if strings.Contains(result.body, "event: response.completed") {
				t.Fatalf("a cancelled turn produced a successful terminal:\n%s", result.body)
			}
			if strings.Contains(result.body, "may have produced side effects") {
				t.Fatalf("a client cancellation was answered with a terminal side-effect error:\n%s", result.body)
			}
			if _, _, _, starts := runner.snapshot(); len(starts) != 1 {
				t.Fatalf("runner turns = %d, want 1", len(starts))
			}
			// A committed stream is cancelled asynchronously: the attempt keeps
			// its scope until the stream ends, then the runner turn is cancelled
			// and the connection closed. Both must converge promptly and exactly
			// once.
			if !waitFor(t, 5*time.Second, func() bool {
				_, _, cancels, _ := runner.snapshot()
				return cancels == 1
			}) {
				_, _, cancels, _ := runner.snapshot()
				t.Fatalf("turn cancels = %d, want exactly 1", cancels)
			}
			if !waitFor(t, 5*time.Second, func() bool {
				_, closes, _, _ := runner.snapshot()
				return closes == 1
			}) {
				_, closes, _, _ := runner.snapshot()
				t.Fatalf("runner connection closes = %d, want 1", closes)
			}
		})
	}
}

// boolLabel renders a stream flag for a subtest name.
func boolLabel(value bool) string {
	if value {
		return "true"
	}
	return "false"
}

// responseRecorderResult is the outcome of one concurrent request.
type responseRecorderResult struct {
	code int
	body string
}

// TestOrderedACPTerminalMapping pins the terminal mapping: a length stop is
// reported as incomplete/length, an unsolicited agent cancellation is a failure,
// and a successful empty turn still commits a completed response.
func TestOrderedACPTerminalMapping(t *testing.T) {
	t.Run("length stops are incomplete", func(t *testing.T) {
		runner := &orderedFakeRunner{}
		runner.setScript(func(stream *orderedFakeTurnStream) {
			stream.update(acprunner.TurnUpdate{Kind: acprunner.UpdateText, Text: "count"})
			stream.terminal(acprunner.TurnResult{
				Outcome:    acprunner.OutcomeIncomplete,
				StopReason: "max_tokens",
				EndedAt:    time.Now().UTC(),
			})
		})
		env := newACPEnv(t, orderedEnvConfig{
			Providers: []orderedProviderSpec{acpProviderSpec("acp")},
			Routes:    orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}),
		}, runner)

		recorder := env.doResponses(context.Background(), orderedResponsesBody("qualified", false, map[string]any{"store": false}))
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
		}
		var response map[string]any
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if response["status"] != "incomplete" {
			t.Fatalf("status field = %v, want incomplete", response["status"])
		}

		chatRecorder := env.doChat(context.Background(), orderedChatBody("qualified", false, nil))
		if chatRecorder.Code != http.StatusOK {
			t.Fatalf("chat status = %d, want 200 (body=%s)", chatRecorder.Code, chatRecorder.Body.String())
		}
		if !strings.Contains(chatRecorder.Body.String(), `"finish_reason":"length"`) {
			t.Fatalf("chat finish_reason is not length:\n%s", chatRecorder.Body.String())
		}
	})

	t.Run("unsolicited agent cancellation is a failure", func(t *testing.T) {
		runner := &orderedFakeRunner{}
		runner.setScript(func(stream *orderedFakeTurnStream) {
			stream.terminal(acprunner.TurnResult{
				Outcome:    acprunner.OutcomeCancelled,
				StopReason: "cancelled",
				EndedAt:    time.Now().UTC(),
			})
		})
		env := newACPEnv(t, orderedEnvConfig{
			Providers: []orderedProviderSpec{acpProviderSpec("acp")},
			Routes:    orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}),
		}, runner)

		recorder := env.doChat(context.Background(), orderedChatBody("qualified", false, nil))
		if recorder.Code == http.StatusOK {
			t.Fatalf("an unsolicited cancellation produced a success:\n%s", recorder.Body.String())
		}
	})

	t.Run("empty success still commits", func(t *testing.T) {
		runner := &orderedFakeRunner{}
		runner.setScript(func(stream *orderedFakeTurnStream) {
			stream.terminal(acprunner.TurnResult{
				Outcome:    acprunner.OutcomeSuccess,
				StopReason: "end_turn",
				EndedAt:    time.Now().UTC(),
			})
		})
		env := newACPEnv(t, orderedEnvConfig{
			Providers: []orderedProviderSpec{acpProviderSpec("acp")},
			Routes:    orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}),
		}, runner)

		recorder := env.doResponses(context.Background(), orderedResponsesBody("qualified", false, map[string]any{"store": false}))
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
		}
		var response map[string]any
		if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if response["status"] != "completed" {
			t.Fatalf("status field = %v, want completed", response["status"])
		}
		if text, _ := response["output_text"].(string); text != "" {
			t.Fatalf("empty turn produced output_text %q", text)
		}
	})
}

// TestOrderedACPUnmeasuredUsageIsNotZero pins the accounting rule: a turn that
// reports no usage leaves it unknown instead of claiming a measured zero.
func TestOrderedACPUnmeasuredUsageIsNotZero(t *testing.T) {
	member := attemptMember{Candidate: provider.ProviderCandidate{ProviderKey: "acp", ModelSlug: "glm-5", UpstreamModel: acpOfferOption}}
	outcome, failure := acpCoreOutcomeFor(acprunner.TurnResult{
		Outcome:    acprunner.OutcomeSuccess,
		StopReason: "end_turn",
	}, member, "qualified", "OK", nil)
	if failure != nil {
		t.Fatalf("successful turn reported failure: %+v", failure)
	}
	if !outcome.OmitUsage {
		t.Fatal("absent usage was not marked unmeasured")
	}
	if outcome.CoreResp.Usage != (format.CoreUsage{}) {
		t.Fatalf("absent usage fabricated %+v", outcome.CoreResp.Usage)
	}

	measured, failure := acpCoreOutcomeFor(acprunner.TurnResult{
		Outcome:    acprunner.OutcomeSuccess,
		StopReason: "end_turn",
		Usage:      &acprunner.TurnUsage{InputTokens: 5, OutputTokens: 3, TotalTokens: 8},
	}, member, "qualified", "OK", nil)
	if failure != nil {
		t.Fatalf("measured turn reported failure: %+v", failure)
	}
	if measured.OmitUsage {
		t.Fatal("measured usage was marked unmeasured")
	}
	if measured.CoreResp.Usage.InputTokens != 5 || measured.CoreResp.Usage.OutputTokens != 3 {
		t.Fatalf("measured usage = %+v, want 5/3", measured.CoreResp.Usage)
	}
}

// TestOrderedACPLaterMemberServesAfterHTTPFailure proves an ACP offer also works
// as a later ordered member: a transient HTTP failure falls through to the agent
// turn, which commits a single response.
func TestOrderedACPLaterMemberServesAfterHTTPFailure(t *testing.T) {
	runner := &orderedFakeRunner{}
	env := newACPEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "anth", Protocol: config.ProtocolAnthropic, Models: []string{"m-anth"},
				Handler: func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusInternalServerError)
					fmt.Fprint(w, `{"type":"error","error":{"type":"api_error","message":"boom"}}`)
				}},
			acpProviderSpec("acp"),
		},
		Routes: map[string]provider.ModelRoute{
			"coding": {Members: []config.RouteMember{
				{Provider: "anth", Model: "m-anth"},
				{Provider: "acp", Model: "glm-5"},
			}},
		},
	}, runner)

	recorder := env.doChat(context.Background(), orderedChatBody("coding", false, nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), `"model":"coding"`) {
		t.Fatalf("public identity lost:\n%s", recorder.Body.String())
	}
	if env.upstreams["anth"].Calls() != 1 {
		t.Fatalf("first (HTTP) member calls = %d, want 1", env.upstreams["anth"].Calls())
	}
	if _, _, _, starts := runner.snapshot(); len(starts) != 1 {
		t.Fatalf("runner turns = %d, want 1", len(starts))
	}
}

// TestOrderedACPFailureClassification pins where the replay window closes: a
// failure to start the turn is replay-safe and fails over, while a rejected
// request or an ambiguous post-dispatch failure is terminal.
func TestOrderedACPFailureClassification(t *testing.T) {
	dialCases := []struct {
		name string
		err  error
		want failureKind
	}{
		{"runner down", &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "down"}, failureTransient},
		{"runner unauthorized", &acprunner.Error{Code: acprunner.CodeUnauthorized, Message: "no"}, failureCredential},
		{"credential store mismatch", errACPRunnerProof, failureCredential},
		{"dial timeout", context.DeadlineExceeded, failureTransient},
		{"dial canceled", context.Canceled, failureCanceled},
	}
	for _, testCase := range dialCases {
		t.Run("dial/"+testCase.name, func(t *testing.T) {
			failure := classifyACPDialFailure(testCase.err)
			if failure == nil || failure.Kind != testCase.want {
				t.Fatalf("kind = %v, want %v (%+v)", failure, testCase.want, failure)
			}
		})
	}

	startCases := []struct {
		name string
		err  error
		want failureKind
	}{
		{"unknown profile", &acprunner.Error{Code: acprunner.CodeNotFound, Message: "no profile"}, failureModelMissing},
		{"revoked credential", &acprunner.Error{Code: acprunner.CodeRevoked, Message: "revoked"}, failureCredential},
		{"concurrency limit", &acprunner.Error{Code: acprunner.CodeLimitExceeded, Message: "busy", Retryable: true}, failureTransient},
		{"unpinned model", &acprunner.Error{Code: acprunner.CodeInvalidParams, Message: "not advertised"}, failureDeterministic},
		{"unsupported capability", &acprunner.Error{Code: acprunner.CodeUnsupportedCapability, Message: "token cap"}, failureDeterministic},
	}
	for _, testCase := range startCases {
		t.Run("start/"+testCase.name, func(t *testing.T) {
			failure := classifyACPTurnStartFailure(testCase.err, context.Background())
			if failure == nil || failure.Kind != testCase.want {
				t.Fatalf("kind = %v, want %v (%+v)", failure, testCase.want, failure)
			}
		})
	}
}

// TestOrderedACPModelOptionMismatchFailsClosed proves the gateway never labels
// unverified agent output with the requested model: a runner that applies a
// different option fails the attempt.
func TestOrderedACPModelOptionMismatchFailsClosed(t *testing.T) {
	runner := &orderedFakeRunner{appliedOverride: "opencode-go/default"}
	env := newACPEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{acpProviderSpec("acp")},
		Routes:    orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}),
	}, runner)

	recorder := env.doResponses(context.Background(), orderedResponsesBody("qualified", false, map[string]any{"store": false}))
	if recorder.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 for an unverified model option (body=%s)", recorder.Code, recorder.Body.String())
	}
}
