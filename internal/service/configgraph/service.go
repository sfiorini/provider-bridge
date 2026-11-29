package configgraph

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"

	"providerbridge/internal/config"
	runtimepkg "providerbridge/internal/service/runtime"
	storepkg "providerbridge/internal/service/store"
)

type Store interface {
	LoadAll() (*config.Config, error)
	SaveConfig(context.Context, *config.Config) (string, error)
	// SaveConfigIfRevision is the compare-and-swap write used by every graph
	// edit: it only commits when the persisted revision still matches.
	SaveConfigIfRevision(context.Context, *config.Config, string) (string, error)
	// SaveConfigAtRevision commits a caller-pinned revision. ACP credential
	// enrollment stages a runner credential against the exact next revision
	// before committing, so the commit must install that same revision.
	SaveConfigAtRevision(context.Context, *config.Config, string, string) (string, error)
	CurrentRevision() (string, error)
}

type Runtime interface {
	Current() *runtimepkg.ConfigSnapshot
	ValidateCandidate(config.Config) error
	Reload(config.Config) error
}

// PreparedRuntime is implemented by a runtime that can build the next immutable
// snapshot before the write transaction and publish it after the durable commit.
// The graph service uses it so a committed revision is always accompanied by
// the exact snapshot that was validated for it, with no rebuild in between.
type PreparedRuntime interface {
	Runtime
	Prepare(config.Config) (*runtimepkg.ConfigSnapshot, error)
	Publish(*runtimepkg.ConfigSnapshot)
}

type Service struct {
	store          Store
	runtime        Runtime
	logger         *slog.Logger
	extensionSpecs []config.ExtensionConfigSpec
	candidateGuard storepkg.GraphCandidateGuard

	// writeMu serializes "validate -> prepare -> commit -> publish" so two
	// editors cannot interleave a stale snapshot with a newer revision. The
	// store's revision CAS remains the authority across processes.
	writeMu        sync.Mutex
	restartPending bool
}

