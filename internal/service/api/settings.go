package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"providerbridge/internal/config"
	"providerbridge/internal/service/store"
)

// ---- Settings ----

// GET /defaults
func (r *Router) handleGetDefaults(w http.ResponseWriter, req *http.Request) {
	cfg := r.runtime.Current()

	resp := map[string]any{
		"model":         cfg.Config.Defaults.Model,
		"max_tokens":    cfg.Config.Defaults.MaxTokens,
		"system_prompt": cfg.Config.Defaults.SystemPrompt,
	}

	respondJSON(w, http.StatusOK, resp)
}

// PUT /defaults
func (r *Router) handlePutDefaults(w http.ResponseWriter, req *http.Request) {
	var body struct {
		Model        string `json:"model"`
		MaxTokens    int    `json:"max_tokens"`
		SystemPrompt string `json:"system_prompt"`
	}

	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid_json", "invalid JSON body")
		return
	}

	defaultsJSON, _ := json.Marshal(map[string]any{
		"model":         body.Model,
		"max_tokens":    body.MaxTokens,
		"system_prompt": body.SystemPrompt,
	})

	chID, err := r.store.StageChange(store.ChangeRow{
		Action:    "update",
		Resource:  "setting",
		TargetKey: "defaults",
		After:     string(defaultsJSON),
	})
	if err != nil {
		respondError(w, http.StatusInternalServerError, "stage_error", fmt.Sprintf("failed to stage change: %v", err))
		return
	}

	respondJSON(w, http.StatusAccepted, map[string]any{
		"change_id": chID,
		"status":    "pending",
	})
}

// GET /web-search
func (r *Router) handleGetWebSearch(w http.ResponseWriter, req *http.Request) {
	cfg := r.runtime.Current()

	resp := map[string]any{
		"support":           string(cfg.Config.WebSearchSupport),
		"max_uses":          cfg.Config.WebSearchMaxUses,
		"tavily_api_key":    maskAPIKey(cfg.Config.TavilyAPIKey),
		"firecrawl_api_key": maskAPIKey(cfg.Config.FirecrawlAPIKey),
		"search_max_rounds": cfg.Config.SearchMaxRounds,
	}

	respondJSON(w, http.StatusOK, resp)
}

// PUT /web-search
func (r *Router) handlePutWebSearch(w http.ResponseWriter, req *http.Request) {
	var body struct {
		Support         string `json:"support"`
		MaxUses         int    `json:"max_uses"`
		TavilyAPIKey    string `json:"tavily_api_key"`
		FirecrawlAPIKey string `json:"firecrawl_api_key"`
		SearchMaxRounds int    `json:"search_max_rounds"`
	}

	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid_json", "invalid JSON body")
		return
	}

	// A masked secret means "unchanged", so it must resolve against the value
	// the pending changes will produce - not the stale persisted row, which
	// would revert a rotation another edit staged at the same revision.
	cfg, revision, err := r.persistedStageBase()
	if err != nil {
		respondStageError(w, err)
		return
	}
	effectiveTavily, effectiveFirecrawl, err := r.effectiveWebSearchSecrets(*cfg)
	if err != nil {
		respondStageError(w, err)
		return
	}
	tavilyKey := body.TavilyAPIKey
	if isMaskedSecret(tavilyKey, effectiveTavily) {
		tavilyKey = effectiveTavily
	}
	firecrawlKey := body.FirecrawlAPIKey
	if isMaskedSecret(firecrawlKey, effectiveFirecrawl) {
		firecrawlKey = effectiveFirecrawl
	}

	wsJSON, _ := json.Marshal(map[string]any{
		"support":           body.Support,
		"max_uses":          body.MaxUses,
		"tavily_api_key":    tavilyKey,
		"firecrawl_api_key": firecrawlKey,
		"search_max_rounds": body.SearchMaxRounds,
	})

	chID, err := r.store.StageChange(store.ChangeRow{ExpectedRevision: revision,
		Action:    "update",
		Resource:  "setting",
		TargetKey: "web_search",
		After:     string(wsJSON),
	})
	if err != nil {
		respondStageError(w, err)
		return
	}

	respondJSON(w, http.StatusAccepted, map[string]any{
		"change_id": chID,
		"status":    "pending",
	})
}

