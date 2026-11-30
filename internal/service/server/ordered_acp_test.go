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
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"providerbridge/internal/acprunner"
	"providerbridge/internal/config"
	"providerbridge/internal/extension/deepseek_v4"
	"providerbridge/internal/format"
	"providerbridge/internal/protocol/chat"
	"providerbridge/internal/protocol/openai"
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
	// startErrAfterDispatch simulates a runner that received turn/start (and may
	// already be running the prompt) while the acknowledgement never reaches the
	// bridge: the start is recorded and a transport error is returned.
	startErrAfterDispatch error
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

// endStream closes the event channel WITHOUT a terminal result, simulating a
// runner connection that dies after its updates: EOF without a terminal is a
// failure, never a truncated success.
func (s *orderedFakeTurnStream) endStream() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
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
	afterDispatch := c.runner.startErrAfterDispatch
	if err == nil && afterDispatch != nil {
		// The runner accepted the request before the acknowledgement was lost.
		c.runner.starts = append(c.runner.starts, req)
		err = afterDispatch
	}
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
		Usage:      &acprunner.TurnUsage{InputTokens: 11, OutputTokens: 2, TotalTokens: 13, Source: acprunner.UsageSourceAgentReported},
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
	// Wire fidelity: the collected message content is typed output_text.
	output, _ := response["output"].([]any)
	if len(output) != 1 {
		t.Fatalf("collected output items = %d, want 1", len(output))
	}
	message, _ := output[0].(map[string]any)
	if message["type"] != "message" || message["role"] != "assistant" {
		t.Fatalf("collected output item = %v, want an assistant message", message)
	}
	parts, _ := message["content"].([]any)
	if len(parts) != 1 {
		t.Fatalf("collected content parts = %d, want 1", len(parts))
	}
	part, _ := parts[0].(map[string]any)
	if part["type"] != "output_text" || part["text"] != "OK" {
		t.Fatalf("collected content part = %v, want output_text OK", part)
	}

	if strings.Contains(body, acpOfferOption) {
		t.Fatalf("actual model option leaked onto the wire:\n%s", body)
	}
	if count := strings.Count(body, "event: response.completed"); count != 1 {
		t.Fatalf("response.completed frames = %d, want exactly 1", count)
	}
	// Wire fidelity: the Responses stream opens with created then in_progress.
	if !strings.Contains(body, "event: response.in_progress") {
		t.Fatalf("stream is missing the response.in_progress lifecycle frame:\n%s", body)
	}
	if strings.Index(body, "event: response.created") > strings.Index(body, "event: response.in_progress") {
		t.Fatalf("response.in_progress precedes response.created:\n%s", body)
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
func TestOrderedACPChatIgnoresInjectedThinkingDefault(t *testing.T) {
	e := &acpMemberExecutor{}
	core := &format.CoreRequest{Messages: []format.CoreMessage{{Role: "user", Content: []format.CoreContentBlock{{Type: "text", Text: "hello"}}}}, Extensions: map[string]any{"thinking": map[string]any{"budget_tokens": 4096}}}
	req := orderedMemberRequest{Core: core, RawBody: []byte(`{"model":"x","messages":[{"role":"user","content":"hello"}]}`)}
	if why := e.Ineligible(inboundChat, attemptMember{}, req); why != "" {
		t.Fatalf("internal default made a plain request ineligible: %s", why)
	}
	req.RawBody = []byte(`{"model":"x","messages":[{"role":"user","content":"hello"}],"thinking":{"type":"enabled"}}`)
	if why := e.Ineligible(inboundChat, attemptMember{}, req); why == "" {
		t.Fatal("accepted explicit thinking")
	}
}

func TestOrderedACPChatWithDeepSeekPluginEnabled(t *testing.T) {
	runner := &orderedFakeRunner{}
	env := newACPEnv(t, orderedEnvConfig{Providers: []orderedProviderSpec{acpProviderSpec("acp")}, Routes: orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}})}, runner)
	hooks := format.CorePluginHooks{}.WithDefaults()
	hooks.MutateCoreRequest = (&deepseekv4.DSPlugin{}).MutateCoreRequest
	adapter := chat.NewChatClientAdapter(hooks)
	registry := format.NewRegistry()
	if err := registry.RegisterClient(adapter); err != nil {
		t.Fatal(err)
	}
	if err := registry.RegisterClientStream(adapter); err != nil {
		t.Fatal(err)
	}
	env.srv.adapterRegistry = registry
	for _, stream := range []bool{false, true} {
		resp := env.doChat(context.Background(), orderedChatBody("qualified", stream, nil))
		if resp.Code != http.StatusOK || !strings.Contains(resp.Body.String(), "OK") {
			t.Fatalf("stream=%v: status=%d body=%s", stream, resp.Code, resp.Body.String())
		}
	}
	if _, _, _, starts := runner.snapshot(); len(starts) != 2 {
		t.Fatalf("got %d turns, want 2", len(starts))
	}
}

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

