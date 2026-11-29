package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"

	"providerbridge/internal/config"
	"providerbridge/internal/service/configgraph"
)

type createConfigResourceRequest struct {
	BaseRevision string         `json:"baseRevision"`
	ID           string         `json:"id"`
	Value        map[string]any `json:"value"`
}

type deleteConfigResourceRequest struct {
	BaseRevision string `json:"baseRevision"`
}

func (r *Router) configGraphService() *configgraph.Service {
	r.graphOnce.Do(func() {
		svc := configgraph.NewService(r.store, r.runtime, slog.Default())
		if r.registry != nil {
			svc.WithExtensionSpecs(r.registry.ConfigSpecs())
		}
		r.graph = svc
	})
	return r.graph
}

func (r *Router) handleGetConfigGraph(w http.ResponseWriter, req *http.Request) {
	graph, err := r.configGraphService().Graph(req.Context())
	if err != nil {
		slog.Default().Error("get config graph failed", "error", err)
		respondError(w, http.StatusInternalServerError, "config_graph_error", fmt.Sprintf("failed to read config graph: %v", err))
		return
	}
	respondJSON(w, http.StatusOK, graph)
}

func (r *Router) handlePatchConfigGraph(w http.ResponseWriter, req *http.Request) {
	var body configgraph.PatchRequest
	if err := decodeStrictJSON(req, &body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid_json", fmt.Sprintf("invalid JSON body: %v", err))
		return
	}

	// A patch that touches an ACP provider shares the ACP lifecycle
	// boundary: it fails closed without a configured management token and
	// commits serialized against enrollment, rotation, revocation and
	// reconcile, and removed credential references become durable pending
	// revocations.
	touchesACP, beforeCfg, err := r.acpPatchGuardContext(body)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "config_graph_error", fmt.Sprintf("failed to read the current config: %v", err))
		return
	}
	if touchesACP && !r.requireACPManagementAuth(w) {
		return
	}
	r.acpMu.Lock()
	resp, err := r.configGraphService().Patch(req.Context(), body)
	r.acpMu.Unlock()
	if err != nil {
		slog.Default().Error("patch config graph failed", "error", err)
		respondError(w, http.StatusInternalServerError, "config_graph_error", fmt.Sprintf("failed to update config graph: %v", err))
		return
	}
	if touchesACP && configGraphCommitted(resp) {
		r.afterACPGraphEdit(req.Context(), beforeCfg)
	}
	respondConfigGraphPatch(w, resp)
}

// acpPatchGuardContext loads the config snapshot needed to decide whether a
// graph patch touches ACP, and to snapshot the state the edit starts from
// (including the runner coordinates a removed reference must be revoked at).
func (r *Router) acpPatchGuardContext(body configgraph.PatchRequest) (bool, *config.Config, error) {
	cfg, err := r.store.LoadAll()
	if err != nil {
		return false, nil, err
	}
	if !patchTouchesACP(cfg, body) {
		return false, nil, nil
	}
	return true, cfg, nil
}

// configGraphCommitted reports whether a graph response describes a durable
// commit (published now or pending a restart), as opposed to a rejection.
func configGraphCommitted(resp configgraph.PatchResponse) bool {
	return resp.Result == configgraph.ResultCommitted || resp.Result == configgraph.ResultRestartRequired
}

func (r *Router) handleValidateConfigGraph(w http.ResponseWriter, req *http.Request) {
	var body configgraph.PatchRequest
	if err := decodeStrictJSON(req, &body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid_json", fmt.Sprintf("invalid JSON body: %v", err))
		return
	}

	resp, err := r.configGraphService().Validate(req.Context(), body)
	if err != nil {
		slog.Default().Error("validate config graph failed", "error", err)
		respondError(w, http.StatusInternalServerError, "config_graph_error", fmt.Sprintf("failed to validate config graph: %v", err))
		return
	}
	respondConfigGraphPatch(w, resp)
}

func (r *Router) handleCreateConfigResource(w http.ResponseWriter, req *http.Request) {
	kind, ok := parseResourceKind(req.PathValue("kind"))
	if !ok {
		respondError(w, http.StatusBadRequest, "invalid_resource_kind", "invalid config resource kind")
		return
	}

	var body createConfigResourceRequest
	if err := decodeStrictJSON(req, &body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid_json", fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	if body.Value == nil {
		body.Value = map[string]any{}
	}
	if conflict, handled := r.rejectCreateConflict(kind, body.ID, body.BaseRevision); handled {
		respondConfigGraphPatch(w, conflict)
		return
	}

	// Creating an ACP provider through the generic resource surface must
	// meet the same authentication and lifecycle rules as ACP management.
	touchesACP := createdProviderTouchesACP(kind, body.Value)
	if touchesACP && !r.requireACPManagementAuth(w) {
		return
	}
	r.acpMu.Lock()
	resp, err := r.configGraphService().CreateResource(req.Context(), kind, body.ID, body.Value)
	r.acpMu.Unlock()
	if err != nil {
		slog.Default().Error("create config graph resource failed", "kind", kind, "id", body.ID, "error", err)
		respondError(w, http.StatusInternalServerError, "config_graph_error", fmt.Sprintf("failed to create config resource: %v", err))
		return
	}
	respondConfigGraphPatch(w, resp)
}

