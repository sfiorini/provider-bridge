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

// ============================================================================
// Staged Responses writer: first valid terminal, CRLF, partial tail, payload
// ============================================================================

// TestStagedWriterSettlesCombinedFailureThenCompleted proves the FIRST deciding
// terminal wins inside one write: a failure frame followed by a success terminal
// in the same buffer is an upstream failure, not a success, so the attempt must
// not commit and a sibling may still serve.
func TestStagedWriterSettlesCombinedFailureThenCompleted(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	payload := stagedFrame("response.created", `{"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}`) +
		stagedFrame("response.failed", stagedFailedPayload) +
		stagedFrame("response.completed", stagedCompletedPayload)
	if _, err := writer.Write([]byte(payload)); err == nil {
		t.Fatal("a combined failure+completed buffer committed the attempt")
	}
	outcome := writer.Finish()
	if outcome.Committed {
		t.Fatalf("outcome = %+v, want the attempt to stay uncommitted", outcome)
	}
	if outcome.Failure == nil || outcome.Failure.Kind != failureTransient {
		t.Fatalf("failure = %+v, want a transient failure", outcome.Failure)
	}
	if recorder.Body.Len() != 0 {
		t.Fatalf("body = %q, want nothing written before the commit", recorder.Body.String())
	}
}

// TestStagedWriterSettlesCombinedCompletedThenFailed proves the other order: the
// first deciding terminal (completed) settles the stream and the later failure
// can never reach the client.
func TestStagedWriterSettlesCombinedCompletedThenFailed(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	payload := stagedFrame("response.created", `{"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}`) +
		stagedFrame("response.completed", stagedCompletedPayload) +
		stagedFrame("response.failed", stagedFailedPayload)
	if _, err := writer.Write([]byte(payload)); err != nil {
		t.Fatalf("Write: %v", err)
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
		t.Fatalf("the failure after the settled terminal reached the client (body=%s)", body)
	}
}

// TestStagedWriterAcceptsCRLFFrames proves SSE frames delimited with CRLF are
// recognised: without it every frame accumulated as one unterminated tail, the
// attempt never committed, and a perfectly good stream failed the request.
func TestStagedWriterAcceptsCRLFFrames(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	frame := func(eventType, payload string) string {
		return "event: " + eventType + "\r\ndata: " + payload + "\r\n\r\n"
	}
	if _, err := writer.Write([]byte(frame("response.output_text.delta", stagedDeltaPayload))); err != nil {
		t.Fatalf("Write delta: %v", err)
	}
	if !writer.Committed() {
		t.Fatal("a CRLF-framed content delta did not commit the attempt")
	}
	if _, err := writer.Write([]byte(frame("response.completed", stagedCompletedPayload))); err != nil {
		t.Fatalf("Write terminal: %v", err)
	}
	outcome := writer.Finish()
	if !outcome.Committed || outcome.Failure != nil {
		t.Fatalf("outcome = %+v, want a committed success", outcome)
	}
	body := recorder.Body.String()
	if !strings.Contains(body, "response.completed") {
		t.Fatalf("the CRLF terminal never reached the client (body=%q)", body)
	}
	if strings.Contains(body, "response.failed") {
		t.Fatalf("a CRLF success stream appended a failure terminal (body=%q)", body)
	}
}

// TestStagedWriterGatesPartialTerminalTail proves a terminal that arrives without
// its trailing blank line (the stream ended at EOF) is still the terminal: it is
// forwarded once and no second (failure) terminal is appended.
func TestStagedWriterGatesPartialTerminalTail(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	if _, err := writer.Write([]byte(stagedFrame("response.output_text.delta", stagedDeltaPayload))); err != nil {
		t.Fatalf("Write delta: %v", err)
	}
	// No trailing blank line: the frame is complete JSON but the stream ended.
	if _, err := writer.Write([]byte("event: response.completed\ndata: " + stagedCompletedPayload)); err != nil {
		t.Fatalf("Write partial terminal: %v", err)
	}
	outcome := writer.Finish()
	if !outcome.Committed || outcome.Rendered || outcome.Failure != nil {
		t.Fatalf("outcome = %+v, want a committed success with no failure terminal", outcome)
	}
	body := recorder.Body.String()
	if got := countOccurrences(body, "event: response.completed"); got != 1 {
		t.Fatalf("client received %d completed terminals, want exactly 1 (body=%s)", got, body)
	}
	if strings.Contains(body, "response.failed") {
		t.Fatalf("a terminal tail was followed by a failure terminal (body=%s)", body)
	}
}

