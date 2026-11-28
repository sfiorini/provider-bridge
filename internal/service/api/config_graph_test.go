package api

import (
	"net/http"
	"testing"

	"providerbridge/internal/config"
	dbsqlite "providerbridge/internal/extension/db/sqlite"
	"providerbridge/internal/extension/plugin"
	"providerbridge/internal/service/configgraph"
	"providerbridge/internal/service/store"
)

func TestGetConfigGraphReturnsCurrentResources(t *testing.T) {
	f := newFixture(t)

	resp := f.request("GET", "/config/graph", nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("GET /config/graph returned %d: %s", resp.Code, resp.Body.String())
	}

	var graph configgraph.Graph
	f.decode(resp, &graph)
	if graph.Revision == "" {
		t.Fatal("graph revision is empty")
	}
	assertGraphResource(t, graph, configgraph.ResourceMode, "main")
	assertGraphResource(t, graph, configgraph.ResourceProvider, "anthropic")
	assertGraphResource(t, graph, configgraph.ResourceModel, "claude-sonnet")
	assertGraphResource(t, graph, configgraph.ResourceRoute, "claude-sonnet")
}

func TestPatchConfigGraphCommitsDefaultsChange(t *testing.T) {
	f := newFixture(t)
	revision := currentGraphRevision(t, f)

	resp := f.request("PATCH", "/config/graph", configgraph.PatchRequest{
		BaseRevision: revision,
		Changes: []configgraph.PatchOp{
			{Kind: configgraph.ResourceDefaults, ID: "main", Field: "max_tokens", Value: 8192},
		},
	})
	if resp.Code != http.StatusOK {
		t.Fatalf("PATCH /config/graph returned %d: %s", resp.Code, resp.Body.String())
	}

	var patch configgraph.PatchResponse
	f.decode(resp, &patch)
	if patch.Result != configgraph.ResultCommitted {
		t.Fatalf("Patch result = %q, want %q", patch.Result, configgraph.ResultCommitted)
	}
	if patch.Revision == "" || patch.Revision == revision {
		t.Fatalf("Patch revision = %q, want non-empty changed revision", patch.Revision)
	}

	graphResp := f.request("GET", "/config/graph", nil)
	if graphResp.Code != http.StatusOK {
		t.Fatalf("GET /config/graph after patch returned %d: %s", graphResp.Code, graphResp.Body.String())
	}
	var graph configgraph.Graph
	f.decode(graphResp, &graph)
	defaults := assertGraphResource(t, graph, configgraph.ResourceDefaults, "main")
	if got := int(defaults.Value["max_tokens"].(float64)); got != 8192 {
		t.Fatalf("defaults max_tokens = %d, want 8192", got)
	}
}

func TestPatchConfigGraphReturnsConflictForStaleRevision(t *testing.T) {
	f := newFixture(t)

	resp := f.request("PATCH", "/config/graph", configgraph.PatchRequest{
		BaseRevision: "stale-revision",
		Changes: []configgraph.PatchOp{
			{Kind: configgraph.ResourceDefaults, ID: "main", Field: "max_tokens", Value: 8192},
		},
	})
	if resp.Code != http.StatusConflict {
		t.Fatalf("PATCH /config/graph stale returned %d: %s", resp.Code, resp.Body.String())
	}

	var patch configgraph.PatchResponse
	f.decode(resp, &patch)
	if patch.Result != configgraph.ResultRevisionConflict {
		t.Fatalf("Patch result = %q, want %q", patch.Result, configgraph.ResultRevisionConflict)
	}
}

func TestPatchConfigGraphReturnsValidationErrorForInvalidRouteProvider(t *testing.T) {
	f := newFixture(t)
	revision := currentGraphRevision(t, f)

	resp := f.request("PATCH", "/config/graph", configgraph.PatchRequest{
		BaseRevision: revision,
		Changes: []configgraph.PatchOp{
			{Kind: configgraph.ResourceRoute, ID: "claude-sonnet", Field: "provider", Value: "missing-provider"},
		},
	})
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("PATCH /config/graph invalid route returned %d: %s", resp.Code, resp.Body.String())
	}

	var patch configgraph.PatchResponse
	f.decode(resp, &patch)
	if patch.Result != configgraph.ResultValidationRejected {
		t.Fatalf("Patch result = %q, want %q", patch.Result, configgraph.ResultValidationRejected)
	}
	if len(patch.Errors) == 0 {
		t.Fatal("Patch errors is empty")
	}
}

