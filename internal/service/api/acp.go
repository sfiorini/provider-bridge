// Package api serves the authenticated management surface of the bridge:
// providers, offers, routes, settings, the config graph, status and the ACP
// runner/credential lifecycle.
package api

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"providerbridge/internal/acprunner"
	"providerbridge/internal/config"
	"providerbridge/internal/service/store"
)

const (
	acpLoginTTL      = 10 * time.Minute
	acpLoginStateLen = 32
	// acpProbePrompt performs one real generation during a staged probe so a
	// vendor-rejected key is caught before the graph commits it.
	acpProbePrompt = "Reply with exactly: OK"
)

var (
	errACPProviderMissing = errors.New("acp: provider not found")
	errACPProviderNotACP  = errors.New("acp: provider is not configured for protocol \"acp\"")
	// errACPProviderChanged reports that the provider definition changed
	// between the handler's read and the serialized commit; the lifecycle op
	// must be retried against the fresh graph instead of committing blind.
	errACPProviderChanged = errors.New("acp: provider definition changed before commit")
	// errACPReferenceChanged reports that the credential reference moved on
	// between the handler's read and the serialized commit.
	errACPReferenceChanged = errors.New("acp: credential reference changed before commit")
)

// ACPRunner is the runner RPC surface the management API needs.
type ACPRunner interface {
	Health(ctx context.Context) (acprunner.Health, error)
	Profiles(ctx context.Context) ([]acprunner.ProfileInfo, error)
	Stage(ctx context.Context, req acprunner.StageRequest) (acprunner.CredentialInfo, error)
	Bind(ctx context.Context, req acprunner.BindRequest) (acprunner.CredentialInfo, error)
	Revoke(ctx context.Context, req acprunner.RevokeRequest) (acprunner.RevokeResponse, error)
	Status(ctx context.Context, instanceID string) ([]acprunner.CredentialStatus, error)
	Reconcile(ctx context.Context, req acprunner.ReconcileRequest) (acprunner.ReconcileResponse, error)
	Probe(ctx context.Context, req acprunner.ProbeRequest) (acprunner.ProbeResult, error)
	Close() error
}

// ACPRunnerFactory dials a runner from a provider's durable ACP reference.
type ACPRunnerFactory func(ctx context.Context, acp config.ACPProviderConfig) (ACPRunner, error)

// RouterOption customizes the API router.
type RouterOption func(*Router)

// WithACPRunnerFactory replaces the real runner dialer (used by tests).
func WithACPRunnerFactory(factory ACPRunnerFactory) RouterOption {
	return func(r *Router) { r.acpFactory = factory }
}

// WithACPLoginClock overrides the login-state clock (used by tests).
func WithACPLoginClock(now func() time.Time) RouterOption {
	return func(r *Router) {
		if r.acpLogins != nil {
			r.acpLogins.now = now
		}
	}
}

// acpLoginState is one in-flight browser-login attempt. It is deliberately
// memory-only: a bridge restart invalidates pending callbacks, and a durable
// graph commit is the only durable outcome.
type acpLoginState struct {
	State       string
	SessionHash string
	Provider    string
	ProfileID   string
	AuthMethod  string
	ExpiresAt   time.Time
	Used        bool
}

type acpLoginStore struct {
	mu     sync.Mutex
	now    func() time.Time
	states map[string]*acpLoginState
}

func newACPLoginStore() *acpLoginStore {
	return &acpLoginStore{now: time.Now, states: make(map[string]*acpLoginState)}
}

func (s *acpLoginStore) create(provider, profileID, authMethod, sessionHash string) (string, time.Time, error) {
	raw := make([]byte, acpLoginStateLen)
	if _, err := rand.Read(raw); err != nil {
		return "", time.Time{}, fmt.Errorf("generate acp login state: %w", err)
	}
	state := hex.EncodeToString(raw)
	now := s.now()
	expires := now.Add(acpLoginTTL)
	s.mu.Lock()
	defer s.mu.Unlock()
	for key, st := range s.states {
		if now.After(st.ExpiresAt) {
			delete(s.states, key)
		}
	}
	s.states[state] = &acpLoginState{
		State:       state,
		SessionHash: sessionHash,
		Provider:    provider,
		ProfileID:   profileID,
		AuthMethod:  authMethod,
		ExpiresAt:   expires,
	}
	return state, expires, nil
}

var (
	errACPLoginUnknown = errors.New("acp: unknown login state")
	errACPLoginReused  = errors.New("acp: login state already used")
	errACPLoginExpired = errors.New("acp: login state expired")
	errACPLoginSession = errors.New("acp: login state belongs to another management session")
)

func (s *acpLoginStore) consume(state, sessionHash string) (*acpLoginState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.states[state]
	if !ok {
		return nil, errACPLoginUnknown
	}
	if st.Used {
		return nil, errACPLoginReused
	}
	if s.now().After(st.ExpiresAt) {
		st.Used = true
		return nil, errACPLoginExpired
	}
	if st.SessionHash != sessionHash {
		return nil, errACPLoginSession
	}
	st.Used = true
	return st, nil
}

// sessionHashRaw hashes one Authorization header value so a login state binds
// to the management session that created it.
func sessionHashRaw(authorization string) string {
	sum := sha256.Sum256([]byte(authorization))
	return hex.EncodeToString(sum[:])
}

func sessionHash(req *http.Request) string {
	return sessionHashRaw(req.Header.Get("Authorization"))
}

// defaultACPRunnerFactory dials the runner with the configured TLS material.
func defaultACPRunnerFactory(ctx context.Context, acp config.ACPProviderConfig) (ACPRunner, error) {
	tlsCfg, err := acpTLSConfig(acp)
	if err != nil {
		return nil, err
	}
	client, err := acprunner.Dial(ctx, acprunner.DialConfig{
		Address:  acp.Address,
		TLS:      tlsCfg,
		BridgeID: acp.BridgeID,
		RunnerID: acp.RunnerID,
		Logger:   slog.Default(),
	})
	if err != nil {
		return nil, err
	}
	return client, nil
}

func acpTLSConfig(acp config.ACPProviderConfig) (*tls.Config, error) {
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if acp.ServerName != "" {
		tlsCfg.ServerName = acp.ServerName
	}
	if acp.CAFile != "" {
		pem, err := os.ReadFile(acp.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read acp ca_file: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("acp ca_file contains no certificates")
		}
		tlsCfg.RootCAs = pool
	}
	if acp.CertFile != "" || acp.KeyFile != "" {
		if acp.CertFile == "" || acp.KeyFile == "" {
			return nil, errors.New("acp cert_file and key_file must be set together")
		}
		cert, err := tls.LoadX509KeyPair(acp.CertFile, acp.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("load acp client certificate: %w", err)
		}
		tlsCfg.Certificates = []tls.Certificate{cert}
	}
	return tlsCfg, nil
}

func (r *Router) acpRunner(ctx context.Context, acp config.ACPProviderConfig) (ACPRunner, error) {
	factory := r.acpFactory
	if factory == nil {
		factory = defaultACPRunnerFactory
	}
	return factory(ctx, acp)
}

