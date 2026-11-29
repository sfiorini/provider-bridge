// Package provider manages multiple upstream LLM providers and routes
// requests to the correct provider based on the requested model.
package provider

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"

	"providerbridge/internal/config"
	"providerbridge/internal/modelref"
	"providerbridge/internal/protocol/anthropic"
)

// HTTPConfig controls the HTTP connection pool for a provider.
type HTTPConfig struct {
	MaxIdleConnsPerHost int    `yaml:"max_idle_conns_per_host"`
	IdleConnTimeout     string `yaml:"idle_conn_timeout"`
}

// ModelMeta holds metadata for a model offered by a provider.
// Compatible with config.ModelMeta for cross-package usage.
type ModelMeta = config.ModelMeta

// ProviderConfig defines how to connect to a single upstream provider.
type ProviderConfig struct {
	BaseURL          string               `yaml:"base_url"`
	APIKey           string               `yaml:"api_key"`
	Version          string               `yaml:"version"`
	UserAgent        string               `yaml:"user_agent"`
	Protocol         string               // "anthropic" (default) or "openai-response"
	HTTP             HTTPConfig           `yaml:"http"`
	WebSearchSupport string               // "auto", "enabled", "disabled", "injected", or "" (inherit global)
	ModelNames       []string             // upstream model names for this provider
	Models           map[string]ModelMeta // full model metadata (upstream name -> meta) [deprecated: use Offers]
	Offers           []config.OfferEntry  // model offerings with pricing (replaces Models)
	ClientOverride   *http.Client         // optional HTTP client override (e.g. proxy-aware client)
	// Managed restricts direct references to AllowedOffers. Unmanaged providers
	// keep the legacy behavior of accepting any listed offer.
	Managed bool
	// AllowedOffers is the offer allowlist of a managed provider; empty means
	// nothing is directly addressable and it is ignored when Managed is false.
	AllowedOffers []string
	// ACP carries the runner/profile/credential reference for protocol "acp".
	// It is a copied value, never a live pointer into the config graph, so an
	// in-flight request keeps the reference it resolved against.
	ACP *config.ACPProviderConfig
}

// OfferAvailability classifies whether this provider may serve a model slug.
func (c ProviderConfig) OfferAvailability(modelSlug string) config.OfferAvailability {
	for _, offer := range c.Offers {
		if offer.Model != modelSlug {
			continue
		}
		if offer.Disabled {
			return config.OfferDisabled
		}
		if !c.Managed {
			return config.OfferAvailable
		}
		for _, allowed := range c.AllowedOffers {
			if allowed == modelSlug {
				return config.OfferAvailable
			}
		}
		return config.OfferNotAllowed
	}
	return config.OfferUnknown
}

// UpstreamNameFor returns the upstream model name of an offer (the slug itself
// when the offer declares no separate upstream name).
func (c ProviderConfig) UpstreamNameFor(modelSlug string) string {
	for _, offer := range c.Offers {
		if offer.Model == modelSlug {
			if offer.UpstreamName != "" {
				return offer.UpstreamName
			}
			return modelSlug
		}
	}
	return modelSlug
}

// OfferSlugForUpstream maps an upstream model name back to the offer slug, which
// is what allowlists and membership reference.
func (c ProviderConfig) OfferSlugForUpstream(upstreamName string) (string, bool) {
	for _, offer := range c.Offers {
		name := offer.UpstreamName
		if name == "" {
			name = offer.Model
		}
		if name == upstreamName {
			return offer.Model, true
		}
	}
	return "", false
}

// modelProviderEntry is a reverse-index entry: provider key + offer priority.
type modelProviderEntry struct {
	providerKey string
	modelSlug   string
	priority    int
}

// ModelRoute maps a model alias to a provider and an upstream model name.
type ModelRoute struct {
	Provider string `yaml:"provider"` // key in ProviderConfig map; empty means "default"
	Name     string `yaml:"name"`     // upstream model name
	// Members, when non-nil, makes this an ordered wrapper: resolution walks
	// the concrete provider/model pairs in saved order. Nil keeps the legacy
	// single-target semantics of Provider+Name.
	Members []config.RouteMember
}

// ProviderCandidate represents a candidate provider for a resolved model.
type ProviderCandidate struct {
	ProviderKey   string
	UpstreamModel string
	// ModelSlug is the offer slug for this candidate (what allowlists and
	// membership reference). It equals UpstreamModel for legacy offers with no
	// separate upstream name.
	ModelSlug string
	Protocol  string // "anthropic" | "openai-response"
	Client    ProviderClient
}

// SkippedMember records one wrapper member that resolves but cannot serve new
// requests. It keeps the saved ordinal so diagnostics can explain why an
// earlier member was passed over.
type SkippedMember struct {
	Ordinal  int
	Provider string
	Model    string
	Reason   config.OfferAvailability
}

// ResolvedRoute contains the result of model resolution.
type ResolvedRoute struct {
	Candidates []ProviderCandidate
	// Explicit reports that the request named an ordered wrapper, so the
	// candidates are the wrapper's membership in administrator order.
	Explicit bool
	// Skipped lists unavailable wrapper members in saved order.
	Skipped []SkippedMember
}

// Preferred returns the preferred (first) candidate when available.
func (r *ResolvedRoute) Preferred() (ProviderCandidate, bool) {
	if len(r.Candidates) == 0 {
		return ProviderCandidate{}, false
	}
	return r.Candidates[0], true
}

// ProviderManager manages multiple upstream provider clients and routes
// model aliases to the appropriate provider.

