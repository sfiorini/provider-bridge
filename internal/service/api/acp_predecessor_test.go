// Regression tests for the predecessor cleanup intent: a same-instance
// rotation records a durable drain intent in the same graph transaction, so
// a bind the runner never confirms - followed by provider deletion or a
// later rotation - cannot lose the predecessor's cleanup. Recovery
// partitions every action by the verified credential-store proof: legacy
// unpinned references never authorize (or block) actions at another store.
package api

import (
	"context"
	"strings"
	"testing"

	"providerbridge/internal/acprunner"
	"providerbridge/internal/config"
	"providerbridge/internal/service/store"
)

func predecessorRows(t *testing.T, f *testFixture) []store.OperationalStateRow {
	t.Helper()
	rows, err := operationalStore(t, f).LoadOperationalStates(context.Background())
	if err != nil {
		t.Fatalf("load operational states: %v", err)
	}
	out := make([]store.OperationalStateRow, 0)
	for _, row := range rows {
		if row.Kind == acpPredecessorKind {
			out = append(out, row)
		}
	}
	return out
}

// TestACPRotationRecordsPredecessorCleanupWhenBindFails: the runner never
// confirms the successor's bind (and cannot drain the predecessor either),
// so the cleanup intent must be durable - recorded by the graph transaction
// itself, not by a handler follow-up - and reconciliation must drive a
// DRAIN (credential/retire), never a revocation that would cancel the
// predecessor's live turns.
func TestACPRotationRecordsPredecessorCleanupWhenBindFails(t *testing.T) {
	fake := newFakeACPRunner()
	f := enrollACPFixture(t, fake)
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatal(err)
	}
	predecessorRevision := cfg.ProviderDefs["acp"].ACP.CredentialRevision

	fake.mu.Lock()
	fake.bindErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "bind down"}
	fake.retireErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "retire down"}
	fake.mu.Unlock()
	resp := f.authRequest("POST", "/acp/providers/acp/rotate", map[string]any{"secret": "replacement", "auth_method": "api-key"}, acpAuthHeader)
	if resp.Code != 502 || !strings.Contains(resp.Body.String(), "unbound") {
		t.Fatalf("rotation with a failed bind = %d: %s", resp.Code, resp.Body.String())
	}

	rows := predecessorRows(t, f)
	if len(rows) != 1 {
		t.Fatalf("predecessor cleanup rows = %d, want the durable drain intent", len(rows))
	}
	target, revision, ok := parseACPPredecessorKey(rows[0].ScopeKey)
	if !ok || target.RunnerID != "runner-1" || target.InstanceID != "acp" || target.Version != 1 || revision == "" {
		t.Fatalf("predecessor key target = %+v revision %q", target, revision)
	}
	intent, err := decodeACPPredecessorIntent(rows[0])
	if err != nil {
		t.Fatalf("decode predecessor intent: %v", err)
	}
	if !intent.Transport.usable() || intent.Transport.RunnerID != "runner-1" || intent.Transport.StoreID != "test-store" ||
		intent.Transport.TrustAnchor != "test-anchor" || intent.Version != 1 || intent.Successor != 2 {
		t.Fatalf("predecessor intent = %+v, want the recorded store proof and versions 1 -> 2", intent)
	}
	if intent.Transport.CredentialRevision != predecessorRevision {
		t.Fatalf("predecessor revision = %d, want the predecessor's own commit revision %d", intent.Transport.CredentialRevision, predecessorRevision)
	}
	if rows := pendingRevocationRows(t, f); len(rows) != 0 {
		t.Fatalf("rotation recorded revocation intents: %+v", rows)
	}

	// Recovery drives the drain at the verified store; the predecessor is
	// never revoked, so its in-flight turns keep their leases.
	fake.mu.Lock()
	fake.bindErr = nil
	fake.retireErr = nil
	fake.mu.Unlock()
	resp = f.authRequest("POST", "/acp/runners/runner-1/reconcile", nil, acpAuthHeader)
	if resp.Code != 200 {
		t.Fatalf("reconcile = %d: %s", resp.Code, resp.Body.String())
	}
	retires := fake.retireRequests()
	if len(retires) != 1 || retires[0].InstanceID != "acp" || retires[0].Version != 1 ||
		retires[0].GraphRevision != predecessorRevision || !retires[0].MatchGraphRevision {
		t.Fatalf("predecessor retires = %+v, want a pinned drain of version 1", retires)
	}
	if revokes := fake.revokeRequests(); len(revokes) != 0 {
		t.Fatalf("predecessor cleanup revoked live leases: %+v", revokes)
	}
	if rows := predecessorRows(t, f); len(rows) != 0 {
		t.Fatalf("predecessor cleanup rows after recovery = %+v", rows)
	}
}

