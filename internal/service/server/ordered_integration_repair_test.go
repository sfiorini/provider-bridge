// Package server tests for managed ordered routing.
//
// This file closes the integration-audit findings on top of da6fe61:
//
//   - a pinned HTTP client must never come from the live, warmed caches: the
//     caches are tagged with the manager (immutable revision identity) a client
//     was built from;
//   - the health scope of an attempt names the API key the attempt actually
//     selected, not whichever key happens to be active at dispatch;
//   - the staged Responses writer tracks the terminal AFTER the commit, so a
//     committed stream carries exactly one terminal (never completed+failed,
//     never two failures) and a committed failure is accounted as failed;
//   - a quota cooldown stays a 429 (never a 503) and a runner outage cools the
//     runner scope so every profile it hosts skips together;
//   - durable health writes are versioned, so a late upsert cannot resurrect
//     cleared state and a late delete cannot remove a newer report.

package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"providerbridge/internal/acprunner"
	"providerbridge/internal/config"
	"providerbridge/internal/extension/plugin"
	"providerbridge/internal/protocol/chat"
	"providerbridge/internal/protocol/google"
	"providerbridge/internal/service/provider"
	"providerbridge/internal/service/runtime"
	"providerbridge/internal/service/store"
)

// ============================================================================
// Pinned clients vs the live warmed cache
// ============================================================================

// cacheProbeUpstream is a fake upstream that records the credentials and path it
// received, so a test can prove WHICH revision's transport served a request.
type cacheProbeUpstream struct {
	server *httptest.Server
	mu     sync.Mutex
	auths  []string
	keys   []string
	paths  []string
}

// newCacheProbeUpstream starts one probe upstream.
func newCacheProbeUpstream(t *testing.T) *cacheProbeUpstream {
	t.Helper()
	probe := &cacheProbeUpstream{}
	probe.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probe.mu.Lock()
		probe.auths = append(probe.auths, r.Header.Get("Authorization"))
		probe.keys = append(probe.keys, r.URL.Query().Get("key"))
		probe.paths = append(probe.paths, r.URL.Path)
		probe.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "chat/completions") {
			fmt.Fprint(w, `{"id":"c1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`)
			return
		}
		fmt.Fprint(w, `{"candidates":[]}`)
	}))
	t.Cleanup(probe.server.Close)
	return probe
}

// calls reports how many requests the probe upstream served.
func (p *cacheProbeUpstream) calls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.paths)
}

// lastAuth returns the last Authorization header the upstream saw.
func (p *cacheProbeUpstream) lastAuth() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.auths) == 0 {
		return ""
	}
	return p.auths[len(p.auths)-1]
}

// lastKey returns the last ?key= value the upstream saw.
func (p *cacheProbeUpstream) lastKey() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.keys) == 0 {
		return ""
	}
	return p.keys[len(p.keys)-1]
}

// revisionManager builds one provider manager for a single provider.
func revisionManager(t *testing.T, providerKey, baseURL, apiKey, protocol string) *provider.ProviderManager {
	t.Helper()
	pm, err := provider.NewProviderManager(map[string]provider.ProviderConfig{
		providerKey: {
			BaseURL:    baseURL,
			APIKey:     apiKey,
			Protocol:   protocol,
			ModelNames: []string{"m"},
			Models:     map[string]provider.ModelMeta{"m": {}},
		},
	}, nil)
	if err != nil {
		t.Fatalf("build provider manager: %v", err)
	}
	return pm
}

// revisionSnapshot builds the runtime snapshot for one manager.
func revisionSnapshot(providerKey, baseURL, protocol string, pm *provider.ProviderManager) *runtime.ConfigSnapshot {
	return &runtime.ConfigSnapshot{
		ProviderMgr: pm,
		Config: config.Config{ProviderDefs: map[string]config.ProviderDef{
			providerKey: {Protocol: protocol, BaseURL: baseURL, APIKey: "def-key"},
		}},
	}
}