// anthropicClientAdapter wraps an *anthropic.Client to implement ProviderClient.
type anthropicClientAdapter struct {
	client *anthropic.Client
}

func normalizeAnthropicMessageRequest(req any) (anthropic.MessageRequest, error) {
	switch v := req.(type) {
	case anthropic.MessageRequest:
		return v, nil
	case *anthropic.MessageRequest:
		if v == nil {
			return anthropic.MessageRequest{}, fmt.Errorf("expected anthropic.MessageRequest, got nil *anthropic.MessageRequest")
		}
		return *v, nil
	default:
		return anthropic.MessageRequest{}, fmt.Errorf("expected anthropic.MessageRequest, got %T", req)
	}
}

func (a *anthropicClientAdapter) CreateMessage(ctx context.Context, req any) (any, error) {
	msgReq, err := normalizeAnthropicMessageRequest(req)
	if err != nil {
		return nil, err
	}
	return a.client.CreateMessage(ctx, msgReq)
}

func (a *anthropicClientAdapter) StreamMessage(ctx context.Context, req any) (<-chan any, error) {
	msgReq, err := normalizeAnthropicMessageRequest(req)
	if err != nil {
		return nil, err
	}
	stream, err := a.client.StreamMessage(ctx, msgReq)
	if err != nil {
		return nil, err
	}
	out := make(chan any)
	go func() {
		defer close(out)
		for {
			evt, err := stream.Next()
			if err != nil {
				return
			}
			out <- evt
		}
	}()
	return out, nil
}

func (a *anthropicClientAdapter) AnthropicClient() *anthropic.Client {
	return a.client
}

// NewAnthropicClientAdapter wraps an *anthropic.Client to satisfy ProviderClient.
func NewAnthropicClientAdapter(client *anthropic.Client) ProviderClient {
	return &anthropicClientAdapter{client: client}
}

type ProviderManager struct {
	mu             sync.RWMutex // guards field replacement during Reload
	clients        map[string]ProviderClient
	providers      map[string]ProviderConfig       // provider key -> config (for inspection)
	routes         map[string]ModelRoute           // model alias -> route
	defaultK       string                          // default provider key
	resolvedWS     map[string]string               // provider key -> resolved web search support
	modelProviders map[string][]modelProviderEntry // upstream model name -> (provider key, priority) (reverse index)

	apiKeys          map[string][]string     // provider key -> parsed API keys (len>1 => rotation)
	httpClients      map[string]*http.Client // provider key -> shared HTTP client (override or pool)
	managedBareNames map[string]bool
	activeIdx        map[string]int                       // provider key -> active key index (guarded by mu)
	keyClientPools   map[string]map[int]*anthropic.Client // provider key -> idx -> lazy typed client (guarded by mu)
	keyRotationStore KeyRotationStore
}

// NewProviderManager creates a ProviderManager from provider configs and model routes.
// providerCfgs: provider key -> ProviderConfig
// routes: model alias -> ModelRoute
func hasACPProvider(providerCfgs map[string]ProviderConfig) bool {
	for _, cfg := range providerCfgs {
		if cfg.Protocol == config.ProtocolACP {
			return true
		}
	}
	return false
}

func NewProviderManager(providerCfgs map[string]ProviderConfig, routes map[string]ModelRoute) (*ProviderManager, error) {
	pm := &ProviderManager{
		clients:        make(map[string]ProviderClient, len(providerCfgs)),
		providers:      providerCfgs,
		routes:         make(map[string]ModelRoute, len(routes)),
		resolvedWS:     make(map[string]string, len(providerCfgs)),
		apiKeys:        make(map[string][]string, len(providerCfgs)),
		httpClients:    make(map[string]*http.Client, len(providerCfgs)),
		activeIdx:      make(map[string]int, len(providerCfgs)),
		keyClientPools: make(map[string]map[int]*anthropic.Client, len(providerCfgs)),
	}

	pm.managedBareNames = make(map[string]bool)
	for _, cfg := range providerCfgs {
		if cfg.Managed {
			for _, offer := range cfg.Offers {
				pm.managedBareNames[offer.Model] = true
				pm.managedBareNames[offer.UpstreamName] = true
			}
		}
	}
	delete(pm.managedBareNames, "")

	// Persisted aliases can predate the managed namespace reservation.
	// Keep those graph entries out of the runtime routing table.
	for alias, route := range routes {
		if key, _ := ParseModelRef(alias); !providerCfgs[key].Managed && !pm.managedBareNames[alias] {
			pm.routes[alias] = route
		}
	}

	// Build clients for each provider config. ACP providers are served by a
	// runner executor rather than an HTTP client, so they intentionally have no
	// base_url/api_key and are skipped here; their offers still participate in
	// catalog resolution once an ACP executor is registered.
	for key, cfg := range providerCfgs {
		if cfg.Protocol == config.ProtocolACP {
			if !cfg.Managed {
				return nil, fmt.Errorf("provider %q: ACP requires managed offers", key)
			}
			continue
		}
		if cfg.BaseURL == "" {
			return nil, fmt.Errorf("provider %q: base_url is required", key)
		}
		httpClient := cfg.ClientOverride
		if httpClient == nil {
			httpClient = newHTTPClient(cfg.HTTP)
		}
		keys := config.SplitAPIKeys(cfg.APIKey)
		if len(keys) == 0 {
			return nil, fmt.Errorf("provider %q: api_key is required", key)
		}
		pm.apiKeys[key] = keys
		pm.httpClients[key] = httpClient
		if len(keys) > 1 {
			pm.clients[key] = &rotatingProviderClient{typed: &rotatingAnthropicClient{pm: pm, providerKey: key}}
		} else {
			// Use the parsed key, not the raw config string: SplitAPIKeys
			// trims surrounding whitespace, so this matches the key the
			// chat/dispatch paths send via ProviderAPIKey.
			pm.clients[key] = &anthropicClientAdapter{client: anthropic.NewClient(anthropic.ClientConfig{
				BaseURL:   cfg.BaseURL,
				APIKey:    keys[0],
				Version:   cfg.Version,
				UserAgent: cfg.UserAgent,
				Client:    httpClient,
			})}
		}
	}

	// Pick the default key.
	if _, hasDefault := providerCfgs["default"]; hasDefault {
		pm.defaultK = "default"
	} else if len(providerCfgs) == 1 {
		for k := range providerCfgs {
			pm.defaultK = k
		}
	}

	if len(pm.clients) == 0 && !hasACPProvider(providerCfgs) {
		return nil, fmt.Errorf("at least one provider must be configured")
	}
	// Build reverse index: model name -> provider keys (for dynamic model routing).
	pm.modelProviders = make(map[string][]modelProviderEntry, len(providerCfgs))
	for key, cfg := range providerCfgs {
		// Build set of model names already covered by Offers (with proper priority).
		offerModels := make(map[string]bool, len(cfg.Offers))
		for _, offer := range cfg.Offers {
			m := offer.Model
			if m == "" {
				m = offer.UpstreamName
			}
			if m != "" {
				offerModels[m] = true
			}
		}
		// Index from ModelNames (backward compat), skipping models already in Offers.
		for _, modelName := range cfg.ModelNames {
			if cfg.Managed || offerModels[modelName] {
				continue
			}
			pm.modelProviders[modelName] = append(pm.modelProviders[modelName], modelProviderEntry{providerKey: key, modelSlug: modelName, priority: 0})
		}
		// Index from Offers with actual priority.
		for _, offer := range cfg.Offers {
			modelName := offer.Model
			if modelName == "" {
				modelName = offer.UpstreamName
			}
			if modelName != "" {
				entry := modelProviderEntry{providerKey: key, modelSlug: offer.Model, priority: offer.Priority}
				pm.modelProviders[modelName] = append(pm.modelProviders[modelName], entry)
				if cfg.Managed && offer.UpstreamName != "" && offer.UpstreamName != modelName {
					pm.modelProviders[offer.UpstreamName] = append(pm.modelProviders[offer.UpstreamName], entry)
				}
			}
		}
	}
	return pm, nil
}