// TestACPPredecessorCleanupSurvivesProviderDeletion: after a failed bind the
// provider is deleted entirely. The removed reference (version 2) is
// revoked through its own durable intent while the predecessor (version 1,
// referenced by no graph row anymore) is still drained - never revoked.
func TestACPPredecessorCleanupSurvivesProviderDeletion(t *testing.T) {
	fake := newFakeACPRunner()
	f := enrollACPFixture(t, fake)
	fake.mu.Lock()
	fake.bindErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "bind down"}
	fake.retireErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "retire down"}
	fake.revokeErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "revoke down"}
	fake.mu.Unlock()
	if resp := f.authRequest("POST", "/acp/providers/acp/rotate", map[string]any{"secret": "replacement", "auth_method": "api-key"}, acpAuthHeader); resp.Code != 502 {
		t.Fatalf("rotation with the runner down = %d: %s", resp.Code, resp.Body.String())
	}

	revision, err := f.store.CurrentRevision()
	if err != nil {
		t.Fatal(err)
	}
	resp := f.authRequest("DELETE", "/config/resources/provider/acp?baseRevision="+revision, nil, acpAuthHeader)
	if resp.Code != 200 {
		t.Fatalf("delete the provider while the runner is down = %d: %s", resp.Code, resp.Body.String())
	}
	if rows := predecessorRows(t, f); len(rows) != 1 {
		t.Fatalf("predecessor cleanup rows = %d, want the durable drain intent to survive the deletion", len(rows))
	}

	fake.mu.Lock()
	fake.bindErr, fake.retireErr, fake.revokeErr = nil, nil, nil
	fake.mu.Unlock()
	resp = f.authRequest("POST", "/acp/reconcile", nil, acpAuthHeader)
	if resp.Code != 200 {
		t.Fatalf("reconcile = %d: %s", resp.Code, resp.Body.String())
	}
	revokes := fake.revokeRequests()
	if len(revokes) != 1 || revokes[0].InstanceID != "acp" || revokes[0].Version != 2 || !revokes[0].MatchGraphRevision {
		t.Fatalf("revokes = %+v, want exactly the removed reference version 2", revokes)
	}
	retires := fake.retireRequests()
	if len(retires) != 1 || retires[0].Version != 1 || !retires[0].MatchGraphRevision {
		t.Fatalf("retires = %+v, want the drained predecessor version 1", retires)
	}
	if rows := predecessorRows(t, f); len(rows) != 0 {
		t.Fatalf("predecessor rows after recovery = %+v", rows)
	}
	if rows := pendingRevocationRows(t, f); len(rows) != 0 {
		t.Fatalf("revocation rows after recovery = %+v", rows)
	}
}

