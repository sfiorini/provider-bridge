package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"providerbridge/internal/acprunner"
	"providerbridge/internal/config"
	"providerbridge/internal/service/runtime"
)

type fakeACPRunner struct {
	mu sync.Mutex

	health   acprunner.Health
	profiles []acprunner.ProfileInfo

	stageErr     error
	bindErr      error
	revokeErr    error
	statusErr    error
	reconcileErr error
	probeErr     error

	probeResult     acprunner.ProbeResult
	statuses        []acprunner.CredentialStatus
	reconcileResult acprunner.ReconcileResponse

	nextVersion uint64
	stageHook   func()

	staged     []acprunner.StageRequest
	binds      []acprunner.BindRequest
	revokes    []acprunner.RevokeRequest
	probes     []acprunner.ProbeRequest
	reconciles []acprunner.ReconcileRequest
	statusIDs  []string
}

func newFakeACPRunner() *fakeACPRunner {
	return &fakeACPRunner{
		health:   acprunner.Health{OK: true, RunnerID: "runner-1", Generation: 7},
		profiles: []acprunner.ProfileInfo{{ID: "profile-1", AuthMethods: []string{"api-key", "browser"}}},
	}
}

func (f *fakeACPRunner) Health(context.Context) (acprunner.Health, error) {
	return f.health, nil
}

func (f *fakeACPRunner) Profiles(context.Context) ([]acprunner.ProfileInfo, error) {
	return f.profiles, nil
}

func (f *fakeACPRunner) Stage(_ context.Context, req acprunner.StageRequest) (acprunner.CredentialInfo, error) {
	f.mu.Lock()
	if f.stageErr != nil {
		err := f.stageErr
		f.mu.Unlock()
		return acprunner.CredentialInfo{}, err
	}
	f.staged = append(f.staged, req)
	f.nextVersion++
	version := f.nextVersion
	hook := f.stageHook
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return acprunner.CredentialInfo{
		StageID:       "stage-" + strconv.FormatUint(version, 10),
		InstanceID:    req.InstanceID,
		ProfileID:     req.ProfileID,
		Version:       version,
		GraphRevision: req.GraphRevision,
		AuthMethod:    req.AuthMethod,
	}, nil
}

func (f *fakeACPRunner) Bind(_ context.Context, req acprunner.BindRequest) (acprunner.CredentialInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.bindErr != nil {
		return acprunner.CredentialInfo{}, f.bindErr
	}
	f.binds = append(f.binds, req)
	return acprunner.CredentialInfo{
		StageID:       req.StageID,
		InstanceID:    req.InstanceID,
		Version:       req.Version,
		GraphRevision: req.GraphRevision,
	}, nil
}

func (f *fakeACPRunner) Revoke(_ context.Context, req acprunner.RevokeRequest) (acprunner.RevokeResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.revokeErr != nil {
		return acprunner.RevokeResponse{}, f.revokeErr
	}
	f.revokes = append(f.revokes, req)
	return acprunner.RevokeResponse{
		InstanceKnown:  true,
		CancelledTurns: []string{"turn-1"},
	}, nil
}

func (f *fakeACPRunner) Status(_ context.Context, instanceID string) ([]acprunner.CredentialStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.statusErr != nil {
		return nil, f.statusErr
	}
	f.statusIDs = append(f.statusIDs, instanceID)
	return f.statuses, nil
}

func (f *fakeACPRunner) Reconcile(_ context.Context, req acprunner.ReconcileRequest) (acprunner.ReconcileResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.reconcileErr != nil {
		return acprunner.ReconcileResponse{}, f.reconcileErr
	}
	f.reconciles = append(f.reconciles, req)
	return f.reconcileResult, nil
}

func (f *fakeACPRunner) Probe(_ context.Context, req acprunner.ProbeRequest) (acprunner.ProbeResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.probeErr != nil {
		return acprunner.ProbeResult{}, f.probeErr
	}
	f.probes = append(f.probes, req)
	return f.probeResult, nil
}

func (f *fakeACPRunner) Close() error { return nil }

func (f *fakeACPRunner) stagedRequests() []acprunner.StageRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]acprunner.StageRequest(nil), f.staged...)
}

func (f *fakeACPRunner) bindRequests() []acprunner.BindRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]acprunner.BindRequest(nil), f.binds...)
}

func (f *fakeACPRunner) revokeRequests() []acprunner.RevokeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]acprunner.RevokeRequest(nil), f.revokes...)
}