// GET /extensions
func (r *Router) handleListExtensions(w http.ResponseWriter, req *http.Request) {
	if r.registry == nil {
		respondJSON(w, http.StatusOK, []any{})
		return
	}

	names := r.registry.Plugins()
	respondJSON(w, http.StatusOK, names)
}

// GET /extensions/{name}
func (r *Router) handleGetExtension(w http.ResponseWriter, req *http.Request) {
	name := req.PathValue("name")
	if name == "" {
		respondError(w, http.StatusBadRequest, "invalid_name", "invalid extension name")
		return
	}

	if r.registry == nil {
		respondError(w, http.StatusNotFound, "not_found", fmt.Sprintf("extension %q does not exist", name))
		return
	}

	ext := r.registry.Plugin(name)
	if ext == nil {
		respondError(w, http.StatusNotFound, "not_found", fmt.Sprintf("extension %q does not exist", name))
		return
	}

	respondJSON(w, http.StatusOK, ext)
}

// PUT /extensions/{name}
func (r *Router) handlePutExtension(w http.ResponseWriter, req *http.Request) {
	name := req.PathValue("name")
	if name == "" {
		respondError(w, http.StatusBadRequest, "invalid_name", "invalid extension name")
		return
	}

	var body map[string]any
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid_json", "invalid JSON body")
		return
	}

	extJSON, _ := json.Marshal(body)

	chID, err := r.store.StageChange(store.ChangeRow{
		Action:    "update",
		Resource:  "setting",
		TargetKey: "extensions",
		After:     `{"` + name + `":` + string(extJSON) + `}`,
	})
	if err != nil {
		respondError(w, http.StatusInternalServerError, "stage_error", fmt.Sprintf("failed to stage change: %v", err))
		return
	}

	respondJSON(w, http.StatusAccepted, map[string]any{
		"change_id": chID,
		"status":    "pending",
	})
}

// ---- Config ----

// GET /config/effective
func (r *Router) handleGetConfigEffective(w http.ResponseWriter, req *http.Request) {
	cfg := r.runtime.Current()
	fc := cfg.Config.ToFileConfig()
	maskFileConfigSecrets(&fc)
	respondJSON(w, http.StatusOK, fc)
}

// GET /config/export
func (r *Router) handleGetConfigExport(w http.ResponseWriter, req *http.Request) {
	includeSecrets := req.URL.Query().Get("include_secrets") == "true"

	// Require explicit X-Confirm-Secrets header for plaintext secret export.
	if includeSecrets && req.Header.Get("X-Confirm-Secrets") != "true" {
		respondError(w, http.StatusBadRequest, "confirmation_required", "exporting secrets requires the X-Confirm-Secrets: true header")
		return
	}

	yamlBytes, err := r.store.ExportYAML(includeSecrets)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "export_error", fmt.Sprintf("export failed: %v", err))
		return
	}

	w.Header().Set("Content-Type", "application/x-yaml")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=providerbridge-config-%s.yml", time.Now().Format("20060102-150405")))
	w.Write(yamlBytes)
}

