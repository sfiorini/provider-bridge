package api

import (
	"context"
	"encoding/json"
	"errors"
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
	storeID  string
	anchor   string
	profiles []acprunner.ProfileInfo

	stageErr     error
	bindErr      error
	revokeErr    error
	retireErr    error
	statusErr    error
	reconcileErr error
	probeErr     error

	probeResult     acprunner.ProbeResult
	statuses        []acprunner.CredentialStatus
	reconcileResult acprunner.ReconcileResponse

	nextVersion   uint64
	stageHook     func()
	reconcileHook func()
	probeHook     func()
	// suppressAppliedOption models a runner that cannot confirm the
	// selection: Probe returns no applied option even when one was
	// requested.
	suppressAppliedOption bool

	staged  []acprunner.StageRequest
	binds   []acprunner.BindRequest
	revokes []acprunner.RevokeRequest
	retires []acprunner.RetireRequest
	// revokeDials and retireDials count every credential/retire call,
	// including the ones a configured error answers - the durable retry
	// budget is charged per dial, not per recorded success.
	revokeDials int
	retireDials int
	probes      []acprunner.ProbeRequest
	reconciles  []acprunner.ReconcileRequest
	statusIDs   []string
}

func newFakeACPRunner() *fakeACPRunner {
	return &fakeACPRunner{
		storeID:  "test-store",
		anchor:   "test-anchor",
		health:   acprunner.Health{OK: true, RunnerID: "runner-1", Generation: 7},
		profiles: []acprunner.ProfileInfo{{ID: "profile-1", AuthMethods: []string{"api-key", "browser"}}},
		// By default the staged probe succeeds and advertises one model, so
		// enrollment and rotation behave like a working vendor credential.
		probeResult: acprunner.ProbeResult{
			ProfileID:          "profile-1",
			AuthMethods:        []string{"api-key"},
			Prompt:             &acprunner.ProbePrompt{Outcome: acprunner.OutcomeSuccess, StopReason: "end_turn"},
			ModelConfigID:      "model-config",
			ModelOptions:       []acprunner.ModelOption{{Value: "vendor/model-a", Name: "Model A", Default: true}, {Value: "vendor/model-b", Name: "Model B"}},
			CurrentModelOption: "vendor/model-a",
		},
	}
}

func (f *fakeACPRunner) Handshake() acprunner.InitializeResponse {
	return acprunner.InitializeResponse{CredentialStoreID: f.storeID, ScopedRevocation: true}
}

func (f *fakeACPRunner) TrustAnchorPEM() string { return f.anchor }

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
		StageID:       req.StageID,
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
	f.revokeDials++
	if f.revokeErr != nil {
		return acprunner.RevokeResponse{}, f.revokeErr
	}
	f.revokes = append(f.revokes, req)
	return acprunner.RevokeResponse{
		InstanceKnown:  true,
		CancelledTurns: []string{"turn-1"},
	}, nil
}

func (f *fakeACPRunner) Retire(_ context.Context, req acprunner.RetireRequest) (acprunner.RetireResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retireDials++
	if f.retireErr != nil {
		return acprunner.RetireResponse{}, f.retireErr
	}
	f.retires = append(f.retires, req)
	state := acprunner.CredentialInfo{
		InstanceID: req.InstanceID, Version: req.Version, GraphRevision: req.GraphRevision,
		State: "retired",
	}
	if req.StageID != "" {
		state.State = "revoked"
	}
	return acprunner.RetireResponse{RetireResult: acprunner.RetireResult{Info: state}}, nil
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
	f.reconciles = append(f.reconciles, req)
	if f.reconcileErr != nil {
		err := f.reconcileErr
		f.mu.Unlock()
		return acprunner.ReconcileResponse{}, err
	}
	hook := f.reconcileHook
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return f.reconcileResult, nil
}

func (f *fakeACPRunner) Probe(_ context.Context, req acprunner.ProbeRequest) (acprunner.ProbeResult, error) {
	f.mu.Lock()
	if f.probeErr != nil {
		err := f.probeErr
		f.mu.Unlock()
		return acprunner.ProbeResult{}, err
	}
	f.probes = append(f.probes, req)
	hook := f.probeHook
	result := f.probeResult
	suppress := f.suppressAppliedOption
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	// A conforming runner confirms the requested selection: the fake echoes
	// the requested model option unless the test pins a mismatch or
	// suppresses the confirmation on purpose.
	if !suppress && result.AppliedModelOption == "" && req.ModelOption != "" {
		result.AppliedModelOption = req.ModelOption
	}
	result.StageProtected = req.StageID != ""
	return result, nil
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

func (f *fakeACPRunner) retireRequests() []acprunner.RetireRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]acprunner.RetireRequest(nil), f.retires...)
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

func (f *fakeACPRunner) revokeDialCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.revokeDials
}

func (f *fakeACPRunner) retireDialCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.retireDials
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
			// ACP management fails closed without a token, so the standard
			// fixture installs one and the tests authenticate with it.
			cfg.AuthToken = acpTestToken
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