func (r *Router) loadACPConfig(key string) (*config.Config, config.ACPProviderConfig, error) {
	cfg, err := r.store.LoadAll()
	if err != nil {
		return nil, config.ACPProviderConfig{}, fmt.Errorf("load config for acp provider %q: %w", key, err)
	}
	def, ok := cfg.ProviderDefs[key]
	if !ok {
		return nil, config.ACPProviderConfig{}, errACPProviderMissing
	}
	if def.Protocol != config.ProtocolACP || def.ACP == nil {
		return nil, config.ACPProviderConfig{}, errACPProviderNotACP
	}
	return cfg, *def.ACP, nil
}

// acpProviderByRunner resolves one provider definition for a runner ID. When
// several providers share a runner, the lowest provider key wins so health,
// profiles and probe always target the same transport coordinates.
func (r *Router) acpProviderByRunner(runnerID string) (*config.Config, config.ACPProviderConfig, string, error) {
	cfg, err := r.store.LoadAll()
	if err != nil {
		return nil, config.ACPProviderConfig{}, "", fmt.Errorf("load config for acp runner %q: %w", runnerID, err)
	}
	keys := make([]string, 0, len(cfg.ProviderDefs))
	for key, def := range cfg.ProviderDefs {
		if def.Protocol == config.ProtocolACP && def.ACP != nil && def.ACP.RunnerID == runnerID {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 {
		return nil, config.ACPProviderConfig{}, "", errACPProviderMissing
	}
	sort.Strings(keys)
	def := cfg.ProviderDefs[keys[0]]
	return cfg, *def.ACP, keys[0], nil
}

func (r *Router) acpLoginsStore() *acpLoginStore {
	if r.acpLogins == nil {
		r.acpLogins = newACPLoginStore()
	}
	return r.acpLogins
}

// acpErrorStatus maps runner RPC errors to stable HTTP statuses.
func acpErrorStatus(err error) (int, string) {
	var rpcErr *acprunner.Error
	if errors.As(err, &rpcErr) {
		switch rpcErr.Code {
		case acprunner.CodeNotFound:
			return http.StatusNotFound, "acp_not_found"
		case acprunner.CodeConflict:
			return http.StatusConflict, "acp_conflict"
		case acprunner.CodeUnauthorized:
			return http.StatusUnauthorized, "acp_unauthorized"
		case acprunner.CodeRevoked:
			return http.StatusGone, "acp_credential_revoked"
		case acprunner.CodeInvalidParams, acprunner.CodeUnsupportedCapability,
			acprunner.CodeUnsupportedProtocolVersion, acprunner.CodeMalformed:
			return http.StatusBadRequest, "acp_invalid_request"
		case acprunner.CodeLimitExceeded:
			return http.StatusTooManyRequests, "acp_limit_exceeded"
		case acprunner.CodeCanceled:
			return http.StatusRequestTimeout, "acp_canceled"
		default:
			return http.StatusBadGateway, "acp_runner_error"
		}
	}
	return http.StatusBadGateway, "acp_runner_error"
}

func respondACPError(w http.ResponseWriter, err error) {
	status, code := acpErrorStatus(err)
	respondError(w, status, code, err.Error())
}

func (r *Router) handleACPRunnerHealth(w http.ResponseWriter, req *http.Request) {
	_, acp, key, err := r.acpProviderByRunner(req.PathValue("runner"))
	if err != nil {
		respondACPProviderError(w, err)
		return
	}
	runner, err := r.acpRunner(req.Context(), acp)
	if err != nil {
		respondACPError(w, err)
		return
	}
	defer runner.Close()
	health, err := runner.Health(req.Context())
	if err != nil {
		respondACPError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"provider": key, "runner": acp.RunnerID, "health": health})
}

func (r *Router) handleACPRunnerProfiles(w http.ResponseWriter, req *http.Request) {
	_, acp, key, err := r.acpProviderByRunner(req.PathValue("runner"))
	if err != nil {
		respondACPProviderError(w, err)
		return
	}
	runner, err := r.acpRunner(req.Context(), acp)
	if err != nil {
		respondACPError(w, err)
		return
	}
	defer runner.Close()
	profiles, err := runner.Profiles(req.Context())
	if err != nil {
		respondACPError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"provider": key, "runner": acp.RunnerID, "profiles": profiles})
}

func (r *Router) handleACPRunnerProbe(w http.ResponseWriter, req *http.Request) {
	_, acp, key, err := r.acpProviderByRunner(req.PathValue("runner"))
	if err != nil {
		respondACPProviderError(w, err)
		return
	}
	var body acprunner.ProbeRequest
	if err := decodeStrictJSON(req, &body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid_json", fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	if body.InstanceID == "" {
		body.InstanceID = acp.CredentialInstance
	}
	if body.ProfileID == "" {
		body.ProfileID = acp.ProfileID
	}
	if body.CredentialVersion == 0 {
		body.CredentialVersion = acp.CredentialVersion
	}
	runner, err := r.acpRunner(req.Context(), acp)
	if err != nil {
		respondACPError(w, err)
		return
	}
	defer runner.Close()
	result, err := runner.Probe(req.Context(), body)
	if err != nil {
		respondACPError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"provider": key, "runner": acp.RunnerID, "probe": result})
}

func (r *Router) handleACPRunnerReconcile(w http.ResponseWriter, req *http.Request) {
	runnerID := req.PathValue("runner")
	if _, _, _, err := r.acpProviderByRunner(runnerID); err != nil {
		respondACPProviderError(w, err)
		return
	}
	results, err := r.reconcileACPRunners(req.Context(), []string{runnerID})
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_reconcile_error", err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"runner": runnerID, "result": results[runnerID]})
}

func (r *Router) handleACPReconcile(w http.ResponseWriter, req *http.Request) {
	cfg, err := r.store.LoadAll()
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_config_error", err.Error())
		return
	}
	runnerIDs := make([]string, 0)
	seen := make(map[string]bool)
	for _, def := range cfg.ProviderDefs {
		if def.Protocol != config.ProtocolACP || def.ACP == nil {
			continue
		}
		if !seen[def.ACP.RunnerID] {
			seen[def.ACP.RunnerID] = true
			runnerIDs = append(runnerIDs, def.ACP.RunnerID)
		}
	}
	sort.Strings(runnerIDs)
	results, err := r.reconcileACPRunners(req.Context(), runnerIDs)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_reconcile_error", err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"runners": results})
}

// acpReconcileOutcome is the per-runner reconcile report.
type acpReconcileOutcome struct {
	References   []acprunner.CredentialReference `json:"references"`
	Result       *acprunner.ReconcileResponse    `json:"result,omitempty"`
	Recovered    []acprunner.CredentialInfo      `json:"recovered,omitempty"`
	RecoveryErrs []string                        `json:"recoveryErrors,omitempty"`
	Missing      []acprunner.CredentialReference `json:"missing,omitempty"`
	Error        string                          `json:"error,omitempty"`
}