func NewService(store Store, rt Runtime, logger *slog.Logger) *Service {
	if store == nil {
		panic("configgraph service store is nil")
	}
	if rt == nil {
		panic("configgraph service runtime is nil")
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{store: store, runtime: rt, logger: logger}
}

func (s *Service) WithExtensionSpecs(specs []config.ExtensionConfigSpec) *Service {
	s.extensionSpecs = append([]config.ExtensionConfigSpec(nil), specs...)
	return s
}

// WithCandidateGuard installs the management policy for generic graph writes.
func (s *Service) WithCandidateGuard(guard storepkg.GraphCandidateGuard) *Service {
	s.candidateGuard = guard
	return s
}

func (s *Service) Graph(ctx context.Context) (Graph, error) {
	for ctx.Err() == nil {
		rev, err := s.store.CurrentRevision()
		if err != nil {
			return Graph{}, err
		}
		cfg, err := s.store.LoadAll()
		if err != nil {
			return Graph{}, err
		}
		after, err := s.store.CurrentRevision()
		if err != nil {
			return Graph{}, err
		}
		if after == rev {
			return BuildGraph(*cfg, rev), nil
		}
	}
	return Graph{}, ctx.Err()
}

// CommitACPResult reports one committed ACP revision.
type CommitACPResult struct {
	Config    config.Config
	Revision  uint64
	Published bool
}

// CommitACP applies one ACP credential mutation through the same serialized
// "validate -> prepare -> commit -> publish" lifecycle as ordinary graph
// edits, but pins the exact nextRevision the caller already staged a runner
// credential against. The mutation runs against a freshly loaded graph inside
// the writer lock, so a concurrent graph edit either commits first (and this
// call fails the revision precondition without touching the runner or the
// graph) or is preserved in the committed snapshot. Publication keys off the
// durable commit, never off a later runner bind.
func (s *Service) CommitACP(ctx context.Context, expectedRevision string, nextRevision uint64, mutate func(*config.Config) error) (CommitACPResult, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	revision, err := s.store.CurrentRevision()
	if err != nil {
		return CommitACPResult{}, fmt.Errorf("config graph revision: %w", err)
	}
	if revision != expectedRevision {
		return CommitACPResult{}, fmt.Errorf("%w: expected revision %q, current revision %q", storepkg.ErrRevisionConflict, expectedRevision, revision)
	}
	cfg, err := s.store.LoadAll()
	if err != nil {
		return CommitACPResult{}, fmt.Errorf("load config for acp commit: %w", err)
	}
	if err := mutate(cfg); err != nil {
		return CommitACPResult{}, err
	}
	if err := cfg.Validate(); err != nil {
		return CommitACPResult{}, fmt.Errorf("validate acp candidate: %w", err)
	}

	// Prepare the whole immutable runtime snapshot before the write
	// transaction opens, so nothing between commit and publication can fail.
	var prepared *runtimepkg.ConfigSnapshot
	if preparedRuntime, ok := s.runtime.(PreparedRuntime); ok {
		snapshot, err := preparedRuntime.Prepare(*cfg)
		if err != nil {
			return CommitACPResult{}, fmt.Errorf("prepare runtime snapshot: %w", err)
		}
		prepared = snapshot
	} else if err := s.runtime.ValidateCandidate(*cfg); err != nil {
		return CommitACPResult{}, fmt.Errorf("runtime candidate rejected: %w", err)
	}

	if _, err := s.store.SaveConfigAtRevision(ctx, cfg, expectedRevision, strconv.FormatUint(nextRevision, 10)); err != nil {
		if errors.Is(err, storepkg.ErrRevisionConflict) {
			return CommitACPResult{}, fmt.Errorf("%w: base revision %q was superseded before the ACP change committed", storepkg.ErrRevisionConflict, expectedRevision)
		}
		return CommitACPResult{}, fmt.Errorf("save config graph: %w", err)
	}

	result := CommitACPResult{Config: *cfg, Revision: nextRevision, Published: true}
	if s.restartPending {
		// A restart-bound change is already committed but deliberately
		// unpublished; keep that invariant instead of installing a newer
		// snapshot that would silently activate it.
		result.Published = false
		return result, nil
	}
	if err := s.publish(prepared, *cfg); err != nil {
		s.logger.Error("acp config committed but runtime publish failed", "revision", nextRevision, "error", err)
		return CommitACPResult{}, fmt.Errorf("publish committed acp revision: %w", err)
	}
	return result, nil
}

func (s *Service) ApplyPending(ctx context.Context, guard storepkg.StagedChangesGuard) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	st, ok := s.store.(interface {
		ApplyGuardedChanges(context.Context, storepkg.StagedChangesGuard, storepkg.ReloadFunc, func()) error
	})
	rt, prepared := s.runtime.(PreparedRuntime)
	if !ok || !prepared {
		return errors.New("staged changes require prepared runtime publication")
	}
	var snapshot *runtimepkg.ConfigSnapshot
	prepare := func(cfg *config.Config) error {
		var err error
		snapshot, err = rt.Prepare(*cfg)
		return err
	}
	return st.ApplyGuardedChanges(ctx, guard, prepare, func() {
		if !s.restartPending {
			rt.Publish(snapshot)
		}
	})
}

func (s *Service) Patch(ctx context.Context, req PatchRequest) (PatchResponse, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	revision, err := s.store.CurrentRevision()
	if err != nil {
		return PatchResponse{}, fmt.Errorf("config graph revision: %w", err)
	}
	if req.BaseRevision == "" || req.BaseRevision != revision {
		return PatchResponse{
			Result:   ResultRevisionConflict,
			Revision: revision,
			Errors: []FieldError{
				{
					Code:    "revisionConflict",
					Message: fmt.Sprintf("base revision %q does not match current revision %q", req.BaseRevision, revision),
				},
			},
		}, nil
	}
	if len(req.Changes) == 0 {
		graph, err := s.Graph(ctx)
		if err != nil {
			return PatchResponse{}, err
		}
		return PatchResponse{Result: ResultCommitted, Revision: revision, Graph: &graph}, nil
	}

	cfg, err := s.store.LoadAll()
	if err != nil {
		return PatchResponse{}, fmt.Errorf("load config for graph patch: %w", err)
	}
	patched, errs := ApplyPatchToFileConfig(cfg.ToFileConfig(), req.Changes)
	if len(errs) > 0 {
		return PatchResponse{
			Result:   ResultValidationRejected,
			Revision: revision,
			Errors:   errs,
		}, nil
	}
	return s.acceptCandidate(ctx, *cfg, patched, revision, req.Changes, true)
}

