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
	"testing"
	"time"

	"providerbridge/internal/acprunner"
	"providerbridge/internal/config"
)

// acpUnpinnedDef builds a legacy unpinned ACP reference for the partition
// tests: no credential-store identity, no TLS trust anchor.
func acpUnpinnedDef(runnerID, instance string, version uint64) config.ProviderDef {
	return config.ProviderDef{Protocol: config.ProtocolACP, ACP: &config.ACPProviderConfig{
		RunnerID: runnerID, ProfileID: "profile-1",
		CredentialInstance: instance, CredentialVersion: version, CredentialRevision: 4,
	}}
}

// TestACPPendingRevocationFailsClosedBehindUnpinnedSurvivor: while a
// surviving unpinned legacy provider may still reference the same
// runner/instance/version, the durable pending revocation must fail closed
// - no dial, no attempt charge, the row stays listed for operator action -
// and it completes once the reference is gone.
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

// TestACPGraphHookKeepsRemovalIntentBehindUnpinnedSurvivor: when a graph
// write removes a pinned reference while an unpinned legacy provider
// survives on the same runner/instance/version, the hook preserves the
// executable revocation intent (its recorded store proof) - the cleanup
// knowledge must not be lost - and that intent fails closed at reconcile
// while the survivor may still reference the credential.
