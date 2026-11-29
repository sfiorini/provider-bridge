// Package store implements the ConfigStore persistence layer for Provider Bridge.
//
// This file holds operational (non-configuration) state: attempt health such as
// quota cooldowns and quarantines. It lives in its own table, deliberately
// outside the config graph tables that a graph save replaces, so a cooldown
// survives a configuration edit and a rollback of the config revision never
// resurrects a stale quota block. The state is keyed by scope and tagged with
// the credential generation that produced it, so rotating a key recovers
// immediately.
package store

import (
	"context"
	"errors"
	"fmt"

	"providerbridge/internal/config"
	"providerbridge/internal/db"
)

// OperationalStateRow is one durable attempt-health record.
type OperationalStateRow struct {
	// ScopeKey is the namespaced scope (for example
	// "quota:mistral:ab12cd34" or "offer:mistral/zai-glm-5-3").
	ScopeKey string
	// Kind is the scope class ("offer", "quota", "provider").
	Kind string
	// FailureCount is the consecutive-failure counter used for backoff.
	FailureCount int
	// CoolUntilMillis is the epoch millisecond at which the cooldown or
	// quarantine expires. Zero means "not cooling".
	CoolUntilMillis int64
	// Quarantined marks a scope that needs an explicit successful probe or a
	// corrected configuration before it serves normally again.
	Quarantined bool
	// Reason is a short English diagnostic (never contains credentials).
	Reason string
	// Generation identifies the credential generation the record belongs to.
	Generation string
	// Metadata carries optional structured JSON a row kind needs beyond its
	// diagnostic columns (for example the recoverable runner transport of a
	// pending ACP revocation). It must never contain credential material.
	Metadata string
	// UpdatedAt is the RFC3339 write timestamp.
	UpdatedAt string
}

// OperationalStateStore persists attempt-health state outside the config graph.
// Implementations must be safe for concurrent use. Persistence is best-effort:
// callers log failures and keep serving from memory.
type OperationalStateStore interface {
	LoadOperationalStates(ctx context.Context) ([]OperationalStateRow, error)
	UpsertOperationalState(ctx context.Context, row OperationalStateRow) error
	DeleteOperationalState(ctx context.Context, scopeKey string) error
}

// ErrACPCredentialVerification rejects a credential reference that lacks
// authorization from the staged ACP lifecycle.
var ErrACPCredentialVerification = errors.New("ACP credentials must be staged and verified through the ACP enrollment or rotation endpoint")

// GraphCommitHook computes operational-state rows that must persist atomically
// with one graph write: it runs inside the same SQLite transaction as the
// config replacement, so the recorded intent can never be lost to a crash
// between the graph commit and a follow-up step. The hook sees the graph
// about to be replaced (old), the accepted candidate (new) and the revision
// being written. It must be cheap, side-effect free and never block: a hook
// error aborts the graph write.
type GraphCommitHook interface {
	GraphCommitRows(ctx context.Context, old, new config.FileConfig, revision string) ([]OperationalStateRow, error)
}

// Compile-time interface checks.
var (
	_ OperationalStateStore = (*SQLiteConfigStore)(nil)
	_ GraphCommitHookSetter = (*SQLiteConfigStore)(nil)
)

// GraphCommitHookSetter is the optional store surface that installs the
// atomic graph-commit hook. Only the SQLite-backed store implements it; a
// store without it keeps the in-memory behavior.
type GraphCommitHookSetter interface {
	SetGraphCommitHook(hook GraphCommitHook)
}

// LoadOperationalStates reads every durable attempt-health row.
func (s *SQLiteConfigStore) LoadOperationalStates(ctx context.Context) ([]OperationalStateRow, error) {
	table := s.table("operational_state")
	rows, err := s.db.QueryContext(ctx,
		"SELECT scope_key, kind, failure_count, cool_until, quarantined, reason, generation, COALESCE(metadata, ''), updated_at FROM "+table)
	if err != nil {
		return nil, fmt.Errorf("query operational_state: %w", err)
	}
	defer rows.Close()

	out := make([]OperationalStateRow, 0)
	for rows.Next() {
		var row OperationalStateRow
		var quarantined int
		if err := rows.Scan(&row.ScopeKey, &row.Kind, &row.FailureCount, &row.CoolUntilMillis,
			&quarantined, &row.Reason, &row.Generation, &row.Metadata, &row.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan operational_state: %w", err)
		}
		row.Quarantined = quarantined != 0
		out = append(out, row)
	}
	return out, rows.Err()
}

