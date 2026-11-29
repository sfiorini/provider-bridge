package store

import (
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"providerbridge/internal/config"
	"providerbridge/internal/db"
	dbsqlite "providerbridge/internal/extension/db/sqlite"

	_ "modernc.org/sqlite"
)

// --- minimal db.Store harness (white-box: the migration runner internals are
// part of what these tests pin) ---

type testStore struct {
	db     *sql.DB
	tables map[string]string
}

func newStoreHarness(t *testing.T, specs []db.TableSpec) *testStore {
	t.Helper()
	database, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "config.db")+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { database.Close() })
	if err := database.Ping(); err != nil {
		t.Fatalf("ping: %v", err)
	}

	ts := &testStore{db: database, tables: make(map[string]string, len(specs))}
	for _, spec := range specs {
		realName := "config_store_" + spec.Name
		ts.tables[spec.Name] = realName
		ddl := spec.Schema
		ddl = replaceTablePlaceholder(ddl, realName)
		if _, err := database.ExecContext(context.Background(), ddl); err != nil {
			t.Fatalf("create %s: %v", realName, err)
		}
	}
	return ts
}

// newLegacyHarness emulates the real upgrade sequence: the new binary creates
// any tables it declared (route_members) before binding the store, while every
// pre-existing table keeps the legacy schema.
func newLegacyHarness(t *testing.T) *testStore {
	t.Helper()
	current := NewConfigStoreConsumer(nil).Tables()
	legacy := legacyTableSpecs()

	byName := make(map[string]db.TableSpec, len(current))
	for _, spec := range current {
		byName[spec.Name] = spec
	}
	specs := make([]db.TableSpec, 0, len(current))
	for _, spec := range legacy {
		specs = append(specs, spec)
		delete(byName, spec.Name)
	}
	for _, spec := range byName {
		// New tables (route_members) are created with their current schema.
		specs = append(specs, spec)
	}
	return newStoreHarness(t, specs)
}

func newHarnessForCurrentSchema(t *testing.T) (*testStore, *SQLiteConfigStore) {
	t.Helper()
	c := NewConfigStoreConsumer(nil)
	ts := newStoreHarness(t, c.Tables())
	if err := c.BindStore(ts); err != nil {
		t.Fatalf("BindStore: %v", err)
	}
	return ts, c.Store().(*SQLiteConfigStore)
}

func replaceTablePlaceholder(script, value string) string {
	out := make([]byte, 0, len(script))
	for {
		idx := indexOf(script, "{{table}}")
		if idx < 0 {
			return string(append(out, script...))
		}
		out = append(out, script[:idx]...)
		out = append(out, value...)
		script = script[idx+len("{{table}}"):]
	}
}

func indexOf(haystack, needle string) int {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return i
		}
	}
	return -1
}

func (s *testStore) ConsumerName() string { return "config_store" }
func (s *testStore) Dialect() db.Dialect  { return db.DialectSQLite }
func (s *testStore) Table(name string) (string, error) {
	real, ok := s.tables[name]
	if !ok {
		return "", db.ErrTableNotRegistered
	}
	return real, nil
}
func (s *testStore) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	return s.db.ExecContext(ctx, q, args...)
}
func (s *testStore) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	return s.db.QueryContext(ctx, q, args...)
}
func (s *testStore) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	return s.db.QueryRowContext(ctx, q, args...)
}
func (s *testStore) WithTx(ctx context.Context, fn func(db.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	btx := &testTx{tx: tx, tables: s.tables}
	if err := fn(btx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

type testTx struct {
	tx     *sql.Tx
	tables map[string]string
}

func (t *testTx) Table(name string) (string, error) {
	real, ok := t.tables[name]
	if !ok {
		return "", db.ErrTableNotRegistered
	}
	return real, nil
}
func (t *testTx) ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error) {
	return t.tx.ExecContext(ctx, q, args...)
}
func (t *testTx) QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	return t.tx.QueryContext(ctx, q, args...)
}
func (t *testTx) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	return t.tx.QueryRowContext(ctx, q, args...)
}

