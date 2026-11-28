package server_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"providerbridge/internal/config"
	"providerbridge/internal/service/runtime"
	"providerbridge/internal/service/server"
)

// legacyCatalogModels is the pre-ordered-routing catalog builder, copied
// verbatim from the implementation this change replaces. It is the golden
// reference: for a configuration with no ordered-routing fields the new
// implementation must produce exactly this output.
func legacyCatalogModels(cfg config.Config) []map[string]any {
	var models []map[string]any
	for key, def := range cfg.ProviderDefs {
		for modelName := range def.Models {
			models = append(models, map[string]any{
				"slug":     key + "/" + modelName,
				"name":     modelName,
				"provider": key,
			})
		}
	}
	for alias, route := range cfg.Routes {
		displayName := route.DisplayName
		if displayName == "" {
			displayName = legacySlugDisplayName(alias)
		}
		models = append(models, map[string]any{
			"slug":     alias,
			"name":     displayName,
			"provider": route.Provider,
			"model":    route.Model,
		})
	}
	return models
}

// legacyCatalogResponse renders the two public shapes exactly like the legacy
// handler: the proprietary {"models":[...]} array plus the OpenAI
// {"object":"list","data":[...]} array with alias deduplication.
func legacyCatalogResponse(models []map[string]any) catalogResponse {
	c := catalogResponse{Object: "list"}
	seen := map[string]bool{}
	var aliases []map[string]any
	for _, m := range models {
		if _, isAlias := m["model"]; isAlias {
			aliases = append(aliases, m)
			continue
		}
		seen[m["provider"].(string)+"/"+m["name"].(string)] = true
		c.Data = append(c.Data, catalogEntry(m))
	}
	sort.Slice(aliases, func(i, j int) bool {
		return aliases[i]["slug"].(string) < aliases[j]["slug"].(string)
	})
	for _, m := range aliases {
		key := m["provider"].(string) + "/" + m["model"].(string)
		if seen[key] {
			continue
		}
		seen[key] = true
		c.Data = append(c.Data, catalogEntry(m))
	}
	c.Models = models
	return c
}

// legacySlugDisplayName mirrors the pre-change alias-to-display-name helper.
func legacySlugDisplayName(slug string) string {
	slug = strings.ReplaceAll(slug, "-", " ")
	words := strings.Fields(slug)
	for i, w := range words {
		lower := strings.ToLower(w)
		if len(lower) >= 3 && lower[:3] == "gpt" {
			words[i] = "GPT" + w[3:]
			continue
		}
		words[i] = strings.ToUpper(w[:1]) + strings.ToLower(w[1:])
	}
	return strings.Join(words, " ")
}

type catalogResponse struct {
	Object string           `json:"object"`
	Data   []map[string]any `json:"data"`
	Models []map[string]any `json:"models"`
}

func catalogEntry(m map[string]any) map[string]any {
	return map[string]any{
		"id":       m["slug"],
		"object":   "model",
		"owned_by": m["provider"],
		"name":     m["name"],
	}
}

func fetchCatalog(t *testing.T, cfg config.Config) catalogResponse {
	t.Helper()
	handler := server.New(server.Config{
		ServerCfg: config.ServerConfig{AuthToken: cfg.AuthToken},
		Runtime:   runtime.NewRuntime(cfg, nil, nil),
	})
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+cfg.AuthToken)
	handler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("/v1/models status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var resp catalogResponse
	if err := json.NewDecoder(recorder.Body).Decode(&resp); err != nil {
		t.Fatalf("decode catalog: %v", err)
	}
	return resp
}

func catalogLegacyTestConfig() config.Config {
	cfg := minimalRuntimeConfig()
	cfg.ProviderDefs = map[string]config.ProviderDef{
		"anthropic": {
			BaseURL: "https://api.anthropic.com",
			APIKey:  "sk-ant",
			Models: map[string]config.ModelMeta{
				"claude-sonnet-4":  {},
				"claude-haiku-3-5": {},
			},
			Offers: []config.OfferEntry{
				{Model: "sonnet", UpstreamName: "claude-sonnet-4"},
				{Model: "haiku", UpstreamName: "claude-haiku-3-5"},
			},
		},
		"hosted": {
			BaseURL: "https://hosted.example.test",
			APIKey:  "sk-hosted",
			Models: map[string]config.ModelMeta{
				"glm-5.3": {},
			},
			Offers: []config.OfferEntry{
				{Model: "glm", UpstreamName: "glm-5.3"},
			},
		},
	}
	cfg.Routes = map[string]config.RouteEntry{
		// r1 and r2 share the same upstream pair, so the legacy data[] shape
		// must deduplicate them against the provider entry.
		"r1": {Provider: "anthropic", Model: "claude-sonnet-4"},
		"r2": {Provider: "anthropic", Model: "claude-sonnet-4"},
		"r3": {Provider: "hosted", Model: "glm-5.3", DisplayName: "GLM"},
	}
	return cfg
}

// TestCatalogLegacyShapesMatchGoldenResponse pins both public catalog shapes
// against the pre-change algorithm for a configuration with no ordered-routing
// fields.
func TestCatalogLegacyShapesMatchGoldenResponse(t *testing.T) {
	cfg := catalogLegacyTestConfig()
	want := legacyCatalogResponse(legacyCatalogModels(cfg))
	got := fetchCatalog(t, cfg)

	if got.Object != want.Object {
		t.Fatalf("object = %q, want %q", got.Object, want.Object)
	}
	assertCatalogSetsEqual(t, "data", got.Data, want.Data)
	assertCatalogSetsEqual(t, "models", got.Models, want.Models)
}

