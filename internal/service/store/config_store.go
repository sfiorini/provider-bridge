// Package store implements the ConfigStore persistence layer for Provider Bridge.
// It provides a db.Consumer-backed interface for CRUD operations on configuration
// data, with staging validation and atomic apply.
package store

import (
	"context"
	"errors"

	"providerbridge/internal/config"
)

// ErrConfigNotSeeded reports an empty persistence store that has tables but no
// persisted graph configuration yet.
var ErrConfigNotSeeded = errors.New("config not seeded")

// ErrRevisionConflict reports a compare-and-swap save whose expected graph
// revision no longer matches the persisted one. The database is untouched.
var ErrRevisionConflict = errors.New("config graph revision conflict")

// ReloadFunc is called by ApplyPendingChanges to apply a new configuration
// after successful staging validation.
type ReloadFunc func(cfg *config.Config) error

// ConfigStore is the interface for configuration persistence operations.
type ConfigStore interface {
	// StageChange writes a pending change to the changes table.
	// Returns the change ID.
	StageChange(ChangeRow) (int64, error)
	StageChanges(context.Context, []ChangeRow) ([]int64, error)

	// ListPendingChanges returns all changes that have not been applied.
	ListPendingChanges() ([]ChangeRow, error)

	// ApplyPendingChanges applies all pending changes in a transaction,
	// performs staging validation via the ReloadFunc, and marks changes as applied.
	ApplyPendingChanges(ctx context.Context, applier ReloadFunc) error

	// DiscardPendingChanges removes all pending changes.
	DiscardPendingChanges() error

	// LoadAll reads the complete configuration from the main tables.
	LoadAll() (*config.Config, error)

	// SeedFromConfig populates the main tables from a config.Config.
	// Intended for first-time DB initialization.
	SeedFromConfig(cfg *config.Config) error

	// SaveConfig atomically replaces the persisted graph configuration.
	SaveConfig(ctx context.Context, cfg *config.Config) (string, error)

	// SaveConfigIfRevision atomically replaces the persisted graph
	// configuration only when the persisted revision still equals
	// expectedRevision, returning ErrRevisionConflict otherwise. This is the
	// optimistic write precondition of the graph editor.
	SaveConfigIfRevision(ctx context.Context, cfg *config.Config, expectedRevision string) (string, error)

	// SaveConfigAtRevision commits a caller-pinned revision: it replaces the
	// persisted graph only when the persisted revision still equals
	// expectedRevision, and then advances the revision to exactly nextRevision.
	// ACP enrollment stages a runner credential against that exact next
	// revision before committing, so the commit must install the same value.
	SaveConfigAtRevision(ctx context.Context, cfg *config.Config, expectedRevision, nextRevision string) (string, error)

	// CurrentRevision returns the current persisted graph revision.
	CurrentRevision() (string, error)

	// ExportYAML serializes the current DB state as YAML bytes.
	// If includeSecrets is false, API key values are masked.
	ExportYAML(includeSecrets bool) ([]byte, error)

	// LoadProviderKeyIndexes returns the persisted active key rotation index
	// per provider key.
	LoadProviderKeyIndexes(ctx context.Context) (map[string]int, error)

	// SetProviderKeyIndex persists the active key rotation index for a
	// provider key (single-row upsert).
	SetProviderKeyIndex(ctx context.Context, providerKey string, idx int) error
}

// ProviderRow represents a row in the config_store_providers table.
type ProviderRow struct {
	Key           string
	BaseURL       string
	APIKey        string
	Version       string
	Protocol      string
	Enabled       bool
	UserAgent     string
	WebSearch     string // JSON-serialized config.WebSearchFileConfig
	Extensions    string // JSON-serialized map[string]config.ExtensionFileConfig
	Managed       bool
	AllowedOffers string // JSON-serialized []string
	CreatedAt     string
	UpdatedAt     string
}

// OfferRow represents a row in the config_store_offers table.
type OfferRow struct {
	ID           int64
	ProviderKey  string
	ModelSlug    string
	UpstreamName string
	Priority     int
	InputPrice   float64
	OutputPrice  float64
	CacheWrite   float64
	CacheRead    float64
	Overrides    string // JSON-serialized *config.ModelDefFileConfig
	Enabled      bool
}

// ModelRow represents a row in the config_store_models table.
type ModelRow struct {
	Slug      string
	Metadata  string // JSON-serialized config.ModelDefFileConfig
	CreatedAt string
	UpdatedAt string
}

// RouteRow represents a row in the config_store_routes table. Kind is "legacy"
// for a single-target route and "wrapper" for ordered membership; ModelSlug is
// empty for a wrapper.
type RouteRow struct {
	Alias           string
	Kind            string
	ModelSlug       string
	ProviderKey     string
	DisplayName     string
	ContextWindow   int
	MaxOutputTokens int
	Extensions      string // JSON-serialized map[string]config.ExtensionFileConfig
	WebSearch       string // JSON-serialized config.WebSearchFileConfig
	CreatedAt       string
	UpdatedAt       string
}

// RouteMemberRow represents a row in the config_store_route_members table.
type RouteMemberRow struct {
	RouteAlias  string
	Ordinal     int
	ProviderKey string
	ModelSlug   string
}

// SettingRow represents a row in the config_store_settings table.
type SettingRow struct {
	Key   string
	Value string // JSON-serialized value
}

// ChangeRow represents a row in the config_store_changes table.
type ChangeRow struct {
	ID               int64
	BatchID          string
	Action           string // "create", "update", "delete"
	Resource         string // "provider", "offer", "model", "route", "setting"
	TargetKey        string
	Before           string // JSON-serialized "before" state (empty for create)
	After            string // JSON-serialized "after" state (empty for delete)
	Applied          bool
	Error            string
	ExpectedRevision string `json:"-"` // Optional staging precondition for read-modify-write edits.
	Revision         int64
	CreatedAt        string
	AppliedAt        string
}