// legacyTableSpecs is the schema the pre-ordered-routing binary created. It is
// the upgrade baseline: a database in this shape must migrate without losing a
// single row and without changing how legacy routes resolve.
func legacyTableSpecs() []db.TableSpec {
	return []db.TableSpec{
		{Name: "providers", Schema: `CREATE TABLE IF NOT EXISTS {{table}} (
    key          TEXT PRIMARY KEY,
    base_url     TEXT NOT NULL,
    api_key      TEXT NOT NULL,
    version      TEXT DEFAULT '',
    protocol     TEXT DEFAULT 'anthropic',
    enabled      INTEGER DEFAULT 1,
    user_agent   TEXT DEFAULT '',
    web_search   TEXT,
    extensions   TEXT,
    created_at   TEXT,
    updated_at   TEXT
)`},
		{Name: "offers", Schema: `CREATE TABLE IF NOT EXISTS {{table}} (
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
    UNIQUE(provider_key, model_slug),
    FOREIGN KEY (provider_key) REFERENCES config_store_providers(key) ON DELETE CASCADE
)`},
		{Name: "models", Schema: `CREATE TABLE IF NOT EXISTS {{table}} (
    slug         TEXT PRIMARY KEY,
    metadata     TEXT NOT NULL,
    created_at   TEXT,
    updated_at   TEXT
)`},
		{Name: "routes", Schema: `CREATE TABLE IF NOT EXISTS {{table}} (
    alias             TEXT PRIMARY KEY,
    model_slug        TEXT NOT NULL,
    provider_key      TEXT DEFAULT '',
    display_name      TEXT DEFAULT '',
    context_window    INTEGER DEFAULT 0,
    max_output_tokens INTEGER DEFAULT 0,
    extensions        TEXT,
    web_search        TEXT,
    created_at        TEXT,
    updated_at        TEXT
)`},
		{Name: "settings", Schema: `CREATE TABLE IF NOT EXISTS {{table}} (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
)`},
		{Name: "key_rotation", Schema: `CREATE TABLE IF NOT EXISTS {{table}} (
    provider_key TEXT PRIMARY KEY,
    active_index INTEGER NOT NULL DEFAULT 0,
    updated_at   TEXT
)`},
		{Name: "changes", Schema: `CREATE TABLE IF NOT EXISTS {{table}} (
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
)`},
		{Name: "schema_migrations", Schema: `CREATE TABLE IF NOT EXISTS {{table}} (
    version     INTEGER PRIMARY KEY,
    applied_at  TEXT
)`},
	}
}

// seedLegacyDatabase writes rows exactly as the pre-change binary would: no
// kind, no managed/allowed_offers, no offers.enabled and no members table.
func seedLegacyDatabase(t *testing.T, ts *testStore) {
	t.Helper()
	statements := []string{
		`INSERT INTO config_store_settings (key, value) VALUES ('mode', 'Transform')`,
		`INSERT INTO config_store_settings (key, value) VALUES ('addr', '127.0.0.1:38440')`,
		`INSERT INTO config_store_settings (key, value) VALUES ('__graph_revision', '1700000000000000000')`,
		`INSERT INTO config_store_models (slug, metadata) VALUES ('fast', '{"context_window":128000,"max_output_tokens":16000}')`,
		`INSERT INTO config_store_providers (key, base_url, api_key, version, protocol, enabled, user_agent, web_search, extensions)
			VALUES ('agent-a', 'https://agent-a.example.test', 'sk-agent-a', '2023-06-01', 'anthropic', 1, '', '{}', '{}')`,
		`INSERT INTO config_store_offers (provider_key, model_slug, upstream_name, priority, input_price, output_price, cache_write, cache_read)
			VALUES ('agent-a', 'fast', 'fast-upstream', 1, 1.0, 2.0, 0, 0)`,
		`INSERT INTO config_store_routes (alias, model_slug, provider_key, display_name, context_window, max_output_tokens)
			VALUES ('legacy-single', 'fast-upstream', 'agent-a', 'Legacy', 128000, 16000)`,
	}
	for _, statement := range statements {
		if _, err := ts.db.ExecContext(context.Background(), statement); err != nil {
			t.Fatalf("seed legacy row: %v\n%s", err, statement)
		}
	}
}

func schemaVersion(t *testing.T, ts *testStore) int {
	t.Helper()
	var version int
	if err := ts.db.QueryRowContext(context.Background(),
		"SELECT COALESCE(MAX(version), 0) FROM config_store_schema_migrations").Scan(&version); err != nil {
		t.Fatalf("read version: %v", err)
	}
	return version
}

func columnNames(t *testing.T, ts *testStore, table string) map[string]bool {
	t.Helper()
	rows, err := ts.db.QueryContext(context.Background(), "PRAGMA table_info("+table+")")
	if err != nil {
		t.Fatalf("table_info %s: %v", table, err)
	}
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var (
			cid      int
			name     string
			ctype    string
			notNull  int
			dflt     sql.NullString
			primaryK int
		)
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &primaryK); err != nil {
			t.Fatalf("scan table_info: %v", err)
		}
		out[name] = true
	}
	return out
}