// reconcileACPRunners reconciles the given runners with the currently
// committed graph and automatically re-binds credentials whose enrollment
// committed but whose bind was interrupted (crash or runner outage between
// commit and bind). The whole sweep runs under the ACP lifecycle lock and
// reads references from a freshly loaded graph, so it can never send a stale
// reference list that would make the runner revoke a newly committed
// credential.
func (r *Router) reconcileACPRunners(ctx context.Context, runnerIDs []string) (map[string]*acpReconcileOutcome, error) {
	r.acpMu.Lock()
	defer r.acpMu.Unlock()

	cfg, err := r.store.LoadAll()
	if err != nil {
		return nil, fmt.Errorf("load config for acp reconcile: %w", err)
	}
	outcomes := make(map[string]*acpReconcileOutcome, len(runnerIDs))
	for _, runnerID := range runnerIDs {
		outcome := &acpReconcileOutcome{
			References: acpReferencesForRunner(cfg, runnerID),
		}
		outcomes[runnerID] = outcome
		acp, ok := acpConfigForRunner(cfg, runnerID)
		if !ok {
			outcome.Error = fmt.Sprintf("no provider is configured for runner %q", runnerID)
			continue
		}
		runner, err := r.acpRunner(ctx, acp)
		if err != nil {
			outcome.Error = err.Error()
			continue
		}
		result, err := runner.Reconcile(ctx, acprunner.ReconcileRequest{References: outcome.References})
		if err != nil {
			outcome.Error = err.Error()
			runner.Close()
			continue
		}
		outcome.Result = &result
		outcome.Missing = result.Missing
		// Interrupted-bind recovery: every durable reference whose runner-side
		// version is still staged (and confirmed for exactly that graph
		// revision) is bound now. Binding is idempotent for already bound
		// references and is skipped entirely for them.
		for _, ref := range outcome.References {
			info := findRetainedStage(result.Retained, ref)
			if info == nil {
				continue
			}
			bound, bindErr := runner.Bind(ctx, acprunner.BindRequest{
				StageID:       info.StageID,
				InstanceID:    ref.InstanceID,
				Version:       ref.Version,
				GraphRevision: ref.GraphRevision,
			})
			if bindErr != nil {
				outcome.RecoveryErrs = append(outcome.RecoveryErrs,
					fmt.Sprintf("bind %s version %d: %v", ref.InstanceID, ref.Version, bindErr))
				continue
			}
			outcome.Recovered = append(outcome.Recovered, bound)
		}
		runner.Close()
	}
	return outcomes, nil
}

// ReconcileACPAtStartup brings every configured ACP runner back in line with
// the committed graph after a restart: durable references are reconciled and
// interrupted binds are recovered automatically. It is best-effort and
// log-only; the manual reconcile endpoints surface the same information.
func (r *Router) ReconcileACPAtStartup(ctx context.Context) {
	cfg, err := r.store.LoadAll()
	if err != nil {
		slog.Warn("acp startup reconcile skipped: config unavailable", "error", err)
		return
	}
	runnerIDs := make([]string, 0)
	seen := make(map[string]bool)
	for _, def := range cfg.ProviderDefs {
		if def.Protocol != config.ProtocolACP || def.ACP == nil {
			continue
		}
		if !seen[def.ACP.RunnerID] {
			seen[def.ACP.RunnerID] = true
			runnerIDs = append(runnerIDs, def.ACP.RunnerID)
		}
	}
	if len(runnerIDs) == 0 {
		return
	}
	sort.Strings(runnerIDs)
	outcomes, err := r.reconcileACPRunners(ctx, runnerIDs)
	if err != nil {
		slog.Warn("acp startup reconcile failed", "error", err)
		return
	}
	for _, runnerID := range runnerIDs {
		outcome := outcomes[runnerID]
		if outcome == nil {
			continue
		}
		if outcome.Error != "" {
			slog.Warn("acp startup reconcile failed", "runner", runnerID, "error", outcome.Error)
		}
		for _, ref := range outcome.Missing {
			slog.Warn("acp startup reconcile found a committed credential missing at the runner; re-enroll it",
				"runner", runnerID, "instance", ref.InstanceID, "version", ref.Version)
		}
		for _, info := range outcome.Recovered {
			slog.Info("acp startup reconcile recovered an interrupted bind",
				"runner", runnerID, "instance", info.InstanceID, "version", info.Version)
		}
	}
}

// acpConfigForRunner returns the transport coordinates of one provider bound
// to the given runner.
func acpConfigForRunner(cfg *config.Config, runnerID string) (config.ACPProviderConfig, bool) {
	bestKey := ""
	var best config.ACPProviderConfig
	for key, def := range cfg.ProviderDefs {
		if def.Protocol != config.ProtocolACP || def.ACP == nil || def.ACP.RunnerID != runnerID {
			continue
		}
		if bestKey == "" || key < bestKey {
			bestKey = key
			best = *def.ACP
		}
	}
	return best, bestKey != ""
}

// findRetainedStage matches a durable reference with a retained staged
// version for the same graph revision.
func findRetainedStage(retained []acprunner.CredentialInfo, ref acprunner.CredentialReference) *acprunner.CredentialInfo {
	for i := range retained {
		info := &retained[i]
		if info.InstanceID != ref.InstanceID || info.Version != ref.Version {
			continue
		}
		if string(info.State) != "staged" || info.GraphRevision != ref.GraphRevision {
			continue
		}
		return info
	}
	return nil
}

func acpReferencesForRunner(cfg *config.Config, runnerID string) []acprunner.CredentialReference {
	refs := make([]acprunner.CredentialReference, 0)
	for _, def := range cfg.ProviderDefs {
		if def.Protocol != config.ProtocolACP || def.ACP == nil || def.ACP.RunnerID != runnerID {
			continue
		}
		if def.ACP.CredentialInstance == "" || def.ACP.CredentialVersion == 0 {
			continue
		}
		refs = append(refs, acprunner.CredentialReference{
			InstanceID:    def.ACP.CredentialInstance,
			Version:       def.ACP.CredentialVersion,
			GraphRevision: def.ACP.CredentialRevision,
			ProfileID:     def.ACP.ProfileID,
		})
	}
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].InstanceID != refs[j].InstanceID {
			return refs[i].InstanceID < refs[j].InstanceID
		}
		return refs[i].Version < refs[j].Version
	})
	return refs
}

func (r *Router) handleACPProviderCredential(w http.ResponseWriter, req *http.Request) {
	key := req.PathValue("key")
	_, acp, err := r.loadACPConfig(key)
	if err != nil {
		respondACPProviderError(w, err)
		return
	}
	runner, err := r.acpRunner(req.Context(), acp)
	if err != nil {
		respondACPError(w, err)
		return
	}
	defer runner.Close()
	statuses, err := runner.Status(req.Context(), acp.CredentialInstance)
	if err != nil {
		respondACPError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{
		"provider": key,
		"runner":   acp.RunnerID,
		"reference": map[string]any{
			"profile_id":          acp.ProfileID,
			"credential_instance": acp.CredentialInstance,
			"credential_version":  acp.CredentialVersion,
			"credential_revision": acp.CredentialRevision,
		},
		"instances": statuses,
	})
}