// TestChatClientCacheIsTaggedWithItsManager reproduces the audited bug: the
// cache is warmed by the LIVE revision, and a request pinned to an OLDER
// snapshot must not be served that client.
func TestChatClientCacheIsTaggedWithItsManager(t *testing.T) {
	resolved := newCacheProbeUpstream(t)
	rotated := newCacheProbeUpstream(t)
	pmResolved := revisionManager(t, "c", resolved.server.URL, "resolved-key", config.ProtocolOpenAIChat)
	pmRotated := revisionManager(t, "c", rotated.server.URL, "rotated-key", config.ProtocolOpenAIChat)
	snapResolved := revisionSnapshot("c", resolved.server.URL, config.ProtocolOpenAIChat, pmResolved)
	snapRotated := revisionSnapshot("c", rotated.server.URL, config.ProtocolOpenAIChat, pmRotated)

	// The live revision is the rotated one.
	srv := &Server{
		providerMgr:   pmRotated,
		clientCache:   make(map[string]cachedChatClient),
		googleCache:   make(map[string]cachedGoogleClient),
		chatClients:   map[string]any{},
		googleClients: map[string]any{},
	}
	// Warm the cache exactly as a concurrent request served by the live
	// revision does.
	live, ok := srv.chatClientFromSnapshot(snapRotated, "c").(*chat.Client)
	if !ok {
		t.Fatal("the live snapshot produced no chat client")
	}
	req := &chat.ChatRequest{Model: "m", Messages: []chat.ChatMessage{{Role: "user", Content: "hi"}}}
	if _, err := live.CreateChat(context.Background(), req); err != nil {
		t.Fatalf("live client CreateChat: %v", err)
	}
	if got := rotated.lastAuth(); got != "Bearer rotated-key" {
		t.Fatalf("live client sent %q, want the live credential", got)
	}

	// The pinned request was resolved against the OLDER revision. The warmed
	// live cache entry must be invisible to it.
	pinned, ok := srv.chatClientFromSnapshot(snapResolved, "c").(*chat.Client)
	if !ok {
		t.Fatal("the pinned snapshot produced no chat client")
	}
	if _, err := pinned.CreateChat(context.Background(), req); err != nil {
		t.Fatalf("pinned client CreateChat: %v", err)
	}
	if got := resolved.lastAuth(); got != "Bearer resolved-key" {
		t.Fatalf("pinned client sent %q, want the resolved credential (live warmed cache leaked into a pinned read)", got)
	}
	if rotated.calls() != 1 {
		t.Fatalf("live upstream calls = %d, want 1 (the pinned request must not use the live transport)", rotated.calls())
	}
}

// TestGoogleClientCacheIsTaggedWithItsManager is the google-genai half: the
// ?key= query param of a pinned client comes from the pinned revision.
func TestGoogleClientCacheIsTaggedWithItsManager(t *testing.T) {
	resolved := newCacheProbeUpstream(t)
	rotated := newCacheProbeUpstream(t)
	pmResolved := revisionManager(t, "g", resolved.server.URL, "resolved-key", config.ProtocolGoogleGenAI)
	pmRotated := revisionManager(t, "g", rotated.server.URL, "rotated-key", config.ProtocolGoogleGenAI)
	snapResolved := revisionSnapshot("g", resolved.server.URL, config.ProtocolGoogleGenAI, pmResolved)
	snapRotated := revisionSnapshot("g", rotated.server.URL, config.ProtocolGoogleGenAI, pmRotated)

	srv := &Server{
		providerMgr:   pmRotated,
		clientCache:   make(map[string]cachedChatClient),
		googleCache:   make(map[string]cachedGoogleClient),
		chatClients:   map[string]any{},
		googleClients: map[string]any{},
	}
	live, ok := srv.googleClientFromSnapshot(snapRotated, "g").(*google.Client)
	if !ok {
		t.Fatal("the live snapshot produced no google client")
	}
	if _, err := live.GenerateContent(context.Background(), "m", &google.GenerateContentRequest{}); err != nil {
		t.Fatalf("live google client: %v", err)
	}
	if got := rotated.lastKey(); got != "rotated-key" {
		t.Fatalf("live google client sent ?key=%q, want the live credential", got)
	}

	pinned, ok := srv.googleClientFromSnapshot(snapResolved, "g").(*google.Client)
	if !ok {
		t.Fatal("the pinned snapshot produced no google client")
	}
	if _, err := pinned.GenerateContent(context.Background(), "m", &google.GenerateContentRequest{}); err != nil {
		t.Fatalf("pinned google client: %v", err)
	}
	if got := resolved.lastKey(); got != "resolved-key" {
		t.Fatalf("pinned google client sent ?key=%q, want the resolved credential", got)
	}
}

