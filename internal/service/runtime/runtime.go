// Package runtime provides a snapshot-based runtime that holds the active
// configuration, provider manager, and pricing data. The snapshot is
// updated atomically via an atomic.Pointer, allowing safe concurrent reads
// without locking.
package runtime

import (
	"fmt"
	"sync"
	"sync/atomic"

	"providerbridge/internal/config"
	"providerbridge/internal/service/provider"
	"providerbridge/internal/service/stats"
)

// ConfigSnapshot is an immutable snapshot of the runtime state.
type ConfigSnapshot struct {
	// Config is the resolved runtime configuration.
	Config config.Config

	// ProviderMgr is the fully initialized provider manager.
	ProviderMgr *provider.ProviderManager

	// Pricing maps model identifiers to their pricing details.
	Pricing map[string]stats.ModelPricing
}

// Runtime holds the active ConfigSnapshot and provides atomic access
// and reload capability.
type Runtime struct {
	snapshot atomic.Pointer[ConfigSnapshot]
	mu       sync.Mutex // guards Reload; not needed for Current()

	// keyRotationStore, when set, is attached to every manager built by
	// buildSnapshot (Reload) so rotation state persists across rebuilds.
	// Guarded by mu.
	keyRotationStore provider.KeyRotationStore
}

// NewRuntime creates a Runtime with the given initial configuration.
func NewRuntime(cfg config.Config, providerMgr *provider.ProviderManager, pricing map[string]stats.ModelPricing) *Runtime {
	rt := &Runtime{}
	snapshot := &ConfigSnapshot{
		Config:      cfg,
		ProviderMgr: providerMgr,
		Pricing:     pricing,
	}
	rt.snapshot.Store(snapshot)
	return rt
}

// Current returns the current ConfigSnapshot. The returned pointer is safe
// to use and will not be mutated by future Reload calls.
func (rt *Runtime) Current() *ConfigSnapshot {
	return rt.snapshot.Load()
}

// SetKeyRotationStore attaches the key rotation persistence store to the
// runtime and to the current snapshot's provider manager, so runtime
// reloads preserve rotation state across manager rebuilds.
func (rt *Runtime) SetKeyRotationStore(store provider.KeyRotationStore) {
	rt.mu.Lock()
	rt.keyRotationStore = store
	rt.mu.Unlock()
	if snap := rt.snapshot.Load(); snap != nil && snap.ProviderMgr != nil {
		snap.ProviderMgr.SetKeyRotationStore(store)
	}
}

func (rt *Runtime) ValidateCandidate(cfg config.Config) error {
	rt.mu.Lock()
	krs := rt.keyRotationStore
	rt.mu.Unlock()
	if _, err := buildSnapshot(cfg, "runtime candidate", krs); err != nil {
		return err
	}
	return nil
}

// Prepare builds the immutable snapshot for a candidate configuration without
// publishing it. The graph service prepares the whole snapshot before it opens
// the config-store write transaction, then Publish installs exactly that
// snapshot after the durable commit — so a committed revision can never be
// served by a snapshot that was not built for it.
func (rt *Runtime) Prepare(cfg config.Config) (*ConfigSnapshot, error) {
	rt.mu.Lock()
	krs := rt.keyRotationStore
	rt.mu.Unlock()
	return buildSnapshot(cfg, "runtime prepare", krs)
}

// Publish atomically installs a snapshot produced by Prepare. A nil snapshot is
// ignored so callers can stay branch-free.
func (rt *Runtime) Publish(snapshot *ConfigSnapshot) {
	if snapshot == nil {
		return
	}
	rt.snapshot.Store(snapshot)
}

// Reload validates the given config, builds a new ProviderManager, computes
// pricing, and atomically replaces the snapshot. Returns an error if
// validation or ProviderManager construction fails; the existing snapshot
// remains unchanged.
func (rt *Runtime) Reload(cfg config.Config) error {
	rt.mu.Lock()
	defer rt.mu.Unlock()

	snapshot, err := buildSnapshot(cfg, "runtime reload", rt.keyRotationStore)
	if err != nil {
		return err
	}
	rt.snapshot.Store(snapshot)
	return nil
}

func buildSnapshot(cfg config.Config, errorPrefix string, krs provider.KeyRotationStore) (*ConfigSnapshot, error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("%s: config validation: %w", errorPrefix, err)
	}

	providerCfg := config.ProviderFromGlobalConfig(&cfg)
	providerDefs := provider.BuildProviderDefsFromConfig(providerCfg)
	modelRoutes := provider.BuildModelRoutesFromConfig(providerCfg)

	providerMgr, err := provider.NewProviderManager(providerDefs, modelRoutes)
	if err != nil {
		return nil, fmt.Errorf("%s: provider manager: %w", errorPrefix, err)
	}
	if krs != nil {
		providerMgr.SetKeyRotationStore(krs)
	}

	pricing := provider.BuildPricingFromConfig(providerCfg)

	return &ConfigSnapshot{
		Config:      cfg,
		ProviderMgr: providerMgr,
		Pricing:     pricing,
	}, nil
}