func (s *Service) Validate(ctx context.Context, req PatchRequest) (PatchResponse, error) {
	revision, err := s.store.CurrentRevision()
	if err != nil {
		return PatchResponse{}, fmt.Errorf("config graph revision: %w", err)
	}
	if req.BaseRevision == "" || req.BaseRevision != revision {
		return PatchResponse{
			Result:   ResultRevisionConflict,
			Revision: revision,
			Errors: []FieldError{
				{
					Code:    "revisionConflict",
					Message: fmt.Sprintf("base revision %q does not match current revision %q", req.BaseRevision, revision),
				},
			},
		}, nil
	}

	cfg, err := s.store.LoadAll()
	if err != nil {
		return PatchResponse{}, fmt.Errorf("load config for graph validation: %w", err)
	}
	patched, errs := ApplyPatchToFileConfig(cfg.ToFileConfig(), req.Changes)
	if len(errs) > 0 {
		return PatchResponse{Result: ResultValidationRejected, Revision: revision, Errors: errs}, nil
	}
	return s.acceptCandidate(ctx, *cfg, patched, revision, req.Changes, false)
}

func (s *Service) CreateResource(ctx context.Context, kind ResourceKind, id string, value map[string]any) (PatchResponse, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	revision, err := s.store.CurrentRevision()
	if err != nil {
		return PatchResponse{}, fmt.Errorf("config graph revision: %w", err)
	}
	cfg, err := s.store.LoadAll()
	if err != nil {
		return PatchResponse{}, fmt.Errorf("load config for graph create: %w", err)
	}
	fc := cfg.ToFileConfig()
	if err := createResource(&fc, kind, id, value); err != nil {
		return PatchResponse{Result: ResultValidationRejected, Revision: revision, Errors: []FieldError{*err}}, nil
	}
	return s.acceptCandidate(ctx, *cfg, fc, revision, []PatchOp{{Kind: kind, ID: id}}, true)
}

func (s *Service) DeleteResource(ctx context.Context, kind ResourceKind, id string, baseRevision string) (PatchResponse, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	revision, err := s.store.CurrentRevision()
	if err != nil {
		return PatchResponse{}, fmt.Errorf("config graph revision: %w", err)
	}
	if baseRevision == "" || baseRevision != revision {
		return PatchResponse{
			Result:   ResultRevisionConflict,
			Revision: revision,
			Errors: []FieldError{
				{
					ResourceKind: kind,
					ResourceID:   id,
					Code:         "revisionConflict",
					Message:      fmt.Sprintf("base revision %q does not match current revision %q", baseRevision, revision),
				},
			},
		}, nil
	}
	cfg, err := s.store.LoadAll()
	if err != nil {
		return PatchResponse{}, fmt.Errorf("load config for graph delete: %w", err)
	}
	fc := cfg.ToFileConfig()
	if err := deleteResource(&fc, kind, id); err != nil {
		return PatchResponse{Result: ResultValidationRejected, Revision: revision, Errors: []FieldError{*err}}, nil
	}
	return s.acceptCandidate(ctx, *cfg, fc, revision, []PatchOp{{Kind: kind, ID: id}}, true)
}

func (s *Service) acceptCandidate(ctx context.Context, before config.Config, fc config.FileConfig, revision string, ops []PatchOp, commit bool) (PatchResponse, error) {
	candidate, errs := s.runtimeConfigFromFileConfig(fc, &before, ops)
	if len(errs) > 0 {
		return PatchResponse{Result: ResultValidationRejected, Revision: revision, Errors: errs}, nil
	}

	if s.candidateGuard != nil {
		if err := s.candidateGuard(&before, &candidate); err != nil {
			code := "model_selection_not_verified"
			if errors.Is(err, storepkg.ErrACPCredentialVerification) {
				code = "credential_not_verified"
			}
			return PatchResponse{Result: ResultValidationRejected, Revision: revision, Errors: []FieldError{
				runtimeFieldError(ops, code, err),
			}}, nil
		}
	}

	// Prepare the whole immutable runtime snapshot before the write
	// transaction opens, so nothing between commit and publication can fail.
	var prepared *runtimepkg.ConfigSnapshot
	preparedRuntime, canPrepare := s.runtime.(PreparedRuntime)
	if canPrepare {
		snapshot, err := preparedRuntime.Prepare(candidate)
		if err != nil {
			return runtimeRejection(ops, revision, err), nil
		}
		prepared = snapshot
	} else if err := s.runtime.ValidateCandidate(candidate); err != nil {
		return runtimeRejection(ops, revision, err), nil
	}

	if !commit {
		graph := BuildGraph(candidate, revision)
		return PatchResponse{Result: ResultCommitted, Revision: revision, Graph: &graph}, nil
	}

	nextRevision, err := s.store.SaveConfigIfRevision(ctx, &candidate, revision)
	if err != nil {
		if errors.Is(err, storepkg.ErrRevisionConflict) {
			return PatchResponse{
				Result:   ResultRevisionConflict,
				Revision: revision,
				Errors: []FieldError{{
					Code:    "revisionConflict",
					Message: fmt.Sprintf("base revision %q was superseded before this change committed", revision),
				}},
			}, nil
		}
		return PatchResponse{}, fmt.Errorf("save config graph: %w", err)
	}

	if s.restartPending || requiresRestart(ops) {
		s.restartPending = true
		// Restart-bound changes are committed but deliberately not published:
		// the running process keeps its current snapshot (a new address or auth
		// token cannot take effect without a restart) and the response says so.
		graph := BuildGraph(candidate, nextRevision)
		return PatchResponse{Result: ResultRestartRequired, Revision: nextRevision, Graph: &graph}, nil
	}

	if err := s.publish(prepared, candidate); err != nil {
		s.logger.Error("config graph runtime publish failed after committed save", "revision", nextRevision, "error", err)
		return PatchResponse{
			Result:   ResultRuntimeRejected,
			Revision: nextRevision,
			Graph:    graphPtr(BuildGraph(candidate, nextRevision)),
			Errors: []FieldError{
				runtimeFieldError(ops, "runtimeReloadRejected", err),
			},
		}, nil
	}
	graph := BuildGraph(candidate, nextRevision)
	return PatchResponse{Result: ResultCommitted, Revision: nextRevision, Graph: &graph}, nil
}

