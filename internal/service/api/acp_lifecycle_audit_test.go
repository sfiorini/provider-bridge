// Tests for the second independent ACP lifecycle audit (of commit 38a6cf2):
// atomic revocation intent with recoverable runner transport, already-gone
// revoked generations and bounded retries, serialization of classification
// and commit across every ACP-changing path (staged imports and offer
// mutations included), revision pinning before the provider load with a full
// connection/profile/credential identity compare, refusal never counting as
// authentication success, standalone discovery disappearance flags and
// explicit-zero pricing.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"providerbridge/internal/acprunner"
	"providerbridge/internal/config"
	"providerbridge/internal/service/runtime"
	"providerbridge/internal/service/store"
)

func operationalStore(t *testing.T, f *testFixture) store.OperationalStateStore {
	t.Helper()
	ops, ok := f.store.(store.OperationalStateStore)
	if !ok {
		t.Fatalf("the test store does not persist operational state")
	}
	return ops
}

func pendingRevocationRows(t *testing.T, f *testFixture) []store.OperationalStateRow {
	t.Helper()
	rows, err := operationalStore(t, f).LoadOperationalStates(context.Background())
	if err != nil {
		t.Fatalf("load operational states: %v", err)
	}
	out := make([]store.OperationalStateRow, 0)
	for _, row := range rows {
		if row.Kind == acpPendingRevocationKind {
			out = append(out, row)
		}
	}
	return out
}

// ----------------------------------------------------------------------------
// Atomic revocation intent and recoverable runner transport
// ----------------------------------------------------------------------------

// TestACPGraphWriteRecordsRevocationIntentAtomically proves the store-level
// invariant: ANY graph write that removes a credential reference records the
// durable pending revocation - with the recoverable runner transport - inside
// the same transaction. No handler follow-up runs here, so a process crash
// immediately after the commit could not lose the intent.
func TestACPGraphWriteRecordsRevocationIntentAtomically(t *testing.T) {
	fake := newFakeACPRunner()
	f := enrollACPFixture(t, fake)

	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	delete(cfg.ProviderDefs, "acp")
	revision, err := f.store.CurrentRevision()
	if err != nil {
		t.Fatalf("CurrentRevision: %v", err)
	}
	if _, err := f.store.SaveConfigIfRevision(context.Background(), cfg, revision); err != nil {
		t.Fatalf("SaveConfigIfRevision: %v", err)
	}

	rows := pendingRevocationRows(t, f)
	if len(rows) != 1 {
		t.Fatalf("pending revocation rows = %+v, want exactly the removed reference", rows)
	}
	target, ok := parseACPRevocationKey(rows[0].ScopeKey)
	if !ok || target.RunnerID != "runner-1" || target.InstanceID != "acp" || target.Version != 1 {
		t.Fatalf("pending revocation target = %+v", target)
	}
	transport, err := decodeACPTransport(rows[0].Metadata)
	if err != nil {
		t.Fatalf("recorded transport: %v", err)
	}
	if transport.Address != "127.0.0.1:9" || transport.RunnerID != "runner-1" || transport.ProfileID != "profile-1" {
		t.Fatalf("recorded transport = %+v, want the runner coordinates the credential lived at", transport)
	}
	// The runner was never contacted: the intent is purely durable so far.
	if revokes := fake.revokeRequests(); len(revokes) != 0 {
		t.Fatalf("graph write alone issued runner revokes: %+v", revokes)
	}
}

// TestACPPendingRevocationRecoversTransportAcrossRestart deletes the LAST
// provider of a runner while the runner is unreachable, then simulates a
// bridge restart: startup reconcile must dial the runner with the transport
// recorded in the pending-revocation row (the fresh graph has no provider
// left to read it from) and finish the revocation.
func TestACPPendingRevocationRecoversTransportAcrossRestart(t *testing.T) {
	fake := newFakeACPRunner()
	f := enrollACPFixture(t, fake)

	fake.mu.Lock()
	fake.revokeErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "runner down"}
	fake.mu.Unlock()
	revision, err := f.store.CurrentRevision()
	if err != nil {
		t.Fatalf("CurrentRevision: %v", err)
	}
	resp := f.authRequest(http.MethodDelete, "/config/resources/provider/acp?baseRevision="+revision, nil, acpAuthHeader)
	if resp.Code != http.StatusOK {
		t.Fatalf("delete the last ACP provider = %d: %s", resp.Code, resp.Body.String())
	}
	rows := pendingRevocationRows(t, f)
	if len(rows) != 1 {
		t.Fatalf("pending revocation rows after the failed follow-up = %+v, want the durable row", rows)
	}

	// Simulate the crash/restart: a brand-new router over the same store,
	// with a dial capture so the recorded transport can be asserted.
	fake.mu.Lock()
	fake.revokeErr = nil
	fake.mu.Unlock()
	restartedDials := &capturedDials{}
	dialCapture := WithACPRunnerFactory(func(ctx context.Context, acp config.ACPProviderConfig) (ACPRunner, error) {
		restartedDials.mu.Lock()
		restartedDials.dials = append(restartedDials.dials, acp)
		restartedDials.mu.Unlock()
		return fake, nil
	})
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	restartedRuntime := runtime.NewRuntime(*cfg, nil, nil)
	restarted := NewRouter(f.store, restartedRuntime, nil, nil, &testServer{rt: restartedRuntime}, dialCapture)
	restarted.ReconcileACPAtStartup(context.Background())

	revokes := fake.revokeRequests()
	if len(revokes) != 1 || revokes[0].InstanceID != "acp" || revokes[0].Version != 1 {
		t.Fatalf("startup revokes = %+v, want the durable pending revocation retried at the deleted provider's runner", revokes)
	}
	dials := restartedDials.snapshot()
	if len(dials) == 0 || dials[0].Address != "127.0.0.1:9" || dials[0].RunnerID != "runner-1" {
		t.Fatalf("startup dials = %+v, want the transport recorded with the pending revocation (127.0.0.1:9)", dials)
	}
	if rows := pendingRevocationRows(t, f); len(rows) != 0 {
		t.Fatalf("pending revocation rows after recovery = %+v, want none", rows)
	}
}

// Only the verified lifecycle may replace a generation and let Bind drain leases.
func TestACPRotationDoesNotRecordPendingRevocation(t *testing.T) {
	fake := newFakeACPRunner()
	f := enrollACPFixture(t, fake)
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatal(err)
	}
	cfg.ProviderDefs["acp"].ACP.CredentialVersion++
	revision, err := f.store.CurrentRevision()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.store.SaveConfigIfRevision(context.Background(), cfg, revision); err == nil {
		t.Fatal("generic store write replaced a credential generation")
	}
	resp := f.authRequest(http.MethodPost, "/acp/providers/acp/rotate", map[string]any{"secret": "replacement", "auth_method": "api-key"}, acpAuthHeader)
	if resp.Code != http.StatusOK {
		t.Fatalf("verified rotation = %d: %s", resp.Code, resp.Body.String())
	}
	if rows := pendingRevocationRows(t, f); len(rows) != 0 {
		t.Fatalf("authorized rotation created revocation intents: %+v", rows)
	}
	if binds := fake.bindRequests(); len(binds) != 2 || binds[1].Version != 2 {
		t.Fatalf("authorized rotation did not bind version 2: %+v", binds)
	}
}

// ----------------------------------------------------------------------------
// Already-gone generations and bounded retries
// ----------------------------------------------------------------------------

