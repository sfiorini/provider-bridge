package store

import "providerbridge/internal/config"

// casTestConfig is a minimal valid transform config used by the compare-and-swap
// and mirror tests.
func casTestConfig() config.Config {
	return config.Config{
		Mode:             config.ModeTransform,
		Addr:             "127.0.0.1:38440",
		AuthToken:        "console-token",
		LogLevel:         "info",
		LogFormat:        "text",
		DefaultModel:     "claude-sonnet",
		MaxSessions:      0,
		SessionTTL:       "24h",
		SystemPrompt:     "system",
		DefaultMaxTokens: 4096,
		Defaults: config.Defaults{
			Model:        "claude-sonnet",
			MaxTokens:    2048,
			SystemPrompt: "system",
		},
		Models: map[string]config.ModelDef{
			"claude-sonnet": {
				DisplayName:   "Claude Sonnet",
				ContextWindow: 200000,
			},
		},
		ProviderDefs: map[string]config.ProviderDef{
			"anthropic": {
				BaseURL:  "https://api.anthropic.com",
				APIKey:   "sk-ant-test",
				Version:  "2023-06-01",
				Protocol: config.ProtocolAnthropic,
				Offers: []config.OfferEntry{
					{
						Model:    "claude-sonnet",
						Priority: 1,
						Pricing: config.ModelPricing{
							InputPrice:  3,
							OutputPrice: 15,
						},
					},
				},
			},
		},
		Routes: map[string]config.RouteEntry{
			"claude-sonnet": {
				Provider: "anthropic",
				Model:    "claude-sonnet",
			},
		},
		WebSearchSupport: config.WebSearchSupportAuto,
		WebSearchMaxUses: 8,
		SearchMaxRounds:  5,
		Cache: config.CacheConfig{
			Mode:                     "automatic",
			TTL:                      "5m",
			PromptCaching:            true,
			AutomaticPromptCache:     true,
			ExplicitCacheBreakpoints: true,
			AllowRetentionDowngrade:  true,
			MaxBreakpoints:           4,
			MinCacheTokens:           1024,
			ExpectedReuse:            2,
			MinimumValueScore:        2048,
			MinBreakpointTokens:      1024,
		},
		Persistence: config.PersistenceConfig{ActiveProvider: "db_sqlite"},
	}
}

// orderedRoutingConfig carries every ordered-routing field at once: an ordered
// wrapper, a managed provider with a one-entry allowlist, and a disabled offer.
func orderedRoutingConfig() config.Config {
	cfg := casTestConfig()
	cfg.Models = map[string]config.ModelDef{
		"fast": {
			ContextWindow:   128000,
			MaxOutputTokens: 16000,
			DisplayName:     "Fast",
			InputModalities: []string{"text", "image"},
		},
		"balanced": {
			ContextWindow:   200000,
			MaxOutputTokens: 64000,
			DisplayName:     "Balanced",
			InputModalities: []string{"text"},
		},
	}
	cfg.ProviderDefs = map[string]config.ProviderDef{
		"agent-a": {
			BaseURL:       "https://agent-a.example.test",
			APIKey:        "sk-agent-a",
			Version:       "2023-06-01",
			Protocol:      config.ProtocolAnthropic,
			Managed:       true,
			AllowedOffers: []string{"fast"},
			Offers: []config.OfferEntry{
				{Model: "fast", Priority: 1},
			},
		},
		"hosted": {
			BaseURL:  "https://hosted.example.test",
			APIKey:   "sk-hosted",
			Version:  "2023-06-01",
			Protocol: config.ProtocolOpenAIChat,
			Offers: []config.OfferEntry{
				{Model: "balanced", Priority: 2, Disabled: true},
			},
		},
	}
	cfg.Routes = map[string]config.RouteEntry{
		"coding": {
			Provider: "hosted",
			Model:    "balanced",
			Members: []config.RouteMember{
				{Provider: "hosted", Model: "balanced"},
				{Provider: "agent-a", Model: "fast"},
			},
			DisplayName: "Coding",
		},
		"legacy-single": {
			Provider: "agent-a",
			Model:    "fast",
		},
	}
	cfg.DefaultModel = "legacy-single"
	cfg.Defaults.Model = "legacy-single"
	return cfg
}
