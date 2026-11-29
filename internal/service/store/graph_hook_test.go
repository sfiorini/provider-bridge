// Tests for the operational-state metadata column and the graph-commit hook
// that persists rows inside the graph-write transaction (added by the second
// independent ACP lifecycle audit).
package store

import (
	"context"
	"errors"
	"testing"

	"providerbridge/internal/config"
)

func acpTestConfig() *config.Config {
	return &config.Config{
		Mode: config.ModeTransform,
		Models: map[string]config.ModelDef{
			"fast": {ContextWindow: 128000, DisplayName: "Fast"},
		},
		ProviderDefs: map[string]config.ProviderDef{
			"agent-a": {
				Protocol: config.ProtocolACP,
				ACP: &config.ACPProviderConfig{
					RunnerID:           "runner-1",
					Address:            "127.0.0.1:9",
					ProfileID:          "opencode",
					CredentialInstance: "agent-a",
					CredentialVersion:  1,
					CredentialRevision: 7,
				},
				Offers: []config.OfferEntry{{Model: "fast", UpstreamName: "vendor/fast"}},
			},
		},
	}
}

// countingHook records the graphs it observed and returns fixed rows.
type countingHook struct {
	calls int
	rows  []OperationalStateRow
	err   error
}

func (h *countingHook) GraphCommitRows(_ context.Context, old, new config.FileConfig, revision string) ([]OperationalStateRow, error) {
	h.calls++
	return h.rows, nil
}

// TestGraphCommitHookRowsPersistWithGraphWrite: rows returned by the hook
// commit inside the same transaction as the graph, so they are durable the
// moment the graph write returns.
func TestGraphCommitHookRowsPersistWithGraphWrite(t *testing.T) {
	ctx := context.Background()
	_, s := newHarnessForCurrentSchema(t)
	cfg := acpTestConfig()
	if err := s.SeedFromConfig(cfg); err != nil {
		t.Fatalf("seed: %v", err)
	}

	hook := &countingHook{rows: []OperationalStateRow{{
		ScopeKey:   "acp_revocation:runner-1:agent-a:1",
		Kind:       "acp_revocation",
		Reason:     "a config graph change removed the credential reference",
		Generation: "8",
		Metadata:   `{"runner_id":"runner-1","address":"127.0.0.1:9"}`,
	}}}
	s.SetGraphCommitHook(hook)

	// Remove the credential reference: the hook observes old and new inside
	// the tx, without invalidating the config (providers are required).
	fresh, err := s.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	def := fresh.ProviderDefs["agent-a"]
	def.ACP.CredentialInstance = ""
	def.ACP.CredentialVersion = 0
	def.ACP.CredentialRevision = 0
	fresh.ProviderDefs["agent-a"] = def
	revision, err := s.CurrentRevision()
	if err != nil {
		t.Fatalf("CurrentRevision: %v", err)
	}
	if _, err := s.SaveConfigIfRevision(ctx, fresh, revision); err != nil {
		t.Fatalf("SaveConfigIfRevision: %v", err)
	}

	if hook.calls != 1 {
		t.Fatalf("hook calls = %d, want one per graph write", hook.calls)
	}
	rows, err := s.LoadOperationalStates(ctx)
	if err != nil {
		t.Fatalf("LoadOperationalStates: %v", err)
	}
	if len(rows) != 1 || rows[0].ScopeKey != "acp_revocation:runner-1:agent-a:1" {
		t.Fatalf("rows = %+v, want the hook row", rows)
	}
	if rows[0].Metadata != `{"runner_id":"runner-1","address":"127.0.0.1:9"}` {
		t.Fatalf("row metadata = %q", rows[0].Metadata)
	}
}

// TestGraphCommitHookErrorAbortsGraphWrite: a failing hook fails the graph
// write - the graph change and its recorded intent commit together or not
// at all.
func TestGraphCommitHookErrorAbortsGraphWrite(t *testing.T) {
	ctx := context.Background()
	_, s := newHarnessForCurrentSchema(t)
	cfg := acpTestConfig()
	if err := s.SeedFromConfig(cfg); err != nil {
		t.Fatalf("seed: %v", err)
	}

	hook := &countingHook{rows: []OperationalStateRow{{ScopeKey: "boom", Kind: "acp_revocation"}}}
	s.SetGraphCommitHook(hook)

	fresh, err := s.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	fresh.Models["extra"] = config.ModelDef{DisplayName: "Extra"}
	revision, err := s.CurrentRevision()
	if err != nil {
		t.Fatalf("CurrentRevision: %v", err)
	}

	// A failing hook aborts the write: the graph change and its recorded
	// intent commit together or not at all.
	s.SetGraphCommitHook(errHook{})
	if _, err := s.SaveConfigIfRevision(ctx, fresh, revision); err == nil {
		t.Fatal("a failing hook must abort the graph write")
	}
	// The graph is unchanged.
	stored, err := s.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll after abort: %v", err)
	}
	if _, exists := stored.Models["extra"]; exists {
		t.Fatal("the graph write committed although the hook failed")
	}
	after, err := s.CurrentRevision()
	if err != nil {
		t.Fatalf("CurrentRevision after abort: %v", err)
	}
	if after != revision {
		t.Fatalf("revision moved from %q to %q although the write aborted", revision, after)
	}
}

type errHook struct{}

func (errHook) GraphCommitRows(_ context.Context, old, new config.FileConfig, revision string) ([]OperationalStateRow, error) {
	return nil, errors.New("hook refused the graph write")
}