// Reload atomically replaces the internal state by building a new
// ProviderManager from the given config. If building fails, the
// existing state is preserved and an error is returned.
func (pm *ProviderManager) Reload(cfg config.ProviderConfig) error {
	// Convert config.ProviderDefs to provider.ProviderConfig map.
	providerDefs := make(map[string]ProviderConfig, len(cfg.Providers))
	for key, def := range cfg.Providers {
		modelNames := make([]string, 0, len(def.Models))
		for name := range def.Models {
			modelNames = append(modelNames, name)
		}
		models := make(map[string]ModelMeta, len(def.Models))
		for name, meta := range def.Models {
			models[name] = ModelMeta(meta)
		}
		providerDefs[key] = ProviderConfig{
			BaseURL:          def.BaseURL,
			APIKey:           def.APIKey,
			Version:          def.Version,
			UserAgent:        def.UserAgent,
			Protocol:         def.Protocol,
			WebSearchSupport: string(def.WebSearchSupport),
			ModelNames:       modelNames,
			Models:           models,
			Offers:           def.Offers,
			Managed:          def.Managed,
			AllowedOffers:    append([]string(nil), def.AllowedOffers...),
			ACP:              copyACPProviderConfig(def.ACP),
		}
	}

	// Convert config.RouteEntry to provider.ModelRoute map.
	modelRoutes := make(map[string]ModelRoute, len(cfg.Routes))
	for alias, route := range cfg.Routes {
		modelRoute := ModelRoute{
			Provider: route.Provider,
			Name:     route.Model,
		}
		if route.Members != nil {
			modelRoute.Members = append([]config.RouteMember(nil), route.Members...)
		}
		modelRoutes[alias] = modelRoute
	}

	// Build the new manager (validates + creates clients).
	newPM, err := NewProviderManager(providerDefs, modelRoutes)
	if err != nil {
		return err
	}

	// Atomically replace fields under lock.
	pm.mu.Lock()
	defer pm.mu.Unlock()
	// Preserve key rotation state across reloads: the store pointer moves to
	// the new manager; the active index survives when the new key list still
	// has that index. Out-of-range indexes clamp to 0 — the same rule
	// SetKeyRotationStore applies to a persisted index at restart, keeping
	// reload and restart behavior identical.
	newPM.keyRotationStore = pm.keyRotationStore
	for key, idx := range pm.activeIdx {
		n := len(newPM.apiKeys[key])
		if n == 0 {
			continue
		}
		if idx < 0 || idx >= n {
			idx = 0
		}
		newPM.activeIdx[key] = idx
	}
	pm.clients = newPM.clients
	pm.providers = newPM.providers
	pm.routes = newPM.routes
	pm.managedBareNames = newPM.managedBareNames
	pm.defaultK = newPM.defaultK
	pm.resolvedWS = newPM.resolvedWS
	pm.modelProviders = newPM.modelProviders
	pm.apiKeys = newPM.apiKeys
	pm.httpClients = newPM.httpClients
	pm.activeIdx = newPM.activeIdx
	pm.keyClientPools = newPM.keyClientPools
	pm.keyRotationStore = newPM.keyRotationStore
	return nil
}