// TestMigrateUpgradesLegacyDatabase covers the upgrade of a database produced by
// the pre-change binary: the baseline is recognized by inspection, the ordered
// routing version is applied, and every legacy row survives unchanged.
func TestMigrateUpgradesLegacyDatabase(t *testing.T) {
	ctx := context.Background()
	ts := newLegacyHarness(t)
	seedLegacyDatabase(t, ts)

	if err := Migrate(ctx, ts, nil); err != nil {
		t.Fatalf("Migrate() error = %v", err)
	}
	if got, want := schemaVersion(t, ts), CurrentSchemaVersion; got != want {
		t.Fatalf("schema version = %d, want %d", got, want)
	}

	for _, column := range []string{"managed", "allowed_offers"} {
		if !columnNames(t, ts, "config_store_providers")[column] {
			t.Fatalf("providers.%s missing after migration", column)
		}
	}
	for _, column := range []string{"kind", "model_slug"} {
		if !columnNames(t, ts, "config_store_routes")[column] {
			t.Fatalf("routes.%s missing after migration", column)
		}
	}
	if !columnNames(t, ts, "config_store_offers")["enabled"] {
		t.Fatal("offers.enabled missing after migration")
	}

	var kind, modelSlug, providerKey string
	if err := ts.db.QueryRowContext(ctx,
		"SELECT kind, model_slug, provider_key FROM config_store_routes WHERE alias = 'legacy-single'").
		Scan(&kind, &modelSlug, &providerKey); err != nil {
		t.Fatalf("read migrated route: %v", err)
	}
	if kind != routeKindLegacy || modelSlug != "fast-upstream" || providerKey != "agent-a" {
		t.Fatalf("migrated route = (%q,%q,%q), want (legacy,fast-upstream,agent-a)", kind, modelSlug, providerKey)
	}

	var managed, enabled int
	var allowed sql.NullString
	if err := ts.db.QueryRowContext(ctx,
		"SELECT managed, allowed_offers FROM config_store_providers WHERE key = 'agent-a'").
		Scan(&managed, &allowed); err != nil {
		t.Fatalf("read migrated provider: %v", err)
	}
	if managed != 0 || allowed.Valid {
		t.Fatalf("migrated provider managed=%d allowed=%v, want unmanaged with no allowlist", managed, allowed)
	}
	if err := ts.db.QueryRowContext(ctx,
		"SELECT enabled FROM config_store_offers WHERE provider_key = 'agent-a' AND model_slug = 'fast'").
		Scan(&enabled); err != nil {
		t.Fatalf("read migrated offer: %v", err)
	}
	if enabled != 1 {
		t.Fatalf("migrated offer enabled = %d, want 1 (legacy offers keep serving)", enabled)
	}

	// The same loaded config the deployment would serve after the upgrade.
	c := NewConfigStoreConsumer(nil)
	if err := c.BindStore(ts); err != nil {
		t.Fatalf("BindStore after migration: %v", err)
	}
	cs := c.Store()
	revision, err := cs.CurrentRevision()
	if err != nil {
		t.Fatalf("CurrentRevision: %v", err)
	}
	if revision != "1700000000000000000" {
		t.Fatalf("revision = %q, want the pre-upgrade revision", revision)
	}
	loaded, err := cs.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	route, ok := loaded.Routes["legacy-single"]
	if !ok {
		t.Fatal("legacy route lost during migration")
	}
	if route.IsWrapper() {
		t.Fatal("legacy route became a wrapper")
	}
	if route.Provider != "agent-a" {
		t.Fatalf("legacy route provider = %q, want agent-a", route.Provider)
	}
	if loaded.ProviderDefs["agent-a"].Managed {
		t.Fatal("legacy provider became managed")
	}
	if got := loaded.ProviderDefs["agent-a"].OfferAvailability("fast"); got != config.OfferAvailable {
		t.Fatalf("legacy offer availability = %q, want available", got)
	}
}

func TestMigrateIsIdempotentAndRefusesNewerSchema(t *testing.T) {
	ctx := context.Background()

	_, _ = newHarnessForCurrentSchema(t) // registers the current specs

	ts := newStoreHarness(t, NewConfigStoreConsumer(nil).Tables())
	for i := 0; i < 2; i++ {
		if err := Migrate(ctx, ts, nil); err != nil {
			t.Fatalf("Migrate() run %d error = %v", i+1, err)
		}
	}
	if got := schemaVersion(t, ts); got != CurrentSchemaVersion {
		t.Fatalf("schema version = %d, want %d", got, CurrentSchemaVersion)
	}

	if _, err := ts.db.ExecContext(ctx,
		"INSERT INTO config_store_schema_migrations (version, applied_at) VALUES (?, '')", CurrentSchemaVersion+1); err != nil {
		t.Fatalf("insert newer version: %v", err)
	}
	if err := Migrate(ctx, ts, nil); !errors.Is(err, ErrSchemaTooNew) {
		t.Fatalf("Migrate() over newer schema error = %v, want ErrSchemaTooNew", err)
	}
}

