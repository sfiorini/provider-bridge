package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"providerbridge/internal/config"
	"providerbridge/internal/db"
)

// SQLiteConfigStore implements ConfigStore backed by a SQLite database.
type SQLiteConfigStore struct {
	db             db.Store
	logger         *slog.Logger
	applyMu        sync.Mutex
	extensionSpecs []config.ExtensionConfigSpec

	// commitHook, when installed, runs inside every graph-write transaction
	// and its rows persist atomically with the graph change it observes.
	commitHookMu sync.Mutex
	commitHook   GraphCommitHook

	// mirrorPath, when set, is the YAML mirror written after every durable
	// commit. mirrorMu guards the mirror state; a mirror failure never fails a
	// committed save, it is recorded for diagnostics and retried on the next
	// save.
	mirrorMu   sync.Mutex
	mirrorPath string
	mirrorErr  error
}

const graphRevisionSettingKey = "__graph_revision"

// NewSQLiteStore creates a new SQLiteConfigStore.
func NewSQLiteStore(s db.Store, logger *slog.Logger, extensionSpecs ...config.ExtensionConfigSpec) *SQLiteConfigStore {
	return &SQLiteConfigStore{db: s, logger: logger, extensionSpecs: extensionSpecs}
}

// Compile-time interface check.
var _ ConfigStore = (*SQLiteConfigStore)(nil)

// --- helpers ---

func (s *SQLiteConfigStore) table(name string) string {
	t, err := s.db.Table(name)
	if err != nil {
		panic(fmt.Sprintf("table %q not registered: %v", name, err))
	}
	return t
}

func nowStr() string {
	return time.Now().UTC().Format(time.RFC3339)
}

// --- SeedFromConfig ---

// SeedFromConfig populates the main tables from a config.Config.
// Clears existing data then writes settings, models, providers+offers, and routes.
func (s *SQLiteConfigStore) SeedFromConfig(cfg *config.Config) error {
	fc := cfg.ToFileConfig()
	err := s.db.WithTx(context.Background(), func(tx db.Tx) error {
		settingsTable, err := tx.Table("settings")
		if err != nil {
			return err
		}
		next, err := bumpRevisionTx(context.Background(), tx, settingsTable, "")
		if err != nil {
			return err
		}
		return replaceConfigTx(context.Background(), tx, fc, next)
	})
	if err != nil {
		return err
	}
	// Seeding imports a file; it must never rewrite it. The mirror is
	// published for committed graph edits only, so a seed file keeps its
	// comments and layout until an administrator edits the graph.
	return nil
}

func (s *SQLiteConfigStore) SaveConfig(ctx context.Context, cfg *config.Config) (string, error) {
	if cfg == nil {
		return "", errors.New("save config: config is nil")
	}
	if err := cfg.Validate(); err != nil {
		return "", fmt.Errorf("save config: validate: %w", err)
	}
	fc := cfg.ToFileConfig()

	var revision string
	if err := s.db.WithTx(ctx, func(tx db.Tx) error {
		settingsTable, err := tx.Table("settings")
		if err != nil {
			return err
		}
		next, err := bumpRevisionTx(ctx, tx, settingsTable, "")
		if err != nil {
			return err
		}
		if err := s.applyGraphCommitHook(ctx, tx, fc, next); err != nil {
			return err
		}
		if err := replaceConfigTx(ctx, tx, fc, next); err != nil {
			return err
		}
		revision = next
		return nil
	}); err != nil {
		return "", fmt.Errorf("save config: %w", err)
	}
	s.publishMirror(fc, revision)
	return revision, nil
}

// SaveConfigIfRevision saves cfg only when the persisted graph revision still
// equals expectedRevision. The precondition is enforced by a single conditional
// UPDATE, so the transaction takes SQLite's write lock at once (a deferred
// read-then-write would surface SQLITE_BUSY under concurrent editors) and a
// losing writer leaves the database untouched.
func (s *SQLiteConfigStore) SaveConfigIfRevision(ctx context.Context, cfg *config.Config, expectedRevision string) (string, error) {
	if cfg == nil {
		return "", errors.New("save config: config is nil")
	}
	if err := cfg.Validate(); err != nil {
		return "", fmt.Errorf("save config: validate: %w", err)
	}
	fc := cfg.ToFileConfig()

	var revision string
	if err := s.db.WithTx(ctx, func(tx db.Tx) error {
		settingsTable, err := tx.Table("settings")
		if err != nil {
			return err
		}
		next, err := bumpRevisionTx(ctx, tx, settingsTable, expectedRevision)
		if err != nil {
			return err
		}
		if err := s.applyGraphCommitHook(ctx, tx, fc, next); err != nil {
			return err
		}
		if err := replaceConfigTx(ctx, tx, fc, next); err != nil {
			return err
		}
		revision = next
		return nil
	}); err != nil {
		return "", fmt.Errorf("save config: %w", err)
	}
	s.publishMirror(fc, revision)
	return revision, nil
}

// SaveConfigAtRevision atomically replaces the persisted graph configuration
// with a caller-chosen revision, provided the persisted revision still equals
// expectedRevision. ACP enrollment needs the exact next revision before it
// stages a credential so the runner can bind the same revision after commit.
func (s *SQLiteConfigStore) SaveConfigAtRevision(ctx context.Context, cfg *config.Config, expectedRevision, nextRevision string) (string, error) {
	if cfg == nil {
		return "", errors.New("save config: config is nil")
	}
	if nextRevision == "" {
		return "", errors.New("save config: next revision is required")
	}
	if err := cfg.Validate(); err != nil {
		return "", fmt.Errorf("save config: validate: %w", err)
	}
	fc := cfg.ToFileConfig()

	if err := s.db.WithTx(ctx, func(tx db.Tx) error {
		settingsTable, err := tx.Table("settings")
		if err != nil {
			return err
		}
		// An empty expected revision is never a valid precondition: an
		// unseeded graph must be initialized through the normal save path.
		if expectedRevision == "" {
			return ErrRevisionConflict
		}
		// One conditional UPDATE both takes SQLite's write lock and verifies
		// the expected revision atomically, mirroring bumpRevisionTx. A deferred
		// read-then-write would surface SQLITE_BUSY under concurrent editors
		// and could pair a stale snapshot with a fresh revision.
		pin := "UPDATE " + settingsTable + " SET value = ? WHERE key = ? AND value = ?"
		result, err := tx.ExecContext(ctx, pin, nextRevision, graphRevisionSettingKey, expectedRevision)
		if err != nil {
			return fmt.Errorf("pin graph revision: %w", err)
		}
		pinned, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("pin graph revision: %w", err)
		}
		if pinned != 1 {
			return ErrRevisionConflict
		}
		if err := s.applyGraphCommitHook(ctx, tx, fc, nextRevision); err != nil {
			return err
		}
		return replaceConfigTx(ctx, tx, fc, nextRevision)
	}); err != nil {
		return "", fmt.Errorf("save config: %w", err)
	}
	s.publishMirror(fc, nextRevision)
	return nextRevision, nil
}

// currentRevisionTx reads the persisted graph revision inside a transaction.
// A missing row reports the empty revision.
func currentRevisionTx(ctx context.Context, tx db.Tx, settingsTable string) (string, error) {
	var current string
	err := tx.QueryRowContext(ctx,
		"SELECT value FROM "+settingsTable+" WHERE key = ?", graphRevisionSettingKey).Scan(&current)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("read current revision: %w", err)
	}
	return current, nil
}