// TestOrderedChatPinnedRequestIgnoresWarmedLiveCache proves the same invariant on
// the request path: a reload lands, a concurrent live request (served by the NEW
// revision) warms the client cache, and the pinned attempt still uses the
// resolved transport.
func TestOrderedChatPinnedRequestIgnoresWarmedLiveCache(t *testing.T) {
	spec := orderedProviderSpec{Key: "c", Protocol: config.ProtocolOpenAIChat, Models: []string{"m-chat"}, APIKey: "resolved-key"}
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{spec},
		Routes:    orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "c", Model: "m-chat"}}),
	})
	rt := env.attachSnapshotRuntime()
	_, rotatedSnap := rotatedUpstream(t, spec, 99, "coding")

	warmed := false
	env.srv.planObserver = func() {
		if warmed {
			return
		}
		warmed = true
		env.srv.planObserver = nil
		// The reload lands, then a CONCURRENT request served by the new revision
		// warms the live client cache before the pinned attempt executes.
		rt.Publish(rotatedSnap)
		nested := env.doChat(context.Background(),
			`{"model":"coding","messages":[{"role":"user","content":"warm"}]}`)
		if nested.Code != http.StatusOK {
			t.Fatalf("warming request status = %d, want 200 (body=%s)", nested.Code, nested.Body.String())
		}
	}
	t.Cleanup(func() { env.srv.planObserver = nil })

	recorder := env.doChat(context.Background(),
		`{"model":"coding","messages":[{"role":"user","content":"hi"}]}`)
	if !warmed {
		t.Fatal("the reload and the live cache warm never happened")
	}
	if recorder.Code != http.StatusOK {
		t.Fatalf("pinned request status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	if got := env.upstreams["c"].LastAuthorization(); got != "Bearer resolved-key" {
		t.Fatalf("pinned request sent %q, want the resolved credential", got)
	}
}

// ============================================================================
// Health scope names the key the attempt actually used
// ============================================================================

// TestOrderedHealthScopeNamesPinnedKeyIndex proves an attempt pins the rotation
// index its health generation was derived from: a concurrent rotation between
// planning and dispatch cannot make the request sign with one key while its
// cooldown names another.
func TestOrderedHealthScopeNamesPinnedKeyIndex(t *testing.T) {
	spec := orderedProviderSpec{Key: "k", Protocol: config.ProtocolOpenAIChat, Models: []string{"m-chat"}, APIKey: "k1,k2"}
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{spec},
		Routes:    orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "k", Model: "m-chat"}}),
	})
	rt := env.attachSnapshotRuntime()

	if got := env.pm.ActiveKeyIndex("k"); got != 0 {
		t.Fatalf("active key index = %d, want 0 before the plan", got)
	}
	route, err := rt.Current().ProviderMgr.ResolveModel("coding")
	if err != nil {
		t.Fatalf("resolve coding: %v", err)
	}
	plan := env.srv.planOrderedAttempt(rt.Current(), inboundChat, "coding", route, attemptOptions{})
	if len(plan.Members) != 1 {
		t.Fatalf("planned members = %d, want 1", len(plan.Members))
	}
	member := plan.Members[0]
	if member.Runtime.KeyIndex == nil || *member.Runtime.KeyIndex != 0 {
		t.Fatalf("planned key index = %v, want the pinned active index 0", member.Runtime.KeyIndex)
	}
	pinnedGeneration := credentialGenerationAt(env.pm, "k", 0)
	if member.Runtime.Generation != pinnedGeneration {
		t.Fatalf("planned generation = %q, want the index-0 generation %q", member.Runtime.Generation, pinnedGeneration)
	}

	// A concurrent request advances the provider's active key AFTER planning.
	if !env.pm.AdvanceKeyIndex("k", 0, 1) {
		t.Fatal("AdvanceKeyIndex(0 -> 1) = false, want true")
	}
	rotatedGeneration := credentialGenerationAt(env.pm, "k", 1)
	if rotatedGeneration == pinnedGeneration {
		t.Fatal("the rotated key produced the same generation; the assertion below would be vacuous")
	}

	env.srv.coordinate(context.Background(), plan, func(attemptCtx context.Context, attemptMemberItem attemptMember, owner string) (bool, *attemptFailure) {
		raw := env.srv.activeChatClientFor(attemptCtx, "k")
		client, ok := raw.(*chat.Client)
		if !ok {
			return false, &attemptFailure{Kind: failureInternal, Message: "no pinned chat client"}
		}
		if _, err := client.CreateChat(attemptCtx, &chat.ChatRequest{
			Model: "m-chat", Messages: []chat.ChatMessage{{Role: "user", Content: "hi"}},
		}); err != nil {
			return false, &attemptFailure{Kind: failureTransient, Message: err.Error()}
		}
		return false, &attemptFailure{Kind: failureTransient, Message: "synthetic failure for the health assertion"}
	})

	if got := env.upstreams["k"].LastAuthorization(); got != "Bearer k1" {
		t.Fatalf("the attempt signed with %q, want the pinned key k1 (the generation would name a key never used)", got)
	}
	entries := env.healthEntriesWithPrefix("offer:k/m-chat@")
	if len(entries) != 1 {
		t.Fatalf("offer health entries = %d, want exactly the pinned generation (%+v)", len(entries), entries)
	}
	if entries[0].Reason != "offer:k/m-chat@"+pinnedGeneration {
		t.Fatalf("the failure cooled %q, want the pinned generation %q", entries[0].Reason, pinnedGeneration)
	}
	if entry := env.healthEntry("offer:k/m-chat@" + rotatedGeneration); entry != nil {
		t.Fatalf("the failure cooled the rotated key's generation: %+v", entry)
	}
}