// TestStagedWriterRejectsInvalidTerminalPayload proves a terminal frame without
// the Response object the schema requires is NOT a success terminal: before the
// commit it aborts so a sibling can serve, and nothing false is written.
func TestStagedWriterRejectsInvalidTerminalPayload(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	_, err := writer.Write([]byte(stagedFrame("response.completed", `{"type":"response.completed"}`)))
	if err == nil {
		t.Fatal("an invalid completed terminal was accepted as a success")
	}
	outcome := writer.Finish()
	if outcome.Committed {
		t.Fatalf("outcome = %+v, want an uncommitted attempt", outcome)
	}
	if outcome.Failure == nil || outcome.Failure.Kind != failureTransient {
		t.Fatalf("failure = %+v, want a transient failure", outcome.Failure)
	}
	if recorder.Body.Len() != 0 {
		t.Fatalf("body = %q, want nothing written", recorder.Body.String())
	}
}

// TestStagedWriterRejectsInvalidTerminalAfterCommit proves the same rule after
// the commit: the invalid terminal is not forwarded as a success, and the stream
// is closed with exactly one native failure terminal.
func TestStagedWriterRejectsInvalidTerminalAfterCommit(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	if _, err := writer.Write([]byte(stagedFrame("response.output_text.delta", stagedDeltaPayload))); err != nil {
		t.Fatalf("Write delta: %v", err)
	}
	if _, err := writer.Write([]byte(stagedFrame("response.completed", `{"type":"response.completed"}`))); err != nil {
		t.Fatalf("Write invalid terminal: %v", err)
	}
	outcome := writer.Finish()
	if !outcome.Committed || !outcome.Rendered || outcome.Failure == nil {
		t.Fatalf("outcome = %+v, want a committed, rendered failure", outcome)
	}
	body := recorder.Body.String()
	if got := countOccurrences(body, "event: response.failed"); got != 1 {
		t.Fatalf("client received %d failure terminals, want exactly 1 (body=%s)", got, body)
	}
	if strings.Contains(body, "event: response.completed") {
		t.Fatalf("an invalid completed terminal reached the client (body=%s)", body)
	}
}

// TestStagedWriterDropsStaleContentLength proves a rewritten stream cannot carry
// the upstream's Content-Length: the writer may drop duplicate terminals or append
// a failure terminal, so the declared length would truncate or hang the client.
func TestStagedWriterDropsStaleContentLength(t *testing.T) {
	for _, tc := range []struct {
		name      string
		protocol  stageProtocol
		transform func([]byte) []byte
		payload   string
	}{
		{name: "rewritten SSE stream", protocol: stageResponsesSSE, transform: rewriteResponsesModelFrames("coding"),
			payload: stagedFrame("response.output_text.delta", stagedDeltaPayload) + stagedFrame("response.completed", stagedCompletedPayload)},
		{name: "rewritten JSON body", protocol: stageJSONBody, transform: rewriteResponsesModelFrames("coding"),
			payload: responsesNonStreamBody("offer-model", "OK")},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			writer := newStagedAttemptWriter(recorder, tc.protocol, tc.transform, 0, 0, nil)
			writer.Header().Set("Content-Type", "text/event-stream")
			writer.Header().Set("Content-Length", "999999")
			if _, err := writer.Write([]byte(tc.payload)); err != nil {
				t.Fatalf("Write: %v", err)
			}
			if outcome := writer.Finish(); !outcome.Committed {
				t.Fatalf("outcome = %+v, want a committed attempt", outcome)
			}
			if got := recorder.Header().Get("Content-Length"); got != "" {
				t.Fatalf("the rewritten response kept the stale Content-Length %q", got)
			}
		})
	}
}