// bumpRevisionTx advances the graph revision and returns the new value.
//
// The advance is one conditional UPDATE: it both takes the write lock and
// verifies the expected revision atomically, which is what makes concurrent
// editors safe. When expected is empty there is no caller precondition and any
// existing revision is bumped; a missing revision row is initialized instead.
func bumpRevisionTx(ctx context.Context, tx db.Tx, settingsTable, expected string) (string, error) {
	now := time.Now().UTC().UnixNano()
	advance := "UPDATE " + settingsTable +
		" SET value = MAX(CAST(value AS INTEGER) + 1, ?) WHERE key = ?"
	args := []any{now, graphRevisionSettingKey}
	if expected != "" {
		advance += " AND value = ?"
		args = append(args, expected)
	}

	result, err := tx.ExecContext(ctx, advance, args...)
	if err != nil {
		return "", fmt.Errorf("advance revision: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return "", fmt.Errorf("advance revision rows: %w", err)
	}
	if affected == 0 {
		current, err := currentRevisionTx(ctx, tx, settingsTable)
		if err != nil {
			return "", err
		}
		if current == "" && expected == "" {
			initial := strconv.FormatInt(now, 10)
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO "+settingsTable+" (key, value) VALUES (?, ?)", graphRevisionSettingKey, initial); err != nil {
				return "", fmt.Errorf("initialize revision: %w", err)
			}
			return initial, nil
		}
		return "", fmt.Errorf("%w: expected %q, found %q", ErrRevisionConflict, expected, current)
	}

	next, err := currentRevisionTx(ctx, tx, settingsTable)
	if err != nil {
		return "", err
	}
	return next, nil
}

func (s *SQLiteConfigStore) CurrentRevision() (string, error) {
	settingsTable := s.table("settings")
	var revision string
	if err := s.db.QueryRowContext(context.Background(),
		"SELECT value FROM "+settingsTable+" WHERE key = ?", graphRevisionSettingKey).Scan(&revision); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", errors.New("current revision: graph revision is not initialized")
		}
		return "", fmt.Errorf("current revision: %w", err)
	}
	if revision == "" {
		return "", errors.New("current revision: graph revision is empty")
	}
	return revision, nil
}

func replaceConfigTx(ctx context.Context, tx db.Tx, fc config.FileConfig, revision string) error {
	ts := nowStr()
	tables := make(map[string]string, 6)
	for _, name := range []string{"providers", "offers", "models", "routes", "route_members", "settings"} {
		table, err := tx.Table(name)
		if err != nil {
			return err
		}
		tables[name] = table
	}
	providersTable := tables["providers"]
	offersTable := tables["offers"]
	modelsTable := tables["models"]
	routesTable := tables["routes"]
	membersTable := tables["route_members"]
	settingsTable := tables["settings"]

	// Route membership must be cleared before the routes and offers it
	// references, and both before the providers that own the offers.
	for _, tbl := range []string{membersTable, routesTable, offersTable, providersTable, modelsTable, settingsTable} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+tbl); err != nil {
			return fmt.Errorf("clear %s: %w", tbl, err)
		}
	}

	settings := buildSettings(fc)
	settings[graphRevisionSettingKey] = revision
	for key, value := range settings {
		if _, err := tx.ExecContext(ctx,
			"INSERT OR REPLACE INTO "+settingsTable+" (key, value) VALUES (?, ?)", key, value); err != nil {
			return fmt.Errorf("insert setting %s: %w", key, err)
		}
	}

	for slug, m := range fc.Models {
		metaJSON, err := json.Marshal(m)
		if err != nil {
			return fmt.Errorf("marshal model %s: %w", slug, err)
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT OR REPLACE INTO "+modelsTable+" (slug, metadata, created_at, updated_at) VALUES (?, ?, ?, ?)",
			slug, string(metaJSON), ts, ts); err != nil {
			return fmt.Errorf("insert model %s: %w", slug, err)
		}
	}

	for key, p := range fc.Providers {
		wsJSON, err := json.Marshal(p.WebSearch)
		if err != nil {
			return fmt.Errorf("marshal provider %s web_search: %w", key, err)
		}
		extJSON, err := json.Marshal(p.Extensions)
		if err != nil {
			return fmt.Errorf("marshal provider %s extensions: %w", key, err)
		}
		acpJSON := ""
		if p.ACP != nil {
			b, err := json.Marshal(p.ACP)
			if err != nil {
				return fmt.Errorf("marshal provider %s acp: %w", key, err)
			}
			acpJSON = string(b)
		}

		if _, err := tx.ExecContext(ctx,
			"INSERT OR REPLACE INTO "+providersTable+
				" (key, base_url, api_key, version, protocol, enabled, user_agent, web_search, extensions, managed, allowed_offers, acp, created_at, updated_at)"+
				" VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
			key, p.BaseURL, p.APIKey, p.Version, p.Protocol, 1, p.UserAgent,
			string(wsJSON), string(extJSON), boolToInt(p.Managed != nil && *p.Managed), allowedOffersJSON(p.AllowedOffers), acpJSON, ts, ts); err != nil {
			return fmt.Errorf("insert provider %s: %w", key, err)
		}

		for _, offer := range p.Offers {
			var overridesJSON string
			if offer.Overrides != nil {
				b, err := json.Marshal(*offer.Overrides)
				if err != nil {
					return fmt.Errorf("marshal offer %s/%s overrides: %w", key, offer.Model, err)
				}
				overridesJSON = string(b)
			}
			if _, err := tx.ExecContext(ctx,
				"INSERT OR REPLACE INTO "+offersTable+
					" (provider_key, model_slug, upstream_name, priority, input_price, output_price, cache_write, cache_read, overrides, enabled)"+
					" VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
				key, offer.Model, offer.UpstreamName, offer.Priority,
				offer.Pricing.InputPrice, offer.Pricing.OutputPrice,
				offer.Pricing.CacheWritePrice, offer.Pricing.CacheReadPrice,
				overridesJSON, boolToInt(!routeDisabled(offer))); err != nil {
				return fmt.Errorf("insert offer %s/%s: %w", key, offer.Model, err)
			}
		}
	}

	for alias, r := range fc.Routes {
		extJSON, err := json.Marshal(r.Extensions)
		if err != nil {
			return fmt.Errorf("marshal route %s extensions: %w", alias, err)
		}
		wsJSON, err := json.Marshal(r.WebSearch)
		if err != nil {
			return fmt.Errorf("marshal route %s web_search: %w", alias, err)
		}
		kind := routeKindLegacy
		var modelSlug, providerKey any
		if r.Members != nil {
			kind = routeKindWrapper
			modelSlug, providerKey = nil, ""
		} else {
			modelSlug, providerKey = routeModelSlug(r), r.Provider
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT OR REPLACE INTO "+routesTable+
				" (alias, kind, model_slug, provider_key, display_name, context_window, max_output_tokens, extensions, web_search, created_at, updated_at)"+
				" VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
			alias, kind, modelSlug, providerKey, r.DisplayName, r.ContextWindow, 0,
			string(extJSON), string(wsJSON), ts, ts); err != nil {
			return fmt.Errorf("insert route %s: %w", alias, err)
		}

		for ordinal, member := range r.Members {
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO "+membersTable+" (route_alias, ordinal, provider_key, model_slug) VALUES (?, ?, ?, ?)",
				alias, ordinal, member.Provider, member.Model); err != nil {
				return fmt.Errorf("insert route member %s[%d]: %w", alias, ordinal, err)
			}
		}
	}

	return nil
}