// TestACPPendingRevocationTreatsAlreadyGoneGenerationAsComplete: a revoke
// that answers not_found (the generation was already revoked, collected by a
// runner reconcile, or unknown to a rebuilt runner) completes the intent
// instead of retrying forever.
func TestACPPendingRevocationTreatsAlreadyGoneGenerationAsComplete(t *testing.T) {
	fake := newFakeACPRunner()
	f := enrollACPFixture(t, fake)

	fake.mu.Lock()
	fake.revokeErr = &acprunner.Error{Code: acprunner.CodeNotFound, Message: "credential not found"}
	fake.mu.Unlock()
	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/revoke", map[string]any{}, acpAuthHeader); resp.Code != http.StatusOK {
		// The revoke handler clears the reference in the graph; the
		// already-gone answer is a completed revocation, not a failure.
		t.Fatalf("revoke of an already-gone generation = %d: %s", resp.Code, resp.Body.String())
	}
	if rows := pendingRevocationRows(t, f); len(rows) != 0 {
		t.Fatalf("already-gone revocation left pending rows = %+v", rows)
	}
}

// TestACPPendingRevocationNotRetriedWhenAlreadyGone retries a durable row
// whose generation vanished at the runner: reconcile must clear it.
func TestACPPendingRevocationNotRetriedWhenAlreadyGone(t *testing.T) {
	fake := newFakeACPRunner()
	f := enrollACPFixture(t, fake)

	fake.mu.Lock()
	fake.revokeErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "runner down"}
	fake.mu.Unlock()
	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/revoke", map[string]any{}, acpAuthHeader); resp.Code != http.StatusBadGateway {
		t.Fatalf("revoke with runner down = %d: %s", resp.Code, resp.Body.String())
	}
	if rows := pendingRevocationRows(t, f); len(rows) != 1 {
		t.Fatalf("pending revocation rows = %+v, want one durable row", rows)
	}

	fake.mu.Lock()
	fake.revokeErr = &acprunner.Error{Code: acprunner.CodeNotFound, Message: "credential not found"}
	fake.mu.Unlock()
	if resp := f.authRequest(http.MethodPost, "/acp/reconcile", nil, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("reconcile = %d: %s", resp.Code, resp.Body.String())
	}
	if rows := pendingRevocationRows(t, f); len(rows) != 0 {
		t.Fatalf("already-gone pending revocation survived reconcile: %+v", rows)
	}
}

// TestACPPendingRevocationAutoRetryBudgetIsBounded: past the automatic retry
// budget a durable row stops triggering runner revokes (it stays listed for
// the administrator) instead of dialing forever.
func TestACPPendingRevocationAutoRetryBudgetIsBounded(t *testing.T) {
	fake := newFakeACPRunner()
	f := enrollACPFixture(t, fake)

	fake.mu.Lock()
	fake.revokeErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "runner down"}
	fake.mu.Unlock()
	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/revoke", map[string]any{}, acpAuthHeader); resp.Code != http.StatusBadGateway {
		t.Fatalf("revoke with runner down = %d: %s", resp.Code, resp.Body.String())
	}
	// Push the row past the automatic budget.
	ops := operationalStore(t, f)
	row := pendingRevocationRows(t, f)[0]
	row.FailureCount = acpRevocationAutoAttemptLimit
	if err := ops.UpsertOperationalState(context.Background(), row); err != nil {
		t.Fatalf("seed attempt counter: %v", err)
	}

	if resp := f.authRequest(http.MethodPost, "/acp/reconcile", nil, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("reconcile = %d: %s", resp.Code, resp.Body.String())
	}
	if revokes := fake.revokeRequests(); len(revokes) != 0 {
		t.Fatalf("reconcile retried a row past its automatic retry budget: %+v", revokes)
	}
	// The row stays durable and listed so an administrator can act on it.
	pending := listPendingRevocations(t, f)
	if len(pending) != 1 || pending[0].Attempts != acpRevocationAutoAttemptLimit || !pending[0].Exhausted {
		t.Fatalf("budget-exhausted row = %+v, want it listed with its attempt count", pending)
	}
	// The metadata must have survived the counter upserts: the row is still
	// recoverable once the runner is fixed.
	if rows := pendingRevocationRows(t, f); len(rows) != 1 {
		t.Fatalf("rows = %+v", rows)
	} else if _, err := decodeACPTransport(rows[0].Metadata); err != nil {
		t.Fatalf("budget-exhausted row lost its runner transport: %v", err)
	}
}

// TestACPStartupReconcileRetriesFailedRecoveryBinds: an interrupted bind
// (committed reference still staged at the runner) that fails during startup
// reconcile is retried within the same bounded budget as every other
// recoverable failure, and converges once the runner accepts it.
func TestACPStartupReconcileRetriesFailedRecoveryBinds(t *testing.T) {
	fake := newFakeACPRunner()
	f := enrollACPFixture(t, fake)

	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	acp := cfg.ProviderDefs["acp"].ACP
	// The runner reports the committed version as a retained stage (an
	// interrupted bind) and refuses the recovery bind at first.
	fake.mu.Lock()
	fake.reconcileResult = acprunner.ReconcileResponse{
		ReconcileResult: acprunner.ReconcileResult{
			Retained: []acprunner.CredentialInfo{{
				InstanceID:    acp.CredentialInstance,
				Version:       acp.CredentialVersion,
				State:         "staged",
				ProfileID:     acp.ProfileID,
				GraphRevision: acp.CredentialRevision,
				StageID:       "stage-1",
			}},
		},
	}
	fake.bindErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "runner busy"}
	fake.mu.Unlock()

	router := NewRouter(f.store, f.rt, nil, nil, &testServer{rt: f.rt}, acpFactory(fake), WithACPStartupRetryBackoff(10*time.Millisecond))
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	router.ReconcileACPAtStartup(ctx)
	if attempts := len(fake.reconcileRequests()); attempts < 2 {
		t.Fatalf("startup bind recovery attempts = %d, want bounded retries while the bind fails", attempts)
	}

	// Once the runner accepts the bind, a later sweep converges.
	fake.mu.Lock()
	fake.bindErr = nil
	fake.mu.Unlock()
	router.ReconcileACPAtStartup(context.Background())
	binds := fake.bindRequests()
	if len(binds) == 0 || binds[len(binds)-1].InstanceID != acp.CredentialInstance || binds[len(binds)-1].Version != acp.CredentialVersion {
		t.Fatalf("recovery binds = %+v, want the committed reference bound after retry", binds)
	}
}

// ----------------------------------------------------------------------------
// Serialization across every ACP-changing path
// ----------------------------------------------------------------------------

// TestACPOfferStagingOnACPProviderRequiresManagementToken: the offer staging
// endpoints are ACP-changing paths - staging an offer change on an ACP
// provider fails closed without a management token, and the staged row
// applies through the ACP-guarded apply path when authenticated.
func TestACPOfferStagingOnACPProviderRequiresManagementToken(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixtureWithoutToken(t, fake)

	for method, path := range map[string]string{
		http.MethodPost:   "/providers/acp/offers",
		http.MethodPatch:  "/providers/acp/offers/some-model",
		http.MethodDelete: "/providers/acp/offers/some-model",
	} {
		var body any
		if method == http.MethodPost {
			body = map[string]any{"model": "some-model"}
		} else {
			body = map[string]any{}
		}
		resp := f.authRequest(method, path, body, "")
		if resp.Code != http.StatusForbidden || !strings.Contains(resp.Body.String(), "acp_auth_not_configured") {
			t.Fatalf("%s offer on ACP provider without token = %d: %s", method, resp.Code, resp.Body.String())
		}
	}

	// Even an authenticated batch must go through exact option verification
	// before its ACP offer can commit.
	authed := newACPFakeFixture(t, fake)
	if resp := authed.authRequest(http.MethodPut, "/models/some-model", map[string]any{
		"display_name": "Some Model",
	}, acpAuthHeader); resp.Code != http.StatusOK && resp.Code != http.StatusAccepted {
		t.Fatalf("stage model = %d: %s", resp.Code, resp.Body.String())
	}
	if resp := authed.authRequest(http.MethodPost, "/changes/apply", nil, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("apply model change = %d: %s", resp.Code, resp.Body.String())
	}
	resp := authed.authRequest(http.MethodPost, "/providers/acp/offers", map[string]any{
		"model": "some-model", "upstream_name": "vendor/model-a", "input_price": 1.0,
	}, acpAuthHeader)
	if resp.Code != http.StatusAccepted {
		t.Fatalf("stage offer on ACP provider = %d: %s", resp.Code, resp.Body.String())
	}
	resp = authed.authRequest(http.MethodPost, "/changes/apply", nil, acpAuthHeader)
	if resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "model_selection_not_verified") {
		t.Fatalf("apply unverified ACP offer = %d: %s", resp.Code, resp.Body.String())
	}
	cfg, err := authed.store.LoadAll()
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := cfg.ProviderDefs["acp"].Offer("some-model"); exists {
		t.Fatal("unverified ACP offer was installed")
	}
}