// TestStagedWriterRejectsATerminalForAnotherResponse proves terminal identity is
// validated against the snapshot the stream OPENED: a completed event naming a
// different response is not this request's success terminal.
func TestStagedWriterRejectsATerminalForAnotherResponse(t *testing.T) {
	recorder := httptest.NewRecorder()
	writer := newStagedAttemptWriter(recorder, stageResponsesSSE, nil, 0, 0, nil)
	opened := stagedFrame("response.created", `{"type":"response.created","response":{"id":"resp_1","status":"in_progress"}}`) +
		stagedFrame("response.output_text.delta", stagedDeltaPayload)
	if _, err := writer.Write([]byte(opened)); err != nil {
		t.Fatalf("Write opening frames: %v", err)
	}
	if _, err := writer.Write([]byte(stagedFrame("response.completed",
		`{"type":"response.completed","response":{"id":"resp_other","status":"completed"}}`))); err != nil {
		t.Fatalf("Write foreign terminal: %v", err)
	}
	outcome := writer.Finish()
	if !outcome.Committed || !outcome.Rendered || outcome.Failure == nil {
		t.Fatalf("outcome = %+v, want a committed failure terminal", outcome)
	}
	body := recorder.Body.String()
	// The failure message names the foreign response it rejected; what must never
	// reach the client is that response's SUCCESS SNAPSHOT.
	if strings.Contains(body, `"status":"completed"`) || strings.Contains(body, "event: response.completed") {
		t.Fatalf("a completed terminal for another response reached the client (body=%s)", body)
	}
	if got := countOccurrences(body, "event: response.failed"); got != 1 {
		t.Fatalf("client received %d failure terminals, want exactly 1 (body=%s)", got, body)
	}
}

// ============================================================================
// Aggregate error: mixed exhaustion is never a 429
// ============================================================================

// TestOrderedMixedQuotaAndTransportExhaustionIs503 proves the aggregate error is
// decided by EVERY exhausted member, not just the last one: a transient failure
// plus a quota rejection is a 503 (mixed temporary failures), never a 429 that
// would tell the consumer to retry after a quota window that does not cover the
// failed transport member.
func TestOrderedMixedQuotaAndTransportExhaustionIs503(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "flaky", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-flaky"},
				Handler: failingResponsesHandler(http.StatusServiceUnavailable, nil)},
			{Key: "rate", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-rate"},
				Handler: failingResponsesHandler(http.StatusTooManyRequests, map[string]string{"Retry-After": "30"})},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{
			{Provider: "flaky", Model: "m-flaky"},
			{Provider: "rate", Model: "m-rate"},
		}),
	})

	recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{"store": false}))
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 for a mixed transport+quota exhaustion (body=%s)",
			recorder.Code, recorder.Body.String())
	}
}

// TestOrderedMixedQuotaAndQuarantineExhaustionIs503 proves the same rule when the
// non-quota member is EXCLUDED before dispatch (a quarantined offer) rather than
// attempted: an exhausted list that mixes quota with any other failure is a 503.
func TestOrderedMixedQuotaAndQuarantineExhaustionIs503(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "rate", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-rate"},
				Handler: failingResponsesHandler(http.StatusTooManyRequests, map[string]string{"Retry-After": "30"})},
			{Key: "broken", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-broken"},
				Handler: failingResponsesHandler(http.StatusNotFound, nil)},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{
			{Provider: "rate", Model: "m-rate"},
			{Provider: "broken", Model: "m-broken"},
		}),
	})
	// First request: the quota member cools and the broken member quarantines.
	first := env.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{"store": false}))
	if first.Code != http.StatusServiceUnavailable {
		t.Fatalf("first status = %d, want 503 (body=%s)", first.Code, first.Body.String())
	}
	// Second request: both members are now excluded, one for quota and one for a
	// quarantine. That is still a mixed exhaustion, not an all-quota list.
	second := env.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{"store": false}))
	if second.Code != http.StatusServiceUnavailable {
		t.Fatalf("second status = %d, want 503 for a mixed quota+quarantine exhaustion (body=%s)",
			second.Code, second.Body.String())
	}
}