// ClientFor returns the anthropic.Client and upstream model name for a given model alias.
// It returns the default provider if the alias is not explicitly routed.
func (pm *ProviderManager) ClientFor(modelAlias string) (string, ProviderClient, error) {
	// Direct provider/model reference.
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	provider, upstream := ParseModelRef(modelAlias)
	if provider != "" {
		if client, ok := pm.clients[provider]; ok {
			if err := pm.checkDirectRefAvailability(provider, upstream, modelAlias); err != nil {
				return "", nil, err
			}
			return pm.directUpstream(provider, upstream), client, nil
		}
	}

	// A reserved direct reference cannot fall through to an alias or a
	// default client (including when the ACP provider has no HTTP client).
	if pm.providers[provider].Managed {
		if err := pm.checkDirectRefAvailability(provider, upstream, modelAlias); err != nil {
			return "", nil, err
		}
		return "", nil, fmt.Errorf("provider %q has no HTTP client", provider)
	}
	route, ok := pm.routes[modelAlias]
	if !ok {
		if pm.managedBareNames[modelAlias] {
			resolved, err := pm.resolveModelInline(modelAlias)
			if err != nil {
				return "", nil, err
			}
			first := resolved.Candidates[0]
			if first.Client == nil {
				// An ACP offer resolves without an HTTP client: it has no HTTP
				// dispatch path, and returning a nil client would be a trap for
				// callers that only speak HTTP.
				return "", nil, fmt.Errorf("provider %q has no HTTP client for model %q", first.ProviderKey, modelAlias)
			}
			return first.UpstreamModel, first.Client, nil
		}
		// No explicit route: use default provider with the model name as-is.
		if err := pm.checkDirectRefAvailability(pm.defaultK, modelAlias, modelAlias); err != nil {
			return "", nil, err
		}
		client, ok := pm.clients[pm.defaultK]
		if !ok {
			return "", nil, fmt.Errorf("no route for model %q and no default provider", modelAlias)
		}
		return pm.directUpstream(pm.defaultK, modelAlias), client, nil
	}

	if route.Members != nil {
		resolved, err := pm.resolveWrapperInline(modelAlias, route)
		if err != nil {
			return "", nil, err
		}
		preferred := resolved.Candidates[0]
		if preferred.Client == nil {
			return "", nil, fmt.Errorf("provider %q has no HTTP client for model %q", preferred.ProviderKey, modelAlias)
		}
		return preferred.UpstreamModel, preferred.Client, nil
	}

	providerKey := route.Provider
	if providerKey == "" {
		providerKey = pm.defaultK
	}
	if err := pm.checkLegacyAliasAvailability(providerKey, route.Name, modelAlias); err != nil {
		return "", nil, err
	}
	client, ok := pm.clients[providerKey]
	if !ok {
		return "", nil, fmt.Errorf("provider %q (referenced by model %q) not configured", providerKey, modelAlias)
	}
	return pm.directUpstream(providerKey, route.Name), client, nil
}

// ResolveModel resolves a model name to a ResolvedRoute with candidate providers.
// Priority:
//  1. Route alias (explicit routes map) — an ordered wrapper resolves to its
//     membership in saved order, a legacy alias to exactly one pair
//  2. Direct ref (provider/model or model(provider))
//  3. Dynamic model (reverse index from provider catalog ModelNames)
//
// Disabled offers and offers outside a managed provider's allowlist never
// serve: a wrapper skips them in order, while an explicitly addressed offer is
// rejected instead of being redirected to a default.
//
// Returns error if no candidates are found.
func (pm *ProviderManager) ResolveModel(modelName string) (*ResolvedRoute, error) {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	return pm.resolveModelInline(modelName)
}

func (pm *ProviderManager) resolveModelInline(modelName string) (*ResolvedRoute, error) {
	// 1. Route alias (outside any reserved managed provider namespace)
	if route, ok := pm.routes[modelName]; ok {
		if route.Members != nil {
			return pm.resolveWrapperInline(modelName, route)
		}
		providerKey := route.Provider
		if providerKey == "" {
			providerKey = pm.defaultK
		}
		if err := pm.checkLegacyAliasAvailability(providerKey, route.Name, modelName); err != nil {
			return nil, err
		}
		client := pm.clients[providerKey]
		if client == nil && !pm.clientlessACP(providerKey) {
			return nil, fmt.Errorf("provider %q (referenced by route %q) not configured", providerKey, modelName)
		}
		return &ResolvedRoute{
			Candidates: []ProviderCandidate{{
				ProviderKey:   providerKey,
				UpstreamModel: pm.directUpstream(providerKey, route.Name),
				ModelSlug:     pm.offerSlugInline(providerKey, route.Name),
				Protocol:      pm.protocolForKeyInline(providerKey),
				Client:        client,
			}},
		}, nil
	}

	// 2. Direct ref: provider/model or model(provider)
	providerKey, upstreamModel := ParseModelRef(modelName)
	_, knownProvider := pm.providers[providerKey]
	if providerKey != "" && (knownProvider || !pm.managedBareNames[modelName]) {
		if err := pm.checkDirectRefAvailability(providerKey, upstreamModel, modelName); err != nil {
			return nil, err
		}
		client, ok := pm.clients[providerKey]
		if !ok && !pm.clientlessACP(providerKey) {
			return nil, fmt.Errorf("provider %q not found for model reference %q", providerKey, modelName)
		}
		return &ResolvedRoute{
			Candidates: []ProviderCandidate{{
				ProviderKey:   providerKey,
				UpstreamModel: pm.directUpstream(providerKey, upstreamModel),
				ModelSlug:     pm.offerSlugInline(providerKey, upstreamModel),
				Protocol:      pm.protocolForKeyInline(providerKey),
				Client:        client,
			}},
		}, nil
	}

	// 3. Dynamic model: look up reverse index (provider catalog)
	if providerEntries, ok := pm.modelProviders[modelName]; ok && len(providerEntries) > 0 {
		sorted := make([]modelProviderEntry, len(providerEntries))
		copy(sorted, providerEntries)
		sort.Slice(sorted, func(i, j int) bool {
			pi := sorted[i].priority
			pj := sorted[j].priority
			if pi != pj {
				return pi < pj // lower priority = higher precedence (0 is highest)
			}
			return sorted[i].providerKey < sorted[j].providerKey // tiebreaker: provider key dictionary order
		})

		candidates := make([]ProviderCandidate, 0, len(sorted))
		for _, entry := range sorted {
			client := pm.clients[entry.providerKey]
			if client == nil && !pm.clientlessACP(entry.providerKey) {
				continue
			}
			if pm.checkDirectRefAvailability(entry.providerKey, entry.modelSlug, modelName) != nil {
				continue
			}
			candidates = append(candidates, ProviderCandidate{
				ProviderKey:   entry.providerKey,
				UpstreamModel: pm.directUpstream(entry.providerKey, modelName),
				ModelSlug:     entry.modelSlug,
				Protocol:      pm.protocolForKeyInline(entry.providerKey),
				Client:        client,
			})
		}
		if len(candidates) == 0 {
			return nil, fmt.Errorf("no available provider for model %q", modelName)
		}
		return &ResolvedRoute{Candidates: candidates}, nil
	}

	// 4. No match
	return nil, fmt.Errorf("no route or provider found for model %q", modelName)
}

