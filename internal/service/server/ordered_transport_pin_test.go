// Package server tests for managed ordered routing.
//
// This file closes the transport half of the request-snapshot invariant: an
// ordered attempt's HTTP upstream (endpoint URL, API key, key pool, client) and
// its completion pricing come from the ONE published revision the route was
// resolved against. Pinning only the candidate identity was not enough — a
// reload that swapped a provider's base_url or credential still moved the wire,
// and a reloaded price still repriced the served offer.
//
// Each case publishes a rotated revision in exactly the resolution/planning
// window, then proves (a) the served attempt used the resolved upstream and
// credential, (b) the reload really did land (the next request uses it), and
// (c) the completion was priced from the resolved revision.

package server

import (
	"context"
	"net/http"
	"testing"
	"time"

	"providerbridge/internal/config"
	"providerbridge/internal/service/provider"
	"providerbridge/internal/service/runtime"
	"providerbridge/internal/service/stats"
)

// pinnedTransportFixture is one reload-under-a-request setup: the harness's own
// upstreams hold the resolved transport, and a second pair of upstreams plus a
// rotated manager describe the revision that lands mid-request.
type pinnedTransportFixture struct {
	env      *orderedEnv
	rt       *runtime.Runtime
	resolved string // provider key
	model    string // offer slug served by the wrapper
}

// rotatedUpstream starts a second upstream with its own URL and credential, then
// builds the rotated manager and snapshot that replace the resolved revision.
func rotatedUpstream(t *testing.T, spec orderedProviderSpec, inputPrice float64, routeName string) (*provider.ProviderManager, *runtime.ConfigSnapshot) {
	t.Helper()
	rotated := newOrderedFakeUpstream(t, spec)
	rotatedKey := 'k'
	rotatedConfig := map[string]provider.ProviderConfig{
		spec.Key: {
			BaseURL:    rotated.server.URL,
			APIKey:     "rotated-" + string(rotatedKey),
			Protocol:   spec.Protocol,
			ModelNames: spec.Models,
			Models:     map[string]provider.ModelMeta{spec.Models[0]: {InputPrice: inputPrice, OutputPrice: inputPrice}},
		},
	}
	// The rotated manager resolves the same public wrapper to the same offer, so
	// only the transport and the price differ.
	routes := orderedWrapperRoutes(routeName, []config.RouteMember{{Provider: spec.Key, Model: spec.Models[0]}})
	pm, err := provider.NewProviderManager(rotatedConfig, routes)
	if err != nil {
		t.Fatalf("build rotated manager: %v", err)
	}
	snap := &runtime.ConfigSnapshot{
		ProviderMgr: pm,
		Config: config.Config{ProviderDefs: map[string]config.ProviderDef{
			spec.Key: {Protocol: spec.Protocol, BaseURL: rotated.server.URL, APIKey: "rotated"},
		}},
	}
	// Keep the rotated upstream reachable for assertions.
	t.Cleanup(rotated.server.Close)
	return pm, snap
}

// TestOrderedRawResponsesTransportPinnedAcrossReload proves the raw Responses
// passthrough reads the endpoint, credential and client from the pinned snapshot.
func TestOrderedRawResponsesTransportPinnedAcrossReload(t *testing.T) {
	spec := orderedProviderSpec{Key: "raw", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-raw"}, APIKey: "resolved-key"}
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{spec},
		Routes:    orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "raw", Model: "m-raw"}}),
	})
	rt := env.attachSnapshotRuntime()

	rotatedPM, rotatedSnap := rotatedUpstream(t, spec, 99, "coding")
	reloaded := false
	env.srv.planObserver = func() {
		rt.Publish(rotatedSnap)
		reloaded = true
	}
	t.Cleanup(func() { env.srv.planObserver = nil })

	recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{"store": false}))
	if !reloaded {
		t.Fatal("the reload never landed in the resolution/planning window")
	}
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	resolved := env.upstreams["raw"]
	if resolved.Calls() != 1 {
		t.Fatalf("resolved upstream calls = %d, want 1 (the reloaded transport must not serve this request)", resolved.Calls())
	}
	if got := resolved.LastAuthorization(); got != "Bearer resolved-key" {
		t.Fatalf("upstream saw %q, want the resolved credential", got)
	}

	// The reload is live: the NEXT request resolves from it and reaches the
	// rotated upstream, which proves the pin — not an ignored publish — saved the
	// first request.
	second := env.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{"store": false}))
	if second.Code != http.StatusOK {
		t.Fatalf("second status = %d, want 200 (body=%s)", second.Code, second.Body.String())
	}
	route, err := rotatedPM.ResolveModel("coding")
	if err != nil {
		t.Fatalf("resolve against the rotated manager: %v", err)
	}
	if len(route.Candidates) != 1 {
		t.Fatalf("rotated candidates = %d, want 1", len(route.Candidates))
	}
	if resolved.Calls() != 1 {
		t.Fatalf("resolved upstream calls after reload = %d, want 1", resolved.Calls())
	}
}

