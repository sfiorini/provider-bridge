package api

import (
	"encoding/json"

	"providerbridge/internal/config"
)

// maskedSecretLiteral is the exact placeholder the config graph uses for a
// masked secret field.
const maskedSecretLiteral = "******"

// pendingStageFields folds the still-pending staged changes for one resource
// into a single field map, in staging order. A read-modify-write edit uses it
// to resolve a value a previous edit already staged instead of the stale
// persisted row, so two partial edits staged at the same revision compose.
//
// The projection is a best-effort read: staging is not atomic with it, so a
// caller must only use it for values it cannot stage per field (masked
// secrets, wholesale-replaced settings). Field-level intent is staged
// directly and needs no projection.
func (r *Router) pendingStageFields(resource, targetKey string) (map[string]any, error) {
	fields := map[string]any{}
	if r.store == nil {
		return fields, nil
	}
	pending, err := r.store.ListPendingChanges()
	if err != nil {
		return nil, err
	}
	for _, ch := range pending {
		if ch.Resource != resource || ch.TargetKey != targetKey {
			continue
		}
		if ch.Action == "delete" {
			fields = map[string]any{}
			continue
		}
		if ch.Action != "create" && ch.Action != "update" {
			continue
		}
		if ch.After == "" {
			continue
		}
		var after map[string]any
		if err := json.Unmarshal([]byte(ch.After), &after); err != nil {
			continue
		}
		for key, value := range after {
			fields[key] = value
		}
	}
	return fields, nil
}

// effectiveSecret returns the value a secret field will hold once the pending
// changes apply: the pending projection when it carries the field, otherwise
// the persisted value.
func effectiveSecret(pending map[string]any, field, persisted string) string {
	if value, ok := pending[field]; ok {
		if text, ok := value.(string); ok {
			return text
		}
	}
	return persisted
}

// isMaskedSecret reports whether value is a masking placeholder rather than a
// new secret. Besides the graph's exact literal, it recognizes the partial
// mask maskAPIKey produces ("sk-a****5678"), which a client echoing a GET
// response would otherwise stage as the real secret.
func isMaskedSecret(value, effective string) bool {
	if value == maskedSecretLiteral {
		return true
	}
	if effective == "" || value == "" {
		return false
	}
	return value == maskAPIKey(effective)
}

// effectiveProviderAPIKey returns the API key a provider will hold once the
// pending changes apply.
func (r *Router) effectiveProviderAPIKey(persisted config.ProviderDef, providerKey string) (string, error) {
	pending, err := r.pendingStageFields("provider", providerKey)
	if err != nil {
		return "", err
	}
	return effectiveSecret(pending, "api_key", persisted.APIKey), nil
}

// effectiveWebSearchSecrets returns the web search secrets a PUT /web-search
// will operate on: the pending projection over the persisted settings, so a
// masked placeholder keeps the value an earlier staged edit produced.
func (r *Router) effectiveWebSearchSecrets(persisted config.Config) (tavily, firecrawl string, err error) {
	pending, err := r.pendingStageFields("setting", "web_search")
	if err != nil {
		return "", "", err
	}
	return effectiveSecret(pending, "tavily_api_key", persisted.TavilyAPIKey),
		effectiveSecret(pending, "firecrawl_api_key", persisted.FirecrawlAPIKey), nil
}