// ============================================================================
// Staged Responses writer: exactly one terminal, after the commit
// ============================================================================

// stagedFrame renders one Responses SSE frame.
func stagedFrame(eventType, payload string) string {
	return "event: " + eventType + "\ndata: " + payload + "\n\n"
}

// stagedTerminalFrames are the payloads the writer classifies.
const (
	stagedDeltaPayload     = `{"type":"response.output_text.delta","delta":"hello"}`
	stagedCompletedPayload = `{"type":"response.completed","response":{"id":"resp_1","status":"completed","model":"offer-model"}}`
	stagedFailedPayload    = `{"type":"response.failed","response":{"id":"resp_1","status":"failed","model":"offer-model","error":{"message":"upstream exploded"}}}`
)

// countOccurrences counts non-overlapping occurrences of needle.
func countOccurrences(haystack, needle string) int {
	return strings.Count(haystack, needle)
}

// TestStagedWriterTracksTerminalInTheCommittingWrite proves a terminal that
// arrives in the SAME write as the first content is not lost: the attempt used
// to commit on the delta, never see the terminal, and report a truncated stream.
func TestStagedWriterTracksTerminalInTheCommittingWrite(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	payload := stagedFrame("response.output_text.delta", stagedDeltaPayload) +
		stagedFrame("response.completed", stagedCompletedPayload)
	if _, err := writer.Write([]byte(payload)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	outcome := writer.Finish()
	if !outcome.Committed || outcome.Failure != nil {
		t.Fatalf("outcome = %+v, want a committed success", outcome)
	}
	body := recorder.Body.String()
	if !strings.Contains(body, "response.completed") {
		t.Fatalf("the client never received the terminal (body=%s)", body)
	}
	if strings.Contains(body, "response.failed") {
		t.Fatalf("a successful stream appended response.failed (body=%s)", body)
	}
}

// TestStagedWriterSeesTerminalAfterCommit proves a terminal in a LATER write is
// tracked: the attempt commits at its first content and must still classify the
// stream as a success.
func TestStagedWriterSeesTerminalAfterCommit(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	if _, err := writer.Write([]byte(stagedFrame("response.output_text.delta", stagedDeltaPayload))); err != nil {
		t.Fatalf("Write delta: %v", err)
	}
	if !writer.Committed() {
		t.Fatal("the first content delta did not commit the attempt")
	}
	if _, err := writer.Write([]byte(stagedFrame("response.completed", stagedCompletedPayload))); err != nil {
		t.Fatalf("Write terminal: %v", err)
	}
	outcome := writer.Finish()
	if !outcome.Committed || outcome.Failure != nil || outcome.Rendered {
		t.Fatalf("outcome = %+v, want a committed success with no failure terminal", outcome)
	}
	if body := recorder.Body.String(); strings.Contains(body, "response.failed") {
		t.Fatalf("a successful stream appended response.failed (body=%s)", body)
	}
}

// TestStagedWriterDropsTerminalsAfterTheFirst proves completed+failed can never
// reach the client: once a success terminal is forwarded, later terminal or
// failure frames are dropped.
func TestStagedWriterDropsTerminalsAfterTheFirst(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	for _, frame := range []string{
		stagedFrame("response.output_text.delta", stagedDeltaPayload),
		stagedFrame("response.completed", stagedCompletedPayload),
		stagedFrame("response.failed", stagedFailedPayload),
		stagedFrame("response.completed", stagedCompletedPayload),
	} {
		if _, err := writer.Write([]byte(frame)); err != nil {
			t.Fatalf("Write: %v", err)
		}
	}
	outcome := writer.Finish()
	if !outcome.Committed || outcome.Failure != nil {
		t.Fatalf("outcome = %+v, want a committed success", outcome)
	}
	body := recorder.Body.String()
	if got := countOccurrences(body, "event: response.completed"); got != 1 {
		t.Fatalf("client received %d completed terminals, want exactly 1 (body=%s)", got, body)
	}
	if strings.Contains(body, "response.failed") {
		t.Fatalf("client received a failure terminal after a completed one (body=%s)", body)
	}
}

// TestStagedWriterCommittedTruncationEmitsOneFailure proves a stream that commits
// and then ends without a terminal is closed with exactly ONE native failure
// terminal, model-rewritten like the rest of the stream.
func TestStagedWriterCommittedTruncationEmitsOneFailure(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, rewriteResponsesModelFrames("coding"), 0, 0, nil)
	if _, err := writer.Write([]byte(stagedFrame("response.output_text.delta", stagedDeltaPayload))); err != nil {
		t.Fatalf("Write: %v", err)
	}
	outcome := writer.Finish()
	if !outcome.Committed || !outcome.Rendered || outcome.Failure == nil {
		t.Fatalf("outcome = %+v, want a committed, rendered failure", outcome)
	}
	body := recorder.Body.String()
	if got := countOccurrences(body, "event: response.failed"); got != 1 {
		t.Fatalf("client received %d failure terminals, want exactly 1 (body=%s)", got, body)
	}
	if !strings.Contains(body, `"model":"coding"`) {
		t.Fatalf("the failure terminal was not rewritten to the public model (body=%s)", body)
	}
}