// TestACPGenericOfferResourceChangesOnACPProviderAreGuarded: creating or
// deleting a provider_offer through the generic graph resource surface on an
// ACP provider must meet the ACP authentication rule.
func TestACPGenericOfferResourceChangesOnACPProviderAreGuarded(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixtureWithoutToken(t, fake)
	revision, err := f.store.CurrentRevision()
	if err != nil {
		t.Fatalf("CurrentRevision: %v", err)
	}

	// Creating a provider_offer through the generic resource surface on an
	// ACP provider is an ACP-changing path: it must fail closed without a
	// management token. (The id rides in the request body on this route.)
	resp := f.authRequest(http.MethodPost, "/config/resources/provider_offer", map[string]any{
		"baseRevision": revision,
		"id":           "acp/vendor/guarded-model",
		"value":        map[string]any{"upstream_name": "vendor/model-a"},
	}, "")
	if resp.Code != http.StatusForbidden || !strings.Contains(resp.Body.String(), "acp_auth_not_configured") {
		t.Fatalf("create provider_offer on ACP provider without token = %d: %s", resp.Code, resp.Body.String())
	}
	// A graph patch carrying a provider_offer operation on an ACP provider
	// is classified as touching ACP as well.
	resp = f.authRequest(http.MethodPatch, "/config/graph", map[string]any{
		"baseRevision": revision,
		"changes":      []map[string]any{{"kind": "provider_offer", "id": "acp/vendor/guarded-model", "value": map[string]any{"upstream_name": "vendor/model-a"}}},
	}, "")
	if resp.Code != http.StatusForbidden || !strings.Contains(resp.Body.String(), "acp_auth_not_configured") {
		t.Fatalf("graph patch with a provider_offer op on an ACP provider without token = %d: %s", resp.Code, resp.Body.String())
	}
}

// TestACPLifecycleAndGraphEditsSerialize is a race-detector smoke test: ACP
// lifecycle operations (rotation) and ACP-touching graph edits run
// concurrently; the lifecycle lock plus the store CAS must keep the graph
// consistent without panics or lost rows.
func TestACPLifecycleAndGraphEditsSerialize(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)
	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "secret",
	}, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("enroll = %d: %s", resp.Code, resp.Body.String())
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	rotationFailures := 0
	var failuresMu sync.Mutex
	for worker := 0; worker < 2; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 3; i++ {
				select {
				case <-stop:
					return
				default:
				}
				resp := f.authRequest(http.MethodPost, "/acp/providers/acp/rotate", map[string]any{
					"auth_method": "api-key", "secret": fmt.Sprintf("secret-%d-%d", worker, i),
				}, acpAuthHeader)
				// Rotation races legitimately: a conflicting revision is a
				// clean 409; anything else is a serialization failure.
				if resp.Code != http.StatusOK && resp.Code != http.StatusConflict && resp.Code != http.StatusBadGateway {
					failuresMu.Lock()
					rotationFailures++
					failuresMu.Unlock()
				}
			}
		}(worker)
	}
	for worker := 0; worker < 2; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 3; i++ {
				select {
				case <-stop:
					return
				default:
				}
				revision, err := f.store.CurrentRevision()
				if err != nil {
					t.Errorf("CurrentRevision: %v", err)
					return
				}
				resp := f.authRequest(http.MethodPatch, "/config/graph", map[string]any{
					"baseRevision": revision,
					"changes":      []map[string]any{{"kind": "model", "id": "gpt-4o", "field": "display_name", "value": fmt.Sprintf("Smoke %d-%d", worker, i)}},
				}, acpAuthHeader)
				if resp.Code != http.StatusOK && resp.Code != http.StatusConflict {
					t.Errorf("graph patch = %d: %s", resp.Code, resp.Body.String())
				}
			}
		}(worker)
	}
	wg.Wait()
	close(stop)

	if rotationFailures != 0 {
		t.Fatalf("%d rotations failed outside the clean conflict paths", rotationFailures)
	}
	// The graph must still load and its revision parse.
	revision, err := f.store.CurrentRevision()
	if err != nil {
		t.Fatalf("CurrentRevision after concurrency: %v", err)
	}
	if _, err := strconv.ParseUint(revision, 10, 64); err != nil {
		t.Fatalf("revision %q is not a decimal revision: %v", revision, err)
	}
	if _, err := f.store.LoadAll(); err != nil {
		t.Fatalf("LoadAll after concurrency: %v", err)
	}
}

// ----------------------------------------------------------------------------
// Revision pinning and the full identity compare
// ----------------------------------------------------------------------------

// TestACPCredentialIdentityMatchesFullConnection is the unit contract of the
// pinned identity: an operation verified against one set of runner
// coordinates must refuse to commit against any other - a moved runner,
// changed transport, changed profile or changed credential.
func TestACPCredentialIdentityMatchesFullConnection(t *testing.T) {
	pinned := acpCredentialIdentityOf(config.ACPProviderConfig{
		RunnerID:           "runner-1",
		Address:            "10.0.0.1:38441",
		ServerName:         "acp-runner",
		CAFile:             "/ca.pem",
		CertFile:           "/bridge.crt",
		KeyFile:            "/bridge.key",
		BridgeID:           "provider-bridge",
		ProfileID:          "opencode",
		CredentialInstance: "inst-1",
		CredentialVersion:  4,
		CredentialRevision: 9,
	})
	same := pinned
	if err := pinned.matches(&config.ACPProviderConfig{
		RunnerID:           "runner-1",
		Address:            "10.0.0.1:38441",
		ServerName:         "acp-runner",
		CAFile:             "/ca.pem",
		CertFile:           "/bridge.crt",
		KeyFile:            "/bridge.key",
		BridgeID:           "provider-bridge",
		ProfileID:          "opencode",
		CredentialInstance: "inst-1",
		CredentialVersion:  4,
		CredentialRevision: 9,
	}); err != nil {
		t.Fatalf("identical definition must match: %v", err)
	}
	_ = same
	mutations := map[string]func(*config.ACPProviderConfig){
		"runner":      func(c *config.ACPProviderConfig) { c.RunnerID = "runner-2" },
		"address":     func(c *config.ACPProviderConfig) { c.Address = "10.0.0.2:38441" },
		"server name": func(c *config.ACPProviderConfig) { c.ServerName = "other-runner" },
		"ca file":     func(c *config.ACPProviderConfig) { c.CAFile = "/other-ca.pem" },
		"cert file":   func(c *config.ACPProviderConfig) { c.CertFile = "/other.crt" },
		"key file":    func(c *config.ACPProviderConfig) { c.KeyFile = "/other.key" },
		"bridge id":   func(c *config.ACPProviderConfig) { c.BridgeID = "other-bridge" },
		"profile":     func(c *config.ACPProviderConfig) { c.ProfileID = "other-profile" },
		"instance":    func(c *config.ACPProviderConfig) { c.CredentialInstance = "inst-2" },
		"version":     func(c *config.ACPProviderConfig) { c.CredentialVersion = 5 },
		"revision":    func(c *config.ACPProviderConfig) { c.CredentialRevision = 10 },
	}
	for name, mutate := range mutations {
		fresh := config.ACPProviderConfig{
			RunnerID:           "runner-1",
			Address:            "10.0.0.1:38441",
			ServerName:         "acp-runner",
			CAFile:             "/ca.pem",
			CertFile:           "/bridge.crt",
			KeyFile:            "/bridge.key",
			BridgeID:           "provider-bridge",
			ProfileID:          "opencode",
			CredentialInstance: "inst-1",
			CredentialVersion:  4,
			CredentialRevision: 9,
		}
		mutate(&fresh)
		if err := pinned.matches(&fresh); err == nil {
			t.Fatalf("a changed %s must fail the identity compare", name)
		}
	}
	if err := pinned.matches(nil); err == nil {
		t.Fatal("a missing definition must fail the identity compare")
	}
}

