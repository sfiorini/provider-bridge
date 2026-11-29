// Package server tests for managed ordered routing.
//
// This file holds the shared harness for the 4A/4B suites: scriptable fake
// upstreams for every HTTP provider protocol, a provider manager with ordered
// wrapper routes, the adapter registry the real app builds, and helpers to read
// the coordinator's health state.
package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"providerbridge/internal/config"
	"providerbridge/internal/format"
	"providerbridge/internal/protocol/anthropic"
	"providerbridge/internal/protocol/chat"
	"providerbridge/internal/protocol/openai"
	"providerbridge/internal/service/provider"
	"providerbridge/internal/service/runtime"
	"providerbridge/internal/service/store"
)

// ============================================================================
// Scriptable fake upstream
// ============================================================================

// orderedFakeUpstream is one protocol's fake upstream, counting attempts and
// recording the last request body so a test can assert what the member saw.
type orderedFakeUpstream struct {
	key      string
	protocol string
	server   *httptest.Server

	mu       sync.Mutex
	calls    int
	lastBody string
	lastAuth string
	lastKey  string
	lastPath string
}

// Calls returns the number of upstream requests received.
func (u *orderedFakeUpstream) Calls() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls
}

// LastBody returns the most recent request body.
func (u *orderedFakeUpstream) LastBody() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.lastBody
}

// LastAuthorization returns the Authorization header of the most recent request:
// the credential the attempt actually presented to this upstream.
func (u *orderedFakeUpstream) LastAuthorization() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.lastAuth
}

// LastAPIKey returns the x-api-key header of the most recent request (the
// anthropic wire carries the credential there, not in Authorization).
func (u *orderedFakeUpstream) LastAPIKey() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.lastKey
}

// LastPath returns the path of the most recent request.
func (u *orderedFakeUpstream) LastPath() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.lastPath
}

// orderedProviderSpec declares one provider for the harness.
type orderedProviderSpec struct {
	Key      string
	Protocol string
	Models   []string
	APIKey   string
	// Managed/Offers/AllowedOffers declare a managed offer catalog (required
	// for ACP).
	Managed       bool
	Offers        []config.OfferEntry
	AllowedOffers []string
	// ACP is the runner/profile/credential reference for protocol "acp".
	ACP *config.ACPProviderConfig
	// Handler overrides the default protocol handler.
	Handler http.HandlerFunc
}

// orderedEnv is a fully wired server under test.
type orderedEnv struct {
	t         *testing.T
	srv       *Server
	pm        *provider.ProviderManager
	upstreams map[string]*orderedFakeUpstream
	cfg       orderedEnvConfig
}

// orderedEnvConfig configures the harness.
type orderedEnvConfig struct {
	Providers []orderedProviderSpec
	Routes    map[string]provider.ModelRoute
	Store     store.ConfigStore
	Tune      func(*orderedRuntime)
	Plugins   any // reserved
}

// newOrderedEnv builds the harness: fake upstreams, provider manager, adapter
// registry and server.
func newOrderedEnv(t *testing.T, cfg orderedEnvConfig) *orderedEnv {
	t.Helper()
	env := &orderedEnv{t: t, upstreams: map[string]*orderedFakeUpstream{}, cfg: cfg}

	providerCfgs := make(map[string]provider.ProviderConfig, len(cfg.Providers))
	chatClients := map[string]any{}
	for _, spec := range cfg.Providers {
		upstream := newOrderedFakeUpstream(t, spec)
		env.upstreams[spec.Key] = upstream
		apiKey := spec.APIKey
		if apiKey == "" {
			apiKey = "k-" + spec.Key
		}
		providerCfgs[spec.Key] = provider.ProviderConfig{
			BaseURL:       upstream.server.URL,
			APIKey:        apiKey,
			Protocol:      spec.Protocol,
			ModelNames:    spec.Models,
			Managed:       spec.Managed,
			Offers:        spec.Offers,
			AllowedOffers: spec.AllowedOffers,
			ACP:           spec.ACP,
		}
		if spec.Protocol == config.ProtocolOpenAIChat {
			chatClients[spec.Key] = chat.NewClient(chat.ClientConfig{
				BaseURL: upstream.server.URL,
				APIKey:  apiKey,
			})
		}
	}

	pm, err := provider.NewProviderManager(providerCfgs, cfg.Routes)
	if err != nil {
		t.Fatalf("NewProviderManager() error = %v", err)
	}
	env.pm = pm

	srv := New(Config{
		ProviderMgr:     pm,
		AdapterRegistry: newOrderedRegistry(t),
		ChatClients:     chatClients,
		Store:           cfg.Store,
	})
	if cfg.Tune != nil {
		cfg.Tune(srv.orderedRuntimeFor())
	}
	env.srv = srv
	return env
}