// TestStagedWriterForwardedFailureIsNotDuplicated proves an upstream failure
// frame that reached the client is reported as committed failure, without the
// writer appending a second terminal.
func TestStagedWriterForwardedFailureIsNotDuplicated(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	if _, err := writer.Write([]byte(stagedFrame("response.output_text.delta", stagedDeltaPayload))); err != nil {
		t.Fatalf("Write delta: %v", err)
	}
	if _, err := writer.Write([]byte(stagedFrame("response.failed", stagedFailedPayload))); err != nil {
		t.Fatalf("Write failure: %v", err)
	}
	outcome := writer.Finish()
	if !outcome.Committed || !outcome.Rendered || outcome.Failure == nil {
		t.Fatalf("outcome = %+v, want a committed, rendered failure", outcome)
	}
	if got := countOccurrences(recorder.Body.String(), "event: response.failed"); got != 1 {
		t.Fatalf("client received %d failure terminals, want exactly 1 (body=%s)", got, recorder.Body.String())
	}
}

// TestStagedWriterPreCommitFailureStillFallsBack proves the fallback window is
// untouched: a failure before any content aborts without writing.
func TestStagedWriterPreCommitFailureStillFallsBack(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	if _, err := writer.Write([]byte(stagedFrame("response.created", `{"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}`))); err != nil {
		t.Fatalf("Write lifecycle: %v", err)
	}
	_, err := writer.Write([]byte(stagedFrame("response.failed", stagedFailedPayload)))
	if err == nil {
		t.Fatal("a pre-content failure frame did not abort the attempt")
	}
	outcome := writer.Finish()
	if outcome.Committed {
		t.Fatalf("outcome = %+v, want a non-committed attempt so a sibling may serve", outcome)
	}
	if outcome.Failure == nil || outcome.Failure.Kind != failureTransient {
		t.Fatalf("failure = %+v, want a transient failure", outcome.Failure)
	}
	if recorder.Body.Len() != 0 {
		t.Fatalf("body = %q, want nothing written before the commit", recorder.Body.String())
	}
	if recorder.Header().Get("Content-Type") == "text/event-stream" {
		t.Fatal("headers were written before the commit")
	}
}

// failingResponseWriter is a destination whose writes always fail.
type failingResponseWriter struct {
	header http.Header
	wrote  int
}

