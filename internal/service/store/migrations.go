// Package store implements the ConfigStore persistence layer for Provider Bridge.
//
// This file holds the versioned schema migration runner. The original
// config_store schema was created without any migration executor: the tables
// simply existed. The runner therefore treats that inspected shape as version
// 1 (the baseline) and applies every later version once, in its own
// transaction, recording the applied version in schema_migrations.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"providerbridge/internal/db"
)

const (
	// SchemaVersionBaseline is the pre-ordered-routing schema. It was created
	// without an executor, so it is recognized by inspection rather than by a
	// recorded row.
	SchemaVersionBaseline = 1
	// SchemaVersionOrderedRouting adds ordered route membership, offer
	// allowlists and offer/route enablement metadata.
	SchemaVersionOrderedRouting = 2
	// SchemaVersionACPProviderRefs adds the bridge-side ACP provider reference.
	SchemaVersionACPProviderRefs = 3
	// SchemaVersionOperationalMetadata adds structured metadata to operational
	// state rows, used by the durable ACP pending-revocation records to carry
	// the recoverable runner transport alongside the revocation intent.
	SchemaVersionOperationalMetadata = 4
	// CurrentSchemaVersion is the newest version this binary understands.
	// A database recording a newer version is refused rather than downgraded.
	CurrentSchemaVersion = SchemaVersionOperationalMetadata
)

// ErrSchemaTooNew reports a database written by a newer binary.
var ErrSchemaTooNew = fmt.Errorf("config store schema is newer than this binary (supported version %d)", CurrentSchemaVersion)

// Migrate brings an existing config_store schema to CurrentSchemaVersion.
//
// Schema creation, upgrade, integrity checking and version recording share one transaction.
func Migrate(ctx context.Context, s db.Store, logger *slog.Logger) error {
	table, err := s.Table("schema_migrations")
	if err != nil {
		return fmt.Errorf("migrate config store: %w", err)
	}

	return s.WithTx(ctx, func(tx db.Tx) error {
		specs := NewConfigStoreConsumer(logger).Tables()
		// Initialize the ledger first so a future version is rejected before any other DDL.
		if _, err := tx.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS "+table+" (version INTEGER PRIMARY KEY, applied_at TEXT)"); err != nil {
			return err
		}
		version, err := recordedVersion(ctx, tx, table)
		if err != nil {
			return err
		}
		if version > CurrentSchemaVersion {
			return ErrSchemaTooNew
		}
		if version == CurrentSchemaVersion {
			return checkForeignKeys(ctx, tx)
		}
		for _, spec := range specs {
			name, err := tx.Table(spec.Name)
			if err != nil {
				return err
			}
			ddl, err := db.RenderDDL(spec.Schema, name, "")
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, ddl); err != nil {
				return fmt.Errorf("initialize %s: %w", name, err)
			}
		}
		if version < SchemaVersionBaseline {
			if err := recordVersion(ctx, tx, table, SchemaVersionBaseline, logger); err != nil {
				return err
			}
		}
		if version < SchemaVersionOrderedRouting {
			if err := applyOrderedRouting(ctx, tx); err != nil {
				return fmt.Errorf("apply schema version %d: %w", SchemaVersionOrderedRouting, err)
			}
		}
		if err := applyACPProviderRefs(ctx, tx); err != nil {
			return fmt.Errorf("apply schema version %d: %w", SchemaVersionACPProviderRefs, err)
		}
		if err := applyOperationalMetadata(ctx, tx); err != nil {
			return fmt.Errorf("apply schema version %d: %w", SchemaVersionOperationalMetadata, err)
		}
		if err := checkForeignKeys(ctx, tx); err != nil {
			return err
		}
		return recordVersion(ctx, tx, table, SchemaVersionOperationalMetadata, logger)
	})
}

func recordedVersion(ctx context.Context, s db.Tx, table string) (int, error) {
	var version int
	if err := s.QueryRowContext(ctx,
		"SELECT COALESCE(MAX(version), 0) FROM "+table).Scan(&version); err != nil {
		return 0, fmt.Errorf("read config store schema version: %w", err)
	}
	return version, nil
}

