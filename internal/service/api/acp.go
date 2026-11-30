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
	"encoding/base64"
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
	errACPScopedRevocation    = errors.New("runner must advertise scoped credential revocation and a persistent credential-store identity")
	errACPProviderMissing     = errors.New("acp: provider not found")
	errACPRunnerTrustConflict = errors.New("resolve the conflicting CA configurations for this runner before changing credentials")
	errACPCredentialShared    = errors.New("another provider references this ACP credential instance")
	errACPProviderNotACP      = errors.New("acp: provider is not configured for protocol \"acp\"")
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
	Retire(ctx context.Context, req acprunner.RetireRequest) (acprunner.RetireResponse, error)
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

// WithACPStartupRetryBackoff overrides the base backoff of the retryable
// startup recovery (used by tests; production keeps the one-second default).
func WithACPStartupRetryBackoff(d time.Duration) RouterOption {
	return func(r *Router) { r.acpStartupRetryBackoff = d }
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
	if acp.RunnerID == "" {
		return nil, errors.New("acp: an expected runner identity is required")
	}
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
	roots := []byte(acp.TrustAnchor)
	if len(roots) == 0 && acp.CAFile != "" {
		pem, err := os.ReadFile(acp.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read acp ca_file: %w", err)
		}
		roots = pem
	}
	if len(roots) != 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(roots) {
			return nil, errors.New("acp trust configuration contains no certificates")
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
	runner, err := factory(ctx, acp)
	if err != nil {
		return nil, err
	}
	if acp.StoreID == "" {
		return runner, nil
	}
	storeID, anchor, err := acpRunnerProof(runner)
	if err == nil && (storeID != acp.StoreID || anchor != acp.TrustAnchor) {
		err = &acprunner.Error{Code: acprunner.CodeUnavailable, Message: "runner does not match the recorded credential store and TLS trust anchor"}
	}
	if err != nil {
		runner.Close()
		return nil, err
	}
	return runner, nil
}

func acpRunnerProof(runner ACPRunner) (storeID, anchor string, err error) {
	peer, ok := runner.(interface {
		Handshake() acprunner.InitializeResponse
		TrustAnchorPEM() string
	})
	if ok {
		handshake := peer.Handshake()
		anchor = peer.TrustAnchorPEM()
		if handshake.ScopedRevocation && handshake.CredentialStoreID != "" && anchor != "" {
			return handshake.CredentialStoreID, anchor, nil
		}
	}
	return "", "", errACPScopedRevocation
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

// ----------------------------------------------------------------------------
// Durable pending revocations
// ----------------------------------------------------------------------------

// acpPendingRevocationKind is the operational_state row kind for a runner
// revocation that was committed in the graph but not (yet) completed at the
// runner: the secret stays live there until a reconcile retry finishes or an
// administrator cancels the pending revocation.
const acpPendingRevocationKind = "acp_revocation"

// acpRevocationAutoAttemptLimit bounds the automatic per-row retry budget of
// a durable pending revocation. Beyond it the row stays durable and listed
// (an administrator can cancel it or fix the runner) but reconcile stops
// dialing for it, so a permanently dead runner cannot drive unbounded retry
// traffic. A fresh graph edit that re-records the intent resets the counter.
const acpRevocationAutoAttemptLimit = 16

// acpPendingRevocationTarget is one parsed pending-revocation row.
type acpPendingRevocationTarget struct {
	RunnerID   string
	InstanceID string
	Version    uint64
}

func parseACPRevocationKey(scopeKey string) (acpPendingRevocationTarget, bool) {
	parts := strings.Split(scopeKey, ":")
	if len(parts) == 0 || parts[0] != acpPendingRevocationKind {
		return acpPendingRevocationTarget{}, false
	}
	switch {
	case len(parts) == 6 && parts[1] == "v2", len(parts) == 5 && parts[1] == "v3", len(parts) == 7 && parts[1] == "v4",
		len(parts) == 9 && parts[1] == "v5":
		decode := base64.RawURLEncoding.DecodeString
		runner, runnerErr := decode(parts[2])
		instance, instanceErr := decode(parts[3])
		version, versionErr := strconv.ParseUint(parts[4], 10, 64)
		return acpPendingRevocationTarget{string(runner), string(instance), version},
			runnerErr == nil && instanceErr == nil && versionErr == nil && len(runner) > 0 && len(instance) > 0 && version > 0
	case len(parts) == 4:
		version, err := strconv.ParseUint(parts[3], 10, 64)
		return acpPendingRevocationTarget{parts[1], parts[2], version},
			err == nil && parts[1] != "" && parts[2] != "" && version > 0
	default:
		return acpPendingRevocationTarget{}, false
	}
}

// acpOperationalStore returns the store's operational-state surface when the
// configured store supports it. A store without operational state keeps the
// in-memory behavior: revocations are retried by reconcile but not durable
// across restarts.
func (r *Router) acpOperationalStore() store.OperationalStateStore {
	if s, ok := r.store.(store.OperationalStateStore); ok {
		return s
	}
	return nil
}

// listPendingACPRevocations returns every durable pending revocation.
func (r *Router) listPendingACPRevocations(ctx context.Context) ([]store.OperationalStateRow, error) {
	return r.listACPOperationalStates(ctx, acpPendingRevocationKind)
}

func (r *Router) listACPOperationalStates(ctx context.Context, kind string) ([]store.OperationalStateRow, error) {
	ops := r.acpOperationalStore()
	if ops == nil {
		return nil, nil
	}
	rows, err := ops.LoadOperationalStates(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]store.OperationalStateRow, 0)
	for _, row := range rows {
		if row.Kind != kind {
			continue
		}
		out = append(out, row)
	}
	return out, nil
}

// cancelPendingACPRevocationRow removes one durable pending revocation,
// either because the retry completed or because the row is obsolete.
func (r *Router) cancelPendingACPRevocationRow(ctx context.Context, scopeKey string) error {
	ops := r.acpOperationalStore()
	if ops == nil {
		return nil
	}
	return ops.DeleteOperationalState(ctx, scopeKey)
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

// handleACPProviderProbe selects the complete credential and transport from a
// single provider. Callers cannot substitute another instance or profile.
func (r *Router) handleACPProviderProbe(w http.ResponseWriter, req *http.Request) {
	key := req.PathValue("key")
	cfg, acp, err := r.loadACPConfig(key)
	if err != nil {
		respondACPProviderError(w, err)
		return
	}
	var body struct {
		Prompt string `json:"prompt,omitempty"`
	}
	if err := decodeStrictJSON(req, &body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid_json", fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	if acp.CredentialInstance == "" || acp.ProfileID == "" || acp.CredentialVersion == 0 || acp.StoreID == "" || acp.TrustAnchor == "" {
		respondError(w, http.StatusConflict, "acp_unbound", "provider requires a verified credential before probing")
		return
	}
	runner, err := r.acpRunner(req.Context(), acp)
	if err != nil {
		respondACPError(w, err)
		return
	}
	defer runner.Close()
	result, err := runner.Probe(req.Context(), acprunner.ProbeRequest{InstanceID: acp.CredentialInstance, ProfileID: acp.ProfileID, CredentialVersion: acp.CredentialVersion, Prompt: body.Prompt})
	if err != nil {
		respondACPError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{"provider": key, "runner": acp.RunnerID, "probe": result, "disappeared": disappearedOffers(*cfg, key, result)})
}

func (r *Router) handleACPRunnerProbe(w http.ResponseWriter, req *http.Request) {
	cfg, acp, key, err := r.acpProviderByRunner(req.PathValue("runner"))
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
	// Standalone discovery reports disappeared selections too: previously
	// enabled offers whose upstream option the profile no longer advertises
	// are surfaced for review instead of silently serving a fallback model.
	respondJSON(w, http.StatusOK, map[string]any{
		"provider":    key,
		"runner":      acp.RunnerID,
		"probe":       result,
		"disappeared": disappearedOffers(*cfg, key, result),
	})
}

func (r *Router) handleACPRunnerReconcile(w http.ResponseWriter, req *http.Request) {
	runnerID := req.PathValue("runner")
	results, err := r.reconcileACPRunners(req.Context(), []string{runnerID})
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_reconcile_error", err.Error())
		return
	}
	if results[runnerID] == nil {
		respondACPProviderError(w, errACPProviderMissing)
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
	// Pending work can outlive the corresponding provider or precede its
	// creation. Include runners named only in the operational state.
	pendingRunners, err := r.acpPendingLifecycleRunners(req.Context())
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_reconcile_error", err.Error())
		return
	}
	for _, id := range pendingRunners {
		if !seen[id] {
			seen[id] = true
			runnerIDs = append(runnerIDs, id)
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
	// Unpinned names references that recovery deliberately does not act on:
	// legacy unpinned definitions and definitions pinned to another store.
	Unpinned []string `json:"unpinned,omitempty"`
	// PendingRevocations lists durable revocations still waiting for this
	// runner; RevocationErrs reports why a retry did not complete.
	PendingRevocations []acpPendingRevocationView `json:"pendingRevocations,omitempty"`
	RevocationErrs     []string                   `json:"revocationErrors,omitempty"`
	// PredecessorCleanups lists durable rotation drains still waiting for
	// this runner; PredecessorErrs reports why a retry did not complete.
	PredecessorCleanups []acpPendingRevocationView `json:"predecessorCleanups,omitempty"`
	PredecessorErrs     []string                   `json:"predecessorErrors,omitempty"`
	Error               string                     `json:"error,omitempty"`
}

// acpPendingRevocationView is one durable revocation awaiting retry or
// cancellation. The secret itself is never carried here.
type acpPendingRevocationView struct {
	IntentID string `json:"intent_id"`
	// Kind separates revocation intents from predecessor cleanup intents.
	Kind             string `json:"kind,omitempty"`
	RunnerID         string `json:"runner_id"`
	InstanceID       string `json:"instance_id"`
	Version          uint64 `json:"version"`
	GraphRevision    string `json:"graph_revision,omitempty"`
	Attempts         int    `json:"attempts"`
	Reason           string `json:"reason,omitempty"`
	Exhausted        bool   `json:"exhausted"`
	TransportMissing bool   `json:"transport_missing,omitempty"`
}

func acpRevocationView(row store.OperationalStateRow, target acpPendingRevocationTarget) acpPendingRevocationView {
	transport, err := decodeACPTransport(row.Metadata)
	return acpPendingRevocationView{
		IntentID: row.ScopeKey, Kind: acpPendingRevocationKind,
		RunnerID: target.RunnerID, InstanceID: target.InstanceID, Version: target.Version,
		GraphRevision: row.Generation, Attempts: row.FailureCount, Reason: row.Reason,
		Exhausted:        row.FailureCount >= acpRevocationAutoAttemptLimit,
		TransportMissing: err != nil || !transport.usable() || transport.RunnerID != target.RunnerID,
	}
}

// reconcileACPRunners uses the current transports for reference reconciliation
// and each intent's recorded transport for revocation. A failed reconciliation
// cannot prevent an independent revocation attempt from running.
func (r *Router) reconcileACPRunners(ctx context.Context, runnerIDs []string) (map[string]*acpReconcileOutcome, error) {
	r.acpMu.Lock()
	defer r.acpMu.Unlock()

	// The startup retry queue feeds this function; a duplicated runner id
	// would process every intent twice in one pass - dialing twice,
	// charging the durable attempt budget twice and re-upserting stale row
	// copies whose intent already completed during the first pass. Dedup
	// first so every intent is attempted exactly once per call.
	deduplicated := make([]string, 0, len(runnerIDs))
	seenRunners := make(map[string]bool, len(runnerIDs))
	for _, id := range runnerIDs {
		if seenRunners[id] {
			continue
		}
		seenRunners[id] = true
		deduplicated = append(deduplicated, id)
	}
	runnerIDs = deduplicated

	cfg, err := r.store.LoadAll()
	if err != nil {
		return nil, fmt.Errorf("load config for acp reconcile: %w", err)
	}
	pending, err := r.listPendingACPRevocations(ctx)
	if err != nil {
		return nil, fmt.Errorf("list pending revocations: %w", err)
	}
	stages, err := r.listACPOperationalStates(ctx, acpStageIntentKind)
	if err != nil {
		return nil, fmt.Errorf("list ACP stage intents: %w", err)
	}
	predecessors, err := r.listACPOperationalStates(ctx, acpPredecessorKind)
	if err != nil {
		return nil, fmt.Errorf("list ACP predecessor cleanups: %w", err)
	}
	outcomes := make(map[string]*acpReconcileOutcome, len(runnerIDs))
	for _, runnerID := range runnerIDs {
		outcome := &acpReconcileOutcome{}
		// A trust conflict gates only reference reconciliation; stage
		// intents, pending revocations and predecessor cleanups carry their
		// own recorded transports and still run below.
		proof, proofErr := acpConfiguredStore(cfg, runnerID)
		if proofErr != nil {
			outcome.Error = proofErr.Error()
			outcomes[runnerID] = outcome
		} else {
			proof.RunnerID = runnerID
			outcome.Unpinned = acpUnpinnedRunnerReferences(cfg, proof)
			if proof.StoreID != "" {
				outcome.References = acpStoreReferencesFor(cfg, proof)
			}
			seen := make(map[acpRunnerTransport]bool)
			var transportErr error
			for _, key := range sortedProviderKeys(cfg.ProviderDefs) {
				def := cfg.ProviderDefs[key]
				if !isACPProviderDef(def) || def.ACP.RunnerID != runnerID {
					continue
				}
				outcomes[runnerID] = outcome
				if proof.StoreID == "" {
					// Without a recorded store proof, a matching credential
					// at the current endpoint may belong to another volume.
					break
				}
				transport := acpTransportOf(*def.ACP)
				transport.ProfileID = ""
				transport.CredentialRevision = 0
				if seen[transport] {
					continue
				}
				seen[transport] = true
				acp := *def.ACP
				acp.StoreID, acp.TrustAnchor = proof.StoreID, proof.TrustAnchor
				if err := r.reconcileACPTransport(ctx, cfg, acp, outcome); err != nil {
					transportErr = errors.Join(transportErr, err)
					continue
				}
				transportErr = nil
				break
			}
			if transportErr != nil {
				outcome.Error = transportErr.Error()
			}
		}
		for _, row := range stages {
			intent, err := decodeACPStageIntent(row)
			if err != nil {
				slog.Warn("cannot decode ACP stage intent", "revision", row.Generation, "error", err)
				continue
			}
			if intent.Transport.RunnerID == runnerID {
				outcomes[runnerID] = outcome
				if err := r.reconcileACPStageIntent(ctx, cfg, row, intent); err != nil {
					outcome.RecoveryErrs = append(outcome.RecoveryErrs, err.Error())
				}
			}
		}

		for _, row := range pending {
			target, ok := parseACPRevocationKey(row.ScopeKey)
			if ok && target.RunnerID == runnerID {
				outcomes[runnerID] = outcome
				r.reconcilePendingRevocation(ctx, cfg, row, target, false, outcome)
			}
		}
		for _, row := range predecessors {
			target, _, ok := parseACPPredecessorKey(row.ScopeKey)
			if !ok {
				slog.Warn("cannot parse ACP predecessor cleanup key", "scopeKey", row.ScopeKey)
				continue
			}
			if target.RunnerID == runnerID {
				outcomes[runnerID] = outcome
				r.reconcileACPPredecessor(ctx, cfg, row, target, false, outcome)
			}
		}
	}
	return outcomes, nil
}

const acpRecoveryTimeout = 5 * time.Second

func (r *Router) reconcileACPTransport(ctx context.Context, cfg *config.Config, acp config.ACPProviderConfig, outcome *acpReconcileOutcome) error {
	ctx, cancel := context.WithTimeout(ctx, acpRecoveryTimeout)
	defer cancel()
	runner, err := r.acpRunner(ctx, acp)
	if err != nil {
		return err
	}
	defer runner.Close()
	refs := outcome.References
	result, err := runner.Reconcile(ctx, acprunner.ReconcileRequest{References: refs, ReferencesOnly: true})
	if err != nil {
		return err
	}
	outcome.Result = &result
	outcome.Missing = result.Missing
	for _, ref := range refs {
		info := findRetainedStage(result.Retained, ref)
		if info == nil {
			continue
		}
		if acpPartitionedBindConflicts(cfg, acp.RunnerID, acp.StoreID, ref) {
			outcome.RecoveryErrs = append(outcome.RecoveryErrs, fmt.Sprintf("bind %s version %d: %v", ref.InstanceID, ref.Version, errACPCredentialShared))
			continue
		}
		bound, err := runner.Bind(ctx, acprunner.BindRequest{
			StageID: info.StageID, InstanceID: ref.InstanceID, Version: ref.Version, GraphRevision: ref.GraphRevision,
		})
		if err != nil {
			outcome.RecoveryErrs = append(outcome.RecoveryErrs, fmt.Sprintf("bind %s version %d: %v", ref.InstanceID, ref.Version, err))
			continue
		}
		outcome.Recovered = append(outcome.Recovered, bound)
	}
	return nil
}

// reconcilePendingRevocation checks durable references before using the
// recorded endpoint. Rows written before transport was recorded stay visible
// for operator action because a current provider might point somewhere else.
func (r *Router) reconcilePendingRevocation(ctx context.Context, cfg *config.Config, row store.OperationalStateRow, target acpPendingRevocationTarget, manual bool, outcome *acpReconcileOutcome) {
	view := acpRevocationView(row, target)
	var err error
	switch {
	case view.TransportMissing:
		err = errors.New("original credential store identity, TLS trust anchor or transport is unavailable")
	case view.Exhausted && !manual:
		err = errors.New("automatic retry budget exhausted")
	case ctx.Err() != nil:
		err = ctx.Err()
	default:
		transport, _ := decodeACPTransport(row.Metadata)
		for _, def := range cfg.ProviderDefs {
			if !isACPProviderDef(def) || def.ACP.StoreID != transport.StoreID {
				continue
			}
			ref := acpCredentialReference(*def.ACP)
			if ref.InstanceID == target.InstanceID && ref.Version == target.Version &&
				ref.GraphRevision == transport.CredentialRevision {
				err = r.cancelPendingACPRevocationRow(ctx, row.ScopeKey)
				if err == nil {
					return
				}
				break
			}
		}
		if err == nil && acpRevocationBlockedByUnpinned(cfg, transport.RunnerID, target.InstanceID, target.Version) {
			// A surviving unpinned reference may still own this credential at
			// an unknown store: fail closed and keep the intent durable (no
			// dial, no attempt charge) until the reference is removed,
			// re-enrolled at a verified store, or the intent is explicitly
			// cancelled.
			err = errors.New("an unpinned credential reference prevents safe revocation")
		}
		if err == nil {
			_, err = r.attemptACPRevocation(ctx, cfg, transport, target.InstanceID, target.Version, &row)
			if err == nil {
				return
			}
			view = acpRevocationView(row, target)
		}
	}
	outcome.PendingRevocations = append(outcome.PendingRevocations, view)
	outcome.RevocationErrs = append(outcome.RevocationErrs, fmt.Sprintf("revoke %s version %d: %v", target.InstanceID, target.Version, err))
}

// acpRevocationBlockedByUnpinned reports whether a surviving unpinned
// reference on the recorded runner may still own the credential a pending
// revocation would erase. Without a store proof such a reference cannot be
// partitioned to another volume, so the revocation fails closed until the
// reference is removed, re-enrolled at a verified store, or the intent is
// explicitly cancelled. References pinned to another store never block: a
// different volume's same-named instance and version is a different
// credential.
func acpRevocationBlockedByUnpinned(cfg *config.Config, runnerID, instance string, version uint64) bool {
	if cfg == nil || runnerID == "" {
		return false
	}
	for _, key := range sortedProviderKeys(cfg.ProviderDefs) {
		def := cfg.ProviderDefs[key]
		if !isACPProviderDef(def) || def.ACP.StoreID != "" || def.ACP.RunnerID != runnerID ||
			def.ACP.CredentialInstance != instance || def.ACP.CredentialVersion != version {
			continue
		}
		return true
	}
	return false
}

// attemptACPRevocation charges the durable budget before dialing, so outages
// and interrupted calls count. The intent is cleared only on confirmed
// success or a not-found response from a verified credential store.
func (r *Router) attemptACPRevocation(ctx context.Context, cfg *config.Config, transport acpRunnerTransport, instance string, version uint64, row *store.OperationalStateRow) (acprunner.RevokeResponse, error) {
	var result acprunner.RevokeResponse
	if !transport.usable() {
		return result, errors.New("original credential store identity, TLS trust anchor or transport is unavailable")
	}
	ops := r.acpOperationalStore()
	if row != nil && ops != nil {
		row.FailureCount++
		if err := ops.UpsertOperationalState(ctx, *row); err != nil {
			return result, err
		}
	}

	req := acprunner.RevokeRequest{InstanceID: instance, Version: version, GraphRevision: transport.CredentialRevision, MatchGraphRevision: true}
	result, err := r.revokeACPAtVerifiedStore(ctx, cfg, transport, req)

	if row == nil || ops == nil {
		return result, err
	}
	writeCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), acpRecoveryTimeout)
	defer stop()
	if err == nil {
		return result, r.cancelPendingACPRevocationRow(writeCtx, row.ScopeKey)
	}
	row.Reason = err.Error()
	return result, errors.Join(err, ops.UpsertOperationalState(writeCtx, *row))
}

func (r *Router) revokeACPAtVerifiedStore(ctx context.Context, cfg *config.Config, transport acpRunnerTransport, req acprunner.RevokeRequest) (acprunner.RevokeResponse, error) {
	var result acprunner.RevokeResponse
	var err error
	for _, candidate := range acpRevocationTransports(cfg, transport) {
		callCtx, cancel := context.WithTimeout(ctx, acpRecoveryTimeout)
		runner, callErr := r.acpRunner(callCtx, candidate.config())
		if callErr == nil {
			result, callErr = runner.Revoke(callCtx, req)
			runner.Close()
		}
		cancel()
		if runner != nil && (callErr == nil || acpRevocationAlreadyGone(callErr)) {
			err = nil
			break
		}
		err = errors.Join(err, callErr)
		var rpcErr *acprunner.Error
		if ctx.Err() != nil || (runner != nil && errors.As(callErr, &rpcErr) && rpcErr.Code != acprunner.CodeUnavailable) {
			break
		}
	}
	return result, err
}

// acpRevocationTransports starts with the recorded endpoint, then tries any
// configured alias under the original TLS root and store identity.
func acpRevocationTransports(cfg *config.Config, original acpRunnerTransport) []acpRunnerTransport {
	out := []acpRunnerTransport{original}
	if cfg == nil {
		return out
	}
	original.ProfileID, original.CredentialRevision = "", 0
	seen := map[acpRunnerTransport]bool{original: true}
	for _, key := range sortedProviderKeys(cfg.ProviderDefs) {
		def := cfg.ProviderDefs[key]
		if !isACPProviderDef(def) {
			continue
		}
		candidate := acpTransportOf(*def.ACP)
		candidate.ProfileID, candidate.CredentialRevision = "", 0
		if candidate.RunnerID != original.RunnerID || candidate.CAFile != original.CAFile {
			continue
		}
		candidate.StoreID, candidate.TrustAnchor = original.StoreID, original.TrustAnchor
		if !seen[candidate] {
			out = append(out, candidate)
			seen[candidate] = true
		}
	}
	return out
}

func acpRunnerTrustConflict(cfg *config.Config, runnerID string) bool {
	var ca string
	var found bool
	for _, def := range cfg.ProviderDefs {
		if !isACPProviderDef(def) || def.ACP.RunnerID != runnerID {
			continue
		}
		if found && ca != def.ACP.CAFile {
			return true
		}
		ca, found = def.ACP.CAFile, true
	}
	return false
}

func acpConfiguredStore(cfg *config.Config, runnerID string) (acpRunnerTransport, error) {
	if acpRunnerTrustConflict(cfg, runnerID) {
		return acpRunnerTransport{}, errACPRunnerTrustConflict
	}
	var proof acpRunnerTransport
	for _, def := range cfg.ProviderDefs {
		if !isACPProviderDef(def) || def.ACP.RunnerID != runnerID || def.ACP.StoreID == "" {
			continue
		}
		if proof.StoreID != "" && (proof.StoreID != def.ACP.StoreID || proof.TrustAnchor != def.ACP.TrustAnchor) {
			return acpRunnerTransport{}, errors.New("ACP runner has conflicting credential store identities or TLS trust anchors")
		}
		proof = acpTransportOf(*def.ACP)
	}
	return proof, nil
}

// ReconcileACPAtStartup brings every configured ACP runner back in line with
// the committed graph after a restart: durable references are reconciled,
// interrupted binds are recovered automatically, and durable pending
// revocations are retried. Recovery is retryable: a runner that is not up
// yet (a common ordering when the bridge and its runner container start
// together) is retried with capped backoff until it succeeds, the context
// ends or the attempt budget is spent; the manual reconcile endpoints surface
// the same information.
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
	// Include runners named only in the operational state.
	pendingRunners, err := r.acpPendingLifecycleRunners(ctx)
	if err != nil {
		slog.Warn("acp startup reconcile could not list runners with pending credential work", "error", err)
	} else {
		for _, id := range pendingRunners {
			if !seen[id] {
				seen[id] = true
				runnerIDs = append(runnerIDs, id)
			}
		}
	}
	if len(runnerIDs) == 0 {
		return
	}
	sort.Strings(runnerIDs)

	const maxAttempts = 8
	backoff := r.acpStartupRetryBackoff
	if backoff <= 0 {
		backoff = time.Second
	}
	pending := append([]string(nil), runnerIDs...)
	for attempt := 1; len(pending) > 0; attempt++ {
		outcomes, err := r.reconcileACPRunners(ctx, pending)
		if err != nil {
			slog.Warn("acp startup reconcile failed", "error", err)
			return
		}
		failed := make([]string, 0, len(pending))
		for _, runnerID := range pending {
			outcome := outcomes[runnerID]
			if outcome == nil {
				continue
			}
			// Each runner enters the next retry round at most once, no matter
			// how many independent intents (binds, revocations, predecessor
			// cleanups) still wait for it: a duplicated queue entry would dial
			// and charge every intent twice per round.
			retryRunner := false
			if outcome.Error != "" {
				retryRunner = true
				slog.Warn("acp startup reconcile attempt failed; retrying",
					"runner", runnerID, "attempt", attempt, "error", outcome.Error)
			} else {
				for _, ref := range outcome.Missing {
					slog.Warn("acp startup reconcile found a committed credential missing at the runner; re-enroll it",
						"runner", runnerID, "instance", ref.InstanceID, "version", ref.Version)
				}
				for _, info := range outcome.Recovered {
					slog.Info("acp startup reconcile recovered an interrupted bind",
						"runner", runnerID, "instance", info.InstanceID, "version", info.Version)
				}
				// A failed recovery bind leaves a committed reference staged at the
				// runner: retry it within the same bounded budget as every other
				// recoverable failure.
				if len(outcome.RecoveryErrs) > 0 {
					retryRunner = true
					for _, bindErr := range outcome.RecoveryErrs {
						slog.Warn("acp startup reconcile could not recover an interrupted bind; retrying",
							"runner", runnerID, "attempt", attempt, "error", bindErr)
					}
				}
				for _, target := range outcome.PendingRevocations {
					if target.Exhausted || target.TransportMissing {
						slog.Warn("acp startup reconcile found a pending revocation that requires operator action",
							"runner", runnerID, "instance", target.InstanceID, "version", target.Version, "attempts", target.Attempts)
						continue
					}
					slog.Warn("acp startup reconcile could not finish a pending revocation; it stays durable for the next retry",
						"runner", runnerID, "instance", target.InstanceID, "version", target.Version, "attempts", target.Attempts)
					retryRunner = true
				}
				for _, warning := range outcome.Unpinned {
					slog.Warn("acp startup reconcile requires operator action for a credential reference",
						"runner", runnerID, "reference", warning)
				}
				for _, target := range outcome.PredecessorCleanups {
					if target.Exhausted || target.TransportMissing {
						slog.Warn("acp startup reconcile found a predecessor cleanup that requires operator action",
							"runner", runnerID, "instance", target.InstanceID, "version", target.Version, "attempts", target.Attempts)
						continue
					}
					slog.Warn("acp startup reconcile could not finish a predecessor cleanup; it stays durable for the next retry",
						"runner", runnerID, "instance", target.InstanceID, "version", target.Version, "attempts", target.Attempts)
					retryRunner = true
				}
			}
			if retryRunner {
				failed = append(failed, runnerID)
			}
		}
		pending = failed
		if len(pending) == 0 || attempt >= maxAttempts {
			break
		}
		select {
		case <-ctx.Done():
			for _, runnerID := range pending {
				slog.Warn("acp startup reconcile gave up for now; run POST /acp/reconcile when the runner is reachable",
					"runner", runnerID)
			}
			return
		case <-time.After(backoff):
		}
		if backoff < 8*time.Second {
			backoff *= 2
		}
	}
	for _, runnerID := range pending {
		slog.Warn("acp startup reconcile exhausted its retry budget; run POST /acp/reconcile when the runner is reachable",
			"runner", runnerID)
	}
}

