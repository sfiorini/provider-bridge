// Package server serves the Provider Bridge inbound wire protocols.
//
// This file pins two request-scoped invariants:
//
//   - ONE published runtime revision serves resolution, member planning,
//     execution and completion pricing, so a reload landing mid-request cannot
//     mix two revisions.
//   - health admission and failure reporting use the SAME generation-scoped
//     keys, so a late failure from an old credential generation can never cool,
//     quarantine or clear a rotated generation.
//
// Both are asserted against a reload in exactly the window the invariant exists
// to close, using the coordinator's own test seam.
package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"providerbridge/internal/acprunner"
	"providerbridge/internal/config"
	"providerbridge/internal/extension/plugin"
	"providerbridge/internal/protocol/openai"
	"providerbridge/internal/service/provider"
	"providerbridge/internal/service/runtime"
	"providerbridge/internal/service/stats"
)

// attachRuntime installs a real runtime on the harness so the request has a
// published snapshot to pin (the harness otherwise exposes only a bare manager).
func attachRuntime(env *orderedEnv) *runtime.Runtime {
	rt := runtime.NewRuntime(config.Config{}, env.pm, nil)
	env.srv.runtime = rt
	return rt
}

// rotatedACPManager builds a provider manager whose ACP reference is a different
// profile and credential generation: the revision a reload publishes mid-request.
func rotatedACPManager(t *testing.T, credentialVersion uint64, revision uint64, profile string, mcp []string, inputPrice float64) *provider.ProviderManager {
	t.Helper()
	pm, err := provider.NewProviderManager(map[string]provider.ProviderConfig{
		"acp": {
			Protocol:      config.ProtocolACP,
			ModelNames:    []string{"glm-5"},
			Managed:       true,
			Offers:        []config.OfferEntry{{Model: "glm-5", UpstreamName: acpOfferOption}},
			AllowedOffers: []string{"glm-5"},
			Models:        map[string]provider.ModelMeta{acpOfferOption: {InputPrice: inputPrice}},
			ACP: &config.ACPProviderConfig{
				RunnerID:           "runner-1",
				Address:            "127.0.0.1:1",
				ProfileID:          profile,
				CredentialInstance: "inst-1",
				CredentialVersion:  credentialVersion,
				CredentialRevision: revision,
				MCP:                mcp,
			},
		},
	}, orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}))
	if err != nil {
		t.Fatalf("build rotated manager: %v", err)
	}
	return pm
}

// pricedACPManager rebuilds the harness manager so its ACP offer carries an
// explicit input price (the harness spec has none).
func pricedACPManager(t *testing.T, source *config.ACPProviderConfig, inputPrice float64) *provider.ProviderManager {
	t.Helper()
	pm, err := provider.NewProviderManager(map[string]provider.ProviderConfig{
		"acp": {
			Protocol:      config.ProtocolACP,
			ModelNames:    []string{"glm-5"},
			Managed:       true,
			Offers:        []config.OfferEntry{{Model: "glm-5", UpstreamName: acpOfferOption}},
			AllowedOffers: []string{"glm-5"},
			Models:        map[string]provider.ModelMeta{acpOfferOption: {InputPrice: inputPrice}},
			ACP:           source,
		},
	}, orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}))
	if err != nil {
		t.Fatalf("build priced manager: %v", err)
	}
	return pm
}

func acpDefForKey(t *testing.T, pm *provider.ProviderManager, key string) *config.ACPProviderConfig {
	t.Helper()
	def, ok := pm.ProviderDefForKey(key)
	if !ok || def.ACP == nil {
		t.Fatalf("provider %q has no ACP reference", key)
	}
	return def.ACP
}