// resolveWrapperInline expands an ordered wrapper into candidates. Caller must
// hold pm.mu (read lock).
func (pm *ProviderManager) resolveWrapperInline(modelName string, route ModelRoute) (*ResolvedRoute, error) {
	resolved := &ResolvedRoute{Explicit: true, Candidates: make([]ProviderCandidate, 0, len(route.Members))}
	for ordinal, member := range route.Members {
		skippedReason := config.OfferAvailable
		client := pm.clients[member.Provider]
		switch {
		case client == nil && !pm.clientlessACP(member.Provider):
			skippedReason = config.OfferUnknown
		default:
			skippedReason = pm.offerAvailabilityInline(member.Provider, member.Model)
		}
		if skippedReason != config.OfferAvailable {
			resolved.Skipped = append(resolved.Skipped, SkippedMember{
				Ordinal:  ordinal,
				Provider: member.Provider,
				Model:    member.Model,
				Reason:   skippedReason,
			})
			continue
		}
		resolved.Candidates = append(resolved.Candidates, ProviderCandidate{
			ProviderKey:   member.Provider,
			UpstreamModel: pm.offerUpstreamInline(member.Provider, member.Model),
			ModelSlug:     member.Model,
			Protocol:      pm.protocolForKeyInline(member.Provider),
			Client:        client,
		})
	}
	if len(resolved.Candidates) == 0 {
		return nil, &NoAvailableMemberError{Wrapper: modelName, Skipped: resolved.Skipped}
	}
	return resolved, nil
}

// clientlessACP reports whether a provider serves without an HTTP client. An
// ACP offer is executed by the ordered ACP member executor (a runner turn), so
// resolution must produce the candidate with a nil HTTP client instead of
// treating the provider as unknown.
func (pm *ProviderManager) clientlessACP(providerKey string) bool {
	cfg, ok := pm.providers[providerKey]
	return ok && cfg.Protocol == config.ProtocolACP
}

// offerAvailabilityInline reports offer availability for a provider key. A
// provider with no offer catalog at all keeps the legacy behavior (any model
// name is forwarded), so only providers that declare offers are checked.
func (pm *ProviderManager) offerAvailabilityInline(providerKey, modelSlug string) config.OfferAvailability {
	cfg, ok := pm.providers[providerKey]
	if !ok {
		return config.OfferUnknown
	}
	if !cfg.Managed && len(cfg.Offers) == 0 {
		return config.OfferAvailable
	}
	return cfg.OfferAvailability(modelSlug)
}

func (pm *ProviderManager) offerUpstreamInline(providerKey, modelSlug string) string {
	cfg, ok := pm.providers[providerKey]
	if !ok {
		return modelSlug
	}
	return cfg.UpstreamNameFor(modelSlug)
}

func (pm *ProviderManager) directUpstream(key, name string) string {
	cfg := pm.providers[key]
	if cfg.Managed {
		return cfg.UpstreamNameFor(name)
	}
	return name
}

// offerSlugInline maps an upstream model name back to its offer slug so callers
// can report the addressed model identity. Unknown names stay as they are.
func (pm *ProviderManager) offerSlugInline(providerKey, upstreamName string) string {
	cfg, ok := pm.providers[providerKey]
	if !ok || len(cfg.Offers) == 0 {
		return upstreamName
	}
	if cfg.Managed && cfg.OfferAvailability(upstreamName) != config.OfferUnknown {
		return upstreamName
	}
	if slug, ok := cfg.OfferSlugForUpstream(upstreamName); ok {
		return slug
	}
	return upstreamName
}