func recordVersion(ctx context.Context, s db.Tx, table string, version int, logger *slog.Logger) error {
	if _, err := s.ExecContext(ctx,
		"INSERT OR REPLACE INTO "+table+" (version, applied_at) VALUES (?, ?)",
		version, nowStr()); err != nil {
		return fmt.Errorf("record config store schema version %d: %w", version, err)
	}
	if logger != nil {
		logger.Info("config store schema version recorded", "version", version)
	}
	return nil
}

// applyOrderedRouting performs the version 2 upgrade. Every statement is
// guarded by schema inspection so a partially-correct database (fresh create
// plus an interrupted upgrade) converges instead of failing.
func applyOrderedRouting(ctx context.Context, tx db.Tx) error {
	providersTable, err := tx.Table("providers")
	if err != nil {
		return err
	}
	routesTable, err := tx.Table("routes")
	if err != nil {
		return err
	}
	membersTable, err := tx.Table("route_members")
	if err != nil {
		return err
	}
	offersTable, err := tx.Table("offers")
	if err != nil {
		return err
	}

	managed, err := hasColumn(ctx, tx, providersTable, "managed")
	if err != nil {
		return err
	}
	if !managed {
		if _, err := tx.ExecContext(ctx,
			"ALTER TABLE "+providersTable+" ADD COLUMN managed INTEGER NOT NULL DEFAULT 0"); err != nil {
			return fmt.Errorf("add providers.managed: %w", err)
		}
	}
	allowed, err := hasColumn(ctx, tx, providersTable, "allowed_offers")
	if err != nil {
		return err
	}
	if !allowed {
		if _, err := tx.ExecContext(ctx,
			"ALTER TABLE "+providersTable+" ADD COLUMN allowed_offers TEXT"); err != nil {
			return fmt.Errorf("add providers.allowed_offers: %w", err)
		}
	}

	offerEnabled, err := hasColumn(ctx, tx, offersTable, "enabled")
	if err != nil {
		return err
	}
	if !offerEnabled {
		// Existing offers are enabled: legacy providers keep serving
		// exactly the offers they served before the upgrade.
		if _, err := tx.ExecContext(ctx,
			"ALTER TABLE "+offersTable+" ADD COLUMN enabled INTEGER NOT NULL DEFAULT 1"); err != nil {
			return fmt.Errorf("add offers.enabled: %w", err)
		}
	}

	ordered, err := hasColumn(ctx, tx, routesTable, "kind")
	if err != nil {
		return err
	}
	if !ordered {
		if err := rebuildRoutesTable(ctx, tx, routesTable); err != nil {
			return err
		}
	}

	if _, err := tx.ExecContext(ctx, createRouteMembersSQL(membersTable, routesTable, offersTable)); err != nil {
		return fmt.Errorf("create route members table: %w", err)
	}
	return nil
}

// applyACPProviderRefs adds the provider ACP reference column. It is guarded
// by schema inspection so a fresh create and an interrupted upgrade converge.
func applyACPProviderRefs(ctx context.Context, tx db.Tx) error {
	providersTable, err := tx.Table("providers")
	if err != nil {
		return err
	}
	present, err := hasColumn(ctx, tx, providersTable, "acp")
	if err != nil {
		return err
	}
	if present {
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		"ALTER TABLE "+providersTable+" ADD COLUMN acp TEXT"); err != nil {
		return fmt.Errorf("add providers.acp: %w", err)
	}
	return nil
}

// applyOperationalMetadata adds the structured metadata column to
// operational_state. It is guarded by schema inspection so a fresh create
// and an interrupted upgrade converge.
func applyOperationalMetadata(ctx context.Context, tx db.Tx) error {
	table, err := tx.Table("operational_state")
	if err != nil {
		return err
	}
	present, err := hasColumn(ctx, tx, table, "metadata")
	if err != nil {
		return err
	}
	if present {
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		"ALTER TABLE "+table+" ADD COLUMN metadata TEXT DEFAULT ''"); err != nil {
		return fmt.Errorf("add operational_state.metadata: %w", err)
	}
	return nil
}

