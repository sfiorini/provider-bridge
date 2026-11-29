package acprunner

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	credInstanceA = "instance-a"
	credInstanceB = "instance-b"
	credProfile   = "opencode"
	credSecretA   = "sk-credential-a-0123456789"
	credSecretB   = "sk-credential-b-9876543210"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newCredentialStore(t *testing.T, dir string, generation uint64, clock *fakeClock) *CredentialStore {
	t.Helper()
	if dir == "" {
		dir = filepath.Join(t.TempDir(), "credential-volume")
	}
	store, err := OpenCredentialStore(dir, generation, WithClock(clock.Now))
	if err != nil {
		t.Fatalf("open credential store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func stageAndBind(t *testing.T, store *CredentialStore, instanceID, profileID, secret string, revision uint64) CredentialInfo {
	t.Helper()
	staged, err := store.Stage(StageRequest{
		InstanceID:    instanceID,
		ProfileID:     profileID,
		AuthMethod:    "api-key",
		Secret:        secret,
		GraphRevision: revision,
	})
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	bound, err := store.Bind(BindRequest{InstanceID: instanceID, Version: staged.Version, StageID: staged.StageID, GraphRevision: revision})
	if err != nil {
		t.Fatalf("bind: %v", err)
	}
	return bound
}

func TestStageIsWriteOnly(t *testing.T) {
	clock := newFakeClock()
	root := t.TempDir()
	store := newCredentialStore(t, root, 1, clock)
	staged, err := store.Stage(StageRequest{
		InstanceID:    credInstanceA,
		ProfileID:     credProfile,
		AuthMethod:    "api-key",
		Secret:        credSecretA,
		GraphRevision: 3,
	})
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	if staged.State != credentialStaged {
		t.Fatalf("state = %q, want staged", staged.State)
	}
	if staged.Fingerprint == "" || strings.Contains(staged.Fingerprint, credSecretA) {
		t.Fatalf("fingerprint = %q", staged.Fingerprint)
	}
	if len(staged.Fingerprint) != 16 {
		t.Fatalf("fingerprint length = %d, want 16", len(staged.Fingerprint))
	}
	raw, err := json.Marshal(staged)
	if err != nil {
		t.Fatalf("marshal info: %v", err)
	}
	if strings.Contains(string(raw), credSecretA) {
		t.Fatalf("credential info serialized the secret")
	}
	status, err := store.Status(credInstanceA)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	raw, _ = json.Marshal(status)
	if strings.Contains(string(raw), credSecretA) {
		t.Fatalf("status serialized the secret")
	}

	// The secret exists only in the protected volume, with owner-only modes.
	// The volume holds the identity key, the cross-process lock file and the
	// per-instance directory - nothing else, and no world-readable mode.
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("read volume: %v", err)
	}
	if len(entries) != 3 || !entries[0].IsDir() || entries[1].Name() != storeIdentityFile || entries[2].Name() != credentialVolumeLockFile {
		t.Fatalf("volume entries = %+v", entries)
	}
	info, err := os.Stat(filepath.Join(root, entries[0].Name()))
	if err != nil {
		t.Fatalf("stat instance dir: %v", err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("instance dir mode = %v, want 0700", info.Mode().Perm())
	}
	files, _ := os.ReadDir(filepath.Join(root, entries[0].Name()))
	sawSecret := false
	for _, f := range files {
		path := filepath.Join(root, entries[0].Name(), f.Name())
		stat, err := f.Info()
		if err != nil {
			continue
		}
		if stat.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %v, want 0600", f.Name(), stat.Mode().Perm())
		}
		body, _ := os.ReadFile(path)
		if strings.Contains(string(body), credSecretA) {
			sawSecret = true
			if !strings.HasSuffix(f.Name(), ".secret") {
				t.Fatalf("%s contains the secret", f.Name())
			}
		}
	}
	if !sawSecret {
		t.Fatalf("secret file was not written")
	}
}

func TestStageValidation(t *testing.T) {
	store := newCredentialStore(t, "", 1, newFakeClock())
	cases := []struct {
		name string
		req  StageRequest
		want error
	}{
		{"empty secret", StageRequest{InstanceID: credInstanceA, ProfileID: credProfile, Secret: ""}, ErrSecretEmpty},
		{"control characters", StageRequest{InstanceID: credInstanceA, ProfileID: credProfile, Secret: "sk\nkey"}, ErrSecretEmpty},
		{"oversized", StageRequest{InstanceID: credInstanceA, ProfileID: credProfile, Secret: strings.Repeat("x", maxSecretBytes+1)}, ErrSecretTooLarge},
		{"missing instance", StageRequest{ProfileID: credProfile, Secret: credSecretA}, ErrCredentialStore},
		{"missing profile", StageRequest{InstanceID: credInstanceA, Secret: credSecretA}, ErrCredentialStore},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := store.Stage(tc.req); !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestBindLifecycle(t *testing.T) {
	clock := newFakeClock()
	store := newCredentialStore(t, "", 1, clock)
	staged, err := store.Stage(StageRequest{InstanceID: credInstanceA, ProfileID: credProfile, AuthMethod: "api-key", Secret: credSecretA, GraphRevision: 5})
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	if _, err := store.AcquireLease(LeaseRequest{InstanceID: credInstanceA, Version: staged.Version, Owner: "turn-1", TTL: time.Hour}); !errors.Is(err, ErrCredentialNotBound) {
		t.Fatalf("lease on staged version error = %v, want ErrCredentialNotBound", err)
	}
	if _, err := store.Bind(BindRequest{InstanceID: credInstanceA, Version: staged.Version, StageID: staged.StageID, GraphRevision: 6}); !errors.Is(err, ErrGraphRevision) {
		t.Fatalf("bind with a stale revision error = %v, want ErrGraphRevision", err)
	}
	bound, err := store.Bind(BindRequest{InstanceID: credInstanceA, Version: staged.Version, StageID: staged.StageID, GraphRevision: 5})
	if err != nil {
		t.Fatalf("bind: %v", err)
	}
	if bound.State != credentialBound || bound.BoundAt == nil {
		t.Fatalf("bound info = %+v", bound)
	}
	if again, err := store.Bind(BindRequest{InstanceID: credInstanceA, Version: staged.Version, StageID: staged.StageID, GraphRevision: 5}); err != nil || again.State != credentialBound {
		t.Fatalf("idempotent bind = %+v, %v", again, err)
	}
	lease, err := store.AcquireLease(LeaseRequest{InstanceID: credInstanceA, Version: staged.Version, ProfileID: credProfile, Owner: "turn-1", TTL: time.Hour})
	if err != nil {
		t.Fatalf("acquire lease: %v", err)
	}
	if lease.Generation != 1 || lease.Owner != "turn-1" {
		t.Fatalf("lease = %+v", lease)
	}
	secret, info, err := store.Secret(lease.ID)
	if err != nil {
		t.Fatalf("read secret: %v", err)
	}
	if string(secret) != credSecretA {
		t.Fatalf("secret mismatch")
	}
	if info.Fingerprint != staged.Fingerprint {
		t.Fatalf("lease secret fingerprint changed")
	}
	if _, err := store.AcquireLease(LeaseRequest{InstanceID: credInstanceA, Version: staged.Version, ProfileID: "other-profile", Owner: "turn-2", TTL: time.Hour}); !errors.Is(err, ErrCredentialProfile) {
		t.Fatalf("cross-profile lease error = %v, want ErrCredentialProfile", err)
	}
	if _, err := store.AcquireLease(LeaseRequest{InstanceID: credInstanceA, Version: staged.Version, Owner: "turn-2", TTL: 0}); !errors.Is(err, ErrLeaseTTL) {
		t.Fatalf("zero TTL error = %v, want ErrLeaseTTL", err)
	}
}

func TestLeaseIsGenerationScoped(t *testing.T) {
	clock := newFakeClock()
	dir := filepath.Join(t.TempDir(), "volume")
	first := newCredentialStore(t, dir, 11, clock)
	staged := stageAndBind(t, first, credInstanceA, credProfile, credSecretA, 1)
	lease, err := first.AcquireLease(LeaseRequest{InstanceID: credInstanceA, Version: staged.Version, Owner: "turn-1", TTL: time.Hour})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	// A restarted runner has a new generation: the old lease cannot be used.
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second := newCredentialStore(t, dir, 12, clock)
	if _, _, err := second.Secret(lease.ID); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("stale-generation secret error = %v, want ErrLeaseNotFound", err)
	}
	fresh, err := second.AcquireLease(LeaseRequest{InstanceID: credInstanceA, Version: staged.Version, Owner: "turn-2", TTL: time.Hour})
	if err != nil {
		t.Fatalf("acquire after restart: %v", err)
	}
	if fresh.Generation != 12 {
		t.Fatalf("lease generation = %d, want 12", fresh.Generation)
	}
}

func TestRotateDrainAndRevokeScope(t *testing.T) {
	clock := newFakeClock()
	store := newCredentialStore(t, "", 1, clock)
	v1 := stageAndBind(t, store, credInstanceA, credProfile, credSecretA, 1)
	leaseV1, err := store.AcquireLease(LeaseRequest{InstanceID: credInstanceA, Version: v1.Version, Owner: "turn-v1", TTL: time.Hour})
	if err != nil {
		t.Fatalf("acquire v1: %v", err)
	}
	// Rotation: v2 binds, v1 drains.
	staged2, err := store.Stage(StageRequest{InstanceID: credInstanceA, ProfileID: credProfile, AuthMethod: "api-key", Secret: credSecretB, GraphRevision: 2})
	if err != nil {
		t.Fatalf("stage v2: %v", err)
	}
	v2, err := store.Bind(BindRequest{InstanceID: credInstanceA, Version: staged2.Version, StageID: staged2.StageID, GraphRevision: 2})
	if err != nil {
		t.Fatalf("bind v2: %v", err)
	}
	if v2.Version == v1.Version {
		t.Fatalf("versions are not distinct")
	}
	if _, err := store.AcquireLease(LeaseRequest{InstanceID: credInstanceA, Version: v1.Version, Owner: "turn-new", TTL: time.Hour}); !errors.Is(err, ErrCredentialNotBound) {
		t.Fatalf("new lease on retired version error = %v, want ErrCredentialNotBound", err)
	}
	leaseV2, err := store.AcquireLease(LeaseRequest{InstanceID: credInstanceA, Version: v2.Version, Owner: "turn-v2", TTL: time.Hour})
	if err != nil {
		t.Fatalf("acquire v2: %v", err)
	}
	// The retired version still serves its live turn.
	if secret, _, err := store.Secret(leaseV1.ID); err != nil || string(secret) != credSecretA {
		t.Fatalf("retired version secret = %q, %v", secret, err)
	}

	res, err := store.Revoke(RevokeRequest{InstanceID: credInstanceA, Version: v2.Version})
	if err != nil {
		t.Fatalf("revoke v2: %v", err)
	}
	if len(res.CancelledLeases) != 1 || res.CancelledLeases[0].Owner != "turn-v2" {
		t.Fatalf("revoke cancelled leases = %+v, want only turn-v2", res.CancelledLeases)
	}
	if _, _, err := store.Secret(leaseV2.ID); !errors.Is(err, ErrCredentialRevoked) {
		t.Fatalf("revoked version secret error = %v, want revoked", err)
	}
	if secret, _, err := store.Secret(leaseV1.ID); err != nil || string(secret) != credSecretA {
		t.Fatalf("revoking v2 disturbed v1: %q, %v", secret, err)
	}
	if _, err := store.AcquireLease(LeaseRequest{InstanceID: credInstanceA, Version: v2.Version, Owner: "turn-x", TTL: time.Hour}); !errors.Is(err, ErrCredentialRevoked) {
		t.Fatalf("lease on revoked version error = %v, want ErrCredentialRevoked", err)
	}
	res, err = store.Revoke(RevokeRequest{InstanceID: credInstanceA, Version: v1.Version})
	if err != nil {
		t.Fatalf("revoke v1: %v", err)
	}
	if len(res.CancelledLeases) != 1 || res.CancelledLeases[0].Owner != "turn-v1" {
		t.Fatalf("revoke v1 leases = %+v", res.CancelledLeases)
	}
	if res, err := store.Revoke(RevokeRequest{InstanceID: credInstanceA, Version: v1.Version}); err != nil || !res.AlreadyRevoked {
		t.Fatalf("idempotent revoke = %+v, %v", res, err)
	}
}

func TestRetiredVersionCollectedAfterLeaseDrain(t *testing.T) {
	clock := newFakeClock()
	store := newCredentialStore(t, "", 1, clock)
	v1 := stageAndBind(t, store, credInstanceA, credProfile, credSecretA, 1)
	lease, err := store.AcquireLease(LeaseRequest{InstanceID: credInstanceA, Version: v1.Version, Owner: "turn-1", TTL: time.Hour})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	v2 := stageAndBind(t, store, credInstanceA, credProfile, credSecretB, 2)
	if v2.Version == v1.Version {
		t.Fatalf("versions are not distinct")
	}
	store.ReleaseLease(lease.ID)
	status, err := store.Status(credInstanceA)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	for _, v := range status.Versions {
		if v.Version == v1.Version {
			t.Fatalf("drained retired version still present: %+v", status.Versions)
		}
	}
	if status.BoundVersion != v2.Version {
		t.Fatalf("bound version = %d, want %d", status.BoundVersion, v2.Version)
	}
}

func TestReconcileDropsAbandonedStageAfterCrash(t *testing.T) {
	clock := newFakeClock()
	dir := filepath.Join(t.TempDir(), "volume")
	first := newCredentialStore(t, dir, 1, clock)
	if _, err := first.Stage(StageRequest{InstanceID: credInstanceA, ProfileID: credProfile, AuthMethod: "api-key", Secret: credSecretA, GraphRevision: 1}); err != nil {
		t.Fatalf("stage: %v", err)
	}
	// Simulate a crash between stage and bind: a new generation loads the
	// volume and must not keep the abandoned secret.
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second := newCredentialStore(t, dir, 2, clock)
	if _, err := second.Status(credInstanceA); err != nil {
		t.Fatal(err)
	}
	if _, err := second.Reconcile(ReconcileRequest{}); err != nil {
		t.Fatal(err)
	}
	var secrets int
	_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.HasSuffix(path, ".secret") {
			secrets++
		}
		return nil
	})
	if secrets != 0 {
		t.Fatalf("abandoned secret file survived: %d", secrets)
	}
}