// findRetainedStage matches a durable reference with a retained staged
// version for the same graph revision.
func findRetainedStage(retained []acprunner.CredentialInfo, ref acprunner.CredentialReference) *acprunner.CredentialInfo {
	for i := range retained {
		info := &retained[i]
		if info.InstanceID != ref.InstanceID || info.Version != ref.Version {
			continue
		}
		if string(info.State) != "staged" || info.StageID == "" ||
			info.GraphRevision != ref.GraphRevision || info.ProfileID != ref.ProfileID {
			continue
		}
		return info
	}
	return nil
}

// acpStoreReferencesFor returns the credential references the verified
// store's partition owns: definitions pinned to this exact store identity and
// trust anchor. Legacy unpinned definitions and definitions pinned to
// another store are excluded - they are never sent to this store as
// recovery authority.
func acpStoreReferencesFor(cfg *config.Config, proof acpRunnerTransport) []acprunner.CredentialReference {
	refs := make([]acprunner.CredentialReference, 0)
	seen := make(map[acprunner.CredentialReference]bool)
	for _, key := range sortedProviderKeys(cfg.ProviderDefs) {
		def := cfg.ProviderDefs[key]
		if !isACPProviderDef(def) || def.ACP.RunnerID != proof.RunnerID ||
			def.ACP.StoreID != proof.StoreID || def.ACP.TrustAnchor != proof.TrustAnchor ||
			def.ACP.CredentialInstance == "" || def.ACP.CredentialVersion == 0 {
			continue
		}
		ref := acpCredentialReference(*def.ACP)
		if !seen[ref] {
			refs = append(refs, ref)
			seen[ref] = true
		}
	}
	sort.SliceStable(refs, func(i, j int) bool {
		if refs[i].InstanceID != refs[j].InstanceID {
			return refs[i].InstanceID < refs[j].InstanceID
		}
		return refs[i].Version < refs[j].Version
	})
	return refs
}

