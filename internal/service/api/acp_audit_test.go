// Tests for the integration-audit remediation of the ACP management surface:
// rotation reusing saved runner/TLS settings, offer activation pinning the
// pre-probe revision and credential identity, durable pending revocations,
// the ACP lifecycle boundary on graph/import/apply edits, retryable startup
// recovery and discovery disappearance reporting.
package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"providerbridge/internal/acprunner"
	"providerbridge/internal/config"
	"providerbridge/internal/service/runtime"
)

// capturingFactory records every dialed ACP transport configuration.
func capturingFactory(fake *fakeACPRunner) (RouterOption, *capturedDials) {
	captured := &capturedDials{}
	return WithACPRunnerFactory(func(ctx context.Context, acp config.ACPProviderConfig) (ACPRunner, error) {
		captured.mu.Lock()
		captured.dials = append(captured.dials, acp)
		captured.mu.Unlock()
		return fake, nil
	}), captured
}

type capturedDials struct {
	mu    sync.Mutex
	dials []config.ACPProviderConfig
}

func (c *capturedDials) snapshot() []config.ACPProviderConfig {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]config.ACPProviderConfig(nil), c.dials...)
}

// ----------------------------------------------------------------------------
// Rotation reuses the saved runner/TLS settings
// ----------------------------------------------------------------------------

func TestACPRotateReusesSavedRunnerAndTLSSettings(t *testing.T) {
	fake := newFakeACPRunner()
	factory, dials := capturingFactory(fake)
	f := newACPFakeFixture(t, fake, factory)

	// Re-enrollment of an existing provider must dial the runner the
	// provider already saved, not an empty (or request-supplied) one.
	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "first",
	}, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("enroll = %d: %s", resp.Code, resp.Body.String())
	}
	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/rotate", map[string]any{
		"auth_method": "api-key", "secret": "second",
	}, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("rotate = %d: %s", resp.Code, resp.Body.String())
	}

	for i, dialed := range dials.snapshot() {
		if dialed.RunnerID != "runner-1" || dialed.Address != "127.0.0.1:9" {
			t.Fatalf("dial %d used %+v, want the saved runner coordinates (runner-1 at 127.0.0.1:9)", i, dialed)
		}
	}
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if acp := cfg.ProviderDefs["acp"].ACP; acp.RunnerID != "runner-1" || acp.Address != "127.0.0.1:9" {
		t.Fatalf("rotation clobbered the saved runner settings: %+v", acp)
	}

	// Supplying different runner coordinates on rotation is rejected instead
	// of silently ignored or applied.
	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/rotate", map[string]any{
		"auth_method": "api-key", "secret": "third", "address": "10.0.0.5:99",
	}, acpAuthHeader); resp.Code != http.StatusConflict {
		t.Fatalf("rotate with conflicting address = %d, want 409: %s", resp.Code, resp.Body.String())
	}
	if staged := fake.stagedRequests(); len(staged) != 2 {
		t.Fatalf("conflicting rotate staged %d credentials, want only the two successful rotations", len(staged))
	}
}

// ----------------------------------------------------------------------------
// Offer activation pins the pre-probe revision and credential identity
// ----------------------------------------------------------------------------