// TestOrderedPlanPinsResolutionSnapshotAcrossReload proves a reload between
// RESOLUTION and PLANNING cannot redirect the request: the planned member keeps
// the runner/profile/credential generation/MCP set the route was resolved
// against, and the turn carries exactly those coordinates.
func TestOrderedPlanPinsResolutionSnapshotAcrossReload(t *testing.T) {
	runner := &orderedFakeRunner{}
	spec := acpProviderSpec("acp")
	env := newACPEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{spec},
		Routes:    orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}),
	}, runner)
	rt := attachRuntime(env)

	resolvedGeneration := acpCredentialGeneration(spec.ACP)
	rotated := rotatedACPManager(t, 9, 11, "other-profile", []string{"unapproved"}, 99)
	rotatedGeneration := acpCredentialGeneration(acpDefForKey(t, rotated, "acp"))
	if resolvedGeneration == "" || resolvedGeneration == rotatedGeneration {
		t.Fatalf("fixture generations are not distinct: resolved=%q rotated=%q", resolvedGeneration, rotatedGeneration)
	}

	reloaded := false
	env.srv.planObserver = func() {
		// The reload lands in exactly the window between resolution and planning.
		rt.Publish(&runtime.ConfigSnapshot{ProviderMgr: rotated})
		reloaded = true
	}
	t.Cleanup(func() { env.srv.planObserver = nil })

	recorder := env.doResponses(context.Background(), orderedResponsesBody("qualified", false, map[string]any{"store": false}))
	if !reloaded {
		t.Fatal("the test hook never published the reload; the window was not exercised")
	}
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 served from the resolved snapshot (body=%s)", recorder.Code, recorder.Body.String())
	}

	_, _, _, starts := runner.snapshot()
	if len(starts) != 1 {
		t.Fatalf("runner turns = %d, want 1", len(starts))
	}
	start := starts[0]
	if start.ProfileID != "opencode" || start.InstanceID != "inst-1" || start.CredentialVersion != 3 {
		t.Fatalf("turn ran on the reloaded reference %+v, want the resolved one (profile=opencode, instance=inst-1, credential=3)", start)
	}
	if len(start.MCP) != 0 {
		t.Fatalf("turn MCP = %v, want the resolved (empty) set, not the reloaded one", start.MCP)
	}

	// A plan built from the RELOADED snapshot pins the reloaded generation, so
	// the test proves the pin's value, not merely that a member exists.
	route, err := rt.Current().ProviderMgr.ResolveModel("qualified")
	if err != nil {
		t.Fatalf("resolve against the reloaded snapshot: %v", err)
	}
	plan := env.srv.planOrderedAttempt(rt.Current(), inboundResponses, "qualified", route, attemptOptions{
		StoreRequested: false,
		Responses:      &openai.ResponsesRequest{Model: "qualified", Store: boolPtr(false), Input: json.RawMessage(`"hello"`)},
	})
	if len(plan.Members) != 1 || plan.Members[0].Runtime.ACP == nil {
		t.Fatalf("planned members = %+v, want one pinned ACP member", plan.Members)
	}
	if got := plan.Members[0].Runtime.Generation; got != rotatedGeneration {
		t.Fatalf("a plan built from the reloaded snapshot has generation %q, want %q", got, rotatedGeneration)
	}
}

// TestOrderedHealthKeysMatchAdmissionAfterRotation proves failure reporting
// writes the SAME generation-scoped keys admission read. The credential rotates
// while the old-generation attempt is in flight, and its late failure must cool
// the old generation only: never the rotated one, and never the shared "none"
// generation an API-key hash produces for an ACP provider.
func TestOrderedHealthKeysMatchAdmissionAfterRotation(t *testing.T) {
	runner := &orderedFakeRunner{}
	spec := acpProviderSpec("acp")
	env := newACPEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{spec},
		Routes:    orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}),
	}, runner)
	rt := attachRuntime(env)

	oldGeneration := acpCredentialGeneration(spec.ACP)
	rotated := rotatedACPManager(t, 9, 11, "opencode", nil, 0)
	newGeneration := acpCredentialGeneration(acpDefForKey(t, rotated, "acp"))

	// The dial is the last step before the runner acknowledges the turn. Rotate
	// the live graph here, then fail with a retryable runner error, so the
	// failure is REPORTED after the credential moved on.
	env.srv.acpTurnDial = func(ctx context.Context, acp config.ACPProviderConfig) (acpTurnClient, error) {
		rt.Publish(&runtime.ConfigSnapshot{ProviderMgr: rotated})
		return nil, &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "runner restarting"}
	}

	recorder := env.doResponses(context.Background(), orderedResponsesBody("qualified", false, map[string]any{"store": false}))
	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 for a transient runner failure (body=%s)", recorder.Code, recorder.Body.String())
	}

	offerEntry := env.healthEntry(generationScopedKey("offer:acp/glm-5", oldGeneration))
	if offerEntry == nil {
		t.Fatal("no offer health entry after the failure")
	}
	if offerEntry.Generation != oldGeneration {
		t.Fatalf("offer entry generation = %q, want the admitted %q", offerEntry.Generation, oldGeneration)
	}
	if entry := env.healthEntry("quota:acp:" + oldGeneration); entry != nil {
		t.Fatalf("a transient failure cooled the quota scope of the admitted generation: %+v", entry)
	}
	if entry := env.healthEntry("quota:acp:none"); entry != nil {
		t.Fatalf("failure reporting used the live API-key generation instead of the pinned ACP one: %+v", entry)
	}
	if entry := env.healthEntry("quota:acp:" + newGeneration); entry != nil {
		t.Fatalf("the late old-generation failure poisoned the rotated generation %q: %+v", newGeneration, entry)
	}
	// The RUNNER scope is deliberately unqualified: a runner that is down is down
	// for every profile and instance it hosts, and rotating a credential cannot
	// fix that. It must therefore stay cooling across the rotation.
	runnerEntry := env.healthEntry("runner:runner-1")
	if runnerEntry == nil {
		t.Fatal("a runner-unavailable failure did not cool the runner scope: every profile on the runner would retry it")
	}
	if runnerEntry.Generation != "" {
		t.Fatalf("runner scope generation = %q, want an unqualified runner-wide entry", runnerEntry.Generation)
	}

	// Rotation recovers immediately: the rotated generation is admitted.
	route, err := rt.Current().ProviderMgr.ResolveModel("qualified")
	if err != nil {
		t.Fatalf("resolve against the rotated snapshot: %v", err)
	}
	plan := env.srv.planOrderedAttempt(rt.Current(), inboundResponses, "qualified", route, attemptOptions{
		StoreRequested: false,
		Responses:      &openai.ResponsesRequest{Model: "qualified", Store: boolPtr(false), Input: json.RawMessage(`"hello"`)},
	})
	if len(plan.Members) != 1 {
		t.Fatalf("planned members = %d, want 1", len(plan.Members))
	}
	for _, scope := range scopesForMember(rt.Current().ProviderMgr, plan.Members[0]) {
		if scope.Kind == scopeRunner {
			// Runner-wide state is not credential-scoped (see above).
			continue
		}
		if decision := env.srv.orderedRuntimeFor().health.admit(scope, "post-rotation-probe"); !decision.Allowed {
			t.Fatalf("the rotated generation was not admitted for scope %q: %+v", scope.Key, decision)
		}
		env.srv.orderedRuntimeFor().health.release(scope, "post-rotation-probe")
	}
}