// acpUnpinnedRunnerReferences names every credential reference on this
// runner that recovery does not act on, so the operator sees why: legacy
// unpinned definitions, and definitions pinned to a different store.
func acpUnpinnedRunnerReferences(cfg *config.Config, proof acpRunnerTransport) []string {
	out := make([]string, 0)
	for _, key := range sortedProviderKeys(cfg.ProviderDefs) {
		def := cfg.ProviderDefs[key]
		if !isACPProviderDef(def) || def.ACP.RunnerID != proof.RunnerID ||
			def.ACP.CredentialInstance == "" || def.ACP.CredentialVersion == 0 {
			continue
		}
		if def.ACP.StoreID == "" {
			out = append(out, fmt.Sprintf("provider %s references credential instance %s version %d without a store proof; recovery does not act on it - re-enroll at the verified store or remove the reference", key, def.ACP.CredentialInstance, def.ACP.CredentialVersion))
			continue
		}
		if def.ACP.StoreID != proof.StoreID || def.ACP.TrustAnchor != proof.TrustAnchor {
			out = append(out, fmt.Sprintf("provider %s references credential instance %s version %d at another credential store; recovery does not act on it here", key, def.ACP.CredentialInstance, def.ACP.CredentialVersion))
		}
	}
	return out
}

// acpPartitionedBindConflicts reports whether binding target at the verified
// store would retire a version another definition still claims: references
// pinned to the same store conflict, unpinned same-runner references fail
// closed (they may live at this store), and other stores never block.
func acpPartitionedBindConflicts(cfg *config.Config, runnerID, storeID string, target acprunner.CredentialReference) bool {
	for _, key := range sortedProviderKeys(cfg.ProviderDefs) {
		def := cfg.ProviderDefs[key]
		if !isACPProviderDef(def) || def.ACP.RunnerID != runnerID ||
			def.ACP.CredentialInstance != target.InstanceID || def.ACP.CredentialVersion == 0 {
			continue
		}
		if storeID != "" && def.ACP.StoreID != "" && def.ACP.StoreID != storeID {
			continue
		}
		if acpCredentialReference(*def.ACP) != target {
			return true
		}
	}
	return false
}

