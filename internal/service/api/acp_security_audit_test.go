// Regression tests for the remaining security audit findings of the ACP
// credential lifecycle: a pending revocation must fail closed while a
// surviving unpinned legacy reference may still own the same
// runner/instance/version, and the startup retry queue must hold every
// runner once per round so stale row copies cannot re-create completed
// intents or double-charge the durable attempt budget.
package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"providerbridge/internal/acprunner"
	"providerbridge/internal/config"
)

func TestACPReconcileRunnersDeduplicatesRunnerIntents(t *testing.T) {
	fake := newFakeACPRunner()
	f := enrollACPFixture(t, fake)

	fake.mu.Lock()
	fake.revokeErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "runner down"}
	fake.mu.Unlock()
	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/revoke", map[string]any{}, acpAuthHeader); resp.Code != http.StatusBadGateway {
		t.Fatalf("revoke with the runner down = %d: %s", resp.Code, resp.Body.String())
	}
	fake.mu.Lock()
	fake.revokeErr = nil
	fake.mu.Unlock()

	router := NewRouter(f.store, f.rt, nil, nil, &testServer{rt: f.rt}, acpFactory(fake))
	outcomes, err := router.reconcileACPRunners(context.Background(), []string{"runner-1", "runner-1"})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(outcomes) != 1 {
		t.Fatalf("duplicated runner id produced %d outcomes, want one", len(outcomes))
	}
	if revokes := fake.revokeRequests(); len(revokes) != 1 {
		t.Fatalf("reconcile dialed the revocation %d times for one intent, want exactly one", len(revokes))
	}
	if rows := pendingRevocationRows(t, f); len(rows) != 0 {
		t.Fatalf("duplicated runner id re-created a completed intent: %+v", rows)
	}
}

// TestACPStartupRetryQueueChargesOneAttemptPerRound: one runner with an
// interrupted bind, a pending revocation and a predecessor cleanup runs
// through the bounded startup retry budget with the runner held exactly
// once per round - one reference reconcile, one durable attempt per intent
// and one attempt charge per row per round. Before the deduplication a
// runner with both a revocation and a predecessor cleanup was appended
// twice per round, doubling the queue every round and multiplying the
// dialing and attempt charges exponentially.
func TestACPStartupRetryQueueChargesOneAttemptPerRound(t *testing.T) {
	fake := newFakeACPRunner()
	f := enrollACPFixture(t, fake)

	fake.mu.Lock()
	fake.bindErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "bind down"}
	fake.retireErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "retire down"}
	fake.revokeErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "revoke down"}
	fake.mu.Unlock()
	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/rotate", map[string]any{"secret": "replacement", "auth_method": "api-key"}, acpAuthHeader); resp.Code != http.StatusBadGateway {
		t.Fatalf("rotation with the runner down = %d: %s", resp.Code, resp.Body.String())
	}
	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/revoke", map[string]any{}, acpAuthHeader); resp.Code != http.StatusBadGateway {
		t.Fatalf("revoke with the runner down = %d: %s", resp.Code, resp.Body.String())
	}
	revocations := pendingRevocationRows(t, f)
	predecessors := predecessorRows(t, f)
	if len(revocations) != 1 || len(predecessors) != 1 {
		t.Fatalf("durable intents = %d revocations, %d predecessors; want one of each", len(revocations), len(predecessors))
	}
	revocationBefore, predecessorBefore := revocations[0].FailureCount, predecessors[0].FailureCount
	revokeDialsBefore, retireDialsBefore := fake.revokeDialCount(), fake.retireDialCount()

	router := NewRouter(f.store, f.rt, nil, nil, &testServer{rt: f.rt}, acpFactory(fake), WithACPStartupRetryBackoff(time.Millisecond))
	router.ReconcileACPAtStartup(context.Background())

	// The bounded budget is eight rounds, and the runner is held once per
	// round: every durable intent is dialed and charged exactly once per
	// round. The pre-fix duplication dialed the exponential
	// 1+2+4+...+128 series instead.
	if dials := fake.revokeDialCount() - revokeDialsBefore; dials != 8 {
		t.Fatalf("revocation dials = %d, want exactly one per retry round (8)", dials)
	}
	if dials := fake.retireDialCount() - retireDialsBefore; dials != 8 {
		t.Fatalf("predecessor retire dials = %d, want exactly one per retry round (8)", dials)
	}
	revocations = pendingRevocationRows(t, f)
	predecessors = predecessorRows(t, f)
	if len(revocations) != 1 || len(predecessors) != 1 {
		t.Fatalf("durable intents after the retry budget = %d revocations, %d predecessors; want both preserved", len(revocations), len(predecessors))
	}
	if revocations[0].FailureCount != revocationBefore+8 {
		t.Fatalf("revocation attempts = %d, want exactly one charge per round (%d + 8)", revocations[0].FailureCount, revocationBefore)
	}
	if predecessors[0].FailureCount != predecessorBefore+8 {
		t.Fatalf("predecessor attempts = %d, want exactly one charge per round (%d + 8)", predecessors[0].FailureCount, predecessorBefore)
	}
}

