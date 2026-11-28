package api

import (
	"net/http"
	"testing"

	"providerbridge/internal/config"
)

// Regressions for staged partial edits: a partial edit stages only the fields
// the client actually sent, so two edits staged at the same revision compose
// instead of the later one restoring an earlier field from the persisted row.

type stageRequest struct {
	method, path string
	body         any
}

func stage(t *testing.T, f *testFixture, req stageRequest) {
	t.Helper()
	resp := f.request(req.method, req.path, req.body)
	if resp.Code != http.StatusAccepted {
		t.Fatalf("stage %s %s: %d: %s", req.method, req.path, resp.Code, resp.Body.String())
	}
}

func applyPending(t *testing.T, f *testFixture) {
	t.Helper()
	resp := f.request("POST", "/changes/apply", nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("apply: %d: %s", resp.Code, resp.Body.String())
	}
}

// assertSameStagedRevision fails unless every pending change was staged
// against the same graph revision, i.e. the scenario really is "both edits
// staged before any apply".
func assertSameStagedRevision(t *testing.T, f *testFixture, want int) {
	t.Helper()
	pending, err := f.store.ListPendingChanges()
	if err != nil {
		t.Fatalf("list pending: %v", err)
	}
	if len(pending) != want {
		t.Fatalf("pending changes = %d, want %d", len(pending), want)
	}
	first := pending[0].Revision
	for _, ch := range pending[1:] {
		if ch.Revision != first {
			t.Fatalf("pending changes staged at different revisions: %d != %d", ch.Revision, first)
		}
	}
}

func loadPersisted(t *testing.T, f *testFixture) *config.Config {
	t.Helper()
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("load persisted config: %v", err)
	}
	return cfg
}

func TestStagedOfferPartialEditsComposeInOneRevision(t *testing.T) {
	f := newFixture(t)

	stage(t, f, stageRequest{"PATCH", "/providers/anthropic/offers/claude-sonnet", map[string]any{"priority": 7}})
	stage(t, f, stageRequest{"PATCH", "/providers/anthropic/offers/claude-sonnet", map[string]any{"input_price": 9}})
	assertSameStagedRevision(t, f, 2)

	applyPending(t, f)

	offer := findOffer(*loadPersisted(t, f), "anthropic", "claude-sonnet")
	if offer == nil {
		t.Fatal("offer missing after apply")
	}
	if offer.Priority != 7 {
		t.Fatalf("offer priority = %d, want 7 (the later pricing edit restored the old priority)", offer.Priority)
	}
	if offer.Pricing.InputPrice != 9 {
		t.Fatalf("offer input_price = %v, want 9", offer.Pricing.InputPrice)
	}
	if offer.Pricing.OutputPrice != 15 {
		t.Fatalf("offer output_price = %v, want untouched 15", offer.Pricing.OutputPrice)
	}
}

func TestStagedProviderPartialEditsComposeInOneRevision(t *testing.T) {
	f := newFixture(t)

	stage(t, f, stageRequest{"PATCH", "/providers/anthropic", map[string]any{"user_agent": "agent-one"}})
	stage(t, f, stageRequest{"PATCH", "/providers/anthropic", map[string]any{"version": "2025-02-02"}})
	assertSameStagedRevision(t, f, 2)

	applyPending(t, f)

	prov := loadPersisted(t, f).ProviderDefs["anthropic"]
	if prov.UserAgent != "agent-one" {
		t.Fatalf("user_agent = %q, want agent-one (the later version edit restored the old user agent)", prov.UserAgent)
	}
	if prov.Version != "2025-02-02" {
		t.Fatalf("version = %q, want 2025-02-02", prov.Version)
	}
	if prov.BaseURL != "https://api.anthropic.com" {
		t.Fatalf("base_url = %q, want untouched persisted value", prov.BaseURL)
	}
	if prov.APIKey != "sk-ant-test-key-12345678" {
		t.Fatalf("api_key = %q, want untouched persisted value", prov.APIKey)
	}
}