func (f *failingResponseWriter) Header() http.Header { return f.header }
func (f *failingResponseWriter) WriteHeader(int)     { f.wrote++ }
func (f *failingResponseWriter) Write([]byte) (int, error) {
	f.wrote++
	return 0, fmt.Errorf("connection reset by peer")
}

// TestStagedWriterClientWriteFailureIsGone proves a downstream write failure is
// classified as ClientGone: no second terminal is attempted and health must not
// be penalized.
func TestStagedWriterClientWriteFailureIsGone(t *testing.T) {
	dst := &failingResponseWriter{header: make(http.Header)}
	writer := newStagedAttemptWriter(dst, stageResponsesSSE, nil, 0, 0, nil)
	if _, err := writer.Write([]byte(stagedFrame("response.output_text.delta", stagedDeltaPayload))); err == nil {
		t.Fatal("a rejected client write did not surface an error")
	}
	outcome := writer.Finish()
	if !outcome.Committed || !outcome.ClientGone {
		t.Fatalf("outcome = %+v, want a committed client-gone result", outcome)
	}
	if outcome.Failure == nil || !outcome.Failure.ClientGone {
		t.Fatalf("failure = %+v, want it classified as client-gone", outcome.Failure)
	}
}

// ============================================================================
// Quota cooldown stays 429
// ============================================================================

// TestOrderedQuotaCooldownStays429 proves an all-quota-blocked wrapper answers 429
// with the Retry-After of the cooling credential — a durable quota block is also
// "quarantined", and classifying it by that flag instead of the quota scope used
// to turn the aggregate into a 503.
func TestOrderedQuotaCooldownStays429(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{{Key: "only", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-only"},
			Handler: failingResponsesHandler(http.StatusTooManyRequests, map[string]string{"Retry-After": "30"})}},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "only", Model: "m-only"}}),
	})

	first := env.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{"store": false}))
	if first.Code != http.StatusTooManyRequests {
		t.Fatalf("first status = %d, want 429 (body=%s)", first.Code, first.Body.String())
	}
	if got := first.Header().Get("Retry-After"); got == "" {
		t.Fatal("the 429 carried no Retry-After")
	}

	// The member is now cooling. The next request never reaches it and must still
	// be a 429 with the earliest usable Retry-After, never a 503.
	second := env.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{"store": false}))
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("second status = %d, want 429 for an exclusively quota-cooled wrapper (body=%s)",
			second.Code, second.Body.String())
	}
	if got := second.Header().Get("Retry-After"); got == "" {
		t.Fatalf("the aggregated 429 carried no Retry-After (headers=%v)", second.Header())
	}
	if calls := env.upstreams["only"].Calls(); calls != 1 {
		t.Fatalf("upstream calls = %d, want 1 (a cooling member must be skipped)", calls)
	}
}

// ============================================================================
// Runner-wide outage scope
// ============================================================================

// TestOrderedRunnerOutageCoolsEveryProfile proves a runner failure cools the
// RUNNER scope: a second profile hosted by the same runner is skipped without
// dialing the dead runner again.
func TestOrderedRunnerOutageCoolsEveryProfile(t *testing.T) {
	specA := acpProviderSpec("acp-a")
	specB := acpProviderSpec("acp-b")
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{specA, specB},
		Routes: map[string]provider.ModelRoute{
			"qualA": {Members: []config.RouteMember{{Provider: "acp-a", Model: "glm-5"}}},
			"qualB": {Members: []config.RouteMember{{Provider: "acp-b", Model: "glm-5"}}},
		},
	})
	var dials atomic.Int64
	env.srv.acpTurnDial = func(context.Context, config.ACPProviderConfig) (acpTurnClient, error) {
		dials.Add(1)
		return nil, &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "runner container down"}
	}

	first := env.doResponses(context.Background(), orderedResponsesBody("qualA", false, map[string]any{"store": false}))
	if first.Code != http.StatusServiceUnavailable {
		t.Fatalf("first status = %d, want 503 (body=%s)", first.Code, first.Body.String())
	}
	if dials.Load() != 1 {
		t.Fatalf("runner dials = %d, want 1", dials.Load())
	}
	if entry := env.healthEntry("runner:runner-1"); entry == nil {
		t.Fatal("a runner-unavailable failure did not cool the runner scope")
	}

	// The other profile on the same runner must be skipped BEFORE it dials.
	second := env.doResponses(context.Background(), orderedResponsesBody("qualB", false, map[string]any{"store": false}))
	if second.Code != http.StatusServiceUnavailable {
		t.Fatalf("second status = %d, want 503 (body=%s)", second.Code, second.Body.String())
	}
	if dials.Load() != 1 {
		t.Fatalf("runner dials = %d after the second profile, want 1: the runner outage must skip every profile it hosts", dials.Load())
	}
}