// TestACPPendingRevocationFailsClosedBehindUnpinnedSurvivor covers graph
// deletion and its immediate retry, automatic recovery and operator retry.
func TestACPPendingRevocationFailsClosedBehindUnpinnedSurvivor(t *testing.T) {
	for _, tc := range []struct {
		name          string
		graphDelete   bool
		retryPath     string
		blockedStatus int
	}{
		{name: "graph hook and follow-up", graphDelete: true, retryPath: "/acp/reconcile"},
		{name: "startup reconcile"},
		{name: "reconcile endpoint", retryPath: "/acp/reconcile", blockedStatus: http.StatusOK},
		{name: "manual retry", retryPath: "/acp/revocations/retry", blockedStatus: http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeACPRunner()
			dials := &capturedDials{}
			original := acpSeedReference("127.0.0.1:9", "shared", 1, 4)
			original.ACP.StoreID, original.ACP.TrustAnchor = fake.storeID, fake.anchor
			// The legacy reference shares the runner, instance and version,
			// while its address and graph revision differ.
			legacy := acpSeedReference("127.0.0.1:10", "shared", 1, 5)
			f := newFixtureWithOptions(t, fixtureOptions{
				mutateConfig: func(cfg *config.Config) {
					cfg.AuthToken = acpTestToken
					cfg.ProviderDefs["original"] = original
					cfg.ProviderDefs["legacy"] = legacy
				},
				routerOptions: []RouterOption{WithACPStartupRetryBackoff(time.Millisecond), WithACPRunnerFactory(func(_ context.Context, acp config.ACPProviderConfig) (ACPRunner, error) {
					dials.mu.Lock()
					dials.dials = append(dials.dials, acp)
					dials.mu.Unlock()
					return fake, nil
				})},
			})
			if tc.graphDelete {
				revision, err := f.store.CurrentRevision()
				if err != nil {
					t.Fatal(err)
				}
				resp := f.authRequest(http.MethodDelete, "/config/resources/provider/original?baseRevision="+revision, nil, acpAuthHeader)
				if resp.Code != http.StatusOK {
					t.Fatalf("delete pinned reference = %d: %s", resp.Code, resp.Body.String())
				}
			} else {
				// A store commit queues the intent without running the API's
				// immediate follow-up, as after an interruption.
				removeACPReferenceFromStore(t, f, "original")
			}

			rows := pendingRevocationRows(t, f)
			if len(rows) != 1 {
				t.Fatalf("durable rows after deleting pinned reference = %+v, want one", rows)
			}
			intent := rows[0]
			target, ok := parseACPRevocationKey(intent.ScopeKey)
			if want := (acpPendingRevocationTarget{RunnerID: "runner-1", InstanceID: "shared", Version: 1}); !ok || target != want {
				t.Fatalf("revocation target = %+v, want %+v", target, want)
			}
			proof, err := decodeACPTransport(intent.Metadata)
			if want := acpTransportOf(*original.ACP); err != nil || proof != want {
				t.Fatalf("recorded transport = %+v, %v, want %+v", proof, err, want)
			}

			var body any
			if tc.retryPath == "/acp/revocations/retry" {
				body = map[string]any{"intent_id": intent.ScopeKey}
			}
			retry := func(status int, blocked bool) {
				t.Helper()
				if tc.retryPath == "" {
					f.handler.(*Router).ReconcileACPAtStartup(context.Background())
					return
				}
				resp := f.authRequest(http.MethodPost, tc.retryPath, body, acpAuthHeader)
				if resp.Code != status || (blocked && !strings.Contains(resp.Body.String(), "an unpinned credential reference prevents safe revocation")) {
					t.Fatalf("retry with survivor present=%t returned %d: %s", blocked, resp.Code, resp.Body.String())
				}
			}
			if !tc.graphDelete {
				retry(tc.blockedStatus, true)
			}
			if got := dials.snapshot(); len(got) != 0 || fake.revokeDialCount() != 0 {
				t.Fatalf("retry with a surviving reference made %d runner dials and %d revoke calls", len(got), fake.revokeDialCount())
			}
			rows = pendingRevocationRows(t, f)
			if len(rows) != 1 || rows[0] != intent || rows[0].FailureCount != 0 {
				t.Fatalf("blocked retry changed, charged or lost the durable intent: %+v", rows)
			}
			pending := listPendingRevocations(t, f)
			if len(pending) != 1 || pending[0].IntentID != intent.ScopeKey || pending[0].Attempts != 0 || pending[0].TransportMissing {
				t.Fatalf("blocked intent missing from the operator list or changed: %+v", pending)
			}

			removeACPReferenceFromStore(t, f, "legacy")
			retry(http.StatusOK, false)
			if got := dials.snapshot(); len(got) != 1 || !acpProviderConfigEqual(got[0], proof.config()) {
				t.Fatalf("cleanup dials = %+v, want only the original pinned transport", got)
			}
			revokes := fake.revokeRequests()
			if len(revokes) != 1 || revokes[0].InstanceID != target.InstanceID || revokes[0].Version != target.Version ||
				!revokes[0].MatchGraphRevision || revokes[0].GraphRevision != proof.CredentialRevision {
				t.Fatalf("cleanup revocations = %+v, want exactly one against the original credential revision", revokes)
			}
			// Removing the legacy reference adds its own intent with no
			// store proof. Only the original pinned intent can complete.
			pending = listPendingRevocations(t, f)
			if len(pending) != 1 || pending[0].IntentID == intent.ScopeKey || !pending[0].TransportMissing || pending[0].Attempts != 0 {
				t.Fatalf("remaining intents after pinned cleanup = %+v, want only the unproven legacy intent", pending)
			}
		})
	}
}

func removeACPReferenceFromStore(t *testing.T, f *testFixture, key string) {
	t.Helper()
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatal(err)
	}
	delete(cfg.ProviderDefs, key)
	if _, err := f.store.SaveConfig(context.Background(), cfg); err != nil {
		t.Fatalf("remove %s through the config store: %v", key, err)
	}
}