// TestACPPredecessorCleanupAfterLaterRotation: a rotation whose bind was
// never confirmed is superseded by another rotation. Both predecessors are
// collected by their durable intents - the bound version 1 drains and the
// staged version 2 (which never bound) is revoked by the retire action - and
// no staged secret is orphaned at the runner.
func TestACPPredecessorCleanupAfterLaterRotation(t *testing.T) {
	fake := newFakeACPRunner()
	f := enrollACPFixture(t, fake)
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatal(err)
	}
	firstRevision := cfg.ProviderDefs["acp"].ACP.CredentialRevision

	fake.mu.Lock()
	fake.bindErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "bind down"}
	fake.retireErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "retire down"}
	fake.mu.Unlock()
	if resp := f.authRequest("POST", "/acp/providers/acp/rotate", map[string]any{"secret": "replacement", "auth_method": "api-key"}, acpAuthHeader); resp.Code != 502 {
		t.Fatalf("first rotation = %d: %s", resp.Code, resp.Body.String())
	}
	if rows := predecessorRows(t, f); len(rows) != 1 {
		t.Fatalf("predecessor rows after the interrupted rotation = %+v", rows)
	}

	fake.mu.Lock()
	fake.bindErr, fake.retireErr = nil, nil
	fake.mu.Unlock()
	resp := f.authRequest("POST", "/acp/providers/acp/rotate", map[string]any{"secret": "third", "auth_method": "api-key"}, acpAuthHeader)
	if resp.Code != 200 || !strings.Contains(resp.Body.String(), `"status":"bound"`) {
		t.Fatalf("second rotation = %d: %s", resp.Code, resp.Body.String())
	}

	retires := fake.retireRequests()
	if len(retires) != 2 {
		t.Fatalf("retires = %+v, want both predecessors collected", retires)
	}
	byVersion := map[uint64]acprunner.RetireRequest{}
	for _, req := range retires {
		byVersion[req.Version] = req
		if !req.MatchGraphRevision {
			t.Fatalf("retire %+v lacks the revision pin", req)
		}
	}
	if len(byVersion) != 2 || byVersion[1].Version != 1 || byVersion[1].GraphRevision != firstRevision ||
		byVersion[2].Version != 2 {
		t.Fatalf("retires by version = %+v, want versions 1 (revision %d) and 2", byVersion, firstRevision)
	}
	if revokes := fake.revokeRequests(); len(revokes) != 0 {
		t.Fatalf("rotation cleanup used revocation instead of drain: %+v", revokes)
	}
	if rows := predecessorRows(t, f); len(rows) != 0 {
		t.Fatalf("predecessor rows after the later rotation = %+v", rows)
	}
}

