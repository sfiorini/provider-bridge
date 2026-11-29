package config_test

import (
	"strings"
	"testing"

	"providerbridge/internal/config"
)

const orderedRoutingLegacyYAML = `
mode: Transform
models:
  fast:
    context_window: 128000
    max_output_tokens: 16000
    input_modalities: ["text", "image"]
  balanced:
    context_window: 200000
    max_output_tokens: 64000
    input_modalities: ["text"]
providers:
  agent-a:
    base_url: https://agent-a.example.test
    api_key: sk-agent-a
    offers:
      - model: fast
        priority: 1
  hosted:
    base_url: https://hosted.example.test
    api_key: sk-hosted
    offers:
      - model: balanced
        priority: 2
routes:
  legacy-single:
    model: fast
    provider: agent-a
  legacy-shorthand: agent-a/fast
`

// TestLegacyRoutingConfigStaysLegacy proves the ordered-routing fields are
// additions only: a config without them resolves to the exact legacy shape,
// with no membership lists, no managed providers and no disabled offers.
func TestLegacyRoutingConfigStaysLegacy(t *testing.T) {
	cfg, err := config.LoadFromYAML([]byte(orderedRoutingLegacyYAML))
	if err != nil {
		t.Fatalf("LoadFromYAML() error = %v", err)
	}

	for alias, route := range cfg.Routes {
		if route.IsWrapper() {
			t.Fatalf("routes.%s.IsWrapper() = true, want legacy single-target", alias)
		}
		if route.Members != nil {
			t.Fatalf("routes.%s.Members = %v, want nil", alias, route.Members)
		}
	}
	for key, def := range cfg.ProviderDefs {
		if def.Managed {
			t.Fatalf("providers.%s.Managed = true, want unmanaged", key)
		}
		if def.AllowedOffers != nil {
			t.Fatalf("providers.%s.AllowedOffers = %v, want nil", key, def.AllowedOffers)
		}
		for _, offer := range def.Offers {
			if offer.Disabled {
				t.Fatalf("providers.%s offers %q disabled, want enabled by default", key, offer.Model)
			}
			if got := def.OfferAvailability(offer.Model); got != config.OfferAvailable {
				t.Fatalf("providers.%s offer %q availability = %q, want available", key, offer.Model, got)
			}
		}
	}
}

// TestOrderedWrapperParsesMembersInSavedOrder covers the primary new surface:
// an ordered wrapper over concrete provider/model pairs.
func TestOrderedWrapperParsesMembersInSavedOrder(t *testing.T) {
	cfg, err := config.LoadFromYAML([]byte(orderedRoutingLegacyYAML + `
  coding:
    display_name: Coding
    members:
      - provider: hosted
        model: balanced
      - provider: agent-a
        model: fast
`))
	if err != nil {
		t.Fatalf("LoadFromYAML() error = %v", err)
	}

	route, ok := cfg.Routes["coding"]
	if !ok {
		t.Fatal("routes.coding missing")
	}
	if !route.IsWrapper() {
		t.Fatal("routes.coding.IsWrapper() = false, want true")
	}
	want := []config.RouteMember{
		{Provider: "hosted", Model: "balanced"},
		{Provider: "agent-a", Model: "fast"},
	}
	if len(route.Members) != len(want) {
		t.Fatalf("len(routes.coding.Members) = %d, want %d", len(route.Members), len(want))
	}
	for i := range want {
		if route.Members[i] != want[i] {
			t.Fatalf("routes.coding.Members[%d] = %v, want %v (saved order)", i, route.Members[i], want[i])
		}
	}
	if route.DisplayName != "Coding" {
		t.Fatalf("routes.coding.DisplayName = %q, want Coding", route.DisplayName)
	}
	// Advertised limits are the smallest across enabled members.
	if route.ContextWindow != 128000 {
		t.Fatalf("routes.coding.ContextWindow = %d, want 128000 (min of members)", route.ContextWindow)
	}
	if route.MaxOutputTokens != 16000 {
		t.Fatalf("routes.coding.MaxOutputTokens = %d, want 16000 (min of members)", route.MaxOutputTokens)
	}
	// Advertised modalities are the intersection across enabled members.
	if len(route.InputModalities) != 1 || route.InputModalities[0] != "text" {
		t.Fatalf("routes.coding.InputModalities = %v, want [text]", route.InputModalities)
	}
}