func newACPFakeFixtureWithoutToken(t *testing.T, fake *fakeACPRunner) *testFixture {
	t.Helper()
	return newFixtureWithOptions(t, fixtureOptions{
		mutateConfig: func(cfg *config.Config) {
			cfg.ProviderDefs["acp"] = config.ProviderDef{
				Protocol: config.ProtocolACP,
				ACP: &config.ACPProviderConfig{
					RunnerID: "runner-1", Address: "127.0.0.1:9", ProfileID: "profile-1",
				},
			}
		},
		routerOptions: []RouterOption{acpFactory(fake)},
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

// acpTestToken is the management token installed by every fake-ACP fixture.
const acpTestToken = "acp-test-token"

// acpAuthHeader is the Authorization value the fake-ACP tests send.
const acpAuthHeader = "Bearer " + acpTestToken

func TestACPManagementFailsClosedWithoutToken(t *testing.T) {
	fake := newFakeACPRunner()
	// No AuthToken in the config: the router must deny ACP management
	// instead of silently allowing anonymous credential lifecycle access.
	f := newACPFakeFixtureWithoutToken(t, fake)

	paths := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/acp/runners/runner-1/health"},
		{http.MethodGet, "/acp/runners/runner-1/profiles"},
		{http.MethodPost, "/acp/runners/runner-1/probe"},
		{http.MethodPost, "/acp/providers/acp/probe"},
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
		resp := f.authRequest(p.method, p.path, nil, "Bearer anything")
		if resp.Code != http.StatusForbidden {
			t.Fatalf("%s %s without a configured token = %d, want 403 (fail closed): %s", p.method, p.path, resp.Code, resp.Body.String())
		}
		if !strings.Contains(resp.Body.String(), "acp_auth_not_configured") {
			t.Fatalf("%s %s error code = %s, want acp_auth_not_configured", p.method, p.path, resp.Body.String())
		}
	}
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
		{http.MethodPost, "/acp/providers/acp/probe"},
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
	}, acpAuthHeader)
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
	}, acpAuthHeader)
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
	}, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("enroll = %d: %s", resp.Code, resp.Body.String())
	}
	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/rotate", map[string]any{
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "second",
	}, acpAuthHeader); resp.Code != http.StatusOK {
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
	}, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("enroll = %d: %s", resp.Code, resp.Body.String())
	}
	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/revoke", map[string]any{}, acpAuthHeader); resp.Code != http.StatusOK {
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
	}, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("re-enroll = %d: %s", resp.Code, resp.Body.String())
	}
	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/revoke", map[string]any{"version": 1}, acpAuthHeader); resp.Code != http.StatusOK {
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

	resp := f.authRequest(http.MethodPost, "/acp/runners/runner-1/probe", map[string]any{}, acpAuthHeader)
	if resp.Code != http.StatusOK {
		t.Fatalf("anonymous probe = %d: %s", resp.Code, resp.Body.String())
	}
	probes := fake.probeRequests()
	if len(probes) != 1 || probes[0].InstanceID != "" || probes[0].CredentialVersion != 0 {
		t.Fatalf("anonymous probe request = %+v, want no credential", probes)
	}

	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "secret",
	}, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("enroll = %d: %s", resp.Code, resp.Body.String())
	}
	if resp := f.authRequest(http.MethodPost, "/acp/runners/runner-1/probe", map[string]any{}, acpAuthHeader); resp.Code != http.StatusOK {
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
		resp := f.authRequest(http.MethodPost, "/acp/runners/runner-1/probe", map[string]any{}, acpAuthHeader)
		if resp.Code != tc.want {
			t.Fatalf("probe error %v = %d, want %d: %s", tc.err, resp.Code, tc.want, resp.Body.String())
		}
	}
}

func TestACPProviderProbeUsesSelectedTransportAndCredential(t *testing.T) {
	fake := newFakeACPRunner()
	var dialed config.ACPProviderConfig
	f := newFixtureWithOptions(t, fixtureOptions{
		mutateConfig: func(cfg *config.Config) {
			cfg.AuthToken = acpTestToken
			for _, key := range []string{"a", "b"} {
				cfg.ProviderDefs[key] = config.ProviderDef{Protocol: config.ProtocolACP, ACP: &config.ACPProviderConfig{
					RunnerID: "shared", Address: key + ":1234", ProfileID: "profile-" + key,
					CredentialInstance: "instance-" + key, CredentialVersion: 1, CredentialRevision: 1, StoreID: fake.storeID, TrustAnchor: fake.anchor,
				}}
			}
		},
		routerOptions: []RouterOption{WithACPRunnerFactory(func(_ context.Context, acp config.ACPProviderConfig) (ACPRunner, error) {
			dialed = acp
			return fake, nil
		})},
	})
	resp := f.authRequest(http.MethodPost, "/acp/providers/b/probe", map[string]any{"prompt": "hello"}, acpAuthHeader)
	if resp.Code != http.StatusOK {
		t.Fatalf("probe: %d %s", resp.Code, resp.Body.String())
	}
	probes := fake.probeRequests()
	if dialed.Address != "b:1234" || len(probes) != 1 || probes[0].InstanceID != "instance-b" || probes[0].ProfileID != "profile-b" || probes[0].CredentialVersion != 1 {
		t.Fatalf("wrong transport or credential: %+v %+v", dialed, probes)
	}
	resp = f.authRequest(http.MethodPost, "/acp/providers/b/probe", map[string]any{"instanceId": "instance-a"}, acpAuthHeader)
	if resp.Code != http.StatusBadRequest || len(fake.probeRequests()) != 1 {
		t.Fatalf("credential override accepted: %d %s", resp.Code, resp.Body.String())
	}
}