// ============================================================================
// Durable health writes are versioned
// ============================================================================

// TestOrderedHealthLateDurableWriteCannotResurrect proves a durable write
// captured before a success cleared the scope is discarded instead of
// resurrecting a cooldown the in-memory registry already dropped.
func TestOrderedHealthLateDurableWriteCannotResurrect(t *testing.T) {
	durable := newOrderedDurableStore()
	health := newOrderedHealth(durable)
	scope := healthScope{Kind: scopeQuota, Key: "quota:p:g", Generation: "g"}

	// Version 1: the 429 that cools the scope.
	if cool := health.reportQuota(scope, 0, "upstream 429"); cool <= 0 {
		t.Fatalf("quota cooldown = %s, want a positive cooldown", cool)
	}
	if !waitFor(t, time.Second, func() bool {
		durable.mu.Lock()
		defer durable.mu.Unlock()
		_, ok := durable.rows[scope.Key]
		return ok
	}) {
		t.Fatal("the quota report never reached the durable store")
	}

	// Version 2: a success clears it.
	health.reportSuccess(scope, "owner-1")
	if !waitFor(t, time.Second, func() bool {
		durable.mu.Lock()
		defer durable.mu.Unlock()
		_, ok := durable.rows[scope.Key]
		return !ok
	}) {
		t.Fatal("the success never deleted the durable row")
	}

	// A LATE upsert captured at version 1 (before the success) must be dropped.
	health.persist(scope, healthEntry{
		FailureCount: 1,
		Quarantined:  true,
		Generation:   "g",
		Reason:       "stale 429",
		CoolUntil:    time.Now().Add(time.Minute),
	}, 1)
	time.Sleep(50 * time.Millisecond)
	durable.mu.Lock()
	row, resurrected := durable.rows[scope.Key]
	durable.mu.Unlock()
	if resurrected {
		t.Fatalf("a stale durable write resurrected a cleared scope: %+v", row)
	}

	// A NEW report after the success is current and must persist.
	health.reportQuota(scope, 0, "second 429")
	if !waitFor(t, time.Second, func() bool {
		durable.mu.Lock()
		defer durable.mu.Unlock()
		row, ok := durable.rows[scope.Key]
		return ok && row.Reason == "second 429"
	}) {
		t.Fatal("a newer report was dropped by the version guard")
	}
}

// TestOrderedHealthLateDeleteCannotRemoveNewerReport proves the other direction:
// a delete captured before a newer report cannot remove that report's row.
func TestOrderedHealthLateDeleteCannotRemoveNewerReport(t *testing.T) {
	durable := newOrderedDurableStore()
	health := newOrderedHealth(durable)
	scope := healthScope{Kind: scopeQuota, Key: "quota:p:g", Generation: "g"}

	health.reportQuota(scope, 0, "first 429")
	if !waitFor(t, time.Second, func() bool {
		durable.mu.Lock()
		defer durable.mu.Unlock()
		_, ok := durable.rows[scope.Key]
		return ok
	}) {
		t.Fatal("the quota report never reached the durable store")
	}
	// A newer report (version 2) is written, then a delete captured at version 1
	// arrives late.
	health.reportQuota(scope, 0, "second 429")
	if !waitFor(t, time.Second, func() bool {
		durable.mu.Lock()
		defer durable.mu.Unlock()
		row, ok := durable.rows[scope.Key]
		return ok && row.Reason == "second 429"
	}) {
		t.Fatal("the newer report was not persisted")
	}
	health.persistDelete(scope.Key, 1)
	time.Sleep(50 * time.Millisecond)
	durable.mu.Lock()
	row, present := durable.rows[scope.Key]
	durable.mu.Unlock()
	if !present || row.Reason != "second 429" {
		t.Fatalf("a stale delete removed the newer report (row=%+v present=%v)", row, present)
	}
}

// ensure the store interface assertion stays honest for the harness store.
var _ store.OperationalStateStore = (*orderedDurableStore)(nil)