// POST /config/import
func (r *Router) handlePostConfigImport(w http.ResponseWriter, req *http.Request) {
	var body struct {
		YAML string `json:"yaml"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid_json", "invalid JSON body")
		return
	}
	if body.YAML == "" {
		respondError(w, http.StatusBadRequest, "validation_error", "yaml must not be empty")
		return
	}

	// Parse the YAML via LoadFromYAML which validates and returns a full Config.
	var opts config.LoadOptions
	if r.registry != nil {
		opts.ExtensionSpecs = r.registry.ConfigSpecs()
	}
	cfg, err := config.LoadFromYAMLWithOptions([]byte(body.YAML), opts)
	if err != nil {
		respondError(w, http.StatusBadRequest, "parse_error", fmt.Sprintf("failed to parse YAML: %v", err))
		return
	}

	// An import that carries ACP providers must meet the ACP management
	// authentication rule before anything is staged; the apply path enforces
	// the same rule again when the staged rows commit.
	if importTouchesACP(cfg) && !r.requireACPManagementAuth(w) {
		return
	}

	// An import document is often a masked export: its secret fields hold the
	// mask placeholders the management API emits ("/config/export" without
	// include_secrets) rather than credentials. Resolve them against what the
	// store already holds so a backup round trip can never persist a mask as a
	// live secret.
	persisted, err := r.store.LoadAll()
	if err != nil {
		respondError(w, http.StatusInternalServerError, "load_error", fmt.Sprintf("failed to read the current config: %v", err))
		return
	}
	effectiveTavily, effectiveFirecrawl, err := r.effectiveWebSearchSecrets(*persisted)
	if err != nil {
		respondStageError(w, err)
		return
	}

	// Create pending changes from the parsed config so that POST /changes/apply can apply them.
	var staged []store.ChangeRow

	// The ACP reference is stored in its file-config (snake_case) form: the
	// staged row is written verbatim into the providers.acp column and read
	// back through the same JSON shape.
	fileCfg := cfg.ToFileConfig()

	for key, def := range cfg.ProviderDefs {
		apiKey := def.APIKey
		if looksMaskedSecret(apiKey) {
			// A masked credential only means "keep the stored secret", which
			// requires a provider that already exists.
			existing, exists := persisted.ProviderDefs[key]
			if !exists {
				respondError(w, http.StatusBadRequest, "validation_error", fmt.Sprintf("provider %q is new and its api_key is masked; import the real api_key to create it", key))
				return
			}
			effectiveKey, keyErr := r.effectiveProviderAPIKey(existing, key)
			if keyErr != nil {
				respondStageError(w, keyErr)
				return
			}
			if effectiveKey == "" {
				respondError(w, http.StatusBadRequest, "validation_error", fmt.Sprintf("provider %q has a masked api_key and no stored credential to keep; import the real api_key", key))
				return
			}
			apiKey = effectiveKey
		}

		afterJSON, _ := json.Marshal(map[string]any{
			"managed":        def.Managed,
			"allowed_offers": def.AllowedOffers,
			"base_url":       def.BaseURL,
			"api_key":        apiKey,
			"version":        def.Version,
			"protocol":       def.Protocol,
			"user_agent":     def.UserAgent,
			"acp":            fileCfg.Providers[key].ACP,
		})
		staged = append(staged, store.ChangeRow{
			Action:    "create",
			Resource:  "provider",
			TargetKey: key,
			After:     string(afterJSON),
		})

		// Stage offers for each provider.
		for _, offer := range def.Offers {
			offerJSON, _ := json.Marshal(map[string]any{
				"provider_key":  key,
				"model_slug":    offer.Model,
				"upstream_name": offer.UpstreamName,
				"enabled":       !offer.Disabled,
				"priority":      offer.Priority,
				"input_price":   offer.Pricing.InputPrice,
				"output_price":  offer.Pricing.OutputPrice,
				"cache_write":   offer.Pricing.CacheWritePrice,
				"cache_read":    offer.Pricing.CacheReadPrice,
			})
			staged = append(staged, store.ChangeRow{
				Action:    "create",
				Resource:  "offer",
				TargetKey: key + "/" + offer.Model,
				After:     string(offerJSON),
			})
		}
	}

	fileConfig := cfg.ToFileConfig()
	for slug, def := range fileConfig.Models {
		metaJSON, _ := json.Marshal(def)
		afterJSON, _ := json.Marshal(map[string]any{
			"metadata": string(metaJSON),
		})
		staged = append(staged, store.ChangeRow{
			Action:    "create",
			Resource:  "model",
			TargetKey: slug,
			After:     string(afterJSON),
		})
	}

	for alias, route := range fileConfig.Routes {
		afterJSON, _ := json.Marshal(map[string]any{
			"members":        route.Members,
			"model_slug":     route.Model,
			"provider_key":   route.Provider,
			"display_name":   route.DisplayName,
			"context_window": route.ContextWindow,
		})
		staged = append(staged, store.ChangeRow{
			Action:    "create",
			Resource:  "route",
			TargetKey: alias,
			After:     string(afterJSON),
		})
	}

	// Stage defaults if set.
	if cfg.Defaults.Model != "" || cfg.Defaults.MaxTokens > 0 || cfg.Defaults.SystemPrompt != "" {
		defaultsJSON, _ := json.Marshal(map[string]any{
			"model":         cfg.Defaults.Model,
			"max_tokens":    cfg.Defaults.MaxTokens,
			"system_prompt": cfg.Defaults.SystemPrompt,
		})
		staged = append(staged, store.ChangeRow{
			Action:    "update",
			Resource:  "setting",
			TargetKey: "defaults",
			After:     string(defaultsJSON),
		})
	}

	// Stage web_search if set. Masked search keys mean "unchanged", so they
	// resolve to the value the pending changes will produce.
	if cfg.WebSearchSupport != "" || cfg.TavilyAPIKey != "" || cfg.FirecrawlAPIKey != "" {
		tavilyKey := cfg.TavilyAPIKey
		if looksMaskedSecret(tavilyKey) {
			tavilyKey = effectiveTavily
		}
		firecrawlKey := cfg.FirecrawlAPIKey
		if looksMaskedSecret(firecrawlKey) {
			firecrawlKey = effectiveFirecrawl
		}
		wsJSON, _ := json.Marshal(map[string]any{
			"support":           string(cfg.WebSearchSupport),
			"max_uses":          cfg.WebSearchMaxUses,
			"tavily_api_key":    tavilyKey,
			"firecrawl_api_key": firecrawlKey,
			"search_max_rounds": cfg.SearchMaxRounds,
		})
		staged = append(staged, store.ChangeRow{
			Action:    "update",
			Resource:  "setting",
			TargetKey: "web_search",
			After:     string(wsJSON),
		})
	}

	ids, err := r.stageImportUnderACPLock(&cfg, staged)
	if err != nil {
		if errors.Is(err, store.ErrRevisionConflict) {
			respondError(w, http.StatusConflict, "revision_conflict", err.Error())
			return
		}
		respondError(w, http.StatusInternalServerError, "stage_error", err.Error())
		return
	}
	changes := make([]map[string]any, 0, len(ids))
	for i, id := range ids {
		ch := staged[i]
		changes = append(changes, map[string]any{"change_id": id, "resource": ch.Resource, "target": ch.TargetKey})
	}
	respondJSON(w, http.StatusOK, map[string]any{
		"changes": changes,
		"count":   len(changes),
		"message": fmt.Sprintf("config validated; %d pending changes created, call POST /changes/apply to apply", len(changes)),
	})
}

// stageImportUnderACPLock writes one import's staged rows. An import that
// carries ACP providers stages under the ACP lifecycle lock: the apply
// handler classifies the pending set under the same lock, so a staged
// import can never slip an ACP-changing row past that classification while
// an apply is in flight.
func (r *Router) stageImportUnderACPLock(cfg *config.Config, staged []store.ChangeRow) ([]int64, error) {
	if importTouchesACP(*cfg) {
		r.acpMu.Lock()
		defer r.acpMu.Unlock()
	}
	return r.store.StageChanges(context.Background(), staged)
}

// POST /config/validate
func (r *Router) handlePostConfigValidate(w http.ResponseWriter, req *http.Request) {
	var body struct {
		ConfigJSON string `json:"config"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid_json", "invalid JSON body")
		return
	}
	if body.ConfigJSON == "" {
		respondError(w, http.StatusBadRequest, "validation_error", "config must not be empty")
		return
	}

	_, err := config.LoadFromYAML([]byte(body.ConfigJSON))
	if err != nil {
		respondJSON(w, http.StatusOK, map[string]any{
			"valid":  false,
			"errors": []string{err.Error()},
		})
		return
	}

	respondJSON(w, http.StatusOK, map[string]any{
		"valid": true,
	})
}