// TestSaveConfigIfRevisionRejectsStaleWriter proves the CAS precondition: the
// losing writer leaves the database exactly as the winner left it.
func TestSaveConfigIfRevisionRejectsStaleWriter(t *testing.T) {
	_, cs := newHarnessForCurrentSchema(t)
	ctx := context.Background()

	base := casTestConfig()
	if err := cs.SeedFromConfig(&base); err != nil {
		t.Fatalf("SeedFromConfig: %v", err)
	}
	revision, err := cs.CurrentRevision()
	if err != nil {
		t.Fatalf("CurrentRevision: %v", err)
	}

	first := casTestConfig()
	first.Defaults.MaxTokens = 111
	firstRevision, err := cs.SaveConfigIfRevision(ctx, &first, revision)
	if err != nil {
		t.Fatalf("first SaveConfigIfRevision: %v", err)
	}

	second := casTestConfig()
	second.Defaults.MaxTokens = 222
	if _, err := cs.SaveConfigIfRevision(ctx, &second, revision); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("stale SaveConfigIfRevision error = %v, want ErrRevisionConflict", err)
	}

	loaded, err := cs.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if loaded.Defaults.MaxTokens != 111 {
		t.Fatalf("persisted max_tokens = %d, want 111 (stale writer must not apply)", loaded.Defaults.MaxTokens)
	}
	current, err := cs.CurrentRevision()
	if err != nil {
		t.Fatalf("CurrentRevision: %v", err)
	}
	if current != firstRevision {
		t.Fatalf("revision = %q, want %q (stale writer must not bump)", current, firstRevision)
	}
}

// TestSaveConfigIfRevisionConcurrentEditsHaveOneWinner pins the single-writer
// property under real contention on one database.
func TestSaveConfigIfRevisionConcurrentEditsHaveOneWinner(t *testing.T) {
	_, cs := newHarnessForCurrentSchema(t)
	ctx := context.Background()

	seedCfg := casTestConfig()
	if err := cs.SeedFromConfig(&seedCfg); err != nil {
		t.Fatalf("SeedFromConfig: %v", err)
	}
	base, err := cs.CurrentRevision()
	if err != nil {
		t.Fatalf("CurrentRevision: %v", err)
	}

	const writers = 8
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		wins    int
		results []error
	)
	start := make(chan struct{})
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cfg := casTestConfig()
			cfg.Defaults.MaxTokens = 1000 + i
			<-start
			_, err := cs.SaveConfigIfRevision(ctx, &cfg, base)
			mu.Lock()
			defer mu.Unlock()
			results = append(results, err)
			if err == nil {
				wins++
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if wins != 1 {
		t.Fatalf("successful concurrent writers = %d, want exactly 1 (errors: %v)", wins, results)
	}
	for _, err := range results {
		if err != nil && !errors.Is(err, ErrRevisionConflict) {
			t.Fatalf("unexpected concurrent save error = %v, want nil or ErrRevisionConflict", err)
		}
	}
}

// TestSaveConfigInterruptedTransactionLeavesPriorRevision forces a write failure
// after the revision bump was written inside the transaction and proves the
// commit is atomic: the previous revision and rows survive untouched.
func TestSaveConfigInterruptedTransactionLeavesPriorRevision(t *testing.T) {
	ts, cs := newHarnessForCurrentSchema(t)
	ctx := context.Background()

	seedCfg := casTestConfig()
	if err := cs.SeedFromConfig(&seedCfg); err != nil {
		t.Fatalf("SeedFromConfig: %v", err)
	}
	before, err := cs.CurrentRevision()
	if err != nil {
		t.Fatalf("CurrentRevision: %v", err)
	}

	bad := casTestConfig()
	bad.Routes = map[string]config.RouteEntry{
		"broken": {
			Provider: "anthropic",
			Model:    "claude-sonnet",
			Members: []config.RouteMember{
				{Provider: "missing-provider", Model: "claude-sonnet"},
			},
		},
	}
	fc := bad.ToFileConfig()
	err = ts.WithTx(ctx, func(tx db.Tx) error {
		settingsTable, err := tx.Table("settings")
		if err != nil {
			return err
		}
		next, err := bumpRevisionTx(ctx, tx, settingsTable, before)
		if err != nil {
			return err
		}
		// The membership insert violates the composite offer foreign key, so
		// this fails exactly like a save interrupted after the revision bump.
		if err := replaceConfigTx(ctx, tx, fc, next); err != nil {
			return err
		}
		return errors.New("simulated interruption before commit")
	})
	if err == nil {
		t.Fatal("interrupted save error = nil, want a write failure")
	}

	after, err := cs.CurrentRevision()
	if err != nil {
		t.Fatalf("CurrentRevision: %v", err)
	}
	if after != before {
		t.Fatalf("revision after interrupted save = %q, want unchanged %q", after, before)
	}
	loaded, err := cs.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if _, ok := loaded.Routes["broken"]; ok {
		t.Fatal("interrupted save left a partial route behind")
	}
	if loaded.Defaults.MaxTokens != casTestConfig().Defaults.MaxTokens {
		t.Fatalf("interrupted save changed persisted config: %+v", loaded.Defaults)
	}

	var members int
	if err := ts.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM config_store_route_members").Scan(&members); err != nil {
		t.Fatalf("count members: %v", err)
	}
	if members != 0 {
		t.Fatalf("route members after rollback = %d, want 0", members)
	}
}