// TestOrderedPinnedSnapshotPricesActualOffer proves completion pricing reads the
// pinned snapshot: a reload that lands mid-turn cannot reprice the actual offer
// under another revision's prices.
func TestOrderedPinnedSnapshotPricesActualOffer(t *testing.T) {
	runner := &orderedFakeRunner{}
	spec := acpProviderSpec("acp")
	env := newACPEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{spec},
		Routes:    orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}),
	}, runner)

	// The resolved revision prices the offer at 1 credit per million input tokens.
	env.pm = pricedACPManager(t, spec.ACP, 1)
	env.srv.providerMgr = env.pm
	rt := attachRuntime(env)
	env.srv.stats = stats.NewSessionStats()

	// The turn reports one million measured input tokens and no output.
	runner.setScript(func(stream *orderedFakeTurnStream) {
		if !stream.update(acprunner.TurnUpdate{Kind: acprunner.UpdateText, Text: "OK"}) {
			return
		}
		stream.terminal(acprunner.TurnResult{
			Outcome:    acprunner.OutcomeSuccess,
			StopReason: "end_turn",
			Usage:      &acprunner.TurnUsage{InputTokens: 1_000_000, OutputTokens: 0, TotalTokens: 1_000_000, Source: acprunner.UsageSourceAgentReported},
		})
	})

	rotated := rotatedACPManager(t, 9, 11, "opencode", nil, 99) // 99 per million
	env.srv.planObserver = func() {
		rt.Publish(&runtime.ConfigSnapshot{ProviderMgr: rotated})
	}
	t.Cleanup(func() { env.srv.planObserver = nil })

	capture, registry := captureCompletion()
	env.srv.pluginRegistry = registry

	recorder := env.doResponses(context.Background(), orderedResponsesBody("qualified", false, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	if !capture.called {
		t.Fatal("no completion was recorded")
	}
	if capture.result.Cost != 1 {
		t.Fatalf("recorded cost = %v, want 1 from the pinned revision (the reloaded revision would bill 99)",
			capture.result.Cost)
	}
	if capture.result.InputTokens != 1_000_000 {
		t.Fatalf("recorded input tokens = %d, want the verified 1000000", capture.result.InputTokens)
	}
}

// TestOrderedACPUsageAbsentVersusRealZero proves absence and a measured zero are
// different outcomes on the Responses wire and in accounting, streaming and
// collected.
func TestOrderedACPUsageAbsentVersusRealZero(t *testing.T) {
	cases := []struct {
		name       string
		usage      *acprunner.TurnUsage
		wantOnWire bool
		wantSource string
	}{
		{name: "absent", usage: nil, wantOnWire: false, wantSource: "none"},
		{name: "real-zero", usage: &acprunner.TurnUsage{Source: acprunner.UsageSourceAgentReported}, wantOnWire: true, wantSource: "acp"},
	}
	for _, testCase := range cases {
		testCase := testCase
		for _, stream := range []bool{false, true} {
			stream := stream
			t.Run(testCase.name+"/stream="+boolLabel(stream), func(t *testing.T) {
				runner := &orderedFakeRunner{}
				env := newACPEnv(t, orderedEnvConfig{
					Providers: []orderedProviderSpec{acpProviderSpec("acp")},
					Routes:    orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}),
				}, runner)
				env.srv.stats = stats.NewSessionStats()
				usage := testCase.usage
				runner.setScript(func(stream *orderedFakeTurnStream) {
					if !stream.update(acprunner.TurnUpdate{Kind: acprunner.UpdateText, Text: "OK"}) {
						return
					}
					stream.terminal(acprunner.TurnResult{
						Outcome:    acprunner.OutcomeSuccess,
						StopReason: "end_turn",
						Usage:      usage,
					})
				})
				capture, registry := captureCompletion()
				env.srv.pluginRegistry = registry

				recorder := env.doResponses(context.Background(), orderedResponsesBody("qualified", stream, map[string]any{"store": false}))
				if recorder.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
				}
				body := recorder.Body.String()
				if hasUsage := strings.Contains(body, `"usage"`); hasUsage != testCase.wantOnWire {
					t.Fatalf("wire usage presence = %v, want %v (body=%s)", hasUsage, testCase.wantOnWire, body)
				}
				if !capture.called {
					t.Fatal("no completion was recorded")
				}
				if capture.result.Usage.UsageSource != testCase.wantSource {
					t.Fatalf("usage source = %q, want %q", capture.result.Usage.UsageSource, testCase.wantSource)
				}
				summary := env.srv.stats.Summary()
				if testCase.wantSource == "none" && summary.Requests != 0 {
					t.Fatalf("accounting recorded %d request(s) for absent usage, want none", summary.Requests)
				}
				if testCase.wantSource != "none" && summary.Requests != 1 {
					t.Fatalf("accounting recorded %d request(s) for a measured zero, want exactly 1", summary.Requests)
				}
			})
		}
	}
}