func TestReconcileDropsStageByTTL(t *testing.T) {
	clock := newFakeClock()
	store := newCredentialStore(t, "", 1, clock)
	staged, err := store.Stage(StageRequest{InstanceID: credInstanceA, ProfileID: credProfile, AuthMethod: "api-key", Secret: credSecretA, GraphRevision: 1})
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	res, err := store.Reconcile(ReconcileRequest{})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(res.Removed) != 0 {
		t.Fatalf("fresh stage was reclaimed too early: %+v", res.Removed)
	}
	clock.Advance(defaultStagedTTL + time.Second)
	res, err = store.Reconcile(ReconcileRequest{})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(res.Removed) != 1 || res.Removed[0].Version != staged.Version {
		t.Fatalf("stale stage not reclaimed: %+v", res.Removed)
	}
	if _, err := store.Bind(BindRequest{InstanceID: credInstanceA, Version: staged.Version, StageID: staged.StageID, GraphRevision: 1}); !errors.Is(err, ErrCredentialNotFound) {
		t.Fatalf("bind of a reclaimed stage error = %v", err)
	}
}

func TestBoundCredentialSurvivesRestart(t *testing.T) {
	clock := newFakeClock()
	dir := filepath.Join(t.TempDir(), "volume")
	first := newCredentialStore(t, dir, 1, clock)
	bound := stageAndBind(t, first, credInstanceA, credProfile, credSecretA, 9)
	_ = first.Close()

	second := newCredentialStore(t, dir, 2, clock)
	status, err := second.Status(credInstanceA)
	if err != nil {
		t.Fatalf("status after restart: %v", err)
	}
	if status.BoundVersion != bound.Version {
		t.Fatalf("bound version after restart = %d, want %d", status.BoundVersion, bound.Version)
	}
	lease, err := second.AcquireLease(LeaseRequest{InstanceID: credInstanceA, Version: bound.Version, Owner: "turn-restart", TTL: time.Hour})
	if err != nil {
		t.Fatalf("acquire after restart: %v", err)
	}
	secret, _, err := second.Secret(lease.ID)
	if err != nil || string(secret) != credSecretA {
		t.Fatalf("secret after restart = %q, %v", secret, err)
	}
}

func TestReconcileReportsMissingAndMismatched(t *testing.T) {
	clock := newFakeClock()
	store := newCredentialStore(t, "", 1, clock)
	bound := stageAndBind(t, store, credInstanceA, credProfile, credSecretA, 7)
	res, err := store.Reconcile(ReconcileRequest{References: []CredentialReference{
		{InstanceID: credInstanceA, Version: bound.Version, GraphRevision: 7, ProfileID: credProfile},
		{InstanceID: credInstanceB, Version: 1, GraphRevision: 7, ProfileID: credProfile},
	}})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(res.Retained) != 1 || res.Retained[0].Version != bound.Version {
		t.Fatalf("retained = %+v", res.Retained)
	}
	if len(res.Missing) != 1 || res.Missing[0].InstanceID != credInstanceB {
		t.Fatalf("missing = %+v", res.Missing)
	}
	if len(res.Mismatched) != 0 {
		t.Fatalf("mismatched = %+v", res.Mismatched)
	}
	res, err = store.Reconcile(ReconcileRequest{References: []CredentialReference{
		{InstanceID: credInstanceA, Version: bound.Version, GraphRevision: 8, ProfileID: credProfile},
	}})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(res.Mismatched) != 1 {
		t.Fatalf("revision mismatch not reported: %+v", res)
	}
}

func TestReconcileRemovesUnreferencedBoundVersion(t *testing.T) {
	clock := newFakeClock()
	store := newCredentialStore(t, "", 1, clock)
	bound := stageAndBind(t, store, credInstanceA, credProfile, credSecretA, 1)
	lease, err := store.AcquireLease(LeaseRequest{InstanceID: credInstanceA, Version: bound.Version, Owner: "turn-live", TTL: time.Hour})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	res, err := store.Reconcile(ReconcileRequest{})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(res.Removed) != 0 || len(res.Retained) != 1 {
		t.Fatalf("live lease version was removed or not retained: %+v", res)
	}
	// Releasing the last lease drains the retained version immediately.
	store.ReleaseLease(lease.ID)
	status, err := store.Status(credInstanceA)
	if err == nil && len(status.Versions) != 0 {
		t.Fatalf("drained version still reported: %+v", status.Versions)
	}
	res, err = store.Reconcile(ReconcileRequest{})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(res.Removed) != 0 {
		t.Fatalf("already-drained version reported as removed: %+v", res)
	}
}

func TestReconcileAndSweepExpireLeases(t *testing.T) {
	clock := newFakeClock()
	store := newCredentialStore(t, "", 1, clock)
	bound := stageAndBind(t, store, credInstanceA, credProfile, credSecretA, 1)
	lease, err := store.AcquireLease(LeaseRequest{InstanceID: credInstanceA, Version: bound.Version, Owner: "turn-expired", TTL: time.Minute})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	clock.Advance(2 * time.Minute)
	refs := []CredentialReference{{InstanceID: credInstanceA, Version: bound.Version, GraphRevision: 1}}
	res, err := store.Reconcile(ReconcileRequest{References: refs})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(res.ExpiredLeases) != 1 || res.ExpiredLeases[0].Owner != "turn-expired" && res.ExpiredLeases[0].ID != lease.ID {
		t.Fatalf("expired leases = %+v", res.ExpiredLeases)
	}
	// The expired identity stays recorded - access is denied by expiry, not
	// by removal - so a failed cancellation can still be retried.
	if _, _, err := store.Secret(lease.ID); !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("expired lease secret error = %v, want ErrLeaseExpired while the identity is preserved", err)
	}
	status, err := store.Status(credInstanceA)
	if err != nil || len(status.Versions) != 1 || status.Versions[0].Leases != 1 {
		t.Fatalf("status after reconcile expiry = %+v, %v; want the recorded identity", status, err)
	}
	// A repeated reconcile re-reports the same identity until cleanup
	// releases it (the cancellation retry path).
	res, err = store.Reconcile(ReconcileRequest{References: refs})
	if err != nil {
		t.Fatalf("repeat reconcile: %v", err)
	}
	if len(res.ExpiredLeases) != 1 || res.ExpiredLeases[0].ID != lease.ID {
		t.Fatalf("repeat reconcile expired = %+v, want the preserved identity retried", res.ExpiredLeases)
	}
	// The manager confirmed the process cleanup: the identity is cleared and
	// nothing is reported afterwards.
	store.ReleaseLease(lease.ID)
	res, err = store.Reconcile(ReconcileRequest{References: refs})
	if err != nil {
		t.Fatalf("reconcile after release: %v", err)
	}
	if len(res.ExpiredLeases) != 0 {
		t.Fatalf("expired leases after release = %+v, want none", res.ExpiredLeases)
	}
	if _, _, err := store.Secret(lease.ID); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("released lease secret error = %v, want ErrLeaseNotFound", err)
	}

	lease2, err := store.AcquireLease(LeaseRequest{InstanceID: credInstanceA, Version: bound.Version, Owner: "turn-sweep", TTL: time.Minute})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	clock.Advance(2 * time.Minute)
	expired := store.Sweep()
	if len(expired) != 1 || expired[0].ID != lease2.ID {
		t.Fatalf("sweep expired = %+v", expired)
	}
	if expired := store.Sweep(); len(expired) != 1 || expired[0].ID != lease2.ID {
		t.Fatalf("repeat sweep expired = %+v, want the preserved identity retried", expired)
	}
	store.ReleaseLease(lease2.ID)
	if expired := store.Sweep(); len(expired) != 0 {
		t.Fatalf("sweep after release = %+v, want none", expired)
	}
}