const (
	routeKindLegacy  = "legacy"
	routeKindWrapper = "wrapper"
)

// routeModelSlug returns the legacy route target stored in the model_slug
// column. It is the same value the pre-ordered-routing schema stored, so an
// upgraded database round-trips legacy routes unchanged.
func routeModelSlug(r config.RouteFileConfig) any {
	if r.Model == "" {
		return nil
	}
	return r.Model
}

func routeDisabled(offer config.OfferFileConfig) bool {
	return offer.Enabled != nil && !*offer.Enabled
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func allowedOffersJSON(models []string) any {
	if models == nil {
		return nil
	}
	raw, err := json.Marshal(models)
	if err != nil {
		return nil
	}
	return string(raw)
}

// --- Mirror publication ---

// SetMirrorPath enables mirroring the committed graph to a YAML file. The
// mirror is a best-effort copy of the authoritative database: publication
// happens after the durable commit, uses an ordered temp-write + rename, and a
// failure is recorded (and retried on the next save) without failing the save.
func (s *SQLiteConfigStore) SetMirrorPath(path string) {
	s.mirrorMu.Lock()
	s.mirrorPath = path
	s.mirrorMu.Unlock()
}

// LastMirrorError reports the outcome of the most recent mirror publication.
// A nil error means the mirror matches the last committed revision.
func (s *SQLiteConfigStore) LastMirrorError() error {
	s.mirrorMu.Lock()
	defer s.mirrorMu.Unlock()
	return s.mirrorErr
}

// publishMirror writes the given file config to the configured mirror path.
// Callers invoke it only after the transaction committed.
func (s *SQLiteConfigStore) publishMirror(fc config.FileConfig, revision string) {
	s.mirrorMu.Lock()
	defer s.mirrorMu.Unlock()
	path := s.mirrorPath
	if path == "" {
		return
	}

	var err error
	for attempt := 0; attempt < mirrorPublishAttempts; attempt++ {
		// Take the SQLite writer lock during rename. Other store instances
		// sharing this database cannot publish an older file after a newer commit.
		err = s.db.WithTx(context.Background(), func(tx db.Tx) error {
			result, err := tx.ExecContext(context.Background(), "UPDATE "+s.table("settings")+" SET value=value WHERE key=? AND value=?", graphRevisionSettingKey, revision)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil || n == 0 {
				return err
			}
			return writeMirror(path, fc)
		})
		if err == nil {
			break
		}
	}

	s.mirrorErr = err
	if err != nil {
		if s.logger != nil {
			s.logger.Error("config graph mirror write failed; database remains authoritative",
				"revision", revision, "path", path, "error", err)
		}
		return
	}
	if s.logger != nil {
		s.logger.Debug("config graph mirror published", "revision", revision, "path", path)
	}
}

const mirrorPublishAttempts = 3

// writeMirror writes the YAML render to a sibling temp file and renames it into
// place, so a reader never observes a partially written mirror.
func writeMirror(path string, fc config.FileConfig) error {
	raw, err := fc.MarshalYAML()
	if err != nil {
		return fmt.Errorf("marshal mirror: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".config-mirror-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	mode := os.FileMode(0600)
	if info, err := os.Stat(path); err == nil {
		mode &= info.Mode().Perm()
	}
	if err = tmp.Chmod(mode); err == nil {
		_, err = tmp.Write(raw)
	}
	if err == nil {
		err = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return nil
}

// toModelDefFileConfig converts a ModelDef to ModelDefFileConfig for storage.
func toModelDefFileConfig(def config.ModelDef) config.ModelDefFileConfig {
	var reasoningPresets []config.ReasoningLevelPresetFileConfig
	for _, p := range def.SupportedReasoningLevels {
		reasoningPresets = append(reasoningPresets, config.ReasoningLevelPresetFileConfig{
			Effort:      p.Effort,
			Description: p.Description,
		})
	}
	m := config.ModelDefFileConfig{
		ContextWindow:            def.ContextWindow,
		MaxOutputTokens:          def.MaxOutputTokens,
		DisplayName:              def.DisplayName,
		Description:              def.Description,
		BaseInstructions:         def.BaseInstructions,
		DefaultReasoningLevel:    def.DefaultReasoningLevel,
		SupportedReasoningLevels: reasoningPresets,
		DefaultReasoningSummary:  def.DefaultReasoningSummary,
		InputModalities:          def.InputModalities,
	}
	m.SupportsReasoning = boolPtr(def.SupportsReasoning)
	if def.SupportsReasoningSummaries {
		m.SupportsReasoningSummaries = boolPtr(true)
	}
	if def.SupportsImageDetailOriginal {
		m.SupportsImageDetailOriginal = boolPtr(true)
	}
	if len(def.Extensions) > 0 {
		m.Extensions = make(map[string]config.ExtensionFileConfig, len(def.Extensions))
		for name, s := range def.Extensions {
			m.Extensions[name] = config.ExtensionFileConfig{
				Enabled: s.Enabled,
				Config:  cloneMap(s.RawConfig),
			}
		}
	}
	if def.WebSearch.Support != "" || def.WebSearch.MaxUses > 0 || def.WebSearch.TavilyAPIKey != "" || def.WebSearch.FirecrawlAPIKey != "" || def.WebSearch.SearchMaxRounds > 0 {
		m.WebSearch = config.WebSearchFileConfig{
			Support:         string(def.WebSearch.Support),
			MaxUses:         def.WebSearch.MaxUses,
			TavilyAPIKey:    def.WebSearch.TavilyAPIKey,
			FirecrawlAPIKey: def.WebSearch.FirecrawlAPIKey,
			SearchMaxRounds: def.WebSearch.SearchMaxRounds,
		}
	}
	return m
}

func boolPtr(v bool) *bool {
	return &v
}

func cloneMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// buildSettings serializes a FileConfig into settings key-value pairs.
func buildSettings(fc config.FileConfig) map[string]string {
	jsonStr := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			return "{}"
		}
		return string(b)
	}
	settings := map[string]string{
		"mode":           fc.Mode,
		"addr":           fc.Server.Addr,
		"auth_token":     fc.Server.AuthToken,
		"max_sessions":   fmt.Sprintf("%d", fc.Server.MaxSessions),
		"session_ttl":    fc.Server.SessionTTL,
		"trace_requests": jsonStr(fc.Trace.Enabled),
		"log_level":      fc.Log.Level,
		"log_format":     fc.Log.Format,
		"defaults":       jsonStr(fc.Defaults),
		"web_search":     jsonStr(fc.WebSearch),
		"cache":          jsonStr(fc.Cache),
		"persistence":    jsonStr(fc.Persistence),
		"proxy":          jsonStr(fc.Proxy),
	}
	if fc.Extensions != nil {
		settings["extensions"] = jsonStr(fc.Extensions)
	}
	return settings
}

// --- Key rotation persistence ---

// LoadProviderKeyIndexes reads the persisted active key index per provider.
func (s *SQLiteConfigStore) LoadProviderKeyIndexes(ctx context.Context) (map[string]int, error) {
	table := s.table("key_rotation")
	rows, err := s.db.QueryContext(ctx, "SELECT provider_key, active_index FROM "+table)
	if err != nil {
		return nil, fmt.Errorf("query key_rotation: %w", err)
	}
	defer rows.Close()
	out := make(map[string]int)
	for rows.Next() {
		var key string
		var idx int
		if err := rows.Scan(&key, &idx); err != nil {
			return nil, fmt.Errorf("scan key_rotation: %w", err)
		}
		out[key] = idx
	}
	return out, rows.Err()
}

// SetProviderKeyIndex upserts the active key index for a provider key.
func (s *SQLiteConfigStore) SetProviderKeyIndex(ctx context.Context, providerKey string, idx int) error {
	table := s.table("key_rotation")
	if _, err := s.db.ExecContext(ctx,
		"INSERT OR REPLACE INTO "+table+" (provider_key, active_index, updated_at) VALUES (?, ?, ?)",
		providerKey, idx, nowStr()); err != nil {
		return fmt.Errorf("upsert key_rotation %s: %w", providerKey, err)
	}
	return nil
}

// --- LoadAll ---

// LoadAll reads the complete configuration from the main tables.
func (s *SQLiteConfigStore) LoadAll() (*config.Config, error) {
	fc, err := s.loadFileConfig()
	if err != nil {
		return nil, fmt.Errorf("load file config: %w", err)
	}
	if fc.Mode == "" {
		return nil, fmt.Errorf("%w: mode is empty", ErrConfigNotSeeded)
	}
	cfg, err := config.FromFileConfigWithOptions(fc, config.LoadOptions{ExtensionSpecs: s.extensionSpecs, Persisted: true})
	if err != nil {
		return nil, fmt.Errorf("convert file config: %w", err)
	}
	return &cfg, nil
}

func (s *SQLiteConfigStore) loadFileConfig() (config.FileConfig, error) {
	var fc config.FileConfig
	err := s.db.WithTx(context.Background(), func(tx db.Tx) error {
		var err error
		fc, err = s.readFileConfig(tx)
		return err
	})
	return fc, err
}

func (s *SQLiteConfigStore) readFileConfig(tx db.Tx) (config.FileConfig, error) {
	fc := config.FileConfig{}

	// Read settings.
	settingsTable := s.table("settings")
	srows, err := tx.QueryContext(context.Background(), "SELECT key, value FROM "+settingsTable)
	if err != nil {
		return fc, fmt.Errorf("query settings: %w", err)
	}
	defer srows.Close()
	for srows.Next() {
		var key, value string
		if err := srows.Scan(&key, &value); err != nil {
			return fc, fmt.Errorf("scan setting: %w", err)
		}
		applySetting(&fc, key, value)
	}
	if err := srows.Err(); err != nil {
		return fc, fmt.Errorf("settings rows: %w", err)
	}

	// Read models.
	modelsTable := s.table("models")
	mrows, err := tx.QueryContext(context.Background(), "SELECT slug, metadata FROM "+modelsTable)
	if err != nil {
		return fc, fmt.Errorf("query models: %w", err)
	}
	defer mrows.Close()
	models := make(map[string]config.ModelDefFileConfig)
	for mrows.Next() {
		var slug, metadata string
		if err := mrows.Scan(&slug, &metadata); err != nil {
			return fc, fmt.Errorf("scan model: %w", err)
		}
		var m config.ModelDefFileConfig
		if err := json.Unmarshal([]byte(metadata), &m); err != nil {
			return fc, fmt.Errorf("unmarshal model %s: %w", slug, err)
		}
		models[slug] = m
	}
	if err := mrows.Err(); err != nil {
		return fc, fmt.Errorf("models rows: %w", err)
	}
	if len(models) > 0 {
		fc.Models = models
	}

	// Read providers.
	fc.Providers = make(map[string]config.ProviderDefFileConfig)
	providersTable := s.table("providers")
	prows, err := tx.QueryContext(context.Background(),
		"SELECT key, base_url, api_key, version, protocol, enabled, user_agent, web_search, extensions, managed, allowed_offers, acp FROM "+providersTable)
	if err != nil {
		return fc, fmt.Errorf("query providers: %w", err)
	}
	defer prows.Close()
	for prows.Next() {
		var key, baseURL, apiKey, version, protocol, userAgent string
		var enabled, managed int
		var webSearchStr, extensionsStr, allowedOffersStr, acpStr sql.NullString
		if err := prows.Scan(&key, &baseURL, &apiKey, &version, &protocol, &enabled, &userAgent, &webSearchStr, &extensionsStr, &managed, &allowedOffersStr, &acpStr); err != nil {
			return fc, fmt.Errorf("scan provider: %w", err)
		}
		p := config.ProviderDefFileConfig{
			BaseURL:   baseURL,
			APIKey:    apiKey,
			Version:   version,
			Protocol:  protocol,
			UserAgent: userAgent,
		}
		if webSearchStr.Valid && webSearchStr.String != "" && webSearchStr.String != "null" {
			json.Unmarshal([]byte(webSearchStr.String), &p.WebSearch)
		}
		if extensionsStr.Valid && extensionsStr.String != "" && extensionsStr.String != "null" {
			json.Unmarshal([]byte(extensionsStr.String), &p.Extensions)
		}
		if managed != 0 || (allowedOffersStr.Valid && allowedOffersStr.String != "") {
			managedFlag := managed != 0
			p.Managed = &managedFlag
			if allowedOffersStr.Valid && allowedOffersStr.String != "" && allowedOffersStr.String != "null" {
				if err := json.Unmarshal([]byte(allowedOffersStr.String), &p.AllowedOffers); err != nil {
					return fc, fmt.Errorf("unmarshal provider %s allowed_offers: %w", key, err)
				}
			}
		}
		if acpStr.Valid && acpStr.String != "" && acpStr.String != "null" {
			var acp config.ACPProviderFileConfig
			if err := json.Unmarshal([]byte(acpStr.String), &acp); err != nil {
				return fc, fmt.Errorf("unmarshal provider %s acp: %w", key, err)
			}
			p.ACP = &acp
		}
		fc.Providers[key] = p
	}
	if err := prows.Err(); err != nil {
		return fc, fmt.Errorf("providers rows: %w", err)
	}

	// Read offers and merge into providers.
	offersTable := s.table("offers")
	orows, err := tx.QueryContext(context.Background(),
		"SELECT provider_key, model_slug, upstream_name, priority, input_price, output_price, cache_write, cache_read, overrides, enabled FROM "+offersTable)
	if err != nil {
		return fc, fmt.Errorf("query offers: %w", err)
	}
	defer orows.Close()
	for orows.Next() {
		var providerKey, modelSlug, upstreamName string
		var priority, enabled int
		var inputPrice, outputPrice, cacheWrite, cacheRead float64
		var overridesStr sql.NullString
		if err := orows.Scan(&providerKey, &modelSlug, &upstreamName, &priority, &inputPrice, &outputPrice, &cacheWrite, &cacheRead, &overridesStr, &enabled); err != nil {
			return fc, fmt.Errorf("scan offer: %w", err)
		}
		offer := config.OfferFileConfig{
			Model:        modelSlug,
			UpstreamName: upstreamName,
			Priority:     priority,
			Pricing: config.ModelPricingFileConfig{
				InputPrice:      inputPrice,
				OutputPrice:     outputPrice,
				CacheWritePrice: cacheWrite,
				CacheReadPrice:  cacheRead,
			},
		}
		if enabled == 0 {
			// Only a disabled offer carries the explicit flag, so an enabled
			// offer still round-trips with no `enabled:` line at all.
			enabledFlag := false
			offer.Enabled = &enabledFlag
		}
		if overridesStr.Valid && overridesStr.String != "" && overridesStr.String != "null" {
			var m config.ModelDefFileConfig
			if err := json.Unmarshal([]byte(overridesStr.String), &m); err == nil {
				offer.Overrides = &m
			}
		}
		if p, ok := fc.Providers[providerKey]; ok {
			p.Offers = append(p.Offers, offer)
			fc.Providers[providerKey] = p
		} else {
			fc.Providers[providerKey] = config.ProviderDefFileConfig{
				Offers: []config.OfferFileConfig{offer},
			}
		}
	}
	if err := orows.Err(); err != nil {
		return fc, fmt.Errorf("offers rows: %w", err)
	}

	// Read routes.
	routesTable := s.table("routes")
	rrows, err := tx.QueryContext(context.Background(),
		"SELECT alias, kind, model_slug, provider_key, display_name, context_window, max_output_tokens, extensions, web_search FROM "+routesTable)
	if err != nil {
		return fc, fmt.Errorf("query routes: %w", err)
	}
	defer rrows.Close()
	routeMap := make(map[string]config.RouteFileConfig)
	wrappers := make(map[string]bool)
	for rrows.Next() {
		var alias, kind, providerKey, displayName string
		var modelSlug sql.NullString
		var contextWindow, maxOutputTokens int
		var extensionsStr, webSearchStr sql.NullString
		if err := rrows.Scan(&alias, &kind, &modelSlug, &providerKey, &displayName, &contextWindow, &maxOutputTokens, &extensionsStr, &webSearchStr); err != nil {
			return fc, fmt.Errorf("scan route: %w", err)
		}
		r := config.RouteFileConfig{
			Model:         modelSlug.String,
			Provider:      providerKey,
			DisplayName:   displayName,
			ContextWindow: contextWindow,
		}
		if kind == routeKindWrapper {
			r.Model = ""
			r.Provider = ""
			// A wrapper stays a wrapper even when its membership rows are
			// gone: an empty (non-nil) list fails validation with a clear
			// message instead of silently degrading to a legacy route.
			r.Members = []config.RouteMemberFileConfig{}
			wrappers[alias] = true
		}
		if webSearchStr.Valid && webSearchStr.String != "" && webSearchStr.String != "null" {
			json.Unmarshal([]byte(webSearchStr.String), &r.WebSearch)
		}
		if extensionsStr.Valid && extensionsStr.String != "" && extensionsStr.String != "null" {
			json.Unmarshal([]byte(extensionsStr.String), &r.Extensions)
		}
		routeMap[alias] = r
	}
	if err := rrows.Err(); err != nil {
		return fc, fmt.Errorf("routes rows: %w", err)
	}

	if len(wrappers) > 0 {
		membersTable := s.table("route_members")
		mrows, err := tx.QueryContext(context.Background(),
			"SELECT route_alias, provider_key, model_slug FROM "+membersTable+" ORDER BY route_alias ASC, ordinal ASC")
		if err != nil {
			return fc, fmt.Errorf("query route members: %w", err)
		}
		defer mrows.Close()
		members := make(map[string][]config.RouteMemberFileConfig, len(wrappers))
		for mrows.Next() {
			var alias, providerKey, memberModel string
			if err := mrows.Scan(&alias, &providerKey, &memberModel); err != nil {
				return fc, fmt.Errorf("scan route member: %w", err)
			}
			if !wrappers[alias] {
				continue
			}
			members[alias] = append(members[alias], config.RouteMemberFileConfig{Provider: providerKey, Model: memberModel})
		}
		if err := mrows.Err(); err != nil {
			return fc, fmt.Errorf("route member rows: %w", err)
		}
		for alias, list := range members {
			r := routeMap[alias]
			r.Members = list
			routeMap[alias] = r
		}
	}
	if len(routeMap) > 0 {
		fc.Routes = routeMap
	}
	return fc, nil
}

func applySetting(fc *config.FileConfig, key, value string) {
	switch key {
	case "mode":
		fc.Mode = value
	case "addr":
		fc.Server.Addr = value
	case "auth_token":
		fc.Server.AuthToken = value
	case "max_sessions":
		if v, err := strconv.Atoi(value); err == nil {
			fc.Server.MaxSessions = v
		}
	case "session_ttl":
		fc.Server.SessionTTL = value
	case "trace_requests":
		var enabled bool
		if err := json.Unmarshal([]byte(value), &enabled); err == nil {
			fc.Trace.Enabled = enabled
		}
	case "log_level":
		fc.Log.Level = value
	case "log_format":
		fc.Log.Format = value
	case "defaults":
		var d config.DefaultsFileConfig
		if err := json.Unmarshal([]byte(value), &d); err == nil {
			fc.Defaults = d
		}
	case "web_search":
		var ws config.WebSearchFileConfig
		if err := json.Unmarshal([]byte(value), &ws); err == nil {
			fc.WebSearch = ws
		}
	case "cache":
		var c config.CacheFileConfig
		if err := json.Unmarshal([]byte(value), &c); err == nil {
			fc.Cache = c
		}
	case "persistence":
		var p config.PersistenceFileConfig
		if err := json.Unmarshal([]byte(value), &p); err == nil {
			fc.Persistence = p
		}
	case "proxy":
		var p config.ProxyFileConfig
		if err := json.Unmarshal([]byte(value), &p); err == nil {
			fc.Proxy = p
		}
	case "extensions":
		var e map[string]config.ExtensionFileConfig
		if err := json.Unmarshal([]byte(value), &e); err == nil {
			fc.Extensions = e
		}
	}
}

// --- StageChange ---

func (s *SQLiteConfigStore) StageChange(ch ChangeRow) (int64, error) {
	ids, err := s.StageChanges(context.Background(), []ChangeRow{ch})
	if err != nil {
		return 0, err
	}
	return ids[0], nil
}

// StageChanges makes an entire import visible together, pinned to one revision.
func (s *SQLiteConfigStore) StageChanges(ctx context.Context, changes []ChangeRow) ([]int64, error) {
	ids := make([]int64, 0, len(changes))
	err := s.db.WithTx(ctx, func(tx db.Tx) error {
		for _, ch := range changes {
			changesTable := s.table("changes")
			ts := nowStr()
			result, err := tx.ExecContext(ctx,
				"INSERT INTO "+changesTable+" (batch_id, action, resource, target_key, before, after, applied, error, revision, created_at)"+
					" SELECT ?, ?, ?, ?, ?, ?, 0, '', rev, ? FROM (SELECT COALESCE((SELECT value FROM "+s.table("settings")+" WHERE key = ?),0) AS rev) WHERE ? = '' OR CAST(rev AS TEXT) = ?",
				ch.BatchID, ch.Action, ch.Resource, ch.TargetKey, ch.Before, ch.After, ts, graphRevisionSettingKey, ch.ExpectedRevision, ch.ExpectedRevision)
			if err != nil {
				return fmt.Errorf("stage change: %w", err)
			}
			affected, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if affected == 0 {
				return ErrRevisionConflict
			}
			id, err := result.LastInsertId()
			if err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return nil
	})
	return ids, err
}

// --- ListPendingChanges ---

func (s *SQLiteConfigStore) ListPendingChanges() ([]ChangeRow, error) {
	changesTable := s.table("changes")
	rows, err := s.db.QueryContext(context.Background(),
		"SELECT id, batch_id, action, resource, target_key, COALESCE(before,''), COALESCE(after,''), applied, COALESCE(error,''), revision, COALESCE(created_at,''), COALESCE(applied_at,'')"+
			" FROM "+changesTable+" WHERE applied = 0 ORDER BY id ASC")
	if err != nil {
		return nil, fmt.Errorf("list pending changes: %w", err)
	}
	defer rows.Close()
	var changes []ChangeRow
	for rows.Next() {
		var ch ChangeRow
		if err := rows.Scan(&ch.ID, &ch.BatchID, &ch.Action, &ch.Resource, &ch.TargetKey,
			&ch.Before, &ch.After, &ch.Applied, &ch.Error, &ch.Revision, &ch.CreatedAt, &ch.AppliedAt); err != nil {
			return nil, fmt.Errorf("scan change: %w", err)
		}
		changes = append(changes, ch)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return changes, nil
}

// --- ApplyPendingChanges ---

// ApplyPendingChanges validates the complete candidate before committing it.
func (s *SQLiteConfigStore) ApplyPendingChanges(ctx context.Context, validate ReloadFunc) error {
	return s.ApplyPreparedChanges(ctx, validate, nil)
}

// ApplyPreparedChanges prepares a runtime candidate before the durable CAS,
// then publishes only after the staged batch and graph have committed together.
func (s *SQLiteConfigStore) ApplyPreparedChanges(ctx context.Context, prepare ReloadFunc, publish func()) error {
	return s.ApplyGuardedChanges(ctx, nil, prepare, publish)
}

// GraphCandidateGuard authorizes the materialized graph transition before
// the staged changes are committed at the revision used for the preview.
type GraphCandidateGuard func(before, after *config.Config) error

// StagedChangesGuard checks the exact pending rows and the candidate produced
// by applying them. The same rows and candidate are used in the commit.
type StagedChangesGuard func(before, after *config.Config, pending []ChangeRow) error

func (s *SQLiteConfigStore) ApplyGuardedChanges(ctx context.Context, guard StagedChangesGuard, prepare ReloadFunc, publish func()) error {
	s.applyMu.Lock()
	defer s.applyMu.Unlock()
	pending, err := s.ListPendingChanges()
	if err != nil {
		return fmt.Errorf("list pending changes: %w", err)
	}
	if len(pending) == 0 {
		return nil
	}

	expected, err := s.CurrentRevision()
	if err != nil {
		return err
	}
	for _, ch := range pending {
		if ch.Revision != 0 && strconv.FormatInt(ch.Revision, 10) != expected {
			return ErrRevisionConflict
		}
	}
	// Materialize the exact legacy SQL edits in an isolated transaction. Roll it
	// back before preparing the runtime so other writers can advance concurrently.
	var before, fc config.FileConfig
	previewComplete := errors.New("staged configuration materialized")
	err = s.db.WithTx(ctx, func(tx db.Tx) error {
		var err error
		before, err = s.readFileConfig(tx)
		if err != nil {
			return err
		}
		for _, ch := range pending {
			if err := s.applyChangeTx(ctx, tx, ch); err != nil {
				return fmt.Errorf("change #%d (%s/%s): %w", ch.ID, ch.Resource, ch.TargetKey, err)
			}
		}
		fc, err = s.readFileConfig(tx)
		if err != nil {
			return err
		}
		return previewComplete
	})
	if !errors.Is(err, previewComplete) {
		return err
	}
	old, err := config.FromFileConfigWithOptions(before, config.LoadOptions{ExtensionSpecs: s.extensionSpecs, Persisted: true})
	if err != nil {
		return err
	}
	cfg, err := config.FromFileConfigWithOptions(fc, config.LoadOptions{ExtensionSpecs: s.extensionSpecs, Previous: &old})
	if err != nil {
		return err
	}
	if guard != nil {
		if err := guard(&old, &cfg, pending); err != nil {
			return err
		}
	}

	if prepare != nil {
		if err := prepare(&cfg); err != nil {
			return err
		}
	}
	var revision string
	err = s.db.WithTx(ctx, func(tx db.Tx) error {
		var err error
		revision, err = bumpRevisionTx(ctx, tx, s.table("settings"), expected)
		if err != nil {
			return err
		}
		if err := s.applyGraphCommitHook(ctx, tx, fc, revision); err != nil {
			return err
		}
		for _, ch := range pending {
			result, err := tx.ExecContext(ctx, "UPDATE "+s.table("changes")+" SET applied=1, applied_at=? WHERE id=? AND applied=0", nowStr(), ch.ID)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return ErrRevisionConflict
			}
		}
		return replaceConfigTx(ctx, tx, fc, revision)
	})
	if err != nil {
		return fmt.Errorf("apply transaction: %w", err)
	}
	s.publishMirror(fc, revision)
	if publish != nil {
		publish()
	}
	return nil
}

// applyChangeTx applies one change row to the main tables within a transaction.
func (s *SQLiteConfigStore) applyChangeTx(ctx context.Context, tx db.Tx, ch ChangeRow) error {
	switch ch.Action {
	case "create", "update":
		var fields map[string]any
		if ch.After != "" {
			if err := json.Unmarshal([]byte(ch.After), &fields); err != nil {
				return fmt.Errorf("unmarshal after: %w", err)
			}
		}
		return s.upsertResourceTx(ctx, tx, ch.Resource, ch.TargetKey, fields)
	case "delete":
		return s.deleteResourceTx(ctx, tx, ch.Resource, ch.TargetKey)
	default:
		return fmt.Errorf("unknown action %q", ch.Action)
	}
}

// upsertResourceTx inserts or updates a resource row.
func (s *SQLiteConfigStore) upsertResourceTx(ctx context.Context, tx db.Tx, resource, key string, fields map[string]any) error {
	ts := nowStr()

	switch resource {
	case "provider":
		table, err := tx.Table("providers")
		if err != nil {
			return err
		}
		var count int
		tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE key = ?", key).Scan(&count)
		if count > 0 {
			setClauses := []string{}
			args := []any{}
			addField(&setClauses, &args, "base_url", fields)
			addField(&setClauses, &args, "api_key", fields)
			addField(&setClauses, &args, "version", fields)
			addField(&setClauses, &args, "protocol", fields)
			addField(&setClauses, &args, "user_agent", fields)
			if v, ok := fields["enabled"]; ok {
				setClauses = append(setClauses, "enabled = ?")
				args = append(args, v)
			}
			if v, ok := fields["web_search"]; ok {
				setClauses = append(setClauses, "web_search = ?")
				args = append(args, v)
			}
			if v, ok := fields["extensions"]; ok {
				setClauses = append(setClauses, "extensions = ?")
				args = append(args, v)
			}
			if v, ok := fields["managed"]; ok {
				setClauses = append(setClauses, "managed = ?")
				args = append(args, boolToInt(anyBool(v)))
			}
			if v, ok := fields["allowed_offers"]; ok {
				setClauses = append(setClauses, "allowed_offers = ?")
				args = append(args, anyJSONString(v))
			}
			if v, ok := fields["acp"]; ok {
				setClauses = append(setClauses, "acp = ?")
				args = append(args, anyJSONString(v))
			}
			setClauses = append(setClauses, "updated_at = ?")
			args = append(args, ts)
			args = append(args, key)
			query := "UPDATE " + table + " SET " + strings.Join(setClauses, ", ") + " WHERE key = ?"
			if _, err := tx.ExecContext(ctx, query, args...); err != nil {
				return fmt.Errorf("update provider %s: %w", key, err)
			}
		} else {
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO "+table+" (key, base_url, api_key, version, protocol, enabled, user_agent, web_search, extensions, managed, allowed_offers, acp, created_at, updated_at)"+
					" VALUES (?, ?, ?, ?, ?, 1, ?, ?, ?, ?, ?, ?, ?, ?)",
				key, stringField(fields, "base_url"), stringField(fields, "api_key"),
				stringField(fields, "version"), stringField(fields, "protocol"),
				stringField(fields, "user_agent"), stringField(fields, "web_search"),
				stringField(fields, "extensions"), boolToInt(anyBool(fields["managed"])),
				anyJSONString(fields["allowed_offers"]), anyJSONString(fields["acp"]), ts, ts); err != nil {
				return fmt.Errorf("insert provider %s: %w", key, err)
			}
		}

	case "model":
		table, err := tx.Table("models")
		if err != nil {
			return err
		}
		metadata := stringField(fields, "metadata")
		if metadata == "" {
			b, _ := json.Marshal(fields)
			metadata = string(b)
		}
		var count int
		tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE slug = ?", key).Scan(&count)
		if count > 0 {
			if _, err := tx.ExecContext(ctx,
				"UPDATE "+table+" SET metadata = ?, updated_at = ? WHERE slug = ?",
				metadata, ts, key); err != nil {
				return fmt.Errorf("update model %s: %w", key, err)
			}
		} else {
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO "+table+" (slug, metadata, created_at, updated_at) VALUES (?, ?, ?, ?)",
				key, metadata, ts, ts); err != nil {
				return fmt.Errorf("insert model %s: %w", key, err)
			}
		}

	case "offer":
		table, err := tx.Table("offers")
		if err != nil {
			return err
		}
		providerKey := stringField(fields, "provider_key")
		modelSlug := stringField(fields, "model_slug")
		var overridesStr string
		if v, ok := fields["overrides"]; ok {
			b, _ := json.Marshal(v)
			overridesStr = string(b)
		}
		var count int
		if err := tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM "+table+" WHERE provider_key = ? AND model_slug = ?", providerKey, modelSlug).Scan(&count); err != nil {
			return fmt.Errorf("look up offer: %w", err)
		}
		if count > 0 {
			// Only the fields present in the change are written: an offer
			// update must not silently re-enable a disabled offer or reset
			// its pricing.
			setClauses := []string{}
			args := []any{}
			addField(&setClauses, &args, "upstream_name", fields)
			addField(&setClauses, &args, "priority", fields)
			addField(&setClauses, &args, "input_price", fields)
			addField(&setClauses, &args, "output_price", fields)
			addField(&setClauses, &args, "cache_write", fields)
			addField(&setClauses, &args, "cache_read", fields)
			if _, ok := fields["overrides"]; ok {
				setClauses = append(setClauses, "overrides = ?")
				args = append(args, overridesStr)
			}
			if v, ok := fields["enabled"]; ok {
				setClauses = append(setClauses, "enabled = ?")
				args = append(args, boolToInt(anyBool(v)))
			}
			if len(setClauses) == 0 {
				return nil
			}
			args = append(args, providerKey, modelSlug)
			if _, err := tx.ExecContext(ctx,
				"UPDATE "+table+" SET "+strings.Join(setClauses, ", ")+" WHERE provider_key = ? AND model_slug = ?",
				args...); err != nil {
				return fmt.Errorf("update offer %s/%s: %w", providerKey, modelSlug, err)
			}
			return nil
		}
		if _, err := tx.ExecContext(ctx,
			"INSERT OR REPLACE INTO "+table+" (provider_key, model_slug, upstream_name, priority, input_price, output_price, cache_write, cache_read, overrides, enabled)"+
				" VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
			providerKey, modelSlug, stringField(fields, "upstream_name"),
			intField(fields, "priority"), floatField(fields, "input_price"),
			floatField(fields, "output_price"), floatField(fields, "cache_write"),
			floatField(fields, "cache_read"), overridesStr, offerEnabledValue(fields)); err != nil {
			return fmt.Errorf("insert offer: %w", err)
		}

	case "route":
		table, err := tx.Table("routes")
		if err != nil {
			return err
		}
		var count int
		tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE alias = ?", key).Scan(&count)
		if count > 0 {
			setClauses := []string{}
			args := []any{}
			addField(&setClauses, &args, "model_slug", fields)
			addField(&setClauses, &args, "provider_key", fields)
			addField(&setClauses, &args, "display_name", fields)
			if v, ok := fields["context_window"]; ok {
				setClauses = append(setClauses, "context_window = ?")
				args = append(args, v)
			}
			if v, ok := fields["max_output_tokens"]; ok {
				setClauses = append(setClauses, "max_output_tokens = ?")
				args = append(args, v)
			}
			if v, ok := fields["extensions"]; ok {
				setClauses = append(setClauses, "extensions = ?")
				args = append(args, v)
			}
			if v, ok := fields["web_search"]; ok {
				setClauses = append(setClauses, "web_search = ?")
				args = append(args, v)
			}
			// The route kind always follows the membership payload, so a
			// wrapper cannot keep a stale kind after its members are cleared.
			if _, present := fields["members"]; present {
				setClauses = append(setClauses, "kind = ?")
				args = append(args, routeKindFromFields(fields))
			}
			setClauses = append(setClauses, "updated_at = ?")
			args = append(args, ts)
			args = append(args, key)
			query := "UPDATE " + table + " SET " + strings.Join(setClauses, ", ") + " WHERE alias = ?"
			if _, err := tx.ExecContext(ctx, query, args...); err != nil {
				return fmt.Errorf("update route %s: %w", key, err)
			}
		} else {
			if _, err := tx.ExecContext(ctx,
				"INSERT INTO "+table+" (alias, kind, model_slug, provider_key, display_name, context_window, max_output_tokens, extensions, web_search, created_at, updated_at)"+
					" VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
				key, routeKindFromFields(fields), nullableStringField(fields, "model_slug"), stringField(fields, "provider_key"),
				stringField(fields, "display_name"), intField(fields, "context_window"),
				intField(fields, "max_output_tokens"), stringField(fields, "extensions"),
				stringField(fields, "web_search"), ts, ts); err != nil {
				return fmt.Errorf("insert route %s: %w", key, err)
			}
		}
		if _, present := fields["members"]; present {
			return s.replaceRouteMembersTx(ctx, tx, key, fields)
		}

	case "setting":
		table, err := tx.Table("settings")
		if err != nil {
			return err
		}
		b, _ := json.Marshal(fields)
		value := string(b)
		if _, err := tx.ExecContext(ctx,
			"INSERT OR REPLACE INTO "+table+" (key, value) VALUES (?, ?)", key, value); err != nil {
			return fmt.Errorf("upsert setting %s: %w", key, err)
		}

	default:
		return fmt.Errorf("unknown resource %q", resource)
	}
	return nil
}