// UpsertOperationalState writes one durable attempt-health row.
func (s *SQLiteConfigStore) UpsertOperationalState(ctx context.Context, row OperationalStateRow) error {
	table := s.table("operational_state")
	quarantined := 0
	if row.Quarantined {
		quarantined = 1
	}
	updatedAt := row.UpdatedAt
	if updatedAt == "" {
		updatedAt = nowStr()
	}
	// An empty Metadata field preserves the stored metadata: rows are upserted
	// from several lifecycle points that do not carry the metadata they only
	// wanted to update counters on, and losing it would break the kinds that
	// depend on it (for example a pending ACP revocation would lose the runner
	// transport it must be retried at).
	if _, err := s.db.ExecContext(ctx,
		"INSERT INTO "+table+
			" (scope_key, kind, failure_count, cool_until, quarantined, reason, generation, metadata, updated_at)"+
			" VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)"+
			" ON CONFLICT(scope_key) DO UPDATE SET"+
			" kind=excluded.kind, failure_count=excluded.failure_count, cool_until=excluded.cool_until,"+
			" quarantined=excluded.quarantined, reason=excluded.reason, generation=excluded.generation,"+
			" metadata=CASE WHEN excluded.metadata='' THEN "+table+".metadata ELSE excluded.metadata END,"+
			" updated_at=excluded.updated_at",
		row.ScopeKey, row.Kind, row.FailureCount, row.CoolUntilMillis, quarantined,
		row.Reason, row.Generation, row.Metadata, updatedAt); err != nil {
		return fmt.Errorf("upsert operational_state %s: %w", row.ScopeKey, err)
	}
	return nil
}

// DeleteOperationalState removes one durable attempt-health row.
func (s *SQLiteConfigStore) DeleteOperationalState(ctx context.Context, scopeKey string) error {
	table := s.table("operational_state")
	if _, err := s.db.ExecContext(ctx,
		"DELETE FROM "+table+" WHERE scope_key = ?", scopeKey); err != nil {
		return fmt.Errorf("delete operational_state %s: %w", scopeKey, err)
	}
	return nil
}

// SetGraphCommitHook installs (or with nil removes) the hook whose rows are
// persisted inside every graph-write transaction. It is called once during
// router construction, before serving; later installs replace the hook.
func (s *SQLiteConfigStore) SetGraphCommitHook(hook GraphCommitHook) {
	s.commitHookMu.Lock()
	defer s.commitHookMu.Unlock()
	s.commitHook = hook
}

// upsertOperationalStateTx writes one row inside an open transaction using the
// same metadata-preserving upsert semantics as UpsertOperationalState.
func (s *SQLiteConfigStore) upsertOperationalStateTx(ctx context.Context, tx db.Tx, row OperationalStateRow) error {
	table, err := tx.Table("operational_state")
	if err != nil {
		return err
	}
	quarantined := 0
	if row.Quarantined {
		quarantined = 1
	}
	updatedAt := row.UpdatedAt
	if updatedAt == "" {
		updatedAt = nowStr()
	}
	if _, err := tx.ExecContext(ctx,
		"INSERT INTO "+table+
			" (scope_key, kind, failure_count, cool_until, quarantined, reason, generation, metadata, updated_at)"+
			" VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)"+
			" ON CONFLICT(scope_key) DO UPDATE SET"+
			" kind=excluded.kind, failure_count=excluded.failure_count, cool_until=excluded.cool_until,"+
			" quarantined=excluded.quarantined, reason=excluded.reason, generation=excluded.generation,"+
			" metadata=CASE WHEN excluded.metadata='' THEN "+table+".metadata ELSE excluded.metadata END,"+
			" updated_at=excluded.updated_at",
		row.ScopeKey, row.Kind, row.FailureCount, row.CoolUntilMillis, quarantined,
		row.Reason, row.Generation, row.Metadata, updatedAt); err != nil {
		return fmt.Errorf("upsert operational_state %s: %w", row.ScopeKey, err)
	}
	return nil
}

// applyGraphCommitHook runs the installed hook for one graph write, inside the
// write transaction: it reads the graph about to be replaced, asks the hook for
// rows that must be recorded atomically with this change, and writes them with
// the same transaction. A hook or read error aborts the whole graph write, so
// the graph and the recorded intent commit together or not at all. Without an
// installed hook it is a no-op.
func (s *SQLiteConfigStore) applyGraphCommitHook(ctx context.Context, tx db.Tx, new config.FileConfig, revision string) error {
	s.commitHookMu.Lock()
	hook := s.commitHook
	s.commitHookMu.Unlock()
	if hook == nil {
		return nil
	}
	old, err := s.readFileConfig(tx)
	if err != nil {
		return fmt.Errorf("read pre-commit config for the graph commit hook: %w", err)
	}
	rows, err := hook.GraphCommitRows(ctx, old, new, revision)
	if err != nil {
		return fmt.Errorf("graph commit hook: %w", err)
	}
	for _, row := range rows {
		if err := s.upsertOperationalStateTx(ctx, tx, row); err != nil {
			return fmt.Errorf("persist graph commit hook row %s: %w", row.ScopeKey, err)
		}
	}
	return nil
}
