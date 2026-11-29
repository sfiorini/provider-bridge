package api

import (
	"encoding/json"
	"fmt"
	"net/http"

	"providerbridge/internal/config"
	"providerbridge/internal/service/store"
)

// ---- Offers ----

// POST /providers/{key}/offers
func (r *Router) handleCreateOffer(w http.ResponseWriter, req *http.Request) {
	providerKey := req.PathValue("key")
	if providerKey == "" {
		respondError(w, http.StatusBadRequest, "invalid_key", "invalid provider key")
		return
	}

	var body struct {
		Model        string  `json:"model"`
		UpstreamName string  `json:"upstream_name"`
		Priority     int     `json:"priority"`
		InputPrice   float64 `json:"input_price"`
		OutputPrice  float64 `json:"output_price"`
		CacheWrite   float64 `json:"cache_write"`
		CacheRead    float64 `json:"cache_read"`
	}

	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid_json", "invalid JSON body")
		return
	}
	if body.Model == "" {
		respondError(w, http.StatusBadRequest, "validation_error", "model must not be empty")
		return
	}

	afterJSON, _ := json.Marshal(map[string]any{
		"provider_key":  providerKey,
		"model_slug":    body.Model,
		"upstream_name": body.UpstreamName,
		"priority":      body.Priority,
		"input_price":   body.InputPrice,
		"output_price":  body.OutputPrice,
		"cache_write":   body.CacheWrite,
		"cache_read":    body.CacheRead,
	})

	// An offer staged on an ACP provider changes ACP-managed state: it
	// fails closed without a configured management token and stages under
	// the ACP lifecycle lock, so the apply classification can never miss
	// the row.
	chID, ok := r.stageOfferChangeUnderACPLock(w, providerKey, func() (int64, error) {
		return r.store.StageChange(store.ChangeRow{
			Action:    "create",
			Resource:  "offer",
			TargetKey: providerKey + "/" + body.Model,
			After:     string(afterJSON),
		})
	})
	if !ok {
		return
	}

	respondJSON(w, http.StatusAccepted, map[string]any{
		"change_id": chID,
		"status":    "pending",
	})
}

// stageOfferChangeUnderACPLock runs one offer staging write, enforcing the
// ACP management authentication rule and the ACP lifecycle lock when the
// target provider is (or becomes) an ACP provider. It reports whether the
// request was staged (ok) or fully handled by an error response. A staging
// error is surfaced to the caller through respondStageError semantics.

// PATCH /providers/{key}/offers/{model}
func (r *Router) handleUpdateOffer(w http.ResponseWriter, req *http.Request) {
	providerKey := req.PathValue("key")
	modelSlug := req.PathValue("model")
	if providerKey == "" || modelSlug == "" {
		respondError(w, http.StatusBadRequest, "invalid_path", "invalid path format")
		return
	}

	// Use pointer types for numeric and optional string fields so that
	// zero-value vs. unset can be distinguished (P1-7).
	var body struct {
		UpstreamName *string  `json:"upstream_name"`
		Priority     *int     `json:"priority"`
		InputPrice   *float64 `json:"input_price"`
		OutputPrice  *float64 `json:"output_price"`
		CacheWrite   *float64 `json:"cache_write"`
		CacheRead    *float64 `json:"cache_read"`
	}

	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid_json", "invalid JSON body")
		return
	}

	// Read the persisted revision for the CAS precondition and the persisted
	// row only to tell create from update. Omitted fields are NOT reconstructed
	// from it: apply writes just the fields present in the staged after payload,
	// so rebuilding a full row here would silently restore values another edit
	// staged at the same revision already changed.
	cfg, revision, err := r.persistedStageBase()
	if err != nil {
		respondStageError(w, err)
		return
	}
	currentOffer := findOffer(*cfg, providerKey, modelSlug)

	after := map[string]any{
		"provider_key": providerKey,
		"model_slug":   modelSlug,
	}

	if body.UpstreamName != nil {
		after["upstream_name"] = *body.UpstreamName
	}
	if body.Priority != nil {
		after["priority"] = *body.Priority
	}
	if body.InputPrice != nil {
		after["input_price"] = *body.InputPrice
	}
	if body.OutputPrice != nil {
		after["output_price"] = *body.OutputPrice
	}
	if body.CacheWrite != nil {
		after["cache_write"] = *body.CacheWrite
	}
	if body.CacheRead != nil {
		after["cache_read"] = *body.CacheRead
	}

	afterJSON, _ := json.Marshal(after)

	action := "update"
	if currentOffer == nil {
		action = "create"
	}

	// An offer staged on an ACP provider changes ACP-managed state: fail
	// closed without a management token, stage under the ACP lifecycle lock.
	chID, ok := r.stageOfferChangeUnderACPLock(w, providerKey, func() (int64, error) {
		return r.store.StageChange(store.ChangeRow{ExpectedRevision: revision,
			Action:    action,
			Resource:  "offer",
			TargetKey: providerKey + "/" + modelSlug,
			After:     string(afterJSON),
		})
	})
	if !ok {
		return
	}

	respondJSON(w, http.StatusAccepted, map[string]any{
		"change_id": chID,
		"status":    "pending",
	})
}