// deleteResourceTx deletes a resource row.
func (s *SQLiteConfigStore) deleteResourceTx(ctx context.Context, tx db.Tx, resource, key string) error {
	switch resource {
	case "provider":
		table, err := tx.Table("providers")
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE key = ?", key); err != nil {
			return err
		}
		// Cascade delete offers, repairing memberships that referenced them.
		offersTable, err := tx.Table("offers")
		if err != nil {
			return err
		}
		membersTable, err := tx.Table("route_members")
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+membersTable+" WHERE provider_key = ?", key); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+offersTable+" WHERE provider_key = ?", key); err != nil {
			return err
		}
	case "model":
		table, err := tx.Table("models")
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE slug = ?", key); err != nil {
			return err
		}
	case "offer":
		table, err := tx.Table("offers")
		if err != nil {
			return err
		}
		parts := strings.SplitN(key, "/", 2)
		if len(parts) != 2 {
			return fmt.Errorf("invalid offer target key %q: expected provider/model", key)
		}
		// Deleting an offer in the same transaction repairs the memberships
		// that referenced it, so the graph never points at a gone offer.
		membersTable, err := tx.Table("route_members")
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			"DELETE FROM "+membersTable+" WHERE provider_key = ? AND model_slug = ?", parts[0], parts[1]); err != nil {
			return fmt.Errorf("delete members of offer %s: %w", key, err)
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE provider_key = ? AND model_slug = ?", parts[0], parts[1]); err != nil {
			return err
		}
	case "route":
		table, err := tx.Table("routes")
		if err != nil {
			return err
		}
		membersTable, err := tx.Table("route_members")
		if err != nil {
			return err
		}
		// A route's membership must go before the route it references.
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+membersTable+" WHERE route_alias = ?", key); err != nil {
			return fmt.Errorf("delete route members %s: %w", key, err)
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE alias = ?", key); err != nil {
			return err
		}
	case "setting":
		table, err := tx.Table("settings")
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE key = ?", key); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown resource %q", resource)
	}
	return nil
}