func TestOrderedWrapperRejectsInvalidMembership(t *testing.T) {
	cases := []struct {
		name    string
		snippet string
		wantErr string
	}{
		{
			name:    "empty membership",
			snippet: "  broken:\n    members: []\n",
			wantErr: "at least one provider/model pair",
		},
		{
			name:    "dangling provider",
			snippet: "  broken:\n    members:\n      - provider: ghost\n        model: fast\n",
			wantErr: "unknown provider",
		},
		{
			name:    "dangling offer",
			snippet: "  broken:\n    members:\n      - provider: agent-a\n        model: balanced\n",
			wantErr: "does not offer model",
		},
		{
			name:    "duplicate member",
			snippet: "  broken:\n    members:\n      - provider: agent-a\n        model: fast\n      - provider: agent-a\n        model: fast\n",
			wantErr: "duplicate member",
		},
		{
			name:    "nested wrapper",
			snippet: "  broken:\n    members:\n      - provider: legacy-single\n        model: fast\n",
			wantErr: "wrappers cannot nest",
		},
		{
			name:    "mixed with single target",
			snippet: "  broken:\n    model: fast\n    members:\n      - provider: agent-a\n        model: fast\n",
			wantErr: "cannot be combined with model, provider or to",
		},
		{
			name:    "collides with slash slug",
			snippet: "  agent-a/fast:\n    members:\n      - provider: agent-a\n        model: fast\n",
			wantErr: "collides with directly addressable model",
		},
		{
			name:    "collides with paren slug",
			snippet: "  fast(agent-a):\n    members:\n      - provider: agent-a\n        model: fast\n",
			wantErr: "collides with directly addressable model",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := config.LoadFromYAML([]byte(orderedRoutingLegacyYAML + tc.snippet))
			if err == nil {
				t.Fatalf("LoadFromYAML() error = nil, want error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("LoadFromYAML() error = %q, want containing %q", err, tc.wantErr)
			}
		})
	}
}

// TestManagedProviderAllowlistDistinguishesAbsentFromEmpty covers the
// absent-vs-empty allowlist rule: unmanaged providers serve every offer, a
// managed provider with no allowlist serves none, and a listed offer is served.
func TestManagedProviderAllowlistDistinguishesAbsentFromEmpty(t *testing.T) {
	base := `
mode: Transform
models:
  fast: {}
  balanced: {}
providers:
  hosted:
    base_url: https://hosted.example.test
    api_key: sk-hosted
    offers:
      - model: fast
      - model: balanced
routes:
  single:
    model: fast
    provider: hosted
`
	unmanaged, err := config.LoadFromYAML([]byte(base))
	if err != nil {
		t.Fatalf("LoadFromYAML(unmanaged) error = %v", err)
	}
	if got := unmanaged.ProviderDefs["hosted"].OfferAvailability("balanced"); got != config.OfferAvailable {
		t.Fatalf("unmanaged availability = %q, want available", got)
	}

	managedEmpty, err := config.LoadFromYAML([]byte(strings.Replace(base, "    offers:\n", "    managed: true\n    offers:\n", 1)))
	if err != nil {
		t.Fatalf("LoadFromYAML(managed empty) error = %v", err)
	}
	if !managedEmpty.ProviderDefs["hosted"].Managed {
		t.Fatal("providers.hosted.Managed = false, want true")
	}
	if got := managedEmpty.ProviderDefs["hosted"].OfferAvailability("balanced"); got != config.OfferNotAllowed {
		t.Fatalf("managed empty availability = %q, want not_allowed", got)
	}

	managed, err := config.LoadFromYAML([]byte(strings.Replace(base,
		"    offers:\n",
		"    managed: true\n    allowed_offers:\n      - fast\n    offers:\n", 1)))
	if err != nil {
		t.Fatalf("LoadFromYAML(managed allowlist) error = %v", err)
	}
	if got := managed.ProviderDefs["hosted"].OfferAvailability("fast"); got != config.OfferAvailable {
		t.Fatalf("allowlisted availability = %q, want available", got)
	}
	if got := managed.ProviderDefs["hosted"].OfferAvailability("balanced"); got != config.OfferNotAllowed {
		t.Fatalf("non-allowlisted availability = %q, want not_allowed", got)
	}
	if got := managed.ProviderDefs["hosted"].OfferAvailability("missing"); got != config.OfferUnknown {
		t.Fatalf("unknown availability = %q, want unknown", got)
	}
}