// TestOrderedChatUsageAbsentVersusRealZero is the Chat inbound counterpart: the
// usage-only chunk exists only for a measured report, and accounting follows.
func TestOrderedChatUsageAbsentVersusRealZero(t *testing.T) {
	cases := []struct {
		name       string
		usage      *acprunner.TurnUsage
		wantChunk  bool
		wantSource string
	}{
		{name: "absent", usage: nil, wantChunk: false, wantSource: "none"},
		{name: "real-zero", usage: &acprunner.TurnUsage{Source: acprunner.UsageSourceAgentReported}, wantChunk: true, wantSource: "core"},
	}
	for _, testCase := range cases {
		testCase := testCase
		t.Run(testCase.name, func(t *testing.T) {
			runner := &orderedFakeRunner{}
			env := newACPEnv(t, orderedEnvConfig{
				Providers: []orderedProviderSpec{acpProviderSpec("acp")},
				Routes:    orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}),
			}, runner)
			env.srv.stats = stats.NewSessionStats()
			usage := testCase.usage
			runner.setScript(func(stream *orderedFakeTurnStream) {
				if !stream.update(acprunner.TurnUpdate{Kind: acprunner.UpdateText, Text: "OK"}) {
					return
				}
				stream.terminal(acprunner.TurnResult{
					Outcome:    acprunner.OutcomeSuccess,
					StopReason: "end_turn",
					Usage:      usage,
				})
			})
			capture, registry := captureCompletion()
			env.srv.pluginRegistry = registry

			body := `{"model":"qualified","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hello"}]}`
			recorder := env.doChat(context.Background(), body)
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
			}
			if hasUsage := strings.Contains(recorder.Body.String(), `"usage"`); hasUsage != testCase.wantChunk {
				t.Fatalf("chat stream usage chunk presence = %v, want %v (body=%s)",
					hasUsage, testCase.wantChunk, recorder.Body.String())
			}
			if !capture.called {
				t.Fatal("no completion was recorded")
			}
			if capture.result.Usage.UsageSource != testCase.wantSource {
				t.Fatalf("usage source = %q, want %q", capture.result.Usage.UsageSource, testCase.wantSource)
			}
		})
	}
}