// ============================================================================
// Half-open probe ownership
// ============================================================================

// TestOrderedHalfOpenNonOwnerSuccessKeepsEntryAndLease proves only the probe
// OWNER settles a half-open scope: a concurrent non-owner success must neither
// clear the recorded failure nor release the probe lease another request holds,
// because that request's outcome is the only evidence the scope recovered.
func TestOrderedHalfOpenNonOwnerSuccessKeepsEntryAndLease(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	health := newOrderedHealth(nil)
	health.now = func() time.Time { return now }
	scope := healthScope{Kind: scopeQuota, Key: "quota:p:g", Generation: "g"}

	if cool := health.reportQuota(scope, 0, "upstream 429"); cool <= 0 {
		t.Fatalf("quota cooldown = %s, want a positive cooldown", cool)
	}
	now = now.Add(quotaCooldownCeiling + time.Minute)
	probe := health.admit(scope, "owner-probe")
	if !probe.Allowed || !probe.HalfOpen {
		t.Fatalf("expired quota scope admitted %+v, want one half-open probe", probe)
	}

	// A DIFFERENT request reports success while the probe is in flight.
	health.reportSuccess(scope, "owner-other")

	health.mu.Lock()
	entry := health.entries[scope.Key]
	lease := health.leases[scope.Key]
	health.mu.Unlock()
	if entry == nil {
		t.Fatal("a non-owner success cleared the failure entry of a scope under probe")
	}
	if lease == nil || lease.Owner != "owner-probe" {
		t.Fatalf("lease = %+v, want the half-open probe owner preserved", lease)
	}

	// The probe owner's success settles it.
	health.reportSuccess(scope, "owner-probe")
	health.mu.Lock()
	_, entryPresent := health.entries[scope.Key]
	_, leasePresent := health.leases[scope.Key]
	health.mu.Unlock()
	if entryPresent || leasePresent {
		t.Fatalf("the probe owner's success left entry=%v lease=%v behind", entryPresent, leasePresent)
	}
}

// ============================================================================
// Durable ordering across INDEPENDENT registries
// ============================================================================

// TestOrderedHealthIndependentRegistryCannotOverwrite proves durable ordering
// holds across registries sharing one store (two servers, or a registry rebuilt
// at runtime): the per-scope version is process-wide monotonic and a write at or
// below the last APPLIED version from ANY registry is dropped, so an older
// registry can neither resurrect a cleared cooldown nor remove a newer report.
func TestOrderedHealthIndependentRegistryCannotOverwrite(t *testing.T) {
	durable := newOrderedDurableStore()
	first := newOrderedHealth(durable)
	second := newOrderedHealth(durable)
	scope := healthScope{Kind: scopeQuota, Key: "quota:shared:g", Generation: "g"}

	// The second registry records the quota. This is the write that arrives LATE
	// in the failure scenario: its version is captured now, before the clear.
	second.reportQuota(scope, 0, "first 429")
	if !waitFor(t, time.Second, func() bool {
		durable.mu.Lock()
		defer durable.mu.Unlock()
		row, ok := durable.rows[scope.Key]
		return ok && row.Reason == "first 429"
	}) {
		t.Fatal("the second registry's report never reached the durable store")
	}
	second.mu.Lock()
	stale := second.versions[scope.Key]
	second.mu.Unlock()

	// The FIRST registry clears the scope (a newer, process-wide version).
	first.reportSuccess(scope, "owner-1")
	if !waitFor(t, time.Second, func() bool {
		durable.mu.Lock()
		defer durable.mu.Unlock()
		_, ok := durable.rows[scope.Key]
		return !ok
	}) {
		t.Fatal("the first registry's success never deleted the durable row")
	}

	// The second registry's write captured before the clear must not resurrect
	// the row: its version is below the applied version even though a DIFFERENT
	// registry applied the clear.
	second.persist(scope, healthEntry{
		FailureCount: 1, Quarantined: true, Generation: "g",
		Reason: "stale 429", CoolUntil: time.Now().Add(time.Minute),
	}, stale)
	time.Sleep(80 * time.Millisecond)
	durable.mu.Lock()
	row, resurrected := durable.rows[scope.Key]
	durable.mu.Unlock()
	if resurrected {
		t.Fatalf("an independent registry's stale write resurrected a cleared scope: %+v", row)
	}

	// A write from the second registry at the CLEARED version is equally stale.
	first.mu.Lock()
	cleared := first.versions[scope.Key]
	first.mu.Unlock()
	second.persist(scope, healthEntry{
		FailureCount: 1, Quarantined: true, Generation: "g",
		Reason: "same-version 429", CoolUntil: time.Now().Add(time.Minute),
	}, cleared)
	time.Sleep(80 * time.Millisecond)
	durable.mu.Lock()
	row, resurrected = durable.rows[scope.Key]
	durable.mu.Unlock()
	if resurrected {
		t.Fatalf("a write at the applied version resurrected a cleared scope: %+v", row)
	}

	// A NEW report from the second registry is current and persists.
	second.reportQuota(scope, 0, "second 429")
	if !waitFor(t, time.Second, func() bool {
		durable.mu.Lock()
		defer durable.mu.Unlock()
		row, ok := durable.rows[scope.Key]
		return ok && row.Reason == "second 429"
	}) {
		t.Fatal("a newer report from an independent registry was dropped")
	}
}