// checkDirectRefAvailability rejects an explicitly addressed offer that cannot
// serve. Legacy unmanaged providers with no managed/disabled offer keep working
// exactly as before.
func (pm *ProviderManager) checkDirectRefAvailability(providerKey, upstreamModel, requested string) error {
	slug := pm.offerSlugInline(providerKey, upstreamModel)
	switch pm.offerAvailabilityInline(providerKey, slug) {
	case config.OfferAvailable:
		return nil
	case config.OfferDisabled:
		return &UnavailableOfferError{Requested: requested, Provider: providerKey, Model: slug, Reason: config.OfferDisabled}
	case config.OfferNotAllowed:
		return &UnavailableOfferError{Requested: requested, Provider: providerKey, Model: slug, Reason: config.OfferNotAllowed}
	default:
		if !pm.providers[providerKey].Managed {
			// Unmanaged providers permit arbitrary upstream names.
			return nil
		}
		return &UnavailableOfferError{Requested: requested, Provider: providerKey, Model: slug, Reason: config.OfferUnknown}
	}
}

// checkLegacyAliasAvailability keeps a single-target alias from pointing at a
// disabled or disallowed offer. Legacy aliases whose provider declares no offer
// catalog are unaffected.
func (pm *ProviderManager) checkLegacyAliasAvailability(providerKey, upstreamModel, alias string) error {
	return pm.checkDirectRefAvailability(providerKey, upstreamModel, alias)
}

// ProbeWebSearch probes a specific model's provider for web_search support.
func (pm *ProviderManager) ProbeWebSearch(ctx context.Context, modelAlias string) (bool, error) {
	upstreamModel, client, err := pm.ClientFor(modelAlias)
	if err != nil {
		return false, err
	}
	accessor, ok := client.(AnthropicClientAccessor)
	if !ok {
		return false, fmt.Errorf("provider client for %q does not support web search probing", modelAlias)
	}
	return accessor.AnthropicClient().ProbeWebSearch(ctx, upstreamModel)
}

// ProbeWebSearchCandidate probes web_search support for a specific provider/model pair.
func (pm *ProviderManager) ProbeWebSearchCandidate(ctx context.Context, providerKey, upstreamModel string) (bool, error) {
	if providerKey == "" {
		return false, fmt.Errorf("provider key is required")
	}
	if upstreamModel == "" {
		return false, fmt.Errorf("upstream model is required")
	}
	client, err := pm.ClientForKey(providerKey)
	if err != nil {
		return false, err
	}
	accessor, ok := client.(AnthropicClientAccessor)
	if !ok {
		return false, fmt.Errorf("provider client for %q does not support web search probing", providerKey)
	}
	return accessor.AnthropicClient().ProbeWebSearch(ctx, upstreamModel)
}

// ProviderKeys returns all configured provider keys.
func (pm *ProviderManager) ProviderKeys() []string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	keys := make([]string, 0, len(pm.clients))
	for k := range pm.clients {
		keys = append(keys, k)
	}
	return keys
}

// DefaultKey returns the default provider key.
func (pm *ProviderManager) DefaultKey() string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	return pm.defaultK
}

// newHTTPClient creates an *http.Client with connection pooling configured.
func newHTTPClient(cfg HTTPConfig) *http.Client {
	maxIdle := cfg.MaxIdleConnsPerHost
	if maxIdle <= 0 {
		maxIdle = 4
	}

	idleTimeout := 90 * time.Second
	if cfg.IdleConnTimeout != "" {
		if d, err := time.ParseDuration(cfg.IdleConnTimeout); err == nil {
			idleTimeout = d
		}
	}

	return &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:          100,
			MaxIdleConnsPerHost:   maxIdle,
			IdleConnTimeout:       idleTimeout,
			DisableCompression:    false,
			ResponseHeaderTimeout: 30 * time.Second,
		},
	}
}

func valueOrDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

// HTTPClient returns the provider's shared proxy-aware HTTP client (the
// ClientOverride or the pooled client built from the provider's HTTP
// settings). It returns nil for unknown providers; callers falling back to
// http.DefaultClient on nil keep their existing behavior.
func (pm *ProviderManager) HTTPClient(key string) *http.Client {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	return pm.httpClients[key]
}

// AnthropicClientIndex returns the anthropic client for the provider's API
// key at rotation index idx, building and caching it lazily. All indices
// share the provider's *http.Client (ClientOverride or pooled client).
func (pm *ProviderManager) AnthropicClientIndex(key string, idx int) *anthropic.Client {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	cfg, ok := pm.providers[key]
	if !ok {
		return nil
	}
	pool := pm.keyClientPools[key]
	if pool == nil {
		pool = make(map[int]*anthropic.Client)
		pm.keyClientPools[key] = pool
	}
	keys := pm.apiKeys[key]
	if idx < 0 || idx >= len(keys) {
		idx = 0
	}
	if c, ok := pool[idx]; ok {
		return c
	}
	c := anthropic.NewClient(anthropic.ClientConfig{
		BaseURL:   cfg.BaseURL,
		APIKey:    keys[idx],
		Version:   cfg.Version,
		UserAgent: cfg.UserAgent,
		Client:    pm.httpClients[key],
	})
	pool[idx] = c
	return c
}

// ClientForKey returns the anthropic.Client for a given provider key.
func (pm *ProviderManager) ClientForKey(key string) (ProviderClient, error) {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	client, ok := pm.clients[key]
	if !ok {
		return nil, fmt.Errorf("provider %q not found", key)
	}
	return client, nil
}

// ProtocolForKey returns the protocol for a given provider key.
// Returns "anthropic" if not configured.
// protocolForKeyInline returns the protocol for a provider key.
// Caller must hold pm.mu (read lock).
func (pm *ProviderManager) protocolForKeyInline(key string) string {
	if pm.providers == nil {
		return "anthropic"
	}
	cfg, ok := pm.providers[key]
	if !ok {
		return "anthropic"
	}
	if cfg.Protocol == "" {
		return "anthropic"
	}
	return cfg.Protocol
}