func TestACPOfferFailsWhenGraphMovedDuringProbe(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)

	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "secret",
	}, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("enroll = %d: %s", resp.Code, resp.Body.String())
	}

	// While the offer probe runs, an unrelated graph edit lands: the commit
	// must refuse the pre-probe revision instead of committing on top.
	fake.mu.Lock()
	fake.probeHook = func() {
		fake.mu.Lock()
		fake.probeHook = nil
		fake.mu.Unlock()
		cfg, err := f.store.LoadAll()
		if err != nil {
			t.Errorf("LoadAll during probe: %v", err)
			return
		}
		cfg.Models["unrelated"] = config.ModelDef{DisplayName: "Unrelated"}
		if _, err := f.store.SaveConfig(context.Background(), cfg); err != nil {
			t.Errorf("SaveConfig during probe: %v", err)
		}
	}
	fake.mu.Unlock()
	resp := f.authRequest(http.MethodPost, "/acp/providers/acp/offers", map[string]any{
		"model_option": "vendor/model-a", "slug": "acp-fast",
	}, acpAuthHeader)
	if resp.Code != http.StatusConflict {
		t.Fatalf("offer after unrelated graph edit = %d, want 409: %s", resp.Code, resp.Body.String())
	}

	// While the offer probe runs, the credential rotates: the commit must
	// refuse because the offer was never verified against the new
	// credential.
	fake.mu.Lock()
	fake.probeHook = func() {
		fake.mu.Lock()
		fake.probeHook = nil
		fake.mu.Unlock()
		rotated := f.authRequest(http.MethodPost, "/acp/providers/acp/rotate", map[string]any{
			"auth_method": "api-key", "secret": "rotated",
		}, acpAuthHeader)
		if rotated.Code != http.StatusOK {
			t.Errorf("rotate during probe = %d: %s", rotated.Code, rotated.Body.String())
		}
	}
	fake.mu.Unlock()
	resp = f.authRequest(http.MethodPost, "/acp/providers/acp/offers", map[string]any{
		"model_option": "vendor/model-a", "slug": "acp-fast",
	}, acpAuthHeader)
	if resp.Code != http.StatusConflict {
		t.Fatalf("offer after rotation = %d, want 409: %s", resp.Code, resp.Body.String())
	}

	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if _, exists := cfg.Models["acp-fast"]; exists {
		t.Fatal("an offer enabled under a credential it was never verified against")
	}
	if offers := cfg.ProviderDefs["acp"].Offers; len(offers) != 0 {
		t.Fatalf("unverified offer materialized: %+v", offers)
	}

	// With a stable graph the same request succeeds.
	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/offers", map[string]any{
		"model_option": "vendor/model-a", "slug": "acp-fast",
	}, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("offer after stabilization = %d: %s", resp.Code, resp.Body.String())
	}
}

func TestACPOfferRequiresExactAppliedOption(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)

	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "secret",
	}, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("enroll = %d: %s", resp.Code, resp.Body.String())
	}

	// A runner that never confirms the selection (empty applied option)
	// must not have its default output labeled as the requested model.
	fake.mu.Lock()
	fake.suppressAppliedOption = true
	fake.mu.Unlock()
	resp := f.authRequest(http.MethodPost, "/acp/providers/acp/offers", map[string]any{
		"model_option": "vendor/model-a", "slug": "acp-fast",
	}, acpAuthHeader)
	if resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "model_selection_not_verified") {
		t.Fatalf("offer with unconfirmed selection = %d: %s", resp.Code, resp.Body.String())
	}

	// A runner that applies a different option is rejected the same way.
	fake.mu.Lock()
	fake.suppressAppliedOption = false
	fake.probeResult.AppliedModelOption = "vendor/model-b"
	fake.mu.Unlock()
	resp = f.authRequest(http.MethodPost, "/acp/providers/acp/offers", map[string]any{
		"model_option": "vendor/model-a", "slug": "acp-fast",
	}, acpAuthHeader)
	if resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "model_selection_not_verified") {
		t.Fatalf("offer with mismatched selection = %d: %s", resp.Code, resp.Body.String())
	}

	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if _, exists := cfg.Models["acp-fast"]; exists {
		t.Fatal("an unverified offer was materialized")
	}
}

func TestACPOfferPartialPricingPreservesUnspecifiedPrices(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)

	if resp := f.authRequest(http.MethodPost, "/acp/providers/agent-a/enroll", map[string]any{
		"runner_id": "runner-1", "address": "127.0.0.1:9",
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "secret",
	}, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("enroll = %d: %s", resp.Code, resp.Body.String())
	}
	// Input-only pricing: the output price must stay at its zero default.
	if resp := f.authRequest(http.MethodPost, "/acp/providers/agent-a/offers", map[string]any{
		"model_option": "vendor/model-a", "slug": "agent-a-fast", "input_price": 1.5,
	}, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("enable offer (input only) = %d: %s", resp.Code, resp.Body.String())
	}
	// Output-only update: the saved input price must survive.
	if resp := f.authRequest(http.MethodPost, "/acp/providers/agent-a/offers", map[string]any{
		"model_option": "vendor/model-a", "slug": "agent-a-fast", "output_price": 3.0,
	}, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("enable offer (output only) = %d: %s", resp.Code, resp.Body.String())
	}

	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	offers := cfg.ProviderDefs["agent-a"].Offers
	if len(offers) != 1 {
		t.Fatalf("offers = %+v", offers)
	}
	if offers[0].Pricing.InputPrice != 1.5 || offers[0].Pricing.OutputPrice != 3.0 {
		t.Fatalf("partial pricing update lost a field: %+v", offers[0].Pricing)
	}
}