// TestCatalogOrderedRoutingAddsWrappersExactlyOnce covers the new contract: each
// enabled offer appears by slug, each enabled wrapper appears by its own ID
// exactly once (never deduplicated against its members), and wrappers with no
// enabled member are suppressed.
func TestCatalogOrderedRoutingAddsWrappersExactlyOnce(t *testing.T) {
	cfg := catalogLegacyTestConfig()
	anthropic := cfg.ProviderDefs["anthropic"]
	anthropic.Models["claude-opus-4"] = config.ModelMeta{}
	anthropic.Offers = append(anthropic.Offers, config.OfferEntry{Model: "opus", UpstreamName: "claude-opus-4", Disabled: true})
	anthropic.Managed = true
	anthropic.AllowedOffers = []string{"sonnet"}
	cfg.ProviderDefs["anthropic"] = anthropic

	cfg.Routes["coding"] = config.RouteEntry{
		Members: []config.RouteMember{
			{Provider: "hosted", Model: "glm"},
			{Provider: "anthropic", Model: "sonnet"},
		},
		Provider:      "hosted",
		Model:         "glm-5.3",
		DisplayName:   "Coding",
		ContextWindow: 200000,
	}
	cfg.Routes["coding-empty"] = config.RouteEntry{
		Members: []config.RouteMember{
			{Provider: "anthropic", Model: "haiku"},
		},
		Provider: "anthropic",
		Model:    "claude-haiku-3-5",
	}

	resp := fetchCatalog(t, cfg)

	ids := map[string]int{}
	for _, entry := range resp.Data {
		ids[entry["id"].(string)]++
	}
	// Disabled and non-allowlisted offers are not catalog identity.
	if _, ok := ids["anthropic/claude-opus-4"]; ok {
		t.Fatal("disabled offer listed in data[]")
	}
	if _, ok := ids["anthropic/claude-haiku-3-5"]; ok {
		t.Fatal("non-allowlisted offer listed for a managed provider")
	}
	if _, ok := ids["anthropic/claude-sonnet-4"]; !ok {
		t.Fatal("allowlisted offer missing from data[]")
	}
	if ids["coding"] != 1 {
		t.Fatalf("wrapper coding listed %d times, want exactly once", ids["coding"])
	}
	if _, ok := ids["coding-empty"]; ok {
		t.Fatal("wrapper with zero enabled members listed")
	}
	// Legacy alias dedupe still applies: r1/r2/r3 point at upstream pairs that
	// the provider entries already list, so the OpenAI shape omits them. A
	// wrapper, by contrast, is never deduped (asserted above).
	for _, alias := range []string{"r1", "r2", "r3"} {
		if ids[alias] != 0 {
			t.Fatalf("legacy alias %q listed %d times in data[], want 0 (deduplicated)", alias, ids[alias])
		}
	}
	// The proprietary shape keeps every alias, exactly as before.
	legacyInModels := 0
	for _, entry := range resp.Models {
		switch entry["slug"] {
		case "r1", "r2", "r3":
			legacyInModels++
		}
	}
	if legacyInModels != 3 {
		t.Fatalf("models[] contains %d legacy aliases, want 3", legacyInModels)
	}

	wrapperSlugs := map[string]map[string]any{}
	for _, entry := range resp.Models {
		if entry["slug"] == "coding" {
			wrapperSlugs["coding"] = entry
		}
		if entry["slug"] == "coding-empty" {
			t.Fatal("suppressed wrapper still present in models[]")
		}
	}
	if len(wrapperSlugs) != 1 {
		t.Fatalf("models[] contains wrapper coding %d times, want exactly once", len(wrapperSlugs))
	}
	coding := wrapperSlugs["coding"]
	if coding["name"] != "Coding" {
		t.Fatalf("wrapper display name = %v, want Coding", coding["name"])
	}
	if _, leaked := coding["__wrapper"]; leaked {
		t.Fatalf("internal wrapper marker leaked into the response: %v", coding)
	}
}

func assertCatalogSetsEqual(t *testing.T, shape string, got, want []map[string]any) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s length = %d, want %d\n got: %v\nwant: %v", shape, len(got), len(want), got, want)
	}
	keyed := func(entries []map[string]any) map[string]string {
		out := make(map[string]string, len(entries))
		for _, entry := range entries {
			raw, err := json.Marshal(entry)
			if err != nil {
				t.Fatalf("marshal %s entry: %v", shape, err)
			}
			id, _ := entry["id"].(string)
			if id == "" {
				id, _ = entry["slug"].(string)
			}
			out[id] = string(raw)
		}
		return out
	}
	gotKeyed := keyed(got)
	wantKeyed := keyed(want)
	for id, wantEntry := range wantKeyed {
		if gotKeyed[id] != wantEntry {
			t.Fatalf("%s entry %q = %s, want %s", shape, id, gotKeyed[id], wantEntry)
		}
	}
	for id := range gotKeyed {
		if _, ok := wantKeyed[id]; !ok {
			t.Fatalf("%s contains unexpected entry %q", shape, id)
		}
	}
}