func (f *fakeACPRunner) probeRequests() []acprunner.ProbeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]acprunner.ProbeRequest(nil), f.probes...)
}

func (f *fakeACPRunner) reconcileRequests() []acprunner.ReconcileRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]acprunner.ReconcileRequest(nil), f.reconciles...)
}

func (f *fakeACPRunner) statusInstances() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.statusIDs...)
}

func acpFactory(fake *fakeACPRunner) RouterOption {
	return WithACPRunnerFactory(func(context.Context, config.ACPProviderConfig) (ACPRunner, error) {
		return fake, nil
	})
}

func newACPFakeFixture(t *testing.T, fake *fakeACPRunner, opts ...RouterOption) *testFixture {
	t.Helper()
	routerOptions := []RouterOption{acpFactory(fake)}
	routerOptions = append(routerOptions, opts...)
	return newFixtureWithOptions(t, fixtureOptions{
		mutateConfig: func(cfg *config.Config) {
			cfg.ProviderDefs["acp"] = config.ProviderDef{
				Protocol: config.ProtocolACP,
				ACP: &config.ACPProviderConfig{
					RunnerID:  "runner-1",
					Address:   "127.0.0.1:9",
					ProfileID: "profile-1",
				},
			}
		},
		routerOptions: routerOptions,
	})
}

func (f *testFixture) authRequest(method, path string, body any, authorization string) *httptest.ResponseRecorder {
	var reader *strings.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		reader = strings.NewReader(string(data))
	} else {
		reader = strings.NewReader("")
	}
	req := httptest.NewRequest(method, "http://providerbridge.test"+path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, req)
	return w
}

func TestACPManagementRequiresAuthentication(t *testing.T) {
	fake := newFakeACPRunner()
	f := newFixtureWithOptions(t, fixtureOptions{
		mutateConfig: func(cfg *config.Config) {
			cfg.AuthToken = "test-token"
			cfg.ProviderDefs["acp"] = config.ProviderDef{
				Protocol: config.ProtocolACP,
				ACP: &config.ACPProviderConfig{
					RunnerID: "runner-1", Address: "127.0.0.1:9", ProfileID: "profile-1",
				},
			}
		},
		routerOptions: []RouterOption{acpFactory(fake)},
	})

	paths := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/acp/runners/runner-1/health"},
		{http.MethodGet, "/acp/runners/runner-1/profiles"},
		{http.MethodPost, "/acp/runners/runner-1/probe"},
		{http.MethodPost, "/acp/runners/runner-1/reconcile"},
		{http.MethodGet, "/acp/providers/acp/credential"},
		{http.MethodPost, "/acp/providers/acp/enroll"},
		{http.MethodPost, "/acp/providers/acp/bind"},
		{http.MethodPost, "/acp/providers/acp/rotate"},
		{http.MethodPost, "/acp/providers/acp/revoke"},
		{http.MethodPost, "/acp/providers/acp/login"},
		{http.MethodGet, "/acp/login/callback?state=missing"},
		{http.MethodPost, "/acp/reconcile"},
	}
	for _, p := range paths {
		resp := f.request(p.method, p.path, nil)
		if resp.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without auth = %d, want 401: %s", p.method, p.path, resp.Code, resp.Body.String())
		}
	}
}

func TestACPEnrollStagesCommitsAndBinds(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)

	resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id":  "profile-1",
		"auth_method": "api-key",
		"secret":      "sk-super-secret-value",
	}, "")
	if resp.Code != http.StatusOK {
		t.Fatalf("enroll = %d, want 200: %s", resp.Code, resp.Body.String())
	}
	if strings.Contains(resp.Body.String(), "sk-super-secret-value") {
		t.Fatalf("enroll response leaked the secret: %s", resp.Body.String())
	}

	staged := fake.stagedRequests()
	binds := fake.bindRequests()
	if len(staged) != 1 || len(binds) != 1 {
		t.Fatalf("stage/bind calls = %d/%d, want 1/1", len(staged), len(binds))
	}
	if staged[0].GraphRevision == 0 || staged[0].GraphRevision != binds[0].GraphRevision {
		t.Fatalf("stage revision %d, bind revision %d: want equal and non-zero", staged[0].GraphRevision, binds[0].GraphRevision)
	}
	if staged[0].InstanceID != "acp" || staged[0].ProfileID != "profile-1" || staged[0].AuthMethod != "api-key" {
		t.Fatalf("unexpected stage request: %+v", staged[0])
	}

	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	acp := cfg.ProviderDefs["acp"].ACP
	if acp == nil || acp.CredentialInstance != "acp" || acp.CredentialVersion != 1 {
		t.Fatalf("graph credential reference = %+v, want instance acp version 1", acp)
	}
	if acp.CredentialRevision != staged[0].GraphRevision {
		t.Fatalf("graph revision %d, staged revision %d: want equal", acp.CredentialRevision, staged[0].GraphRevision)
	}
}