type acpEnrollRequest struct {
	BaseRevision string `json:"base_revision"`
	ProfileID    string `json:"profile_id"`
	InstanceID   string `json:"instance_id"`
	AuthMethod   string `json:"auth_method"`
	Secret       string `json:"secret"`
	// Creation fields are only used when the provider does not exist yet.
	RunnerID   string `json:"runner_id"`
	Address    string `json:"address"`
	ServerName string `json:"server_name"`
	CAFile     string `json:"ca_file"`
	CertFile   string `json:"cert_file"`
	KeyFile    string `json:"key_file"`
	BridgeID   string `json:"bridge_id"`
}

func (r *Router) handleACPProviderEnroll(w http.ResponseWriter, req *http.Request) {
	key := req.PathValue("key")
	var body acpEnrollRequest
	if err := decodeStrictJSON(req, &body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid_json", fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	if strings.TrimSpace(body.Secret) == "" {
		respondError(w, http.StatusBadRequest, "missing_secret", "secret is required")
		return
	}
	r.enrollOrRotateACP(w, req, key, body, false)
}

func (r *Router) handleACPProviderRotate(w http.ResponseWriter, req *http.Request) {
	key := req.PathValue("key")
	var body acpEnrollRequest
	if err := decodeStrictJSON(req, &body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid_json", fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	if strings.TrimSpace(body.Secret) == "" {
		respondError(w, http.StatusBadRequest, "missing_secret", "secret is required")
		return
	}
	r.enrollOrRotateACP(w, req, key, body, true)
}

// acpEnrollPlan is the validated intent of one enroll/rotate request, built
// from the graph state at request time. The graph commit itself re-reads the
// config under the writer lock and re-applies the mutation there, so a
// concurrent graph edit either wins the revision race (this request fails
// cleanly and the staged secret is cleaned up) or is preserved in the
// committed snapshot.
type acpEnrollPlan struct {
	key        string
	create     bool
	rotate     bool
	runnerID   string
	address    string
	serverName string
	caFile     string
	certFile   string
	keyFile    string
	bridgeID   string
	profileID  string
	instanceID string
	authMethod string
	secret     string
}

func (r *Router) enrollOrRotateACP(w http.ResponseWriter, req *http.Request, key string, body acpEnrollRequest, rotate bool) {
	plan, err := r.planEnrollOrRotate(key, body, rotate)
	if err != nil {
		respondACPPlanError(w, err)
		return
	}

	// Read the revision before anything touches the runner: it is the CAS
	// precondition for the later commit, and the committed snapshot is
	// re-loaded under the writer lock, so a stale snapshot can never be
	// paired with a fresh revision.
	currentRevision, err := r.store.CurrentRevision()
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_revision_error", err.Error())
		return
	}
	if body.BaseRevision != "" && body.BaseRevision != currentRevision {
		respondError(w, http.StatusConflict, "revision_conflict", "base_revision does not match the current revision")
		return
	}
	nextRevision, err := nextACPRevision(currentRevision)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_revision_error", err.Error())
		return
	}

	runner, err := r.acpRunner(req.Context(), plan.acpConfig())
	if err != nil {
		respondACPError(w, err)
		return
	}
	defer runner.Close()

	profile, err := acpFindProfile(req.Context(), runner, plan.profileID)
	if err != nil {
		respondACPError(w, err)
		return
	}
	authMethod := plan.authMethod
	if authMethod == "" {
		if len(profile.AuthMethods) == 1 {
			authMethod = profile.AuthMethods[0]
		} else {
			respondError(w, http.StatusBadRequest, "missing_auth_method", "auth_method is required when the profile supports multiple methods")
			return
		}
	}
	if !acpSupportsAuth(profile.AuthMethods, authMethod) {
		respondError(w, http.StatusBadRequest, "unsupported_auth_method", fmt.Sprintf("profile %q does not support auth method %q", profile.ID, authMethod))
		return
	}
	if acpBrowserAuthMethod(authMethod) {
		respondError(w, http.StatusBadRequest, "unsupported_auth_method",
			fmt.Sprintf("auth method %q requires a browser login flow the bridge does not implement; enroll a write-only secret instead", authMethod))
		return
	}

	staged, err := runner.Stage(req.Context(), acprunner.StageRequest{
		InstanceID:    plan.instanceID,
		ProfileID:     plan.profileID,
		AuthMethod:    authMethod,
		Secret:        plan.secret,
		GraphRevision: nextRevision,
	})
	if err != nil {
		respondACPError(w, err)
		return
	}

	// Secure staged probe: verify the staged credential against the real
	// runner before the graph commits it. A vendor-rejected key must never
	// retire the working generation, so the probe gates the commit.
	probe, probeErr := r.probeStagedCredential(req.Context(), runner, plan, staged)
	if probeErr != nil {
		r.revokeLosingStage(req.Context(), runner, staged.InstanceID, staged.Version)
		respondError(w, http.StatusBadRequest, "credential_rejected",
			fmt.Sprintf("the staged credential failed verification: %v", probeErr))
		return
	}
	if !acpProbeSucceeded(probe) {
		r.revokeLosingStage(req.Context(), runner, staged.InstanceID, staged.Version)
		respondJSON(w, http.StatusBadRequest, map[string]any{
			"error": map[string]string{
				"code":    "credential_rejected",
				"message": "the staged credential failed verification against the runner; the previous credential is retained",
			},
			"probe": probe,
		})
		return
	}

	r.acpMu.Lock()
	_, commitErr := r.configGraphService().CommitACP(req.Context(), currentRevision, nextRevision, func(fresh *config.Config) error {
		return plan.apply(fresh, staged.InstanceID, staged.Version, nextRevision, authMethod)
	})
	if commitErr == nil {
		// Bind inside the lifecycle lock so a concurrent reconcile cannot
		// run between the commit and the bind.
		bound, bindErr := runner.Bind(req.Context(), acprunner.BindRequest{
			StageID:       staged.StageID,
			InstanceID:    staged.InstanceID,
			Version:       staged.Version,
			GraphRevision: nextRevision,
		})
		r.acpMu.Unlock()
		if bindErr != nil {
			// The graph is committed and published; only the runner-side
			// activation is pending. Startup and manual reconcile recover
			// the bind automatically.
			respondJSON(w, http.StatusBadGateway, map[string]any{
				"status":   "unbound",
				"provider": key,
				"revision": strconv.FormatUint(nextRevision, 10),
				"staged":   staged,
				"probe":    probe,
				"note":     "the credential reference is committed; reconcile re-binds it automatically",
				"error":    bindErr.Error(),
			})
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{
			"status":     "bound",
			"provider":   key,
			"revision":   strconv.FormatUint(nextRevision, 10),
			"credential": bound,
			"probe":      probe,
		})
		return
	}
	r.acpMu.Unlock()

	// The stage lost the graph race: remove it only after confirming the
	// durable graph does not reference it.
	r.revokeLosingStage(req.Context(), runner, staged.InstanceID, staged.Version)
	switch {
	case errors.Is(commitErr, errACPProviderChanged), errors.Is(commitErr, errACPReferenceChanged):
		respondError(w, http.StatusConflict, "revision_conflict",
			fmt.Sprintf("the provider changed before the ACP credential could be committed: %v", commitErr))
	case isRevisionConflict(commitErr):
		respondError(w, http.StatusConflict, "revision_conflict",
			"the config graph changed before the ACP credential could be committed")
	default:
		respondError(w, http.StatusInternalServerError, "acp_commit_error", commitErr.Error())
	}
}