// ============================================================================
// Committed failure is a failed request
// ============================================================================

// countingCompletion records every completion the request produced, so a test can
// prove exactly ONE is emitted for a committed failure.
type countingCompletion struct {
	plugin.BasePlugin
	mu      sync.Mutex
	results []completionResult
}

// completionResult is the subset of the plugin result the assertions read.
type completionResult struct {
	status string
	errMsg string
}

// Name implements plugin.Plugin.
func (c *countingCompletion) Name() string { return "ordered_repair_completion" }

// EnabledForModel implements plugin.Plugin.
func (c *countingCompletion) EnabledForModel(string) bool { return true }

// OnRequestCompleted implements plugin.RequestCompletionHook.
func (c *countingCompletion) OnRequestCompleted(_ *plugin.RequestContext, result plugin.RequestResult) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.results = append(c.results, completionResult{status: result.Status, errMsg: result.ErrorMessage})
}

// TestOrderedRawResponsesCommittedTruncationIsAFailedRequest proves a raw
// Responses stream that commits and then dies without a terminal is:
//   - closed with exactly ONE native failure terminal (never a silent success),
//   - recorded as an ERROR completion, not the success the passthrough captured
//     before the truncation was detected, and
//   - cooled on the offer scope, because no success may clear it.
func TestOrderedRawResponsesCommittedTruncationIsAFailedRequest(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{{Key: "raw", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-raw"},
			Handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprint(w, strings.Join([]string{
					"event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_1\",\"status\":\"in_progress\",\"model\":\"m-raw\"}}\n\n",
					"event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n",
				}, ""))
				if flusher, ok := w.(http.Flusher); ok {
					flusher.Flush()
				}
			}}},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "raw", Model: "m-raw"}}),
	})
	completions := &countingCompletion{}
	registry := plugin.NewRegistry(nil)
	registry.Register(completions)
	env.srv.pluginRegistry = registry

	recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", true, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want the committed 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	if got := countOccurrences(body, "event: response.failed"); got != 1 {
		t.Fatalf("client received %d failure terminals, want exactly 1 (body=%s)", got, body)
	}
	if strings.Contains(body, "event: response.completed") {
		t.Fatalf("a truncated stream claimed completion (body=%s)", body)
	}

	completions.mu.Lock()
	results := append([]completionResult(nil), completions.results...)
	completions.mu.Unlock()
	if len(results) != 1 {
		t.Fatalf("completions = %d, want exactly 1 per request (%+v)", len(results), results)
	}
	if results[0].status != "error" {
		t.Fatalf("committed failure recorded status %q, want error", results[0].status)
	}
	if results[0].errMsg == "" {
		t.Fatal("committed failure recorded no error message")
	}

	entries := env.healthEntriesWithPrefix("offer:raw/m-raw@")
	if len(entries) != 1 || entries[0].FailureCount == 0 {
		t.Fatalf("the offer scope did not cool after a committed upstream failure: %+v", entries)
	}
}

// TestOrderedRawResponsesCommittedSuccessHasOneTerminal proves the other half of
// the terminal gate: a stream that reaches its success terminal after the commit
// is reported as a success (one terminal, one success completion) — the commit
// no longer makes the writer "forget" the terminal and append a failure.
func TestOrderedRawResponsesCommittedSuccessHasOneTerminal(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{{Key: "raw", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-raw"}}},
		Routes:    orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "raw", Model: "m-raw"}}),
	})
	completions := &countingCompletion{}
	registry := plugin.NewRegistry(nil)
	registry.Register(completions)
	env.srv.pluginRegistry = registry

	recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", true, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	if got := countOccurrences(body, "event: response.completed"); got != 1 {
		t.Fatalf("client received %d success terminals, want exactly 1 (body=%s)", got, body)
	}
	if strings.Contains(body, "response.failed") {
		t.Fatalf("a successful stream carried a failure terminal: %s", body)
	}
	completions.mu.Lock()
	results := append([]completionResult(nil), completions.results...)
	completions.mu.Unlock()
	if len(results) != 1 || results[0].status != "success" {
		t.Fatalf("completions = %+v, want exactly one success", results)
	}
	if entries := env.healthEntriesWithPrefix("offer:raw/m-raw@"); len(entries) != 0 {
		t.Fatalf("a successful attempt left health state behind: %+v", entries)
	}
}