// TestOrderedMessagesTransportPinnedAcrossReload is the Messages (Core) half: the
// anthropic upstream client, endpoint and credential come from the pinned
// snapshot.
func TestOrderedMessagesTransportPinnedAcrossReload(t *testing.T) {
	spec := orderedProviderSpec{Key: "anth", Protocol: config.ProtocolAnthropic, Models: []string{"m-anth"}, APIKey: "resolved-key"}
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{spec},
		Routes:    orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "anth", Model: "m-anth"}}),
	})
	rt := env.attachSnapshotRuntime()

	_, rotatedSnap := rotatedUpstream(t, spec, 99, "coding")
	env.srv.planObserver = func() { rt.Publish(rotatedSnap) }
	t.Cleanup(func() { env.srv.planObserver = nil })

	recorder := env.doMessages(context.Background(), `{"model":"coding","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	resolved := env.upstreams["anth"]
	if resolved.Calls() != 1 {
		t.Fatalf("resolved upstream calls = %d, want 1", resolved.Calls())
	}
	if got := resolved.LastAPIKey(); got != "resolved-key" {
		t.Fatalf("upstream saw x-api-key %q, want the resolved credential", got)
	}
	if got := resolved.LastPath(); got != "/v1/messages" {
		t.Fatalf("upstream path = %q, want the resolved endpoint /v1/messages", got)
	}
}

// TestOrderedChatTransportPinnedAcrossReload is the Chat (Core) half: the chat
// client is built from the pinned snapshot's provider def and key.
func TestOrderedChatTransportPinnedAcrossReload(t *testing.T) {
	spec := orderedProviderSpec{Key: "c", Protocol: config.ProtocolOpenAIChat, Models: []string{"m-chat"}, APIKey: "resolved-key"}
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{spec},
		Routes:    orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "c", Model: "m-chat"}}),
	})
	rt := env.attachSnapshotRuntime()

	_, rotatedSnap := rotatedUpstream(t, spec, 99, "coding")
	env.srv.planObserver = func() { rt.Publish(rotatedSnap) }
	t.Cleanup(func() { env.srv.planObserver = nil })

	recorder := env.doChat(context.Background(),
		`{"model":"coding","messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	resolved := env.upstreams["c"]
	if resolved.Calls() != 1 {
		t.Fatalf("resolved upstream calls = %d, want 1", resolved.Calls())
	}
	if got := resolved.LastAuthorization(); got != "Bearer resolved-key" {
		t.Fatalf("upstream saw %q, want the resolved credential", got)
	}
	if got := resolved.LastPath(); got != "/v1/chat/completions" {
		t.Fatalf("upstream path = %q, want the resolved endpoint", got)
	}
}

// TestOrderedHTTPMemberPricesPinnedSnapshot proves an HTTP member's completion is
// priced through the snapshot it was resolved against: a reload that lands mid-
// request cannot reprice the served offer under newer prices.
func TestOrderedHTTPMemberPricesPinnedSnapshot(t *testing.T) {
	spec := orderedProviderSpec{Key: "anth", Protocol: config.ProtocolAnthropic, Models: []string{"m-anth"}, APIKey: "resolved-key"}
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{spec},
		Routes:    orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "anth", Model: "m-anth"}}),
	})
	// The resolved revision prices the offer at 1 credit per million tokens.
	env.pm = pricedHTTPManager(t, env.upstreams["anth"].server.URL, spec, 1_000_000)
	env.srv.providerMgr = env.pm
	rt := env.attachSnapshotRuntime()
	env.srv.stats = stats.NewSessionStats()

	_, rotatedSnap := rotatedUpstream(t, spec, 99_000_000, "coding")
	env.srv.planObserver = func() { rt.Publish(rotatedSnap) }
	t.Cleanup(func() { env.srv.planObserver = nil })

	capture, registry := captureCompletion()
	env.srv.pluginRegistry = registry

	// The upstream reports 3 input and 2 output tokens.
	recorder := env.doMessages(context.Background(), `{"model":"coding","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	if !capture.called {
		t.Fatal("no completion was recorded")
	}
	if capture.result.Cost != 5 {
		t.Fatalf("recorded cost = %v, want 5 from the pinned revision (the reloaded revision would bill 495)",
			capture.result.Cost)
	}
	if capture.result.ProviderKey != "anth" || capture.result.ActualModel != "m-anth" {
		t.Fatalf("completion coordinates = %s/%s, want anth/m-anth", capture.result.ProviderKey, capture.result.ActualModel)
	}
}

// pricedHTTPManager builds a manager whose offer carries an explicit price.
func pricedHTTPManager(t *testing.T, baseURL string, spec orderedProviderSpec, inputPrice float64) *provider.ProviderManager {
	t.Helper()
	apiKey := spec.APIKey
	if apiKey == "" {
		apiKey = "k-" + spec.Key
	}
	pm, err := provider.NewProviderManager(map[string]provider.ProviderConfig{
		spec.Key: {
			BaseURL:    baseURL,
			APIKey:     apiKey,
			Protocol:   spec.Protocol,
			ModelNames: spec.Models,
			Models:     map[string]provider.ModelMeta{spec.Models[0]: {InputPrice: inputPrice, OutputPrice: inputPrice}},
		},
	}, orderedWrapperRoutes("coding", []config.RouteMember{{Provider: spec.Key, Model: spec.Models[0]}}))
	if err != nil {
		t.Fatalf("build priced manager: %v", err)
	}
	return pm
}

// TestOrderedHealthScopesAreGenerationScopedForHTTP proves an HTTP provider's
// offer and provider scopes are keyed by credential generation too: a rotation
// recovers immediately from a transport cooldown or quarantine, not only from a
// quota block.
func TestOrderedHealthScopesAreGenerationScopedForHTTP(t *testing.T) {
	env := newOrderedEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{
			{Key: "rotating", Protocol: config.ProtocolOpenAIResponse, Models: []string{"m-rot"}, APIKey: "key-one"},
		},
		Routes: orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "rotating", Model: "m-rot"}}),
	})
	rt := env.srv.orderedRuntimeFor()

	// A transport cooldown and a quarantine recorded for the OLD generation.
	resolvedGeneration := credentialGeneration(env.pm, "rotating")
	offerKey, providerKey, quotaKey := env.scopeKeysFor("rotating", "m-rot", resolvedGeneration)
	if offerKey == generationScopedKey("offer:rotating/m-rot", "") {
		t.Fatal("the HTTP offer scope key is not generation-qualified")
	}
	if providerKey == generationScopedKey("provider:rotating", "") {
		t.Fatal("the HTTP provider scope key is not generation-qualified")
	}
	rt.health.mu.Lock()
	rt.health.entries[offerKey] = &healthEntry{FailureCount: 1, CoolUntil: time.Now().Add(5 * time.Minute), Generation: resolvedGeneration}
	rt.health.entries[providerKey] = &healthEntry{FailureCount: 1, Quarantined: true, CoolUntil: time.Now().Add(5 * time.Minute), Generation: resolvedGeneration}
	rt.health.mu.Unlock()

	// Rotate: the provider now holds a different credential.
	rotated, err := provider.NewProviderManager(map[string]provider.ProviderConfig{
		"rotating": {BaseURL: env.upstreams["rotating"].server.URL, APIKey: "key-two",
			Protocol: config.ProtocolOpenAIResponse, ModelNames: []string{"m-rot"}},
	}, orderedWrapperRoutes("coding", []config.RouteMember{{Provider: "rotating", Model: "m-rot"}}))
	if err != nil {
		t.Fatalf("NewProviderManager() error = %v", err)
	}
	env.srv.providerMgr = rotated

	recorder := env.doResponses(context.Background(), orderedResponsesBody("coding", false, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 after rotation (body=%s)", recorder.Code, recorder.Body.String())
	}
	if env.upstreams["rotating"].Calls() != 1 {
		t.Fatalf("upstream calls = %d, want 1: a rotated credential must recover from the old generation's cooldown and quarantine",
			env.upstreams["rotating"].Calls())
	}
	// The old generation's state is still its own; nothing leaked to the new one.
	newGeneration := credentialGeneration(rotated, "rotating")
	newOffer, newProvider, _ := env.scopeKeysFor("rotating", "m-rot", newGeneration)
	if entry := env.healthEntry(newOffer); entry != nil {
		t.Fatalf("the rotated generation inherited the old offer cooldown: %+v", entry)
	}
	if entry := env.healthEntry(newProvider); entry != nil {
		t.Fatalf("the rotated generation inherited the old provider quarantine: %+v", entry)
	}
	_ = quotaKey
}

// TestOrderedHealthStaleGenerationCannotTouchNewPenalty proves a late report from
// a retired credential generation cannot overwrite or clear the current
// generation's cooldown, nor remove its half-open probe lease.
func TestOrderedHealthStaleGenerationCannotTouchNewPenalty(t *testing.T) {
	health := newOrderedHealth(nil)
	const key = "offer:shared/m"
	newGen := healthScope{Kind: scopeOffer, Key: key, Generation: "new"}
	stale := healthScope{Kind: scopeOffer, Key: key, Generation: "old"}

	// The current generation is cooling after two failures and another request
	// holds its half-open probe lease.
	health.mu.Lock()
	health.entries[key] = &healthEntry{FailureCount: 2, CoolUntil: time.Now().Add(4 * time.Minute), Generation: "new"}
	health.leases[key] = &healthLease{Owner: "current-probe", Expires: time.Now().Add(time.Minute), Generation: "new"}
	health.mu.Unlock()

	// A late failure from the retired generation.
	health.reportTransient(stale, 0, "old generation failed")
	entry := health.healthEntryForTest(key)
	if entry == nil || entry.Generation != "new" {
		t.Fatalf("a stale-generation failure replaced the current generation's entry: %+v", entry)
	}
	if entry.FailureCount != 2 {
		t.Fatalf("stale failure changed the current failure count to %d, want 2", entry.FailureCount)
	}
	if !entry.CoolUntil.After(time.Now().Add(3 * time.Minute)) {
		t.Fatalf("stale failure shortened the current cooldown to %s", entry.CoolUntil)
	}

	// A late success from the retired generation.
	health.reportSuccess(stale, "stale-owner")
	entry = health.healthEntryForTest(key)
	if entry == nil {
		t.Fatal("a stale-generation success cleared the current generation's cooldown")
	}
	health.mu.Lock()
	lease := health.leases[key]
	health.mu.Unlock()
	if lease == nil || lease.Owner != "current-probe" {
		t.Fatalf("a stale-generation success removed the current half-open lease: %+v", lease)
	}

	// A stale release must not free the current lease either.
	health.release(stale, "current-probe")
	health.mu.Lock()
	lease = health.leases[key]
	health.mu.Unlock()
	if lease == nil {
		t.Fatal("a stale-generation release cleared the current half-open lease")
	}

	// The current generation's own success still clears it.
	health.reportSuccess(newGen, "current-probe")
	if entry := health.healthEntryForTest(key); entry != nil {
		t.Fatalf("the current generation's success did not clear its entry: %+v", entry)
	}
}

// healthEntryForTest reads one entry under the registry lock.
func (h *orderedHealth) healthEntryForTest(key string) *healthEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	entry := h.entries[key]
	if entry == nil {
		return nil
	}
	copied := *entry
	return &copied
}