// acpLosingStageReferenced reports whether the durable graph still
// references a staged version at the target store: a pinned same-store
// reference blocks the cleanup, an unpinned same-runner reference fails the
// cleanup closed, and references pinned to another store never block (a
// different volume's same-named version is a different credential).
func acpLosingStageReferenced(cfg *config.Config, target config.ACPProviderConfig, instance string, version uint64) bool {
	for _, key := range sortedProviderKeys(cfg.ProviderDefs) {
		def := cfg.ProviderDefs[key]
		if !isACPProviderDef(def) || def.ACP.RunnerID != target.RunnerID ||
			def.ACP.CredentialInstance != instance || def.ACP.CredentialVersion != version {
			continue
		}
		if def.ACP.StoreID == "" || def.ACP.StoreID == target.StoreID {
			return true
		}
	}
	return false
}

func acpCredentialReference(acp config.ACPProviderConfig) acprunner.CredentialReference {
	return acprunner.CredentialReference{
		InstanceID: acp.CredentialInstance, Version: acp.CredentialVersion,
		GraphRevision: acp.CredentialRevision, ProfileID: acp.ProfileID,
	}
}

// handleACPListRevocations reports every durable pending credential
// lifecycle intent: revocations of removed references and predecessor
// cleanup drains of replaced rotations. Each view carries its kind.
func (r *Router) handleACPListRevocations(w http.ResponseWriter, req *http.Request) {
	rows, err := r.listPendingACPRevocations(req.Context())
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_revocation_error", err.Error())
		return
	}
	predecessors, err := r.listACPOperationalStates(req.Context(), acpPredecessorKind)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_revocation_error", err.Error())
		return
	}
	out := make([]acpPendingRevocationView, 0, len(rows)+len(predecessors))
	for _, row := range rows {
		target, ok := parseACPRevocationKey(row.ScopeKey)
		if !ok {
			continue
		}
		out = append(out, acpRevocationView(row, target))
	}
	for _, row := range predecessors {
		target, _, ok := parseACPPredecessorKey(row.ScopeKey)
		if !ok {
			continue
		}
		out = append(out, acpCleanupView(row, target))
	}
	respondJSON(w, http.StatusOK, map[string]any{"revocations": out})
}