// ----------------------------------------------------------------------------
// Discovery disappearance
// ----------------------------------------------------------------------------

func TestACPEnrollReportsDisappearedOffers(t *testing.T) {
	fake := newFakeACPRunner()
	f := newFixtureWithOptions(t, fixtureOptions{
		mutateConfig: func(cfg *config.Config) {
			cfg.AuthToken = acpTestToken
			cfg.ProviderDefs["acp"] = config.ProviderDef{
				Protocol: config.ProtocolACP,
				ACP: &config.ACPProviderConfig{
					RunnerID: "runner-1", Address: "127.0.0.1:9", ProfileID: "profile-1",
				},
				// One enabled offer whose upstream option is no longer
				// advertised by the profile.
				Offers: []config.OfferEntry{{Model: "gone", UpstreamName: "vendor/model-gone"}},
			}
			cfg.Models["gone"] = config.ModelDef{DisplayName: "Gone"}
		},
		routerOptions: []RouterOption{acpFactory(fake)},
	})

	resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"auth_method": "api-key", "secret": "secret",
	}, acpAuthHeader)
	if resp.Code != http.StatusOK {
		t.Fatalf("rotate = %d: %s", resp.Code, resp.Body.String())
	}
	var body struct {
		Disappeared []string `json:"disappeared"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode rotate response: %v", err)
	}
	if len(body.Disappeared) != 1 || body.Disappeared[0] != "vendor/model-gone" {
		t.Fatalf("disappeared offers = %v, want [vendor/model-gone]", body.Disappeared)
	}
}

// ----------------------------------------------------------------------------
// Durable pending revocations
// ----------------------------------------------------------------------------

func enrollACPFixture(t *testing.T, fake *fakeACPRunner) *testFixture {
	t.Helper()
	f := newACPFakeFixture(t, fake)
	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "secret",
	}, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("enroll = %d: %s", resp.Code, resp.Body.String())
	}
	return f
}

func listPendingRevocations(t *testing.T, f *testFixture) []acpPendingRevocationView {
	t.Helper()
	resp := f.authRequest(http.MethodGet, "/acp/revocations", nil, acpAuthHeader)
	if resp.Code != http.StatusOK {
		t.Fatalf("list revocations = %d: %s", resp.Code, resp.Body.String())
	}
	var body struct {
		Revocations []acpPendingRevocationView `json:"revocations"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode revocations: %v", err)
	}
	return body.Revocations
}

func TestACPRevokePersistsPendingRevocationAndReconcileRetriesIt(t *testing.T) {
	fake := newFakeACPRunner()
	f := enrollACPFixture(t, fake)

	// The runner is unreachable: the graph reference is cleared and the
	// revocation must persist for retry instead of being lost.
	fake.mu.Lock()
	fake.revokeErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "runner down"}
	fake.mu.Unlock()
	resp := f.authRequest(http.MethodPost, "/acp/providers/acp/revoke", map[string]any{}, acpAuthHeader)
	if resp.Code != http.StatusBadGateway || !strings.Contains(resp.Body.String(), "revoked_pending_runner") {
		t.Fatalf("revoke with runner down = %d: %s", resp.Code, resp.Body.String())
	}
	pending := listPendingRevocations(t, f)
	if len(pending) != 1 || pending[0].RunnerID != "runner-1" || pending[0].InstanceID != "acp" || pending[0].Version != 1 {
		t.Fatalf("pending revocations = %+v, want runner-1/acp version 1", pending)
	}

	// Once the runner answers again, reconcile retries the durable
	// revocation and clears the row.
	fake.mu.Lock()
	fake.revokeErr = nil
	fake.mu.Unlock()
	if resp := f.authRequest(http.MethodPost, "/acp/reconcile", nil, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("reconcile = %d: %s", resp.Code, resp.Body.String())
	}
	revokes := fake.revokeRequests()
	if len(revokes) != 1 || revokes[0].InstanceID != "acp" || revokes[0].Version != 1 {
		t.Fatalf("reconcile revokes = %+v, want the retried runner-1/acp version 1", revokes)
	}
	if pending := listPendingRevocations(t, f); len(pending) != 0 {
		t.Fatalf("pending revocations after retry = %+v, want none", pending)
	}
}