// publish installs the snapshot that was prepared for this revision. A runtime
// without Prepare/Publish support falls back to the reload path.
func (s *Service) publish(prepared *runtimepkg.ConfigSnapshot, candidate config.Config) error {
	if prepared != nil {
		if preparedRuntime, ok := s.runtime.(PreparedRuntime); ok {
			preparedRuntime.Publish(prepared)
			return nil
		}
	}
	return s.runtime.Reload(candidate)
}

func runtimeRejection(ops []PatchOp, revision string, err error) PatchResponse {
	result := ResultDraftRejected
	if hasCriticalRuntimeImpact(ops) {
		result = ResultRuntimeRejected
	}
	return PatchResponse{
		Result:   result,
		Revision: revision,
		Errors: []FieldError{
			runtimeFieldError(ops, "runtimeCandidateRejected", err),
		},
	}
}

func (s *Service) runtimeConfigFromFileConfig(fc config.FileConfig, before *config.Config, ops []PatchOp) (config.Config, []FieldError) {
	cfg, err := config.FromFileConfigWithOptions(fc, config.LoadOptions{ExtensionSpecs: s.extensionSpecs, Previous: before})
	if err != nil {
		return config.Config{}, []FieldError{runtimeFieldError(ops, "configValidationRejected", err)}
	}
	return cfg, nil
}

func createResource(fc *config.FileConfig, kind ResourceKind, id string, value map[string]any) *FieldError {
	op := PatchOp{Kind: kind, ID: id}
	if id == "" {
		return patchError(op, "invalidResourceID", "resource id cannot be empty")
	}
	switch kind {
	case ResourceModel:
		if fc.Models == nil {
			fc.Models = map[string]config.ModelDefFileConfig{}
		}
		if _, exists := fc.Models[id]; exists {
			return patchError(op, "duplicateResource", fmt.Sprintf("model %q already exists", id))
		}
		model, err := decodePatchValue[config.ModelDefFileConfig](value)
		if err != nil {
			return invalidValue(op, err)
		}
		fc.Models[id] = model
	case ResourceProvider:
		if fc.Providers == nil {
			fc.Providers = map[string]config.ProviderDefFileConfig{}
		}
		if _, exists := fc.Providers[id]; exists {
			return patchError(op, "duplicateResource", fmt.Sprintf("provider %q already exists", id))
		}
		provider, err := decodePatchValue[config.ProviderDefFileConfig](value)
		if err != nil {
			return invalidValue(op, err)
		}
		fc.Providers[id] = provider
	case ResourceProviderOffer:
		providerID, modelID, ok := splitProviderOfferID(id)
		if !ok {
			return patchError(op, "invalidResourceID", fmt.Sprintf("invalid provider offer id %q", id))
		}
		provider, exists := fc.Providers[providerID]
		if !exists {
			return patchError(op, "unknownResource", fmt.Sprintf("provider %q does not exist", providerID))
		}
		if offerIndex(provider.Offers, modelID) >= 0 {
			return patchError(op, "duplicateResource", fmt.Sprintf("provider offer %q already exists", id))
		}
		offer, err := decodePatchValue[config.OfferFileConfig](value)
		if err != nil {
			return invalidValue(op, err)
		}
		if offer.Model == "" {
			offer.Model = modelID
		}
		provider.Offers = append(provider.Offers, offer)
		fc.Providers[providerID] = provider
	case ResourceRoute:
		if fc.Routes == nil {
			fc.Routes = map[string]config.RouteFileConfig{}
		}
		if _, exists := fc.Routes[id]; exists {
			return patchError(op, "duplicateResource", fmt.Sprintf("route %q already exists", id))
		}
		route, err := decodePatchValue[config.RouteFileConfig](value)
		if err != nil {
			return invalidValue(op, err)
		}
		fc.Routes[id] = route
	case ResourceExtension:
		if fc.Extensions == nil {
			fc.Extensions = map[string]config.ExtensionFileConfig{}
		}
		if _, exists := fc.Extensions[id]; exists {
			return patchError(op, "duplicateResource", fmt.Sprintf("extension %q already exists", id))
		}
		extension, err := decodePatchValue[config.ExtensionFileConfig](value)
		if err != nil {
			return invalidValue(op, err)
		}
		fc.Extensions[id] = extension
	default:
		return patchError(op, "unsupportedCreate", fmt.Sprintf("resource kind %q cannot be created", kind))
	}
	return nil
}