func TestDisabledOfferIsUnavailableButStillListed(t *testing.T) {
	cfg, err := config.LoadFromYAML([]byte(`
mode: Transform
models:
  fast: {}
providers:
  hosted:
    base_url: https://hosted.example.test
    api_key: sk-hosted
    offers:
      - model: fast
        enabled: false
routes:
  single:
    model: fast
    provider: hosted
`))
	if err != nil {
		t.Fatalf("LoadFromYAML() error = %v", err)
	}
	def := cfg.ProviderDefs["hosted"]
	offer, ok := def.Offer("fast")
	if !ok {
		t.Fatal("disabled offer disappeared from the catalog")
	}
	if !offer.Disabled {
		t.Fatal("offer.Disabled = false, want true")
	}
	if got := def.OfferAvailability("fast"); got != config.OfferDisabled {
		t.Fatalf("availability = %q, want disabled", got)
	}
}

// TestOrderedRoutingFileConfigRoundTrip keeps the YAML seed/mirror
// round-trippable: members keep their order, managed providers keep their
// allowlist and disabled offers stay disabled.
func TestOrderedRoutingFileConfigRoundTrip(t *testing.T) {
	cfg, err := config.LoadFromYAML([]byte(orderedRoutingLegacyYAML + `
  coding:
    members:
      - provider: hosted
        model: balanced
      - provider: agent-a
        model: fast
`))
	if err != nil {
		t.Fatalf("LoadFromYAML() error = %v", err)
	}
	agentA := cfg.ProviderDefs["agent-a"]
	agentA.Managed = true
	agentA.AllowedOffers = []string{"fast"}
	cfg.ProviderDefs["agent-a"] = agentA
	hosted := cfg.ProviderDefs["hosted"]
	hosted.Offers = append([]config.OfferEntry{}, hosted.Offers...)
	hosted.Offers[0].Disabled = true
	cfg.ProviderDefs["hosted"] = hosted

	fc := cfg.ToFileConfig()
	raw, err := fc.MarshalYAML()
	if err != nil {
		t.Fatalf("MarshalYAML() error = %v", err)
	}

	reloaded, err := config.LoadFromYAML(raw)
	if err != nil {
		t.Fatalf("LoadFromYAML(round trip) error = %v\n---\n%s", err, raw)
	}

	route := reloaded.Routes["coding"]
	if !route.IsWrapper() || len(route.Members) != 2 {
		t.Fatalf("round-tripped members = %v, want two ordered members\n---\n%s", route.Members, raw)
	}
	if route.Members[0] != (config.RouteMember{Provider: "hosted", Model: "balanced"}) ||
		route.Members[1] != (config.RouteMember{Provider: "agent-a", Model: "fast"}) {
		t.Fatalf("round-tripped member order = %v\n---\n%s", route.Members, raw)
	}
	if !reloaded.ProviderDefs["agent-a"].Managed {
		t.Fatal("round-tripped provider lost managed flag")
	}
	if got := reloaded.ProviderDefs["agent-a"].AllowedOffers; len(got) != 1 || got[0] != "fast" {
		t.Fatalf("round-tripped allowlist = %v, want [fast]\n---\n%s", got, raw)
	}
	if !reloaded.ProviderDefs["hosted"].Offers[0].Disabled {
		t.Fatalf("round-tripped offer lost disabled flag\n---\n%s", raw)
	}
	if reloaded.Routes["legacy-single"].IsWrapper() {
		t.Fatal("legacy route became a wrapper after round trip")
	}
}