func TestACPLoginStateRejectsWrongSessionExpiredAndReused(t *testing.T) {
	now := time.Unix(1700000000, 0)
	store := newACPLoginStore()
	store.now = func() time.Time { return now }

	create := func(session string) string {
		state, _, err := store.create("acp", "profile-1", "browser", sessionHashRaw(session))
		if err != nil {
			t.Fatalf("create login state: %v", err)
		}
		if state == "" {
			t.Fatal("create returned an empty state")
		}
		return state
	}

	state := create("session-a")
	if _, err := store.consume(state, sessionHashRaw("session-b")); !errors.Is(err, errACPLoginSession) {
		t.Fatalf("wrong-session consume = %v, want %v", err, errACPLoginSession)
	}
	if _, err := store.consume(state, sessionHashRaw("session-a")); err != nil {
		t.Fatalf("valid consume = %v, want nil", err)
	}
	if _, err := store.consume(state, sessionHashRaw("session-a")); !errors.Is(err, errACPLoginReused) {
		t.Fatalf("reused consume = %v, want %v", err, errACPLoginReused)
	}

	expired := create("session-a")
	now = now.Add(acpLoginTTL + time.Minute)
	if _, err := store.consume(expired, sessionHashRaw("session-a")); !errors.Is(err, errACPLoginExpired) {
		t.Fatalf("expired consume = %v, want %v", err, errACPLoginExpired)
	}
	if _, err := store.consume("never-issued", sessionHashRaw("session-a")); !errors.Is(err, errACPLoginUnknown) {
		t.Fatalf("unknown-state consume = %v, want %v", err, errACPLoginUnknown)
	}
}

func TestACPLoginCallbackRejectsUnknownState(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)
	resp := f.authRequest(http.MethodGet, "/acp/login/callback?state=missing", nil, acpAuthHeader)
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("unknown-state callback = %d, want 400: %s", resp.Code, resp.Body.String())
	}
}

func TestACPLoginRejectsUnsupportedAuthMethod(t *testing.T) {
	fake := newFakeACPRunner()
	fake.profiles = []acprunner.ProfileInfo{{ID: "profile-1", AuthMethods: []string{"api-key"}}}
	f := newACPFakeFixture(t, fake)

	resp := f.authRequest(http.MethodPost, "/acp/providers/acp/login", map[string]any{
		"profile_id": "profile-1", "auth_method": "browser",
	}, acpAuthHeader)
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("unsupported login = %d, want 400: %s", resp.Code, resp.Body.String())
	}
}

func TestACPEnrollRejectsUnsupportedAuthMethod(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)

	resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id": "profile-1", "auth_method": "bogus", "secret": "sk-secret",
	}, acpAuthHeader)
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
	}, acpAuthHeader)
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
	stageID := fake.stagedRequests()[0].StageID
	bindResp := f.authRequest(http.MethodPost, "/acp/providers/acp/bind", map[string]any{
		"stage_id": stageID,
	}, acpAuthHeader)
	if bindResp.Code != http.StatusOK {
		t.Fatalf("recovery bind = %d, want 200: %s", bindResp.Code, bindResp.Body.String())
	}
	binds := fake.bindRequests()
	if len(binds) != 1 {
		t.Fatalf("bind calls = %d, want 1 (recovered; the failed attempt never reached the runner store)", len(binds))
	}
	recovered := binds[len(binds)-1]
	if recovered.StageID != stageID || recovered.InstanceID != "acp" || recovered.Version != 1 || recovered.GraphRevision != acp.CredentialRevision {
		t.Fatalf("recovered bind = %+v, want the committed reference %+v", recovered, acp)
	}
}

func TestACPReconcileUsesDurableGraphReferences(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)

	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "secret",
	}, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("enroll = %d: %s", resp.Code, resp.Body.String())
	}
	resp := f.authRequest(http.MethodPost, "/acp/reconcile", map[string]any{}, acpAuthHeader)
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
	}, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("enroll = %d: %s", resp.Code, resp.Body.String())
	}

	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	restartedRuntime := runtime.NewRuntime(*cfg, nil, nil)
	restarted := NewRouter(f.store, restartedRuntime, nil, nil, &testServer{rt: restartedRuntime}, acpFactory(fake))

	req := httptest.NewRequest(http.MethodGet, "http://providerbridge.test/acp/providers/acp/credential", nil)
	req.Header.Set("Authorization", acpAuthHeader)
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