type acpRevocationRequest struct {
	IntentID   string `json:"intent_id"`
	RunnerID   string `json:"runner_id"`
	InstanceID string `json:"instance_id"`
	Version    uint64 `json:"version"`
}

func (r *Router) handleACPCancelRevocation(w http.ResponseWriter, req *http.Request) {
	r.handleACPRevocationAction(w, req, false)
}

func (r *Router) handleACPRetryRevocation(w http.ResponseWriter, req *http.Request) {
	r.handleACPRevocationAction(w, req, true)
}

func (r *Router) handleACPRevocationAction(w http.ResponseWriter, req *http.Request, retry bool) {
	var body acpRevocationRequest
	if err := decodeStrictJSON(req, &body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid_json", fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	if body.IntentID == "" && (body.RunnerID == "" || body.InstanceID == "" || body.Version == 0) {
		respondError(w, http.StatusBadRequest, "invalid_request", "intent_id or runner_id, instance_id and version are required")
		return
	}
	r.acpMu.Lock()
	defer r.acpMu.Unlock()
	ctx := req.Context()
	rows, err := r.listPendingACPRevocations(ctx)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_revocation_error", err.Error())
		return
	}
	predecessors, err := r.listACPOperationalStates(ctx, acpPredecessorKind)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_revocation_error", err.Error())
		return
	}
	rows = append(rows, predecessors...)
	var selected store.OperationalStateRow
	var target acpPendingRevocationTarget
	for _, row := range rows {
		var parsed acpPendingRevocationTarget
		var ok bool
		if row.Kind == acpPredecessorKind {
			parsed, _, ok = parseACPPredecessorKey(row.ScopeKey)
		} else {
			parsed, ok = parseACPRevocationKey(row.ScopeKey)
		}
		if !ok || (body.IntentID != "" && body.IntentID != row.ScopeKey) ||
			(body.IntentID == "" && (parsed.RunnerID != body.RunnerID || parsed.InstanceID != body.InstanceID || parsed.Version != body.Version)) {
			continue
		}
		if selected.ScopeKey != "" {
			respondError(w, http.StatusConflict, "acp_revocation_ambiguous", "multiple pending revocations match; specify intent_id")
			return
		}
		selected, target = row, parsed
	}
	if selected.ScopeKey == "" {
		respondError(w, http.StatusNotFound, "acp_revocation_not_found", "no matching pending revocation")
		return
	}

	if retry {
		cfg, err := r.store.LoadAll()
		if err != nil {
			respondError(w, http.StatusInternalServerError, "acp_config_error", err.Error())
			return
		}
		outcome := &acpReconcileOutcome{}
		if selected.Kind == acpPredecessorKind {
			r.reconcileACPPredecessor(ctx, cfg, selected, target, true, outcome)
			status := http.StatusOK
			if len(outcome.PredecessorErrs) != 0 {
				status = http.StatusBadGateway
				if acpCleanupView(selected, target).TransportMissing {
					status = http.StatusConflict
				}
			}
			respondJSON(w, status, outcome)
			return
		}
		r.reconcilePendingRevocation(ctx, cfg, selected, target, true, outcome)
		status := http.StatusOK
		if len(outcome.RevocationErrs) != 0 {
			status = http.StatusBadGateway
			if acpRevocationView(selected, target).TransportMissing {
				status = http.StatusConflict
			}
		}
		respondJSON(w, status, outcome)
		return
	}
	if err := r.cancelPendingACPRevocationRow(ctx, selected.ScopeKey); err != nil {
		respondError(w, http.StatusInternalServerError, "acp_revocation_error", err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{
		"status": "cancelled", "runner": target.RunnerID, "instance": target.InstanceID, "version": target.Version,
	})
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
	// savedProfileID is the profile the provider definition held when the
	// plan was built; the commit compares against it (not the requested
	// profile, which a re-enrollment may legitimately change).
	savedProfileID string
	secret         string
}