func TestStagedProviderMaskedKeyKeepsEarlierRotation(t *testing.T) {
	f := newFixture(t)

	stage(t, f, stageRequest{"PATCH", "/providers/anthropic", map[string]any{"api_key": "sk-rotated-abcdef-1234"}})
	stage(t, f, stageRequest{"PATCH", "/providers/anthropic", map[string]any{"user_agent": "agent-two", "api_key": "******"}})
	assertSameStagedRevision(t, f, 2)

	applyPending(t, f)

	prov := loadPersisted(t, f).ProviderDefs["anthropic"]
	if prov.APIKey != "sk-rotated-abcdef-1234" {
		t.Fatalf("api_key = %q, want the staged rotation preserved", prov.APIKey)
	}
	if prov.UserAgent != "agent-two" {
		t.Fatalf("user_agent = %q, want agent-two", prov.UserAgent)
	}
}

func TestStagedProviderEchoedMaskedKeyIsNotPersisted(t *testing.T) {
	f := newFixture(t)

	resp := f.request("GET", "/providers/anthropic", nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("GET /providers/anthropic: %d: %s", resp.Code, resp.Body.String())
	}
	var view map[string]any
	f.decode(resp, &view)
	echoed := view["api_key"].(string)
	if echoed == "sk-ant-test-key-12345678" {
		t.Fatal("GET must mask the api key")
	}

	stage(t, f, stageRequest{"PATCH", "/providers/anthropic", map[string]any{"api_key": echoed, "version": "2025-03-03"}})
	applyPending(t, f)

	if got := loadPersisted(t, f).ProviderDefs["anthropic"].APIKey; got != "sk-ant-test-key-12345678" {
		t.Fatalf("api_key = %q, want the real key preserved instead of the echoed mask", got)
	}
}

func TestStagedProviderRepeatedFieldUpdateKeepsLatest(t *testing.T) {
	f := newFixture(t)

	stage(t, f, stageRequest{"PATCH", "/providers/anthropic", map[string]any{"user_agent": "first-agent"}})
	stage(t, f, stageRequest{"PATCH", "/providers/anthropic", map[string]any{"user_agent": "second-agent"}})
	assertSameStagedRevision(t, f, 2)

	applyPending(t, f)

	if got := loadPersisted(t, f).ProviderDefs["anthropic"].UserAgent; got != "second-agent" {
		t.Fatalf("user_agent = %q, want the latest staged value second-agent", got)
	}
}

func TestStagedWebSearchMaskedKeyKeepsEarlierRotation(t *testing.T) {
	f := newFixture(t)

	stage(t, f, stageRequest{"PUT", "/web-search", map[string]any{
		"support": "enabled", "max_uses": 2,
		"tavily_api_key": "tvly-rotated-1234", "firecrawl_api_key": "fc-original-1234",
		"search_max_rounds": 3,
	}})
	stage(t, f, stageRequest{"PUT", "/web-search", map[string]any{
		"support": "enabled", "max_uses": 5,
		"tavily_api_key": "******", "firecrawl_api_key": "******",
		"search_max_rounds": 3,
	}})
	assertSameStagedRevision(t, f, 2)

	applyPending(t, f)

	cfg := loadPersisted(t, f)
	if cfg.TavilyAPIKey != "tvly-rotated-1234" {
		t.Fatalf("tavily_api_key = %q, want the staged rotation preserved", cfg.TavilyAPIKey)
	}
	if cfg.FirecrawlAPIKey != "fc-original-1234" {
		t.Fatalf("firecrawl_api_key = %q, want the staged value preserved", cfg.FirecrawlAPIKey)
	}
	if cfg.WebSearchMaxUses != 5 {
		t.Fatalf("max_uses = %d, want the later PUT value 5", cfg.WebSearchMaxUses)
	}
}