func TestReconcilePersistsPerInstanceAndReturnsExpiredLeasesOnFailure(t *testing.T) {
	clock := newFakeClock()
	store := newCredentialStore(t, "", 1, clock)
	a := stageAndBind(t, store, credInstanceA, credProfile, credSecretA, 3)
	b := stageAndBind(t, store, credInstanceB, credProfile, credSecretB, 4)
	lease, err := store.AcquireLease(LeaseRequest{InstanceID: credInstanceB, Version: b.Version, Owner: "turn-b", TTL: time.Second})
	if err != nil {
		t.Fatalf("acquire lease: %v", err)
	}
	clock.Advance(2 * time.Second)

	// A non-empty directory at state.json makes the atomic manifest rename fail
	// for B, after A has already committed its independent reconciliation.
	manifest := filepath.Join(store.instanceDir(credInstanceB), "state.json")
	if err := os.Remove(manifest); err != nil {
		t.Fatalf("remove B manifest: %v", err)
	}
	if err := os.Mkdir(manifest, 0o700); err != nil {
		t.Fatalf("replace B manifest with directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(manifest, "keep"), []byte("x"), 0o600); err != nil {
		t.Fatalf("make B manifest directory non-empty: %v", err)
	}

	res, err := store.Reconcile(ReconcileRequest{References: []CredentialReference{{InstanceID: credInstanceB, Version: b.Version, GraphRevision: 4, ProfileID: credProfile}}})
	if err == nil {
		t.Fatal("Reconcile succeeded despite B manifest failure")
	}
	if len(res.ExpiredLeases) != 1 || res.ExpiredLeases[0].ID != lease.ID {
		t.Fatalf("expired leases = %+v, want lease %s despite unrelated save failure", res.ExpiredLeases, lease.ID)
	}
	statusA, err := store.Status(credInstanceA)
	if err != nil {
		t.Fatalf("status A: %v", err)
	}
	if len(statusA.Versions) != 0 {
		t.Fatalf("A versions after committed reconciliation = %+v, want none", statusA.Versions)
	}
	statusB, err := store.Status(credInstanceB)
	if err != nil {
		t.Fatalf("status B: %v", err)
	}
	if len(statusB.Versions) != 1 || statusB.Versions[0].Leases != 1 {
		t.Fatalf("B memory after failed save = %+v, want unchanged lease-bearing state", statusB.Versions)
	}
	if len(res.Removed) != 1 || res.Removed[0].InstanceID != credInstanceA || res.Removed[0].Version != a.Version {
		t.Fatalf("removed entries = %+v, want only committed A removal", res.Removed)
	}
}

func TestRevokeReturnsCancellationLeasesWhenSecretEraseFails(t *testing.T) {
	clock := newFakeClock()
	store := newCredentialStore(t, "", 1, clock)
	bound := stageAndBind(t, store, credInstanceA, credProfile, credSecretA, 3)
	lease, err := store.AcquireLease(LeaseRequest{InstanceID: credInstanceA, Version: bound.Version, Owner: "turn-a", TTL: time.Minute})
	if err != nil {
		t.Fatalf("acquire lease: %v", err)
	}
	secret := store.secretPath(store.instanceDir(credInstanceA), bound.Version)
	if err := os.Remove(secret); err != nil {
		t.Fatalf("remove secret before fault injection: %v", err)
	}
	if err := os.Mkdir(secret, 0o700); err != nil {
		t.Fatalf("replace secret with directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(secret, "keep"), []byte("x"), 0o600); err != nil {
		t.Fatalf("make secret directory non-empty: %v", err)
	}

	res, err := store.Revoke(RevokeRequest{InstanceID: credInstanceA, Version: bound.Version})
	if err == nil {
		t.Fatal("Revoke succeeded despite secret erase failure")
	}
	if len(res.CancelledLeases) != 1 || res.CancelledLeases[0].ID != lease.ID {
		t.Fatalf("cancelled leases = %+v, want lease %s to still be cancelled", res.CancelledLeases, lease.ID)
	}
	status, err := store.Status(credInstanceA)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if status.BoundVersion != 0 || len(status.Versions) != 1 || status.Versions[0].State != credentialRevoked {
		t.Fatalf("revoked status = %+v, want revoked and unbound", status)
	}
}

func TestRevokeAllVersionsAndTombstone(t *testing.T) {
	clock := newFakeClock()
	store := newCredentialStore(t, "", 1, clock)
	v1 := stageAndBind(t, store, credInstanceA, credProfile, credSecretA, 1)
	if _, err := store.AcquireLease(LeaseRequest{InstanceID: credInstanceA, Version: v1.Version, Owner: "turn-1", TTL: time.Hour}); err != nil {
		t.Fatalf("acquire v1: %v", err)
	}
	staged, err := store.Stage(StageRequest{InstanceID: credInstanceA, ProfileID: credProfile, AuthMethod: "api-key", Secret: credSecretB, GraphRevision: 2})
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	v2, err := store.Bind(BindRequest{InstanceID: credInstanceA, Version: staged.Version, StageID: staged.StageID, GraphRevision: 2})
	if err != nil {
		t.Fatalf("bind: %v", err)
	}
	if _, err := store.AcquireLease(LeaseRequest{InstanceID: credInstanceA, Version: v2.Version, Owner: "turn-2", TTL: time.Hour}); err != nil {
		t.Fatalf("acquire v2: %v", err)
	}
	res, err := store.Revoke(RevokeRequest{InstanceID: credInstanceA})
	if err != nil {
		t.Fatalf("revoke all: %v", err)
	}
	if len(res.Info) != 2 || len(res.CancelledLeases) != 2 {
		t.Fatalf("revoke all result = %+v", res)
	}
	status, err := store.Status(credInstanceA)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	if status.BoundVersion != 0 {
		t.Fatalf("bound version after revoke = %d", status.BoundVersion)
	}
	for _, v := range status.Versions {
		if v.State != credentialRevoked {
			t.Fatalf("version %d state = %q, want revoked", v.Version, v.State)
		}
		if v.Version != v1.Version && v.Version != v2.Version {
			t.Fatalf("unexpected version %d", v.Version)
		}
	}
	if _, err := store.Revoke(RevokeRequest{InstanceID: "unknown"}); !errors.Is(err, ErrCredentialNotFound) {
		t.Fatalf("unknown instance revoke error = %v", err)
	}
	if _, err := store.Revoke(RevokeRequest{InstanceID: credInstanceA, Version: 99}); !errors.Is(err, ErrCredentialNotFound) {
		t.Fatalf("unknown version revoke error = %v", err)
	}
}

func TestSecretRequiresLiveLease(t *testing.T) {
	store := newCredentialStore(t, "", 1, newFakeClock())
	bound := stageAndBind(t, store, credInstanceA, credProfile, credSecretA, 1)
	if _, _, err := store.Secret("not-a-lease"); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("secret without lease error = %v", err)
	}
	lease, err := store.AcquireLease(LeaseRequest{InstanceID: credInstanceA, Version: bound.Version, Owner: "turn-1", TTL: time.Hour})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	store.ReleaseLease(lease.ID)
	if _, _, err := store.Secret(lease.ID); !errors.Is(err, ErrLeaseNotFound) {
		t.Fatalf("released lease secret error = %v", err)
	}
}

func TestClosedStoreRejectsWork(t *testing.T) {
	store := newCredentialStore(t, "", 1, newFakeClock())
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := store.Stage(StageRequest{InstanceID: credInstanceA, ProfileID: credProfile, Secret: credSecretA}); !errors.Is(err, ErrCredentialStore) {
		t.Fatalf("stage on closed store error = %v", err)
	}
	if _, err := store.AcquireLease(LeaseRequest{InstanceID: credInstanceA, Version: 1, Owner: "x", TTL: time.Minute}); !errors.Is(err, ErrCredentialStore) {
		t.Fatalf("lease on closed store error = %v", err)
	}
}

func TestCredentialManifestFailurePreservesAttempts(t *testing.T) {
	clock := newFakeClock()
	store := newCredentialStore(t, t.TempDir(), 1, clock)
	bound := stageAndBind(t, store, credInstanceA, credProfile, credSecretA, 1)
	lease, err := store.AcquireLease(LeaseRequest{InstanceID: credInstanceA, Version: bound.Version, Owner: "running", TTL: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	stage, err := store.Stage(StageRequest{InstanceID: credInstanceA, ProfileID: credProfile, Secret: credSecretB, GraphRevision: 2})
	if err != nil {
		t.Fatal(err)
	}
	bind := BindRequest{InstanceID: credInstanceA, Version: stage.Version, StageID: stage.StageID, GraphRevision: 2}
	path := filepath.Join(store.instanceDir(credInstanceA), "state.json")
	if err := os.Rename(path, path+".backup"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Bind(bind); err == nil {
		t.Fatal("bind succeeded with unwritable manifest")
	}
	if _, err := store.Revoke(RevokeRequest{InstanceID: credInstanceA}); err == nil {
		t.Fatal("revoke succeeded with unwritable manifest")
	}
	if secret, _, err := store.Secret(lease.ID); err != nil || string(secret) != credSecretA {
		t.Fatal("failed mutation lost live secret or lease")
	}
	clock.Advance(2 * time.Minute)
	if _, err := store.Reconcile(ReconcileRequest{}); err == nil {
		t.Fatal("reconcile succeeded with unwritable manifest")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".backup", path); err != nil {
		t.Fatal(err)
	}
	res, err := store.Reconcile(ReconcileRequest{})
	if err != nil || len(res.ExpiredLeases) != 1 || res.ExpiredLeases[0].ID != lease.ID {
		t.Fatalf("retry lost cancellation: %+v %v", res, err)
	}
}
func TestRecoveredStageRequiresDurableReferenceAndStageIdentity(t *testing.T) {
	clock := newFakeClock()
	dir := t.TempDir()
	first := newCredentialStore(t, dir, 1, clock)
	stage, err := first.Stage(StageRequest{InstanceID: credInstanceA, ProfileID: credProfile, GraphRevision: 1, Secret: credSecretA})
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second := newCredentialStore(t, dir, 2, clock)
	clock.Advance(time.Minute)
	second.Sweep()
	bind := BindRequest{InstanceID: credInstanceA, Version: stage.Version, StageID: stage.StageID, GraphRevision: 1}
	if _, err := second.Bind(bind); err == nil {
		t.Fatal("unreconciled stage was bound")
	}
	if _, err := second.Reconcile(ReconcileRequest{References: []CredentialReference{{InstanceID: credInstanceA, Version: stage.Version, GraphRevision: 1, ProfileID: credProfile}}}); err != nil {
		t.Fatal(err)
	}
	stale := bind
	stale.StageID = "unrelated"
	if _, err := second.Bind(stale); err == nil {
		t.Fatal("stale stage identity accepted")
	}
	if _, err := second.Bind(bind); err != nil {
		t.Fatal(err)
	}
	if _, err := second.Reconcile(ReconcileRequest{}); err != nil {
		t.Fatal(err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	third := newCredentialStore(t, dir, 3, clock)
	next, err := third.Stage(StageRequest{InstanceID: credInstanceA, ProfileID: credProfile, Secret: credSecretB})
	if err != nil || next.Version <= stage.Version {
		t.Fatalf("reused version: %+v %v", next, err)
	}
}

func TestRecoveredStageWaitsForAuthoritativeReconcile(t *testing.T) {
	clock := newFakeClock()
	dir := t.TempDir()
	first := newCredentialStore(t, dir, 1, clock)
	stage, err := first.Stage(StageRequest{InstanceID: credInstanceA, ProfileID: credProfile, GraphRevision: 1, Secret: credSecretA})
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second := newCredentialStore(t, dir, 2, clock)
	clock.Advance(defaultStagedTTL + time.Second)
	second.Sweep()
	status, err := second.Status(credInstanceA)
	if err != nil || len(status.Versions) != 1 || status.Versions[0].StageID != stage.StageID {
		t.Fatalf("recovered stage was removed before graph reconciliation: %+v, %v", status, err)
	}
	ref := CredentialReference{InstanceID: credInstanceA, Version: stage.Version, GraphRevision: 1, ProfileID: credProfile}
	if _, err := second.Reconcile(ReconcileRequest{References: []CredentialReference{ref}}); err != nil {
		t.Fatal(err)
	}
	if _, err := second.Bind(BindRequest{InstanceID: credInstanceA, Version: stage.Version, StageID: stage.StageID, GraphRevision: 1}); err != nil {
		t.Fatalf("committed recovered stage could not bind: %v", err)
	}
}

func TestRevokeRetryRetainsLeaseUntilRelease(t *testing.T) {
	store := newCredentialStore(t, t.TempDir(), 1, newFakeClock())
	bound := stageAndBind(t, store, credInstanceA, credProfile, credSecretA, 1)
	lease, err := store.AcquireLease(LeaseRequest{InstanceID: credInstanceA, Version: bound.Version, Owner: "turn", TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	req := RevokeRequest{InstanceID: credInstanceA, Version: bound.Version}
	first, err := store.Revoke(req)
	if err != nil || len(first.CancelledLeases) != 1 || first.CancelledLeases[0].ID != lease.ID {
		t.Fatalf("first revoke lost lease: %+v, %v", first, err)
	}
	second, err := store.Revoke(req)
	if err != nil || len(second.CancelledLeases) != 1 || second.CancelledLeases[0].ID != lease.ID {
		t.Fatalf("revoke retry lost live lease: %+v, %v", second, err)
	}
	store.ReleaseLease(lease.ID)
	third, err := store.Revoke(req)
	if err != nil || len(third.CancelledLeases) != 0 {
		t.Fatalf("released lease was returned again: %+v, %v", third, err)
	}
}

func TestReconcileRetriesFailedSecretDeletion(t *testing.T) {
	store := newCredentialStore(t, t.TempDir(), 1, newFakeClock())
	bound := stageAndBind(t, store, credInstanceA, credProfile, credSecretA, 1)
	secretPath := store.secretPath(store.instanceDir(credInstanceA), bound.Version)
	if err := os.Remove(secretPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(secretPath, 0700); err != nil {
		t.Fatal(err)
	}
	blocker := filepath.Join(secretPath, "keep")
	if err := os.WriteFile(blocker, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Reconcile(ReconcileRequest{}); err == nil {
		t.Fatal("reconcile acknowledged failed secret unlink")
	}
	status, err := store.Status(credInstanceA)
	if err != nil || len(status.Versions) != 1 || status.Versions[0].State != credentialRevoked {
		t.Fatalf("failed cleanup did not retain revoked tombstone: %+v, %v", status, err)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(secretPath); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Reconcile(ReconcileRequest{}); err != nil {
		t.Fatalf("reconcile retry: %v", err)
	}
	status, err = store.Status(credInstanceA)
	if err != nil || len(status.Versions) != 0 {
		t.Fatalf("successful cleanup did not remove tombstone: %+v, %v", status, err)
	}
}

func TestAcquireStagedLeaseRequiresStageIdentity(t *testing.T) {
	store := newCredentialStore(t, "", 1, newFakeClock())
	staged, err := store.Stage(StageRequest{
		InstanceID: "inst", ProfileID: "profile-1", AuthMethod: "api-key",
		Secret: "sk-secret", GraphRevision: 42,
	})
	if err != nil {
		t.Fatalf("stage: %v", err)
	}

	// A staged lease needs the exact stage identity: probes of not-yet-bound
	// credentials are management operations, not turn execution.
	lease, err := store.AcquireStagedLease(LeaseRequest{
		InstanceID: "inst", Version: staged.Version, ProfileID: "profile-1",
		Owner: "probe-1", TTL: time.Minute,
	}, staged.StageID)
	if err != nil {
		t.Fatalf("staged lease: %v", err)
	}
	secret, info, err := store.Secret(lease.ID)
	if err != nil {
		t.Fatalf("staged secret: %v", err)
	}
	if string(secret) != "sk-secret" {
		t.Fatalf("staged secret = %q", string(secret))
	}
	if info.State != credentialStaged {
		t.Fatalf("staged lease changed state to %q", info.State)
	}

	// Wrong stage identity is refused.
	if _, err := store.AcquireStagedLease(LeaseRequest{
		InstanceID: "inst", Version: staged.Version, ProfileID: "profile-1",
		Owner: "probe-2", TTL: time.Minute,
	}, "wrong-stage"); !errors.Is(err, ErrCredentialNotStaged) {
		t.Fatalf("wrong stage id = %v, want %v", err, ErrCredentialNotStaged)
	}

	// Bound versions refuse staged leases: a probe after bind uses the
	// ordinary lease path.
	if _, err := store.Bind(BindRequest{InstanceID: "inst", Version: staged.Version, StageID: staged.StageID, GraphRevision: 42}); err != nil {
		t.Fatalf("bind: %v", err)
	}
	if _, err := store.AcquireStagedLease(LeaseRequest{
		InstanceID: "inst", Version: staged.Version, ProfileID: "profile-1",
		Owner: "probe-3", TTL: time.Minute,
	}, staged.StageID); !errors.Is(err, ErrCredentialNotBound) {
		t.Fatalf("staged lease on bound version = %v, want %v", err, ErrCredentialNotBound)
	}

	// Revoked stages refuse every lease.
	other, err := store.Stage(StageRequest{
		InstanceID: "inst", ProfileID: "profile-1", AuthMethod: "api-key",
		Secret: "sk-other", GraphRevision: 43,
	})
	if err != nil {
		t.Fatalf("stage other: %v", err)
	}
	if _, err := store.Revoke(RevokeRequest{InstanceID: "inst", Version: other.Version}); err != nil {
		t.Fatalf("revoke other: %v", err)
	}
	if _, err := store.AcquireStagedLease(LeaseRequest{
		InstanceID: "inst", Version: other.Version, ProfileID: "profile-1",
		Owner: "probe-4", TTL: time.Minute,
	}, other.StageID); !errors.Is(err, ErrCredentialRevoked) {
		t.Fatalf("staged lease on revoked version = %v, want %v", err, ErrCredentialRevoked)
	}
}

func TestCredentialStoreIdentityPersistsAcrossRestart(t *testing.T) {
	root := t.TempDir()
	first := newCredentialStore(t, root, 1, newFakeClock())
	firstID := first.ID()
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second := newCredentialStore(t, root, 2, newFakeClock())
	unrelated := newCredentialStore(t, t.TempDir(), 2, newFakeClock())
	if firstID == "" || second.ID() != firstID || unrelated.ID() == firstID {
		t.Fatal("credential store identity did not follow the volume across runner generations")
	}
	info, err := os.Stat(filepath.Join(root, storeIdentityFile))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("store identity key has unexpected file metadata: %v, %v", info, err)
	}
}

func TestExactRevisionZeroCannotRevokeReplacement(t *testing.T) {
	creds := newCredentialStore(t, t.TempDir(), 1, newFakeClock())
	stage, err := creds.Stage(StageRequest{
		InstanceID: credInstanceA, ProfileID: credProfile, AuthMethod: "api-key",
		Secret: credSecretA, GraphRevision: 8,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := creds.Bind(BindRequest{
		StageID: stage.StageID, InstanceID: stage.InstanceID, Version: stage.Version, GraphRevision: stage.GraphRevision,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := creds.Reconcile(ReconcileRequest{ReferencesOnly: true}); err != nil {
		t.Fatal(err)
	}
	req := RevokeRequest{InstanceID: stage.InstanceID, Version: stage.Version, GraphRevision: 0, MatchGraphRevision: true}
	if _, err := creds.Revoke(req); !errors.Is(err, ErrGraphRevision) {
		t.Fatalf("legacy revision-zero intent matched a replacement: %v", err)
	}
	status, err := creds.Status(stage.InstanceID)
	if err != nil || status.BoundVersion != stage.Version {
		t.Fatalf("replacement stopped serving: %+v, %v", status, err)
	}
}

func TestPreallocatedStageIDRecoversLostStageResponseAcrossRestart(t *testing.T) {
	root := t.TempDir()
	clock := newFakeClock()
	creds := newCredentialStore(t, root, 1, clock)
	const stageID = "46be6e13adcf49019f89bca411a0beff"
	stage, err := creds.Stage(StageRequest{
		InstanceID: credInstanceA, ProfileID: credProfile, AuthMethod: "api-key",
		Secret: credSecretA, GraphRevision: 8, StageID: stageID,
	})
	if err != nil {
		t.Fatal(err)
	}
	lease, err := creds.AcquireStagedLease(LeaseRequest{
		InstanceID: stage.InstanceID, Version: stage.Version, ProfileID: stage.ProfileID, Owner: "probe", TTL: time.Minute,
	}, stageID)
	if err != nil {
		t.Fatal(err)
	}
	if err := creds.protectProbedStage(lease.ID, stageID); err != nil {
		t.Fatal(err)
	}
	if err := creds.Close(); err != nil {
		t.Fatal(err)
	}
	restarted := newCredentialStore(t, root, 2, clock)
	clock.Advance(24 * time.Hour)
	restarted.Sweep()
	req := RevokeRequest{InstanceID: credInstanceA, StageID: stageID, GraphRevision: 9, MatchGraphRevision: true}
	if _, err := restarted.Revoke(req); !errors.Is(err, ErrGraphRevision) {
		t.Fatalf("cleanup accepted a mismatching revision: %v", err)
	}
	req.GraphRevision = 8
	result, err := restarted.Revoke(req)
	if err != nil || len(result.Info) != 1 || result.Info[0].State != credentialRevoked {
		t.Fatalf("could not reclaim the orphan by its preallocated identity: %+v, %v", result, err)
	}
}

// ----------------------------------------------------------------------------
// Startup hygiene: abandoned temporary files, exclusive volume ownership
// ----------------------------------------------------------------------------

// TestStartupRemovesAbandonedTemporarySecretFiles proves a crash between the
// atomic write and its rename cannot leave secret-bearing temporary files on
// the volume: the next open sweeps them while live secrets survive.
func TestStartupRemovesAbandonedTemporarySecretFiles(t *testing.T) {
	root := t.TempDir()
	clock := newFakeClock()
	first := newCredentialStore(t, root, 1, clock)
	bound := stageAndBind(t, first, credInstanceA, credProfile, credSecretA, 9)
	dir := first.instanceDir(credInstanceA)
	if err := os.WriteFile(filepath.Join(dir, "v000009.secret.tmp"), []byte(credSecretB), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "state.json.tmp"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".store-identity-abandoned"), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	second := newCredentialStore(t, root, 2, clock)
	if _, err := os.Stat(filepath.Join(dir, "v000009.secret.tmp")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("abandoned secret temporary survived startup: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "state.json.tmp")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("abandoned manifest temporary survived startup: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".store-identity-abandoned")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("abandoned identity temporary survived startup: %v", err)
	}
	// The live credential and the volume identity survive the sweep.
	secret, info, err := second.Secret(mustLease(t, second, bound))
	if err != nil || string(secret) != credSecretA || info.State != credentialBound {
		t.Fatalf("live credential damaged by startup sweep: %v %v", err, info)
	}
	if _, err := os.Stat(filepath.Join(root, storeIdentityFile)); err != nil {
		t.Fatalf("volume identity removed by startup sweep: %v", err)
	}
}

func mustLease(t *testing.T, store *CredentialStore, info CredentialInfo) string {
	t.Helper()
	lease, err := store.AcquireLease(LeaseRequest{InstanceID: info.InstanceID, Version: info.Version, ProfileID: info.ProfileID, Owner: "turn", TTL: time.Minute})
	if err != nil {
		t.Fatalf("acquire lease: %v", err)
	}
	return lease.ID
}

func TestCredentialVolumeLockSurvivesAgeAndReleasesOnProcessDeath(t *testing.T) {
	const helperDirEnv = "ACP_CREDENTIAL_LOCK_TEST_DIR"
	if dir := os.Getenv(helperDirEnv); dir != "" {
		release, err := lockCredentialVolumeFile(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		fmt.Fprintln(os.Stdout, "locked")
		// Stay alive until killed by the parent or its input pipe closes.
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}

	dir := t.TempDir()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestCredentialVolumeLockSurvivesAgeAndReleasesOnProcessDeath$")
	cmd.Env = append(os.Environ(), helperDirEnv+"="+dir)
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || strings.TrimSpace(line) != "locked" {
		t.Fatalf("lock owner did not start: %q, %v", line, err)
	}

	// Advancing the lock file's apparent age must not let a second process
	// take ownership while the child still holds the lock.
	path := filepath.Join(dir, credentialVolumeLockFile)
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	if release, err := lockCredentialVolumeFile(dir); !errors.Is(err, ErrCredentialStoreHeld) {
		if release != nil {
			release()
		}
		t.Fatalf("second holder error = %v, want ErrCredentialStoreHeld", err)
	}
	// Use a fresh modification time to check that an abandoned lock does
	// not require waiting for its file to age before a restart.
	now := time.Now()
	if err := os.Chtimes(path, now, now); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if _, ok := cmd.Wait().(*exec.ExitError); !ok {
		t.Fatal("expected the lock owner to exit after being killed")
	}
	// Windows can finish releasing a killed process's kernel lock after
	// Wait returns. Allow for that delay without relying on the file's age.
	deadline := time.Now().Add(2 * time.Second)
	for {
		release, err := lockCredentialVolumeFile(dir)
		if err == nil {
			release()
			break
		}
		if !errors.Is(err, ErrCredentialStoreHeld) || time.Now().After(deadline) {
			t.Fatalf("lock after process death: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCredentialStoreRejectsSecondOpenUntilClose(t *testing.T) {
	dir := t.TempDir()
	first := newCredentialStore(t, dir, 1, newFakeClock())
	bound := stageAndBind(t, first, credInstanceA, credProfile, credSecretA, 9)

	if second, err := OpenCredentialStore(dir, 2); !errors.Is(err, ErrCredentialStoreHeld) {
		if second != nil {
			_ = second.Close()
		}
		t.Fatalf("second store open = %v, want ErrCredentialStoreHeld", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	restarted := newCredentialStore(t, dir, 2, newFakeClock())
	// Closing the old store again cannot release the new owner's lock.
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	if third, err := OpenCredentialStore(dir, 3); !errors.Is(err, ErrCredentialStoreHeld) {
		if third != nil {
			_ = third.Close()
		}
		t.Fatalf("third store open = %v, want ErrCredentialStoreHeld", err)
	}
	secret, _, err := restarted.Secret(mustLease(t, restarted, bound))
	if err != nil || string(secret) != credSecretA {
		t.Fatalf("credential did not survive restart: %v", err)
	}
}

// TestCredentialStoreRejectsForeignOwnedDirectory fails closed when the
// credential directory belongs to another user: a runner must never serve
// (or overwrite) a volume another account owns.
func TestCredentialStoreRejectsForeignOwnedDirectory(t *testing.T) {
	if !directoryOwnershipCheckable {
		t.Skip("directory ownership is not enforced on this platform")
	}
	dir := t.TempDir()
	previous := verifyCredentialVolumeOwner
	verifyCredentialVolumeOwner = func(string) error { return ErrCredentialStoreOwner }
	t.Cleanup(func() { verifyCredentialVolumeOwner = previous })
	if _, err := OpenCredentialStore(dir, 3); !errors.Is(err, ErrCredentialStoreOwner) {
		t.Fatalf("foreign-owned directory error = %v, want ErrCredentialStoreOwner", err)
	}
	// A rejected open must not leave a lock behind that blocks the next
	// legitimate open.
	verifyCredentialVolumeOwner = previous
	if store, err := OpenCredentialStore(dir, 3); err != nil {
		t.Fatalf("open after the ownership rejection: %v", err)
	} else {
		_ = store.Close()
	}
}

// ----------------------------------------------------------------------------
// Retire: predecessor cleanup with lease drain
// ----------------------------------------------------------------------------

// TestRetireDrainsBoundPredecessor proves the predecessor cleanup action: a
// bound version retires (keeps serving its live turns) and refuses new
// leases, exactly like a rotation's implicit retirement, and the drain is
// collected once the last lease releases.
func TestRetireDrainsBoundPredecessor(t *testing.T) {
	store := newCredentialStore(t, "", 5, newFakeClock())
	bound := stageAndBind(t, store, credInstanceA, credProfile, credSecretA, 9)
	leaseID := mustLease(t, store, bound)

	res, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: bound.Version, GraphRevision: 9, MatchGraphRevision: true})
	if err != nil {
		t.Fatalf("retire: %v", err)
	}
	if res.Info.State != credentialRetired || res.AlreadyDraining {
		t.Fatalf("retire result = %+v, want a fresh drain", res)
	}
	// The in-flight turn keeps its secret until cleanup releases the lease.
	secret, _, err := store.Secret(leaseID)
	if err != nil || string(secret) != credSecretA {
		t.Fatalf("retired predecessor stopped serving a live lease: %v", err)
	}
	if _, err := store.AcquireLease(LeaseRequest{InstanceID: credInstanceA, Version: bound.Version, ProfileID: credProfile, Owner: "turn-2", TTL: time.Minute}); !errors.Is(err, ErrCredentialNotBound) {
		t.Fatalf("retired predecessor granted a new lease: %v", err)
	}
	store.ReleaseLease(leaseID)
	status, err := store.Status(credInstanceA)
	if err != nil || len(status.Versions) != 0 {
		t.Fatalf("drained predecessor not collected: %+v, %v", status, err)
	}
}

// TestRetireIsIdempotent covers the reconciliation races: retiring an
// already-draining version and an already-revoked one are both successful
// no-ops, and a mismatching revision is refused.
func TestRetireIsIdempotent(t *testing.T) {
	store := newCredentialStore(t, "", 5, newFakeClock())
	bound := stageAndBind(t, store, credInstanceA, credProfile, credSecretA, 9)
	revoked, err := store.Stage(StageRequest{InstanceID: credInstanceB, ProfileID: credProfile, AuthMethod: "api-key", Secret: credSecretB, GraphRevision: 4, StageID: mustStageID()})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: bound.Version, GraphRevision: 9, MatchGraphRevision: true}); err != nil {
		t.Fatal(err)
	}
	second, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: bound.Version, GraphRevision: 9, MatchGraphRevision: true})
	if err != nil || !second.AlreadyDraining || second.Info.State != credentialRetired {
		t.Fatalf("second retire = %+v, %v; want AlreadyDraining", second, err)
	}
	if _, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: bound.Version, GraphRevision: 8, MatchGraphRevision: true}); !errors.Is(err, ErrGraphRevision) {
		t.Fatalf("retire accepted a mismatching revision: %v", err)
	}
	// A staged predecessor that lost the race is revoked (its probe leases
	// are reported so the caller can cancel them), and re-retiring it is a
	// successful no-op.
	staged, err := store.Retire(RetireRequest{InstanceID: credInstanceB, Version: revoked.Version, GraphRevision: 4, MatchGraphRevision: true})
	if err != nil || staged.Info.State != credentialRevoked {
		t.Fatalf("staged predecessor retire = %+v, %v; want revoked", staged, err)
	}
	again, err := store.Retire(RetireRequest{InstanceID: credInstanceB, Version: revoked.Version, GraphRevision: 4, MatchGraphRevision: true})
	if err != nil || !again.AlreadyRevoked {
		t.Fatalf("re-retire of a revoked predecessor = %+v, %v; want AlreadyRevoked", again, err)
	}
	if _, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: 404, GraphRevision: 9, MatchGraphRevision: true}); !errors.Is(err, ErrCredentialNotFound) {
		t.Fatalf("missing predecessor retire = %v, want ErrCredentialNotFound", err)
	}
}

func mustStageID() string {
	id, err := randomID()
	if err != nil {
		panic(err)
	}
	return id
}

// ----------------------------------------------------------------------------
// Remaining security audit findings: retire completion honesty, protected
// stages, startup hygiene fail-closed, drained tombstones
// ----------------------------------------------------------------------------

// stageProtectedForProbe stages one version, leases it for a management
// probe and marks the probe verified, which makes the stage protected: it
// may only be retired or revoked behind an exact graph revision match.
func stageProtectedForProbe(t *testing.T, store *CredentialStore, instance string, revision uint64) CredentialInfo {
	t.Helper()
	staged, err := store.Stage(StageRequest{
		InstanceID: instance, ProfileID: credProfile, AuthMethod: "api-key",
		Secret: credSecretA, GraphRevision: revision, StageID: mustStageID(),
	})
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	lease, err := store.AcquireStagedLease(LeaseRequest{
		InstanceID: instance, Version: staged.Version, Owner: "probe", TTL: time.Hour,
	}, staged.StageID)
	if err != nil {
		t.Fatalf("staged probe lease: %v", err)
	}
	if err := store.protectProbedStage(lease.ID, staged.StageID); err != nil {
		t.Fatalf("protect probed stage: %v", err)
	}
	return staged
}

// blockSecretDeletion replaces a secret file with a non-empty directory so
// every deletion attempt fails until unblockSecretDeletion clears it.
func blockSecretDeletion(t *testing.T, store *CredentialStore, instance string, version uint64) string {
	t.Helper()
	secret := store.secretPath(store.instanceDir(instance), version)
	if err := os.Remove(secret); err != nil {
		t.Fatalf("remove secret before fault injection: %v", err)
	}
	if err := os.Mkdir(secret, 0o700); err != nil {
		t.Fatalf("replace secret with directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(secret, "keep"), []byte("x"), 0o600); err != nil {
		t.Fatalf("make secret directory non-empty: %v", err)
	}
	return secret
}

// TestRetireRequiresRevisionForProtectedStage: a probe-verified stage is
// protected exactly like a scoped revoke - an unpinned retire must never
// revoke a live enrollment's stage, while the exact revision match drains
// it as usual.
func TestRetireRequiresRevisionForProtectedStage(t *testing.T) {
	store := newCredentialStore(t, "", 5, newFakeClock())
	staged := stageProtectedForProbe(t, store, credInstanceA, 9)

	if _, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: staged.Version}); !errors.Is(err, ErrCredentialNotBound) {
		t.Fatalf("unpinned retire of a protected stage = %v, want ErrCredentialNotBound", err)
	}
	if _, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: staged.Version, GraphRevision: 8, MatchGraphRevision: true}); !errors.Is(err, ErrGraphRevision) {
		t.Fatalf("mismatching-revision retire of a protected stage = %v, want ErrGraphRevision", err)
	}
	res, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: staged.Version, GraphRevision: 9, MatchGraphRevision: true})
	if err != nil || res.Info.State != credentialRevoked {
		t.Fatalf("revision-pinned retire of a protected stage = %+v, %v; want revoked", res, err)
	}
	if len(res.CancelledLeases) != 1 {
		t.Fatalf("protected stage retire lost the probe lease: %+v", res)
	}
}

// TestRetireRetryKeepsTombstoneUntilDeletionConfirmed: a retire whose secret
// deletion fails must not report completion, and its idempotent retry must
// keep the durable revoked tombstone, retry the deletion and hand the
// probe's cancellation identity back until deletion is confirmed and the
// caller releases the lease.
func TestRetireRetryKeepsTombstoneUntilDeletionConfirmed(t *testing.T) {
	store := newCredentialStore(t, t.TempDir(), 5, newFakeClock())
	staged := stageProtectedForProbe(t, store, credInstanceA, 9)
	secret := blockSecretDeletion(t, store, credInstanceA, staged.Version)
	req := RetireRequest{InstanceID: credInstanceA, Version: staged.Version, GraphRevision: 9, MatchGraphRevision: true}

	first, err := store.Retire(req)
	if err == nil {
		t.Fatal("retire reported completion although the secret deletion failed")
	}
	if first.Info.State != credentialRevoked || len(first.CancelledLeases) != 1 {
		t.Fatalf("failed retire result = %+v, want the revoked tombstone and the probe lease", first)
	}
	status, err := store.Status(credInstanceA)
	if err != nil || len(status.Versions) != 1 || status.Versions[0].State != credentialRevoked {
		t.Fatalf("durable tombstone after the failed deletion = %+v, %v", status, err)
	}

	// The retry must not report completion while the deletion keeps failing
	// and must re-report the probe's cancellation identity so a previously
	// failed probe cancellation is retried.
	second, err := store.Retire(req)
	if err == nil {
		t.Fatal("retire retry reported completion although the deletion still failed")
	}
	if !second.AlreadyRevoked || len(second.CancelledLeases) != 1 || second.CancelledLeases[0].InstanceID != credInstanceA {
		t.Fatalf("retire retry = %+v, want AlreadyRevoked with the preserved cancellation identity", second)
	}

	// Once the deletion succeeds the retry completes, and the cancellation
	// identity keeps coming back until the caller releases it.
	if err := os.RemoveAll(secret); err != nil {
		t.Fatalf("clear the deletion fault: %v", err)
	}
	third, err := store.Retire(req)
	if err != nil {
		t.Fatalf("retire retry after the fault cleared: %v", err)
	}
	if !third.AlreadyRevoked || len(third.CancelledLeases) != 1 {
		t.Fatalf("completed retire = %+v, want the preserved cancellation identity", third)
	}
	if _, err := os.Stat(secret); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("secret survived the completed retire: %v", err)
	}

	// A fourth retire is a clean no-op while the probe lease is still
	// recorded; once the caller releases it (the runner's cancel path) the
	// periodic sweep collects the drained tombstone.
	fourth, err := store.Retire(req)
	if err != nil || len(fourth.CancelledLeases) != 1 {
		t.Fatalf("retire before the probe released its lease = %+v, %v", fourth, err)
	}
	store.ReleaseLease(third.CancelledLeases[0].ID)
	store.Sweep()
	status, err = store.Status(credInstanceA)
	if err != nil || len(status.Versions) != 0 {
		t.Fatalf("drained tombstone not collected after the probe lease released: %+v, %v", status, err)
	}
}

// TestDrainedVersionKeepsTombstoneWhenSecretEraseFails: the drain of a
// retired predecessor must not drop its manifest tombstone while the secret
// file survives on disk - the periodic sweep retries the deletion instead
// of leaving an unaccounted secret behind.
func TestDrainedVersionKeepsTombstoneWhenSecretEraseFails(t *testing.T) {
	store := newCredentialStore(t, t.TempDir(), 5, newFakeClock())
	bound := stageAndBind(t, store, credInstanceA, credProfile, credSecretA, 9)
	leaseID := mustLease(t, store, bound)
	secret := blockSecretDeletion(t, store, credInstanceA, bound.Version)
	if _, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: bound.Version, GraphRevision: 9, MatchGraphRevision: true}); err != nil {
		t.Fatalf("retire bound predecessor: %v", err)
	}

	// The last lease drains, but the tombstone must survive the failed
	// secret deletion.
	store.ReleaseLease(leaseID)
	status, err := store.Status(credInstanceA)
	if err != nil || len(status.Versions) != 1 || status.Versions[0].State != credentialRevoked {
		t.Fatalf("drained version dropped despite failed secret erase: %+v, %v", status, err)
	}
	store.Sweep()
	status, err = store.Status(credInstanceA)
	if err != nil || len(status.Versions) != 1 || status.Versions[0].State != credentialRevoked {
		t.Fatalf("sweep dropped the tombstone despite failed secret erase: %+v, %v", status, err)
	}

	// Once the deletion succeeds the sweep collects the tombstone.
	if err := os.RemoveAll(secret); err != nil {
		t.Fatalf("clear the deletion fault: %v", err)
	}
	store.Sweep()
	status, err = store.Status(credInstanceA)
	if err != nil || len(status.Versions) != 0 {
		t.Fatalf("tombstone not collected after the deletion succeeded: %+v, %v", status, err)
	}
}

// TestStartupFailsClosedWhenTempCleanupFails: the startup sweep of
// abandoned atomic-write temporaries must surface removal failures and fail
// closed instead of leaving secret-bearing leftovers behind.
func TestStartupFailsClosedWhenTempCleanupFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("permission-based fault injection is not enforced on this platform")
	}
	dir := t.TempDir()
	store := newCredentialStore(t, dir, 3, newFakeClock())
	if _, err := store.Stage(StageRequest{
		InstanceID: credInstanceA, ProfileID: credProfile, AuthMethod: "api-key",
		Secret: credSecretA, GraphRevision: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store before restart: %v", err)
	}

	// An abandoned non-empty store-identity temporary cannot be removed:
	// startup must fail closed.
	identityTemp := filepath.Join(dir, ".store-identity-crash")
	if err := os.Mkdir(identityTemp, 0o700); err != nil {
		t.Fatalf("create abandoned identity temporary: %v", err)
	}
	if err := os.WriteFile(filepath.Join(identityTemp, "seed"), []byte("x"), 0o600); err != nil {
		t.Fatalf("fill abandoned identity temporary: %v", err)
	}
	if _, err := OpenCredentialStore(dir, 3); err == nil {
		t.Fatal("startup succeeded although an abandoned identity temporary cannot be removed")
	}
	if err := os.RemoveAll(identityTemp); err != nil {
		t.Fatalf("clear the identity fault: %v", err)
	}

	// An orphaned instance directory (crash between mkdir and manifest
	// write) whose secret cannot be removed fails startup too.
	orphan := filepath.Join(dir, "i-orphan")
	if err := os.Mkdir(orphan, 0o700); err != nil {
		t.Fatalf("create orphaned instance directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(orphan, "v000001.secret"), []byte("leftover"), 0o600); err != nil {
		t.Fatalf("create orphaned secret: %v", err)
	}
	if err := os.Chmod(orphan, 0o500); err != nil {
		t.Fatalf("restrict orphaned directory: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(orphan, 0o700) })
	if _, err := OpenCredentialStore(dir, 3); err == nil {
		t.Fatal("startup succeeded although an orphaned secret cannot be removed")
	}

	// With the fault cleared the same startup sweeps the leftovers.
	if err := os.Chmod(orphan, 0o700); err != nil {
		t.Fatalf("restore orphaned directory permissions: %v", err)
	}
	reopened, err := OpenCredentialStore(dir, 3, WithClock(newFakeClock().Now))
	if err != nil {
		t.Fatalf("startup after the faults cleared: %v", err)
	}
	defer reopened.Close()
	if _, err := os.Stat(filepath.Join(orphan, "v000001.secret")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphaned secret survived the startup sweep: %v", err)
	}
	if _, err := os.Stat(store.secretPath(store.instanceDir(credInstanceA), 1)); err != nil {
		t.Fatalf("live secret did not survive the startup sweep: %v", err)
	}
}

// ----------------------------------------------------------------------------
// Security recheck: expired-lease identity preservation (P1), bound-version
// retirement pin and staged-cleanup stage identity (P2), orphan temp
// directories (P3)
// ----------------------------------------------------------------------------

// TestSweepPreservesExpiredLeaseUntilReapConfirmed: an expired lease on a
// draining predecessor must keep its cancellation identity - the sweep
// re-reports it every pass so a failed cancellation is retried - and the
// version's reap stays delayed until the manager confirms the process
// cleanup by releasing the lease.
func TestSweepPreservesExpiredLeaseUntilReapConfirmed(t *testing.T) {
	clock := newFakeClock()
	store := newCredentialStore(t, "", 5, clock)
	bound := stageAndBind(t, store, credInstanceA, credProfile, credSecretA, 9)
	lease, err := store.AcquireLease(LeaseRequest{InstanceID: credInstanceA, Version: bound.Version, Owner: "turn-drain", TTL: time.Minute})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	if _, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: bound.Version, GraphRevision: 9, MatchGraphRevision: true}); err != nil {
		t.Fatalf("retire the predecessor: %v", err)
	}
	clock.Advance(2 * time.Minute)

	expired := store.Sweep()
	if len(expired) != 1 || expired[0].ID != lease.ID {
		t.Fatalf("sweep expired = %+v, want the expired lease reported", expired)
	}
	status, err := store.Status(credInstanceA)
	if err != nil || len(status.Versions) != 1 || status.Versions[0].State != credentialRetired || status.Versions[0].Leases != 1 {
		t.Fatalf("status after expiry = %+v, %v; want the drained predecessor holding the recorded identity (delayed reap)", status, err)
	}
	if again := store.Sweep(); len(again) != 1 || again[0].ID != lease.ID {
		t.Fatalf("repeat sweep = %+v, want the preserved identity re-reported for the cancellation retry", again)
	}
	if _, _, err := store.Secret(lease.ID); !errors.Is(err, ErrLeaseExpired) {
		t.Fatalf("expired lease secret error = %v, want ErrLeaseExpired while the identity is recorded", err)
	}

	// The manager confirmed the actual process cleanup: the identity is
	// cleared and the delayed reap completes.
	store.ReleaseLease(lease.ID)
	if expired := store.Sweep(); len(expired) != 0 {
		t.Fatalf("sweep after the confirmed cleanup = %+v, want none", expired)
	}
	status, err = store.Status(credInstanceA)
	if err != nil || len(status.Versions) != 0 {
		t.Fatalf("status after the confirmed cleanup = %+v, %v; want the predecessor reaped", status, err)
	}
}

// TestRetireRetryReReportsExpiredProbeLease: a staged cleanup's probe lease
// that expired before its cancellation completed must stay recorded, so the
// retire retry re-reports the identity (with its process reap retried by the
// caller) and the revoked tombstone's reap stays delayed until the release.
func TestRetireRetryReReportsExpiredProbeLease(t *testing.T) {
	clock := newFakeClock()
	store := newCredentialStore(t, t.TempDir(), 5, clock)
	staged := stageProtectedForProbe(t, store, credInstanceA, 9)
	// The protected stage holds an hour-long probe lease; expire it so the
	// retire below meets an already-expired identity.
	clock.Advance(2 * time.Hour)

	res, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: staged.Version, GraphRevision: 9, MatchGraphRevision: true})
	if err != nil {
		t.Fatalf("retire with the expired probe lease: %v", err)
	}
	if res.Info.State != credentialRevoked || len(res.CancelledLeases) != 1 {
		t.Fatalf("retire = %+v, want the expired probe identity re-reported", res)
	}
	leaseID := res.CancelledLeases[0].ID
	status, err := store.Status(credInstanceA)
	if err != nil || len(status.Versions) != 1 || status.Versions[0].State != credentialRevoked || status.Versions[0].Leases != 1 {
		t.Fatalf("tombstone after retire = %+v, %v; want the identity recorded on the tombstone (delayed reap)", status, err)
	}

	// The periodic sweep keeps retrying the expired probe cancellation and
	// never reaps the tombstone while the identity is unreleased.
	for i := 0; i < 2; i++ {
		expired := store.Sweep()
		if len(expired) != 1 || expired[0].ID != leaseID {
			t.Fatalf("sweep %d = %+v, want the preserved expired identity", i, expired)
		}
		status, err := store.Status(credInstanceA)
		if err != nil || len(status.Versions) != 1 || status.Versions[0].Leases != 1 {
			t.Fatalf("tombstone reaped before cleanup confirmed: %+v, %v", status, err)
		}
	}

	// A pinned retire retry still re-reports the identity after expiry.
	retry, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: staged.Version, GraphRevision: 9, MatchGraphRevision: true})
	if err != nil || !retry.AlreadyRevoked || len(retry.CancelledLeases) != 1 || retry.CancelledLeases[0].ID != leaseID {
		t.Fatalf("retire retry after expiry = %+v, %v; want the preserved identity", retry, err)
	}

	// The caller confirmed the probe's process cleanup: the identity clears
	// and the delayed reap completes.
	store.ReleaseLease(leaseID)
	if expired := store.Sweep(); len(expired) != 0 {
		t.Fatalf("sweep after the confirmed cleanup = %+v, want none", expired)
	}
	status, err = store.Status(credInstanceA)
	if err != nil || len(status.Versions) != 0 {
		t.Fatalf("tombstone after the confirmed cleanup = %+v, %v; want it reaped", status, err)
	}
}