func (pm *ProviderManager) ProtocolForKey(key string) string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	if pm.providers == nil {
		return "anthropic"
	}
	cfg, ok := pm.providers[key]
	if !ok {
		return "anthropic"
	}
	if cfg.Protocol == "" {
		return "anthropic"
	}
	return cfg.Protocol
}

// ProtocolForModel returns the protocol for the provider serving the given model alias.
// Returns "anthropic" if the model is not explicitly routed.
func (pm *ProviderManager) ProtocolForModel(modelAlias string) string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	// Direct provider/model reference.
	if provider, _ := ParseModelRef(modelAlias); provider != "" {
		return pm.protocolForKeyInline(provider)
	}
	route, ok := pm.routes[modelAlias]
	if !ok {
		return pm.protocolForKeyInline(pm.defaultK)
	}
	if route.Members != nil {
		if resolved, err := pm.resolveWrapperInline(modelAlias, route); err == nil {
			return pm.protocolForKeyInline(resolved.Candidates[0].ProviderKey)
		}
	}
	providerKey := route.Provider
	if providerKey == "" {
		providerKey = pm.defaultK
	}
	return pm.protocolForKeyInline(providerKey)
}

// UpstreamModelFor returns the upstream model name for a model alias.
func (pm *ProviderManager) UpstreamModelFor(modelAlias string) string {
	// Direct provider/model reference.
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	if provider, upstream := ParseModelRef(modelAlias); provider != "" {
		if _, ok := pm.clients[provider]; ok {
			return pm.directUpstream(provider, upstream)
		}
	}
	route, ok := pm.routes[modelAlias]
	if !ok || route.Name == "" {
		return pm.directUpstream(pm.defaultK, modelAlias)
	}
	if route.Members != nil {
		if resolved, err := pm.resolveWrapperInline(modelAlias, route); err == nil {
			return resolved.Candidates[0].UpstreamModel
		}
	}
	key := route.Provider
	if key == "" {
		key = pm.defaultK
	}
	return pm.directUpstream(key, route.Name)
}

// ProviderBaseURL returns the base URL for a given provider key.
func (pm *ProviderManager) ProviderBaseURL(key string) string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	cfg, ok := pm.providers[key]
	if !ok {
		return ""
	}
	return cfg.BaseURL
}

// ProviderAPIKey returns the ACTIVE API key for a given provider key. For
// multi-key (comma-separated) providers this is the key at the current
// active rotation index — never the raw comma-separated list, so callers
// that put this value into Authorization headers can never leak the full list.
func (pm *ProviderManager) ProviderAPIKey(key string) string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	keys := pm.apiKeys[key]
	if len(keys) == 0 {
		// Fail closed: the raw cfg.APIKey may be a comma-separated
		// list, and returning it here could leak every key into an
		// Authorization header. No parsed keys means no usable key.
		return ""
	}
	idx := pm.activeIdx[key]
	if idx < 0 || idx >= len(keys) {
		idx = 0
	}
	return keys[idx]
}

// ProviderKeyCount returns the number of API keys configured for a provider.
func (pm *ProviderManager) ProviderKeyCount(key string) int {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	return len(pm.apiKeys[key])
}

// ProviderAPIKeyIndex returns the API key at the given rotation index
// ("" when the provider or index is out of range).
func (pm *ProviderManager) ProviderAPIKeyIndex(key string, idx int) string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	keys := pm.apiKeys[key]
	if idx < 0 || idx >= len(keys) {
		return ""
	}
	return keys[idx]
}

// ActiveKeyIndex returns the active rotation index for a provider (default 0).
func (pm *ProviderManager) ActiveKeyIndex(key string) int {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	idx, ok := pm.activeIdx[key]
	if !ok || idx < 0 {
		return 0
	}
	return idx
}

// ProviderKeyForModel returns the provider key that serves the given model alias.
// Falls back to defaultK when the model has no explicit route.
func (pm *ProviderManager) ProviderKeyForModel(modelAlias string) string {
	// Direct provider/model reference.
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	if provider, _ := ParseModelRef(modelAlias); provider != "" {
		if _, ok := pm.clients[provider]; ok {
			return provider
		}
	}
	route, ok := pm.routes[modelAlias]
	if !ok || route.Provider == "" {
		return pm.defaultK
	}
	if route.Members != nil {
		if resolved, err := pm.resolveWrapperInline(modelAlias, route); err == nil {
			return resolved.Candidates[0].ProviderKey
		}
	}
	return route.Provider
}

// providerKeyForModelInline returns the provider key for a model alias.
// Caller must hold pm.mu (read lock).
func (pm *ProviderManager) providerKeyForModelInline(modelAlias string) string {
	if provider, _ := modelref.Parse(modelAlias); provider != "" {
		if _, ok := pm.clients[provider]; ok {
			return provider
		}
	}
	route, ok := pm.routes[modelAlias]
	if !ok || route.Provider == "" {
		return pm.defaultK
	}
	return route.Provider
}

// WebSearchCandidateKey returns the runtime key for a resolved provider/model pair.
func WebSearchCandidateKey(providerKey, upstreamModel string) string {
	return "candidate:" + providerKey + "/" + upstreamModel
}

// SetResolvedWebSearch stores the resolved web search support for a provider key.
// Also accepts model aliases for per-model resolution.
func (pm *ProviderManager) SetResolvedWebSearch(key string, support string) {
	pm.mu.Lock()
	defer pm.mu.Unlock()
	pm.resolvedWS[key] = support
}