// TestOrderedHealthVersionsAreProcessWideMonotonic proves the version stamped for
// a scope is unique across registries, so two registries cannot both write
// "version 1" for different states and let the lower one win.
func TestOrderedHealthVersionsAreProcessWideMonotonic(t *testing.T) {
	first := newOrderedHealth(nil)
	second := newOrderedHealth(nil)
	scope := healthScope{Kind: scopeQuota, Key: "quota:mono:g", Generation: "g"}
	first.mu.Lock()
	v1 := first.bumpVersionLocked(scope.Key)
	first.mu.Unlock()
	second.mu.Lock()
	v2 := second.bumpVersionLocked(scope.Key)
	second.mu.Unlock()
	if v2 <= v1 {
		t.Fatalf("independent registries reused version numbers: first=%d second=%d", v1, v2)
	}
}

// ============================================================================
// ACP: health settles only after the terminal
// ============================================================================

// TestOrderedACPCommittedStreamSettlesHealthAfterTheTerminal proves a committed
// ACP stream does not report success at the COMMIT: the turn is still running, and
// only its terminal proves the consumer saw a success. A stream that dies without
// a terminal must cool the offer, never clear it — and the very next successful
// turn must be able to clear that cooldown again.
func TestOrderedACPCommittedStreamSettlesHealthAfterTheTerminal(t *testing.T) {
	runner := &orderedFakeRunner{}
	env := newACPEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{acpProviderSpec("acp")},
		Routes: map[string]provider.ModelRoute{
			"qual": {Members: []config.RouteMember{{Provider: "acp", Model: "glm-5"}}},
		},
	}, runner)
	// First turn: one text update, then the runner connection dies with no
	// terminal result.
	runner.setScript(func(stream *orderedFakeTurnStream) {
		if stream.update(acprunner.TurnUpdate{Kind: acprunner.UpdateText, Text: "partial"}) {
			stream.endStream()
		}
	})

	recorder := env.doResponses(context.Background(),
		orderedResponsesBody("qual", true, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want the committed 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	body := recorder.Body.String()
	if got := countOccurrences(body, "event: response.failed"); got != 1 {
		t.Fatalf("client received %d failure terminals, want exactly 1 (body=%s)", got, body)
	}
	if strings.Contains(body, "event: response.completed") {
		t.Fatalf("a stream without a terminal claimed completion (body=%s)", body)
	}
	entries := env.healthEntriesWithPrefix("offer:acp/glm-5@")
	if len(entries) == 0 || entries[0].FailureCount == 0 {
		t.Fatalf("a committed ACP stream that never reached its terminal did not cool the offer: %+v", entries)
	}

	// A second, successful turn must clear that cooldown — after ITS terminal.
	// The cooldown is moved into the past instead of sleeping, so the second turn
	// is admitted as a half-open probe.
	rt := env.srv.orderedRuntimeFor()
	rt.health.now = func() time.Time { return time.Now().Add(time.Hour) }
	runner.setScript(defaultACPTurnScript)
	second := env.doResponses(context.Background(),
		orderedResponsesBody("qual", true, map[string]any{"store": false}))
	if second.Code != http.StatusOK {
		t.Fatalf("second status = %d, want 200 (body=%s)", second.Code, second.Body.String())
	}
	if !strings.Contains(second.Body.String(), "event: response.completed") {
		t.Fatalf("the successful turn produced no success terminal (body=%s)", second.Body.String())
	}
	if entries := env.healthEntriesWithPrefix("offer:acp/glm-5@"); len(entries) != 0 {
		t.Fatalf("a successful ACP turn left its cooldown behind: %+v", entries)
	}
}

// TestOrderedACPRunnerDialTimeoutCoolsTheRunner proves a runner dial TIMEOUT is a
// runner outage, not a property of one offer: the whole runner scope cools, so a
// second profile on the same runner is skipped without dialing again.
func TestOrderedACPRunnerDialTimeoutCoolsTheRunner(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{acpProviderSpec("acp-a"), acpProviderSpec("acp-b")},
		Routes: map[string]provider.ModelRoute{
			"qualA": {Members: []config.RouteMember{{Provider: "acp-a", Model: "glm-5"}}},
			"qualB": {Members: []config.RouteMember{{Provider: "acp-b", Model: "glm-5"}}},
		},
	})
	var dials atomic.Int64
	env.srv.acpTurnDial = func(context.Context, config.ACPProviderConfig) (acpTurnClient, error) {
		dials.Add(1)
		return nil, context.DeadlineExceeded
	}

	first := env.doResponses(context.Background(), orderedResponsesBody("qualA", false, map[string]any{"store": false}))
	if first.Code != http.StatusServiceUnavailable {
		t.Fatalf("first status = %d, want 503 (body=%s)", first.Code, first.Body.String())
	}
	if entry := env.healthEntry("runner:runner-1"); entry == nil {
		t.Fatal("a runner dial timeout did not cool the runner scope")
	}
	second := env.doResponses(context.Background(), orderedResponsesBody("qualB", false, map[string]any{"store": false}))
	if second.Code != http.StatusServiceUnavailable {
		t.Fatalf("second status = %d, want 503 (body=%s)", second.Code, second.Body.String())
	}
	if dials.Load() != 1 {
		t.Fatalf("runner dials = %d, want 1: a cooling runner must skip every profile it hosts", dials.Load())
	}
}