func TestACPPendingRevocationSurvivesRouterRestart(t *testing.T) {
	fake := newFakeACPRunner()
	f := enrollACPFixture(t, fake)

	fake.mu.Lock()
	fake.revokeErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "runner down"}
	fake.mu.Unlock()
	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/revoke", map[string]any{}, acpAuthHeader); resp.Code != http.StatusBadGateway {
		t.Fatalf("revoke with runner down = %d: %s", resp.Code, resp.Body.String())
	}

	// A restart rebuilds the router over the committed graph; startup
	// reconciliation must retry the durable pending revocation.
	fake.mu.Lock()
	fake.revokeErr = nil
	fake.mu.Unlock()
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	restartedRuntime := runtime.NewRuntime(*cfg, nil, nil)
	restarted := NewRouter(f.store, restartedRuntime, nil, nil, &testServer{rt: restartedRuntime}, acpFactory(fake))
	restarted.ReconcileACPAtStartup(context.Background())

	revokes := fake.revokeRequests()
	if len(revokes) != 1 || revokes[0].InstanceID != "acp" || revokes[0].Version != 1 {
		t.Fatalf("startup revokes = %+v, want the durable pending revocation retried", revokes)
	}
	resp := f.authRequest(http.MethodGet, "/acp/revocations", nil, acpAuthHeader)
	if resp.Code != http.StatusOK {
		t.Fatalf("list revocations = %d: %s", resp.Code, resp.Body.String())
	}
	if strings.Contains(resp.Body.String(), "\"instance_id\"") {
		t.Fatalf("pending revocation outlived its completion: %s", resp.Body.String())
	}
}

func TestACPPendingRevocationCancelledWhenReferenceReturns(t *testing.T) {
	fake := newFakeACPRunner()
	f := enrollACPFixture(t, fake)

	fake.mu.Lock()
	fake.revokeErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "runner down"}
	fake.mu.Unlock()
	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/revoke", map[string]any{}, acpAuthHeader); resp.Code != http.StatusBadGateway {
		t.Fatalf("revoke with runner down = %d: %s", resp.Code, resp.Body.String())
	}

	// The graph references the same credential version again (an import
	// restored it): reconcile must cancel the obsolete row without ever
	// asking the runner to revoke a live reference.
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	def := cfg.ProviderDefs["acp"]
	def.ACP.CredentialInstance = "acp"
	def.ACP.CredentialVersion = 1
	def.ACP.CredentialRevision = 7
	cfg.ProviderDefs["acp"] = def
	if _, err := f.store.SaveConfig(context.Background(), cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	fake.mu.Lock()
	fake.revokeErr = nil
	fake.mu.Unlock()
	if resp := f.authRequest(http.MethodPost, "/acp/reconcile", nil, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("reconcile = %d: %s", resp.Code, resp.Body.String())
	}
	if revokes := fake.revokeRequests(); len(revokes) != 0 {
		t.Fatalf("reconcile revoked a credential the graph references again: %+v", revokes)
	}
	if pending := listPendingRevocations(t, f); len(pending) != 0 {
		t.Fatalf("obsolete pending revocation survived: %+v", pending)
	}
}

func TestACPCancelRevocationEndpointAbandonsPending(t *testing.T) {
	fake := newFakeACPRunner()
	f := enrollACPFixture(t, fake)

	fake.mu.Lock()
	fake.revokeErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "runner down"}
	fake.mu.Unlock()
	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/revoke", map[string]any{}, acpAuthHeader); resp.Code != http.StatusBadGateway {
		t.Fatalf("revoke with runner down = %d: %s", resp.Code, resp.Body.String())
	}

	// An administrator can explicitly abandon the pending revocation.
	resp := f.authRequest(http.MethodPost, "/acp/revocations/cancel", map[string]any{
		"runner_id": "runner-1", "instance_id": "acp", "version": 1,
	}, acpAuthHeader)
	if resp.Code != http.StatusOK {
		t.Fatalf("cancel = %d: %s", resp.Code, resp.Body.String())
	}
	if pending := listPendingRevocations(t, f); len(pending) != 0 {
		t.Fatalf("cancelled pending revocation survived: %+v", pending)
	}
	// The runner was never told to revoke: the credential stays live there.
	if revokes := fake.revokeRequests(); len(revokes) != 0 {
		t.Fatalf("cancel issued runner revokes: %+v", revokes)
	}

	// Cancelling an unknown target is a 404, not a silent success.
	resp = f.authRequest(http.MethodPost, "/acp/revocations/cancel", map[string]any{
		"runner_id": "runner-1", "instance_id": "acp", "version": 99,
	}, acpAuthHeader)
	if resp.Code != http.StatusNotFound {
		t.Fatalf("cancel unknown = %d, want 404: %s", resp.Code, resp.Body.String())
	}
}