// runtimeConfig builds the runtime configuration matching the harness providers:
// every provider def points at its own fake upstream with the harness API key.
func (env *orderedEnv) runtimeConfig() config.Config {
	defs := make(map[string]config.ProviderDef, len(env.cfg.Providers))
	for _, spec := range env.cfg.Providers {
		apiKey := spec.APIKey
		if apiKey == "" {
			apiKey = "k-" + spec.Key
		}
		defs[spec.Key] = config.ProviderDef{
			Protocol: spec.Protocol,
			BaseURL:  env.upstreams[spec.Key].server.URL,
			APIKey:   apiKey,
		}
	}
	return config.Config{ProviderDefs: defs}
}

// attachSnapshotRuntime installs a runtime whose snapshot carries both the
// provider manager and the matching provider defs, so a pinned request can build
// its HTTP transport from the snapshot alone.
func (env *orderedEnv) attachSnapshotRuntime() *runtime.Runtime {
	rt := runtime.NewRuntime(env.runtimeConfig(), env.pm, nil)
	env.srv.runtime = rt
	return rt
}

// newOrderedFakeUpstream starts one fake upstream.
func newOrderedFakeUpstream(t *testing.T, spec orderedProviderSpec) *orderedFakeUpstream {
	t.Helper()
	upstream := &orderedFakeUpstream{key: spec.Key, protocol: spec.Protocol}
	handler := spec.Handler
	if handler == nil {
		handler = defaultProtocolHandler(spec.Protocol, spec.Key)
	}
	upstream.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		upstream.mu.Lock()
		upstream.calls++
		upstream.lastBody = string(body)
		upstream.lastAuth = r.Header.Get("Authorization")
		upstream.lastKey = r.Header.Get("x-api-key")
		upstream.lastPath = r.URL.Path
		upstream.mu.Unlock()
		// Restore the body: the handler still decides stream vs non-stream.
		r.Body = io.NopCloser(bytes.NewReader(body))
		handler(w, r)
	}))
	t.Cleanup(upstream.server.Close)
	return upstream
}