func (r *Router) enrollOrRotateACP(w http.ResponseWriter, req *http.Request, key string, body acpEnrollRequest, rotate bool) {
	// Pin the revision BEFORE the plan loads the provider: the pin must never
	// be newer than the definition the plan verifies against, and it is the
	// CAS precondition for the later commit. The committed snapshot is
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
	plan, cfgSnapshot, err := r.planEnrollOrRotate(key, body, rotate)
	if err != nil {
		respondACPPlanError(w, err)
		return
	}

	target := plan.acpConfig()
	proof, err := acpConfiguredStore(cfgSnapshot, target.RunnerID)
	if err != nil {
		respondError(w, http.StatusConflict, "acp_runner_trust_conflict", err.Error())
		return
	}
	target.StoreID, target.TrustAnchor = proof.StoreID, proof.TrustAnchor
	runner, err := r.acpRunner(req.Context(), target)
	if err != nil {
		respondACPError(w, err)
		return
	}
	defer runner.Close()
	target.StoreID, target.TrustAnchor, err = acpRunnerProof(runner)
	if err != nil {
		respondACPError(w, err)
		return
	}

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

	// Reconcile may collect an unreferenced protected stage. Keep it
	// outside the stage/probe/commit/bind critical section.
	r.acpMu.Lock()
	defer r.acpMu.Unlock()
	revision, err := r.store.CurrentRevision()
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_revision_error", err.Error())
		return
	}
	if revision != currentRevision {
		respondError(w, http.StatusConflict, "revision_conflict", "the config graph changed before credential staging")
		return
	}
	if acpReferenceShared(cfgSnapshot, key, plan.runnerID, target.StoreID, plan.instanceID, 0) {
		respondError(w, http.StatusConflict, "acp_credential_shared", errACPCredentialShared.Error())
		return
	}

	transport := acpTransportOf(target)
	transport.CredentialRevision = nextRevision
	var stageID [16]byte
	if _, err := rand.Read(stageID[:]); err != nil {
		respondError(w, http.StatusInternalServerError, "acp_stage_intent_error", err.Error())
		return
	}
	intent := acpStageIntent{Transport: transport, Instance: plan.instanceID, StageID: hex.EncodeToString(stageID[:])}
	stageRow, err := r.saveACPStageIntent(req.Context(), intent)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_stage_intent_error", err.Error())
		return
	}
	staged, err := runner.Stage(req.Context(), acprunner.StageRequest{
		InstanceID:    plan.instanceID,
		ProfileID:     plan.profileID,
		AuthMethod:    authMethod,
		Secret:        plan.secret,
		GraphRevision: nextRevision,
		StageID:       intent.StageID,
	})
	if err != nil {
		respondACPError(w, err)
		return
	}

	if staged.StageID != intent.StageID || staged.InstanceID != plan.instanceID || staged.ProfileID != plan.profileID ||
		staged.GraphRevision != nextRevision || staged.Version == 0 {
		respondError(w, http.StatusBadGateway, "acp_invalid_stage", "the runner did not return the requested credential stage")
		return
	}

	intent.Version = staged.Version
	stageRow, err = r.saveACPStageIntent(req.Context(), intent)
	if err != nil {
		r.revokeLosingStage(req.Context(), runner, target, staged)
		respondError(w, http.StatusInternalServerError, "acp_stage_intent_error", err.Error())
		return
	}
	cleanLosingStage := func() {
		if r.revokeLosingStage(req.Context(), runner, target, staged) {
			r.finishACPStageIntent(req.Context(), stageRow)
		}
	}

	// Secure staged probe: verify the staged credential against the real
	// runner before the graph commits it. A vendor-rejected key must never
	// retire the working generation, so the probe gates the commit.
	probe, probeErr := r.probeStagedCredential(req.Context(), runner, plan, staged)
	if probeErr != nil {
		cleanLosingStage()
		respondError(w, http.StatusBadRequest, "credential_rejected",
			fmt.Sprintf("the staged credential failed verification: %v", probeErr))
		return
	}
	if !acpProbeSucceeded(probe) {
		cleanLosingStage()
		respondJSON(w, http.StatusBadRequest, map[string]any{
			"error": map[string]string{
				"code":    "credential_rejected",
				"message": "the staged credential failed verification against the runner; the previous credential is retained",
			},
			"probe": probe,
		})
		return
	}

	if !probe.StageProtected {
		cleanLosingStage()
		respondError(w, http.StatusBadGateway, "acp_stage_not_protected", "the runner did not protect the verified credential stage")
		return
	}

	target.CredentialInstance = staged.InstanceID
	target.CredentialVersion = staged.Version
	target.CredentialRevision = nextRevision
	commitCtx := context.WithValue(req.Context(), acpBindCommitKey{}, acpBindCommit{provider: key, target: target})
	_, commitErr := r.configGraphService().CommitACP(commitCtx, currentRevision, nextRevision, func(fresh *config.Config) error {
		return plan.apply(fresh, target)
	})
	if commitErr == nil {
		// Use a fresh activation deadline after publishing the graph and
		// before trying any pending revocations at the old runner.
		bindCtx, stopBind := context.WithTimeout(context.WithoutCancel(req.Context()), acpRecoveryTimeout)
		bound, bindErr := runner.Bind(bindCtx, acprunner.BindRequest{
			StageID:       staged.StageID,
			InstanceID:    staged.InstanceID,
			Version:       staged.Version,
			GraphRevision: nextRevision,
		})
		stopBind()
		// Once the graph commits, the reference owns recovery of this stage.
		r.finishACPStageIntent(req.Context(), stageRow)
		r.retryPendingACPRevocationsNow(req.Context(), strconv.FormatUint(nextRevision, 10))
		// A confirmed bind retires the predecessor itself; an unconfirmed
		// one leaves the drain to the durable intent. Either way the rows
		// recorded by this commit (and older ones for this instance) get
		// their chance to finish while the runner is reachable.
		r.finishACPPredecessorIntents(req.Context(), target.RunnerID)
		if bindErr != nil {
			// The graph is committed and published; only the runner-side
			// activation is pending. Startup and manual reconcile recover
			// the bind automatically.
			respondJSON(w, http.StatusBadGateway, map[string]any{
				"status":      "unbound",
				"provider":    key,
				"revision":    strconv.FormatUint(nextRevision, 10),
				"staged":      staged,
				"probe":       probe,
				"disappeared": disappearedOffers(*cfgSnapshot, key, probe),
				"note":        "the credential reference is committed; reconcile re-binds it automatically",
				"error":       bindErr.Error(),
			})
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{
			"status":      "bound",
			"provider":    key,
			"revision":    strconv.FormatUint(nextRevision, 10),
			"credential":  bound,
			"probe":       probe,
			"disappeared": disappearedOffers(*cfgSnapshot, key, probe),
		})
		return
	}

	// The stage lost the graph race: remove it only after confirming the
	// durable graph does not reference it.
	cleanLosingStage()
	switch {
	case errors.Is(commitErr, errACPCredentialShared):
		respondError(w, http.StatusConflict, "acp_credential_shared", commitErr.Error())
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
// builds the mutation plan. It performs no writes. The loaded snapshot is
// returned alongside the plan so the caller can surface discovery changes
// (offers that disappeared upstream) without a second read.
func (r *Router) planEnrollOrRotate(key string, body acpEnrollRequest, rotate bool) (*acpEnrollPlan, *config.Config, error) {
	cfg, err := r.store.LoadAll()
	if err != nil {
		return nil, nil, fmt.Errorf("load config for acp provider %q: %w", key, err)
	}
	plan := &acpEnrollPlan{
		key:        key,
		authMethod: strings.TrimSpace(body.AuthMethod),
		secret:     body.Secret,
	}
	if def, exists := cfg.ProviderDefs[key]; exists {
		if def.Protocol != config.ProtocolACP || def.ACP == nil {
			return nil, nil, errACPProviderNotACP
		}
		if rotate && (def.ACP.CredentialInstance == "" || def.ACP.CredentialVersion == 0) {
			return nil, nil, &acpPlanError{status: http.StatusConflict, code: "acp_not_bound",
				msg: "provider has no bound credential to rotate"}
		}
		// An existing provider keeps its saved runner identity and TLS
		// material: rotation (and re-enrollment) must reuse them, because the
		// durable graph reference and the runner-side credential live at those
		// coordinates. Supplying different runner settings is rejected rather
		// than silently ignored.
		plan.runnerID = def.ACP.RunnerID
		plan.address = def.ACP.Address
		plan.serverName = def.ACP.ServerName
		plan.caFile = def.ACP.CAFile
		plan.certFile = def.ACP.CertFile
		plan.keyFile = def.ACP.KeyFile
		plan.bridgeID = def.ACP.BridgeID
		plan.savedProfileID = def.ACP.ProfileID
		if err := plan.rejectConflictingRunnerSettings(body); err != nil {
			return nil, nil, err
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
			return nil, nil, errACPProviderMissing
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
		return nil, nil, &acpPlanError{status: http.StatusBadRequest, code: "missing_profile", msg: "profile_id is required"}
	}
	if plan.instanceID == "" {
		plan.instanceID = key
	}
	if plan.create {
		if plan.runnerID == "" || plan.address == "" {
			return nil, nil, &acpPlanError{status: http.StatusBadRequest, code: "missing_runner", msg: "runner_id and address are required"}
		}
		for _, def := range cfg.ProviderDefs {
			if isACPProviderDef(def) && def.ACP.RunnerID == plan.runnerID && def.ACP.CAFile != plan.caFile {
				return nil, nil, &acpPlanError{status: http.StatusConflict, code: "acp_runner_ca_conflict",
					msg: "transports for this runner identity must use the same CA configuration"}
			}
		}
	}
	if acpRunnerTrustConflict(cfg, plan.runnerID) {
		return nil, nil, &acpPlanError{status: http.StatusConflict, code: "acp_runner_ca_conflict", msg: errACPRunnerTrustConflict.Error()}
	}
	if acpReferenceShared(cfg, key, plan.runnerID, "", plan.instanceID, 0) {
		return nil, nil, &acpPlanError{status: http.StatusConflict, code: "acp_credential_shared", msg: errACPCredentialShared.Error()}
	}
	return plan, cfg, nil
}

// rejectConflictingRunnerSettings refuses a request that supplies runner
// identity or TLS coordinates different from the ones the provider already
// saved. Rotation dials the saved runner; changing those coordinates is a
// provider re-creation, not a credential rotation.
func (p *acpEnrollPlan) rejectConflictingRunnerSettings(body acpEnrollRequest) error {
	for _, field := range []struct {
		name  string
		given string
		saved string
	}{
		{"runner_id", strings.TrimSpace(body.RunnerID), p.runnerID},
		{"address", strings.TrimSpace(body.Address), p.address},
		{"server_name", strings.TrimSpace(body.ServerName), p.serverName},
		{"ca_file", strings.TrimSpace(body.CAFile), p.caFile},
		{"cert_file", strings.TrimSpace(body.CertFile), p.certFile},
		{"key_file", strings.TrimSpace(body.KeyFile), p.keyFile},
		{"bridge_id", strings.TrimSpace(body.BridgeID), p.bridgeID},
	} {
		if field.given != "" && field.given != field.saved {
			return &acpPlanError{status: http.StatusConflict, code: "acp_runner_immutable",
				msg: fmt.Sprintf("%s does not match the provider's saved runner settings; rotation reuses them (recreate the provider to change runner coordinates)", field.name)}
		}
	}
	return nil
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
func (p *acpEnrollPlan) apply(fresh *config.Config, target config.ACPProviderConfig) error {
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
		}
	} else {
		if !ok {
			return fmt.Errorf("%w: provider %q was deleted concurrently", errACPProviderChanged, p.key)
		}
		if def.Protocol != config.ProtocolACP || def.ACP == nil {
			return fmt.Errorf("%w: provider %q is no longer an ACP provider", errACPProviderChanged, p.key)
		}
		// An existing provider must still be at the exact runner transport the
		// request planned against: a concurrent edit that moved the provider
		// to different coordinates would bind the staged credential at a
		// runner the graph no longer points at. The profile is compared
		// against the saved value the plan started from - a re-enrollment may
		// legitimately request a different profile.
		if def.ACP.RunnerID != p.runnerID || def.ACP.Address != p.address ||
			def.ACP.ServerName != p.serverName || def.ACP.CAFile != p.caFile ||
			def.ACP.CertFile != p.certFile || def.ACP.KeyFile != p.keyFile ||
			def.ACP.BridgeID != p.bridgeID || def.ACP.ProfileID != p.savedProfileID {
			return fmt.Errorf("%w: provider %q changed its runner transport or profile before the credential could be committed", errACPProviderChanged, p.key)
		}
	}
	if acpReferenceShared(fresh, p.key, target.RunnerID, target.StoreID, target.CredentialInstance, 0) {
		return errACPCredentialShared
	}
	def.ACP = &target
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
func (r *Router) revokeLosingStage(ctx context.Context, runner ACPRunner, acp config.ACPProviderConfig, staged acprunner.CredentialInfo) bool {
	instanceID, version := staged.InstanceID, staged.Version
	cfg, err := r.store.LoadAll()
	if err != nil {
		slog.Warn("acp losing-stage check failed: config unavailable", "instance", instanceID, "version", version, "error", err)
		return false
	}
	// Partition by the verified store proof: a same-store (or unpinned
	// same-runner, unverifiable) reference blocks the cleanup; another
	// store's reference never does.
	if acpLosingStageReferenced(cfg, acp, instanceID, version) {
		slog.Warn("acp losing stage left in place: the graph still references it",
			"instance", instanceID, "version", version)
		return false
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), acpRecoveryTimeout)
	defer cancel()
	_, err = runner.Revoke(ctx, acprunner.RevokeRequest{
		InstanceID: instanceID, Version: version, StageID: staged.StageID,
		GraphRevision: staged.GraphRevision, MatchGraphRevision: true,
	})
	if err != nil && !acpRevocationAlreadyGone(err) {
		slog.Warn("acp losing-stage revoke failed; runner reconciliation will collect it",
			"instance", instanceID, "version", version, "error", err)
		return false
	}
	return true
}

type acpBindRequest struct {
	StageID       string `json:"stage_id"`
	GraphRevision uint64 `json:"graph_revision"`
}

func (r *Router) handleACPProviderBind(w http.ResponseWriter, req *http.Request) {
	key := req.PathValue("key")
	var body acpBindRequest
	if err := decodeStrictJSON(req, &body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid_json", fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	r.acpMu.Lock()
	defer r.acpMu.Unlock()
	cfg, acp, err := r.loadACPConfig(key)
	if err != nil {
		respondACPProviderError(w, err)
		return
	}
	if body.StageID == "" || acp.CredentialInstance == "" || acp.CredentialVersion == 0 {
		respondError(w, http.StatusBadRequest, "acp_not_staged", "stage_id and a committed credential reference are required")
		return
	}
	if body.GraphRevision != 0 && body.GraphRevision != acp.CredentialRevision {
		respondError(w, http.StatusConflict, "revision_conflict", "graph_revision does not match the committed credential reference")
		return
	}
	if acpRunnerTrustConflict(cfg, acp.RunnerID) {
		respondError(w, http.StatusConflict, "acp_runner_ca_conflict", errACPRunnerTrustConflict.Error())
		return
	}
	ref := acpCredentialReference(acp)
	if acpPartitionedBindConflicts(cfg, acp.RunnerID, acp.StoreID, ref) {
		respondError(w, http.StatusConflict, "acp_credential_shared", errACPCredentialShared.Error())
		return
	}
	runner, err := r.acpRunner(req.Context(), acp)
	if err != nil {
		respondACPError(w, err)
		return
	}
	defer runner.Close()
	info, err := runner.Bind(req.Context(), acprunner.BindRequest{
		StageID:       body.StageID,
		InstanceID:    acp.CredentialInstance,
		Version:       acp.CredentialVersion,
		GraphRevision: ref.GraphRevision,
	})
	if err != nil {
		respondACPError(w, err)
		return
	}
	// The confirmed bind retired the instance's previous bound version, so
	// this is the moment the rotation's durable predecessor intents are
	// collectable; failures stay durable for reconcile.
	r.finishACPPredecessorIntents(req.Context(), acp.RunnerID)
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
	r.acpMu.Lock()
	defer r.acpMu.Unlock()

	currentRevision, err := r.store.CurrentRevision()
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_revision_error", err.Error())
		return
	}
	if body.BaseRevision != "" && body.BaseRevision != currentRevision {
		respondError(w, http.StatusConflict, "revision_conflict", "base_revision does not match the current revision")
		return
	}
	cfg, acp, err := r.loadACPConfig(key)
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
	if acpReferenceShared(cfg, key, acp.RunnerID, acp.StoreID, acp.CredentialInstance, version) {
		respondError(w, http.StatusConflict, "acp_credential_shared", "another provider references this credential generation")
		return
	}
	ctx := req.Context()
	transport := acpTransportOf(acp)
	if version > acp.CredentialVersion {
		respondError(w, http.StatusConflict, "acp_not_historical", "only older versions may be revoked without changing the graph")
		return
	}
	if !transport.usable() {
		respondError(w, http.StatusConflict, "acp_unpinned_store", "the credential reference has no recorded store identity or TLS trust anchor")
		return
	}
	if version != acp.CredentialVersion {
		revoked, err := r.revokeHistoricalACPVersion(ctx, acp, version)
		if err != nil {
			respondACPError(w, err)
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{"status": "revoked", "provider": key, "revoked": revoked})
		return
	}

	// A known incompatible runner must be upgraded before changing the
	// graph. An unavailable, previously pinned store can recover from the
	// durable intent when it comes back.
	checkCtx, stopCheck := context.WithTimeout(ctx, acpRecoveryTimeout)
	runner, checkErr := r.acpRunner(checkCtx, acp)
	stopCheck()
	if checkErr == nil {
		runner.Close()
	} else {
		var rpcErr *acprunner.Error
		if errors.Is(checkErr, errACPScopedRevocation) ||
			(errors.As(checkErr, &rpcErr) && rpcErr.Code == acprunner.CodeUnsupportedProtocolVersion) {
			respondACPError(w, checkErr)
			return
		}
	}

	nextRevision, err := nextACPRevision(currentRevision)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_revision_error", err.Error())
		return
	}
	_, err = r.configGraphService().CommitACP(ctx, currentRevision, nextRevision, func(fresh *config.Config) error {
		def := fresh.ProviderDefs[key]
		if !isACPProviderDef(def) || !acpProviderConfigEqual(*def.ACP, acp) || acpReferenceShared(fresh, key, acp.RunnerID, acp.StoreID, acp.CredentialInstance, version) {
			return errACPReferenceChanged
		}
		next := acp
		next.CredentialInstance, next.CredentialVersion, next.CredentialRevision = "", 0, 0
		next.StoreID, next.TrustAnchor = "", ""
		def.ACP = &next
		fresh.ProviderDefs[key] = def
		return nil
	})
	if err != nil {
		if isRevisionConflict(err) || errors.Is(err, errACPReferenceChanged) {
			respondError(w, http.StatusConflict, "revision_conflict", err.Error())
		} else {
			respondError(w, http.StatusInternalServerError, "acp_commit_error", err.Error())
		}
		return
	}

	// The graph hook has recorded the intent before we dial the runner.
	revision := strconv.FormatUint(nextRevision, 10)
	row := acpRevocationRow(transport, acp.CredentialInstance, version, revision)
	revokeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	revoked, err := r.attemptACPRevocation(revokeCtx, cfg, transport, acp.CredentialInstance, version, &row)
	if err != nil {
		respondJSON(w, http.StatusBadGateway, map[string]any{
			"status": "revoked_pending_runner", "provider": key, "revision": revision, "error": err.Error(),
		})
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{
		"status": "revoked", "provider": key, "revision": revision, "revoked": revoked,
	})
}