// ----------------------------------------------------------------------------
// Graph/import edits that touch ACP
// ----------------------------------------------------------------------------

func TestACPGraphEditsFailClosedWithoutToken(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixtureWithoutToken(t, fake)
	revision, err := f.store.CurrentRevision()
	if err != nil {
		t.Fatalf("CurrentRevision: %v", err)
	}

	// Graph patch touching the ACP provider.
	resp := f.authRequest(http.MethodPatch, "/config/graph", map[string]any{
		"baseRevision": revision,
		"changes":      []map[string]any{{"kind": "provider", "id": "acp", "field": "acp", "value": map[string]any{}}},
	}, "")
	if resp.Code != http.StatusForbidden || !strings.Contains(resp.Body.String(), "acp_auth_not_configured") {
		t.Fatalf("ACP graph patch without token = %d: %s", resp.Code, resp.Body.String())
	}

	// Deleting the ACP provider.
	resp = f.authRequest(http.MethodDelete, "/config/resources/provider/acp?baseRevision="+revision, nil, "")
	if resp.Code != http.StatusForbidden || !strings.Contains(resp.Body.String(), "acp_auth_not_configured") {
		t.Fatalf("ACP provider delete without token = %d: %s", resp.Code, resp.Body.String())
	}

	// Importing a configuration that carries an ACP provider.
	importYAML := `mode: Transform
providers:
  imported-agent:
    protocol: acp
    acp:
      runner_id: runner-1
      address: 127.0.0.1:9
      profile_id: profile-1
models:
  imported-model:
    display_name: Imported Model
routes:
  imported-model:
    provider: imported-agent
    model: imported-model
`
	resp = f.authRequest(http.MethodPost, "/config/import", map[string]string{"yaml": importYAML}, "")
	if resp.Code != http.StatusForbidden || !strings.Contains(resp.Body.String(), "acp_auth_not_configured") {
		t.Fatalf("ACP import without token = %d: %s", resp.Code, resp.Body.String())
	}

	// Applying staged changes that touch the ACP provider.
	if resp := f.authRequest(http.MethodPut, "/providers/acp", map[string]any{
		"protocol": "acp",
	}, ""); resp.Code != http.StatusAccepted {
		t.Fatalf("stage provider change = %d: %s", resp.Code, resp.Body.String())
	}
	resp = f.authRequest(http.MethodPost, "/changes/apply", nil, "")
	if resp.Code != http.StatusForbidden || !strings.Contains(resp.Body.String(), "acp_auth_not_configured") {
		t.Fatalf("apply of ACP-touching changes without token = %d: %s", resp.Code, resp.Body.String())
	}
	// Clean up so later assertions start from an unmodified graph.
	if resp := f.authRequest(http.MethodPost, "/changes/discard", nil, ""); resp.Code != http.StatusOK {
		t.Fatalf("discard = %d: %s", resp.Code, resp.Body.String())
	}

	// A non-ACP edit keeps the ordinary graph behavior (no extra guard).
	resp = f.authRequest(http.MethodPatch, "/config/graph", map[string]any{
		"baseRevision": revision,
		"changes":      []map[string]any{{"kind": "model", "id": "gpt-4o", "field": "display_name", "value": "GPT-4o"}},
	}, "")
	if resp.Code == http.StatusForbidden {
		t.Fatalf("non-ACP graph patch was denied by the ACP guard: %s", resp.Body.String())
	}
}