func TestACPEnrollConflictRevokesLosingStage(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)
	fake.stageHook = func() {
		cfg, err := f.store.LoadAll()
		if err != nil {
			t.Errorf("LoadAll: %v", err)
			return
		}
		if _, err := f.store.SaveConfig(context.Background(), cfg); err != nil {
			t.Errorf("advance revision: %v", err)
		}
	}

	resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "sk-secret",
	}, "")
	if resp.Code != http.StatusConflict {
		t.Fatalf("enroll with a moved revision = %d, want 409: %s", resp.Code, resp.Body.String())
	}
	revokes := fake.revokeRequests()
	if len(revokes) != 1 {
		t.Fatalf("revoke calls = %d, want 1", len(revokes))
	}
	if revokes[0].Version != 1 || revokes[0].InstanceID != "acp" {
		t.Fatalf("revoked %+v, want instance acp version 1", revokes[0])
	}
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if acp := cfg.ProviderDefs["acp"].ACP; acp.CredentialInstance != "" || acp.CredentialVersion != 0 {
		t.Fatalf("conflicting enroll left a reference: %+v", acp)
	}
}

func TestACPRotateStagesNewVersionWithoutRevokingOldLeases(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)

	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "first",
	}, ""); resp.Code != http.StatusOK {
		t.Fatalf("enroll = %d: %s", resp.Code, resp.Body.String())
	}
	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/rotate", map[string]any{
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "second",
	}, ""); resp.Code != http.StatusOK {
		t.Fatalf("rotate = %d: %s", resp.Code, resp.Body.String())
	}

	binds := fake.bindRequests()
	if len(binds) != 2 || binds[0].Version != 1 || binds[1].Version != 2 {
		t.Fatalf("bind versions = %+v, want 1 then 2", binds)
	}
	if revokes := fake.revokeRequests(); len(revokes) != 0 {
		t.Fatalf("rotation revoked %d versions, want 0 (old leases drain)", len(revokes))
	}
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if got := cfg.ProviderDefs["acp"].ACP.CredentialVersion; got != 2 {
		t.Fatalf("graph credential version = %d, want 2", got)
	}
}

func TestACPRevokeOnlyClearsMatchingActiveVersion(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)

	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "first",
	}, ""); resp.Code != http.StatusOK {
		t.Fatalf("enroll = %d: %s", resp.Code, resp.Body.String())
	}
	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/revoke", map[string]any{}, ""); resp.Code != http.StatusOK {
		t.Fatalf("revoke active = %d: %s", resp.Code, resp.Body.String())
	}
	revokes := fake.revokeRequests()
	if len(revokes) != 1 || revokes[0].Version != 1 || revokes[0].InstanceID != "acp" {
		t.Fatalf("revoke request = %+v, want instance acp version 1", revokes)
	}
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if acp := cfg.ProviderDefs["acp"].ACP; acp.CredentialInstance != "" {
		t.Fatalf("active revoke left a reference: %+v", acp)
	}

	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "second",
	}, ""); resp.Code != http.StatusOK {
		t.Fatalf("re-enroll = %d: %s", resp.Code, resp.Body.String())
	}
	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/revoke", map[string]any{"version": 1}, ""); resp.Code != http.StatusOK {
		t.Fatalf("revoke old version = %d: %s", resp.Code, resp.Body.String())
	}
	cfg, err = f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if got := cfg.ProviderDefs["acp"].ACP.CredentialVersion; got != 2 {
		t.Fatalf("old-version revoke cleared the active reference: version = %d", got)
	}
}

