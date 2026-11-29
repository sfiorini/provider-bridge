package provider

import (
	"errors"
	"testing"

	"providerbridge/internal/config"
)

// orderedRoutingManager builds a manager with one legacy alias, one ordered
// wrapper, one managed provider with an allowlist and one disabled offer.
func orderedRoutingManager(t *testing.T) *ProviderManager {
	t.Helper()
	manager, err := NewProviderManager(map[string]ProviderConfig{
		"agent-a": {
			BaseURL:       "https://agent-a.example.test",
			APIKey:        "sk-agent-a",
			Managed:       true,
			AllowedOffers: []string{"fast"},
			Offers: []config.OfferEntry{
				{Model: "fast", UpstreamName: "fast-upstream", Priority: 1},
				{Model: "spare", UpstreamName: "spare-upstream", Priority: 5},
			},
			ModelNames: []string{"fast", "spare"},
		},
		"hosted": {
			BaseURL:  "https://hosted.example.test",
			APIKey:   "sk-hosted",
			Protocol: "openai-chat",
			Offers: []config.OfferEntry{
				{Model: "balanced", Priority: 2, Disabled: true},
				{Model: "cheap", UpstreamName: "cheap-upstream", Priority: 2},
			},
			ModelNames: []string{"balanced", "cheap"},
		},
	}, map[string]ModelRoute{
		"coding": {
			Members: []config.RouteMember{
				{Provider: "hosted", Model: "balanced"},
				{Provider: "agent-a", Model: "fast"},
				{Provider: "hosted", Model: "cheap"},
			},
			Provider: "hosted",
			Name:     "balanced",
		},
		"all-disabled": {
			Members: []config.RouteMember{
				{Provider: "hosted", Model: "balanced"},
			},
			Provider: "hosted",
			Name:     "balanced",
		},
		"legacy-single": {
			Provider: "agent-a",
			Name:     "fast-upstream",
		},
	})
	if err != nil {
		t.Fatalf("NewProviderManager() error = %v", err)
	}
	return manager
}

// TestResolveModelOrderedWrapperSkipsDisabledMembersInOrder covers the ordered
// resolution contract: saved order is preserved, disabled members are skipped in
// place (not reordered, not dropped silently) and every candidate reports its own
// offer slug.
func TestResolveModelOrderedWrapperSkipsDisabledMembersInOrder(t *testing.T) {
	manager := orderedRoutingManager(t)

	resolved, err := manager.ResolveModel("coding")
	if err != nil {
		t.Fatalf("ResolveModel(coding) error = %v", err)
	}
	if !resolved.Explicit {
		t.Fatal("ResolveModel(coding).Explicit = false, want true")
	}
	got := make([]string, 0, len(resolved.Candidates))
	for _, candidate := range resolved.Candidates {
		got = append(got, candidate.ProviderKey+"/"+candidate.UpstreamModel)
	}
	// hosted/balanced is disabled, so it is skipped; the remaining two keep
	// their saved relative order (agent-a before hosted/cheap).
	want := []string{"agent-a/fast-upstream", "hosted/cheap-upstream"}
	if len(got) != len(want) {
		t.Fatalf("candidates = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("candidates = %v, want %v (saved order)", got, want)
		}
	}
	if len(resolved.Skipped) != 1 {
		t.Fatalf("skipped = %v, want the disabled member", resolved.Skipped)
	}
	if resolved.Skipped[0].Provider != "hosted" || resolved.Skipped[0].Model != "balanced" ||
		resolved.Skipped[0].Reason != config.OfferDisabled || resolved.Skipped[0].Ordinal != 0 {
		t.Fatalf("skipped member = %+v, want ordinal 0 hosted/balanced disabled", resolved.Skipped[0])
	}
	if resolved.Candidates[0].ModelSlug != "fast" {
		t.Fatalf("candidate slug = %q, want fast", resolved.Candidates[0].ModelSlug)
	}
}

func TestResolveModelWrapperWithNoEnabledMembersFails(t *testing.T) {
	manager := orderedRoutingManager(t)

	_, err := manager.ResolveModel("all-disabled")
	if err == nil {
		t.Fatal("ResolveModel(all-disabled) error = nil, want a no-available-member error")
	}
	var noMember *NoAvailableMemberError
	if !errors.As(err, &noMember) {
		t.Fatalf("ResolveModel(all-disabled) error = %v, want *NoAvailableMemberError", err)
	}
	if noMember.Wrapper != "all-disabled" || len(noMember.Skipped) != 1 {
		t.Fatalf("no-available-member error = %+v", noMember)
	}
}