// ---- Changes ----

// GET /changes
func (r *Router) handleListChanges(w http.ResponseWriter, req *http.Request) {
	if r.store == nil {
		respondJSON(w, http.StatusOK, []store.ChangeRow{})
		return
	}
	changes, err := r.store.ListPendingChanges()
	if err != nil {
		respondError(w, http.StatusInternalServerError, "list_error", fmt.Sprintf("failed to list changes: %v", err))
		return
	}

	respondJSON(w, http.StatusOK, changes)
}

// POST /changes/apply
func (r *Router) handlePostChangesApply(w http.ResponseWriter, req *http.Request) {
	// Applying staged changes that touch an ACP provider or its offers
	// shares the ACP lifecycle boundary: fail closed without a configured
	// management token, and classification, graph commit and the revocation
	// follow-up all run under the ACP lifecycle lock, serialized against
	// enrollment, rotation, revocation, reconcile and the other
	// ACP-changing surfaces. The revocation intent (with its recoverable
	// runner transport) is recorded inside the store transaction by the
	// graph-commit hook; the follow-up only retries what it recorded.
	r.acpMu.Lock()
	touchesACP, err := r.pendingChangesTouchACP()
	if err != nil {
		r.acpMu.Unlock()
		respondError(w, http.StatusInternalServerError, "apply_error", fmt.Sprintf("failed to inspect pending changes: %v", err))
		return
	}
	if touchesACP {
		if !r.requireACPManagementAuth(w) {
			r.acpMu.Unlock()
			return
		}
	}
	err = r.configGraphService().ApplyPending(req.Context())
	if err == nil && touchesACP {
		r.retryPendingACPRevocationsNow(req.Context())
	}
	r.acpMu.Unlock()
	if errors.Is(err, store.ErrRevisionConflict) {
		respondError(w, http.StatusConflict, "revisionConflict", err.Error())
		return
	}
	if err != nil {
		respondError(w, http.StatusInternalServerError, "apply_error", fmt.Sprintf("failed to apply changes: %v", err))
		return
	}

	respondJSON(w, http.StatusOK, map[string]any{
		"status":  "success",
		"message": "changes applied",
	})
}

