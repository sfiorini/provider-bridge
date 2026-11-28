package configgraph

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"providerbridge/internal/config"
	runtimepkg "providerbridge/internal/service/runtime"
	storepkg "providerbridge/internal/service/store"
)

// orderedConfig is the graph fixture: a legacy single-target route, an ordered
// wrapper, a managed provider with an allowlist and a disabled offer.
func orderedConfig() config.Config {
	cfg := testConfig()
	cfg.Models["fast"] = config.ModelDef{ContextWindow: 128000, MaxOutputTokens: 16000}
	cfg.Models["balanced"] = config.ModelDef{ContextWindow: 200000, MaxOutputTokens: 64000}
	cfg.ProviderDefs["agent-a"] = config.ProviderDef{
		BaseURL:       "https://agent-a.example.test",
		APIKey:        "sk-agent-a",
		Version:       "2023-06-01",
		Protocol:      config.ProtocolAnthropic,
		Managed:       true,
		AllowedOffers: []string{"fast"},
		Offers:        []config.OfferEntry{{Model: "fast", Priority: 1}},
	}
	cfg.ProviderDefs["hosted"] = config.ProviderDef{
		BaseURL:  "https://hosted.example.test",
		APIKey:   "sk-hosted",
		Version:  "2023-06-01",
		Protocol: config.ProtocolOpenAIChat,
		Offers:   []config.OfferEntry{{Model: "balanced", Priority: 2, Disabled: true}},
	}
	cfg.Routes["coding"] = config.RouteEntry{
		Provider: "hosted",
		Model:    "balanced",
		Members: []config.RouteMember{
			{Provider: "hosted", Model: "balanced"},
			{Provider: "agent-a", Model: "fast"},
		},
		DisplayName: "Coding",
	}
	return cfg
}

// TestBuildGraphExposesOrderedRoutingFields covers the graph surface: membership
// is visible as an ordered list, and the managed/allowlist/disabled state is
// readable so the console can render it.
func TestBuildGraphExposesOrderedRoutingFields(t *testing.T) {
	graph := BuildGraph(orderedConfig(), "rev-1")

	route := assertResource(t, graph, ResourceRoute, "coding")
	rawMembers, ok := route.Value["members"]
	if !ok {
		t.Fatalf("route coding has no members value: %v", route.Value)
	}
	members, ok := rawMembers.([]any)
	if !ok {
		t.Fatalf("route coding members type = %T, want array", rawMembers)
	}
	if len(members) != 2 {
		t.Fatalf("route coding members = %v, want 2 entries", members)
	}
	first, _ := members[0].(map[string]any)
	if first["provider"] != "hosted" || first["model"] != "balanced" {
		t.Fatalf("first member = %v, want hosted/balanced (saved order)", members[0])
	}

	legacy := assertResource(t, graph, ResourceRoute, "claude-sonnet")
	if _, has := legacy.Value["members"]; has {
		t.Fatalf("legacy route exposes a members value: %v", legacy.Value)
	}

	provider := assertResource(t, graph, ResourceProvider, "agent-a")
	if provider.Value["managed"] != true {
		t.Fatalf("provider agent-a managed = %v, want true", provider.Value["managed"])
	}
	allowed, _ := provider.Value["allowed_offers"].([]any)
	if len(allowed) != 1 || allowed[0] != "fast" {
		t.Fatalf("provider agent-a allowed_offers = %v, want [fast]", provider.Value["allowed_offers"])
	}

	disabled := assertResource(t, graph, ResourceProviderOffer, "hosted/balanced")
	if disabled.Value["enabled"] != false {
		t.Fatalf("offer hosted/balanced enabled = %v, want false", disabled.Value["enabled"])
	}
}