// TestOrderedACPRunnerHandshakeFailureCoolsTheRunner proves a failed runner
// handshake (the pinned credential-store / trust-anchor proof) is a RUNNER-wide
// failure: the runner is not the instance the reference pins, so none of its
// profiles may serve.
func TestOrderedACPRunnerHandshakeFailureCoolsTheRunner(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{acpProviderSpec("acp-a"), acpProviderSpec("acp-b")},
		Routes: map[string]provider.ModelRoute{
			"qualA": {Members: []config.RouteMember{{Provider: "acp-a", Model: "glm-5"}}},
			"qualB": {Members: []config.RouteMember{{Provider: "acp-b", Model: "glm-5"}}},
		},
	})
	var dials atomic.Int64
	env.srv.acpTurnDial = func(context.Context, config.ACPProviderConfig) (acpTurnClient, error) {
		dials.Add(1)
		return nil, errACPRunnerProof
	}

	first := env.doResponses(context.Background(), orderedResponsesBody("qualA", false, map[string]any{"store": false}))
	if first.Code != http.StatusServiceUnavailable {
		t.Fatalf("first status = %d, want 503 (body=%s)", first.Code, first.Body.String())
	}
	if entry := env.healthEntry("runner:runner-1"); entry == nil {
		t.Fatal("a runner handshake proof failure did not cool the runner scope")
	}
	second := env.doResponses(context.Background(), orderedResponsesBody("qualB", false, map[string]any{"store": false}))
	if second.Code != http.StatusServiceUnavailable {
		t.Fatalf("second status = %d, want 503 (body=%s)", second.Code, second.Body.String())
	}
	if dials.Load() != 1 {
		t.Fatalf("runner dials = %d, want 1: the runner is unusable for every profile", dials.Load())
	}
}