// POST /changes/discard
func (r *Router) handlePostChangesDiscard(w http.ResponseWriter, req *http.Request) {
	if err := r.store.DiscardPendingChanges(); err != nil {
		respondError(w, http.StatusInternalServerError, "discard_error", fmt.Sprintf("failed to discard changes: %v", err))
		return
	}

	respondJSON(w, http.StatusOK, map[string]any{
		"status":  "success",
		"message": "changes discarded",
	})
}

// looksMaskedSecret reports whether value is one of the placeholder shapes the
// management API emits in place of a secret: the config graph's exact
// "******" literal, the short-key "****" form, or maskAPIKey's partial
// "abcd****wxyz" form. A client echoing a GET response or a masked export sends
// one of these where a credential belongs, so it must never be stageable or
// storable as a credential.
func looksMaskedSecret(value string) bool {
	switch value {
	case maskedSecretLiteral, "****":
		return true
	}
	if len(value) <= 8 || value[4:8] != "****" {
		return false
	}
	return !strings.Contains(value[:4], "*") && !strings.Contains(value[8:], "*")
}

// persistedStageBase reads the revision first so a commit during or after
// LoadAll invalidates the derived change at insertion.
func (r *Router) persistedStageBase() (*config.Config, string, error) {
	revision, err := r.store.CurrentRevision()
	if err != nil {
		return nil, "", err
	}
	cfg, err := r.store.LoadAll()
	return cfg, revision, err
}

func respondStageError(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrRevisionConflict) {
		respondError(w, http.StatusConflict, "revision_conflict", err.Error())
		return
	}
	respondError(w, http.StatusInternalServerError, "stage_error", fmt.Sprintf("failed to stage change: %v", err))
}
