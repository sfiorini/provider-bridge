package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"providerbridge/internal/config"
	"providerbridge/internal/protocol/anthropic"
	"providerbridge/internal/service/store"
)

// ---- Providers ----

// GET /providers
func (r *Router) handleListProviders(w http.ResponseWriter, req *http.Request) {
	p := parsePagination(req)

	cfg := r.runtime.Current()
	providerKeys := make([]string, 0, len(cfg.Config.ProviderDefs))
	for key := range cfg.Config.ProviderDefs {
		providerKeys = append(providerKeys, key)
	}
	sortStrings(providerKeys)

	total := len(providerKeys)

	sliceEnd := p.Offset + p.Limit
	if p.Offset > len(providerKeys) {
		p.Offset = len(providerKeys)
	}
	if sliceEnd > len(providerKeys) {
		sliceEnd = len(providerKeys)
	}
	page := providerKeys[p.Offset:sliceEnd]

	type providerItem struct {
		Key          string `json:"key"`
		Protocol     string `json:"protocol"`
		OfferCount   int    `json:"offer_count"`
		BaseURL      string `json:"base_url"`
		HealthStatus string `json:"health_status"`
	}

	items := make([]providerItem, 0, len(page))
	for _, key := range page {
		def := cfg.Config.ProviderDefs[key]
		items = append(items, providerItem{
			Key:          key,
			Protocol:     def.Protocol,
			OfferCount:   len(def.Offers),
			BaseURL:      def.BaseURL,
			HealthStatus: "unknown",
		})
	}

	respondJSON(w, http.StatusOK, paginatedResponse{
		Data:   items,
		Total:  total,
		Limit:  p.Limit,
		Offset: p.Offset,
	})
}

// GET /providers/{key}
func (r *Router) handleGetProvider(w http.ResponseWriter, req *http.Request) {
	key := req.PathValue("key")
	if key == "" {
		respondError(w, http.StatusBadRequest, "invalid_key", "invalid provider key")
		return
	}

	cfg := r.runtime.Current()
	def, ok := cfg.Config.ProviderDefs[key]
	if !ok {
		respondError(w, http.StatusNotFound, "not_found", fmt.Sprintf("provider %q does not exist", key))
		return
	}

	type offerItem struct {
		Model        string  `json:"model"`
		UpstreamName string  `json:"upstream_name,omitempty"`
		Priority     int     `json:"priority"`
		InputPrice   float64 `json:"input_price"`
		OutputPrice  float64 `json:"output_price"`
		CacheWrite   float64 `json:"cache_write"`
		CacheRead    float64 `json:"cache_read"`
	}

	offers := make([]offerItem, 0, len(def.Offers))
	for _, offer := range def.Offers {
		offers = append(offers, offerItem{
			Model:        offer.Model,
			UpstreamName: offer.UpstreamName,
			Priority:     offer.Priority,
			InputPrice:   offer.Pricing.InputPrice,
			OutputPrice:  offer.Pricing.OutputPrice,
			CacheWrite:   offer.Pricing.CacheWritePrice,
			CacheRead:    offer.Pricing.CacheReadPrice,
		})
	}

	resp := map[string]any{
		"key":                 key,
		"base_url":            def.BaseURL,
		"api_key":             maskAPIKey(def.APIKey),
		"version":             def.Version,
		"protocol":            def.Protocol,
		"user_agent":          def.UserAgent,
		"offers":              offers,
		"offer_count":         len(offers),
		"web_search":          string(def.WebSearchSupport),
		"web_search_max_uses": def.WebSearchMaxUses,
	}

	respondJSON(w, http.StatusOK, resp)
}