func TestACPEnrollDoesNotClobberConcurrentGraphEdit(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)
	fake.stageHook = func() {
		// A concurrent admin edit commits while the enroll is between its
		// reads and its commit.
		cfg, err := f.store.LoadAll()
		if err != nil {
			t.Errorf("LoadAll: %v", err)
			return
		}
		cfg.Defaults.SystemPrompt = "concurrent edit must survive"
		if _, err := f.store.SaveConfig(context.Background(), cfg); err != nil {
			t.Errorf("advance revision: %v", err)
		}
	}

	resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "sk-secret",
	}, acpAuthHeader)
	if resp.Code != http.StatusConflict {
		t.Fatalf("enroll against a moved revision = %d, want 409: %s", resp.Code, resp.Body.String())
	}
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if cfg.Defaults.SystemPrompt != "concurrent edit must survive" {
		t.Fatalf("enroll clobbered the concurrent edit: %q", cfg.Defaults.SystemPrompt)
	}
	if acp := cfg.ProviderDefs["acp"].ACP; acp.CredentialVersion != 0 {
		t.Fatalf("conflicting enroll committed a reference: %+v", acp)
	}
	// The staged credential lost its graph race and was cleaned up.
	revokes := fake.revokeRequests()
	if len(revokes) != 1 || revokes[0].Version != 1 {
		t.Fatalf("losing-stage revokes = %+v, want instance acp version 1", revokes)
	}
}

func TestACPEnrollProbesStagedCredentialAndCreatesManagedProvider(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)

	// Enroll a provider that does not exist yet, carrying the runner
	// coordinates in the request.
	resp := f.authRequest(http.MethodPost, "/acp/providers/agent-a/enroll", map[string]any{
		"runner_id":   "runner-1",
		"address":     "127.0.0.1:9",
		"profile_id":  "profile-1",
		"auth_method": "api-key",
		"secret":      "sk-secret",
	}, acpAuthHeader)
	if resp.Code != http.StatusOK {
		t.Fatalf("enroll = %d: %s", resp.Code, resp.Body.String())
	}

	// The staged credential was verified against the runner before commit.
	probes := fake.probeRequests()
	if len(probes) != 1 {
		t.Fatalf("staged probes = %d, want 1", len(probes))
	}
	probe := probes[0]
	if probe.StageID != fake.stagedRequests()[0].StageID || probe.InstanceID != "agent-a" || probe.CredentialVersion != 1 || probe.ProfileID != "profile-1" {
		t.Fatalf("staged probe = %+v, want the staged credential reference", probe)
	}
	if probe.Prompt == "" {
		t.Fatal("staged probe did not perform a real generation")
	}

	// A newly created ACP provider starts managed with an empty allowlist.
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	def, ok := cfg.ProviderDefs["agent-a"]
	if !ok {
		t.Fatal("enrolled provider missing from the graph")
	}
	if !def.Managed {
		t.Fatal("enrolled ACP provider is not managed")
	}
	if len(def.AllowedOffers) != 0 {
		t.Fatalf("new ACP provider allowlist = %v, want empty", def.AllowedOffers)
	}
	if def.ACP == nil || def.ACP.RunnerID != "runner-1" || def.ACP.CredentialInstance != "agent-a" {
		t.Fatalf("enrolled provider reference = %+v", def.ACP)
	}
}

func TestACPRotateProbesStagedCredentialBeforeCommit(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)

	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "working",
	}, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("enroll = %d: %s", resp.Code, resp.Body.String())
	}

	// The replacement key is rejected by the vendor: the staged probe fails.
	fake.mu.Lock()
	fake.probeResult.Prompt = &acprunner.ProbePrompt{
		Outcome: acprunner.OutcomeFailure,
		Error:   &acprunner.TurnError{Code: "agent_prompt_failed", Message: "401 unauthorized"},
	}
	fake.mu.Unlock()

	resp := f.authRequest(http.MethodPost, "/acp/providers/acp/rotate", map[string]any{
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "vendor-invalid",
	}, acpAuthHeader)
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("rotate with a rejected key = %d, want 400: %s", resp.Code, resp.Body.String())
	}
	if !strings.Contains(resp.Body.String(), "credential_rejected") {
		t.Fatalf("rotate rejection body = %s", resp.Body.String())
	}

	// The working generation is retained and the losing stage is revoked.
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	acp := cfg.ProviderDefs["acp"].ACP
	if acp.CredentialVersion != 1 {
		t.Fatalf("failed rotation changed the active reference: %+v", acp)
	}
	revokes := fake.revokeRequests()
	if len(revokes) != 1 || revokes[0].Version != 2 {
		t.Fatalf("losing-stage revokes = %+v, want instance acp version 2", revokes)
	}
	binds := fake.bindRequests()
	if len(binds) != 1 || binds[0].Version != 1 {
		t.Fatalf("binds after failed rotation = %+v, want only the original version 1", binds)
	}
}