// TestResolveModelDirectRefRejectsDisabledAndNonAllowlisted covers every
// addressing syntax for a managed provider: the slug form, the parenthesised
// form and a legacy alias all refuse unavailable offers, and never fall back to
// a default.
func TestResolveModelDirectRefRejectsDisabledAndNonAllowlisted(t *testing.T) {
	manager := orderedRoutingManager(t)

	cases := []struct {
		model  string
		reason config.OfferAvailability
		model2 string
	}{
		{model: "agent-a/spare", reason: config.OfferNotAllowed, model2: "spare"},
		{model: "spare(agent-a)", reason: config.OfferNotAllowed, model2: "spare"},
		{model: "hosted/balanced", reason: config.OfferDisabled, model2: "balanced"},
		{model: "balanced(hosted)", reason: config.OfferDisabled, model2: "balanced"},
	}
	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			_, err := manager.ResolveModel(tc.model)
			if err == nil {
				t.Fatalf("ResolveModel(%q) error = nil, want an unavailable-offer error", tc.model)
			}
			var unavailable *UnavailableOfferError
			if !errors.As(err, &unavailable) {
				t.Fatalf("ResolveModel(%q) error = %v, want *UnavailableOfferError", tc.model, err)
			}
			if unavailable.Reason != tc.reason {
				t.Fatalf("ResolveModel(%q) reason = %q, want %q", tc.model, unavailable.Reason, tc.reason)
			}
			if unavailable.Model != tc.model2 {
				t.Fatalf("ResolveModel(%q) reported model = %q, want %q", tc.model, unavailable.Model, tc.model2)
			}
		})
	}

	// The allowlisted offer keeps resolving, and reports the offer slug.
	resolved, err := manager.ResolveModel("agent-a/fast")
	if err != nil {
		t.Fatalf("ResolveModel(agent-a/fast) error = %v", err)
	}
	if len(resolved.Candidates) != 1 {
		t.Fatalf("candidates = %v, want exactly one", resolved.Candidates)
	}
	// A public managed slug names its configured upstream.
	if resolved.Candidates[0].ModelSlug != "fast" || resolved.Candidates[0].UpstreamModel != "fast-upstream" {
		t.Fatalf("resolved candidate = %+v, want slug fast / upstream fast-upstream", resolved.Candidates[0])
	}

	// A legacy single-target alias to an allowlisted offer still works.
	legacy, err := manager.ResolveModel("legacy-single")
	if err != nil {
		t.Fatalf("ResolveModel(legacy-single) error = %v", err)
	}
	if legacy.Explicit {
		t.Fatal("legacy alias reported Explicit = true")
	}
	if legacy.Candidates[0].ProviderKey != "agent-a" {
		t.Fatalf("legacy candidate provider = %q", legacy.Candidates[0].ProviderKey)
	}
	clashing := manager.routes["legacy-single"]
	clashing.Name = "spare-upstream"
	manager.routes["legacy-single"] = clashing
	if _, err := manager.ResolveModel("legacy-single"); err == nil {
		t.Fatal("legacy alias pointing at a non-allowlisted offer resolved, want rejection")
	}
}