func TestACPProbeUsesCommittedReferenceAndMapsErrors(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)

	resp := f.authRequest(http.MethodPost, "/acp/runners/runner-1/probe", map[string]any{}, "")
	if resp.Code != http.StatusOK {
		t.Fatalf("anonymous probe = %d: %s", resp.Code, resp.Body.String())
	}
	probes := fake.probeRequests()
	if len(probes) != 1 || probes[0].InstanceID != "" || probes[0].CredentialVersion != 0 {
		t.Fatalf("anonymous probe request = %+v, want no credential", probes)
	}

	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "secret",
	}, ""); resp.Code != http.StatusOK {
		t.Fatalf("enroll = %d: %s", resp.Code, resp.Body.String())
	}
	if resp := f.authRequest(http.MethodPost, "/acp/runners/runner-1/probe", map[string]any{}, ""); resp.Code != http.StatusOK {
		t.Fatalf("valid probe = %d: %s", resp.Code, resp.Body.String())
	}
	probes = fake.probeRequests()
	last := probes[len(probes)-1]
	if last.InstanceID != "acp" || last.ProfileID != "profile-1" || last.CredentialVersion != 1 {
		t.Fatalf("probe did not inherit the committed reference: %+v", last)
	}

	cases := []struct {
		err  error
		want int
	}{
		{&acprunner.Error{Code: acprunner.CodeRevoked}, http.StatusGone},
		{&acprunner.Error{Code: acprunner.CodeUnauthorized}, http.StatusUnauthorized},
		{&acprunner.Error{Code: acprunner.CodeInvalidParams}, http.StatusBadRequest},
		{&acprunner.Error{Code: acprunner.CodeUnavailable}, http.StatusBadGateway},
	}
	for _, tc := range cases {
		fake.mu.Lock()
		fake.probeErr = tc.err
		fake.mu.Unlock()
		resp := f.authRequest(http.MethodPost, "/acp/runners/runner-1/probe", map[string]any{}, "")
		if resp.Code != tc.want {
			t.Fatalf("probe error %v = %d, want %d: %s", tc.err, resp.Code, tc.want, resp.Body.String())
		}
	}
}

func TestACPLoginCallbackRejectsWrongSessionExpiredAndReused(t *testing.T) {
	fake := newFakeACPRunner()
	now := time.Unix(1700000000, 0)
	f := newACPFakeFixture(t, fake, WithACPLoginClock(func() time.Time { return now }))

	create := func() string {
		resp := f.authRequest(http.MethodPost, "/acp/providers/acp/login", map[string]any{
			"profile_id": "profile-1", "auth_method": "browser",
		}, "Bearer session-a")
		if resp.Code != http.StatusOK {
			t.Fatalf("login = %d: %s", resp.Code, resp.Body.String())
		}
		var body struct {
			State string `json:"state"`
		}
		f.decode(resp, &body)
		if body.State == "" {
			t.Fatal("login returned an empty state")
		}
		return body.State
	}

	state := create()
	if resp := f.authRequest(http.MethodGet, "/acp/login/callback?state="+state, nil, "Bearer session-b"); resp.Code != http.StatusForbidden {
		t.Fatalf("wrong-session callback = %d, want 403: %s", resp.Code, resp.Body.String())
	}
	if resp := f.authRequest(http.MethodGet, "/acp/login/callback?state="+state, nil, "Bearer session-a"); resp.Code != http.StatusOK {
		t.Fatalf("valid callback = %d: %s", resp.Code, resp.Body.String())
	}
	if resp := f.authRequest(http.MethodGet, "/acp/login/callback?state="+state, nil, "Bearer session-a"); resp.Code != http.StatusConflict {
		t.Fatalf("reused callback = %d, want 409: %s", resp.Code, resp.Body.String())
	}

	expired := create()
	now = now.Add(acpLoginTTL + time.Minute)
	if resp := f.authRequest(http.MethodGet, "/acp/login/callback?state="+expired, nil, "Bearer session-a"); resp.Code != http.StatusGone {
		t.Fatalf("expired callback = %d, want 410: %s", resp.Code, resp.Body.String())
	}
}

func TestACPLoginRejectsUnsupportedAuthMethod(t *testing.T) {
	fake := newFakeACPRunner()
	fake.profiles = []acprunner.ProfileInfo{{ID: "profile-1", AuthMethods: []string{"api-key"}}}
	f := newACPFakeFixture(t, fake)

	resp := f.authRequest(http.MethodPost, "/acp/providers/acp/login", map[string]any{
		"profile_id": "profile-1", "auth_method": "browser",
	}, "")
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("unsupported login = %d, want 400: %s", resp.Code, resp.Body.String())
	}
}