// TestACPOfferRefusesWhenTransportChangedDuringProbe: a concurrent edit that
// moves the provider to different runner coordinates during the offer probe
// must prevent the offer from being enabled under the old coordinates.
func TestACPOfferRefusesWhenTransportChangedDuringProbe(t *testing.T) {
	fake := newFakeACPRunner()
	f := enrollACPFixture(t, fake)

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
		def := cfg.ProviderDefs["acp"]
		def.ACP.Address = "10.0.0.99:1"
		cfg.ProviderDefs["acp"] = def
		if _, err := f.store.SaveConfig(context.Background(), cfg); err != nil {
			t.Errorf("SaveConfig during probe: %v", err)
		}
	}
	fake.mu.Unlock()
	resp := f.authRequest(http.MethodPost, "/acp/providers/acp/offers", map[string]any{
		"model_option": "vendor/model-a", "slug": "acp-fast",
	}, acpAuthHeader)
	if resp.Code != http.StatusConflict {
		t.Fatalf("offer after a transport change during the probe = %d, want 409: %s", resp.Code, resp.Body.String())
	}
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if _, exists := cfg.Models["acp-fast"]; exists {
		t.Fatal("an offer was enabled under coordinates it was never verified at")
	}
}

// ----------------------------------------------------------------------------
// Standalone discovery disappearance and explicit-zero pricing
// ----------------------------------------------------------------------------