// TestOrderedACPTurnStartAvailabilityFailureCoolsTheRunner proves the runner's own
// "unavailable" rejection at turn/start is attributed to the runner as well: its
// profiles skip together instead of each offer rediscovering the outage.
func TestOrderedACPTurnStartAvailabilityFailureCoolsTheRunner(t *testing.T) {
	runner := &orderedFakeRunner{startErr: &acprunner.Error{
		Code: acprunner.CodeUnavailable, Message: "runner is restarting", Retryable: true,
	}}
	env := newACPEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{acpProviderSpec("acp-a"), acpProviderSpec("acp-b")},
		Routes: map[string]provider.ModelRoute{
			"qualA": {Members: []config.RouteMember{{Provider: "acp-a", Model: "glm-5"}}},
			"qualB": {Members: []config.RouteMember{{Provider: "acp-b", Model: "glm-5"}}},
		},
	}, runner)

	first := env.doResponses(context.Background(), orderedResponsesBody("qualA", false, map[string]any{"store": false}))
	if first.Code != http.StatusServiceUnavailable {
		t.Fatalf("first status = %d, want 503 (body=%s)", first.Code, first.Body.String())
	}
	if entry := env.healthEntry("runner:runner-1"); entry == nil {
		t.Fatal("a runner-unavailable turn/start did not cool the runner scope")
	}
	second := env.doResponses(context.Background(), orderedResponsesBody("qualB", false, map[string]any{"store": false}))
	if second.Code != http.StatusServiceUnavailable {
		t.Fatalf("second status = %d, want 503 (body=%s)", second.Code, second.Body.String())
	}
	if dials, _, _, starts := runner.snapshot(); dials != 1 || len(starts) != 0 {
		t.Fatalf("second profile dialed the cooling runner (dials=%d turns=%d), want 1/0", dials, len(starts))
	}
}

// TestOrderedHealthSettlementSettlesOnceAndHonorsClientGone proves the deferred
// settlement's two rules: exactly one outcome counts (a late failure after a
// success cannot cool a scope that succeeded), and a downstream disconnect cools
// nothing at all.
func TestOrderedHealthSettlementSettlesOnceAndHonorsClientGone(t *testing.T) {
	scope := healthScope{Kind: scopeOffer, Key: "offer:acp/glm-5@g", Generation: "g"}

	settled := &healthSettlement{rt: &orderedRuntime{health: newOrderedHealth(nil)}, scopes: []healthScope{scope}, owner: "owner-1"}
	settled.Success()
	settled.Fail(&attemptFailure{Kind: failureTransient, Message: "late failure"})
	settled.rt.health.mu.Lock()
	entry := settled.rt.health.entries[scope.Key]
	settled.rt.health.mu.Unlock()
	if entry != nil {
		t.Fatalf("a failure after a settled success cooled the scope: %+v", entry)
	}

	gone := &healthSettlement{rt: &orderedRuntime{health: newOrderedHealth(nil)}, scopes: []healthScope{scope}, owner: "owner-2"}
	gone.Fail(&attemptFailure{Kind: failureCanceled, ClientGone: true, Message: "connection reset by peer"})
	gone.rt.health.mu.Lock()
	entry = gone.rt.health.entries[scope.Key]
	gone.rt.health.mu.Unlock()
	if entry != nil {
		t.Fatalf("a downstream disconnect cooled the scope: %+v", entry)
	}
}