// TestMirrorPublicationFollowsDurableCommit covers mirror success, mirror
// failure (database stays authoritative) and restore of the mirror into an
// empty database.
func TestMirrorPublicationFollowsDurableCommit(t *testing.T) {
	ctx := context.Background()
	_, cs := newHarnessForCurrentSchema(t)
	mirrorPath := filepath.Join(t.TempDir(), "config.yml")
	cs.SetMirrorPath(mirrorPath)

	seedCfg := casTestConfig()
	if err := cs.SeedFromConfig(&seedCfg); err != nil {
		t.Fatalf("SeedFromConfig: %v", err)
	}
	// Seeding imports the file and must not rewrite it; the first committed
	// graph edit is what publishes the mirror.
	if _, err := os.Stat(mirrorPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("seed wrote the mirror: %v", err)
	}
	firstEdit := casTestConfig()
	firstEdit.Defaults.MaxTokens = 1024
	if _, err := cs.SaveConfig(ctx, &firstEdit); err != nil {
		t.Fatalf("SaveConfig(first edit): %v", err)
	}
	if err := cs.LastMirrorError(); err != nil {
		t.Fatalf("mirror error after first committed edit = %v", err)
	}
	mirrored, err := os.ReadFile(mirrorPath)
	if err != nil {
		t.Fatalf("read mirror: %v", err)
	}
	parsed, err := config.LoadFromYAML(mirrored)
	if err != nil {
		t.Fatalf("mirror is not loadable YAML: %v\n%s", err, mirrored)
	}
	if _, ok := parsed.Routes["claude-sonnet"]; !ok {
		t.Fatalf("mirror lost the legacy route:\n%s", mirrored)
	}
	if _, err := os.Stat(mirrorPath + ".tmp"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("mirror temp file left behind: %v", err)
	}

	// Mirror failure: point at an unwritable directory. The save must still
	// commit and report the mirror problem separately.
	cs.SetMirrorPath(filepath.Join(t.TempDir(), "missing", "config.yml"))
	next := casTestConfig()
	next.Defaults.MaxTokens = 4096
	revision, err := cs.SaveConfig(ctx, &next)
	if err != nil {
		t.Fatalf("SaveConfig with failing mirror = %v, want success", err)
	}
	if cs.LastMirrorError() == nil {
		t.Fatal("LastMirrorError() = nil, want the mirror write failure")
	}
	current, err := cs.CurrentRevision()
	if err != nil {
		t.Fatalf("CurrentRevision: %v", err)
	}
	if current != revision {
		t.Fatalf("revision = %q, want committed %q", current, revision)
	}
	loadedAfterFailure, err := cs.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if loadedAfterFailure.Defaults.MaxTokens != 4096 {
		t.Fatalf("committed max_tokens = %d, want 4096", loadedAfterFailure.Defaults.MaxTokens)
	}

	// Restore: the mirror written before the failed publish seeds an empty
	// database, and the result matches what the mirror contains.
	_, restored := newHarnessForCurrentSchema(t)
	databaseConfig, err := config.LoadFromYAML(mirrored)
	if err != nil {
		t.Fatalf("reload mirror: %v", err)
	}
	if err := restored.SeedFromConfig(&databaseConfig); err != nil {
		t.Fatalf("restore seed: %v", err)
	}
	restoredCfg, err := restored.LoadAll()
	if err != nil {
		t.Fatalf("restored LoadAll: %v", err)
	}
	if len(restoredCfg.ProviderDefs) != len(databaseConfig.ProviderDefs) {
		t.Fatalf("restored providers = %d, want %d", len(restoredCfg.ProviderDefs), len(databaseConfig.ProviderDefs))
	}
	if len(restoredCfg.Routes) != len(databaseConfig.Routes) {
		t.Fatalf("restored routes = %d, want %d", len(restoredCfg.Routes), len(databaseConfig.Routes))
	}
}