func TestACPRevokeChecksRevisionBeforeTouchingRunner(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)

	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "first",
	}, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("enroll = %d: %s", resp.Code, resp.Body.String())
	}

	// A stale base_revision must be rejected before anything happens at the
	// runner: a conflicting request can no longer revoke a live credential.
	resp := f.authRequest(http.MethodPost, "/acp/providers/acp/revoke", map[string]any{
		"base_revision": "1",
	}, acpAuthHeader)
	if resp.Code != http.StatusConflict {
		t.Fatalf("revoke with a stale base revision = %d, want 409: %s", resp.Code, resp.Body.String())
	}
	if revokes := fake.revokeRequests(); len(revokes) != 0 {
		t.Fatalf("conflicting revoke touched the runner: %+v", revokes)
	}
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if acp := cfg.ProviderDefs["acp"].ACP; acp.CredentialVersion != 1 {
		t.Fatalf("conflicting revoke cleared the reference: %+v", acp)
	}

	// With the correct revision the commit clears the reference first and
	// only then revokes at the runner.
	current, err := f.store.CurrentRevision()
	if err != nil {
		t.Fatalf("CurrentRevision: %v", err)
	}
	resp = f.authRequest(http.MethodPost, "/acp/providers/acp/revoke", map[string]any{
		"base_revision": current,
	}, acpAuthHeader)
	if resp.Code != http.StatusOK {
		t.Fatalf("revoke = %d: %s", resp.Code, resp.Body.String())
	}
	revokes := fake.revokeRequests()
	if len(revokes) != 1 || revokes[0].Version != 1 {
		t.Fatalf("runner revokes = %+v, want instance acp version 1", revokes)
	}
	cfg, err = f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if acp := cfg.ProviderDefs["acp"].ACP; acp.CredentialInstance != "" {
		t.Fatalf("successful revoke left a reference: %+v", acp)
	}
}

func TestACPInterruptedBindPublishesCommittedConfig(t *testing.T) {
	fake := newFakeACPRunner()
	fake.bindErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "runner unavailable mid-bind"}
	f := newACPFakeFixture(t, fake)

	resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "sk-secret",
	}, acpAuthHeader)
	if resp.Code != http.StatusBadGateway {
		t.Fatalf("interrupted enroll = %d, want 502: %s", resp.Code, resp.Body.String())
	}

	// Publication keys off the durable commit, not the bind: the runtime
	// snapshot must already reflect the committed credential reference.
	snap := f.rt.Current()
	if snap == nil {
		t.Fatal("runtime has no snapshot")
	}
	acp := snap.Config.ProviderDefs["acp"].ACP
	if acp == nil || acp.CredentialVersion != 1 || acp.CredentialRevision == 0 {
		t.Fatalf("runtime snapshot lost the committed reference: %+v", acp)
	}
}

func TestACPReconcileRebindsInterruptedBind(t *testing.T) {
	fake := newFakeACPRunner()
	fake.bindErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "runner unavailable mid-bind"}
	f := newACPFakeFixture(t, fake)

	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "sk-secret",
	}, acpAuthHeader); resp.Code != http.StatusBadGateway {
		t.Fatalf("interrupted enroll = %d, want 502", resp.Code)
	}
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	committed := cfg.ProviderDefs["acp"].ACP

	// The runner is reachable again and reconcile reports the committed
	// reference as a retained stage: recovery must be automatic.
	fake.mu.Lock()
	fake.bindErr = nil
	fake.reconcileResult = acprunner.ReconcileResponse{ReconcileResult: acprunner.ReconcileResult{
		Retained: []acprunner.CredentialInfo{{
			StageID:       "stage-1",
			InstanceID:    "acp",
			Version:       1,
			State:         "staged",
			GraphRevision: committed.CredentialRevision,
			ProfileID:     "profile-1",
		}},
	}}
	fake.mu.Unlock()

	resp := f.authRequest(http.MethodPost, "/acp/reconcile", map[string]any{}, acpAuthHeader)
	if resp.Code != http.StatusOK {
		t.Fatalf("reconcile = %d: %s", resp.Code, resp.Body.String())
	}
	if !strings.Contains(resp.Body.String(), `"recovered"`) {
		t.Fatalf("reconcile response does not report the recovered bind: %s", resp.Body.String())
	}

	binds := fake.bindRequests()
	if len(binds) != 1 {
		t.Fatalf("bind calls = %d, want 1 automatic recovery bind", len(binds))
	}
	recovered := binds[0]
	if recovered.StageID != "stage-1" || recovered.InstanceID != "acp" ||
		recovered.Version != committed.CredentialVersion || recovered.GraphRevision != committed.CredentialRevision {
		t.Fatalf("recovery bind = %+v, want the committed reference %+v", recovered, committed)
	}
}

func TestACPReconcileReportsMissingCommittedReference(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)

	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "secret",
	}, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("enroll = %d: %s", resp.Code, resp.Body.String())
	}
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	committed := cfg.ProviderDefs["acp"].ACP
	fake.mu.Lock()
	fake.reconcileResult = acprunner.ReconcileResponse{ReconcileResult: acprunner.ReconcileResult{
		Missing: []acprunner.CredentialReference{{
			InstanceID:    committed.CredentialInstance,
			Version:       committed.CredentialVersion,
			GraphRevision: committed.CredentialRevision,
			ProfileID:     "profile-1",
		}},
	}}
	fake.mu.Unlock()

	resp := f.authRequest(http.MethodPost, "/acp/reconcile", map[string]any{}, acpAuthHeader)
	if resp.Code != http.StatusOK {
		t.Fatalf("reconcile = %d: %s", resp.Code, resp.Body.String())
	}
	if !strings.Contains(resp.Body.String(), `"missing"`) {
		t.Fatalf("reconcile response does not surface the missing reference: %s", resp.Body.String())
	}
}