func TestACPGraphDeleteProviderHandsReferenceToPendingRevocation(t *testing.T) {
	fake := newFakeACPRunner()
	f := enrollACPFixture(t, fake)

	revision, err := f.store.CurrentRevision()
	if err != nil {
		t.Fatalf("CurrentRevision: %v", err)
	}
	// Deleting the provider through the generic graph surface must clear the
	// reference AND hand the removed credential to the durable
	// pending-revocation machinery (retried immediately with the before-edit
	// runner coordinates).
	resp := f.authRequest(http.MethodDelete, "/config/resources/provider/acp?baseRevision="+revision, nil, acpAuthHeader)
	if resp.Code != http.StatusOK {
		t.Fatalf("delete ACP provider = %d: %s", resp.Code, resp.Body.String())
	}
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if _, exists := cfg.ProviderDefs["acp"]; exists {
		t.Fatal("ACP provider survived the delete")
	}
	revokes := fake.revokeRequests()
	if len(revokes) != 1 || revokes[0].InstanceID != "acp" || revokes[0].Version != 1 {
		t.Fatalf("delete revokes = %+v, want the removed reference revoked at its runner", revokes)
	}
	if pending := listPendingRevocations(t, f); len(pending) != 0 {
		t.Fatalf("pending revocations after a completed retry = %+v, want none", pending)
	}
}

func TestACPGraphPatchRemovingReferenceRecordsPendingRevocation(t *testing.T) {
	fake := newFakeACPRunner()
	f := enrollACPFixture(t, fake)

	// A runner outage during the follow-up must leave the durable row.
	fake.mu.Lock()
	fake.revokeErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "runner down"}
	fake.mu.Unlock()

	revision, err := f.store.CurrentRevision()
	if err != nil {
		t.Fatalf("CurrentRevision: %v", err)
	}
	resp := f.authRequest(http.MethodPatch, "/config/graph", map[string]any{
		"baseRevision": revision,
		"changes": []map[string]any{{
			"kind": "provider", "id": "acp", "field": "acp",
			// The replacement ACP block drops the credential reference.
			"value": map[string]any{"runner_id": "runner-1", "address": "127.0.0.1:9", "profile_id": "profile-1"},
		}},
	}, acpAuthHeader)
	if resp.Code != http.StatusOK {
		t.Fatalf("patch removing the ACP reference = %d: %s", resp.Code, resp.Body.String())
	}
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if acp := cfg.ProviderDefs["acp"].ACP; acp.CredentialInstance != "" || acp.CredentialVersion != 0 {
		t.Fatalf("patch left the credential reference in place: %+v", acp)
	}
	pending := listPendingRevocations(t, f)
	if len(pending) != 1 || pending[0].InstanceID != "acp" || pending[0].Version != 1 || pending[0].RunnerID != "runner-1" {
		t.Fatalf("pending revocations = %+v, want runner-1/acp version 1", pending)
	}

	// The runner answering again lets the next reconcile finish it.
	fake.mu.Lock()
	fake.revokeErr = nil
	fake.mu.Unlock()
	if resp := f.authRequest(http.MethodPost, "/acp/reconcile", nil, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("reconcile = %d: %s", resp.Code, resp.Body.String())
	}
	if pending := listPendingRevocations(t, f); len(pending) != 0 {
		t.Fatalf("pending revocations after retry = %+v, want none", pending)
	}
}

// ----------------------------------------------------------------------------
// Retryable startup recovery
// ----------------------------------------------------------------------------

func TestACPStartupReconcileRetriesTransientRunnerFailures(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)
	router := NewRouter(f.store, f.rt, nil, nil, &testServer{rt: f.rt}, acpFactory(fake), WithACPStartupRetryBackoff(10*time.Millisecond))

	// The runner is briefly unavailable: startup recovery must keep retrying
	// instead of giving up after one attempt.
	fake.mu.Lock()
	fake.reconcileErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "runner starting"}
	fake.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	router.ReconcileACPAtStartup(ctx)
	if attempts := len(fake.reconcileRequests()); attempts < 2 {
		t.Fatalf("startup reconcile attempts = %d, want retries while the runner is down", attempts)
	}

	// Once the runner answers, a later startup sweep converges.
	fake.mu.Lock()
	fake.reconcileErr = nil
	fake.mu.Unlock()
	router.ReconcileACPAtStartup(context.Background())
	if attempts := len(fake.reconcileRequests()); attempts < 2 {
		t.Fatalf("startup reconcile did not run after recovery: %d attempts total", attempts)
	}
}