// TestOrderedWrapperAdvertisesFirstAvailableMemberPricing keeps the advertised
// wrapper price and pair on the first member that can serve, so a disabled
// first member never defines what the catalog promises.
func TestOrderedWrapperAdvertisesFirstAvailableMemberPricing(t *testing.T) {
	cfg, err := config.LoadFromYAML([]byte(`
mode: Transform
models:
  fast:
    context_window: 128000
  balanced:
    context_window: 200000
providers:
  hosted:
    base_url: https://hosted.example.test
    api_key: sk-hosted
    offers:
      - model: balanced
        enabled: false
        pricing:
          input_price: 99.0
  agent-a:
    base_url: https://agent-a.example.test
    api_key: sk-agent-a
    offers:
      - model: fast
        pricing:
          input_price: 1.0
routes:
  coding:
    members:
      - provider: hosted
        model: balanced
      - provider: agent-a
        model: fast
`))
	if err != nil {
		t.Fatalf("LoadFromYAML() error = %v", err)
	}
	route := cfg.Routes["coding"]
	if route.InputPrice != 1.0 {
		t.Fatalf("advertised input price = %v, want the first available member's 1.0", route.InputPrice)
	}
	// Public metadata follows the first eligible member.
	if route.Provider != "agent-a" || route.Model != "fast" || route.ContextWindow != 128000 {
		t.Fatalf("available pair = %s/%s, want agent-a/fast", route.Provider, route.Model)
	}
}

func TestManagedOfferPublishedReferenceRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		provider, model string
		valid           bool
	}{
		{"agent-a", "foo(other)", false},
		{"agent/a", "foo", false},
		{"agent-a", "nested/foo", true},
		{"agent-a", "foo(v2)/text", true},
	} {
		t.Run(tc.provider+"/"+tc.model, func(t *testing.T) {
			seed := strings.NewReplacer("agent-a", tc.provider, "fast", tc.model).Replace(strings.ReplaceAll(orderedRoutingLegacyYAML, "  legacy-shorthand: agent-a/fast", ""))
			if _, err := config.LoadFromYAML([]byte(seed)); err != nil {
				t.Fatalf("legacy: %v", err)
			}
			seed = strings.Replace(seed, "    offers:", "    managed: true\n    offers:", 1)
			_, err := config.LoadFromYAML([]byte(seed))
			if (err == nil) != tc.valid {
				t.Fatalf("managed validation = %v, want valid=%t", err, tc.valid)
			}
		})
	}
}

func TestManagedProviderReservesUnknownDirectReferences(t *testing.T) {
	seed := strings.Replace(orderedRoutingLegacyYAML, "    offers:\n", "    managed: true\n    offers:\n", 1)
	for _, alias := range []string{"agent-a/unknown", "unknown(agent-a)"} {
		for _, route := range []string{"hosted/balanced", "\n    members:\n      - provider: hosted\n        model: balanced"} {
			if _, err := config.LoadFromYAML([]byte(seed + "  " + alias + ": " + route + "\n")); err == nil {
				t.Errorf("accepted route %s = %s in a managed provider namespace", alias, route)
			}
		}
	}
}

func TestPersistedRoutingGrandfathersUnsafeLegacyEntries(t *testing.T) {
	seed := strings.Replace(orderedRoutingLegacyYAML, "routes:\n", `  acp-a:
    protocol: acp
    managed: true
    acp: {runner_id: shared, address: localhost:1, ca_file: old-ca}
  acp-b:
    protocol: acp
    managed: true
    acp: {runner_id: shared, address: localhost:2, ca_file: new-ca}
routes:
  old-acp-alias: acp-a/unknown
  acp-a/unknown: hosted/balanced
  unknown-wrapper(acp-a):
    members:
      - provider: hosted
        model: balanced
`, 1)
	before, err := config.LoadFromYAMLWithOptions([]byte(seed), config.LoadOptions{Persisted: true})
	if err != nil {
		t.Fatal(err)
	}
	if before.Routes["old-acp-alias"].Provider != "acp-a" || before.ProviderDefs["hosted"].BaseURL == "" {
		t.Fatal("compatibility load lost the route or HTTP provider")
	}
	candidate := before.ToFileConfig()
	candidate.Defaults.SystemPrompt = "an unrelated edit"
	if _, err := config.FromFileConfigWithOptions(candidate, config.LoadOptions{Previous: &before}); err != nil {
		t.Fatalf("unrelated edit blocked: %v", err)
	}
	candidate.Routes["new-acp-alias"] = candidate.Routes["old-acp-alias"]
	if _, err := config.FromFileConfigWithOptions(candidate, config.LoadOptions{Previous: &before}); err == nil {
		t.Fatal("new unknown ACP alias was accepted")
	}
	delete(candidate.Routes, "new-acp-alias")
	p := candidate.Providers["acp-b"]
	p.ACP.CAFile = "third-ca"
	candidate.Providers["acp-b"] = p
	if _, err := config.FromFileConfigWithOptions(candidate, config.LoadOptions{Previous: &before}); err == nil {
		t.Fatal("new conflicting CA was accepted")
	}
}