func TestStagedOfferCreatedThenPartiallyEdited(t *testing.T) {
	f := newFixture(t)

	stage(t, f, stageRequest{"POST", "/providers/anthropic/offers", map[string]any{
		"model": "gpt-4o", "upstream_name": "gpt-4o-2024", "priority": 1,
		"input_price": 2, "output_price": 4,
	}})
	stage(t, f, stageRequest{"PATCH", "/providers/anthropic/offers/gpt-4o", map[string]any{"priority": 5}})
	assertSameStagedRevision(t, f, 2)

	applyPending(t, f)

	offer := findOffer(*loadPersisted(t, f), "anthropic", "gpt-4o")
	if offer == nil {
		t.Fatal("offer missing after apply")
	}
	if offer.Priority != 5 {
		t.Fatalf("offer priority = %d, want 5", offer.Priority)
	}
	if offer.Pricing.InputPrice != 2 || offer.Pricing.OutputPrice != 4 {
		t.Fatalf("offer pricing = %+v, want the staged create values kept", offer.Pricing)
	}
	if offer.UpstreamName != "gpt-4o-2024" {
		t.Fatalf("upstream_name = %q, want the staged create value kept", offer.UpstreamName)
	}
}

func TestStagedMaskedKeyCannotCreateProvider(t *testing.T) {
	f := newFixture(t)

	for _, req := range []stageRequest{
		{"PUT", "/providers/brand-new", map[string]any{"base_url": "https://new.test", "api_key": "******"}},
		{"PATCH", "/providers/brand-new", map[string]any{"base_url": "https://new.test", "api_key": "******"}},
	} {
		resp := f.request(req.method, req.path, req.body)
		if resp.Code != http.StatusBadRequest {
			t.Fatalf("%s %s returned %d, want 400: %s", req.method, req.path, resp.Code, resp.Body.String())
		}
	}
	pending, err := f.store.ListPendingChanges()
	if err != nil {
		t.Fatalf("list pending: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("pending changes = %d, want 0", len(pending))
	}
}

func TestStagedWebSearchEchoedMaskedKeysAreNotPersisted(t *testing.T) {
	f := newFixture(t)

	stage(t, f, stageRequest{"PUT", "/web-search", map[string]any{
		"support": "enabled", "max_uses": 2,
		"tavily_api_key": "tvly-original-1234", "firecrawl_api_key": "fc-original-1234",
		"search_max_rounds": 3,
	}})
	applyPending(t, f)

	resp := f.request("GET", "/web-search", nil)
	if resp.Code != http.StatusOK {
		t.Fatalf("GET /web-search: %d: %s", resp.Code, resp.Body.String())
	}
	var view map[string]any
	f.decode(resp, &view)
	tavilyEcho, _ := view["tavily_api_key"].(string)
	firecrawlEcho, _ := view["firecrawl_api_key"].(string)
	if tavilyEcho == "" || tavilyEcho == "tvly-original-1234" {
		t.Fatalf("GET must mask tavily_api_key, got %q", tavilyEcho)
	}

	stage(t, f, stageRequest{"PUT", "/web-search", map[string]any{
		"support": "enabled", "max_uses": 9,
		"tavily_api_key": tavilyEcho, "firecrawl_api_key": firecrawlEcho,
		"search_max_rounds": 3,
	}})
	applyPending(t, f)

	cfg := loadPersisted(t, f)
	if cfg.TavilyAPIKey != "tvly-original-1234" {
		t.Fatalf("tavily_api_key = %q, want the real secret preserved", cfg.TavilyAPIKey)
	}
	if cfg.FirecrawlAPIKey != "fc-original-1234" {
		t.Fatalf("firecrawl_api_key = %q, want the real secret preserved", cfg.FirecrawlAPIKey)
	}
	if cfg.WebSearchMaxUses != 9 {
		t.Fatalf("max_uses = %d, want 9", cfg.WebSearchMaxUses)
	}
}