// TestReconcileDelaysReapOfUnreferencedVersionUntilRelease: a full
// reconcile that finds an unreferenced draining version with an expired
// lease must report the lease for cancellation, keep the version's
// tombstone, and delay the reap until the release confirms the cleanup.
func TestReconcileDelaysReapOfUnreferencedVersionUntilRelease(t *testing.T) {
	clock := newFakeClock()
	store := newCredentialStore(t, "", 5, clock)
	bound := stageAndBind(t, store, credInstanceA, credProfile, credSecretA, 7)
	lease, err := store.AcquireLease(LeaseRequest{InstanceID: credInstanceA, Version: bound.Version, Owner: "turn-lost", TTL: time.Minute})
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	clock.Advance(2 * time.Minute)

	// The version is unreferenced by the durable graph but its expired lease
	// identity must survive: the reconcile retires it and reports the lease
	// instead of revoking and reaping it.
	res, err := store.Reconcile(ReconcileRequest{})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(res.ExpiredLeases) != 1 || res.ExpiredLeases[0].ID != lease.ID {
		t.Fatalf("reconcile expired = %+v, want the expired identity reported", res.ExpiredLeases)
	}
	if len(res.Retained) != 1 || res.Retained[0].State != credentialRetired {
		t.Fatalf("reconcile retained = %+v, want the version retired, not reaped", res.Retained)
	}
	status, err := store.Status(credInstanceA)
	if err != nil || len(status.Versions) != 1 || status.Versions[0].State != credentialRetired || status.Versions[0].Leases != 1 {
		t.Fatalf("status after reconcile = %+v, %v; want the tombstone holding the identity", status, err)
	}
	if again, err := store.Reconcile(ReconcileRequest{}); err != nil || len(again.ExpiredLeases) != 1 {
		t.Fatalf("repeat reconcile = %+v, %v; want the identity re-reported", again, err)
	}

	// Cleanup confirmed: the release completes the delayed reap (its drain
	// collection) and the next reconcile has nothing left to report or reap.
	store.ReleaseLease(lease.ID)
	status, err = store.Status(credInstanceA)
	if err != nil || len(status.Versions) != 0 {
		t.Fatalf("status after the confirmed cleanup = %+v, %v; want the version reaped", status, err)
	}
	res, err = store.Reconcile(ReconcileRequest{})
	if err != nil {
		t.Fatalf("reconcile after release: %v", err)
	}
	if len(res.ExpiredLeases) != 0 || len(res.Removed) != 0 || len(res.Retained) != 0 {
		t.Fatalf("reconcile after release = %+v, want nothing left to report or reap", res)
	}
}

