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
	"fmt"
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

// Compile-time interface check.
var _ OperationalStateStore = (*SQLiteConfigStore)(nil)

// LoadOperationalStates reads every durable attempt-health row.
func (s *SQLiteConfigStore) LoadOperationalStates(ctx context.Context) ([]OperationalStateRow, error) {
	table := s.table("operational_state")
	rows, err := s.db.QueryContext(ctx,
		"SELECT scope_key, kind, failure_count, cool_until, quarantined, reason, generation, updated_at FROM "+table)
	if err != nil {
		return nil, fmt.Errorf("query operational_state: %w", err)
	}
	defer rows.Close()

	out := make([]OperationalStateRow, 0)
	for rows.Next() {
		var row OperationalStateRow
		var quarantined int
		if err := rows.Scan(&row.ScopeKey, &row.Kind, &row.FailureCount, &row.CoolUntilMillis,
			&quarantined, &row.Reason, &row.Generation, &row.UpdatedAt); err != nil {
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
	if _, err := s.db.ExecContext(ctx,
		"INSERT OR REPLACE INTO "+table+
			" (scope_key, kind, failure_count, cool_until, quarantined, reason, generation, updated_at)"+
			" VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
		row.ScopeKey, row.Kind, row.FailureCount, row.CoolUntilMillis, quarantined,
		row.Reason, row.Generation, updatedAt); err != nil {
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