// ResolvedWebSearch returns the resolved web search support for a provider key.
// Returns empty string if not yet resolved.
func (pm *ProviderManager) ResolvedWebSearch(key string) string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	return pm.resolvedWS[key]
}

// ModelMetaFor returns the ModelMeta for a model name within a specific provider.
func (pm *ProviderManager) ModelMetaFor(modelName string, providerKey string) (ModelMeta, bool) {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	cfg, ok := pm.providers[providerKey]
	if !ok {
		return ModelMeta{}, false
	}
	meta, ok := cfg.Models[modelName]
	return meta, ok
}

// ModelSupportsImage reports whether the provider's metadata for the upstream
// model includes the "image" input modality. Missing metadata (ok == false)
// means NOT image-capable — the same default filterCandidatesByInput applies.
func (pm *ProviderManager) ModelSupportsImage(providerKey, upstreamModel string) bool {
	meta, ok := pm.ModelMetaFor(upstreamModel, providerKey)
	if !ok {
		return false
	}
	for _, m := range meta.InputModalities {
		if m == "image" {
			return true
		}
	}
	return false
}

// ProviderDefForKey returns the full ProviderConfig for a given provider key.
func (pm *ProviderManager) ProviderDefForKey(key string) (ProviderConfig, bool) {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	cfg, ok := pm.providers[key]
	if !ok {
		return ProviderConfig{}, false
	}
	return cfg, ok
}

// ResolvedWebSearchForModel returns the resolved web search support for a model alias.
// Checks model-level first, then falls back to provider-level.
func (pm *ProviderManager) ResolvedWebSearchForModel(modelAlias string) string {
	// Check model-level resolution first.
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	if v, ok := pm.resolvedWS["model:"+modelAlias]; ok {
		return v
	}
	var providerKey, upstreamModel string
	ok := false
	if provider, upstream := modelref.Parse(modelAlias); provider != "" {
		if _, exists := pm.clients[provider]; exists {
			providerKey, upstreamModel, ok = provider, upstream, true
		}
	}
	if !ok {
		if route, exists := pm.routes[modelAlias]; exists {
			if route.Provider == "" {
				providerKey = pm.defaultK
			} else {
				providerKey = route.Provider
			}
			upstreamModel, ok = route.Name, true
		}
	}
	if !ok {
		if pm.defaultK != "" {
			providerKey, upstreamModel, ok = pm.defaultK, modelAlias, true
		}
	}
	if ok {
		if v, ok := pm.resolvedWS[WebSearchCandidateKey(providerKey, upstreamModel)]; ok {
			return v
		}
	}
	// Fall back to provider-level.
	return pm.resolvedWS[pm.providerKeyForModelInline(modelAlias)]
}

// ResolvedWebSearchForCandidate returns the resolved web search support for a provider/model pair.
// Falls back to provider-level support when no candidate-specific resolution exists.
func (pm *ProviderManager) ResolvedWebSearchForCandidate(providerKey, upstreamModel string) string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	if providerKey == "" {
		return ""
	}
	if upstreamModel != "" {
		if v, ok := pm.resolvedWS[WebSearchCandidateKey(providerKey, upstreamModel)]; ok {
			return v
		}
	}
	return pm.resolvedWS[providerKey]
}

// WebSearchConfigForKey returns the configured web search support for a provider key.
func (pm *ProviderManager) WebSearchConfigForKey(key string) string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	cfg, ok := pm.providers[key]
	if !ok {
		return ""
	}
	return cfg.WebSearchSupport
}

// FirstUpstreamModelForKey returns the upstream model name for the first model
// alias routed to the given provider key. Falls back to the provider's own
// model list when no route alias references it. Returns empty string if none found.
func (pm *ProviderManager) FirstUpstreamModelForKey(key string) string {
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	for _, route := range pm.routes {
		pk := route.Provider
		if pk == "" {
			pk = pm.defaultK
		}
		if pk == key {
			return route.Name
		}
	}

	// Fallback: use the first model from the provider's own catalog.
	if cfg, ok := pm.providers[key]; ok && len(cfg.ModelNames) > 0 {
		return cfg.ModelNames[0]
	}
	return ""
}

// ProviderAndUpstreamForModel resolves the provider key and upstream model for a model alias.
func (pm *ProviderManager) ProviderAndUpstreamForModel(modelAlias string) (providerKey string, upstreamModel string, ok bool) {
	// Direct provider/model reference.
	pm.mu.RLock()
	defer pm.mu.RUnlock()
	if provider, upstream := ParseModelRef(modelAlias); provider != "" {
		if _, exists := pm.clients[provider]; exists {
			return provider, pm.directUpstream(provider, upstream), true
		}
	}
	if route, exists := pm.routes[modelAlias]; exists {
		if route.Members != nil {
			if resolved, err := pm.resolveWrapperInline(modelAlias, route); err == nil {
				return resolved.Candidates[0].ProviderKey, resolved.Candidates[0].UpstreamModel, true
			}
		}
		providerKey = route.Provider
		if providerKey == "" {
			providerKey = pm.defaultK
		}
		return providerKey, pm.directUpstream(providerKey, route.Name), true
	}
	if pm.defaultK == "" {
		return "", "", false
	}
	return pm.defaultK, pm.directUpstream(pm.defaultK, modelAlias), true
}

// ParseModelRef parses a model reference that may be in "provider/model" or "model(provider)" format.
// Returns (providerKey, modelName). If neither pattern matches, providerKey is "" and modelName is the input.
func ParseModelRef(ref string) (provider, model string) {
	return modelref.Parse(ref)
}