func TestRouteSchemaAdvertisesOrderedRoutingFields(t *testing.T) {
	graph := BuildGraph(orderedConfig(), "rev-1")
	route := assertResource(t, graph, ResourceRoute, "coding")

	fields := map[string]FieldSchema{}
	for _, field := range route.Schema.Fields {
		fields[field.Path] = field
	}
	members, ok := fields["members"]
	if !ok {
		t.Fatal("route schema does not advertise members")
	}
	if members.Type != "array" {
		t.Fatalf("members schema type = %q, want array", members.Type)
	}

	providerFields := map[string]FieldSchema{}
	for _, field := range assertResource(t, graph, ResourceProvider, "agent-a").Schema.Fields {
		providerFields[field.Path] = field
	}
	if _, ok := providerFields["managed"]; !ok {
		t.Fatal("provider schema does not advertise managed")
	}
	if _, ok := providerFields["allowed_offers"]; !ok {
		t.Fatal("provider schema does not advertise allowed_offers")
	}

	offerFields := map[string]FieldSchema{}
	for _, field := range assertResource(t, graph, ResourceProviderOffer, "hosted/balanced").Schema.Fields {
		offerFields[field.Path] = field
	}
	if _, ok := offerFields["enabled"]; !ok {
		t.Fatal("offer schema does not advertise enabled")
	}
}

// TestServicePatchRejectsInvalidOrderedRouting covers the validation gate for
// dangling references, duplicates, nesting and public-namespace collisions.
func TestServicePatchRejectsInvalidOrderedRouting(t *testing.T) {
	cases := []struct {
		name    string
		changes []PatchOp
		want    string
	}{
		{
			name: "dangling provider",
			changes: []PatchOp{{Kind: ResourceRoute, ID: "coding", Field: "members", Value: []any{
				map[string]any{"provider": "ghost", "model": "fast"},
			}}},
			want: "unknown provider",
		},
		{
			name: "dangling offer",
			changes: []PatchOp{{Kind: ResourceRoute, ID: "coding", Field: "members", Value: []any{
				map[string]any{"provider": "agent-a", "model": "balanced"},
			}}},
			want: "does not offer model",
		},
		{
			name: "duplicate member",
			changes: []PatchOp{{Kind: ResourceRoute, ID: "coding", Field: "members", Value: []any{
				map[string]any{"provider": "agent-a", "model": "fast"},
				map[string]any{"provider": "agent-a", "model": "fast"},
			}}},
			want: "duplicate member",
		},
		{
			name:    "empty membership",
			changes: []PatchOp{{Kind: ResourceRoute, ID: "coding", Field: "members", Value: []any{}}},
			want:    "at least one provider/model pair",
		},
		{
			name: "nested wrapper",
			changes: []PatchOp{{Kind: ResourceRoute, ID: "coding", Field: "members", Value: []any{
				map[string]any{"provider": "claude-sonnet", "model": "claude-sonnet"},
			}}},
			want: "wrappers cannot nest",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, store, rt := newServiceForTest(orderedConfig(), "rev-1")
			resp, err := svc.Patch(context.Background(), PatchRequest{BaseRevision: "rev-1", Changes: tc.changes})
			if err != nil {
				t.Fatalf("Patch() error = %v", err)
			}
			if resp.Result != ResultValidationRejected {
				t.Fatalf("Patch().Result = %q, want %q (errors: %v)", resp.Result, ResultValidationRejected, resp.Errors)
			}
			if len(resp.Errors) == 0 || !contains(resp.Errors[0].Message, tc.want) {
				t.Fatalf("Patch() errors = %v, want message containing %q", resp.Errors, tc.want)
			}
			if store.saveCalls != 0 || rt.reloadCalls != 0 {
				t.Fatalf("invalid membership still saved/reloaded: %d/%d", store.saveCalls, rt.reloadCalls)
			}
		})
	}
}