// TestOrderedACPChatStreamWireFidelity pins the Chat SSE contract: usage travels
// in its own final chunk with an empty choices array only when the caller asked,
// and a committed failure ends with the error envelope instead of a synthetic
// successful finish.
func TestOrderedACPChatStreamWireFidelity(t *testing.T) {
	runner := &orderedFakeRunner{}
	env := newACPEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{acpProviderSpec("acp")},
		Routes:    orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}),
	}, runner)

	t.Run("usage stays off the wire unless requested", func(t *testing.T) {
		recorder := env.doChat(context.Background(), orderedChatBody("qualified", true, nil))
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
		}
		body := recorder.Body.String()
		if strings.Contains(body, `"usage"`) {
			t.Fatalf("usage leaked without stream_options.include_usage:\n%s", body)
		}
		if !strings.Contains(body, `"finish_reason":"stop"`) {
			t.Fatalf("stream missing the terminal finish_reason:\n%s", body)
		}
	})

	t.Run("usage-only final chunk", func(t *testing.T) {
		recorder := env.doChat(context.Background(), orderedChatBody("qualified", true, map[string]any{
			"stream_options": map[string]any{"include_usage": true},
		}))
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
		}
		body := recorder.Body.String()
		finish := strings.Index(body, `"finish_reason":"stop"`)
		usageFrame := strings.Index(body, `"choices":[],"usage":{`)
		if finish < 0 || usageFrame < 0 {
			t.Fatalf("stream is missing the finish or usage-only chunk:\n%s", body)
		}
		if usageFrame < finish {
			t.Fatalf("the usage-only chunk precedes the finish chunk:\n%s", body)
		}
		if !strings.Contains(body[usageFrame:], `"prompt_tokens":11`) {
			t.Fatalf("usage-only chunk lost the measured usage:\n%s", body)
		}
		if strings.Count(body, `"usage":{`) != 1 {
			t.Fatalf("usage appears more than once on the wire:\n%s", body)
		}
	})

	t.Run("committed failure uses the SSE error envelope", func(t *testing.T) {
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
		recorder := env.doChat(context.Background(), orderedChatBody("qualified", true, nil))
		if recorder.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 once committed (body=%s)", recorder.Code, recorder.Body.String())
		}
		body := recorder.Body.String()
		if !strings.Contains(body, `"error":{`) {
			t.Fatalf("committed failure did not deliver the SSE error envelope:\n%s", body)
		}
		if !strings.Contains(body, "provider rejected mid-turn") {
			t.Fatalf("error envelope lost the sanitized cause:\n%s", body)
		}
		if strings.Contains(body, `"finish_reason"`) {
			t.Fatalf("a failed stream reported a finish_reason:\n%s", body)
		}
	})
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