func TestPersistedUnmanagedACPLoadsFailClosed(t *testing.T) {
	seed := strings.Replace(orderedRoutingLegacyYAML, "routes:\n", `  old-acp:
    protocol: acp
    managed: false
    allowed_offers: [fast]
    offers:
      - model: fast
    acp: {runner_id: runner, address: localhost:1}
routes:
  old-acp-alias: old-acp/unknown
`, 1)
	cfg, err := config.LoadFromYAMLWithOptions([]byte(seed), config.LoadOptions{Persisted: true})
	if err != nil {
		t.Fatal(err)
	}
	if def := cfg.ProviderDefs["old-acp"]; !def.Managed || def.OfferAvailability("fast") == config.OfferAvailable {
		t.Fatalf("legacy unmanaged ACP became available: %+v", def)
	}
	if cfg.ProviderDefs["hosted"].BaseURL == "" {
		t.Fatal("HTTP provider was lost")
	}
	if _, err := config.LoadFromYAML([]byte(seed)); err == nil {
		t.Fatal("new unmanaged ACP configuration was accepted")
	}
}

func TestManagedProviderReservesBareOfferFromSingleTargetAlias(t *testing.T) {
	seed := strings.Replace(orderedRoutingLegacyYAML, "    offers:\n", "    managed: true\n    offers:\n", 1)
	if _, err := config.LoadFromYAML([]byte(seed + "  fast: hosted/balanced\n")); err == nil {
		t.Fatal("single-target alias shadowed a bare managed offer")
	}
}

// TestACPMCPListSurvivesLoadAndMirror proves the administrator-approved MCP
// server names are parsed from the seed, carried into the internal reference and
// written back by the mirror instead of being dropped (which would silently
// disable server-side tools on every save).
func TestACPMCPListSurvivesLoadAndMirror(t *testing.T) {
	seed := strings.Replace(orderedRoutingLegacyYAML, "routes:\n", `  agent-acp:
    protocol: acp
    managed: true
    allowed_offers: [fast]
    offers:
      - model: fast
    acp:
      runner_id: runner-1
      address: runner.internal:7443
      profile_id: opencode
      mcp: [docs, search]
routes:
`, 1)
	cfg, err := config.LoadFromYAML([]byte(seed))
	if err != nil {
		t.Fatalf("LoadFromYAML() error = %v", err)
	}
	def, ok := cfg.ProviderDefs["agent-acp"]
	if !ok || def.ACP == nil {
		t.Fatal("ACP provider reference was lost")
	}
	if len(def.ACP.MCP) != 2 || def.ACP.MCP[0] != "docs" || def.ACP.MCP[1] != "search" {
		t.Fatalf("ACP MCP = %v, want [docs search]", def.ACP.MCP)
	}

	file := cfg.ToFileConfig()
	written := file.Providers["agent-acp"]
	if written.ACP == nil || len(written.ACP.MCP) != 2 {
		t.Fatalf("mirror dropped the MCP list: %+v", written.ACP)
	}
	back, err := config.FromFileConfig(file)
	if err != nil {
		t.Fatalf("FromFileConfig() error = %v", err)
	}
	if got := back.ProviderDefs["agent-acp"].ACP.MCP; len(got) != 2 || got[0] != "docs" || got[1] != "search" {
		t.Fatalf("round trip lost the MCP list: %v", got)
	}
}