func TestACPLifecycleSerializesReconcileAgainstRotation(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)

	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "first",
	}, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("enroll = %d: %s", resp.Code, resp.Body.String())
	}
	revisionBefore, err := f.store.CurrentRevision()
	if err != nil {
		t.Fatalf("CurrentRevision: %v", err)
	}

	// A reconcile stalls mid-RPC while a rotation arrives. The lifecycle lock
	// must keep the rotation's graph commit out until the reconcile (holding
	// a reference list read from the current graph) has finished, so the
	// runner can never receive a stale list that would revoke the new
	// credential after it commits.
	reconcileEntered := make(chan struct{})
	releaseReconcile := make(chan struct{})
	fake.mu.Lock()
	fake.reconcileHook = func() {
		close(reconcileEntered)
		<-releaseReconcile
	}
	fake.mu.Unlock()

	rotateDone := make(chan *httptest.ResponseRecorder, 1)
	reconcileDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		resp := f.authRequest(http.MethodPost, "/acp/reconcile", map[string]any{}, acpAuthHeader)
		reconcileDone <- resp
	}()
	<-reconcileEntered

	go func() {
		resp := f.authRequest(http.MethodPost, "/acp/providers/acp/rotate", map[string]any{
			"profile_id": "profile-1", "auth_method": "api-key", "secret": "second",
		}, acpAuthHeader)
		rotateDone <- resp
	}()

	// While the reconcile holds the lifecycle lock the rotation may stage and
	// probe, but its graph commit must not land.
	time.Sleep(50 * time.Millisecond)
	revisionMid, err := f.store.CurrentRevision()
	if err != nil {
		t.Fatalf("CurrentRevision: %v", err)
	}
	if revisionMid != revisionBefore {
		t.Fatalf("rotation committed during an in-flight reconcile: revision %q -> %q", revisionBefore, revisionMid)
	}

	close(releaseReconcile)
	if resp := <-reconcileDone; resp.Code != http.StatusOK {
		t.Fatalf("reconcile = %d: %s", resp.Code, resp.Body.String())
	}
	if resp := <-rotateDone; resp.Code != http.StatusOK {
		t.Fatalf("rotate = %d: %s", resp.Code, resp.Body.String())
	}
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if got := cfg.ProviderDefs["acp"].ACP.CredentialVersion; got != 2 {
		t.Fatalf("rotation version = %d, want 2", got)
	}
}

func TestACPStartupReconcileRecoversInterruptedBind(t *testing.T) {
	fake := newFakeACPRunner()
	fake.bindErr = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "runner unavailable mid-bind"}
	f := newACPFakeFixture(t, fake)

	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "sk-secret",
	}, acpAuthHeader); resp.Code != http.StatusBadGateway {
		t.Fatalf("interrupted enroll = %d, want 502", resp.Code)
	}
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	committed := cfg.ProviderDefs["acp"].ACP

	// A restart rebuilds the router over the committed graph; startup
	// reconciliation must recover the interrupted bind automatically.
	fake.mu.Lock()
	fake.bindErr = nil
	fake.reconcileResult = acprunner.ReconcileResponse{ReconcileResult: acprunner.ReconcileResult{
		Retained: []acprunner.CredentialInfo{{
			StageID:       "stage-1",
			InstanceID:    "acp",
			Version:       1,
			State:         "staged",
			GraphRevision: committed.CredentialRevision,
			ProfileID:     "profile-1",
		}},
	}}
	fake.mu.Unlock()

	restartedRuntime := runtime.NewRuntime(*cfg, nil, nil)
	restarted := NewRouter(f.store, restartedRuntime, nil, nil, &testServer{rt: restartedRuntime}, acpFactory(fake))
	restarted.ReconcileACPAtStartup(context.Background())

	binds := fake.bindRequests()
	if len(binds) != 1 {
		t.Fatalf("startup bind calls = %d, want 1 automatic recovery bind", len(binds))
	}
	if binds[0].StageID != "stage-1" || binds[0].Version != committed.CredentialVersion ||
		binds[0].GraphRevision != committed.CredentialRevision {
		t.Fatalf("startup recovery bind = %+v, want the committed reference %+v", binds[0], committed)
	}
}

func TestACPLoginRejectsUnimplementedBrowserMethod(t *testing.T) {
	fake := newFakeACPRunner()
	// The profile claims browser support, but the bridge cannot complete a
	// browser login: the flow must be rejected explicitly instead of issuing
	// a state that pretends enrollment can finish.
	f := newACPFakeFixture(t, fake)

	resp := f.authRequest(http.MethodPost, "/acp/providers/acp/login", map[string]any{
		"profile_id": "profile-1", "auth_method": "browser",
	}, acpAuthHeader)
	if resp.Code != http.StatusNotImplemented {
		t.Fatalf("browser login = %d, want 501: %s", resp.Code, resp.Body.String())
	}
	if !strings.Contains(resp.Body.String(), "browser_login_not_implemented") {
		t.Fatalf("browser login body = %s", resp.Body.String())
	}
}

func TestACPEnrollRejectsBrowserAuthMethod(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)

	resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id": "profile-1", "auth_method": "browser", "secret": "irrelevant",
	}, acpAuthHeader)
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("browser enroll = %d, want 400: %s", resp.Code, resp.Body.String())
	}
	if staged := fake.stagedRequests(); len(staged) != 0 {
		t.Fatalf("browser enroll staged %d credentials, want 0", len(staged))
	}
}