func (r *Router) revokeHistoricalACPVersion(ctx context.Context, acp config.ACPProviderConfig, version uint64) (acprunner.RevokeResponse, error) {
	runner, err := r.acpRunner(ctx, acp)
	if err != nil {
		return acprunner.RevokeResponse{}, err
	}
	defer runner.Close()
	statuses, err := runner.Status(ctx, acp.CredentialInstance)
	if err != nil && !acpRevocationAlreadyGone(err) {
		return acprunner.RevokeResponse{}, err
	}
	for _, status := range statuses {
		if status.InstanceID != acp.CredentialInstance {
			continue
		}
		for _, info := range status.Versions {
			if info.Version == version && info.InstanceID == acp.CredentialInstance {
				result, err := runner.Revoke(ctx, acprunner.RevokeRequest{
					InstanceID: acp.CredentialInstance, Version: version,
					GraphRevision: info.GraphRevision, MatchGraphRevision: true,
				})
				if !acpRevocationAlreadyGone(err) {
					return result, err
				}
			}
		}
	}
	return acprunner.RevokeResponse{AlreadyRevoked: true}, nil
}

func acpReferenceShared(cfg *config.Config, provider, runnerID, storeID, instance string, version uint64) bool {
	for key, def := range cfg.ProviderDefs {
		if key != provider && isACPProviderDef(def) &&
			(def.ACP.RunnerID == runnerID || (storeID != "" && def.ACP.StoreID == storeID)) && def.ACP.CredentialInstance == instance &&
			(version == 0 || def.ACP.CredentialVersion == version) {
			return true
		}
	}
	return false
}