// defaultProtocolHandler serves a well-formed success for the protocol.
func defaultProtocolHandler(protocol, key string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		stream := strings.Contains(readBodyForStreamProbe(r), `"stream":true`) ||
			strings.Contains(r.URL.Path, "stream")
		switch protocol {
		case config.ProtocolAnthropic:
			if stream {
				writeRawSSE(w, anthropicStreamFrames("m-"+key, "ok"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, anthropicNonStreamBody("m-"+key, "ok"))
		case config.ProtocolOpenAIChat:
			if stream {
				writeRawSSE(w, chatStreamFrames("m-"+key, "ok"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, chatNonStreamBody("m-"+key, "ok"))
		case config.ProtocolOpenAIResponse:
			if stream {
				writeRawSSE(w, responsesStreamFrames("m-"+key, "ok"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, responsesNonStreamBody("m-"+key, "ok"))
		default:
			http.Error(w, "unsupported protocol", http.StatusInternalServerError)
		}
	}
}

// readBodyForStreamProbe peeks at the request body without consuming it.
func readBodyForStreamProbe(r *http.Request) string {
	if r.Body == nil {
		return ""
	}
	body, _ := io.ReadAll(r.Body)
	r.Body = io.NopCloser(strings.NewReader(string(body)))
	return string(body)
}

// writeRawSSE writes raw SSE frames the upstream way.
func writeRawSSE(w http.ResponseWriter, frames string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	for _, frame := range strings.SplitAfter(frames, "\n\n") {
		if frame == "" {
			continue
		}
		_, _ = io.WriteString(w, frame)
		if flusher != nil {
			flusher.Flush()
		}
	}
}

// newOrderedRegistry builds the registry the real app builds: all three inbound
// client adapters plus the anthropic and openai-chat provider adapters.
func newOrderedRegistry(t *testing.T) *format.Registry {
	t.Helper()
	hooks := format.CorePluginHooks{}.WithDefaults()
	reg := format.NewRegistry()

	oai := openai.NewOpenAIAdapter(hooks)
	if err := reg.RegisterClient(oai); err != nil {
		t.Fatalf("RegisterClient(openai-response): %v", err)
	}
	if err := reg.RegisterClientStream(oai); err != nil {
		t.Fatalf("RegisterClientStream(openai-response): %v", err)
	}
	anthClient := anthropic.NewAnthropicClientAdapter(hooks)
	if err := reg.RegisterClient(anthClient); err != nil {
		t.Fatalf("RegisterClient(anthropic-messages): %v", err)
	}
	if err := reg.RegisterClientStream(anthClient); err != nil {
		t.Fatalf("RegisterClientStream(anthropic-messages): %v", err)
	}
	chatClient := chat.NewChatClientAdapter(hooks)
	if err := reg.RegisterClient(chatClient); err != nil {
		t.Fatalf("RegisterClient(chat-completions): %v", err)
	}
	if err := reg.RegisterClientStream(chatClient); err != nil {
		t.Fatalf("RegisterClientStream(chat-completions): %v", err)
	}
	anthProvider := anthropic.NewAnthropicProviderAdapter(1024, dispatchNoopCache{}, hooks)
	if err := reg.RegisterProvider(anthProvider); err != nil {
		t.Fatalf("RegisterProvider(anthropic): %v", err)
	}
	if err := reg.RegisterProviderStream(anthProvider); err != nil {
		t.Fatalf("RegisterProviderStream(anthropic): %v", err)
	}
	chatProvider := chat.NewChatProviderAdapter(1024, nil, hooks)
	if err := reg.RegisterProvider(chatProvider); err != nil {
		t.Fatalf("RegisterProvider(openai-chat): %v", err)
	}
	if err := reg.RegisterProviderStream(chatProvider); err != nil {
		t.Fatalf("RegisterProviderStream(openai-chat): %v", err)
	}
	return reg
}

// ============================================================================
// Wire bodies
// ============================================================================

// anthropicNonStreamBody is a complete Anthropic message.
func anthropicNonStreamBody(model, text string) string {
	payload := map[string]any{
		"id":          "msg_1",
		"type":        "message",
		"role":        "assistant",
		"model":       model,
		"content":     []map[string]any{{"type": "text", "text": text}},
		"stop_reason": "end_turn",
		"usage":       map[string]any{"input_tokens": 3, "output_tokens": 2},
	}
	encoded, _ := json.Marshal(payload)
	return string(encoded)
}

// anthropicStreamFrames is a complete Anthropic SSE stream.
func anthropicStreamFrames(model, text string) string {
	frames := []string{
		`event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"` + model + `","content":[],"stop_reason":null,"usage":{"input_tokens":3,"output_tokens":0}}}

`,
		`event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

`,
		`event: ping
data: {"type":"ping"}

`,
		`event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"` + text + `"}}

`,
		`event: content_block_stop
data: {"type":"content_block_stop","index":0}

`,
		`event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn","stop_sequence":null},"usage":{"output_tokens":2}}

`,
		`event: message_stop
data: {"type":"message_stop"}

`,
	}
	return strings.Join(frames, "")
}

// chatNonStreamBody is a complete Chat Completions response.
func chatNonStreamBody(model, text string) string {
	payload := map[string]any{
		"id":      "chatcmpl-1",
		"object":  "chat.completion",
		"created": 1,
		"model":   model,
		"choices": []map[string]any{{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": text},
			"finish_reason": "stop",
		}},
		"usage": map[string]any{"prompt_tokens": 3, "completion_tokens": 2, "total_tokens": 5},
	}
	encoded, _ := json.Marshal(payload)
	return string(encoded)
}

// chatStreamFrames is a complete Chat Completions SSE stream including the
// usage-only chunk and the terminal marker.
func chatStreamFrames(model, text string) string {
	frames := []string{
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"` + model + `","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}

`,
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"` + model + `","choices":[{"index":0,"delta":{"content":"` + text + `"},"finish_reason":null}]}

`,
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"` + model + `","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}

`,
		`data: {"id":"chatcmpl-1","object":"chat.completion.chunk","created":1,"model":"` + model + `","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}

`,
		"data: [DONE]\n\n",
	}
	return strings.Join(frames, "")
}

// responsesNonStreamBody is a complete Responses object.
func responsesNonStreamBody(model, text string) string {
	payload := map[string]any{
		"id":      "resp_1",
		"object":  "response",
		"created": 1,
		"status":  "completed",
		"model":   model,
		"output": []map[string]any{{
			"type": "message",
			"role": "assistant",
			"id":   "msg_1",
			"content": []map[string]any{{
				"type": "output_text",
				"text": text,
			}},
		}},
		"usage": map[string]any{"input_tokens": 3, "output_tokens": 2, "total_tokens": 5},
	}
	encoded, _ := json.Marshal(payload)
	return string(encoded)
}

// responsesStreamFrames is a complete Responses SSE stream with lifecycle
// frames before the first content.
func responsesStreamFrames(model, text string) string {
	frames := []string{
		`event: response.created
data: {"type":"response.created","response":{"id":"resp_1","object":"response","status":"in_progress","model":"` + model + `"}}

`,
		`event: response.in_progress
data: {"type":"response.in_progress","response":{"id":"resp_1","object":"response","status":"in_progress","model":"` + model + `"}}

`,
		`event: response.output_item.added
data: {"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}

`,
		`event: response.content_part.added
data: {"type":"response.content_part.added","item_id":"msg_1","output_index":0,"content_index":0,"part":{"type":"output_text","text":""}}

`,
		`event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"` + text + `"}

`,
		`event: response.output_text.done
data: {"type":"response.output_text.done","item_id":"msg_1","output_index":0,"content_index":0,"text":"` + text + `"}

`,
		`event: response.completed
data: {"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","model":"` + model + `","output":[{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"` + text + `"}]}],"usage":{"input_tokens":3,"output_tokens":2,"total_tokens":5}}}

`,
	}
	return strings.Join(frames, "")
}

// responsesLifecycleOnlyFrames is a stream that never reaches content: two
// lifecycle frames, then the connection ends.
func responsesLifecycleOnlyFrames(model string) string {
	frames := []string{
		`event: response.created
data: {"type":"response.created","response":{"id":"resp_1","object":"response","status":"in_progress","model":"` + model + `"}}

`,
		`event: response.in_progress
data: {"type":"response.in_progress","response":{"id":"resp_1","object":"response","status":"in_progress","model":"` + model + `"}}

`,
	}
	return strings.Join(frames, "")
}

// ============================================================================
// Request helpers
// ============================================================================

// doResponses posts a Responses request through the server mux.
func (env *orderedEnv) doResponses(ctx context.Context, body string) *httptest.ResponseRecorder {
	env.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body)).WithContext(ctx)
	recorder := httptest.NewRecorder()
	env.srv.ServeHTTP(recorder, req)
	return recorder
}

// doMessages posts an Anthropic Messages request through the server mux.
func (env *orderedEnv) doMessages(ctx context.Context, body string) *httptest.ResponseRecorder {
	env.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)).WithContext(ctx)
	recorder := httptest.NewRecorder()
	env.srv.ServeHTTP(recorder, req)
	return recorder
}

// doChat posts a Chat Completions request through the server mux.
func (env *orderedEnv) doChat(ctx context.Context, body string) *httptest.ResponseRecorder {
	env.t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)).WithContext(ctx)
	recorder := httptest.NewRecorder()
	env.srv.ServeHTTP(recorder, req)
	return recorder
}

// newJSONRequest builds an httptest request for the given path and body.
func newJSONRequest(t *testing.T, path, body string) *http.Request {
	t.Helper()
	return httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
}

// recordRequest serves one request through the server mux.
func recordRequest(t *testing.T, env *orderedEnv, req *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	env.srv.ServeHTTP(recorder, req)
	return recorder
}

// healthEntry returns the coordinator's current health entry for a scope key.
func (env *orderedEnv) healthEntry(scopeKey string) *healthEntry {
	rt := env.srv.orderedRuntimeFor()
	rt.health.mu.Lock()
	defer rt.health.mu.Unlock()
	entry := rt.health.entries[scopeKey]
	if entry == nil {
		return nil
	}
	copied := *entry
	return &copied
}

// healthEntriesWithPrefix returns every health entry whose scope key starts with
// prefix, so a test can assert on a generation-scoped key without hardcoding the
// generation.
func (env *orderedEnv) healthEntriesWithPrefix(prefix string) []*healthEntry {
	rt := env.srv.orderedRuntimeFor()
	rt.health.mu.Lock()
	defer rt.health.mu.Unlock()
	var out []*healthEntry
	for key, entry := range rt.health.entries {
		if strings.HasPrefix(key, prefix) {
			copied := *entry
			copied.Reason = key
			out = append(out, &copied)
		}
	}
	return out
}

// scopeKeys exposes the generation-scoped scope keys the coordinator uses for a
// provider/model under the manager currently installed on the server.
func (env *orderedEnv) scopeKeys(providerKey, modelSlug string) (offer, providerScopeKey, quota string) {
	candidate := provider.ProviderCandidate{ProviderKey: providerKey, ModelSlug: modelSlug}
	scopes := scopesForCandidate(env.pm, candidate)
	return scopes[0].Key, scopes[1].Key, scopes[2].Key
}

// scopeKeysFor exposes the same keys for an explicit credential generation.
func (env *orderedEnv) scopeKeysFor(providerKey, modelSlug, generation string) (offer, providerScopeKey, quota string) {
	candidate := provider.ProviderCandidate{ProviderKey: providerKey, ModelSlug: modelSlug}
	scopes := scopesForGeneration(candidate, generation)
	return scopes[0].Key, scopes[1].Key, scopes[2].Key
}

// ============================================================================
// Durable operational store
// ============================================================================

// orderedStaticConfigStore is a do-nothing ConfigStore: the harness only needs
// the durable operational-state half, but New's Config field is typed as the
// full interface.
type orderedStaticConfigStore struct{}

func (orderedStaticConfigStore) StageChange(store.ChangeRow) (int64, error) { return 0, nil }
func (orderedStaticConfigStore) StageChanges(context.Context, []store.ChangeRow) ([]int64, error) {
	return nil, nil
}
func (orderedStaticConfigStore) ListPendingChanges() ([]store.ChangeRow, error) { return nil, nil }
func (orderedStaticConfigStore) ApplyPendingChanges(context.Context, store.ReloadFunc) error {
	return nil
}
func (orderedStaticConfigStore) DiscardPendingChanges() error { return nil }
func (orderedStaticConfigStore) LoadAll() (*config.Config, error) {
	return &config.Config{}, nil
}
func (orderedStaticConfigStore) SeedFromConfig(*config.Config) error { return nil }
func (orderedStaticConfigStore) SaveConfig(context.Context, *config.Config) (string, error) {
	return "", nil
}
func (orderedStaticConfigStore) SaveConfigIfRevision(context.Context, *config.Config, string) (string, error) {
	return "", nil
}
func (orderedStaticConfigStore) SaveConfigAtRevision(context.Context, *config.Config, string, string) (string, error) {
	return "", nil
}
func (orderedStaticConfigStore) CurrentRevision() (string, error) { return "", nil }
func (orderedStaticConfigStore) ExportYAML(bool) ([]byte, error)  { return nil, nil }
func (orderedStaticConfigStore) LoadProviderKeyIndexes(context.Context) (map[string]int, error) {
	return map[string]int{}, nil
}
func (orderedStaticConfigStore) SetProviderKeyIndex(context.Context, string, int) error { return nil }

// orderedDurableStore is an in-memory ConfigStore that also implements the
// durable operational-state interface, so a test can restart the server over the
// same state.
type orderedDurableStore struct {
	orderedStaticConfigStore
	mu   sync.Mutex
	rows map[string]store.OperationalStateRow
}

// newOrderedDurableStore builds an empty durable store.
func newOrderedDurableStore() *orderedDurableStore {
	return &orderedDurableStore{rows: map[string]store.OperationalStateRow{}}
}

// LoadOperationalStates implements store.OperationalStateStore.
func (s *orderedDurableStore) LoadOperationalStates(context.Context) ([]store.OperationalStateRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]store.OperationalStateRow, 0, len(s.rows))
	for _, row := range s.rows {
		out = append(out, row)
	}
	return out, nil
}

// UpsertOperationalState implements store.OperationalStateStore.
func (s *orderedDurableStore) UpsertOperationalState(_ context.Context, row store.OperationalStateRow) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows[row.ScopeKey] = row
	return nil
}

// DeleteOperationalState implements store.OperationalStateStore.
func (s *orderedDurableStore) DeleteOperationalState(_ context.Context, scopeKey string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.rows, scopeKey)
	return nil
}

// waitFor polls until cond is true or the deadline expires.
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	return cond()
}