// planEnrollOrRotate validates the request against the current graph and
// builds the mutation plan. It performs no writes.
func (r *Router) planEnrollOrRotate(key string, body acpEnrollRequest, rotate bool) (*acpEnrollPlan, error) {
	cfg, err := r.store.LoadAll()
	if err != nil {
		return nil, fmt.Errorf("load config for acp provider %q: %w", key, err)
	}
	plan := &acpEnrollPlan{
		key:        key,
		rotate:     rotate,
		authMethod: strings.TrimSpace(body.AuthMethod),
		secret:     body.Secret,
	}
	if def, exists := cfg.ProviderDefs[key]; exists {
		if def.Protocol != config.ProtocolACP || def.ACP == nil {
			return nil, errACPProviderNotACP
		}
		if rotate && (def.ACP.CredentialInstance == "" || def.ACP.CredentialVersion == 0) {
			return nil, &acpPlanError{status: http.StatusConflict, code: "acp_not_bound",
				msg: "provider has no bound credential to rotate"}
		}
		plan.profileID = strings.TrimSpace(body.ProfileID)
		if plan.profileID == "" {
			plan.profileID = def.ACP.ProfileID
		}
		plan.instanceID = strings.TrimSpace(body.InstanceID)
		if plan.instanceID == "" {
			plan.instanceID = def.ACP.CredentialInstance
		}
	} else {
		if rotate {
			return nil, errACPProviderMissing
		}
		plan.create = true
		plan.runnerID = strings.TrimSpace(body.RunnerID)
		plan.address = strings.TrimSpace(body.Address)
		plan.serverName = strings.TrimSpace(body.ServerName)
		plan.caFile = strings.TrimSpace(body.CAFile)
		plan.certFile = strings.TrimSpace(body.CertFile)
		plan.keyFile = strings.TrimSpace(body.KeyFile)
		plan.bridgeID = strings.TrimSpace(body.BridgeID)
		plan.profileID = strings.TrimSpace(body.ProfileID)
		plan.instanceID = strings.TrimSpace(body.InstanceID)
	}
	if plan.profileID == "" {
		return nil, &acpPlanError{status: http.StatusBadRequest, code: "missing_profile", msg: "profile_id is required"}
	}
	if plan.instanceID == "" {
		plan.instanceID = key
	}
	if plan.create {
		if plan.runnerID == "" || plan.address == "" {
			return nil, &acpPlanError{status: http.StatusBadRequest, code: "missing_runner", msg: "runner_id and address are required"}
		}
	}
	return plan, nil
}

func (p *acpEnrollPlan) acpConfig() config.ACPProviderConfig {
	return config.ACPProviderConfig{
		RunnerID:   p.runnerID,
		Address:    p.address,
		ServerName: p.serverName,
		CAFile:     p.caFile,
		CertFile:   p.certFile,
		KeyFile:    p.keyFile,
		BridgeID:   p.bridgeID,
		ProfileID:  p.profileID,
	}
}

// apply mutates a freshly loaded graph: it writes the staged credential
// reference and refuses to commit over a provider definition that changed
// while the request was in flight.
func (p *acpEnrollPlan) apply(fresh *config.Config, instanceID string, version uint64, revision uint64, authMethod string) error {
	def, ok := fresh.ProviderDefs[p.key]
	if p.create {
		if ok {
			return fmt.Errorf("%w: provider %q was created concurrently", errACPProviderChanged, p.key)
		}
		// New managed providers start with an empty offer allowlist: only
		// explicitly enabled (materialized) offers become addressable.
		def = config.ProviderDef{
			Protocol: config.ProtocolACP,
			Managed:  true,
			ACP: &config.ACPProviderConfig{
				RunnerID:   p.runnerID,
				Address:    p.address,
				ServerName: p.serverName,
				CAFile:     p.caFile,
				CertFile:   p.certFile,
				KeyFile:    p.keyFile,
				BridgeID:   p.bridgeID,
			},
		}
	} else {
		if !ok {
			return fmt.Errorf("%w: provider %q was deleted concurrently", errACPProviderChanged, p.key)
		}
		if def.Protocol != config.ProtocolACP || def.ACP == nil {
			return fmt.Errorf("%w: provider %q is no longer an ACP provider", errACPProviderChanged, p.key)
		}
	}
	def.Protocol = config.ProtocolACP
	if def.ACP == nil {
		def.ACP = &config.ACPProviderConfig{}
	}
	if p.create {
		def.ACP.RunnerID = p.runnerID
		def.ACP.Address = p.address
		def.ACP.ServerName = p.serverName
		def.ACP.CAFile = p.caFile
		def.ACP.CertFile = p.certFile
		def.ACP.KeyFile = p.keyFile
		def.ACP.BridgeID = p.bridgeID
	}
	def.ACP.ProfileID = p.profileID
	def.ACP.CredentialInstance = instanceID
	def.ACP.CredentialVersion = version
	def.ACP.CredentialRevision = revision
	fresh.ProviderDefs[p.key] = def
	return nil
}

// acpPlanError is a request-validation failure with a stable HTTP mapping.
type acpPlanError struct {
	status int
	code   string
	msg    string
}

func (e *acpPlanError) Error() string { return e.msg }

func respondACPPlanError(w http.ResponseWriter, err error) {
	var planErr *acpPlanError
	if errors.As(err, &planErr) {
		respondError(w, planErr.status, planErr.code, planErr.msg)
		return
	}
	respondACPProviderError(w, err)
}

// probeStagedCredential verifies a staged credential with a disposable
// session and one real generation before the graph commits it.
func (r *Router) probeStagedCredential(ctx context.Context, runner ACPRunner, plan *acpEnrollPlan, staged acprunner.CredentialInfo) (acprunner.ProbeResult, error) {
	return runner.Probe(ctx, acprunner.ProbeRequest{
		InstanceID:        staged.InstanceID,
		ProfileID:         plan.profileID,
		CredentialVersion: staged.Version,
		StageID:           staged.StageID,
		Prompt:            acpProbePrompt,
	})
}