func deleteResource(fc *config.FileConfig, kind ResourceKind, id string) *FieldError {
	op := PatchOp{Kind: kind, ID: id}
	switch kind {
	case ResourceModel:
		if _, exists := fc.Models[id]; !exists {
			return patchError(op, "unknownResource", fmt.Sprintf("model %q does not exist", id))
		}
		delete(fc.Models, id)
	case ResourceProvider:
		if _, exists := fc.Providers[id]; !exists {
			return patchError(op, "unknownResource", fmt.Sprintf("provider %q does not exist", id))
		}
		delete(fc.Providers, id)
	case ResourceProviderOffer:
		providerID, modelID, ok := splitProviderOfferID(id)
		if !ok {
			return patchError(op, "invalidResourceID", fmt.Sprintf("invalid provider offer id %q", id))
		}
		provider, exists := fc.Providers[providerID]
		if !exists {
			return patchError(op, "unknownResource", fmt.Sprintf("provider %q does not exist", providerID))
		}
		idx := offerIndex(provider.Offers, modelID)
		if idx < 0 {
			return patchError(op, "unknownResource", fmt.Sprintf("provider offer %q does not exist", id))
		}
		provider.Offers = append(provider.Offers[:idx], provider.Offers[idx+1:]...)
		fc.Providers[providerID] = provider
	case ResourceRoute:
		if _, exists := fc.Routes[id]; !exists {
			return patchError(op, "unknownResource", fmt.Sprintf("route %q does not exist", id))
		}
		delete(fc.Routes, id)
	case ResourceExtension:
		if _, exists := fc.Extensions[id]; !exists {
			return patchError(op, "unknownResource", fmt.Sprintf("extension %q does not exist", id))
		}
		delete(fc.Extensions, id)
	default:
		return patchError(op, "unsupportedDelete", fmt.Sprintf("resource kind %q cannot be deleted", kind))
	}
	return nil
}

func requiresRestart(ops []PatchOp) bool {
	for _, op := range ops {
		def, field, ok := definitionField(op.Kind, op.Field)
		if !ok {
			if def.Kind != "" && !def.HotReloadable {
				return true
			}
			continue
		}
		if !def.HotReloadable || !field.HotReloadable {
			return true
		}
	}
	return false
}

func hasCriticalRuntimeImpact(ops []PatchOp) bool {
	for _, op := range ops {
		def, field, ok := definitionField(op.Kind, op.Field)
		if ok {
			if field.RuntimeImpact == string(ImpactCritical) {
				return true
			}
			continue
		}
		if def.RuntimeImpact == ImpactCritical {
			return true
		}
	}
	return false
}

func definitionField(kind ResourceKind, fieldPath string) (ResourceDefinition, FieldSchema, bool) {
	def, exists := definitionsByKind()[kind]
	if !exists {
		return ResourceDefinition{}, FieldSchema{}, false
	}
	for _, field := range def.Fields {
		if field.Path == fieldPath {
			return def, field, true
		}
	}
	return def, FieldSchema{}, false
}

func runtimeFieldError(ops []PatchOp, code string, err error) FieldError {
	out := FieldError{Code: code, Message: err.Error()}
	if len(ops) > 0 {
		out.ResourceKind = ops[0].Kind
		out.ResourceID = ops[0].ID
		out.Field = ops[0].Field
	}
	return out
}

func graphPtr(graph Graph) *Graph {
	return &graph
}