// TestSweepReconcileReleaseRace: concurrent sweeps and reconciles against
// releasers (the manager's cleanup confirmations) must stay consistent - no
// identity is lost or duplicated and the store settles with nothing left to
// report. Run with -race to exercise the locking.
func TestSweepReconcileReleaseRace(t *testing.T) {
	clock := newFakeClock()
	store := newCredentialStore(t, "", 7, clock)
	bound := stageAndBind(t, store, credInstanceA, credProfile, credSecretA, 5)
	const lessees = 8
	leases := make([]Lease, 0, lessees)
	for i := 0; i < lessees; i++ {
		lease, err := store.AcquireLease(LeaseRequest{
			InstanceID: credInstanceA, Version: bound.Version,
			Owner: fmt.Sprintf("turn-%d", i), TTL: time.Minute,
		})
		if err != nil {
			t.Fatalf("acquire %d: %v", i, err)
		}
		leases = append(leases, lease)
	}
	// Expire every lease before the race.
	clock.Advance(2 * time.Minute)

	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				store.Sweep()
				if _, err := store.Reconcile(ReconcileRequest{References: []CredentialReference{{
					InstanceID: credInstanceA, Version: bound.Version, GraphRevision: 5,
				}}}); err != nil {
					t.Errorf("concurrent reconcile: %v", err)
					return
				}
				store.Status(credInstanceA)
			}
		}()
	}
	for i := range leases {
		wg.Add(1)
		go func(l Lease) {
			defer wg.Done()
			store.ReleaseLease(l.ID)
		}(leases[i])
	}
	wg.Wait()

	// Every release confirmed a cleanup, so the store settles empty.
	if expired := store.Sweep(); len(expired) != 0 {
		t.Fatalf("sweep after the settled race = %+v, want no identities left", expired)
	}
	status, err := store.Status(credInstanceA)
	if err != nil || len(status.Versions) != 1 || status.Versions[0].Leases != 0 {
		t.Fatalf("status after the settled race = %+v, %v; want the bound version without recorded identities", status, err)
	}
}