// TestOrderedRoutingRoundTripThroughDatabase keeps wrappers, allowlists and
// disabled offers intact across a save, a reopen (restart) and a load.
func TestOrderedRoutingRoundTripThroughDatabase(t *testing.T) {
	ts, cs := newHarnessForCurrentSchema(t)
	ctx := context.Background()

	cfg := orderedRoutingConfig()
	revision, err := cs.SaveConfig(ctx, &cfg)
	if err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	// Restart: a new store over the same database must read the same graph.
	reopened := NewSQLiteStore(ts, nil)
	loaded, err := reopened.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll after restart: %v", err)
	}
	reopenedRevision, err := reopened.CurrentRevision()
	if err != nil {
		t.Fatalf("CurrentRevision after restart: %v", err)
	}
	if reopenedRevision != revision {
		t.Fatalf("revision after restart = %q, want %q", reopenedRevision, revision)
	}

	route := loaded.Routes["coding"]
	if !route.IsWrapper() {
		t.Fatal("wrapper route lost its membership on restart")
	}
	want := []config.RouteMember{
		{Provider: "hosted", Model: "balanced"},
		{Provider: "agent-a", Model: "fast"},
	}
	if len(route.Members) != len(want) {
		t.Fatalf("members after restart = %v, want %v", route.Members, want)
	}
	for i := range want {
		if route.Members[i] != want[i] {
			t.Fatalf("member %d = %v, want %v (ordinal order must survive)", i, route.Members[i], want[i])
		}
	}
	if !loaded.ProviderDefs["agent-a"].Managed {
		t.Fatal("managed flag lost on restart")
	}
	if got := loaded.ProviderDefs["agent-a"].AllowedOffers; len(got) != 1 || got[0] != "fast" {
		t.Fatalf("allowlist after restart = %v, want [fast]", got)
	}
	offer, ok := loaded.ProviderDefs["hosted"].Offer("balanced")
	if !ok {
		t.Fatal("hosted/balanced offer lost on restart")
	}
	if !offer.Disabled {
		t.Fatal("disabled offer became enabled after restart")
	}

	var (
		ordinals  int
		memberKey string
	)
	if err := ts.db.QueryRowContext(ctx,
		"SELECT COUNT(*), MIN(provider_key) FROM config_store_route_members WHERE route_alias = 'coding'").
		Scan(&ordinals, &memberKey); err != nil {
		t.Fatalf("read members: %v", err)
	}
	if ordinals != 2 {
		t.Fatalf("persisted member rows = %d, want 2", ordinals)
	}

	// Replacing the membership must replace, not append.
	entry := loaded.Routes["coding"]
	entry.Members = []config.RouteMember{{Provider: "agent-a", Model: "fast"}}
	loaded.Routes["coding"] = entry
	if _, err := reopened.SaveConfig(ctx, loaded); err != nil {
		t.Fatalf("SaveConfig(shrink membership): %v", err)
	}
	var remaining int
	if err := ts.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM config_store_route_members WHERE route_alias = 'coding'").Scan(&remaining); err != nil {
		t.Fatalf("count members: %v", err)
	}
	if remaining != 1 {
		t.Fatalf("member rows after replacing membership = %d, want 1", remaining)
	}
}

// TestLegacyFixtureYAMLIsRollbackCompatible proves the legacy fixture has no
// ordered-routing keys, so a pre-change binary can still read the mirror.
func TestLegacyFixtureYAMLIsRollbackCompatible(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "configgraph", "testdata", "legacy-routing.yml"))
	if err != nil {
		t.Fatalf("read legacy fixture: %v", err)
	}
	for _, banned := range []string{"members:", "managed:", "allowed_offers:", "enabled:"} {
		if containsLine(string(raw), banned) {
			t.Fatalf("legacy fixture contains ordered-routing key %q", banned)
		}
	}
	cfg, err := config.LoadFromYAML(raw)
	if err != nil {
		t.Fatalf("legacy fixture no longer loads: %v", err)
	}
	if len(cfg.Routes) != 2 {
		t.Fatalf("legacy fixture routes = %d, want 2", len(cfg.Routes))
	}

	// Round-trip through the database and back to YAML: the mirror of an
	// unmodified legacy database must still carry no ordered-routing keys.
	_, cs := newHarnessForCurrentSchema(t)
	if err := cs.SeedFromConfig(&cfg); err != nil {
		t.Fatalf("SeedFromConfig: %v", err)
	}
	exported, err := cs.ExportYAML(true)
	if err != nil {
		t.Fatalf("ExportYAML: %v", err)
	}
	for _, banned := range []string{"members:", "managed:", "allowed_offers:", "enabled:"} {
		if containsLine(string(exported), banned) {
			t.Fatalf("exported legacy config gained %q\n%s", banned, exported)
		}
	}
}

func containsLine(haystack, needle string) bool {
	for _, line := range splitLines(haystack) {
		trimmed := trimSpace(line)
		if len(trimmed) >= len(needle) && trimmed[:len(needle)] == needle {
			return true
		}
	}
	return false
}

func splitLines(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	out = append(out, s[start:])
	return out
}

func trimSpace(s string) string {
	start, end := 0, len(s)
	for start < end && (s[start] == ' ' || s[start] == '\t' || s[start] == '\r') {
		start++
	}
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t' || s[end-1] == '\r') {
		end--
	}
	return s[start:end]
}