func TestACPEnrollRejectsUnsupportedAuthMethod(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)

	resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id": "profile-1", "auth_method": "bogus", "secret": "sk-secret",
	}, "")
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("unsupported enroll auth = %d, want 400: %s", resp.Code, resp.Body.String())
	}
	if staged := fake.stagedRequests(); len(staged) != 0 {
		t.Fatalf("unsupported auth method staged %d credentials, want 0", len(staged))
	}
}

func TestACPInterruptedBindIsRecoverableAfterCommit(t *testing.T) {
	fake := newFakeACPRunner()
	bindErr := &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "runner unavailable mid-bind"}
	fake.bindErr = bindErr
	f := newACPFakeFixture(t, fake)

	resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "sk-secret",
	}, "")
	if resp.Code != http.StatusBadGateway {
		t.Fatalf("interrupted enroll = %d, want 502: %s", resp.Code, resp.Body.String())
	}
	if strings.Contains(resp.Body.String(), "sk-secret") {
		t.Fatalf("interrupted enroll leaked the secret: %s", resp.Body.String())
	}

	// The graph commit is durable even though the bind failed: the reference
	// survives a restart and a reconcile still sees it.
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	acp := cfg.ProviderDefs["acp"].ACP
	if acp == nil || acp.CredentialInstance != "acp" || acp.CredentialVersion != 1 || acp.CredentialRevision == 0 {
		t.Fatalf("interrupted enroll left no durable reference: %+v", acp)
	}

	// The staged credential is recoverable: replay the bind against the
	// committed reference once the runner is reachable again.
	fake.mu.Lock()
	fake.bindErr = nil
	fake.mu.Unlock()
	bindResp := f.authRequest(http.MethodPost, "/acp/providers/acp/bind", map[string]any{
		"stage_id": "stage-1",
	}, "")
	if bindResp.Code != http.StatusOK {
		t.Fatalf("recovery bind = %d, want 200: %s", bindResp.Code, bindResp.Body.String())
	}
	binds := fake.bindRequests()
	if len(binds) != 1 {
		t.Fatalf("bind calls = %d, want 1 (recovered; the failed attempt never reached the runner store)", len(binds))
	}
	recovered := binds[len(binds)-1]
	if recovered.StageID != "stage-1" || recovered.InstanceID != "acp" || recovered.Version != 1 || recovered.GraphRevision != acp.CredentialRevision {
		t.Fatalf("recovered bind = %+v, want the committed reference %+v", recovered, acp)
	}
}

func TestACPReconcileUsesDurableGraphReferences(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)

	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "secret",
	}, ""); resp.Code != http.StatusOK {
		t.Fatalf("enroll = %d: %s", resp.Code, resp.Body.String())
	}
	resp := f.authRequest(http.MethodPost, "/acp/reconcile", map[string]any{}, "")
	if resp.Code != http.StatusOK {
		t.Fatalf("reconcile = %d: %s", resp.Code, resp.Body.String())
	}
	requests := fake.reconcileRequests()
	if len(requests) != 1 || len(requests[0].References) != 1 {
		t.Fatalf("reconcile requests = %+v, want one reference", requests)
	}
	ref := requests[0].References[0]
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	acp := cfg.ProviderDefs["acp"].ACP
	if ref.InstanceID != "acp" || ref.Version != 1 || ref.GraphRevision != acp.CredentialRevision || ref.ProfileID != "profile-1" {
		t.Fatalf("reconcile reference = %+v, graph = %+v", ref, acp)
	}
}

func TestACPCommittedReferenceSurvivesRouterRestart(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)

	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "secret",
	}, ""); resp.Code != http.StatusOK {
		t.Fatalf("enroll = %d: %s", resp.Code, resp.Body.String())
	}

	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	restartedRuntime := runtime.NewRuntime(*cfg, nil, nil)
	restarted := NewRouter(f.store, restartedRuntime, nil, nil, &testServer{rt: restartedRuntime}, acpFactory(fake))

	req := httptest.NewRequest(http.MethodGet, "http://providerbridge.test/acp/providers/acp/credential", nil)
	w := httptest.NewRecorder()
	restarted.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("credential after restart = %d: %s", w.Code, w.Body.String())
	}
	ids := fake.statusInstances()
	if len(ids) != 1 || ids[0] != "acp" {
		t.Fatalf("status instance after restart = %v, want [acp]", ids)
	}
}