// replaceRouteMembersTx rewrites the ordered membership of one route inside the
// current change transaction. A change payload carries the route's full
// membership, so the list is replaced atomically rather than patched.
func (s *SQLiteConfigStore) replaceRouteMembersTx(ctx context.Context, tx db.Tx, alias string, fields map[string]any) error {
	table, err := tx.Table("route_members")
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE route_alias = ?", alias); err != nil {
		return fmt.Errorf("clear route members %s: %w", alias, err)
	}
	raw, ok := fields["members"]
	if !ok || raw == nil {
		return nil
	}
	members, err := decodeRouteMembers(raw)
	if err != nil {
		return fmt.Errorf("route %s members: %w", alias, err)
	}
	for ordinal, member := range members {
		if _, err := tx.ExecContext(ctx,
			"INSERT INTO "+table+" (route_alias, ordinal, provider_key, model_slug) VALUES (?, ?, ?, ?)",
			alias, ordinal, member.Provider, member.Model); err != nil {
			return fmt.Errorf("insert route member %s[%d]: %w", alias, ordinal, err)
		}
	}
	return nil
}

func decodeRouteMembers(raw any) ([]config.RouteMemberFileConfig, error) {
	payload, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var members []config.RouteMemberFileConfig
	if err := json.Unmarshal(payload, &members); err != nil {
		return nil, err
	}
	return members, nil
}