// TestACPStandaloneProbeFlagsDisappearedOffers: the standalone runner probe
// (the discovery surface) reports offers whose upstream option the profile no
// longer advertises, not only the enroll/rotate responses.
func TestACPStandaloneProbeFlagsDisappearedOffers(t *testing.T) {
	fake := newFakeACPRunner()
	f := newFixtureWithOptions(t, fixtureOptions{
		mutateConfig: func(cfg *config.Config) {
			cfg.AuthToken = acpTestToken
			cfg.ProviderDefs["acp"] = config.ProviderDef{
				Protocol: config.ProtocolACP,
				ACP: &config.ACPProviderConfig{
					RunnerID: "runner-1", Address: "127.0.0.1:9", ProfileID: "profile-1",
				},
				Offers: []config.OfferEntry{{Model: "gone", UpstreamName: "vendor/model-gone"}},
			}
			cfg.Models["gone"] = config.ModelDef{DisplayName: "Gone"}
		},
		routerOptions: []RouterOption{acpFactory(fake)},
	})

	resp := f.authRequest(http.MethodPost, "/acp/runners/runner-1/probe", map[string]any{}, acpAuthHeader)
	if resp.Code != http.StatusOK {
		t.Fatalf("standalone probe = %d: %s", resp.Code, resp.Body.String())
	}
	var body struct {
		Disappeared []string `json:"disappeared"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode probe response: %v", err)
	}
	if len(body.Disappeared) != 1 || body.Disappeared[0] != "vendor/model-gone" {
		t.Fatalf("standalone discovery disappeared = %v, want [vendor/model-gone]", body.Disappeared)
	}
}

// TestACPOfferExplicitZeroPriceIsApplied: an explicit price of zero is a real
// price (a free model), not "not supplied" - it must overwrite a saved price,
// while omitted prices keep their saved values.
func TestACPOfferExplicitZeroPriceIsApplied(t *testing.T) {
	fake := newFakeACPRunner()
	f := enrollACPFixture(t, fake)

	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/offers", map[string]any{
		"model_option": "vendor/model-a", "slug": "acp-fast", "input_price": 1.5, "output_price": 2.5,
	}, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("enable offer = %d: %s", resp.Code, resp.Body.String())
	}
	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/offers", map[string]any{
		"model_option": "vendor/model-a", "slug": "acp-fast", "input_price": 0,
	}, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("re-enable offer with an explicit zero input price = %d: %s", resp.Code, resp.Body.String())
	}
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	def := cfg.ProviderDefs["acp"]
	if len(def.Offers) != 1 {
		t.Fatalf("offers = %+v", def.Offers)
	}
	pricing := def.Offers[0].Pricing
	if pricing.InputPrice != 0 {
		t.Fatalf("explicit zero input price was not applied: %+v", pricing)
	}
	if pricing.OutputPrice != 2.5 {
		t.Fatalf("omitted output price was wiped: %+v", pricing)
	}
}

func acpSeedReference(address, instance string, version, revision uint64) config.ProviderDef {
	return config.ProviderDef{
		Protocol: config.ProtocolACP,
		Managed:  true,
		ACP: &config.ACPProviderConfig{
			RunnerID: "runner-1", Address: address, ProfileID: "profile-1",
			CredentialInstance: instance, CredentialVersion: version, CredentialRevision: revision,
		},
	}
}

func TestACPLifecycleRejectsSharedInstanceBeforeDial(t *testing.T) {
	fake := newFakeACPRunner()
	dials := 0
	f := newFixtureWithOptions(t, fixtureOptions{
		mutateConfig: func(cfg *config.Config) {
			cfg.AuthToken = acpTestToken
			cfg.ProviderDefs["acp"] = acpSeedReference("127.0.0.1:9", "shared", 1, 2)
			cfg.ProviderDefs["alias"] = acpSeedReference("127.0.0.1:10", "shared", 1, 2)
			// Bind also retires the prior version when refs point to
			// different generations of the same instance.
			cfg.ProviderDefs["other-version"] = acpSeedReference("127.0.0.1:10", "shared", 2, 3)
			for _, key := range []string{"acp", "alias", "other-version"} {
				acp := cfg.ProviderDefs[key].ACP
				acp.StoreID, acp.TrustAnchor = fake.storeID, fake.anchor
			}
		},
		routerOptions: []RouterOption{WithACPRunnerFactory(func(context.Context, config.ACPProviderConfig) (ACPRunner, error) {
			dials++
			return fake, nil
		})},
	})
	for _, call := range []struct {
		path string
		body map[string]any
	}{
		{"acp/revoke", nil},
		{"acp/rotate", map[string]any{"secret": "key", "auth_method": "api-key"}},
		{"other-version/rotate", map[string]any{"secret": "key", "auth_method": "api-key"}},
		{"acp/bind", map[string]any{"stage_id": "stage-1"}},
		{"new/enroll", map[string]any{"runner_id": "runner-1", "address": "127.0.0.1:11",
			"instance_id": "shared", "profile_id": "profile-1", "secret": "key", "auth_method": "api-key"}},
	} {
		if call.body == nil {
			call.body = map[string]any{}
		}
		resp := f.authRequest(http.MethodPost, "/acp/providers/"+call.path, call.body, acpAuthHeader)
		if resp.Code != http.StatusConflict || !strings.Contains(resp.Body.String(), "acp_credential_shared") {
			t.Fatalf("%s = %d: %s", call.path, resp.Code, resp.Body.String())
		}
	}
	if dials != 0 || len(pendingRevocationRows(t, f)) != 0 {
		t.Fatalf("rejected shared operations had side effects: %d dials", dials)
	}

	// Reconciliation retains both live generations but must refuse recovery
	// of a stage whose activation would retire another referenced generation.
	fake.reconcileResult.Retained = []acprunner.CredentialInfo{{
		InstanceID: "shared", Version: 2, GraphRevision: 3, ProfileID: "profile-1",
		State: "staged", StageID: "stage-2",
	}}
	resp := f.authRequest(http.MethodPost, "/acp/runners/runner-1/reconcile", nil, acpAuthHeader)
	if resp.Code != http.StatusOK || !strings.Contains(resp.Body.String(), errACPCredentialShared.Error()) ||
		len(fake.bindRequests()) != 0 {
		t.Fatalf("reconcile attempted an unsafe bind: %d %s", resp.Code, resp.Body.String())
	}
}

func TestACPAllLegacyRecoverySkipsReplacementStore(t *testing.T) {
	replacement := newFakeACPRunner()
	replacement.storeID = "replacement-store"
	// The replacement has its own staged credential with the exact same
	// instance, version, revision and profile as the unpinned graph reference.
	replacement.reconcileResult.Retained = []acprunner.CredentialInfo{{
		InstanceID: "legacy", Version: 1, GraphRevision: 2, ProfileID: "profile-1",
		State: "staged", StageID: "replacement-stage",
	}}
	dials := 0
	factory := WithACPRunnerFactory(func(context.Context, config.ACPProviderConfig) (ACPRunner, error) {
		dials++
		return replacement, nil
	})
	f := newFixtureWithOptions(t, fixtureOptions{
		mutateConfig: func(cfg *config.Config) {
			cfg.AuthToken = acpTestToken
			cfg.ProviderDefs["legacy"] = acpSeedReference("127.0.0.1:9", "legacy", 1, 2)
		},
		routerOptions: []RouterOption{factory},
	})
	before, err := f.store.CurrentRevision()
	if err != nil {
		t.Fatal(err)
	}

	resp := f.authRequest(http.MethodPost, "/acp/runners/runner-1/reconcile", nil, acpAuthHeader)
	router := NewRouter(f.store, f.rt, nil, nil, &testServer{rt: f.rt}, factory)
	router.ReconcileACPAtStartup(context.Background())
	if dials != 0 || len(replacement.reconcileRequests()) != 0 || len(replacement.bindRequests()) != 0 {
		t.Fatalf("legacy recovery contacted the replacement: %d dials, %+v reconciles, %+v binds",
			dials, replacement.reconcileRequests(), replacement.bindRequests())
	}
	if resp.Code != http.StatusOK {
		t.Fatalf("reconcile = %d: %s", resp.Code, resp.Body.String())
	}
	var report struct {
		Result acpReconcileOutcome `json:"result"`
	}
	f.decode(resp, &report)
	outcome := report.Result
	if len(outcome.References) != 0 || len(outcome.Unpinned) != 1 ||
		!strings.Contains(outcome.Unpinned[0], "re-enroll") {
		t.Fatalf("reconcile did not report the unpinned reference: %s", resp.Body.String())
	}
	if after, err := f.store.CurrentRevision(); err != nil || after != before {
		t.Fatalf("legacy recovery changed the graph revision: %s -> %s, %v", before, after, err)
	}
}

func TestACPRunnerIdentitySpansTransports(t *testing.T) {
	fake := newFakeACPRunner()
	ctx := context.Background()
	f := newFixtureWithOptions(t, fixtureOptions{
		mutateConfig: func(cfg *config.Config) {
			cfg.AuthToken = acpTestToken
			cfg.ProviderDefs["a"] = acpSeedReference("127.0.0.1:9", "shared", 1, 2)
			cfg.ProviderDefs["b"] = acpSeedReference("127.0.0.1:10", "shared", 1, 2)
			c := acpSeedReference("127.0.0.1:10", "different", 3, 4)
			c.ACP.StoreID, c.ACP.TrustAnchor = fake.storeID, fake.anchor
			cfg.ProviderDefs["c"] = c
			other := acpSeedReference("127.0.0.1:10", "different", 3, 5)
			other.ACP.RunnerID = "runner-2"
			cfg.ProviderDefs["d"] = other
		},
		routerOptions: []RouterOption{WithACPRunnerFactory(func(_ context.Context, acp config.ACPProviderConfig) (ACPRunner, error) {
			if acp.RunnerID != "runner-1" {
				t.Fatalf("dialed wrong identity: %+v", acp)
			}
			if acp.Address == "127.0.0.1:9" {
				return nil, errors.New("first transport unavailable")
			}
			return fake, nil
		})},
	})
	resp := f.authRequest(http.MethodPost, "/acp/runners/runner-1/reconcile", nil, acpAuthHeader)
	if resp.Code != http.StatusOK || strings.Contains(resp.Body.String(), "first transport unavailable") {
		t.Fatalf("reconcile = %d: %s", resp.Code, resp.Body.String())
	}
	requests := fake.reconcileRequests()
	// References are partitioned by the verified store proof: only the
	// pinned "different" reference is sent to the verified store. The legacy
	// unpinned "shared" references are reported instead of being authorized
	// at a store they do not prove.
	if len(requests) != 1 || len(requests[0].References) != 1 ||
		requests[0].References[0].InstanceID != "different" || requests[0].References[0].Version != 3 {
		t.Fatalf("reconcile did not send the partitioned identity references: %+v", requests)
	}
	if !strings.Contains(resp.Body.String(), "shared") {
		t.Fatalf("reconcile did not report the unpinned references: %s", resp.Body.String())
	}

	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatal(err)
	}
	cfg.ProviderDefs["a"].ACP.Address = "127.0.0.1:11"
	if _, err := f.store.SaveConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	delete(cfg.ProviderDefs, "a")
	if _, err := f.store.SaveConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if rows := pendingRevocationRows(t, f); len(rows) != 0 {
		t.Fatalf("address change or removal of one shared ref created intents: %+v", rows)
	}
	delete(cfg.ProviderDefs, "b")
	if _, err := f.store.SaveConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	rows := pendingRevocationRows(t, f)
	if len(rows) != 1 {
		t.Fatalf("removing the last ref created %d intents, want one", len(rows))
	}
	transport, err := decodeACPTransport(rows[0].Metadata)
	if err != nil || transport.Address != "127.0.0.1:10" || transport.RunnerID != "runner-1" {
		t.Fatalf("last reference's original dial transport was lost: %+v, %v", transport, err)
	}
	aliasTransport := transport
	aliasTransport.Address = "127.0.0.1:12"
	if aliasRow := acpRevocationRow(aliasTransport, "shared", 1, rows[0].Generation); aliasRow.ScopeKey != rows[0].ScopeKey {
		t.Fatal("revocation intent identity changed with the address")
	}

	resp = f.authRequest(http.MethodPost, "/acp/providers/c/revoke", map[string]any{}, acpAuthHeader)
	if resp.Code != http.StatusOK {
		t.Fatalf("distinct runner at same address incorrectly blocked revoke: %d %s", resp.Code, resp.Body.String())
	}
	cfg, err = f.store.LoadAll()
	if err != nil || cfg.ProviderDefs["d"].ACP.CredentialVersion != 3 {
		t.Fatalf("revocation changed the other runner's reference: %v", err)
	}
}

type acpReadFaultStore struct{ store.ConfigStore }

func (acpReadFaultStore) LoadAll() (*config.Config, error) {
	return nil, errors.New("injected graph read failure")
}

func TestACPLosingStageRetainedWhenGraphReadFails(t *testing.T) {
	f := newACPFakeFixture(t, newFakeACPRunner())
	r := f.handler.(*Router)
	r.store = acpReadFaultStore{r.store}
	fake := newFakeACPRunner()
	r.revokeLosingStage(context.Background(), fake, config.ACPProviderConfig{RunnerID: "runner-1"}, acprunner.CredentialInfo{InstanceID: "stage-instance", Version: 1})
	if revoked := fake.revokeRequests(); len(revoked) != 0 {
		t.Fatalf("revoked a stage without a successful graph read: %+v", revoked)
	}
}

type gatedACPBindBody struct {
	io.Reader
	started chan<- struct{}
	release <-chan struct{}
	once    sync.Once
}

func (b *gatedACPBindBody) Read(p []byte) (int, error) {
	b.once.Do(func() {
		close(b.started)
		<-b.release
	})
	return b.Reader.Read(p)
}

func TestACPManualBindReadsReferenceAfterRequestDecode(t *testing.T) {
	fake := newFakeACPRunner()
	f := enrollACPFixture(t, fake)
	started, release := make(chan struct{}), make(chan struct{})
	req := httptest.NewRequest(http.MethodPost, "/acp/providers/acp/bind", &gatedACPBindBody{
		Reader: strings.NewReader(`{"stage_id":"stage-1"}`), started: started, release: release,
	})
	req.Header.Set("Authorization", acpAuthHeader)
	resp := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.handler.ServeHTTP(resp, req)
	}()
	<-started
	revoke := f.authRequest(http.MethodPost, "/acp/providers/acp/revoke", map[string]any{}, acpAuthHeader)
	close(release)
	<-done
	if revoke.Code != http.StatusOK {
		t.Fatalf("concurrent revoke = %d: %s", revoke.Code, revoke.Body.String())
	}
	if resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "acp_not_staged") ||
		len(fake.bindRequests()) != 1 {
		t.Fatalf("manual bind used a removed reference: %d %s, binds %+v", resp.Code, resp.Body.String(), fake.bindRequests())
	}
}

func TestACPPendingOnlyRunnerDialFailureExhaustsBudget(t *testing.T) {
	f := enrollACPFixture(t, newFakeACPRunner())
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatal(err)
	}
	delete(cfg.ProviderDefs, "acp")
	if _, err := f.store.SaveConfig(context.Background(), cfg); err != nil {
		t.Fatal(err)
	}
	fake := newFakeACPRunner()
	online := false
	dials := 0
	rt := runtime.NewRuntime(*cfg, nil, nil)
	f.handler = NewRouter(f.store, rt, nil, nil, &testServer{rt: rt},
		WithACPRunnerFactory(func(_ context.Context, acp config.ACPProviderConfig) (ACPRunner, error) {
			dials++
			if acp.Address != "127.0.0.1:9" {
				t.Fatalf("dialed unexpected transport: %+v", acp)
			}
			if !online {
				return nil, &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "dial failed"}
			}
			return fake, nil
		}))
	for range acpRevocationAutoAttemptLimit + 2 {
		resp := f.authRequest(http.MethodPost, "/acp/runners/runner-1/reconcile", nil, acpAuthHeader)
		if resp.Code != http.StatusOK {
			t.Fatalf("pending-only reconcile = %d: %s", resp.Code, resp.Body.String())
		}
	}
	pending := listPendingRevocations(t, f)
	if dials != acpRevocationAutoAttemptLimit || len(pending) != 1 || !pending[0].Exhausted ||
		pending[0].Attempts != dials || !strings.Contains(pending[0].Reason, "dial failed") {
		t.Fatalf("after failed dial attempts: %d dials, pending %+v", dials, pending)
	}

	online = true
	resp := f.authRequest(http.MethodPost, "/acp/revocations/retry", map[string]any{"intent_id": pending[0].IntentID}, acpAuthHeader)
	if resp.Code != http.StatusOK || dials != acpRevocationAutoAttemptLimit+1 || len(fake.revokeRequests()) != 1 {
		t.Fatalf("manual retry = %d with %d dials and %+v revokes: %s", resp.Code, dials, fake.revokeRequests(), resp.Body.String())
	}
	if pending := listPendingRevocations(t, f); len(pending) != 0 {
		t.Fatalf("successful manual retry left intents: %+v", pending)
	}
}

func TestACPLegacyRevocationWithoutTransportStaysBlocked(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)
	// v3 had durable intents without endpoint information. The current
	// provider's runner ID alone can't prove the target's original endpoint.
	row := store.OperationalStateRow{
		ScopeKey: "acp_revocation:runner-1:retired:1", Kind: acpPendingRevocationKind,
		FailureCount: 2, Reason: "runner offline",
	}
	if err := operationalStore(t, f).UpsertOperationalState(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	resp := f.authRequest(http.MethodPost, "/acp/runners/runner-1/reconcile", nil, acpAuthHeader)
	if resp.Code != http.StatusOK || len(fake.revokeRequests()) != 0 {
		t.Fatalf("legacy reconcile = %d, revokes %+v: %s", resp.Code, fake.revokeRequests(), resp.Body.String())
	}
	pending := listPendingRevocations(t, f)
	if len(pending) != 1 || !pending[0].TransportMissing || pending[0].Attempts != 2 {
		t.Fatalf("legacy intent should remain blocked: %+v", pending)
	}
	resp = f.authRequest(http.MethodPost, "/acp/revocations/retry", map[string]any{"intent_id": row.ScopeKey}, acpAuthHeader)
	if resp.Code != http.StatusConflict || len(fake.revokeRequests()) != 0 {
		t.Fatalf("legacy manual retry = %d, revokes %+v: %s", resp.Code, fake.revokeRequests(), resp.Body.String())
	}
}

func TestACPReconcileRPCFailureDoesNotSkipPendingRevocation(t *testing.T) {
	fake := newFakeACPRunner()
	f := enrollACPFixture(t, fake)
	// Leave a separate pinned reference on this runner after revoking acp,
	// so the reference recovery RPC still runs.
	if resp := f.authRequest(http.MethodPost, "/acp/providers/other/enroll", map[string]any{
		"runner_id": "runner-1", "address": "127.0.0.1:9", "profile_id": "profile-1",
		"auth_method": "api-key", "secret": "other-secret",
	}, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("enroll other = %d: %s", resp.Code, resp.Body.String())
	}
	fake.revokeErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "revoke failed"}
	resp := f.authRequest(http.MethodPost, "/acp/providers/acp/revoke", map[string]any{}, acpAuthHeader)
	if resp.Code != http.StatusBadGateway {
		t.Fatalf("initial revoke = %d: %s", resp.Code, resp.Body.String())
	}
	fake.revokeErr = nil
	fake.reconcileErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "reconcile failed"}
	resp = f.authRequest(http.MethodPost, "/acp/runners/runner-1/reconcile", nil, acpAuthHeader)
	if resp.Code != http.StatusOK || !strings.Contains(resp.Body.String(), "reconcile failed") {
		t.Fatalf("reconcile = %d: %s", resp.Code, resp.Body.String())
	}
	if len(fake.revokeRequests()) != 1 || len(listPendingRevocations(t, f)) != 0 {
		t.Fatalf("reconcile RPC failure blocked the independent revocation: %+v", fake.revokeRequests())
	}
}

func TestACPGenericGraphRejectsUnverifiedOfferCreationAndReactivation(t *testing.T) {
	f := enrollACPFixture(t, newFakeACPRunner())
	revision := func() string {
		rev, err := f.store.CurrentRevision()
		if err != nil {
			t.Fatal(err)
		}
		return rev
	}
	resp := f.authRequest(http.MethodPost, "/config/resources/provider_offer", map[string]any{
		"baseRevision": revision(), "id": "acp/gpt-4o",
		"value": map[string]any{"upstream_name": "vendor/unverified"},
	}, acpAuthHeader)
	if resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "model_selection_not_verified") {
		t.Fatalf("unverified offer create = %d: %s", resp.Code, resp.Body.String())
	}

	resp = f.authRequest(http.MethodPost, "/acp/providers/acp/offers", map[string]any{
		"slug": "verified", "model_option": "vendor/verified",
	}, acpAuthHeader)
	if resp.Code != http.StatusOK {
		t.Fatalf("verified offer create = %d: %s", resp.Code, resp.Body.String())
	}
	patch := func(field string, value any) *httptest.ResponseRecorder {
		return f.authRequest(http.MethodPatch, "/config/graph", map[string]any{
			"baseRevision": revision(),
			"changes":      []map[string]any{{"kind": "provider_offer", "id": "acp/verified", "field": field, "value": value}},
		}, acpAuthHeader)
	}
	resp = patch("upstream_name", "vendor/unverified")
	if resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "model_selection_not_verified") {
		t.Fatalf("unverified option edit = %d: %s", resp.Code, resp.Body.String())
	}
	resp = patch("enabled", false)
	if resp.Code != http.StatusOK {
		t.Fatalf("offer deactivation = %d: %s", resp.Code, resp.Body.String())
	}
	resp = patch("enabled", true)
	if resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "model_selection_not_verified") {
		t.Fatalf("unverified offer reactivation = %d: %s", resp.Code, resp.Body.String())
	}
}

func TestACPGraphRejectsUnmanagedAndUnknownAlias(t *testing.T) {
	f := enrollACPFixture(t, newFakeACPRunner())
	revision, err := f.store.CurrentRevision()
	if err != nil {
		t.Fatal(err)
	}
	resp := f.authRequest(http.MethodPatch, "/config/graph", map[string]any{
		"baseRevision": revision,
		"changes":      []map[string]any{{"kind": "provider", "id": "acp", "field": "managed", "value": false}},
	}, acpAuthHeader)
	if resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "managed must be true") {
		t.Fatalf("unmanaged ACP patch = %d: %s", resp.Code, resp.Body.String())
	}

	resp = f.authRequest(http.MethodPost, "/config/resources/route", map[string]any{
		"baseRevision": revision, "id": "unknown-acp-alias",
		"value": map[string]any{"provider": "acp", "model": "unknown"},
	}, acpAuthHeader)
	if resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "unknown ACP offer") {
		t.Fatalf("unknown ACP alias = %d: %s", resp.Code, resp.Body.String())
	}
}

func TestACPInstanceReplacementImmediatelyRevokesOldGeneration(t *testing.T) {
	for _, tc := range []struct {
		name       string
		bindErr    error
		wantStatus int
	}{
		{name: "bound", wantStatus: http.StatusOK},
		{name: "interrupted bind", bindErr: context.DeadlineExceeded, wantStatus: http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeACPRunner()
			f := enrollACPFixture(t, fake)
			fake.bindErr = tc.bindErr
			resp := f.authRequest(http.MethodPost, "/acp/providers/acp/rotate", map[string]any{
				"instance_id": "replacement", "secret": "replacement", "auth_method": "api-key",
			}, acpAuthHeader)
			if resp.Code != tc.wantStatus {
				t.Fatalf("replace = %d, want %d: %s", resp.Code, tc.wantStatus, resp.Body.String())
			}
			revokes := fake.revokeRequests()
			if len(revokes) != 1 || revokes[0].InstanceID != "acp" || revokes[0].Version != 1 || revokes[0].GraphRevision == 0 {
				t.Fatalf("old instance was not immediately revoked by exact reference: %+v", revokes)
			}
			if rows := pendingRevocationRows(t, f); len(rows) != 0 {
				t.Fatalf("successful revoke left intent: %+v", rows)
			}
		})
	}
}

func TestACPPendingRevocationTriesAlternateTrustedTransport(t *testing.T) {
	for _, tc := range []struct {
		name, ca, storeID, anchor string
		verified                  bool
	}{
		{name: "same store", ca: "old-ca", storeID: "original-store", anchor: "original-root", verified: true},
		{name: "unrelated store", ca: "old-ca", storeID: "unrelated-store", anchor: "original-root"},
		{name: "CA file contents changed", ca: "old-ca", storeID: "original-store", anchor: "replacement-root"},
		{name: "different CA file", ca: "new-ca", storeID: "original-store", anchor: "original-root"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeACPRunner()
			fake.storeID, fake.anchor = tc.storeID, tc.anchor
			revokeCalls := 0
			runner := &acpLifecycleOrderRunner{fakeACPRunner: fake, onRevoke: func(acprunner.RevokeRequest) error {
				revokeCalls++
				return &acprunner.Error{Code: acprunner.CodeNotFound, Message: "generation absent"}
			}}
			f := newFixtureWithOptions(t, fixtureOptions{
				mutateConfig: func(cfg *config.Config) {
					cfg.AuthToken = acpTestToken
					def := acpSeedReference("alternate", "", 0, 0)
					def.ACP.CAFile = tc.ca
					cfg.ProviderDefs["acp"] = def
				},
				routerOptions: []RouterOption{WithACPRunnerFactory(func(_ context.Context, ref config.ACPProviderConfig) (ACPRunner, error) {
					if ref.Address == "original" {
						return nil, errors.New("original endpoint unavailable")
					}
					if ref.StoreID != "" && (ref.StoreID != "original-store" || ref.TrustAnchor != "original-root") {
						t.Fatalf("alternate was dialed without the original credential store and CA pin: %+v", ref)
					}
					return runner, nil
				})},
			})
			original := acpRunnerTransport{RunnerID: "runner-1", Address: "original", CAFile: "old-ca",
				StoreID: "original-store", TrustAnchor: "original-root", CredentialRevision: 7}
			row := acpRevocationRow(original, "shared", 1, "8")
			if err := operationalStore(t, f).UpsertOperationalState(context.Background(), row); err != nil {
				t.Fatal(err)
			}
			if resp := f.authRequest(http.MethodPost, "/acp/reconcile", nil, acpAuthHeader); resp.Code != http.StatusOK {
				t.Fatalf("reconcile = %d: %s", resp.Code, resp.Body.String())
			}
			wantRevokes, wantPending := 0, 1
			if tc.verified {
				wantRevokes, wantPending = 1, 0
			}
			if revokeCalls != wantRevokes {
				t.Fatalf("revokes = %d, want %d", revokeCalls, wantRevokes)
			}
			if rows := pendingRevocationRows(t, f); len(rows) != wantPending {
				t.Fatalf("pending = %+v, want %d", rows, wantPending)
			}
		})
	}
}

func TestACPRevocationIntentsKeepDistinctRunnerTrust(t *testing.T) {
	ctx := context.Background()
	f := enrollACPFixture(t, newFakeACPRunner())
	old := acpRunnerTransport{RunnerID: "runner-1", Address: "old", CAFile: "old-ca"}
	replacement := acpRunnerTransport{RunnerID: "runner-1", Address: "replacement", CAFile: "new-ca"}
	for _, transport := range []acpRunnerTransport{old, replacement} {
		row := acpRevocationRow(transport, "reused", 1, "42")
		if err := operationalStore(t, f).UpsertOperationalState(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	if rows := pendingRevocationRows(t, f); len(rows) != 2 {
		t.Fatalf("replacement runner overwrote an outstanding revocation: %+v", rows)
	}
}

func TestACPProviderCannotHistoricallyRevokeFutureVersion(t *testing.T) {
	fake := newFakeACPRunner()
	f := enrollACPFixture(t, fake)
	resp := f.authRequest(http.MethodPost, "/acp/providers/acp/revoke", map[string]any{"version": 2}, acpAuthHeader)
	if resp.Code != http.StatusConflict || len(fake.revokeRequests()) != 0 {
		t.Fatalf("future version revoke = %d: %s, runner calls = %+v", resp.Code, resp.Body.String(), fake.revokeRequests())
	}
}

// A pre-negotiation runner has the old RPC surface but no advertised
// credential-store identity or exact-revocation capability.
type legacyLifecycleRunner struct{ ACPRunner }

func TestACPEnrollmentRejectsLegacyRunnerBeforeStage(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake, WithACPRunnerFactory(func(context.Context, config.ACPProviderConfig) (ACPRunner, error) {
		return legacyLifecycleRunner{fake}, nil
	}))
	before, err := f.store.CurrentRevision()
	if err != nil {
		t.Fatal(err)
	}
	resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{"secret": "secret", "auth_method": "api-key"}, acpAuthHeader)
	after, err := f.store.CurrentRevision()
	if err != nil {
		t.Fatal(err)
	}
	if resp.Code != http.StatusBadGateway || len(fake.stagedRequests()) != 0 || after != before {
		t.Fatalf("legacy runner enrollment = %d, staged = %d, graph changed = %t", resp.Code, len(fake.stagedRequests()), after != before)
	}
}

func TestACPFirstEnrollmentCrashAfterProbeRecoversWithoutProvider(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)
	crash := errors.New("bridge interrupted after stage verification")
	checkIntent := func(version uint64) {
		t.Helper()
		rows, err := f.handler.(*Router).listACPOperationalStates(context.Background(), acpStageIntentKind)
		if err != nil || len(rows) != 1 || strings.Contains(rows[0].Metadata, "a-write-only-secret") {
			t.Fatalf("expected one secret-free stage intent, got %+v, %v", rows, err)
		}
		intent, err := decodeACPStageIntent(rows[0])
		if err != nil || intent.Version != version || intent.StageID == "" || intent.Transport.Address != "original" {
			t.Fatalf("journal at version %d: %+v, %v", version, intent, err)
		}
	}
	fake.stageHook = func() { checkIntent(0) }
	fake.probeHook = func() {
		checkIntent(1)
		panic(crash)
	}
	func() {
		defer func() {
			if recover() != crash {
				t.Fatal("fault injection did not interrupt enrollment")
			}
		}()
		f.authRequest(http.MethodPost, "/acp/providers/first/enroll", map[string]any{
			"secret": "a-write-only-secret", "auth_method": "api-key", "runner_id": "first-runner",
			"address": "original", "profile_id": "profile-1",
		}, acpAuthHeader)
	}()
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := cfg.ProviderDefs["first"]; exists {
		t.Fatal("provider was committed before the injected crash")
	}
	dials := 0
	rt := runtime.NewRuntime(*cfg, nil, nil)
	restarted := NewRouter(f.store, rt, nil, nil, &testServer{rt: rt},
		WithACPRunnerFactory(func(_ context.Context, acp config.ACPProviderConfig) (ACPRunner, error) {
			if acp.RunnerID == "first-runner" && acp.Address == "original" {
				dials++
			}
			return fake, nil
		}))
	restarted.ReconcileACPAtStartup(context.Background())
	revokes := fake.revokeRequests()
	if dials != 1 || len(revokes) != 1 || revokes[0].InstanceID != "first" || revokes[0].StageID == "" {
		t.Fatalf("first enrollment was not recovered from its recorded transport: dials=%d revokes=%+v", dials, revokes)
	}
}

type acpLifecycleOrderRunner struct {
	*fakeACPRunner
	onBind   func(context.Context)
	onRevoke func(acprunner.RevokeRequest) error
}

func (r acpLifecycleOrderRunner) Bind(ctx context.Context, req acprunner.BindRequest) (acprunner.CredentialInfo, error) {
	if r.onBind != nil {
		r.onBind(ctx)
	}
	return r.fakeACPRunner.Bind(ctx, req)
}

func (r acpLifecycleOrderRunner) Revoke(ctx context.Context, req acprunner.RevokeRequest) (acprunner.RevokeResponse, error) {
	if r.onRevoke != nil {
		if err := r.onRevoke(req); err != nil {
			return acprunner.RevokeResponse{}, err
		}
	}
	return r.fakeACPRunner.Revoke(ctx, req)
}

func TestACPReplacementBindsBeforeSlowRevocationAndKeepsRecoveryIntent(t *testing.T) {
	fake := newFakeACPRunner()
	runner := &acpLifecycleOrderRunner{fakeACPRunner: fake}
	f := newACPFakeFixture(t, fake, WithACPRunnerFactory(func(context.Context, config.ACPProviderConfig) (ACPRunner, error) {
		return runner, nil
	}))
	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"auth_method": "api-key", "secret": "first",
	}, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("first enrollment: %d %s", resp.Code, resp.Body.String())
	}
	ctx, stop := context.WithTimeout(context.Background(), acpRecoveryTimeout/2)
	defer stop()
	callerDeadline, _ := ctx.Deadline()
	bound := false
	runner.onBind = func(bindCtx context.Context) {
		bindDeadline, ok := bindCtx.Deadline()
		if !ok || !bindDeadline.After(callerDeadline) || bindCtx.Err() != nil {
			t.Error("replacement bind did not get a fresh independent deadline")
		}
		bound = true
	}
	runner.onRevoke = func(req acprunner.RevokeRequest) error {
		if !bound {
			t.Error("old revocation ran before replacement activation")
		}
		if !req.MatchGraphRevision || req.GraphRevision == 0 {
			t.Errorf("old revocation was not scoped: %+v", req)
		}
		return context.DeadlineExceeded
	}
	req := httptest.NewRequest(http.MethodPost, "/acp/providers/acp/rotate",
		strings.NewReader(`{"instance_id":"replacement","auth_method":"api-key","secret":"second"}`)).WithContext(ctx)
	req.Header.Set("Authorization", acpAuthHeader)
	resp := httptest.NewRecorder()
	f.handler.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK || !bound || len(pendingRevocationRows(t, f)) != 1 {
		t.Fatalf("rotation did not bind and retain the failed revoke: %d %s", resp.Code, resp.Body.String())
	}

	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatal(err)
	}
	rt := runtime.NewRuntime(*cfg, nil, nil)
	restarted := NewRouter(f.store, rt, nil, nil, &testServer{rt: rt}, acpFactory(fake))
	restarted.ReconcileACPAtStartup(context.Background())
	revokes := fake.revokeRequests()
	if len(revokes) != 1 || revokes[0].InstanceID != "acp" || len(pendingRevocationRows(t, f)) != 0 {
		t.Fatalf("startup did not complete the old revocation: %+v", revokes)
	}
}

func TestACPLegacyRevocationWithMutableTransportStaysPending(t *testing.T) {
	fake := newFakeACPRunner()
	f := enrollACPFixture(t, fake)
	// The old row can have the same instance and version as the new graph
	// reference. A CA pathname and revision zero provide no proof of origin.
	target := acpRunnerTransport{RunnerID: "runner-1", Address: "127.0.0.1:9"}
	row := acpRevocationRow(target, "acp", 1, "8")
	if err := operationalStore(t, f).UpsertOperationalState(context.Background(), row); err != nil {
		t.Fatal(err)
	}
	resp := f.authRequest(http.MethodPost, "/acp/reconcile", nil, acpAuthHeader)
	if resp.Code != http.StatusOK || len(fake.revokeRequests()) != 0 || len(pendingRevocationRows(t, f)) != 1 {
		t.Fatalf("legacy revoke touched the replacement or cleared the intent: %d %s", resp.Code, resp.Body.String())
	}
}

func TestACPActiveRevokeDoesNotCommitAgainstLegacyRunner(t *testing.T) {
	fake := newFakeACPRunner()
	var peer ACPRunner = fake
	f := newACPFakeFixture(t, fake, WithACPRunnerFactory(func(context.Context, config.ACPProviderConfig) (ACPRunner, error) {
		return peer, nil
	}))
	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"auth_method": "api-key", "secret": "secret",
	}, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("enroll: %d %s", resp.Code, resp.Body.String())
	}
	peer = legacyLifecycleRunner{fake}
	before, err := f.store.CurrentRevision()
	if err != nil {
		t.Fatal(err)
	}
	resp := f.authRequest(http.MethodPost, "/acp/providers/acp/revoke", map[string]any{}, acpAuthHeader)
	after, err := f.store.CurrentRevision()
	if err != nil {
		t.Fatal(err)
	}
	if resp.Code != http.StatusBadGateway || before != after || len(fake.revokeRequests()) != 0 || len(pendingRevocationRows(t, f)) != 0 {
		t.Fatalf("incompatible revoke changed the graph or called the runner: %d %s", resp.Code, resp.Body.String())
	}
}