func TestValidateConfigGraphReturnsCandidateWithoutCommit(t *testing.T) {
	f := newFixture(t)
	revision := currentGraphRevision(t, f)

	resp := f.request("POST", "/config/graph/validate", configgraph.PatchRequest{
		BaseRevision: revision,
		Changes: []configgraph.PatchOp{
			{Kind: configgraph.ResourceDefaults, ID: "main", Field: "model", Value: "gpt-4o"},
		},
	})
	if resp.Code != http.StatusOK {
		t.Fatalf("POST /config/graph/validate returned %d: %s", resp.Code, resp.Body.String())
	}

	var patch configgraph.PatchResponse
	f.decode(resp, &patch)
	if patch.Result != configgraph.ResultCommitted {
		t.Fatalf("Validate result = %q, want %q", patch.Result, configgraph.ResultCommitted)
	}
	if patch.Revision != revision {
		t.Fatalf("Validate revision = %q, want unchanged %q", patch.Revision, revision)
	}
	if patch.Graph == nil {
		t.Fatal("Validate graph is nil")
	}
	defaults := assertGraphResource(t, *patch.Graph, configgraph.ResourceDefaults, "main")
	if got := defaults.Value["model"]; got != "gpt-4o" {
		t.Fatalf("candidate defaults model = %q, want gpt-4o", got)
	}

	graphResp := f.request("GET", "/config/graph", nil)
	if graphResp.Code != http.StatusOK {
		t.Fatalf("GET /config/graph after validate returned %d: %s", graphResp.Code, graphResp.Body.String())
	}
	var graph configgraph.Graph
	f.decode(graphResp, &graph)
	if graph.Revision != revision {
		t.Fatalf("Graph revision after validate = %q, want unchanged %q", graph.Revision, revision)
	}
	defaults = assertGraphResource(t, graph, configgraph.ResourceDefaults, "main")
	if got := defaults.Value["model"]; got != "claude-sonnet" {
		t.Fatalf("committed defaults model = %q, want unchanged claude-sonnet", got)
	}
}

func TestCreateConfigResourceUsesRegistryExtensionSpecs(t *testing.T) {
	registry := plugin.NewRegistry(nil)
	registry.Register(dbsqlite.NewPlugin())
	enabled := true
	f := newFixtureWithOptions(t, fixtureOptions{
		registry: registry,
		mutateConfig: func(cfg *config.Config) {
			cfg.Extensions = map[string]config.ExtensionSettings{
				dbsqlite.PluginName: {
					Enabled: &enabled,
					RawConfig: map[string]any{
						"path": ":memory:",
					},
				},
			}
		},
	})
	revision := currentGraphRevision(t, f)

	resp := f.request("POST", "/config/resources/model", map[string]any{
		"baseRevision": revision,
		"id":           "review-model",
		"value": map[string]any{
			"display_name":   "Review Model",
			"context_window": 128000,
		},
	})
	if resp.Code != http.StatusOK {
		t.Fatalf("POST /config/resources/model returned %d: %s", resp.Code, resp.Body.String())
	}

	var patch configgraph.PatchResponse
	f.decode(resp, &patch)
	if patch.Result != configgraph.ResultCommitted {
		t.Fatalf("Create resource result = %q, want %q; errors=%v", patch.Result, configgraph.ResultCommitted, patch.Errors)
	}
	if _, ok := f.rt.Current().Config.Models["review-model"]; !ok {
		t.Fatal("runtime config missing created model")
	}
}

func currentGraphRevision(t *testing.T, f *testFixture) string {
	t.Helper()
	resp := f.request("GET", "/config/graph", nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("GET /config/graph returned %d: %s", resp.Code, resp.Body.String())
	}
	var graph configgraph.Graph
	f.decode(resp, &graph)
	return graph.Revision
}

func assertGraphResource(t *testing.T, graph configgraph.Graph, kind configgraph.ResourceKind, id string) configgraph.Resource {
	t.Helper()
	for _, resource := range graph.Resources {
		if resource.Kind == kind && resource.ID == id {
			return resource
		}
	}
	t.Fatalf("missing graph resource %s/%s", kind, id)
	return configgraph.Resource{}
}

func rotateRestartPendingProvider(t *testing.T, f *testFixture) {
	t.Helper()
	resp := f.request("PATCH", "/config/graph", configgraph.PatchRequest{
		BaseRevision: currentGraphRevision(t, f),
		Changes: []configgraph.PatchOp{
			{Kind: configgraph.ResourceServer, ID: "main", Field: "addr", Value: "127.0.0.1:38441"},
			{Kind: configgraph.ResourceProvider, ID: "anthropic", Field: "base_url", Value: "https://rotated.test"},
			{Kind: configgraph.ResourceProvider, ID: "anthropic", Field: "api_key", Value: "rotated-key"},
		},
	})
	var patch configgraph.PatchResponse
	f.decode(resp, &patch)
	if patch.Result != configgraph.ResultRestartRequired {
		t.Fatalf("restart-pending patch: %s", resp.Body.String())
	}
}