func (r *Router) handleDeleteConfigResource(w http.ResponseWriter, req *http.Request) {
	kind, ok := parseResourceKind(req.PathValue("kind"))
	if !ok {
		respondError(w, http.StatusBadRequest, "invalid_resource_kind", "invalid config resource kind")
		return
	}
	id := req.PathValue("id")
	if id == "" {
		respondError(w, http.StatusBadRequest, "invalid_resource_id", "invalid config resource ID")
		return
	}

	baseRevision, err := deleteBaseRevision(req)
	if err != nil {
		respondError(w, http.StatusBadRequest, "invalid_json", fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	// Deleting an ACP provider removes its credential reference; it must
	// meet the ACP authentication rule and hand the removed reference to
	// the durable pending-revocation machinery.
	touchesACP, beforeCfg, err := r.acpDeleteGuardContext(kind, id)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "config_graph_error", fmt.Sprintf("failed to read the current config: %v", err))
		return
	}
	if touchesACP && !r.requireACPManagementAuth(w) {
		return
	}
	r.acpMu.Lock()
	resp, err := r.configGraphService().DeleteResource(req.Context(), kind, id, baseRevision)
	r.acpMu.Unlock()
	if err != nil {
		slog.Default().Error("delete config graph resource failed", "kind", kind, "id", id, "error", err)
		respondError(w, http.StatusInternalServerError, "config_graph_error", fmt.Sprintf("failed to delete config resource: %v", err))
		return
	}
	if touchesACP && configGraphCommitted(resp) {
		r.afterACPGraphEdit(req.Context(), beforeCfg)
	}
	respondConfigGraphPatch(w, resp)
}

// acpDeleteGuardContext reports whether deleting one resource removes an
// ACP provider, and snapshots the state the deletion starts from.
func (r *Router) acpDeleteGuardContext(kind configgraph.ResourceKind, id string) (bool, *config.Config, error) {
	if kind != configgraph.ResourceProvider {
		return false, nil, nil
	}
	cfg, err := r.store.LoadAll()
	if err != nil {
		return false, nil, err
	}
	if def, ok := cfg.ProviderDefs[id]; !ok || !isACPProviderDef(def) {
		return false, nil, nil
	}
	return true, cfg, nil
}

func respondConfigGraphPatch(w http.ResponseWriter, resp configgraph.PatchResponse) {
	switch resp.Result {
	case configgraph.ResultRevisionConflict:
		respondJSON(w, http.StatusConflict, resp)
	case configgraph.ResultValidationRejected, configgraph.ResultRuntimeRejected, configgraph.ResultDraftRejected:
		respondJSON(w, http.StatusBadRequest, resp)
	default:
		respondJSON(w, http.StatusOK, resp)
	}
}

func parseResourceKind(value string) (configgraph.ResourceKind, bool) {
	kind := configgraph.ResourceKind(value)
	for _, def := range configgraph.ResourceDefinitions() {
		if def.Kind == string(kind) {
			return kind, true
		}
	}
	return "", false
}

func (r *Router) rejectCreateConflict(kind configgraph.ResourceKind, id, baseRevision string) (configgraph.PatchResponse, bool) {
	revision, err := r.store.CurrentRevision()
	if err != nil {
		return configgraph.PatchResponse{}, false
	}
	if baseRevision != "" && baseRevision == revision {
		return configgraph.PatchResponse{}, false
	}
	return configgraph.PatchResponse{
		Result:   configgraph.ResultRevisionConflict,
		Revision: revision,
		Errors: []configgraph.FieldError{
			{
				ResourceKind: kind,
				ResourceID:   id,
				Code:         "revisionConflict",
				Message:      fmt.Sprintf("base revision %q does not match current revision %q", baseRevision, revision),
			},
		},
	}, true
}

func deleteBaseRevision(req *http.Request) (string, error) {
	baseRevision := req.URL.Query().Get("baseRevision")
	if baseRevision != "" {
		return baseRevision, nil
	}
	if req.ContentLength == 0 {
		return "", nil
	}

	var body deleteConfigResourceRequest
	if err := decodeStrictJSON(req, &body); err != nil {
		return "", err
	}
	return body.BaseRevision, nil
}

func decodeStrictJSON(req *http.Request, dst any) error {
	dec := json.NewDecoder(req.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing struct{}
	if err := dec.Decode(&trailing); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	return errors.New("unexpected trailing JSON")
}