// acpOfferRequest enables one discovered offer on an ACP provider. The
// option is verified against the live runner before it is materialized as a
// public model and a provider offer in the same graph commit.
type acpOfferRequest struct {
	ModelOption   string `json:"model_option"`
	Slug          string `json:"slug"`
	DisplayName   string `json:"display_name"`
	Description   string `json:"description"`
	Priority      int    `json:"priority"`
	ContextWindow int    `json:"context_window"`
	// InputPrice and OutputPrice are pointers so an explicit zero is
	// distinguishable from "not supplied": a free model can record price 0
	// without wiping or keeping a stale saved price.
	InputPrice  *float64 `json:"input_price"`
	OutputPrice *float64 `json:"output_price"`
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
	// Pin the revision BEFORE loading the provider: the pin must never be
	// newer than the definition the probe verifies against. Loading first
	// could pair a pinned fresh revision with a stale provider snapshot,
	// and the commit below would then accept an edit that landed between
	// the load and the pin.
	pinnedRevision, err := r.store.CurrentRevision()
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_revision_error", err.Error())
		return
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

	// Pin the full connection, profile and credential identity BEFORE the
	// probe: the commit below refuses to materialize the offer unless the
	// fresh graph still holds exactly this revision, this credential AND
	// the same runner transport and profile the probe verified against, so
	// a rotation or any other graph edit during the probe cannot smuggle an
	// offer in under coordinates it was never verified at.
	pinnedCredential := acpCredentialIdentityOf(acp)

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
	// The applied option must match exactly. An unconfirmed (empty) applied
	// option means the profile could not verify the selection, and a
	// different value means the agent served its default instead.
	if probe.AppliedModelOption != modelOption {
		respondJSON(w, http.StatusBadRequest, map[string]any{
			"error": map[string]string{
				"code":    "model_selection_not_verified",
				"message": fmt.Sprintf("the runner applied %q instead of the requested option %q; the offer was not enabled", probe.AppliedModelOption, modelOption),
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

	nextRevision, err := nextACPRevision(pinnedRevision)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_revision_error", err.Error())
		return
	}

	r.acpMu.Lock()
	_, commitErr := r.configGraphService().CommitACP(req.Context(), pinnedRevision, nextRevision, func(fresh *config.Config) error {
		def, ok := fresh.ProviderDefs[key]
		if !ok || def.Protocol != config.ProtocolACP || def.ACP == nil {
			return fmt.Errorf("%w: provider %q is no longer an ACP provider", errACPProviderChanged, key)
		}
		if err := pinnedCredential.matches(def.ACP); err != nil {
			return err
		}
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
				"the config graph changed before the offer could be enabled; retry against the fresh revision")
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

// acpCredentialIdentity pins the exact connection, profile and credential
// reference an operation verified against, so a commit can refuse when the
// graph moved the provider on in the meantime (for example a rotation,
// profile change or runner move during a probe).
type acpCredentialIdentity struct {
	instanceID string
	version    uint64
	revision   uint64
	runnerID   string
	address    string
	serverName string
	caFile     string
	certFile   string
	keyFile    string
	bridgeID   string
	profileID  string
	storeID    string
	anchor     string
}

func acpCredentialIdentityOf(acp config.ACPProviderConfig) acpCredentialIdentity {
	return acpCredentialIdentity{
		instanceID: acp.CredentialInstance,
		version:    acp.CredentialVersion,
		revision:   acp.CredentialRevision,
		runnerID:   acp.RunnerID,
		address:    acp.Address,
		serverName: acp.ServerName,
		caFile:     acp.CAFile,
		certFile:   acp.CertFile,
		keyFile:    acp.KeyFile,
		bridgeID:   acp.BridgeID,
		profileID:  acp.ProfileID,
		storeID:    acp.StoreID,
		anchor:     acp.TrustAnchor,
	}
}

// matches reports whether the given provider definition still holds exactly
// the pinned identity: the same credential on the same runner, dialed at the
// same transport coordinates, under the same profile.
func (p acpCredentialIdentity) matches(acp *config.ACPProviderConfig) error {
	if acp == nil {
		return fmt.Errorf("%w: the provider no longer references the verified credential", errACPReferenceChanged)
	}
	if acp.RunnerID != p.runnerID {
		return fmt.Errorf("%w: the provider moved to runner %q before the commit", errACPReferenceChanged, acp.RunnerID)
	}
	if acp.CredentialInstance != p.instanceID || acp.CredentialVersion != p.version || acp.CredentialRevision != p.revision {
		return fmt.Errorf("%w: the credential reference moved on before the commit (instance %q version %d revision %d)",
			errACPReferenceChanged, acp.CredentialInstance, acp.CredentialVersion, acp.CredentialRevision)
	}
	if acp.StoreID != p.storeID || acp.TrustAnchor != p.anchor ||
		acp.Address != p.address || acp.ServerName != p.serverName || acp.CAFile != p.caFile ||
		acp.CertFile != p.certFile || acp.KeyFile != p.keyFile || acp.BridgeID != p.bridgeID {
		return fmt.Errorf("%w: the runner transport changed before the commit (address %q)",
			errACPProviderChanged, acp.Address)
	}
	if acp.ProfileID != p.profileID {
		return fmt.Errorf("%w: the profile changed from %q to %q before the commit",
			errACPProviderChanged, p.profileID, acp.ProfileID)
	}
	return nil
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
		InputPrice:  priceOfPointer(body.InputPrice),
		OutputPrice: priceOfPointer(body.OutputPrice),
	}
	if offerIdx >= 0 {
		offer := def.Offers[offerIdx]
		// An existing offer keeps its saved values; only newly supplied
		// fields update it, and a partial pricing update merges field by
		// field so an input-only edit cannot wipe a saved output price (and
		// vice versa). An explicit zero is a real price: it updates the
		// saved value instead of being treated as "not supplied".
		if body.Priority != 0 {
			offer.Priority = body.Priority
		}
		if body.InputPrice != nil {
			offer.Pricing.InputPrice = *body.InputPrice
		}
		if body.OutputPrice != nil {
			offer.Pricing.OutputPrice = *body.OutputPrice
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

// priceOfPointer dereferences an optional explicit price. A nil pointer
// means "not supplied" (zero on a new offer); a non-nil pointer - including
// an explicit zero - is the administrator's real price.
func priceOfPointer(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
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