func TestLegacyProviderPutAfterRestartPendingEdit(t *testing.T) {
	f := newFixture(t)
	rotateRestartPendingProvider(t, f)
	resp := f.request("PUT", "/providers/anthropic", map[string]string{"api_key": "******", "user_agent": "new-agent"})
	if resp.Code != http.StatusAccepted {
		t.Fatalf("stage: %s", resp.Body.String())
	}
	resp = f.request("POST", "/changes/apply", nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("apply: %s", resp.Body.String())
	}
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatal(err)
	}
	p := cfg.ProviderDefs["anthropic"]
	if p.BaseURL != "https://rotated.test" || p.APIKey != "rotated-key" || p.UserAgent != "new-agent" {
		t.Fatal("partial provider edit lost persisted fields")
	}
}

type pausedStageStore struct {
	store.ConfigStore
	ready  chan struct{}
	resume chan struct{}
}

func (s *pausedStageStore) StageChange(ch store.ChangeRow) (int64, error) {
	close(s.ready)
	<-s.resume
	return s.ConfigStore.StageChange(ch)
}

func TestLegacyPartialEditConflictsWithConcurrentCommit(t *testing.T) {
	for _, tc := range []struct{ method, path string }{
		{"PUT", "/providers/anthropic"},
		{"PATCH", "/providers/anthropic"},
		{"PATCH", "/providers/anthropic/offers/claude-sonnet"},
		{"PUT", "/web-search"},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			f := newFixture(t)
			s := &pausedStageStore{f.store, make(chan struct{}), make(chan struct{})}
			defer close(s.resume)
			legacy := *f
			legacy.handler = NewRouter(s, f.rt, nil, nil, &testServer{rt: f.rt})
			status := make(chan int, 1)
			go func() {
				status <- legacy.request(tc.method, tc.path, map[string]string{"api_key": "******"}).Code
			}()
			select {
			case <-s.ready:
			case code := <-status:
				t.Fatalf("request returned before staging: %d", code)
			}
			rotateRestartPendingProvider(t, f)
			s.resume <- struct{}{}
			if code := <-status; code != http.StatusConflict {
				t.Fatalf("stage status = %d", code)
			}
			pending, err := f.store.ListPendingChanges()
			if err != nil || len(pending) != 0 {
				t.Fatalf("pending count = %d, error = %v", len(pending), err)
			}
		})
	}
}

func TestLegacyOfferAndSearchPreserveRestartPendingFields(t *testing.T) {
	f := newFixture(t)
	resp := f.request("PATCH", "/config/graph", configgraph.PatchRequest{
		BaseRevision: currentGraphRevision(t, f),
		Changes: []configgraph.PatchOp{
			{Kind: configgraph.ResourceServer, ID: "main", Field: "addr", Value: "127.0.0.1:38441"},
			{Kind: configgraph.ResourceProviderOffer, ID: "anthropic/claude-sonnet", Field: "priority", Value: 42},
			{Kind: configgraph.ResourceWebSearch, ID: "main", Field: "tavily_api_key", Value: "rotated-search-key"},
		},
	})
	var patch configgraph.PatchResponse
	f.decode(resp, &patch)
	if patch.Result != configgraph.ResultRestartRequired {
		t.Fatalf("patch: %s", resp.Body.String())
	}
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{"PATCH", "/providers/anthropic/offers/claude-sonnet", map[string]any{"input_price": 3}},
		{"PUT", "/web-search", map[string]any{"tavily_api_key": "******"}},
	} {
		resp = f.request(tc.method, tc.path, tc.body)
		if resp.Code != http.StatusAccepted {
			t.Fatalf("stage: %s", resp.Body.String())
		}
	}
	resp = f.request("POST", "/changes/apply", nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("apply: %s", resp.Body.String())
	}
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatal(err)
	}
	offer := findOffer(*cfg, "anthropic", "claude-sonnet")
	if offer == nil || offer.Priority != 42 || offer.Pricing.InputPrice != 3 {
		t.Fatalf("offer lost persisted fields: %+v", offer)
	}
	if cfg.TavilyAPIKey != "rotated-search-key" {
		t.Fatal("search lost persisted secret")
	}
}