func TestACPOfferMaterializesVerifiedOption(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)

	// A freshly enrolled provider is managed, so enabling an offer also
	// grants it on the offer allowlist.
	if resp := f.authRequest(http.MethodPost, "/acp/providers/agent-a/enroll", map[string]any{
		"runner_id":   "runner-1",
		"address":     "127.0.0.1:9",
		"profile_id":  "profile-1",
		"auth_method": "api-key",
		"secret":      "secret",
	}, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("enroll = %d: %s", resp.Code, resp.Body.String())
	}

	resp := f.authRequest(http.MethodPost, "/acp/providers/agent-a/offers", map[string]any{
		"model_option": "vendor/model-a",
		"slug":         "agent-a-fast",
		"display_name": "Agent A Fast",
		"input_price":  1.5,
		"output_price": 3.0,
	}, acpAuthHeader)
	if resp.Code != http.StatusOK {
		t.Fatalf("enable offer = %d: %s", resp.Code, resp.Body.String())
	}

	// The probe verified the exact option against the bound credential.
	probes := fake.probeRequests()
	if len(probes) != 2 {
		t.Fatalf("probe calls = %d, want staged probe + offer probe", len(probes))
	}
	offerProbe := probes[len(probes)-1]
	if offerProbe.ModelOption != "vendor/model-a" || offerProbe.StageID != "" ||
		offerProbe.InstanceID != "agent-a" || offerProbe.CredentialVersion == 0 || offerProbe.Prompt == "" {
		t.Fatalf("offer probe = %+v, want a bound-credential verification of the option", offerProbe)
	}

	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	model, ok := cfg.Models["agent-a-fast"]
	if !ok {
		t.Fatal("materialized model missing from the graph")
	}
	if model.DisplayName != "Agent A Fast" {
		t.Fatalf("materialized model display name = %q", model.DisplayName)
	}
	def := cfg.ProviderDefs["agent-a"]
	if len(def.Offers) != 1 {
		t.Fatalf("materialized offers = %+v, want one", def.Offers)
	}
	offer := def.Offers[0]
	if offer.Model != "agent-a-fast" || offer.UpstreamName != "vendor/model-a" {
		t.Fatalf("materialized offer = %+v", offer)
	}
	if offer.Pricing.InputPrice != 1.5 || offer.Pricing.OutputPrice != 3.0 {
		t.Fatalf("materialized offer pricing = %+v", offer.Pricing)
	}
	// Managed providers expose exactly the enabled allowlist.
	if len(def.AllowedOffers) != 1 || def.AllowedOffers[0] != "agent-a-fast" {
		t.Fatalf("allowlist after enablement = %v", def.AllowedOffers)
	}

	// Enabling the same option again is idempotent and preserves prices.
	resp = f.authRequest(http.MethodPost, "/acp/providers/agent-a/offers", map[string]any{
		"model_option": "vendor/model-a", "slug": "agent-a-fast",
	}, acpAuthHeader)
	if resp.Code != http.StatusOK {
		t.Fatalf("re-enable offer = %d: %s", resp.Code, resp.Body.String())
	}
	cfg, err = f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	def = cfg.ProviderDefs["agent-a"]
	if len(def.Offers) != 1 || len(def.AllowedOffers) != 1 {
		t.Fatalf("re-enable duplicated entries: offers=%d allowlist=%v", len(def.Offers), def.AllowedOffers)
	}
	if def.Offers[0].Pricing.InputPrice != 1.5 {
		t.Fatalf("re-enable reset the explicit price: %+v", def.Offers[0].Pricing)
	}
}

func TestACPOfferRejectsUnverifiedSelection(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)

	if resp := f.authRequest(http.MethodPost, "/acp/providers/acp/enroll", map[string]any{
		"profile_id": "profile-1", "auth_method": "api-key", "secret": "secret",
	}, acpAuthHeader); resp.Code != http.StatusOK {
		t.Fatalf("enroll = %d: %s", resp.Code, resp.Body.String())
	}

	// The runner applies a different option than requested: the profile
	// cannot confirm the selection, so the offer must not be enabled.
	fake.mu.Lock()
	fake.probeResult.AppliedModelOption = "vendor/default-fallback"
	fake.mu.Unlock()
	resp := f.authRequest(http.MethodPost, "/acp/providers/acp/offers", map[string]any{
		"model_option": "vendor/model-b",
	}, acpAuthHeader)
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("offer with an unverified selection = %d, want 400: %s", resp.Code, resp.Body.String())
	}
	if !strings.Contains(resp.Body.String(), "model_selection_not_verified") {
		t.Fatalf("offer rejection body = %s", resp.Body.String())
	}
	cfg, err := f.store.LoadAll()
	if err != nil {
		t.Fatalf("LoadAll: %v", err)
	}
	if def := cfg.ProviderDefs["acp"]; len(def.Offers) != 0 {
		t.Fatalf("unverified offer was materialized: %+v", def.Offers)
	}

	// A failed authentication probe also refuses to enable anything.
	fake.mu.Lock()
	fake.probeResult.AppliedModelOption = ""
	fake.probeResult.Prompt = &acprunner.ProbePrompt{
		Outcome: acprunner.OutcomeFailure,
		Error:   &acprunner.TurnError{Code: "agent_prompt_failed", Message: "401 unauthorized"},
	}
	fake.mu.Unlock()
	resp = f.authRequest(http.MethodPost, "/acp/providers/acp/offers", map[string]any{
		"model_option": "vendor/model-b",
	}, acpAuthHeader)
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("offer with a rejected credential = %d, want 400: %s", resp.Code, resp.Body.String())
	}
}