// acpProbeSucceeded reports whether a staged probe both ran and produced a
// successful generation. Any failure (including a missing prompt result)
// fails closed: the previous credential is retained.
func acpProbeSucceeded(probe acprunner.ProbeResult) bool {
	return probe.Prompt != nil && probe.Prompt.Outcome == acprunner.OutcomeSuccess
}

// revokeLosingStage removes a stage that never became the committed
// reference. It re-checks the durable graph first: a stage that is somehow
// referenced (an ambiguous commit outcome) must never be revoked blindly, and
// a failed cleanup is logged for the next reconcile instead of passing
// silently.
func (r *Router) revokeLosingStage(ctx context.Context, runner ACPRunner, instanceID string, version uint64) {
	cfg, err := r.store.LoadAll()
	if err != nil {
		slog.Warn("acp losing-stage check failed: config unavailable", "instance", instanceID, "version", version, "error", err)
	} else {
		for _, def := range cfg.ProviderDefs {
			if def.ACP != nil && def.ACP.CredentialInstance == instanceID && def.ACP.CredentialVersion == version {
				slog.Warn("acp losing stage left in place: the graph still references it",
					"instance", instanceID, "version", version)
				return
			}
		}
	}
	if _, err := runner.Revoke(ctx, acprunner.RevokeRequest{InstanceID: instanceID, Version: version}); err != nil {
		slog.Warn("acp losing-stage revoke failed; the runner reconcile or staged TTL will collect it",
			"instance", instanceID, "version", version, "error", err)
	}
}

type acpBindRequest struct {
	StageID       string `json:"stage_id"`
	GraphRevision uint64 `json:"graph_revision"`
}

func (r *Router) handleACPProviderBind(w http.ResponseWriter, req *http.Request) {
	key := req.PathValue("key")
	_, acp, err := r.loadACPConfig(key)
	if err != nil {
		respondACPProviderError(w, err)
		return
	}
	var body acpBindRequest
	if err := decodeStrictJSON(req, &body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid_json", fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	if body.StageID == "" || acp.CredentialInstance == "" || acp.CredentialVersion == 0 {
		respondError(w, http.StatusBadRequest, "acp_not_staged", "stage_id and a committed credential reference are required")
		return
	}
	if body.GraphRevision == 0 {
		body.GraphRevision = acp.CredentialRevision
	}
	runner, err := r.acpRunner(req.Context(), acp)
	if err != nil {
		respondACPError(w, err)
		return
	}
	defer runner.Close()
	r.acpMu.Lock()
	info, err := runner.Bind(req.Context(), acprunner.BindRequest{
		StageID:       body.StageID,
		InstanceID:    acp.CredentialInstance,
		Version:       acp.CredentialVersion,
		GraphRevision: body.GraphRevision,
	})
	r.acpMu.Unlock()
	if err != nil {
		respondACPError(w, err)
		return
	}
	// Binding is runner-side activation only: the graph reference is already
	// committed and published, so no runtime publication is needed here.
	respondJSON(w, http.StatusOK, map[string]any{"provider": key, "credential": info})
}

type acpRevokeRequest struct {
	BaseRevision string `json:"base_revision"`
	Version      uint64 `json:"version"`
}

func (r *Router) handleACPProviderRevoke(w http.ResponseWriter, req *http.Request) {
	key := req.PathValue("key")
	var body acpRevokeRequest
	if err := decodeStrictJSON(req, &body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid_json", fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	_, acp, err := r.loadACPConfig(key)
	if err != nil {
		respondACPProviderError(w, err)
		return
	}
	if acp.CredentialInstance == "" {
		respondError(w, http.StatusConflict, "acp_not_bound", "provider has no bound credential")
		return
	}
	version := body.Version
	if version == 0 {
		version = acp.CredentialVersion
	}
	runner, err := r.acpRunner(req.Context(), acp)
	if err != nil {
		respondACPError(w, err)
		return
	}
	defer runner.Close()

	r.acpMu.Lock()
	defer r.acpMu.Unlock()

	// A non-active version is a runner-only cleanup: the graph reference is
	// untouched.
	if version != acp.CredentialVersion {
		revoked, err := runner.Revoke(req.Context(), acprunner.RevokeRequest{
			InstanceID: acp.CredentialInstance,
			Version:    version,
		})
		if err != nil {
			respondACPError(w, err)
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{
			"status":   "revoked",
			"provider": key,
			"revoked":  revoked,
			"note":     "the active credential reference was left unchanged",
		})
		return
	}

	// Active version: keep one revision-consistent lifecycle. The revision
	// precondition is checked and the graph reference cleared under the
	// serialized commit BEFORE the runner revokes anything, so a conflicting
	// request can no longer revoke a credential the graph still references.
	currentRevision, err := r.store.CurrentRevision()
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_revision_error", err.Error())
		return
	}
	if body.BaseRevision != "" && body.BaseRevision != currentRevision {
		respondError(w, http.StatusConflict, "revision_conflict",
			"base_revision does not match the current revision; the credential was not revoked")
		return
	}
	nextRevision, err := nextACPRevision(currentRevision)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_revision_error", err.Error())
		return
	}
	_, commitErr := r.configGraphService().CommitACP(req.Context(), currentRevision, nextRevision, func(fresh *config.Config) error {
		def, ok := fresh.ProviderDefs[key]
		if !ok || def.Protocol != config.ProtocolACP || def.ACP == nil {
			return fmt.Errorf("%w: provider %q changed before revocation", errACPProviderChanged, key)
		}
		if def.ACP.CredentialInstance != acp.CredentialInstance || def.ACP.CredentialVersion != version {
			return fmt.Errorf("%w: the active credential moved on before revocation", errACPReferenceChanged)
		}
		def.ACP.CredentialInstance = ""
		def.ACP.CredentialVersion = 0
		def.ACP.CredentialRevision = 0
		fresh.ProviderDefs[key] = def
		return nil
	})
	if commitErr != nil {
		switch {
		case errors.Is(commitErr, errACPReferenceChanged):
			// A concurrent lifecycle op advanced the reference; the requested
			// version is no longer the active one, so fall back to the
			// runner-only cleanup without touching the graph.
			revoked, err := runner.Revoke(req.Context(), acprunner.RevokeRequest{
				InstanceID: acp.CredentialInstance,
				Version:    version,
			})
			if err != nil {
				respondACPError(w, err)
				return
			}
			respondJSON(w, http.StatusOK, map[string]any{
				"status":   "revoked",
				"provider": key,
				"revoked":  revoked,
				"note":     "the active credential reference moved on concurrently and was left unchanged",
			})
			return
		case errors.Is(commitErr, errACPProviderChanged):
			respondError(w, http.StatusConflict, "revision_conflict", commitErr.Error())
		case isRevisionConflict(commitErr):
			respondError(w, http.StatusConflict, "revision_conflict",
				"the config graph changed before the credential could be revoked; nothing was revoked")
		default:
			respondError(w, http.StatusInternalServerError, "acp_commit_error", commitErr.Error())
		}
		return
	}

	// The graph no longer references the credential and the runtime snapshot
	// is published. Revoke at the runner; if that fails the reference is
	// already cleared and the next reconcile collects the orphaned version.
	revoked, revokeErr := runner.Revoke(req.Context(), acprunner.RevokeRequest{
		InstanceID: acp.CredentialInstance,
		Version:    version,
	})
	if revokeErr != nil {
		slog.Warn("acp revocation committed but the runner revoke failed; reconcile will collect the orphaned version",
			"provider", key, "instance", acp.CredentialInstance, "version", version, "error", revokeErr)
		respondJSON(w, http.StatusBadGateway, map[string]any{
			"status":   "revoked_pending_runner",
			"provider": key,
			"revision": strconv.FormatUint(nextRevision, 10),
			"error":    revokeErr.Error(),
			"note":     "the graph reference is cleared; retry with an explicit version or run reconcile to finish the runner-side revocation",
		})
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{
		"status":   "revoked",
		"provider": key,
		"revision": strconv.FormatUint(nextRevision, 10),
		"revoked":  revoked,
	})
}