// TestResolveModelDynamicLookupPreservesLegacyPriorityAndDedupe pins the legacy
// behavior that ordered routing must not change: priority order, provider-key
// tiebreak, and disabled/not-allowed offers removed from the candidate list.
func TestResolveModelDynamicLookupPreservesLegacyPriorityAndDedupe(t *testing.T) {
	manager, err := NewProviderManager(map[string]ProviderConfig{
		"alpha": {
			BaseURL: "https://alpha.example.test",
			APIKey:  "k-alpha",
			Offers: []config.OfferEntry{
				{Model: "shared", Priority: 2},
			},
			ModelNames: []string{"shared"},
		},
		"beta": {
			BaseURL: "https://beta.example.test",
			APIKey:  "k-beta",
			Offers: []config.OfferEntry{
				{Model: "shared", Priority: 1},
				{Model: "off", Priority: 0, Disabled: true},
			},
			ModelNames: []string{"shared", "off"},
		},
		"gamma": {
			BaseURL: "https://gamma.example.test",
			APIKey:  "k-gamma",
			Offers: []config.OfferEntry{
				{Model: "shared", Priority: 1},
			},
			ModelNames: []string{"shared"},
		},
	}, nil)
	if err != nil {
		t.Fatalf("NewProviderManager() error = %v", err)
	}

	resolved, err := manager.ResolveModel("shared")
	if err != nil {
		t.Fatalf("ResolveModel(shared) error = %v", err)
	}
	got := make([]string, 0, len(resolved.Candidates))
	for _, candidate := range resolved.Candidates {
		got = append(got, candidate.ProviderKey)
	}
	// beta and gamma share priority 1, so the provider-key tiebreak decides;
	// alpha (priority 2) comes last.
	want := []string{"beta", "gamma", "alpha"}
	if len(got) != len(want) {
		t.Fatalf("candidates = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("candidates = %v, want %v", got, want)
		}
	}
	if resolved.Explicit {
		t.Fatal("dynamic lookup reported Explicit = true")
	}

	if _, err := manager.ResolveModel("off"); err == nil {
		t.Fatal("ResolveModel(off) resolved a disabled offer, want rejection")
	}
}

// TestLegacyConfigWithoutOrderedFieldsResolvesIdentically guards the acceptance
// requirement that resolution for a pre-change configuration is unchanged.
func TestLegacyConfigWithoutOrderedFieldsResolvesIdentically(t *testing.T) {
	cfg := config.Config{
		Mode: config.ModeTransform,
		Models: map[string]config.ModelDef{
			"sonnet": {ContextWindow: 200000},
		},
		ProviderDefs: map[string]config.ProviderDef{
			"anthropic": {
				BaseURL: "https://api.anthropic.com",
				APIKey:  "sk-ant",
				Offers: []config.OfferEntry{
					{Model: "sonnet", UpstreamName: "claude-sonnet-4", Priority: 1},
				},
			},
		},
		Routes: map[string]config.RouteEntry{
			"claude-sonnet": {Provider: "anthropic", Model: "sonnet"},
		},
	}

	defs := BuildProviderDefsFromConfig(config.ProviderFromGlobalConfig(&cfg))
	routes := BuildModelRoutesFromConfig(config.ProviderFromGlobalConfig(&cfg))
	manager, err := NewProviderManager(defs, routes)
	if err != nil {
		t.Fatalf("NewProviderManager() error = %v", err)
	}

	if routes["claude-sonnet"].Members != nil {
		t.Fatal("legacy route gained a membership list")
	}
	if defs["anthropic"].Managed {
		t.Fatal("legacy provider became managed")
	}
	resolved, err := manager.ResolveModel("claude-sonnet")
	if err != nil {
		t.Fatalf("ResolveModel(claude-sonnet) error = %v", err)
	}
	if resolved.Explicit {
		t.Fatal("legacy alias reported Explicit = true")
	}
	if len(resolved.Candidates) != 1 {
		t.Fatalf("candidates = %v, want one", resolved.Candidates)
	}
	candidate := resolved.Candidates[0]
	// The alias carries the upstream name resolved by the config layer.
	if candidate.ProviderKey != "anthropic" || candidate.UpstreamModel != "sonnet" ||
		candidate.ModelSlug != "sonnet" || candidate.Protocol != "anthropic" {
		t.Fatalf("legacy candidate = %+v", candidate)
	}

	// The direct reference and the arbitrary-model passthrough are unchanged.
	if _, err := manager.ResolveModel("anthropic/claude-sonnet-4"); err != nil {
		t.Fatalf("ResolveModel(anthropic/claude-sonnet-4) error = %v", err)
	}
	if _, err := manager.ResolveModel("sonnet(anthropic)"); err != nil {
		t.Fatalf("ResolveModel(sonnet(anthropic)) error = %v", err)
	}
}