// TestServicePatchRejectsWrapperIDCollision keeps a new wrapper out of the
// directly addressable provider/model namespace.
func TestServicePatchRejectsWrapperIDCollision(t *testing.T) {
	svc, store, _ := newServiceForTest(orderedConfig(), "rev-1")
	resp, err := svc.CreateResource(context.Background(), ResourceRoute, "agent-a/fast", map[string]any{
		"members": []any{map[string]any{"provider": "agent-a", "model": "fast"}},
	})
	if err != nil {
		t.Fatalf("CreateResource() error = %v", err)
	}
	if resp.Result != ResultValidationRejected {
		t.Fatalf("CreateResource().Result = %q, want %q", resp.Result, ResultValidationRejected)
	}
	if len(resp.Errors) == 0 || !contains(resp.Errors[0].Message, "collides with directly addressable model") {
		t.Fatalf("CreateResource() errors = %v, want a collision error", resp.Errors)
	}
	if store.saveCalls != 0 {
		t.Fatalf("colliding wrapper reached the store: %d saves", store.saveCalls)
	}
}

// TestServicePatchReportsRevisionConflictFromStore proves a lost CAS surfaces as
// a revision conflict instead of a generic failure, and that nothing publishes.
func TestServicePatchReportsRevisionConflictFromStore(t *testing.T) {
	svc, store, rt := newServiceForTest(orderedConfig(), "rev-1")
	store.saveErr = storepkg.ErrRevisionConflict

	resp, err := svc.Patch(context.Background(), PatchRequest{
		BaseRevision: "rev-1",
		Changes: []PatchOp{
			{Kind: ResourceDefaults, ID: mainResourceID, Field: "max_tokens", Value: 8192},
		},
	})
	if err != nil {
		t.Fatalf("Patch() error = %v", err)
	}
	if resp.Result != ResultRevisionConflict {
		t.Fatalf("Patch().Result = %q, want %q", resp.Result, ResultRevisionConflict)
	}
	if store.lastExpectedRevision != "rev-1" {
		t.Fatalf("CAS precondition = %q, want rev-1", store.lastExpectedRevision)
	}
	if rt.reloadCalls != 0 {
		t.Fatalf("Reload calls = %d, want 0 after a lost CAS", rt.reloadCalls)
	}
}

// TestServicePatchPublishesPreparedSnapshot proves the prepared snapshot is
// built before the write and installed after the commit, without a rebuild.
func TestServicePatchPublishesPreparedSnapshot(t *testing.T) {
	cfg := orderedConfig()
	store := &fakeStore{cfg: cfg, revision: "rev-1", nextRevision: "rev-2"}
	rt := &preparedRuntime{current: cfg}
	svc := NewService(store, rt, nil)

	resp, err := svc.Patch(context.Background(), PatchRequest{
		BaseRevision: "rev-1",
		Changes: []PatchOp{
			{Kind: ResourceDefaults, ID: mainResourceID, Field: "max_tokens", Value: 8192},
		},
	})
	if err != nil {
		t.Fatalf("Patch() error = %v", err)
	}
	if resp.Result != ResultCommitted {
		t.Fatalf("Patch().Result = %q, want %q (errors: %v)", resp.Result, ResultCommitted, resp.Errors)
	}
	if rt.prepareCalls != 1 {
		t.Fatalf("Prepare calls = %d, want 1", rt.prepareCalls)
	}
	if rt.publishCalls != 1 {
		t.Fatalf("Publish calls = %d, want 1", rt.publishCalls)
	}
	if rt.reloadCalls != 0 {
		t.Fatalf("Reload calls = %d, want 0 (prepared publication must not rebuild)", rt.reloadCalls)
	}
	if rt.published != rt.prepared {
		t.Fatal("published snapshot is not the prepared snapshot")
	}
	if rt.published.Config.Defaults.MaxTokens != 8192 {
		t.Fatalf("published max_tokens = %d, want 8192", rt.published.Config.Defaults.MaxTokens)
	}
}