// TestWrapperWithoutMemberRowsFailsClosed proves a wrapper whose membership rows
// vanished cannot silently degrade into a legacy route.
func TestWrapperWithoutMemberRowsFailsClosed(t *testing.T) {
	ts, cs := newHarnessForCurrentSchema(t)
	ctx := context.Background()

	cfg := orderedRoutingConfig()
	if _, err := cs.SaveConfig(ctx, &cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	if _, err := ts.db.ExecContext(ctx,
		"DELETE FROM config_store_route_members WHERE route_alias = 'coding'"); err != nil {
		t.Fatalf("delete members: %v", err)
	}

	_, err := cs.LoadAll()
	if err == nil {
		t.Fatal("LoadAll() error = nil, want a validation error for the empty wrapper")
	}
	if !containsText(err.Error(), "members must contain at least one provider/model pair") {
		t.Fatalf("LoadAll() error = %v, want an empty-membership validation error", err)
	}
}

// TestIncrementalOfferAndProviderChangesPreserveOrderedState covers the legacy
// staged-change path: updating one field must not re-enable a disabled offer or
// turn a managed provider back into an unmanaged one.
func TestIncrementalOfferAndProviderChangesPreserveOrderedState(t *testing.T) {
	_, cs := newHarnessForCurrentSchema(t)
	ctx := context.Background()

	cfg := orderedRoutingConfig()
	if _, err := cs.SaveConfig(ctx, &cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	stage := func(change ChangeRow) {
		t.Helper()
		if _, err := cs.StageChange(change); err != nil {
			t.Fatalf("StageChange: %v", err)
		}
	}
	stage(ChangeRow{
		BatchID: "b1", Action: "update", Resource: "provider", TargetKey: "agent-a",
		After: `{"base_url":"https://agent-a-2.example.test"}`,
	})
	stage(ChangeRow{
		BatchID: "b1", Action: "update", Resource: "offer", TargetKey: "hosted/balanced",
		After: `{"provider_key":"hosted","model_slug":"balanced","priority":7}`,
	})
	if err := cs.ApplyPendingChanges(ctx, nil); err != nil {
		t.Fatalf("ApplyPendingChanges: %v", err)
	}

	loaded, err := cs.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	agentA := loaded.ProviderDefs["agent-a"]
	if agentA.BaseURL != "https://agent-a-2.example.test" {
		t.Fatalf("provider base_url = %q, want the updated value", agentA.BaseURL)
	}
	if !agentA.Managed {
		t.Fatal("provider update cleared the managed flag")
	}
	if got := agentA.AllowedOffers; len(got) != 1 || got[0] != "fast" {
		t.Fatalf("provider update changed the allowlist to %v", got)
	}
	offer, ok := loaded.ProviderDefs["hosted"].Offer("balanced")
	if !ok {
		t.Fatal("offer disappeared after update")
	}
	if !offer.Disabled {
		t.Fatal("offer update silently re-enabled a disabled offer")
	}
	if offer.Priority != 7 {
		t.Fatalf("offer priority = %d, want 7", offer.Priority)
	}
	if route := loaded.Routes["coding"]; !route.IsWrapper() {
		t.Fatal("wrapper route lost its membership after unrelated staged changes")
	}
}

func containsText(haystack, needle string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}

func TestStagedApplyConflictAndInvalidBatch(t *testing.T) {
	_, cs := newHarnessForCurrentSchema(t)
	cfg := orderedRoutingConfig()
	ctx := context.Background()
	rev, err := cs.SaveConfig(ctx, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	stage := func(resource, key string) {
		t.Helper()
		if _, err := cs.StageChange(ChangeRow{Action: "delete", Resource: resource, TargetKey: key}); err != nil {
			t.Fatal(err)
		}
	}
	stage("offer", "agent-a/fast")
	rev, err = cs.SaveConfigIfRevision(ctx, &cfg, rev)
	if err != nil {
		t.Fatal(err)
	}
	if err := cs.ApplyPendingChanges(ctx, nil); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("stale apply: %v", err)
	}
	if err := cs.DiscardPendingChanges(); err != nil {
		t.Fatal(err)
	}
	stage("offer", "agent-a/fast")
	stage("offer", "hosted/balanced")
	if err := cs.ApplyPendingChanges(ctx, nil); err == nil {
		t.Fatal("accepted empty wrapper")
	}
	current, err := cs.CurrentRevision()
	if err != nil || current != rev {
		t.Fatalf("revision after rejection %q, %v", current, err)
	}
	pending, err := cs.ListPendingChanges()
	if err != nil || len(pending) != 2 {
		t.Fatalf("pending after rejection %v, %v", pending, err)
	}
	loaded, err := cs.LoadAll()
	if err != nil || len(loaded.Routes["coding"].Members) != 2 {
		t.Fatalf("lost committed members: %v", err)
	}
}

func TestMirrorUsesPrivateUniqueTempAndRejectsOlderPublication(t *testing.T) {
	_, cs := newHarnessForCurrentSchema(t)
	path := filepath.Join(t.TempDir(), "config-mirror.yml")
	cs.SetMirrorPath(path)
	if err := os.WriteFile(path, []byte("seed"), 0400); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".tmp", []byte("sentinel"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := orderedRoutingConfig()
	if _, err := cs.SaveConfig(context.Background(), &cfg); err != nil {
		t.Fatal(err)
	}
	cs.publishMirror(config.FileConfig{}, "1")
	if err := cs.LastMirrorError(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0400 {
		t.Fatalf("mirror permissions: %v %v", info, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(raw), "coding") {
		t.Fatalf("stale mirror: %v", err)
	}
	raw, err = os.ReadFile(path + ".tmp")
	if err != nil || string(raw) != "sentinel" {
		t.Fatal("overwrote unrelated temp file")
	}
}

func TestPreparedStagedApplyLosesRaceToGraphCAS(t *testing.T) {
	_, cs := newHarnessForCurrentSchema(t)
	ctx := context.Background()
	cfg := orderedRoutingConfig()
	rev, err := cs.SaveConfig(ctx, &cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cs.StageChange(ChangeRow{Action: "update", Resource: "provider", TargetKey: "agent-a", After: `{"base_url":"https://loser.test"}`}); err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	release := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		result <- cs.ApplyPreparedChanges(ctx, func(*config.Config) error {
			close(ready)
			<-release
			return nil
		}, func() { t.Error("published stale candidate") })
	}()
	<-ready
	_, saveErr := cs.SaveConfigIfRevision(ctx, &cfg, rev)
	close(release)
	if saveErr != nil {
		t.Fatal(saveErr)
	}
	if err := <-result; !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("staged writer: %v", err)
	}
}

// The compressed database was seeded and cleanly closed by aa7900b using
// legacy-routing.yml, the SQLite extension, and fixture-only credentials.
func TestUpgradeBinaryGeneratedLegacyDatabase(t *testing.T) {
	for _, corrupt := range []bool{false, true} {
		t.Run(map[bool]string{false: "valid", true: "orphan"}[corrupt], func(t *testing.T) {
			source, err := os.Open(filepath.Join("..", "configgraph", "testdata", "legacy-routing.db.gz"))
			if err != nil {
				t.Fatal(err)
			}
			defer source.Close()
			compressed, err := gzip.NewReader(source)
			if err != nil {
				t.Fatal(err)
			}
			defer compressed.Close()
			data, err := io.ReadAll(compressed)
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(t.TempDir(), "restored.db")
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			database, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer database.Close()
			database.SetMaxOpenConns(1)
			if corrupt {
				if _, err = database.Exec("UPDATE config_store_offers SET provider_key='missing' WHERE provider_key='agent-a'"); err != nil {
					t.Fatal(err)
				}
			}
			if _, err = database.Exec("PRAGMA foreign_keys=ON"); err != nil {
				t.Fatal(err)
			}
			consumer := NewConfigStoreConsumer(nil)
			consumer.SetExtensionSpecs(dbsqlite.ConfigSpecs())
			ts := &testStore{db: database, tables: map[string]string{}}
			for _, spec := range consumer.Tables() {
				ts.tables[spec.Name] = "config_store_" + spec.Name
			}
			err = consumer.BindStore(ts)
			if corrupt {
				if err == nil || schemaVersion(t, ts) != 0 || columnNames(t, ts, "config_store_routes")["kind"] {
					t.Fatalf("invalid migration was not rolled back: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := consumer.Store().LoadAll()
			if err != nil || cfg.Routes["legacy-single"].Model != "fast-upstream" {
				t.Fatalf("upgraded legacy route: %v", err)
			}
		})
	}
}

func TestLoadExistingACPGraphWithConflictingCAsAndUnknownAlias(t *testing.T) {
	ctx := context.Background()
	_, cs := newHarnessForCurrentSchema(t)
	raw := `mode: Transform
models:
  m: {}
providers:
  hosted:
    protocol: openai-chat
    base_url: https://hosted.example.test
    api_key: fixture
    offers: [{model: m}]
  first:
    protocol: acp
    managed: true
    acp: {runner_id: shared, address: localhost:1, ca_file: first-ca}
  second:
    protocol: acp
    managed: true
    acp: {runner_id: shared, address: localhost:2, ca_file: second-ca}
routes:
  hosted-route: hosted/m
  unknown-legacy: first/unknown
`
	legacy, err := config.LoadFromYAMLWithOptions([]byte(raw), config.LoadOptions{Persisted: true})
	if err != nil {
		t.Fatal(err)
	}
	rev, err := cs.SaveConfig(ctx, &legacy)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := cs.LoadAll()
	if err != nil {
		t.Fatalf("read persisted graph: %v", err)
	}
	if loaded.ProviderDefs["hosted"].Protocol != config.ProtocolOpenAIChat || loaded.Routes["unknown-legacy"].Provider != "first" {
		t.Fatalf("persisted provider and route definitions were not preserved")
	}
	loaded.Defaults.SystemPrompt = "unrelated graph edit"
	if _, err := cs.SaveConfigIfRevision(ctx, loaded, rev); err != nil {
		t.Fatalf("unrelated graph edit blocked: %v", err)
	}
}