// TestClientForRejectsManagedDisabledTarget keeps the legacy ClientFor entry
// point consistent with ResolveModel for managed/disabled offers.
func TestClientForRejectsManagedDisabledTarget(t *testing.T) {
	manager := orderedRoutingManager(t)

	if _, _, err := manager.ClientFor("agent-a/spare"); err == nil {
		t.Fatal("ClientFor(agent-a/spare) accepted a non-allowlisted offer")
	}
	if _, _, err := manager.ClientFor("hosted/balanced"); err == nil {
		t.Fatal("ClientFor(hosted/balanced) accepted a disabled offer")
	}
	if _, _, err := manager.ClientFor("agent-a/fast"); err != nil {
		t.Fatalf("ClientFor(agent-a/fast) error = %v", err)
	}
}

// TestModelIdentityHelpersFollowTheAvailableMember keeps the legacy identity
// helpers (used by the existing dispatch for protocol/model selection) pointing
// at the member that would actually serve, not a disabled first member.
func TestModelIdentityHelpersFollowTheAvailableMember(t *testing.T) {
	manager := orderedRoutingManager(t)

	// coding's first member (hosted/balanced) is disabled, so identity must come
	// from the next available member (agent-a/fast).
	if got := manager.ProtocolForModel("coding"); got != "anthropic" {
		t.Fatalf("ProtocolForModel(coding) = %q, want anthropic (skipping the disabled first member)", got)
	}
	if got := manager.UpstreamModelFor("coding"); got != "fast-upstream" {
		t.Fatalf("UpstreamModelFor(coding) = %q, want fast-upstream", got)
	}
	if got := manager.ProviderKeyForModel("coding"); got != "agent-a" {
		t.Fatalf("ProviderKeyForModel(coding) = %q, want agent-a", got)
	}
	providerKey, upstream, ok := manager.ProviderAndUpstreamForModel("coding")
	if !ok || providerKey != "agent-a" || upstream != "fast-upstream" {
		t.Fatalf("ProviderAndUpstreamForModel(coding) = (%q,%q,%v), want (agent-a,fast-upstream,true)", providerKey, upstream, ok)
	}

	// A wrapper with nothing available falls back to its stored first pair
	// rather than panicking; resolution itself already reports the failure.
	if got := manager.ProtocolForModel("all-disabled"); got != "openai-chat" {
		t.Fatalf("ProtocolForModel(all-disabled) = %q, want openai-chat (stored first member)", got)
	}
}

func TestArbitraryReferencesAndEmptyManagedCatalog(t *testing.T) {
	pm := orderedRoutingManager(t)
	for _, name := range []string{"fast", "fast-upstream", "agent-a/fast", "fast(agent-a)"} {
		resolved, err := pm.ResolveModel(name)
		if err != nil || resolved.Candidates[0].UpstreamModel != "fast-upstream" {
			t.Fatalf("managed lookup %q: %v %v", name, resolved, err)
		}
	}
	pm.defaultK = "hosted"
	for _, name := range []string{"hosted/arbitrary", "arbitrary(hosted)", "arbitrary"} {
		upstream, _, err := pm.ClientFor(name)
		if err != nil || upstream != "arbitrary" {
			t.Fatalf("legacy %q: %q %v", name, upstream, err)
		}
	}
	empty := pm.providers["agent-a"]
	empty.Offers = nil
	pm.providers["agent-a"] = empty
	pm.defaultK = "agent-a"
	for _, name := range []string{"agent-a/fast", "fast(agent-a)", "fast", "legacy-single"} {
		if _, _, err := pm.ClientFor(name); err == nil {
			t.Fatalf("empty managed provider accepted %q", name)
		}
	}
}