func routeKindFromFields(fields map[string]any) string {
	if value := stringField(fields, "kind"); value != "" {
		return value
	}
	if raw, ok := fields["members"]; ok && raw != nil {
		return routeKindWrapper
	}
	return routeKindLegacy
}

func nullableStringField(fields map[string]any, key string) any {
	value := stringField(fields, key)
	if value == "" {
		return nil
	}
	return value
}

func anyBool(value any) bool {
	switch v := value.(type) {
	case bool:
		return v
	case string:
		return v == "true"
	case float64:
		return v != 0
	case int:
		return v != 0
	case json.Number:
		n, _ := v.Int64()
		return n != 0
	default:
		return false
	}
}

func anyJSONString(value any) string {
	if value == nil {
		return ""
	}
	if s, ok := value.(string); ok {
		return s
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return string(raw)
}

// offerEnabledValue reports the persisted enabled flag for an offer change. An
// absent field keeps the legacy default (enabled).
func offerEnabledValue(fields map[string]any) int {
	value, ok := fields["enabled"]
	if !ok {
		return 1
	}
	return boolToInt(anyBool(value))
}

// --- field helpers ---

func addField(clauses *[]string, args *[]any, name string, fields map[string]any) {
	if v, ok := fields[name]; ok {
		*clauses = append(*clauses, name+" = ?")
		*args = append(*args, v)
	}
}

func stringField(fields map[string]any, key string) string {
	v, ok := fields[key]
	if !ok {
		return ""
	}
	switch val := v.(type) {
	case string:
		return val
	default:
		b, _ := json.Marshal(val)
		return string(b)
	}
}

func intField(fields map[string]any, key string) int {
	v, ok := fields[key]
	if !ok {
		return 0
	}
	switch val := v.(type) {
	case float64:
		return int(val)
	case int:
		return val
	case int64:
		return int(val)
	case json.Number:
		n, _ := val.Int64()
		return int(n)
	default:
		return 0
	}
}

func floatField(fields map[string]any, key string) float64 {
	v, ok := fields[key]
	if !ok {
		return 0
	}
	switch val := v.(type) {
	case float64:
		return val
	case int:
		return float64(val)
	case int64:
		return float64(val)
	case json.Number:
		n, _ := val.Float64()
		return n
	default:
		return 0
	}
}

// --- DiscardPendingChanges ---

// DiscardPendingChanges removes all pending (unapplied) changes.
func (s *SQLiteConfigStore) DiscardPendingChanges() error {
	changesTable := s.table("changes")
	_, err := s.db.ExecContext(context.Background(),
		"DELETE FROM "+changesTable+" WHERE applied = 0")
	if err != nil {
		return fmt.Errorf("discard pending changes: %w", err)
	}
	return nil
}

// --- ExportYAML ---

// ExportYAML serializes the current DB state as YAML bytes.
// If includeSecrets is false, API key values are masked.
func (s *SQLiteConfigStore) ExportYAML(includeSecrets bool) ([]byte, error) {
	fc, err := s.loadFileConfig()
	if err != nil {
		return nil, fmt.Errorf("export yaml: load config: %w", err)
	}

	if !includeSecrets {
		maskSecrets(&fc)
	}

	return fc.MarshalYAML()
}

// maskSecrets masks sensitive fields in a FileConfig.
func maskSecrets(fc *config.FileConfig) {
	// Mask the management-API bearer token so sanitized exports
	// (include_secrets=false) used for backups/sharing never leak it.
	if fc.Server.AuthToken != "" {
		fc.Server.AuthToken = maskAPIKey(fc.Server.AuthToken)
	}

	// Mask provider-level secrets.
	for key, def := range fc.Providers {
		def.APIKey = maskAPIKey(def.APIKey)
		// Mask provider web_search keys and write back to def.WebSearch.
		ws := def.WebSearch
		if ws.TavilyAPIKey != "" {
			ws.TavilyAPIKey = maskAPIKey(ws.TavilyAPIKey)
		}
		if ws.FirecrawlAPIKey != "" {
			ws.FirecrawlAPIKey = maskAPIKey(ws.FirecrawlAPIKey)
		}
		def.WebSearch = ws
		fc.Providers[key] = def
	}

	// Mask global web_search keys.
	ws := fc.WebSearch
	if ws.TavilyAPIKey != "" {
		ws.TavilyAPIKey = maskAPIKey(ws.TavilyAPIKey)
	}
	if ws.FirecrawlAPIKey != "" {
		ws.FirecrawlAPIKey = maskAPIKey(ws.FirecrawlAPIKey)
	}
	fc.WebSearch = ws

	// Mask proxy keys.
	if fc.Proxy.Response.APIKey != "" {
		fc.Proxy.Response.APIKey = maskAPIKey(fc.Proxy.Response.APIKey)
	}
	if fc.Proxy.Anthropic.APIKey != "" {
		fc.Proxy.Anthropic.APIKey = maskAPIKey(fc.Proxy.Anthropic.APIKey)
	}
}

// maskAPIKey masks an API key: first 4 + "****" + last 4.
// If the key is 8 characters or fewer, replaces entirely with "******" —
// otherwise an 8-char key would be disclosed in full (4+4 chars).
func maskAPIKey(key string) string {
	if len(key) <= 8 {
		return "******"
	}
	return key[:4] + "****" + key[len(key)-4:]
}