// DELETE /providers/{key}/offers/{model}
func (r *Router) handleDeleteOffer(w http.ResponseWriter, req *http.Request) {
	providerKey := req.PathValue("key")
	modelSlug := req.PathValue("model")
	if providerKey == "" || modelSlug == "" {
		respondError(w, http.StatusBadRequest, "invalid_path", "invalid path format")
		return
	}

	beforeJSON, _ := json.Marshal(map[string]any{
		"provider_key": providerKey,
		"model_slug":   modelSlug,
	})

	// An offer deleted from an ACP provider changes ACP-managed state: fail
	// closed without a management token, stage under the ACP lifecycle lock.
	chID, ok := r.stageOfferChangeUnderACPLock(w, providerKey, func() (int64, error) {
		return r.store.StageChange(store.ChangeRow{
			Action:    "delete",
			Resource:  "offer",
			TargetKey: providerKey + "/" + modelSlug,
			Before:    string(beforeJSON),
		})
	})
	if !ok {
		return
	}

	respondJSON(w, http.StatusAccepted, map[string]any{
		"change_id": chID,
		"status":    "pending",
	})
}

// stageOfferChangeUnderACPLock runs one offer staging write, enforcing the
// ACP management authentication rule and the ACP lifecycle lock when the
// target provider is an ACP provider. It reports (changeID, staged); when
// staged is false the request was fully answered by an error response.
func (r *Router) stageOfferChangeUnderACPLock(w http.ResponseWriter, providerKey string, stage func() (int64, error)) (int64, bool) {
	cfg, err := r.store.LoadAll()
	if err != nil {
		respondError(w, http.StatusInternalServerError, "stage_error", fmt.Sprintf("failed to read the current config: %v", err))
		return 0, false
	}
	def, exists := cfg.ProviderDefs[providerKey]
	if !exists || !isACPProviderDef(def) {
		// Not an ACP provider: the ordinary staging path applies.
		chID, err := stage()
		if err != nil {
			respondStageError(w, err)
			return 0, false
		}
		return chID, true
	}
	if !r.requireACPManagementAuth(w) {
		return 0, false
	}
	r.acpMu.Lock()
	defer r.acpMu.Unlock()
	chID, err := stage()
	if err != nil {
		respondStageError(w, err)
		return 0, false
	}
	return chID, true
}

// findOffer looks up an OfferEntry in the current config for the given provider+model.
func findOffer(cfg config.Config, providerKey, modelSlug string) *config.OfferEntry {
	def, ok := cfg.ProviderDefs[providerKey]
	if !ok {
		return nil
	}
	for i := range def.Offers {
		if def.Offers[i].Model == modelSlug {
			return &def.Offers[i]
		}
	}
	return nil
}