// acpOfferRequest enables one discovered offer on an ACP provider. The
// option is verified against the live runner before it is materialized as a
// public model and a provider offer in the same graph commit.
type acpOfferRequest struct {
	ModelOption   string  `json:"model_option"`
	Slug          string  `json:"slug"`
	DisplayName   string  `json:"display_name"`
	Description   string  `json:"description"`
	Priority      int     `json:"priority"`
	ContextWindow int     `json:"context_window"`
	InputPrice    float64 `json:"input_price"`
	OutputPrice   float64 `json:"output_price"`
}

func (r *Router) handleACPProviderOffer(w http.ResponseWriter, req *http.Request) {
	key := req.PathValue("key")
	var body acpOfferRequest
	if err := decodeStrictJSON(req, &body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid_json", fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	modelOption := strings.TrimSpace(body.ModelOption)
	if modelOption == "" {
		respondError(w, http.StatusBadRequest, "missing_model_option", "model_option is required")
		return
	}
	slug := strings.TrimSpace(body.Slug)
	if slug == "" {
		// Public model IDs must not contain the "/" used by provider/model
		// addressing, so derive the slug from the option value.
		slug = strings.ReplaceAll(modelOption, "/", "-")
	}
	cfg, acp, err := r.loadACPConfig(key)
	if err != nil {
		respondACPProviderError(w, err)
		return
	}
	if acp.CredentialInstance == "" || acp.CredentialVersion == 0 {
		respondError(w, http.StatusConflict, "acp_not_bound", "provider has no bound credential; enroll one before enabling offers")
		return
	}

	// Verify the exact option against the live runner with one real
	// generation: a profile that cannot confirm the selection must never
	// have its default output labeled as the requested model.
	runner, err := r.acpRunner(req.Context(), acp)
	if err != nil {
		respondACPError(w, err)
		return
	}
	defer runner.Close()
	probe, err := runner.Probe(req.Context(), acprunner.ProbeRequest{
		InstanceID:        acp.CredentialInstance,
		ProfileID:         acp.ProfileID,
		CredentialVersion: acp.CredentialVersion,
		ModelOption:       modelOption,
		Prompt:            acpProbePrompt,
	})
	if err != nil {
		respondACPError(w, err)
		return
	}
	if !acpProbeSucceeded(probe) {
		respondJSON(w, http.StatusBadRequest, map[string]any{
			"error": map[string]string{
				"code":    "credential_rejected",
				"message": "the bound credential failed verification; the offer was not enabled",
			},
			"probe": probe,
		})
		return
	}
	if probe.AppliedModelOption != "" && probe.AppliedModelOption != modelOption {
		respondJSON(w, http.StatusBadRequest, map[string]any{
			"error": map[string]string{
				"code":    "model_selection_not_verified",
				"message": fmt.Sprintf("the runner applied %q instead of the requested option %q", probe.AppliedModelOption, modelOption),
			},
			"probe": probe,
		})
		return
	}

	// Validate the materialized candidate up front so bad input (ID
	// collisions, dangling references) fails as 400 before any commit.
	candidate, planErr := materializeACPOffer(*cfg, key, slug, modelOption, body)
	if planErr != nil {
		respondError(w, http.StatusBadRequest, "validation_error", planErr.Error())
		return
	}
	if err := candidate.Validate(); err != nil {
		respondError(w, http.StatusBadRequest, "validation_error", err.Error())
		return
	}

	currentRevision, err := r.store.CurrentRevision()
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_revision_error", err.Error())
		return
	}
	nextRevision, err := nextACPRevision(currentRevision)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_revision_error", err.Error())
		return
	}

	r.acpMu.Lock()
	_, commitErr := r.configGraphService().CommitACP(req.Context(), currentRevision, nextRevision, func(fresh *config.Config) error {
		materialized, err := materializeACPOffer(*fresh, key, slug, modelOption, body)
		if err != nil {
			return err
		}
		*fresh = *materialized
		return nil
	})
	r.acpMu.Unlock()
	if commitErr != nil {
		switch {
		case errors.Is(commitErr, errACPProviderChanged), errors.Is(commitErr, errACPReferenceChanged):
			respondError(w, http.StatusConflict, "revision_conflict", commitErr.Error())
		case isRevisionConflict(commitErr):
			respondError(w, http.StatusConflict, "revision_conflict",
				"the config graph changed before the offer could be enabled")
		default:
			respondError(w, http.StatusInternalServerError, "acp_commit_error", commitErr.Error())
		}
		return
	}

	respondJSON(w, http.StatusOK, map[string]any{
		"status":       "enabled",
		"provider":     key,
		"revision":     strconv.FormatUint(nextRevision, 10),
		"slug":         slug,
		"model_option": modelOption,
		"probe":        probe,
		"disappeared":  disappearedOffers(*cfg, key, probe),
	})
}

// materializeACPOffer writes the public ModelDef and the provider offer
// together, preserving existing shared metadata and explicit prices, and
// enables the slug on a managed provider's offer allowlist.
func materializeACPOffer(cfg config.Config, key, slug, modelOption string, body acpOfferRequest) (*config.Config, error) {
	def, ok := cfg.ProviderDefs[key]
	if !ok || def.Protocol != config.ProtocolACP || def.ACP == nil {
		return nil, fmt.Errorf("%w: provider %q is no longer an ACP provider", errACPProviderChanged, key)
	}
	// The public model is created when missing and left untouched when it
	// already exists (existing shared metadata and explicit prices are
	// authoritative).
	if _, exists := cfg.Models[slug]; !exists {
		model := config.ModelDef{
			DisplayName:   body.DisplayName,
			Description:   body.Description,
			ContextWindow: body.ContextWindow,
		}
		if model.DisplayName == "" {
			model.DisplayName = modelOption
		}
		cfg.Models[slug] = model
	}
	offerIdx := -1
	for i, offer := range def.Offers {
		if offer.Model == slug {
			offerIdx = i
			break
		}
	}
	pricing := config.ModelPricing{
		InputPrice:  body.InputPrice,
		OutputPrice: body.OutputPrice,
	}
	if offerIdx >= 0 {
		offer := def.Offers[offerIdx]
		// An existing offer keeps its saved values; only newly supplied
		// fields update it.
		if body.Priority != 0 {
			offer.Priority = body.Priority
		}
		if body.InputPrice != 0 || body.OutputPrice != 0 {
			offer.Pricing = pricing
		}
		offer.Disabled = false
		offer.UpstreamName = modelOption
		def.Offers[offerIdx] = offer
	} else {
		def.Offers = append(def.Offers, config.OfferEntry{
			Model:        slug,
			UpstreamName: modelOption,
			Priority:     body.Priority,
			Pricing:      pricing,
		})
	}
	if def.Managed {
		present := false
		for _, allowed := range def.AllowedOffers {
			if allowed == slug {
				present = true
				break
			}
		}
		if !present {
			def.AllowedOffers = append(def.AllowedOffers, slug)
		}
	}
	cfg.ProviderDefs[key] = def
	return &cfg, nil
}

