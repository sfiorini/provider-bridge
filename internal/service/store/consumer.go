package store

import (
	"context"
	"fmt"
	"log/slog"
	"providerbridge/internal/config"

	"providerbridge/internal/db"
)

// ConfigStoreConsumer implements db.Consumer for the config_store tables.
// It provides a ConfigStore interface for configuration persistence.
type ConfigStoreConsumer struct {
	store               db.Store
	persistenceDisabled bool
	extensionSpecs      []config.ExtensionConfigSpec
	logger              *slog.Logger
	configStore         ConfigStore
	// mirrorPath is the destination for committed graph revisions.
	mirrorPath string
}

// NewConfigStoreConsumer creates a new ConfigStoreConsumer.
func NewConfigStoreConsumer(logger *slog.Logger) *ConfigStoreConsumer {
	return &ConfigStoreConsumer{logger: logger}
}

// SetMirrorPath records the YAML config file that committed graph revisions
// should be mirrored to. It must be called before Init/BindStore.
func (c *ConfigStoreConsumer) SetMirrorPath(path string) {
	c.mirrorPath = path
}

// SetExtensionSpecs provides extension config specs for config validation.
func (c *ConfigStoreConsumer) SetExtensionSpecs(specs []config.ExtensionConfigSpec) {
	c.extensionSpecs = specs
}

// Name returns the unique consumer identifier.
func (c *ConfigStoreConsumer) Name() string { return "config_store" }

// Tables returns the table schemas for config_store.
func (c *ConfigStoreConsumer) Tables() []db.TableSpec {
	return []db.TableSpec{
		{
			Name: "providers",
			Schema: `CREATE TABLE IF NOT EXISTS {{table}} (
    key          TEXT PRIMARY KEY,
    base_url     TEXT NOT NULL,
    api_key      TEXT NOT NULL,
    version      TEXT DEFAULT '',
    protocol     TEXT DEFAULT 'anthropic',
    enabled      INTEGER DEFAULT 1,
    user_agent   TEXT DEFAULT '',
    web_search   TEXT,
    extensions   TEXT,
    managed      INTEGER NOT NULL DEFAULT 0,
    allowed_offers TEXT,
    acp          TEXT,
    created_at   TEXT,
    updated_at   TEXT
)`,
		},
		{
			Name: "offers",
			Schema: `CREATE TABLE IF NOT EXISTS {{table}} (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    provider_key  TEXT NOT NULL,
    model_slug    TEXT NOT NULL,
    upstream_name TEXT DEFAULT '',
    priority      INTEGER DEFAULT 0,
    input_price   REAL DEFAULT 0,
    output_price  REAL DEFAULT 0,
    cache_write   REAL DEFAULT 0,
    cache_read    REAL DEFAULT 0,
    overrides     TEXT,
    enabled       INTEGER NOT NULL DEFAULT 1,
    UNIQUE(provider_key, model_slug),
    FOREIGN KEY (provider_key) REFERENCES config_store_providers(key) ON DELETE CASCADE
)`,
		},
		{
			Name: "models",
			Schema: `CREATE TABLE IF NOT EXISTS {{table}} (
    slug         TEXT PRIMARY KEY,
    metadata     TEXT NOT NULL,
    created_at   TEXT,
    updated_at   TEXT
)`,
		},
		{
			Name: "routes",
			Schema: `CREATE TABLE IF NOT EXISTS {{table}} (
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
)`,
		},
		{
			Name: "route_members",
			Schema: `CREATE TABLE IF NOT EXISTS {{table}} (
    route_alias  TEXT NOT NULL,
    ordinal      INTEGER NOT NULL,
    provider_key TEXT NOT NULL,
    model_slug   TEXT NOT NULL,
    PRIMARY KEY (route_alias, ordinal),
    UNIQUE (route_alias, provider_key, model_slug),
    FOREIGN KEY (route_alias) REFERENCES config_store_routes(alias) ON DELETE CASCADE,
    FOREIGN KEY (provider_key, model_slug) REFERENCES config_store_offers(provider_key, model_slug) ON DELETE RESTRICT
)`,
		},
		{
			Name: "settings",
			Schema: `CREATE TABLE IF NOT EXISTS {{table}} (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
)`,
		},
		{
			Name: "key_rotation",
			Schema: `CREATE TABLE IF NOT EXISTS {{table}} (
    provider_key TEXT PRIMARY KEY,
    active_index INTEGER NOT NULL DEFAULT 0,
    updated_at   TEXT
)`,
		},
		{
			Name: "operational_state",
			Schema: `CREATE TABLE IF NOT EXISTS {{table}} (
    scope_key    TEXT PRIMARY KEY,
    kind         TEXT NOT NULL,
    failure_count INTEGER NOT NULL DEFAULT 0,
    cool_until   INTEGER NOT NULL DEFAULT 0,
    quarantined  INTEGER NOT NULL DEFAULT 0,
    reason       TEXT DEFAULT '',
    generation   TEXT DEFAULT '',
    metadata     TEXT DEFAULT '',
    updated_at   TEXT
)`,
		},
		{
			Name: "changes",
			Schema: `CREATE TABLE IF NOT EXISTS {{table}} (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    batch_id    TEXT,
    action      TEXT NOT NULL,
    resource    TEXT NOT NULL,
    target_key  TEXT NOT NULL,
    before      TEXT,
    after       TEXT,
    applied     INTEGER DEFAULT 0,
    error       TEXT,
    revision    INTEGER DEFAULT 0,
    created_at  TEXT,
    applied_at  TEXT
)`,
		},
		{
			Name: "schema_migrations",
			Schema: `CREATE TABLE IF NOT EXISTS {{table}} (
    version     INTEGER PRIMARY KEY,
    applied_at  TEXT
)`,
		},
	}
}

// BindStore is called by the db.Registry after tables are created.
func (c *ConfigStoreConsumer) BindStore(s db.Store) error {
	if err := Migrate(context.Background(), s, c.logger); err != nil {
		return fmt.Errorf("migrate config_store schema: %w", err)
	}
	c.store = s
	sqliteStore := NewSQLiteStore(s, c.logger, c.extensionSpecs...)
	if c.mirrorPath != "" {
		sqliteStore.SetMirrorPath(c.mirrorPath)
	}
	c.configStore = sqliteStore
	if c.logger != nil {
		c.logger.Info("config_store persistence enabled")
	}
	return nil
}

func (*ConfigStoreConsumer) ManagesSchema() {}

func (*ConfigStoreConsumer) RequiredWithPersistence() bool { return true }

// DisablePersistence is called when persistence is unavailable.
func (c *ConfigStoreConsumer) DisablePersistence(reason error) {
	c.persistenceDisabled = true
	c.store = nil
	c.configStore = nil
	if c.logger != nil {
		c.logger.Error("config_store persistence disabled", "error", reason)
	}
}

// Store returns the ConfigStore for this consumer.
// Returns nil if persistence is disabled.
func (c *ConfigStoreConsumer) Store() ConfigStore {
	return c.configStore
}

// compile-time interface checks.
var (
	_ db.Consumer = (*ConfigStoreConsumer)(nil)
)