func TestACPReferenceResolutionRequiresKnownManagedOffer(t *testing.T) {
	agent := ProviderConfig{
		Protocol:   config.ProtocolACP,
		Managed:    true,
		ModelNames: []string{"unknown"},
		Offers:     []config.OfferEntry{{Model: "not-enabled", UpstreamName: "vendor/option"}},
	}
	configs := map[string]ProviderConfig{
		"agent":   agent,
		"default": {BaseURL: "https://default.example.test", APIKey: "fixture"},
	}
	routes := map[string]ModelRoute{
		"unknown-alias":   {Provider: "agent", Name: "unknown"},
		"unknown-wrapper": {Members: []config.RouteMember{{Provider: "agent", Model: "unknown"}}},
	}
	manager, err := NewProviderManager(configs, routes)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"agent/unknown", "unknown(agent)", "unknown-alias", "unknown-wrapper", "vendor/option(agent)"} {
		if _, err := manager.ResolveModel(name); err == nil {
			t.Errorf("ResolveModel(%q) accepted an unavailable ACP offer", name)
		}
		if _, _, err := manager.ClientFor(name); err == nil {
			t.Errorf("ClientFor(%q) accepted or fell back for an unavailable ACP offer", name)
		}
	}
	for _, name := range []string{"unknown", "not-enabled"} {
		if _, err := manager.ResolveModel(name); err == nil {
			t.Errorf("reverse lookup accepted %q", name)
		}
	}

	delete(configs, "default")
	manager, err = NewProviderManager(configs, nil)
	if err != nil {
		t.Fatal(err)
	}
	var unavailable *UnavailableOfferError
	if _, _, err := manager.ClientFor("unknown"); !errors.As(err, &unavailable) || unavailable.Reason != config.OfferUnknown {
		t.Fatalf("ACP default accepted or misclassified an unknown offer: %v", err)
	}
	agent.Managed = false
	configs["agent"] = agent
	if _, err := NewProviderManager(configs, nil); err == nil {
		t.Fatal("provider manager accepted an unmanaged ACP provider")
	}
}

func TestPersistedAliasesCannotShadowManagedDirectReferences(t *testing.T) {
	pm, err := NewProviderManager(map[string]ProviderConfig{
		"acp":     {Protocol: config.ProtocolACP, Managed: true},
		"default": {BaseURL: "https://hosted.example.test", APIKey: "fixture"},
	}, map[string]ModelRoute{
		"acp/unknown":  {Provider: "default", Name: "hosted"},
		"unknown(acp)": {Members: []config.RouteMember{{Provider: "default", Model: "hosted"}}},
		"legacy-acp":   {Provider: "acp", Name: "unknown"},
		"hosted-route": {Provider: "default", Name: "hosted"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"acp/unknown", "unknown(acp)", "legacy-acp"} {
		_, err := pm.ResolveModel(name)
		var unavailable *UnavailableOfferError
		if !errors.As(err, &unavailable) || unavailable.Reason != config.OfferUnknown {
			t.Errorf("ResolveModel(%q) = %v, want unknown managed offer", name, err)
		}
		if _, _, err := pm.ClientFor(name); !errors.As(err, &unavailable) {
			t.Errorf("ClientFor(%q) = %v, want unknown managed offer", name, err)
		}
	}
	if _, err := pm.ResolveModel("hosted-route"); err != nil {
		t.Fatalf("HTTP route became unavailable: %v", err)
	}
}

func TestPersistedAliasesCannotShadowBareManagedOffers(t *testing.T) {
	manager, err := NewProviderManager(map[string]ProviderConfig{
		"managed": {
			BaseURL: "https://managed.example.test", APIKey: "fixture", Managed: true,
			AllowedOffers: []string{"available"},
			Offers: []config.OfferEntry{
				{Model: "available", UpstreamName: "vendor/option"},
				{Model: "blocked", Disabled: true},
			},
		},
		"hosted": {
			BaseURL: "https://hosted.example.test", APIKey: "fixture",
			ModelNames: []string{"working"},
		},
	}, map[string]ModelRoute{
		"available":     {Provider: "hosted", Name: "wrong"},
		"vendor/option": {Provider: "hosted", Name: "wrong"},
		"blocked":       {Provider: "hosted", Name: "wrong"},
		"http-route":    {Provider: "hosted", Name: "working"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"available", "vendor/option"} {
		resolved, err := manager.ResolveModel(name)
		if err != nil || len(resolved.Candidates) != 1 ||
			resolved.Candidates[0].ProviderKey != "managed" || resolved.Candidates[0].UpstreamModel != "vendor/option" {
			t.Fatalf("ResolveModel(%q) = %+v, %v", name, resolved, err)
		}
		if model, _, err := manager.ClientFor(name); err != nil || model != "vendor/option" {
			t.Fatalf("ClientFor(%q) returned %q, %v", name, model, err)
		}
	}
	if _, err := manager.ResolveModel("blocked"); err == nil {
		t.Fatal("a disabled managed bare name reached an HTTP fallback")
	}
	if _, _, err := manager.ClientFor("blocked"); err == nil {
		t.Fatal("a disabled managed bare name reached a default client")
	}
	if _, err := manager.ResolveModel("http-route"); err != nil {
		t.Fatalf("unrelated HTTP route unavailable: %v", err)
	}
}