// TestACPRecoveryPartitionsReferencesByStoreProof proves the recovery
// partition: only references pinned to the verified store's identity and
// trust anchor enter the reference set sent to that store; unpinned legacy
// references and references pinned to another store are reported, never
// authorized at the verified store.
func TestACPRecoveryPartitionsReferencesByStoreProof(t *testing.T) {
	acpDef := func(mutate func(*config.ACPProviderConfig)) config.ProviderDef {
		acp := &config.ACPProviderConfig{
			RunnerID: "runner-1", ProfileID: "profile-1",
			CredentialInstance: "inst", CredentialVersion: 1, CredentialRevision: 4,
		}
		mutate(acp)
		return config.ProviderDef{Protocol: config.ProtocolACP, ACP: acp}
	}
	cfg := &config.Config{ProviderDefs: map[string]config.ProviderDef{
		"pinned": acpDef(func(a *config.ACPProviderConfig) {
			a.StoreID, a.TrustAnchor, a.CredentialVersion = "store-a", "anchor-a", 2
		}),
		"legacy": acpDef(func(a *config.ACPProviderConfig) {}),
		"other": acpDef(func(a *config.ACPProviderConfig) {
			a.StoreID, a.TrustAnchor, a.CredentialVersion = "store-b", "anchor-b", 5
		}),
		"bystander": acpDef(func(a *config.ACPProviderConfig) {
			a.CredentialInstance, a.StoreID, a.TrustAnchor = "other-inst", "store-a", "anchor-a"
		}),
	}}
	proof := acpRunnerTransport{RunnerID: "runner-1", StoreID: "store-a", TrustAnchor: "anchor-a"}

	refs := acpStoreReferencesFor(cfg, proof)
	if len(refs) != 2 {
		t.Fatalf("partitioned references = %+v, want the pinned instance and the bystander only", refs)
	}
	for _, ref := range refs {
		if ref.InstanceID == "inst" && (ref.Version != 2 || ref.GraphRevision != 4) {
			t.Fatalf("pinned reference = %+v", ref)
		}
	}
	unpinned := acpUnpinnedRunnerReferences(cfg, proof)
	if len(unpinned) != 2 || !strings.Contains(unpinned[0]+unpinned[1], "legacy") || !strings.Contains(unpinned[0]+unpinned[1], "other") {
		t.Fatalf("unpinned report = %+v, want the legacy and other-store references", unpinned)
	}

	// A legacy unpinned reference on the same runner keeps a bind at the
	// verified store conservative (it may live at this store), while a
	// reference pinned to another store never blocks this store's bind. The
	// bind target uses its own instance so the legitimate pinned references
	// above are not what the assertions measure.
	target := acprunner.CredentialReference{InstanceID: "bind-inst", Version: 3, GraphRevision: 6, ProfileID: "profile-1"}
	bindDef := func(storeID string) config.ProviderDef {
		return config.ProviderDef{Protocol: config.ProtocolACP, ACP: &config.ACPProviderConfig{
			RunnerID: "runner-1", StoreID: storeID, TrustAnchor: "anchor-" + storeID,
			CredentialInstance: "bind-inst", CredentialVersion: 1, CredentialRevision: 4, ProfileID: "profile-1",
		}}
	}
	cfg.ProviderDefs["bind-legacy"] = bindDef("")
	if !acpPartitionedBindConflicts(cfg, proof.RunnerID, proof.StoreID, target) {
		t.Fatal("the unpinned same-instance reference must keep the bind conservative")
	}
	delete(cfg.ProviderDefs, "bind-legacy")
	cfg.ProviderDefs["bind-other"] = bindDef("store-b")
	if acpPartitionedBindConflicts(cfg, proof.RunnerID, proof.StoreID, target) {
		t.Fatal("a reference pinned to another store must not block this store's bind")
	}
}

// TestACPLosingStagePartitionedByStoreProof: the losing-stage check that
// guards a stage cleanup must ignore references pinned to another store and
// fail closed on an unpinned reference it cannot place.
func TestACPLosingStagePartitionedByStoreProof(t *testing.T) {
	def := func(storeID string, version uint64) config.ProviderDef {
		return config.ProviderDef{Protocol: config.ProtocolACP, ACP: &config.ACPProviderConfig{
			RunnerID: "runner-1", StoreID: storeID, TrustAnchor: "anchor-" + storeID,
			CredentialInstance: "inst", CredentialVersion: version, CredentialRevision: 4,
		}}
	}
	target := config.ACPProviderConfig{RunnerID: "runner-1", StoreID: "store-a", TrustAnchor: "anchor-store-a"}

	cfg := &config.Config{ProviderDefs: map[string]config.ProviderDef{"other": def("store-b", 7)}}
	if acpLosingStageReferenced(cfg, target, "inst", 7) {
		t.Fatal("another store's reference must not block the cleanup at this store")
	}
	cfg.ProviderDefs["same"] = def("store-a", 7)
	if !acpLosingStageReferenced(cfg, target, "inst", 7) {
		t.Fatal("a same-store reference must block the losing-stage cleanup")
	}
	delete(cfg.ProviderDefs, "same")
	unpinned := def("", 7)
	unpinned.ACP.StoreID, unpinned.ACP.TrustAnchor = "", ""
	cfg.ProviderDefs["legacy"] = unpinned
	if !acpLosingStageReferenced(cfg, target, "inst", 7) {
		t.Fatal("an unpinned reference on the same runner must fail the cleanup closed")
	}
}