// TestRetireBoundVersionRequiresExactRevisionPin: retirement of a bound
// version - and the idempotent retry of its drain - is only reachable behind
// an exact matchGraphRevision pin. A revision without the pin flag, a
// mismatching revision and revision zero never authorize the drain.
func TestRetireBoundVersionRequiresExactRevisionPin(t *testing.T) {
	store := newCredentialStore(t, "", 5, newFakeClock())
	bound := stageAndBind(t, store, credInstanceA, credProfile, credSecretA, 9)

	if _, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: bound.Version}); !errors.Is(err, ErrGraphRevision) {
		t.Fatalf("unpinned retire of a bound version = %v, want ErrGraphRevision", err)
	}
	if _, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: bound.Version, GraphRevision: 9}); !errors.Is(err, ErrGraphRevision) {
		t.Fatalf("retire with a revision but without the pin flag = %v, want ErrGraphRevision", err)
	}
	if _, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: bound.Version, GraphRevision: 8, MatchGraphRevision: true}); !errors.Is(err, ErrGraphRevision) {
		t.Fatalf("retire with a mismatching pinned revision = %v, want ErrGraphRevision", err)
	}
	// Revision zero pins a revision-zero version exactly: it can never pin a
	// committed bound version.
	if _, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: bound.Version, GraphRevision: 0, MatchGraphRevision: true}); !errors.Is(err, ErrGraphRevision) {
		t.Fatalf("revision-zero pinned retire = %v, want ErrGraphRevision", err)
	}
	res, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: bound.Version, GraphRevision: 9, MatchGraphRevision: true})
	if err != nil || res.Info.State != credentialRetired {
		t.Fatalf("exact pinned retire = %+v, %v; want the drain", res, err)
	}
	// The idempotent drain retry keeps the pin requirement.
	if _, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: bound.Version}); !errors.Is(err, ErrGraphRevision) {
		t.Fatalf("unpinned retry of the drain = %v, want ErrGraphRevision", err)
	}
	if _, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: bound.Version, GraphRevision: 9}); !errors.Is(err, ErrGraphRevision) {
		t.Fatalf("flagless retry of the drain = %v, want ErrGraphRevision", err)
	}
	second, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: bound.Version, GraphRevision: 9, MatchGraphRevision: true})
	if err != nil || !second.AlreadyDraining {
		t.Fatalf("pinned retry of the drain = %+v, %v; want AlreadyDraining", second, err)
	}
}