// TestOrderedACPChatRejectsUnmodeledPayload proves the raw Chat body is validated
// before dispatch, not just the shared DTO. The adapter models a subset of the
// wire: an unknown content part, an unknown tool variant, an unknown message
// field or an unknown stream option would otherwise be dropped silently and the
// agent turn would answer a different request than the caller sent.
func TestOrderedACPChatRejectsUnmodeledPayload(t *testing.T) {
	runner := &orderedFakeRunner{}
	env := newACPEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{acpProviderSpec("acp")},
		Routes:    orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}),
	}, runner)

	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "unknown content part type",
			body: `{"model":"qualified","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}}]}]}`,
			want: "input_audio",
		},
		{
			name: "content as an object",
			body: `{"model":"qualified","messages":[{"role":"user","content":{"type":"text","text":"hello"}}]}`,
			want: "content",
		},
		{
			name: "image part without a url",
			body: `{"model":"qualified","messages":[{"role":"user","content":[{"type":"image_url","image_url":{}}]}]}`,
			want: "image",
		},
		{
			name: "unknown tool variant",
			body: `{"model":"qualified","messages":[{"role":"user","content":"hello"}],"tools":[{"type":"computer_use_preview","display_width":800}]}`,
			want: "computer_use_preview",
		},
		{
			name: "function tool without a name",
			body: `{"model":"qualified","messages":[{"role":"user","content":"hello"}],"tools":[{"type":"function","function":{"parameters":{"type":"object"}}}]}`,
			want: "tools",
		},
		{
			name: "unknown function tool field",
			body: `{"model":"qualified","messages":[{"role":"user","content":"hello"}],"tools":[{"type":"function","function":{"name":"lookup","handler":"mutate"}}]}`,
			want: "handler",
		},
		{
			name: "unknown message field",
			body: `{"model":"qualified","messages":[{"role":"user","content":"hello","audio":{"id":"a1"}}]}`,
			want: "audio",
		},
		{
			name: "unknown content part field",
			body: `{"model":"qualified","messages":[{"role":"user","content":[{"type":"text","text":"hello","cache_control":{"type":"ephemeral"}}]}]}`,
			want: "cache_control",
		},
		{
			name: "unknown stream option",
			body: `{"model":"qualified","stream":true,"stream_options":{"include_usage":true,"include_obfuscation":false},"messages":[{"role":"user","content":"hello"}]}`,
			want: "stream_options",
		},
		{
			name: "stream options are not an object",
			body: `{"model":"qualified","stream":true,"stream_options":true,"messages":[{"role":"user","content":"hello"}]}`,
			want: "stream_options",
		},
		{
			name: "non-boolean include_usage",
			body: `{"model":"qualified","stream":true,"stream_options":{"include_usage":"yes"},"messages":[{"role":"user","content":"hello"}]}`,
			want: "stream_options",
		},
		{
			name: "unknown role",
			body: `{"model":"qualified","messages":[{"role":"observer","content":"hello"}]}`,
			want: "observer",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			recorder := env.doChat(context.Background(), testCase.body)
			if recorder.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body=%s)", recorder.Code, recorder.Body.String())
			}
			if !strings.Contains(recorder.Body.String(), testCase.want) {
				t.Fatalf("native 400 does not name %q:\n%s", testCase.want, recorder.Body.String())
			}
		})
	}
	if dials, _, _, starts := runner.snapshot(); dials != 0 || len(starts) != 0 {
		t.Fatalf("unmodeled Chat payloads reached the runner: dials=%d turns=%d", dials, len(starts))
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

// TestOrderedACPLostStartAcknowledgementIsTerminal proves the replay window
// closes before turn/start is written, not after the runner answers. A runner
// that received the request but whose acknowledgement is lost may already be
// running the prompt, so the request terminates on the first member, no HTTP
// fallback runs, and the offer is not penalized for an ambiguous delivery.
func TestOrderedACPLostStartAcknowledgementIsTerminal(t *testing.T) {
	runner := &orderedFakeRunner{startErrAfterDispatch: &acprunner.Error{
		Code:      acprunner.CodeUnavailable,
		Message:   "runner connection closed",
		Retryable: true,
		Transport: true,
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
	if recorder.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want a terminal 502 (body=%s)", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "side effects") {
		t.Fatalf("terminal error does not explain the closed replay window:\n%s", recorder.Body.String())
	}
	if env.upstreams["raw"].Calls() != 0 {
		t.Fatalf("an undetermined turn/start delivery fell back to another member (calls=%d)", env.upstreams["raw"].Calls())
	}
	dials, closes, _, starts := runner.snapshot()
	if dials != 1 || len(starts) != 1 {
		t.Fatalf("runner dials=%d turns=%d, want exactly one dispatched turn", dials, len(starts))
	}
	if closes != 1 {
		t.Fatalf("runner connection closes = %d, want 1 (cancelling the unknown turn)", closes)
	}
	if entries := env.healthEntriesWithPrefix("offer:acp/glm-5"); len(entries) != 0 {
		t.Fatalf("an ambiguous delivery cooled the offer (entry=%+v)", entries[0])
	}
}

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
	if entries := env.healthEntriesWithPrefix("offer:acp/glm-5"); len(entries) == 0 {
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

	// The committed streaming failure above cooled the ACP offer (a turn that died
	// mid-stream is the upstream's fault), so collected mode runs in a fresh
	// environment: the dispatch boundary — not a cooldown — is what this assertion
	// is about.
	env = newACPEnv(t, orderedEnvConfig{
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
		details, _ := response["incomplete_details"].(map[string]any)
		if details == nil || details["reason"] != "max_output_tokens" {
			t.Fatalf("incomplete_details = %v, want reason max_output_tokens", response["incomplete_details"])
		}

		// The same truncation on the streaming wire states the reason too.
		streamRecorder := env.doResponses(context.Background(), orderedResponsesBody("qualified", true, map[string]any{"store": false}))
		if streamRecorder.Code != http.StatusOK {
			t.Fatalf("streaming status = %d, want 200 (body=%s)", streamRecorder.Code, streamRecorder.Body.String())
		}
		streamBody := streamRecorder.Body.String()
		if !strings.Contains(streamBody, "event: response.incomplete") {
			t.Fatalf("stream missing response.incomplete:\n%s", streamBody)
		}
		if !strings.Contains(streamBody, `"incomplete_details":{"reason":"max_output_tokens"}`) {
			t.Fatalf("stream incomplete_details does not state the reason:\n%s", streamBody)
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
		if output, ok := response["output"].([]any); !ok || len(output) != 0 {
			t.Fatalf("empty turn output = %#v, want []", response["output"])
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

	// An UNVERIFIED source is not a measurement: a runner (or a fixture) that
	// labels its counts with an unrecognized source must never become a bill.
	unverified, failure := acpCoreOutcomeFor(acprunner.TurnResult{
		Outcome:    acprunner.OutcomeSuccess,
		StopReason: "end_turn",
		Usage:      &acprunner.TurnUsage{InputTokens: 5, OutputTokens: 3, TotalTokens: 8, Source: "agent"},
	}, member, "qualified", "OK", nil)
	if failure != nil {
		t.Fatalf("unverified-source turn reported failure: %+v", failure)
	}
	if !unverified.OmitUsage {
		t.Fatalf("usage from the unrecognized source %q was billed", "agent")
	}

	measured, failure := acpCoreOutcomeFor(acprunner.TurnResult{
		Outcome:    acprunner.OutcomeSuccess,
		StopReason: "end_turn",
		Usage:      &acprunner.TurnUsage{InputTokens: 5, OutputTokens: 3, TotalTokens: 8, Source: acprunner.UsageSourceAgentReported},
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
// request or an ambiguous post-dispatch failure is terminal. It also pins WHOSE
// state a failure describes: a timeout or a failed handshake at the runner is a
// RUNNER-wide outage (every profile it hosts cools), while a rejected credential
// stays scoped to the credential generation.
func TestOrderedACPFailureClassification(t *testing.T) {
	dialCases := []struct {
		name string
		err  error
		want failureKind
	}{
		{"runner down", &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "down"}, failureRunner},
		{"runner unauthorized", &acprunner.Error{Code: acprunner.CodeUnauthorized, Message: "no"}, failureCredential},
		// A handshake that proves the WRONG runner (credential store or trust
		// anchor mismatch) disqualifies the runner, not one credential.
		{"credential store mismatch", errACPRunnerProof, failureRunner},
		// A dial timeout is the runner being unreachable/slow, not this offer.
		{"dial timeout", context.DeadlineExceeded, failureRunner},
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
		// The runner's own availability is runner-wide.
		{"runner unavailable", &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "restarting", Retryable: true}, failureRunner},
		{"transport failure", &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "closed", Retryable: true, Transport: true}, failureRunner},
		{"untyped transport error", &net.OpError{Op: "write", Err: errors.New("broken pipe")}, failureRunner},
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

// TestOrderedACPPinnedRuntimeSurvivesGraphChange proves the immutable runtime
// pin: once a member is planned, eligibility, execution and billing read that
// snapshot even if the live graph is replaced before the runner is dialed. A
// turn can therefore never reach a profile, credential generation or MCP set the
// administrator never approved for this request.
func TestOrderedACPPinnedRuntimeSurvivesGraphChange(t *testing.T) {
	runner := &orderedFakeRunner{}
	spec := acpProviderSpec("acp")
	spec.ACP = &config.ACPProviderConfig{
		RunnerID:           "runner-1",
		Address:            "127.0.0.1:1",
		ProfileID:          "opencode",
		CredentialInstance: "inst-1",
		CredentialVersion:  3,
		CredentialRevision: 7,
		MCP:                []string{"docs"},
	}
	env := newACPEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{spec},
		Routes:    orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}),
	}, runner)

	route, err := env.pm.ResolveModel("qualified")
	if err != nil {
		t.Fatalf("resolve model: %v", err)
	}
	coreReq := &format.CoreRequest{
		Model:    "qualified",
		Messages: []format.CoreMessage{{Role: "user", Content: []format.CoreContentBlock{{Type: "text", Text: "hello"}}}},
	}
	rawBody := json.RawMessage(orderedResponsesBody("qualified", false, map[string]any{"store": false}))
	plan := env.srv.planOrderedAttempt(env.srv.pinRequestSnapshot(), inboundResponses, "qualified", route, attemptOptions{
		StoreRequested: false,
		Responses:      &openai.ResponsesRequest{Model: "qualified", Store: boolPtr(false), Input: json.RawMessage(`"hello"`)},
		Core:           coreReq,
		RawBody:        rawBody,
	})
	if len(plan.Members) != 1 {
		t.Fatalf("planned members = %d, want 1 (ineligible=%+v)", len(plan.Members), plan.Ineligible)
	}
	member := plan.Members[0]
	if member.Runtime.ACP == nil {
		t.Fatal("the ACP member has no pinned runtime")
	}
	if member.Runtime.ACP.ProfileID != "opencode" || member.Runtime.ACP.CredentialInstance != "inst-1" || member.Runtime.ACP.CredentialVersion != 3 {
		t.Fatalf("pinned runtime = %+v, want the graph reference at plan time", member.Runtime.ACP)
	}
	if member.Runtime.Generation == "" || member.Runtime.Generation == "none" {
		t.Fatalf("pinned generation = %q, want a credential-derived generation", member.Runtime.Generation)
	}

	// Replace the live manager with one whose ACP reference points at a
	// different profile, credential generation and MCP set.
	rotated := spec
	rotated.ACP = &config.ACPProviderConfig{
		RunnerID:           "runner-1",
		Address:            "127.0.0.1:1",
		ProfileID:          "other-profile",
		CredentialInstance: "inst-2",
		CredentialVersion:  9,
		CredentialRevision: 11,
		MCP:                []string{"unapproved"},
	}
	otherMgr, err := provider.NewProviderManager(map[string]provider.ProviderConfig{
		"acp": {
			Protocol:      config.ProtocolACP,
			ModelNames:    []string{"glm-5"},
			Managed:       true,
			Offers:        []config.OfferEntry{{Model: "glm-5", UpstreamName: acpOfferOption}},
			AllowedOffers: []string{"glm-5"},
			ACP:           rotated.ACP,
		},
	}, orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}))
	if err != nil {
		t.Fatalf("build rotated manager: %v", err)
	}
	env.srv.providerMgr = otherMgr

	executor := env.srv.memberExecutorFor(config.ProtocolACP)
	coreExecutor, ok := executor.(orderedCoreMemberExecutor)
	if !ok {
		t.Fatal("the ACP executor has no Core member path")
	}
	if reason := executor.Ineligible(inboundResponses, member, orderedMemberRequest{
		Inbound:   inboundResponses,
		Responses: &openai.ResponsesRequest{Model: "qualified", Store: boolPtr(false), Input: json.RawMessage(`"hello"`)},
		Core:      coreReq,
		RawBody:   rawBody,
	}); reason != "" {
		t.Fatalf("the planned member became ineligible after the graph change: %s", reason)
	}
	outcome, failure := coreExecutor.ExecuteCoreMember(context.Background(), orderedMemberRequest{
		Inbound: inboundResponses,
		Model:   "qualified",
		Core:    coreReq,
		RawBody: rawBody,
	}, member)
	if failure != nil {
		t.Fatalf("pinned execution failed: %+v", failure)
	}
	if outcome == nil || outcome.CoreResp == nil || outcome.CoreResp.Status != "completed" {
		t.Fatalf("outcome = %+v, want a completed Core response", outcome)
	}
	_, _, _, starts := runner.snapshot()
	if len(starts) != 1 {
		t.Fatalf("runner turns = %d, want 1", len(starts))
	}
	start := starts[0]
	if start.ProfileID != "opencode" || start.InstanceID != "inst-1" || start.CredentialVersion != 3 {
		t.Fatalf("turn used the replaced graph reference: %+v", start)
	}
	if len(start.MCP) != 1 || start.MCP[0] != "docs" {
		t.Fatalf("turn MCP = %v, want the approved [docs] pinned at plan time", start.MCP)
	}
}

// TestOrderedACPScopesAreCredentialGenerationScoped proves ACP health state is
// scoped to the pinned credential generation instead of the shared "none" the
// API-key hash produces for an ACP provider.
func TestOrderedACPScopesAreCredentialGenerationScoped(t *testing.T) {
	acp := &config.ACPProviderConfig{RunnerID: "runner-1", CredentialInstance: "inst-1", CredentialVersion: 3}
	member := attemptMember{
		Candidate: provider.ProviderCandidate{ProviderKey: "acp", ModelSlug: "glm-5"},
		Runtime:   memberRuntime{ACP: acp, Generation: acpCredentialGeneration(acp)},
	}
	scopes := scopesForMember(nil, member)
	// Three credential-scoped domains plus the runner-wide one: a crashed or
	// unreachable runner is unavailable for every profile it hosts, so that
	// scope must NOT be qualified by one instance's credential generation.
	if len(scopes) != 4 {
		t.Fatalf("scopes = %d, want 4 (%+v)", len(scopes), scopes)
	}
	generation := acpCredentialGeneration(acp)
	if generation == "" || generation == "none" {
		t.Fatalf("generation = %q, want a credential-derived value", generation)
	}
	for _, scope := range scopes {
		if scope.Kind == scopeRunner {
			if scope.Key != "runner:runner-1" || scope.Generation != "" {
				t.Fatalf("runner scope = %+v, want the unqualified runner-wide key", scope)
			}
			continue
		}
		if scope.Generation != generation {
			t.Fatalf("scope %s generation = %q, want %q", scope.Kind, scope.Generation, generation)
		}
	}
	if !strings.Contains(scopes[2].Key, generation) {
		t.Fatalf("quota scope key %q does not include the generation", scopes[2].Key)
	}

	rotated := &config.ACPProviderConfig{RunnerID: "runner-1", CredentialInstance: "inst-1", CredentialVersion: 4}
	if acpCredentialGeneration(rotated) == generation {
		t.Fatal("a rotated credential generation kept the previous scope key")
	}
}

func boolPtr(value bool) *bool { return &value }

// TestOrderedACPUnboundCredentialIsUnavailable proves an ACP reference without a
// bound credential generation is an availability problem, not a bad request: an
// ACP-only wrapper answers 503 with zero runner dials, and a mixed wrapper serves
// the same request through its HTTP member instead of claiming the request was
// invalid.
func TestOrderedACPUnboundCredentialIsUnavailable(t *testing.T) {
	unbound := acpProviderSpec("acp")
	unbound.ACP = &config.ACPProviderConfig{
		RunnerID:  "runner-1",
		Address:   "127.0.0.1:1",
		ProfileID: "opencode",
		// A revoked credential clears the instance and version.
	}

	runner := &orderedFakeRunner{}
	env := newACPEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			unbound,
			{Key: "raw", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-raw"}},
		},
		Routes: map[string]provider.ModelRoute{
			"acp-only": {Members: []config.RouteMember{{Provider: "acp", Model: "glm-5"}}},
			"mixed": {Members: []config.RouteMember{
				{Provider: "acp", Model: "glm-5"},
				{Provider: "raw", Model: "m-raw"},
			}},
		},
	}, runner)

	recorder := env.doResponses(context.Background(), orderedResponsesBody("acp-only", false, map[string]any{"store": false}))
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 for an unusable ACP reference (body=%s)", recorder.Code, recorder.Body.String())
	}
	if dials, _, _, starts := runner.snapshot(); dials != 0 || len(starts) != 0 {
		t.Fatalf("an unbound credential reached the runner: dials=%d turns=%d", dials, len(starts))
	}

	recorder = env.doResponses(context.Background(), orderedResponsesBody("mixed", false, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("mixed status = %d, want 200 through the HTTP member (body=%s)", recorder.Code, recorder.Body.String())
	}
	if env.upstreams["raw"].Calls() != 1 {
		t.Fatalf("raw HTTP calls = %d, want 1", env.upstreams["raw"].Calls())
	}
	if dials, _, _, starts := runner.snapshot(); dials != 0 || len(starts) != 0 {
		t.Fatalf("the mixed wrapper dialed the unusable ACP member: dials=%d turns=%d", dials, len(starts))
	}
}