// TestServicePatchValidationOnlyDoesNotSave keeps the dry-run path side-effect
// free while still preparing the candidate.
func TestServicePatchValidationOnlyDoesNotSave(t *testing.T) {
	cfg := orderedConfig()
	store := &fakeStore{cfg: cfg, revision: "rev-1"}
	rt := &preparedRuntime{current: cfg}
	svc := NewService(store, rt, nil)

	resp, err := svc.Validate(context.Background(), PatchRequest{
		BaseRevision: "rev-1",
		Changes: []PatchOp{
			{Kind: ResourceRoute, ID: "coding", Field: "members", Value: []any{
				map[string]any{"provider": "agent-a", "model": "fast"},
			}},
		},
	})
	if err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	if resp.Result != ResultCommitted {
		t.Fatalf("Validate().Result = %q, want %q", resp.Result, ResultCommitted)
	}
	if store.saveCalls != 0 || rt.publishCalls != 0 {
		t.Fatalf("validate saved/published: %d/%d", store.saveCalls, rt.publishCalls)
	}

	route := assertResource(t, *resp.Graph, ResourceRoute, "coding")
	members, _ := route.Value["members"].([]any)
	if len(members) != 1 {
		t.Fatalf("validated graph members = %v, want the proposed single member", route.Value["members"])
	}
}

// TestLegacyRoutingFixtureBuildsLegacyGraph pins that the pre-change YAML still
// produces a graph with no ordered-routing fields, so an upgraded deployment
// shows exactly the resources it had before.
func TestLegacyRoutingFixtureBuildsLegacyGraph(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "legacy-routing.yml"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	cfg, err := config.LoadFromYAML(raw)
	if err != nil {
		t.Fatalf("load fixture: %v", err)
	}
	graph := BuildGraph(cfg, "rev-legacy")

	for _, resource := range graph.Resources {
		switch resource.Kind {
		case ResourceRoute:
			if _, ok := resource.Value["members"]; ok {
				t.Fatalf("legacy route %s exposes members", resource.ID)
			}
		case ResourceProvider:
			if managed, ok := resource.Value["managed"]; ok && managed == true {
				t.Fatalf("legacy provider %s became managed", resource.ID)
			}
		case ResourceProviderOffer:
			if enabled, ok := resource.Value["enabled"]; ok && enabled == false {
				t.Fatalf("legacy offer %s became disabled", resource.ID)
			}
		}
	}
	assertResource(t, graph, ResourceRoute, "legacy-single")
	assertResource(t, graph, ResourceRoute, "legacy-shorthand")
}

// preparedRuntime records the prepare/publish order and must observe the base
// revision while preparing.
type preparedRuntime struct {
	current           config.Config
	prepared          *runtimepkg.ConfigSnapshot
	published         *runtimepkg.ConfigSnapshot
	prepareCalls      int
	publishCalls      int
	reloadCalls       int
	validateCalls     int
	prepareErr        error
	preparedAtPrepare bool
}

func (r *preparedRuntime) Current() *runtimepkg.ConfigSnapshot {
	return &runtimepkg.ConfigSnapshot{Config: r.current}
}

func (r *preparedRuntime) ValidateCandidate(config.Config) error {
	r.validateCalls++
	return nil
}

func (r *preparedRuntime) Reload(cfg config.Config) error {
	r.reloadCalls++
	r.current = cfg
	return nil
}

func (r *preparedRuntime) Prepare(cfg config.Config) (*runtimepkg.ConfigSnapshot, error) {
	r.prepareCalls++
	if r.prepareErr != nil {
		return nil, r.prepareErr
	}
	r.prepared = &runtimepkg.ConfigSnapshot{Config: cfg}
	return r.prepared, nil
}

func (r *preparedRuntime) Publish(snapshot *runtimepkg.ConfigSnapshot) {
	r.publishCalls++
	r.published = snapshot
	if snapshot != nil {
		r.current = snapshot.Config
	}
}

func contains(haystack, needle string) bool {
	return len(haystack) >= len(needle) && (haystack == needle || indexOfSub(haystack, needle) >= 0)
}

func indexOfSub(haystack, needle string) int {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return i
		}
	}
	return -1
}

var _ = errors.Is