// PUT and PATCH /providers/{key}
func (r *Router) handleUpsertProvider(w http.ResponseWriter, req *http.Request) {
	key := req.PathValue("key")
	if key == "" {
		respondError(w, http.StatusBadRequest, "invalid_key", "invalid provider key")
		return
	}

	var body struct {
		BaseURL   string  `json:"base_url"`
		APIKey    *string `json:"api_key"`
		Version   string  `json:"version"`
		Protocol  string  `json:"protocol"`
		UserAgent string  `json:"user_agent"`
	}

	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid_json", "invalid JSON body")
		return
	}

	cfg, revision, err := r.persistedStageBase()
	if err != nil {
		respondStageError(w, err)
		return
	}
	def, exists := cfg.ProviderDefs[key]

	effectiveKey, err := r.effectiveProviderAPIKey(def, key)
	if err != nil {
		respondStageError(w, err)
		return
	}

	apiKey := ""
	apiKeyMasked := false
	if body.APIKey != nil {
		apiKey = *body.APIKey
		apiKeyMasked = isMaskedSecret(apiKey, effectiveKey)
	}

	action := "update"
	if !exists {
		action = "create"
		if apiKeyMasked {
			respondError(w, http.StatusBadRequest, "validation_error", "a masked api_key cannot create a provider")
			return
		}
		if req.Method == http.MethodPut {
			if body.BaseURL == "" {
				respondError(w, http.StatusBadRequest, "validation_error", "base_url must not be empty")
				return
			}
			if apiKey == "" {
				respondError(w, http.StatusBadRequest, "validation_error", "api_key must not be empty")
				return
			}
			if body.Protocol == "" {
				body.Protocol = "anthropic"
			}
		}
	}

	// Stage only the fields the request carries (and only a real new secret):
	// apply writes just the presence-bearing fields, so rebuilding the omitted
	// ones from the persisted row would revert an edit staged at the same
	// revision - including a secret rotation a masked placeholder must keep.
	after := map[string]any{}
	if body.BaseURL != "" {
		after["base_url"] = body.BaseURL
	}
	if body.APIKey != nil && !apiKeyMasked {
		after["api_key"] = apiKey
	}
	if body.Version != "" {
		after["version"] = body.Version
	}
	if body.Protocol != "" {
		after["protocol"] = body.Protocol
	}
	if body.UserAgent != "" {
		after["user_agent"] = body.UserAgent
	}

	afterJSON, _ := json.Marshal(after)

	chID, err := r.store.StageChange(store.ChangeRow{ExpectedRevision: revision,
		Action:    action,
		Resource:  "provider",
		TargetKey: key,
		After:     string(afterJSON),
	})
	if err != nil {
		respondStageError(w, err)
		return
	}

	respondJSON(w, http.StatusAccepted, map[string]any{
		"change_id": chID,
		"status":    "pending",
		"message":   "changes staged; call POST /changes/apply to apply",
	})
}

// DELETE /providers/{key}
func (r *Router) handleDeleteProvider(w http.ResponseWriter, req *http.Request) {
	key := req.PathValue("key")
	if key == "" {
		respondError(w, http.StatusBadRequest, "invalid_key", "invalid provider key")
		return
	}

	cfg := r.runtime.Current()
	if _, ok := cfg.Config.ProviderDefs[key]; !ok {
		respondError(w, http.StatusNotFound, "not_found", fmt.Sprintf("provider %q does not exist", key))
		return
	}

	chID, err := r.store.StageChange(store.ChangeRow{
		Action:    "delete",
		Resource:  "provider",
		TargetKey: key,
	})
	if err != nil {
		respondError(w, http.StatusInternalServerError, "stage_error", fmt.Sprintf("failed to stage deletion: %v", err))
		return
	}

	respondJSON(w, http.StatusAccepted, map[string]any{
		"change_id": chID,
		"status":    "pending",
		"message":   "delete staged; call POST /changes/apply to apply",
	})
}

// POST /providers/{key}/test
func (r *Router) handleTestProvider(w http.ResponseWriter, req *http.Request) {
	key := req.PathValue("key")
	if key == "" {
		respondError(w, http.StatusBadRequest, "invalid_key", "invalid provider key")
		return
	}

	cfg := r.runtime.Current()
	def, ok := cfg.Config.ProviderDefs[key]
	if !ok {
		respondError(w, http.StatusNotFound, "not_found", fmt.Sprintf("provider %q does not exist", key))
		return
	}

	// ACP providers have no HTTP upstream: the legacy test would build an
	// Anthropic client from their empty base URL and API key and report a
	// misleading failure. Point the caller at the runner probe instead.
	if def.Protocol == config.ProtocolACP {
		respondError(w, http.StatusBadRequest, "acp_provider_unsupported",
			fmt.Sprintf("provider %q uses the ACP protocol; test it with POST /acp/runners/{runner}/probe", key))
		return
	}

	// Probe with the provider's ACTIVE key from the manager, not the raw
	// def.APIKey (which may be a comma-separated multi-key list).
	apiKey := def.APIKey
	if cfg.ProviderMgr != nil {
		if active := cfg.ProviderMgr.ProviderAPIKey(key); active != "" {
			apiKey = active
		}
	}

	probe := anthropic.MessageRequest{
		Model:     "claude-3-haiku-20240307",
		MaxTokens: 1,
		Messages: []anthropic.Message{
			{Role: "user", Content: []anthropic.ContentBlock{{Type: "text", Text: "hi"}}},
		},
	}

	client := anthropic.NewClient(anthropic.ClientConfig{
		BaseURL: def.BaseURL,
		APIKey:  apiKey,
		Version: def.Version,
	})

	ctx, cancel := context.WithTimeout(req.Context(), 5*time.Second)
	defer cancel()

	start := time.Now()
	_, err := client.CreateMessage(ctx, probe)
	duration := time.Since(start)

	result := map[string]any{
		"provider":  key,
		"base_url":  def.BaseURL,
		"duration":  duration.String(),
		"timestamp": time.Now().UTC().Format(time.RFC3339),
	}

	if err != nil {
		result["success"] = false
		result["error"] = err.Error()
		respondJSON(w, http.StatusOK, result)
		return
	}

	result["success"] = true
	respondJSON(w, http.StatusOK, result)
}