// disappearedOffers flags previously enabled offers of one ACP provider
// whose upstream option is no longer advertised by the profile, so a refresh
// can surface them for review instead of silently serving a fallback model.
func disappearedOffers(cfg config.Config, providerKey string, probe acprunner.ProbeResult) []string {
	advertised := make(map[string]bool, len(probe.ModelOptions))
	for _, option := range probe.ModelOptions {
		advertised[option.Value] = true
	}
	def, ok := cfg.ProviderDefs[providerKey]
	if !ok {
		return nil
	}
	missing := make([]string, 0)
	for _, offer := range def.Offers {
		if offer.Disabled || offer.UpstreamName == "" {
			continue
		}
		if !advertised[offer.UpstreamName] {
			missing = append(missing, offer.UpstreamName)
		}
	}
	sort.Strings(missing)
	return missing
}

type acpLoginRequest struct {
	ProfileID  string `json:"profile_id"`
	AuthMethod string `json:"auth_method"`
}

func (r *Router) handleACPProviderLogin(w http.ResponseWriter, req *http.Request) {
	key := req.PathValue("key")
	_, acp, err := r.loadACPConfig(key)
	if err != nil {
		respondACPProviderError(w, err)
		return
	}
	var body acpLoginRequest
	if err := decodeStrictJSON(req, &body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid_json", fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	profileID := strings.TrimSpace(body.ProfileID)
	if profileID == "" {
		profileID = acp.ProfileID
	}
	if profileID == "" {
		respondError(w, http.StatusBadRequest, "missing_profile", "profile_id is required")
		return
	}
	authMethod := strings.TrimSpace(body.AuthMethod)
	if authMethod == "" {
		authMethod = "browser"
	}
	if !acpBrowserAuthMethod(authMethod) {
		respondError(w, http.StatusBadRequest, "unsupported_auth_method", fmt.Sprintf("auth method %q is not a browser login method", authMethod))
		return
	}
	runner, err := r.acpRunner(req.Context(), acp)
	if err != nil {
		respondACPError(w, err)
		return
	}
	defer runner.Close()
	profile, err := acpFindProfile(req.Context(), runner, profileID)
	if err != nil {
		respondACPError(w, err)
		return
	}
	if !acpSupportsAuth(profile.AuthMethods, authMethod) {
		respondError(w, http.StatusBadRequest, "unsupported_auth_method", fmt.Sprintf("profile %q does not support auth method %q", profile.ID, authMethod))
		return
	}
	// The bridge cannot complete a browser login today: the runner has no
	// wire for exchanging a browser login result for a staged credential,
	// and a vendor redirect could never satisfy the management-session-bound
	// callback behind the authenticated API surface. Reject explicitly
	// instead of issuing a state that pretends enrollment can finish.
	respondError(w, http.StatusNotImplemented, "browser_login_not_implemented",
		fmt.Sprintf("browser login for profile %q is not implemented: enroll a write-only secret via POST /acp/providers/%s/enroll", profileID, key))
}

func (r *Router) handleACPLoginCallback(w http.ResponseWriter, req *http.Request) {
	state := req.URL.Query().Get("state")
	if state == "" {
		respondError(w, http.StatusBadRequest, "missing_state", "state is required")
		return
	}
	st, err := r.acpLoginsStore().consume(state, sessionHash(req))
	if err != nil {
		switch {
		case errors.Is(err, errACPLoginUnknown):
			respondError(w, http.StatusBadRequest, "unknown_login_state", err.Error())
		case errors.Is(err, errACPLoginReused):
			respondError(w, http.StatusConflict, "login_state_reused", err.Error())
		case errors.Is(err, errACPLoginExpired):
			respondError(w, http.StatusGone, "login_state_expired", err.Error())
		case errors.Is(err, errACPLoginSession):
			respondError(w, http.StatusForbidden, "login_state_wrong_session", err.Error())
		default:
			respondError(w, http.StatusInternalServerError, "acp_login_error", err.Error())
		}
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{
		"status":   "accepted",
		"provider": st.Provider,
		"state":    st.State,
	})
}

func isRevisionConflict(err error) bool {
	return errors.Is(err, store.ErrRevisionConflict)
}

// nextACPRevision computes the exact revision an ACP commit will pin: strictly
// greater than the current revision and at least the current clock tick, so
// it stays compatible with the graph's monotonic decimal-nanosecond scheme.
func nextACPRevision(current string) (uint64, error) {
	var currentNum uint64
	if current != "" {
		n, err := strconv.ParseUint(current, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("parse current graph revision %q: %w", current, err)
		}
		currentNum = n
	}
	next := uint64(time.Now().UnixNano())
	if currentNum+1 > next {
		next = currentNum + 1
	}
	return next, nil
}

func acpFindProfile(ctx context.Context, runner ACPRunner, profileID string) (acprunner.ProfileInfo, error) {
	profiles, err := runner.Profiles(ctx)
	if err != nil {
		return acprunner.ProfileInfo{}, err
	}
	for _, profile := range profiles {
		if profile.ID == profileID {
			return profile, nil
		}
	}
	return acprunner.ProfileInfo{}, &acprunner.Error{Code: acprunner.CodeNotFound, Message: fmt.Sprintf("profile %q not found", profileID)}
}

func acpSupportsAuth(methods []string, method string) bool {
	for _, m := range methods {
		if m == method {
			return true
		}
	}
	return false
}

func acpBrowserAuthMethod(method string) bool {
	switch strings.ToLower(method) {
	case "browser", "oauth", "oauth2", "device-code":
		return true
	default:
		return false
	}
}

func respondACPProviderError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errACPProviderMissing):
		respondError(w, http.StatusNotFound, "acp_provider_not_found", err.Error())
	case errors.Is(err, errACPProviderNotACP):
		respondError(w, http.StatusBadRequest, "acp_provider_invalid", err.Error())
	default:
		respondError(w, http.StatusInternalServerError, "acp_config_error", err.Error())
	}
}