// TestOperationalStateMetadataRoundTrip: metadata persists, and an upsert
// with empty metadata preserves the stored value (counter bumps must not
// erase a pending revocation's recorded transport).
func TestOperationalStateMetadataRoundTrip(t *testing.T) {
	ctx := context.Background()
	_, s := newHarnessForCurrentSchema(t)

	row := OperationalStateRow{
		ScopeKey:   "acp_revocation:runner-1:agent-a:1",
		Kind:       "acp_revocation",
		Reason:     "initial",
		Generation: "8",
		Metadata:   `{"runner_id":"runner-1","address":"127.0.0.1:9"}`,
	}
	if err := s.UpsertOperationalState(ctx, row); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	// A counter bump that carries no metadata.
	bumped := row
	bumped.FailureCount = 3
	bumped.Reason = "runner down"
	bumped.Metadata = ""
	if err := s.UpsertOperationalState(ctx, bumped); err != nil {
		t.Fatalf("upsert bump: %v", err)
	}
	rows, err := s.LoadOperationalStates(ctx)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("rows = %+v", rows)
	}
	if rows[0].FailureCount != 3 || rows[0].Reason != "runner down" {
		t.Fatalf("bumped fields = %+v", rows[0])
	}
	if rows[0].Metadata != `{"runner_id":"runner-1","address":"127.0.0.1:9"}` {
		t.Fatalf("metadata was wiped by the empty-metadata upsert: %q", rows[0].Metadata)
	}

	// A non-empty metadata upsert replaces the stored value.
	bumped.Metadata = `{"runner_id":"runner-2","address":"127.0.0.1:10"}`
	if err := s.UpsertOperationalState(ctx, bumped); err != nil {
		t.Fatalf("upsert replace: %v", err)
	}
	rows, err = s.LoadOperationalStates(ctx)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if rows[0].Metadata != `{"runner_id":"runner-2","address":"127.0.0.1:10"}` {
		t.Fatalf("metadata was not replaced: %q", rows[0].Metadata)
	}

	// Deletion still removes the row outright.
	if err := s.DeleteOperationalState(ctx, row.ScopeKey); err != nil {
		t.Fatalf("delete: %v", err)
	}
	rows, err = s.LoadOperationalStates(ctx)
	if err != nil {
		t.Fatalf("load after delete: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("rows after delete = %+v", rows)
	}
}

// TestMigrateAddsOperationalMetadataColumn upgrades a legacy database whose
// operational_state table predates the metadata column.
func TestMigrateAddsOperationalMetadataColumn(t *testing.T) {
	ctx := context.Background()
	// The v3 binary already had operational_state, but no metadata column.
	specs := NewConfigStoreConsumer(nil).Tables()
	for i := range specs {
		if specs[i].Name == "operational_state" {
			specs[i].Schema = `CREATE TABLE {{table}} (
    scope_key TEXT PRIMARY KEY,
    kind TEXT NOT NULL,
    failure_count INTEGER NOT NULL DEFAULT 0,
    cool_until INTEGER NOT NULL DEFAULT 0,
    quarantined INTEGER NOT NULL DEFAULT 0,
    reason TEXT DEFAULT '',
    generation TEXT DEFAULT '',
    updated_at TEXT
)`
		}
	}
	ts := newStoreHarness(t, specs)
	if _, err := ts.db.Exec("INSERT INTO config_store_schema_migrations (version) VALUES (3)"); err != nil {
		t.Fatal(err)
	}
	if _, err := ts.db.Exec(`INSERT INTO config_store_operational_state
		(scope_key, kind, failure_count, reason, generation, updated_at)
		VALUES ('acp_revocation:r:i:1', 'acp_revocation', 2, 'runner offline', '17', '2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(ctx, ts, nil); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if got := schemaVersion(t, ts); got != CurrentSchemaVersion {
		t.Fatalf("schema version = %d, want %d", got, CurrentSchemaVersion)
	}
	var metadata, reason string
	var attempts int
	if err := ts.db.QueryRow("SELECT metadata, reason, failure_count FROM config_store_operational_state").Scan(&metadata, &reason, &attempts); err != nil {
		t.Fatal(err)
	}
	if metadata != "" || reason != "runner offline" || attempts != 2 {
		t.Fatalf("migrated row = (%q, %q, %d)", metadata, reason, attempts)
	}
}

func TestGuardedStagedApplyCommitsOnlyAuthorizedRows(t *testing.T) {
	_, cs := newHarnessForCurrentSchema(t)
	ctx := context.Background()
	cfg := orderedRoutingConfig()
	if _, err := cs.SaveConfig(ctx, &cfg); err != nil {
		t.Fatal(err)
	}
	first, err := cs.StageChange(ChangeRow{
		Action: "update", Resource: "provider", TargetKey: "agent-a",
		After: `{"base_url":"https://authorized.test"}`,
	})
	if err != nil {
		t.Fatal(err)
	}
	var later int64
	err = cs.ApplyGuardedChanges(ctx, func(_, after *config.Config, rows []ChangeRow) error {
		if len(rows) != 1 || rows[0].ID != first || after.ProviderDefs["agent-a"].BaseURL != "https://authorized.test" {
			t.Fatalf("unexpected authorization snapshot: %+v", rows)
		}
		var err error
		later, err = cs.StageChange(ChangeRow{
			Action: "update", Resource: "provider", TargetKey: "agent-a",
			After: `{"base_url":"https://late.test"}`,
		})
		return err
	}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := cs.LoadAll()
	if err != nil {
		t.Fatal(err)
	}
	pending, err := cs.ListPendingChanges()
	if err != nil || len(pending) != 1 || pending[0].ID != later ||
		loaded.ProviderDefs["agent-a"].BaseURL != "https://authorized.test" {
		t.Fatalf("apply included an unauthorized row: pending %+v, err %v", pending, err)
	}
}