func TestConfigImportCannotReplaceACPReference(t *testing.T) {
	fake := newFakeACPRunner()
	f := enrollACPFixture(t, fake)
	before, err := f.store.CurrentRevision()
	if err != nil {
		t.Fatal(err)
	}
	importYAML := `mode: Transform
providers:
  acp:
    protocol: acp
    acp:
      runner_id: runner-1
      address: 127.0.0.1:9
      profile_id: profile-1
      credential_instance: acp
      credential_version: 4
      credential_revision: 9007199254740993
  fallback:
    base_url: https://example.com
    api_key: fixture
routes:
  fallback-model:
    provider: fallback
    model: fallback-model
`
	resp := f.authRequest(http.MethodPost, "/config/import", map[string]string{"yaml": importYAML}, acpAuthHeader)
	if resp.Code != http.StatusOK {
		t.Fatalf("import staging = %d: %s", resp.Code, resp.Body.String())
	}
	resp = f.authRequest(http.MethodPost, "/changes/apply", nil, acpAuthHeader)
	if resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "credential_not_verified") {
		t.Fatalf("apply = %d: %s", resp.Code, resp.Body.String())
	}
	assertUnchanged := func() {
		t.Helper()
		cfg, err := f.store.LoadAll()
		if err != nil {
			t.Fatal(err)
		}
		after, err := f.store.CurrentRevision()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.ProviderDefs["acp"].ACP.CredentialVersion != 1 || after != before ||
			len(pendingRevocationRows(t, f)) != 0 || len(fake.bindRequests()) != 1 {
			t.Fatalf("unverified change had side effects: revision %s, ACP %+v", after, cfg.ProviderDefs["acp"].ACP)
		}
	}
	assertUnchanged()

	resp = f.authRequest(http.MethodPatch, "/config/graph", map[string]any{
		"baseRevision": before,
		"changes": []map[string]any{{"kind": "provider", "id": "acp", "field": "acp", "value": map[string]any{
			"runner_id": "runner-1", "address": "127.0.0.1:9", "profile_id": "profile-1",
			"credential_instance": "acp", "credential_version": 4, "credential_revision": "9007199254740993",
		}}},
	}, acpAuthHeader)
	if resp.Code != http.StatusBadRequest || !strings.Contains(resp.Body.String(), "credential_not_verified") {
		t.Fatalf("graph patch = %d: %s", resp.Code, resp.Body.String())
	}
	assertUnchanged()
}

func TestConfigGraphReportsACPRevisionAsString(t *testing.T) {
	preciseRevision := uint64(1)<<53 + 1
	f := newFixtureWithOptions(t, fixtureOptions{
		mutateConfig: func(cfg *config.Config) {
			cfg.AuthToken = acpTestToken
			cfg.ProviderDefs["agent-a"] = acpSeedReference("127.0.0.1:9", "agent-a", 1, preciseRevision)
		},
	})

	graphResp := f.authRequest(http.MethodGet, "/config/graph", nil, acpAuthHeader)
	if graphResp.Code != http.StatusOK {
		t.Fatalf("graph = %d: %s", graphResp.Code, graphResp.Body.String())
	}
	var graph struct {
		Resources []struct {
			Kind  string         `json:"kind"`
			ID    string         `json:"id"`
			Value map[string]any `json:"value"`
		} `json:"resources"`
	}
	f.decode(graphResp, &graph)
	for _, res := range graph.Resources {
		if res.Kind != "provider" || res.ID != "agent-a" {
			continue
		}
		acpValue, ok := res.Value["acp"].(map[string]any)
		if !ok {
			t.Fatalf("provider resource has no acp value: %v", res.Value)
		}
		revision, ok := acpValue["credential_revision"].(string)
		if !ok {
			t.Fatalf("credential_revision is not a decimal string: %T %v", acpValue["credential_revision"], acpValue["credential_revision"])
		}
		if revision != strconv.FormatUint(preciseRevision, 10) {
			t.Fatalf("credential_revision = %q, want %q", revision, strconv.FormatUint(preciseRevision, 10))
		}
		return
	}
	t.Fatal("provider resource for agent-a not found in the graph")
}

func TestLegacyProviderTestRejectsACPProtocol(t *testing.T) {
	fake := newFakeACPRunner()
	f := newACPFakeFixture(t, fake)

	resp := f.authRequest(http.MethodPost, "/providers/acp/test", nil, acpAuthHeader)
	if resp.Code != http.StatusBadRequest {
		t.Fatalf("legacy test on an ACP provider = %d, want 400: %s", resp.Code, resp.Body.String())
	}
	if !strings.Contains(resp.Body.String(), "acp_provider_unsupported") {
		t.Fatalf("legacy test body = %s", resp.Body.String())
	}
}