func checkForeignKeys(ctx context.Context, tx db.Tx) error {
	rows, err := tx.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return err
	}
	if rows.Next() {
		rows.Close()
		return fmt.Errorf("foreign key violation during config migration")
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	return nil
}

// rebuildRoutesTable makes the legacy single-target columns nullable and adds
// the route kind, which SQLite only permits via table rebuild.
func rebuildRoutesTable(ctx context.Context, tx db.Tx, routesTable string) error {
	rebuildTable := routesTable + "_rebuild"
	columns := []string{"alias", "model_slug", "provider_key", "display_name",
		"context_window", "max_output_tokens", "extensions", "web_search", "created_at", "updated_at"}

	if _, err := tx.ExecContext(ctx, "DROP TABLE IF EXISTS "+rebuildTable); err != nil {
		return fmt.Errorf("drop stale rebuild table: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `CREATE TABLE `+rebuildTable+` (
    alias             TEXT PRIMARY KEY,
    kind              TEXT NOT NULL DEFAULT 'legacy',
    model_slug        TEXT,
    provider_key      TEXT DEFAULT '',
    display_name      TEXT DEFAULT '',
    context_window    INTEGER DEFAULT 0,
    max_output_tokens INTEGER DEFAULT 0,
    extensions        TEXT,
    web_search        TEXT,
    created_at        TEXT,
    updated_at        TEXT
)`); err != nil {
		return fmt.Errorf("create rebuilt routes table: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		"INSERT INTO "+rebuildTable+" (alias, kind, "+strings.Join(columns[1:], ", ")+")"+
			" SELECT alias, 'legacy', "+strings.Join(columns[1:], ", ")+" FROM "+routesTable); err != nil {
		return fmt.Errorf("copy legacy routes: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "DROP TABLE "+routesTable); err != nil {
		return fmt.Errorf("drop legacy routes table: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "ALTER TABLE "+rebuildTable+" RENAME TO "+routesTable); err != nil {
		return fmt.Errorf("rename rebuilt routes table: %w", err)
	}
	return nil
}

func createRouteMembersSQL(membersTable, routesTable, offersTable string) string {
	return `CREATE TABLE IF NOT EXISTS ` + membersTable + ` (
    route_alias  TEXT NOT NULL,
    ordinal      INTEGER NOT NULL,
    provider_key TEXT NOT NULL,
    model_slug   TEXT NOT NULL,
    PRIMARY KEY (route_alias, ordinal),
    UNIQUE (route_alias, provider_key, model_slug),
    FOREIGN KEY (route_alias) REFERENCES ` + routesTable + `(alias) ON DELETE CASCADE,
    FOREIGN KEY (provider_key, model_slug) REFERENCES ` + offersTable + `(provider_key, model_slug) ON DELETE RESTRICT
)`
}

// hasColumn reports whether a table already has a column. Non-SQLite dialects
// are assumed current: their fresh schema is created from the current table
// specs, and this runner only upgrades the legacy SQLite databases that
// actually exist in the field.
func hasColumn(ctx context.Context, tx db.Tx, table, column string) (bool, error) {
	rows, err := tx.QueryContext(ctx, "PRAGMA table_info("+table+")")
	if err != nil {
		if isUnsupportedPragma(err) {
			return true, nil
		}
		return false, fmt.Errorf("inspect %s columns: %w", table, err)
	}
	defer rows.Close()

	found := false
	for rows.Next() {
		var (
			cid      int
			name     string
			ctype    string
			notNull  int
			defaultV sql.NullString
			primaryK int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &defaultV, &primaryK); err != nil {
			return false, fmt.Errorf("scan %s columns: %w", table, err)
		}
		found = true
		if name == column {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("iterate %s columns: %w", table, err)
	}
	if !found {
		return false, fmt.Errorf("inspect %s columns: table not found", table)
	}
	return false, nil
}

func isUnsupportedPragma(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}