// TestOrderedACPContextWindowUsageIsDiagnostic proves the agent's context-window
// occupancy update is diagnostic: it never reaches the wire, never becomes token
// usage, and is never billed — while a prompt-turn report still is.
func TestOrderedACPContextWindowUsageIsDiagnostic(t *testing.T) {
	runner := &orderedFakeRunner{}
	env := newACPEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{acpProviderSpec("acp")},
		Routes:    orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}),
	}, runner)
	env.srv.stats = stats.NewSessionStats()

	runner.setScript(func(stream *orderedFakeTurnStream) {
		// A full context window, then the real prompt-turn usage.
		if !stream.update(acprunner.TurnUpdate{Kind: acprunner.UpdateUsage, Usage: &acprunner.TurnUsage{
			TotalTokens: 500_000,
			Source:      acprunner.UsageSourceAgentContext,
		}}) {
			return
		}
		if !stream.update(acprunner.TurnUpdate{Kind: acprunner.UpdateText, Text: "OK"}) {
			return
		}
		stream.terminal(acprunner.TurnResult{
			Outcome:    acprunner.OutcomeSuccess,
			StopReason: "end_turn",
			Usage:      &acprunner.TurnUsage{InputTokens: 11, OutputTokens: 2, TotalTokens: 13, Source: acprunner.UsageSourceAgentReported},
		})
	})

	capture, registry := captureCompletion()
	env.srv.pluginRegistry = registry

	recorder := env.doResponses(context.Background(), orderedResponsesBody("qualified", false, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	if strings.Contains(recorder.Body.String(), "500000") {
		t.Fatalf("the diagnostic context-window count leaked onto the wire: %s", recorder.Body.String())
	}
	if !capture.called {
		t.Fatal("no completion was recorded")
	}
	if capture.result.InputTokens != 11 || capture.result.OutputTokens != 2 {
		t.Fatalf("accounted usage = %d/%d, want the verified prompt usage 11/2",
			capture.result.InputTokens, capture.result.OutputTokens)
	}
}

// TestOrderedACPContextWindowOnlyUsageIsAbsent proves an agent that reports only
// context-window occupancy has reported NO billable usage: the completion stays
// unmeasured instead of becoming a 500k-token bill.
func TestOrderedACPContextWindowOnlyUsageIsAbsent(t *testing.T) {
	runner := &orderedFakeRunner{}
	env := newACPEnv(t, orderedEnvConfig{
		Providers: []orderedProviderSpec{acpProviderSpec("acp")},
		Routes:    orderedWrapperRoutes("qualified", []config.RouteMember{{Provider: "acp", Model: "glm-5"}}),
	}, runner)
	env.srv.stats = stats.NewSessionStats()

	runner.setScript(func(stream *orderedFakeTurnStream) {
		if !stream.update(acprunner.TurnUpdate{Kind: acprunner.UpdateUsage, Usage: &acprunner.TurnUsage{
			TotalTokens: 500_000,
			Source:      acprunner.UsageSourceAgentContext,
		}}) {
			return
		}
		stream.terminal(acprunner.TurnResult{Outcome: acprunner.OutcomeSuccess, StopReason: "end_turn"})
	})

	capture, registry := captureCompletion()
	env.srv.pluginRegistry = registry

	recorder := env.doResponses(context.Background(), orderedResponsesBody("qualified", false, map[string]any{"store": false}))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body=%s)", recorder.Code, recorder.Body.String())
	}
	if !capture.called {
		t.Fatal("no completion was recorded")
	}
	if capture.result.Usage.UsageSource != "none" || capture.result.InputTokens != 0 || capture.result.Cost != 0 {
		t.Fatalf("diagnostic-only usage became billable: source=%q input=%d cost=%v",
			capture.result.Usage.UsageSource, capture.result.InputTokens, capture.result.Cost)
	}
}

// completionRecorder captures the completion one request produced.
type completionRecorder struct {
	plugin.BasePlugin
	result plugin.RequestResult
	called bool
}

// Name implements plugin.Plugin.
func (p *completionRecorder) Name() string { return "ordered_snapshot_completion" }

// EnabledForModel implements plugin.Plugin.
func (p *completionRecorder) EnabledForModel(string) bool { return true }

// OnRequestCompleted implements plugin.RequestCompletionHook.
func (p *completionRecorder) OnRequestCompleted(_ *plugin.RequestContext, result plugin.RequestResult) {
	p.result = result
	p.called = true
}

// captureCompletion builds a registry whose completion hook records the result.
func captureCompletion() (*completionRecorder, *plugin.Registry) {
	recorder := &completionRecorder{}
	registry := plugin.NewRegistry(nil)
	registry.Register(recorder)
	return recorder, registry
}