// TestRetireStageIDAlternativeOnlyForStagedCleanup: the stage ID
// alternative identifies only staged cleanup - a staged version or the
// revoked tombstone a previous staged cleanup left behind - and can never
// retire a bound or draining version regardless of the revision it carries.
func TestRetireStageIDAlternativeOnlyForStagedCleanup(t *testing.T) {
	store := newCredentialStore(t, "", 5, newFakeClock())
	staged, err := store.Stage(StageRequest{
		InstanceID: credInstanceA, ProfileID: credProfile, AuthMethod: "api-key",
		Secret: credSecretA, GraphRevision: 4, StageID: mustStageID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	boundStaged, err := store.Stage(StageRequest{
		InstanceID: credInstanceA, ProfileID: credProfile, AuthMethod: "api-key",
		Secret: credSecretB, GraphRevision: 9, StageID: mustStageID(),
	})
	if err != nil {
		t.Fatal(err)
	}
	bound, err := store.Bind(BindRequest{InstanceID: credInstanceA, Version: boundStaged.Version, StageID: boundStaged.StageID, GraphRevision: 9})
	if err != nil {
		t.Fatal(err)
	}

	// The stage ID alternative cleans a staged version without a pin.
	res, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: staged.Version, StageID: staged.StageID})
	if err != nil || res.Info.State != credentialRevoked {
		t.Fatalf("staged cleanup by stage ID = %+v, %v", res, err)
	}
	// ... including the idempotent retry on the revoked tombstone it left.
	retry, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: staged.Version, StageID: staged.StageID})
	if err != nil || !retry.AlreadyRevoked {
		t.Fatalf("staged cleanup retry by stage ID = %+v, %v; want AlreadyRevoked", retry, err)
	}
	// A wrong stage ID never matches.
	if _, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: staged.Version, StageID: mustStageID()}); !errors.Is(err, ErrCredentialNotStaged) {
		t.Fatalf("retire with a foreign stage ID = %v, want ErrCredentialNotStaged", err)
	}

	// The bound version's own stage identity must not authorize its
	// retirement - not even with the exact revision pin attached.
	if _, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: bound.Version, StageID: boundStaged.StageID}); !errors.Is(err, ErrCredentialNotStaged) {
		t.Fatalf("stage-ID retire of a bound version = %v, want ErrCredentialNotStaged", err)
	}
	if _, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: bound.Version, StageID: boundStaged.StageID, GraphRevision: 9, MatchGraphRevision: true}); !errors.Is(err, ErrCredentialNotStaged) {
		t.Fatalf("stage-ID retire of a bound version with the pin = %v, want ErrCredentialNotStaged", err)
	}
	// The bound version drains only behind the exact pin without the stage
	// ID, and the draining version stays unreachable by stage ID too.
	if _, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: bound.Version, GraphRevision: 9, MatchGraphRevision: true}); err != nil {
		t.Fatalf("pinned retire of the bound version: %v", err)
	}
	if _, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: bound.Version, StageID: boundStaged.StageID, GraphRevision: 9, MatchGraphRevision: true}); !errors.Is(err, ErrCredentialNotStaged) {
		t.Fatalf("stage-ID retire of a draining version = %v, want ErrCredentialNotStaged", err)
	}

	// Revision zero pins a revision-zero version exactly: a locally staged
	// version with no graph revision is reachable by its stage ID behind the
	// zero pin, while the same pin never reaches a committed version.
	local, err := store.Stage(StageRequest{
		InstanceID: credInstanceB, ProfileID: credProfile, AuthMethod: "api-key",
		Secret: credSecretA, GraphRevision: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err = store.Retire(RetireRequest{InstanceID: credInstanceB, Version: local.Version, StageID: local.StageID, GraphRevision: 0, MatchGraphRevision: true})
	if err != nil || res.Info.State != credentialRevoked {
		t.Fatalf("revision-zero pinned staged cleanup = %+v, %v", res, err)
	}
	if _, err := store.Retire(RetireRequest{InstanceID: credInstanceA, Version: bound.Version, StageID: boundStaged.StageID, GraphRevision: 0, MatchGraphRevision: true}); !errors.Is(err, ErrCredentialNotStaged) {
		t.Fatalf("stage-ID retire reaching through revision zero = %v", err)
	}
}

// TestStartupSweepsTemporaryDirectoriesInOrphanedInstanceDir: the startup
// orphan sweep must inspect temporary and secret names even when they are
// directories - an abandoned directory-shaped temporary is removed when
// empty and fails the open closed when it cannot be removed.
func TestStartupSweepsTemporaryDirectoriesInOrphanedInstanceDir(t *testing.T) {
	dir := t.TempDir()
	store := newCredentialStore(t, dir, 3, newFakeClock())
	if _, err := store.Stage(StageRequest{
		InstanceID: credInstanceA, ProfileID: credProfile, AuthMethod: "api-key",
		Secret: credSecretA, GraphRevision: 1,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store before restart: %v", err)
	}

	orphan := filepath.Join(dir, "i-orphantemp")
	if err := os.Mkdir(orphan, 0o700); err != nil {
		t.Fatalf("create orphaned instance directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(orphan, "v000001.secret"), []byte("leftover"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(orphan, "crash.tmp"), []byte("partial"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(orphan, "empty.tmp"), 0o700); err != nil {
		t.Fatalf("create abandoned temporary directory: %v", err)
	}
	if err := os.Mkdir(filepath.Join(orphan, "keepdir"), 0o700); err != nil {
		t.Fatalf("create non-matching directory: %v", err)
	}

	reopened, err := OpenCredentialStore(dir, 3)
	if err != nil {
		t.Fatalf("startup with directory-shaped temporaries in the orphan: %v", err)
	}
	for _, name := range []string{"v000001.secret", "crash.tmp", "empty.tmp"} {
		if _, err := os.Stat(filepath.Join(orphan, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("orphaned %q survived the startup sweep: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(orphan, "keepdir")); err != nil {
		t.Fatalf("non-matching entry did not survive the name-filtered sweep: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("close reopened store: %v", err)
	}

	// A non-empty temporary directory inside the orphan cannot be removed:
	// startup fails closed instead of leaving it uninspected.
	blocked := filepath.Join(orphan, "blocked.tmp")
	if err := os.MkdirAll(filepath.Join(blocked, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blocked, "nested", "keep"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenCredentialStore(dir, 3); err == nil {
		t.Fatal("startup succeeded although an orphaned temporary directory cannot be removed")
	}
	if err := os.RemoveAll(blocked); err != nil {
		t.Fatalf("clear the directory fault: %v", err)
	}

	// The same fail-closed rule holds for a live instance directory.
	liveTemp := filepath.Join(store.instanceDir(credInstanceA), "live.tmp")
	if err := os.MkdirAll(filepath.Join(liveTemp, "nested"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(liveTemp, "nested", "keep"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenCredentialStore(dir, 3); err == nil {
		t.Fatal("startup succeeded although a live instance's temporary directory cannot be removed")
	}
	if err := os.RemoveAll(liveTemp); err != nil {
		t.Fatalf("clear the live instance fault: %v", err)
	}
	final, err := OpenCredentialStore(dir, 3)
	if err != nil {
		t.Fatalf("startup after the faults cleared: %v", err)
	}
	defer final.Close()
}