// TestACPPredecessorOwnershipPartitionsByVerifiedStoreProof: the predecessor
// reconcile action must not run while an unpinned reference may still own
// the credential at an unknown store, must surrender the row when the graph
// re-references the predecessor at the verified store, and must proceed
// when only other-store references name the same instance and version.
func TestACPPredecessorOwnershipPartitionsByVerifiedStoreProof(t *testing.T) {
	def := func(storeID string) config.ProviderDef {
		return config.ProviderDef{Protocol: config.ProtocolACP, ACP: &config.ACPProviderConfig{
			RunnerID: "runner-1", StoreID: storeID, TrustAnchor: "anchor-" + storeID,
			CredentialInstance: "inst", CredentialVersion: 1, CredentialRevision: 4, ProfileID: "profile-1",
		}}
	}
	intent := acpPredecessorIntent{Transport: acpRunnerTransport{
		RunnerID: "runner-1", StoreID: "store-a", TrustAnchor: "anchor-store-a", CredentialRevision: 4,
	}, Instance: "inst", Version: 1, Successor: 2}

	cfg := &config.Config{ProviderDefs: map[string]config.ProviderDef{"other": def("store-b")}}
	blocked, reowned := acpPredecessorOwnership(cfg, intent)
	if blocked || reowned {
		t.Fatalf("another store's reference must not interfere: blocked=%t reowned=%t", blocked, reowned)
	}

	cfg.ProviderDefs["legacy"] = config.ProviderDef{Protocol: config.ProtocolACP, ACP: &config.ACPProviderConfig{
		RunnerID: "runner-1", CredentialInstance: "inst", CredentialVersion: 1, CredentialRevision: 4, ProfileID: "profile-1",
	}}
	blocked, reowned = acpPredecessorOwnership(cfg, intent)
	if !blocked || reowned {
		t.Fatalf("an unpinned same-instance reference must block the cleanup: blocked=%t reowned=%t", blocked, reowned)
	}
	delete(cfg.ProviderDefs, "legacy")

	cfg.ProviderDefs["reowner"] = def("store-a")
	blocked, reowned = acpPredecessorOwnership(cfg, intent)
	if blocked || !reowned {
		t.Fatalf("the verified store's re-reference must reclaim the row: blocked=%t reowned=%t", blocked, reowned)
	}
}

// TestACPPredecessorCleanupListedAndRetryable: the management surface lists
// the durable predecessor cleanups next to pending revocations, and the
// shared retry/cancel endpoints address them by intent id.
func TestACPPredecessorCleanupListedAndRetryable(t *testing.T) {
	fake := newFakeACPRunner()
	f := enrollACPFixture(t, fake)
	fake.mu.Lock()
	fake.bindErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "bind down"}
	fake.retireErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "retire down"}
	fake.mu.Unlock()
	if resp := f.authRequest("POST", "/acp/providers/acp/rotate", map[string]any{"secret": "replacement", "auth_method": "api-key"}, acpAuthHeader); resp.Code != 502 {
		t.Fatalf("rotation = %d: %s", resp.Code, resp.Body.String())
	}
	rows := predecessorRows(t, f)
	if len(rows) != 1 {
		t.Fatalf("predecessor rows = %d", len(rows))
	}
	resp := f.authRequest("GET", "/acp/revocations", nil, acpAuthHeader)
	if resp.Code != 200 || !strings.Contains(resp.Body.String(), acpPredecessorKind) {
		t.Fatalf("revocations listing = %d: %s", resp.Code, resp.Body.String())
	}

	// The runner answers again: the manual retry finishes the drain and the
	// row disappears from the listing.
	fake.mu.Lock()
	fake.bindErr, fake.retireErr = nil, nil
	fake.mu.Unlock()
	resp = f.authRequest("POST", "/acp/revocations/retry", map[string]any{"intent_id": rows[0].ScopeKey}, acpAuthHeader)
	if resp.Code != 200 {
		t.Fatalf("manual predecessor retry = %d: %s", resp.Code, resp.Body.String())
	}
	if retires := fake.retireRequests(); len(retires) != 1 || retires[0].Version != 1 {
		t.Fatalf("manual retry retires = %+v", retires)
	}
	if rows := predecessorRows(t, f); len(rows) != 0 {
		t.Fatalf("predecessor rows after the manual retry = %+v", rows)
	}
}
