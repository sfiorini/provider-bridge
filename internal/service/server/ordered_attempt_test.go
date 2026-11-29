// Package server tests for the ordered attempt coordinator (story 4A).
//
// Every test name starts with TestOrderedAttempt so the story gate
// `go test -race ./internal/service/server -run TestOrderedAttempt -count=10`
// runs exactly this suite. The tests drive real HTTP inbounds against fake
// upstreams: quota/5xx/lifecycle/cancellation behavior is observed on the wire,
// and health state is read from the coordinator.
package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"providerbridge/internal/config"
	"providerbridge/internal/format"
	"providerbridge/internal/service/provider"
)

// orderedResponsesBody builds a minimal Responses request body.
func orderedResponsesBody(model string, stream bool, extra map[string]any) string {
	body := map[string]any{
		"model": model,
		"input": "hello",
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

// orderedWrapperRoutes builds a single wrapper route over concrete members.
func orderedWrapperRoutes(alias string, members []config.RouteMember) map[string]provider.ModelRoute {
	return map[string]provider.ModelRoute{
		alias: {Members: members},
	}
}

// failingResponsesHandler always rejects with a status and optional headers.
func failingResponsesHandler(status int, headers map[string]string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		for key, value := range headers {
			w.Header().Set(key, value)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"error":{"message":"upstream rejected","type":"upstream_error"}}`)
	}
}

// ============================================================================
// Quota (429) with Retry-After
// ============================================================================

// TestOrderedAttemptQuotaRetryAfterHTTPDate checks that a 429 with an HTTP-date
// Retry-After cools the credential scope for exactly that long, falls back to the
// next member, and that the NEXT request already skips the cooling member
// without sleeping on the request path.
func TestOrderedAttemptQuotaRetryAfterHTTPDate(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "primary", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-primary"},
				Handler: failingResponsesHandler(http.StatusTooManyRequests, map[string]string{
					"Retry-After": time.Now().Add(90 * time.Second).UTC().Format(http.TimeFormat),
				})},
			{Key: "backup", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-backup"}},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{
			{Provider: "primary", Model: "m-primary"},
			{Provider: "backup", Model: "m-backup"},
		}),
	})

	first := env.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{"store": false}))
	if first.Code != http.StatusOK {
		t.Fatalf("first request status = %d, want 200 (body=%s)", first.Code, first.Body.String())
	}
	if env.upstreams["backup"].Calls() != 1 {
		t.Fatalf("backup calls = %d, want 1", env.upstreams["backup"].Calls())
	}

	_, _, quotaKey := env.scopeKeys("primary", "m-primary")
	entry := env.healthEntry(quotaKey)
	if entry == nil || !entry.Quarantined {
		t.Fatalf("quota scope %q not quarantined: %+v", quotaKey, entry)
	}
	remaining := time.Until(entry.CoolUntil)
	if remaining < 80*time.Second || remaining > 95*time.Second {
		t.Fatalf("quota cooldown = %s, want ~90s from the HTTP-date Retry-After", remaining)
	}

	// The next request must not even touch the cooling member.
	second := env.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{"store": false}))
	if second.Code != http.StatusOK {
		t.Fatalf("second request status = %d, want 200 (body=%s)", second.Code, second.Body.String())
	}
	if env.upstreams["primary"].Calls() != 1 {
		t.Fatalf("primary calls = %d, want 1 (cooling member must be skipped)", env.upstreams["primary"].Calls())
	}
	if env.upstreams["backup"].Calls() != 2 {
		t.Fatalf("backup calls = %d, want 2", env.upstreams["backup"].Calls())
	}
}

// TestOrderedAttemptQuotaExhausted returns 429 with the earliest usable
// Retry-After when every member is quota-blocked.
func TestOrderedAttemptQuotaExhausted(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "a", Protocol: config.ProtocolOpenAIResponse, Models: []string{"ma"},
				Handler: failingResponsesHandler(http.StatusTooManyRequests, map[string]string{"Retry-After": "30"})},
			{Key: "b", Protocol: config.ProtocolOpenAIResponse, Models: []string{"mb"},
				Handler: failingResponsesHandler(http.StatusTooManyRequests, map[string]string{"Retry-After": "45"})},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{
			{Provider: "a", Model: "ma"},
			{Provider: "b", Model: "mb"},
		}),
	})

	recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{"store": false}))
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429 (body=%s)", recorder.Code, recorder.Body.String())
	}
	// Both members were attempted; the earliest usable hint (30s) is reported.
	if got := recorder.Header().Get("Retry-After"); got != "30" {
		t.Fatalf("Retry-After = %q, want 30 (the earliest usable hint)", got)
	}
	if env.upstreams["a"].Calls() != 1 || env.upstreams["b"].Calls() != 1 {
		t.Fatalf("calls = %d/%d, want 1/1", env.upstreams["a"].Calls(), env.upstreams["b"].Calls())
	}
}

// ============================================================================
// Transient 5xx
// ============================================================================

// TestOrderedAttemptTransient5xxFallsBack checks a 5xx is replay-safe before
// content: the next member serves, the failed pair cools briefly, and a later
// request skips it.
func TestOrderedAttemptTransient5xxFallsBack(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "flaky", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-flaky"},
				Handler: failingResponsesHandler(http.StatusInternalServerError, nil)},
			{Key: "steady", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-steady"}},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{
			{Provider: "flaky", Model: "m-flaky"},
			{Provider: "steady", Model: "m-steady"},
		}),
	})

	recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	offerKey, _, _ := env.scopeKeys("flaky", "m-flaky")
	entry := env.healthEntry(offerKey)
	if entry == nil || entry.FailureCount != 1 {
		t.Fatalf("offer scope %q failure state = %+v, want 1 failure", offerKey, entry)
	}
	if !entry.CoolUntil.After(time.Now()) {
		t.Fatalf("offer scope %q not cooling: %+v", offerKey, entry)
	}

	second := env.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{"store": false}))
	if second.Code != http.StatusOK {
		t.Fatalf("second status = %d, want 200", second.Code)
	}
	if env.upstreams["flaky"].Calls() != 1 {
		t.Fatalf("flaky calls = %d, want 1 (transient cooldown must skip it)", env.upstreams["flaky"].Calls())
	}
}

// TestOrderedAttemptDeterministic400IsTerminal checks a deterministic upstream
// rejection is not retried: the sibling member is never called and the client
// gets a sanitized bridge error.
func TestOrderedAttemptDeterministic400IsTerminal(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "strict", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-strict"},
				Handler: failingResponsesHandler(http.StatusBadRequest, nil)},
			{Key: "fallback", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-fallback"}},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{
			{Provider: "strict", Model: "m-strict"},
			{Provider: "fallback", Model: "m-fallback"},
		}),
	})

	recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{"store": false}))
	if recorder.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (deterministic rejections are terminal)", recorder.Code)
	}
	if env.upstreams["fallback"].Calls() != 0 {
		t.Fatalf("fallback calls = %d, want 0", env.upstreams["fallback"].Calls())
	}
}

// ============================================================================
// Commit boundary: delayed ping, first text, empty success
// ============================================================================

// TestOrderedAttemptDelayedPingRetriesBeforeContent checks that an attempt which
// only emits lifecycle frames (a ping loop) never commits: the first-content
// budget expires and the next member serves, with a single client lifecycle.
func TestOrderedAttemptDelayedPingRetriesBeforeContent(t *testing.T) {
	release := make(chan struct{})
	stalled := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		// Emit one lifecycle frame, then stall until the test releases it.
		fmt.Fprint(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\"}}\n\n")
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-release
	})

	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "sleepy", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-sleepy"}, Handler: stalled},
			{Key: "awake", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-awake"}},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{
			{Provider: "sleepy", Model: "m-sleepy"},
			{Provider: "awake", Model: "m-awake"},
		}),
		Tune: func(rt *orderedRuntime) {
			rt.attemptTimeout = 120 * time.Millisecond
			rt.firstContentBudget = 40 * time.Millisecond
		},
	})
	defer close(release)

	started := time.Now()
	recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", true, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	if !strings.Contains(body, "response.completed") {
		t.Fatalf("client stream has no terminal completion: %s", body)
	}
	if strings.Count(body, "event: response.created") != 1 {
		t.Fatalf("client stream must carry exactly one lifecycle start, got:\n%s", body)
	}
	if env.upstreams["sleepy"].Calls() != 1 || env.upstreams["awake"].Calls() != 1 {
		t.Fatalf("calls = %d/%d, want 1/1", env.upstreams["sleepy"].Calls(), env.upstreams["awake"].Calls())
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("attempt took %s; the first-content budget did not bound the stalled member", elapsed)
	}
}

// TestOrderedAttemptFirstTextCommitsWithoutFallback checks that once content has
// reached the client, a later upstream failure is rendered on that same stream
// and no second member contributes.
func TestOrderedAttemptFirstTextCommitsWithoutFallback(t *testing.T) {
	partial := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `event: response.created
data: {"type":"response.created","response":{"id":"resp_1","status":"in_progress","model":"m-partial"}}

`)
		fmt.Fprint(w, `event: response.output_text.delta
data: {"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"hello"}

`)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		// Then the upstream dies without a terminal event.
	})

	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "partial", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-partial"}, Handler: partial},
			{Key: "other", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-other"}},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{
			{Provider: "partial", Model: "m-partial"},
			{Provider: "other", Model: "m-other"},
		}),
	})

	recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", true, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	if !strings.Contains(body, `"delta":"hello"`) {
		t.Fatalf("committed content missing: %s", body)
	}
	if !strings.Contains(body, "response.failed") {
		t.Fatalf("post-commit failure must emit response.failed: %s", body)
	}
	if env.upstreams["other"].Calls() != 0 {
		t.Fatalf("other calls = %d, want 0 (no fallback after commit)", env.upstreams["other"].Calls())
	}
	if strings.Contains(body, "m-other") {
		t.Fatalf("second member identity leaked into the stream: %s", body)
	}
}

// TestOrderedAttemptEmptySuccessCommits checks a validated terminal success with
// no content commits the attempt instead of failing over.
func TestOrderedAttemptEmptySuccessCommits(t *testing.T) {
	emptySuccess := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `event: response.completed
data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"m-empty","output":[]}}

`)
	})
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "empty", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-empty"}, Handler: emptySuccess},
			{Key: "spare", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-spare"}},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{
			{Provider: "empty", Model: "m-empty"},
			{Provider: "spare", Model: "m-spare"},
		}),
	})

	recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", true, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "response.completed") {
		t.Fatalf("empty success not forwarded: %s", recorder.Body.String())
	}
	if env.upstreams["spare"].Calls() != 0 {
		t.Fatalf("spare calls = %d, want 0 (a successful empty response commits)", env.upstreams["spare"].Calls())
	}
}

// TestOrderedAttemptStreamWithoutTerminalFailsBeforeContent checks an EOF before
// any content is a failure, even after lifecycle frames.
func TestOrderedAttemptStreamWithoutTerminalFailsBeforeContent(t *testing.T) {
	truncated := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, responsesLifecycleOnlyFrames("m-truncated"))
	})
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "truncated", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-truncated"}, Handler: truncated},
			{Key: "good", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-good"}},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{
			{Provider: "truncated", Model: "m-truncated"},
			{Provider: "good", Model: "m-good"},
		}),
	})

	recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", true, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	if env.upstreams["good"].Calls() != 1 {
		t.Fatalf("good calls = %d, want 1", env.upstreams["good"].Calls())
	}
	if strings.Count(recorder.Body.String(), "event: response.created") != 1 {
		t.Fatalf("client saw more than one lifecycle: %s", recorder.Body.String())
	}
}

// ============================================================================
// Ambiguous action
// ============================================================================

// TestOrderedAttemptAmbiguousActionIsTerminal checks a request that authorizes a
// server-side action (native web search) closes the retry window: a 5xx after
// dispatch is terminal, not a fallback.
func TestOrderedAttemptAmbiguousActionIsTerminal(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "search", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-search"},
				Handler: failingResponsesHandler(http.StatusInternalServerError, nil)},
			{Key: "sibling", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-sibling"}},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{
			{Provider: "search", Model: "m-search"},
			{Provider: "sibling", Model: "m-sibling"},
		}),
	})

	body := orderedResponsesBody("coding", false, map[string]any{
		"store": false,
		"tools": []map[string]any{{"type": "web_search"}},
	})
	recorder := env.doResponses(context.Background(), body)
	if recorder.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (ambiguous action is terminal, body=%s)", recorder.Code, recorder.Body.String())
	}
	if env.upstreams["sibling"].Calls() != 0 {
		t.Fatalf("sibling calls = %d, want 0 (no replay after a side effect)", env.upstreams["sibling"].Calls())
	}
	if !strings.Contains(recorder.Body.String(), "side effects") {
		t.Fatalf("terminal error must explain the closed retry window: %s", recorder.Body.String())
	}
}

// ============================================================================
// Cancellation and client failure
// ============================================================================

// TestOrderedAttemptFailedWriteIsTerminal checks a failed client write ends the
// request without a fallback: a second model can never contribute.
func TestOrderedAttemptFailedWriteIsTerminal(t *testing.T) {
	broken := &brokenWriter{header: http.Header{}}
	req := httptest.NewRequest(http.MethodPost, "/v1/responses",
		strings.NewReader(orderedResponsesBody("coding", false, map[string]any{"store": false})))
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "one", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-one"}},
			{Key: "two", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-two"}},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{
			{Provider: "one", Model: "m-one"},
			{Provider: "two", Model: "m-two"},
		}),
	})
	env.srv.ServeHTTP(broken, req)
	if env.upstreams["two"].Calls() != 0 {
		t.Fatalf("two calls = %d, want 0 (a failed client write is terminal)", env.upstreams["two"].Calls())
	}
}

// brokenWriter fails every body write.
type brokenWriter struct {
	header http.Header
	status int
}

func (b *brokenWriter) Header() http.Header    { return b.header }
func (b *brokenWriter) WriteHeader(status int) { b.status = status }
func (b *brokenWriter) Write([]byte) (int, error) {
	return 0, fmt.Errorf("client gone")
}

// TestOrderedAttemptDisconnectDoesNotPenalizeHealth checks a client cancellation
// stops the attempt, leaves no member in cooldown, and does not fall back.
func TestOrderedAttemptDisconnectDoesNotPenalizeHealth(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	gate := make(chan struct{}, 1)
	stalled := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case gate <- struct{}{}:
		default:
		}
		<-release
	})

	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "slow", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-slow"}, Handler: stalled},
			{Key: "next", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-next"}},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{
			{Provider: "slow", Model: "m-slow"},
			{Provider: "next", Model: "m-next"},
		}),
		Tune: func(rt *orderedRuntime) { rt.attemptTimeout = 10 * time.Second },
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		env.doResponses(ctx, orderedResponsesBody("coding", false, map[string]any{"store": false}))
	}()
	select {
	case <-gate:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream was never called")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("canceled request did not return")
	}

	offerKey, providerKey, _ := env.scopeKeys("slow", "m-slow")
	if entry := env.healthEntry(offerKey); entry != nil && entry.FailureCount > 0 {
		t.Fatalf("downstream disconnect penalized the offer: %+v", entry)
	}
	if entry := env.healthEntry(providerKey); entry != nil && entry.FailureCount > 0 {
		t.Fatalf("downstream disconnect penalized the provider: %+v", entry)
	}
	if env.upstreams["next"].Calls() != 0 {
		t.Fatalf("next calls = %d, want 0 (client cancellation wins over fallback)", env.upstreams["next"].Calls())
	}
}

// ============================================================================
// Half-open leases and durable state
// ============================================================================

// TestOrderedAttemptHalfOpenLeaseUnderContention checks that a cooling scope
// admits exactly one probe once its cooldown expires, even under concurrent
// requests, and that the other requests continue down their own lists.
func TestOrderedAttemptHalfOpenLeaseUnderContention(t *testing.T) {
	var probeHits int32
	probeGate := make(chan struct{})
	probe := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&probeHits, 1)
		<-probeGate
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, responsesNonStreamBody("m-probe", "ok"))
	})
	defer func() {
		// Never leave a blocked handler behind on failure: httptest.Server.Close
		// waits for active connections.
		select {
		case <-probeGate:
		default:
			close(probeGate)
		}
	}()

	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "probe", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-probe"}, Handler: probe},
			{Key: "rest", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-rest"}},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{
			{Provider: "probe", Model: "m-probe"},
			{Provider: "rest", Model: "m-rest"},
		}),
		Tune: func(rt *orderedRuntime) { rt.attemptTimeout = 5 * time.Second },
	})

	// Put the probe scope into a just-expired cooldown with a failure count.
	rt := env.srv.orderedRuntimeFor()
	offerKey, _, _ := env.scopeKeys("probe", "m-probe")
	rt.health.mu.Lock()
	rt.health.entries[offerKey] = &healthEntry{FailureCount: 1, CoolUntil: time.Now().Add(-time.Millisecond)}
	rt.health.mu.Unlock()

	const requests = 8
	var wg sync.WaitGroup
	statuses := make([]int, requests)
	for i := 0; i < requests; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{"store": false}))
			statuses[idx] = recorder.Code
		}(i)
	}

	if !waitFor(t, 3*time.Second, func() bool { return atomic.LoadInt32(&probeHits) >= 1 }) {
		t.Fatalf("probe hits = %d, want a half-open probe", atomic.LoadInt32(&probeHits))
	}
	// Give the other requests time to learn the lease is taken, then release
	// the probe. Any additional probe would have incremented the counter.
	if !waitFor(t, 3*time.Second, func() bool { return env.upstreams["rest"].Calls() == requests-1 }) {
		t.Fatalf("rest calls = %d, want %d", env.upstreams["rest"].Calls(), requests-1)
	}
	close(probeGate)
	wg.Wait()

	if got := atomic.LoadInt32(&probeHits); got != 1 {
		t.Fatalf("probe hits = %d, want 1", got)
	}
	for i, status := range statuses {
		if status != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200", i, status)
		}
	}
	if env.upstreams["rest"].Calls() != requests-1 {
		t.Fatalf("rest calls = %d, want %d (only the probe stays on the cooling member)",
			env.upstreams["rest"].Calls(), requests-1)
	}
}

// TestOrderedAttemptDurableQuotaSurvivesRestart checks durable quota state is
// reloaded by a new server over the same store, so a restart cannot resurrect a
// blocked credential.
func TestOrderedAttemptDurableQuotaSurvivesRestart(t *testing.T) {
	durable := newOrderedDurableStore()
	providers := []orderedProviderSpec{
		{Key: "cold", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-cold"},
			Handler: failingResponsesHandler(http.StatusTooManyRequests, map[string]string{"Retry-After": "120"})},
		{Key: "warm", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-warm"}},
	}
	routes := orderedWrapperRoutes("coding", []config.RouteMember{
		{Provider: "cold", Model: "m-cold"},
		{Provider: "warm", Model: "m-warm"},
	})
	first := newOrderedEnv(t, orderedEnvConfig{Providers: providers, Routes: routes, Store: durable})
	if recorder := first.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{"store": false})); recorder.Code != http.StatusOK {
		t.Fatalf("first status = %d, want 200", recorder.Code)
	}
	_, _, quotaKey := first.scopeKeys("cold", "m-cold")
	if !waitFor(t, 2*time.Second, func() bool {
		durable.mu.Lock()
		defer durable.mu.Unlock()
		row, ok := durable.rows[quotaKey]
		return ok && row.Quarantined
	}) {
		t.Fatal("quota state was never persisted")
	}

	// A new server over the same store must load the durable row before
	// serving, so a restart cannot resurrect the blocked credential.
	restarted := newOrderedEnv(t, orderedEnvConfig{Providers: providers, Routes: routes, Store: durable})
	if entry := restarted.healthEntry(quotaKey); entry == nil || !entry.Quarantined {
		t.Fatalf("restarted server did not load durable quota state: %+v", entry)
	}
	recorder := restarted.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("restarted status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	if restarted.upstreams["cold"].Calls() != 0 {
		t.Fatalf("cold calls after restart = %d, want 0 (durable quota must skip it)",
			restarted.upstreams["cold"].Calls())
	}
}

// TestOrderedAttemptGenerationScopedRecovery checks that rotating the credential
// immediately recovers the provider: the quota scope is keyed by generation.
func TestOrderedAttemptGenerationScopedRecovery(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "rotating", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-rot"}, APIKey: "key-one"},
			{Key: "other", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-other"}},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{
			{Provider: "rotating", Model: "m-rot"},
			{Provider: "other", Model: "m-other"},
		}),
	})
	rt := env.srv.orderedRuntimeFor()
	_, _, oldQuotaKey := env.scopeKeys("rotating", "m-rot")
	rt.health.mu.Lock()
	rt.health.entries[oldQuotaKey] = &healthEntry{FailureCount: 1, Quarantined: true,
		CoolUntil: time.Now().Add(5 * time.Minute), Generation: strings.TrimPrefix(oldQuotaKey, "quota:rotating:")}
	rt.health.mu.Unlock()

	// Rotation: the provider now holds a different credential.
	rotated, err := provider.NewProviderManager(map[string]provider.ProviderConfig{
		"rotating": {BaseURL: env.upstreams["rotating"].server.URL, APIKey: "key-two",
			Protocol: config.ProtocolOpenAIResponse, ModelNames: []string{"m-rot"}},
		"other": {BaseURL: env.upstreams["other"].server.URL, APIKey: "k-other",
			Protocol: config.ProtocolOpenAIResponse, ModelNames: []string{"m-other"}},
	}, orderedWrapperRoutes("coding", []config.RouteMember{
		{Provider: "rotating", Model: "m-rot"},
		{Provider: "other", Model: "m-other"},
	}))
	if err != nil {
		t.Fatalf("NewProviderManager() error = %v", err)
	}
	env.srv.providerMgr = rotated

	recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	if env.upstreams["rotating"].Calls() != 1 {
		t.Fatalf("rotating calls = %d, want 1 (a new credential generation recovers immediately)",
			env.upstreams["rotating"].Calls())
	}
}

// ============================================================================
// Eligibility
// ============================================================================

// TestOrderedAttemptNoEligibleMemberReturns400 checks a wrapper of members that
// cannot honor the request yields a native 400 naming the unsupported field.
func TestOrderedAttemptNoEligibleMemberReturns400(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "anth", Protocol: config.ProtocolAnthropic, Models: []string{"m-anth"}},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "anth", Model: "m-anth"}}),
	})

	// store omitted means true: an anthropic member has no storage semantics.
	recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", false, nil))
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "storage") {
		t.Fatalf("400 must name the unsupported field: %s", recorder.Body.String())
	}
	if env.upstreams["anth"].Calls() != 0 {
		t.Fatalf("anth calls = %d, want 0", env.upstreams["anth"].Calls())
	}

	// store=false makes the same member eligible.
	ok := env.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{"store": false}))
	if ok.Code != http.StatusOK {
		t.Fatalf("store=false status = %d, want 200 (body=%s)", ok.Code, ok.Body.String())
	}
	if env.upstreams["anth"].Calls() != 1 {
		t.Fatalf("anth calls = %d, want 1", env.upstreams["anth"].Calls())
	}
}

// TestOrderedAttemptRequestDeadlineReturns504 checks request deadline exhaustion
// terminates the whole request with 504 instead of cooling members or trying
// further candidates.
func TestOrderedAttemptRequestDeadlineReturns504(t *testing.T) {
	hang := make(chan struct{})
	defer close(hang)
	blocked := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-hang:
		case <-r.Context().Done():
		}
	})

	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "hang", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-hang"}, Handler: blocked},
			{Key: "spare", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-spare"}},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{
			{Provider: "hang", Model: "m-hang"},
			{Provider: "spare", Model: "m-spare"},
		}),
		Tune: func(rt *orderedRuntime) { rt.attemptTimeout = 2 * time.Second },
	})

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	recorder := env.doResponses(ctx, orderedResponsesBody("coding", false, map[string]any{"store": false}))
	if recorder.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d, want 504 (body=%s)", recorder.Code, recorder.Body.String())
	}
	if env.upstreams["spare"].Calls() != 0 {
		t.Fatalf("spare calls = %d, want 0 after the request deadline", env.upstreams["spare"].Calls())
	}
}

// TestOrderedAttemptDisablesNestedKeyRotation checks one member attempt uses
// exactly one credential: a multi-key provider must not rotate inside an ordered
// attempt (the coordinator owns the retry budget).
func TestOrderedAttemptDisablesNestedKeyRotation(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "multi", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-multi"},
				APIKey:  "k1,k2",
				Handler: failingResponsesHandler(http.StatusTooManyRequests, map[string]string{"Retry-After": "30"})},
			{Key: "single", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-single"}},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{
			{Provider: "multi", Model: "m-multi"},
			{Provider: "single", Model: "m-single"},
		}),
	})

	recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	if env.upstreams["multi"].Calls() != 1 {
		t.Fatalf("multi calls = %d, want 1 (no nested key rotation inside one attempt)",
			env.upstreams["multi"].Calls())
	}
	if env.upstreams["single"].Calls() != 1 {
		t.Fatalf("single calls = %d, want 1", env.upstreams["single"].Calls())
	}
}

// ============================================================================
// 4C seam
// ============================================================================

// fakeMemberExecutor is a stand-in for an extension member executor (the ACP
// executor is the real one): it proves the seam is callable — the extension
// protocol becomes eligible, receives the attempt scope and the public model —
// and that a Core-level extension result flows through the same staging/commit
// boundary and wire adapters an HTTP member uses.
type fakeMemberExecutor struct {
	protocol   string
	ineligible string

	mu    sync.Mutex
	calls int
	model string
}

func (f *fakeMemberExecutor) Supports(protocol string) bool { return protocol == f.protocol }

func (f *fakeMemberExecutor) Ineligible(inbound inboundWire, candidate provider.ProviderCandidate, req orderedMemberRequest) string {
	return f.ineligible
}

func (f *fakeMemberExecutor) ExecuteCoreMember(ctx context.Context, req orderedMemberRequest, member attemptMember) (*coreUpstreamOutcome, *attemptFailure) {
	f.mu.Lock()
	f.calls++
	f.model = req.Model
	f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, &attemptFailure{Kind: failureCanceled, Message: "canceled"}
	}
	return &coreUpstreamOutcome{
		ModelAlias: req.Model,
		Preferred:  member.Candidate,
		CoreResp: &format.CoreResponse{
			ID:     "resp_ext",
			Model:  req.Model,
			Status: "completed",
			Messages: []format.CoreMessage{{
				Role:    "assistant",
				Content: []format.CoreContentBlock{{Type: "text", Text: "ok"}},
			}},
		},
	}, nil
}

// TestOrderedAttemptExtensionSeam checks an extension protocol executor plugs into
// ordered plans: its member becomes eligible, receives the public model, its Core
// result is rendered on the Responses wire, and no HTTP upstream is contacted.
func TestOrderedAttemptExtensionSeam(t *testing.T) {
	const extensionProtocol = "acp-test"
	executor := &fakeMemberExecutor{protocol: extensionProtocol}

	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "acp", Protocol: extensionProtocol, Models: []string{"m-acp"}},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "acp", Model: "m-acp"}}),
	})
	env.srv.memberExecutors = []orderedMemberExecutor{executor}

	recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	executor.mu.Lock()
	calls, model := executor.calls, executor.model
	executor.mu.Unlock()
	if calls != 1 {
		t.Fatalf("extension executor calls = %d, want 1", calls)
	}
	if model != "coding" {
		t.Fatalf("executor saw model %q, want the public wrapper ID", model)
	}
	if env.upstreams["acp"].Calls() != 0 {
		t.Fatalf("extension member dispatched HTTP upstream calls = %d, want 0", env.upstreams["acp"].Calls())
	}
}
