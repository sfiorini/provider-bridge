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
	Attempts   int
}

func acpRevocationKey(runnerID, instanceID string, version uint64) string {
	return fmt.Sprintf("%s:%s:%s:%d", acpPendingRevocationKind, runnerID, instanceID, version)
}

func refKeyString(instanceID string, version uint64) string {
	return fmt.Sprintf("%s:%d", instanceID, version)
}

func parseACPRevocationKey(scopeKey string) (acpPendingRevocationTarget, bool) {
	parts := strings.Split(scopeKey, ":")
	if len(parts) != 4 || parts[0] != acpPendingRevocationKind {
		return acpPendingRevocationTarget{}, false
	}
	version, err := strconv.ParseUint(parts[3], 10, 64)
	if err != nil {
		return acpPendingRevocationTarget{}, false
	}
	return acpPendingRevocationTarget{RunnerID: parts[1], InstanceID: parts[2], Version: version}, true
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

// recordPendingACPRevocation persists one runner revocation for retry. It is
// called after the graph reference is durably cleared, so the row records
// exactly what the runner still holds and must eventually forget.
func (r *Router) recordPendingACPRevocation(ctx context.Context, runnerID, instanceID string, version, graphRevision uint64, reason string) {
	ops := r.acpOperationalStore()
	if ops == nil {
		slog.Warn("acp revocation pending but the store cannot persist it; reconcile retries while this process lives",
			"runner", runnerID, "instance", instanceID, "version", version)
		return
	}
	if err := ops.UpsertOperationalState(ctx, store.OperationalStateRow{
		ScopeKey:   acpRevocationKey(runnerID, instanceID, version),
		Kind:       acpPendingRevocationKind,
		Reason:     reason,
		Generation: strconv.FormatUint(graphRevision, 10),
	}); err != nil {
		slog.Error("acp pending revocation could not be persisted; the runner secret stays live until a manual revoke",
			"runner", runnerID, "instance", instanceID, "version", version, "error", err)
	}
}

// bumpPendingACPRevocation records one more failed retry attempt.
func (r *Router) bumpPendingACPRevocation(ctx context.Context, scopeKey string, attempts int, cause error) error {
	ops := r.acpOperationalStore()
	if ops == nil {
		return nil
	}
	rows, err := ops.LoadOperationalStates(ctx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.ScopeKey != scopeKey {
			continue
		}
		row.FailureCount = attempts
		if cause != nil {
			row.Reason = cause.Error()
		}
		return ops.UpsertOperationalState(ctx, row)
	}
	return nil
}

// listPendingACPRevocations returns every durable pending revocation.
func (r *Router) listPendingACPRevocations(ctx context.Context) ([]store.OperationalStateRow, error) {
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
		if row.Kind != acpPendingRevocationKind {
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
	// Runners whose providers were all deleted still own durable pending
	// revocations: reconcile them too so those rows are retried.
	pendingRunners, err := r.acpPendingRevocationRunners(req.Context())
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
	// PendingRevocations lists durable revocations still waiting for this
	// runner; RevocationErrs reports why a retry did not complete.
	PendingRevocations []acpPendingRevocationView `json:"pendingRevocations,omitempty"`
	RevocationErrs     []string                   `json:"revocationErrors,omitempty"`
	Error              string                     `json:"error,omitempty"`
}

// acpPendingRevocationView is one durable revocation awaiting retry or
// cancellation. The secret itself is never carried here.
type acpPendingRevocationView struct {
	RunnerID      string `json:"runner_id"`
	InstanceID    string `json:"instance_id"`
	Version       uint64 `json:"version"`
	GraphRevision string `json:"graph_revision,omitempty"`
	Attempts      int    `json:"attempts"`
	Reason        string `json:"reason,omitempty"`
	// Exhausted marks a row whose automatic retry budget is spent: it stays
	// durable and listed until an administrator fixes the runner, cancels
	// it, or a fresh graph edit re-records the intent.
	Exhausted bool `json:"exhausted,omitempty"`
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
			// The runner has no provider left (its last provider was
			// deleted): recover the transport recorded with the durable
			// pending revocations instead, so those rows stay retryable.
			pending, pendingErr := r.listPendingACPRevocations(ctx)
			if pendingErr != nil {
				outcome.Error = pendingErr.Error()
				continue
			}
			rows := make([]store.OperationalStateRow, 0)
			for _, row := range pending {
				if target, valid := parseACPRevocationKey(row.ScopeKey); valid && target.RunnerID == runnerID {
					rows = append(rows, row)
				}
			}
			transport, transportErr := acpPendingRowTransport(rows)
			if transportErr != nil {
				outcome.Error = fmt.Sprintf("no provider is configured for runner %q and no pending revocation carries its transport", runnerID)
				continue
			}
			acp = transport.config()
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
		r.reconcilePendingRevocations(ctx, cfg, runnerID, runner, outcome)
		runner.Close()
	}
	return outcomes, nil
}

// reconcilePendingRevocations retries the durable revocations recorded for
// one runner (a runner-side revoke that failed after the graph reference was
// cleared, or a graph edit/import that removed an ACP reference). A row whose
// credential is referenced again by the fresh graph is obsolete and is
// cancelled; a successful retry deletes the row; a failed retry keeps it for
// the next reconcile, so an interrupted revocation can never be lost.
func (r *Router) reconcilePendingRevocations(ctx context.Context, cfg *config.Config, runnerID string, runner ACPRunner, outcome *acpReconcileOutcome) {
	pending, err := r.listPendingACPRevocations(ctx)
	if err != nil {
		outcome.RevocationErrs = append(outcome.RevocationErrs, fmt.Sprintf("list pending revocations: %v", err))
		return
	}
	referenced := make(map[string]bool)
	for _, ref := range acpReferencesForRunner(cfg, runnerID) {
		referenced[refKeyString(ref.InstanceID, ref.Version)] = true
	}
	for _, row := range pending {
		target, ok := parseACPRevocationKey(row.ScopeKey)
		if !ok || target.RunnerID != runnerID {
			continue
		}
		if referenced[refKeyString(target.InstanceID, target.Version)] {
			// The durable graph references this credential again (it was
			// re-enrolled after the reference was cleared): the pending
			// revocation is obsolete and must never revoke a live reference.
			r.cancelPendingACPRevocationRow(ctx, row.ScopeKey)
			slog.Info("acp pending revocation cancelled: the graph references the credential again",
				"runner", runnerID, "instance", target.InstanceID, "version", target.Version)
			continue
		}
		if row.FailureCount >= acpRevocationAutoAttemptLimit {
			// The automatic retry budget is spent: keep the row durable and
			// listed, but stop dialing for it until an administrator fixes
			// the runner, cancels the row, or a fresh graph edit re-records
			// the intent (which resets the counter).
			outcome.RevocationErrs = append(outcome.RevocationErrs,
				fmt.Sprintf("revoke %s version %d: automatic retry budget exhausted after %d attempts; fix the runner or cancel the pending revocation",
					target.InstanceID, target.Version, row.FailureCount))
			outcome.PendingRevocations = append(outcome.PendingRevocations, acpPendingRevocationView{
				RunnerID:      target.RunnerID,
				InstanceID:    target.InstanceID,
				Version:       target.Version,
				GraphRevision: row.Generation,
				Attempts:      row.FailureCount,
				Reason:        row.Reason,
				Exhausted:     true,
			})
			continue
		}
		if _, err := runner.Revoke(ctx, acprunner.RevokeRequest{
			InstanceID: target.InstanceID,
			Version:    target.Version,
		}); err != nil {
			if acpRevocationAlreadyGone(err) {
				// The generation is already gone at the runner (revoked
				// earlier, dropped by a reconcile, or unknown to a rebuilt
				// runner): the intent is satisfied, not failed.
				if err := r.cancelPendingACPRevocationRow(ctx, row.ScopeKey); err != nil {
					slog.Warn("acp pending revocation was already complete but could not be cleared",
						"runner", runnerID, "instance", target.InstanceID, "version", target.Version, "error", err)
				}
				slog.Info("acp pending revocation completed: the generation is already gone at the runner",
					"runner", runnerID, "instance", target.InstanceID, "version", target.Version)
				continue
			}
			attempts := row.FailureCount + 1
			if err := r.bumpPendingACPRevocation(ctx, row.ScopeKey, attempts, err); err != nil {
				slog.Warn("acp pending revocation retry could not be recorded", "runner", runnerID, "instance", target.InstanceID, "version", target.Version, "error", err)
			}
			outcome.RevocationErrs = append(outcome.RevocationErrs,
				fmt.Sprintf("revoke %s version %d: %v", target.InstanceID, target.Version, err))
			outcome.PendingRevocations = append(outcome.PendingRevocations, acpPendingRevocationView{
				RunnerID:      target.RunnerID,
				InstanceID:    target.InstanceID,
				Version:       target.Version,
				GraphRevision: row.Generation,
				Attempts:      attempts,
				Reason:        row.Reason,
			})
			continue
		}
		if err := r.cancelPendingACPRevocationRow(ctx, row.ScopeKey); err != nil {
			slog.Warn("acp pending revocation completed but could not be cleared", "runner", runnerID, "instance", target.InstanceID, "version", target.Version, "error", err)
		}
		slog.Info("acp pending revocation completed",
			"runner", runnerID, "instance", target.InstanceID, "version", target.Version)
	}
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
	// Runners whose providers were all deleted still own durable pending
	// revocations: include them so those rows are retried too.
	pendingRunners, err := r.acpPendingRevocationRunners(ctx)
	if err != nil {
		slog.Warn("acp startup reconcile could not list pending-revocation runners", "error", err)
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
			if outcome.Error != "" {
				failed = append(failed, runnerID)
				slog.Warn("acp startup reconcile attempt failed; retrying",
					"runner", runnerID, "attempt", attempt, "error", outcome.Error)
				continue
			}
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
				failed = append(failed, runnerID)
				for _, bindErr := range outcome.RecoveryErrs {
					slog.Warn("acp startup reconcile could not recover an interrupted bind; retrying",
						"runner", runnerID, "attempt", attempt, "error", bindErr)
				}
				continue
			}
			for _, target := range outcome.PendingRevocations {
				if target.Exhausted {
					// The automatic budget is spent; the row stays durable and
					// listed, but the startup loop stops retrying it.
					slog.Warn("acp startup reconcile found a pending revocation past its automatic retry budget; fix the runner or cancel it",
						"runner", runnerID, "instance", target.InstanceID, "version", target.Version, "attempts", target.Attempts)
					continue
				}
				slog.Warn("acp startup reconcile could not finish a pending revocation; it stays durable for the next retry",
					"runner", runnerID, "instance", target.InstanceID, "version", target.Version, "attempts", target.Attempts)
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

// handleACPListRevocations reports every durable pending revocation.
func (r *Router) handleACPListRevocations(w http.ResponseWriter, req *http.Request) {
	rows, err := r.listPendingACPRevocations(req.Context())
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_revocation_error", err.Error())
		return
	}
	out := make([]acpPendingRevocationView, 0, len(rows))
	for _, row := range rows {
		target, ok := parseACPRevocationKey(row.ScopeKey)
		if !ok {
			continue
		}
		out = append(out, acpPendingRevocationView{
			RunnerID:      target.RunnerID,
			InstanceID:    target.InstanceID,
			Version:       target.Version,
			GraphRevision: row.Generation,
			Attempts:      row.FailureCount,
			Reason:        row.Reason,
		})
	}
	respondJSON(w, http.StatusOK, map[string]any{"revocations": out})
}

type acpCancelRevocationRequest struct {
	RunnerID   string `json:"runner_id"`
	InstanceID string `json:"instance_id"`
	Version    uint64 `json:"version"`
}

// handleACPCancelRevocation abandons one durable pending revocation at the
// administrator's explicit request: the runner keeps the credential until it
// is revoked again explicitly. A credential the graph references again
// cannot keep a pending revocation at all, so cancelling it just clears the
// obsolete row.
func (r *Router) handleACPCancelRevocation(w http.ResponseWriter, req *http.Request) {
	var body acpCancelRevocationRequest
	if err := decodeStrictJSON(req, &body); err != nil {
		respondError(w, http.StatusBadRequest, "invalid_json", fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	body.RunnerID = strings.TrimSpace(body.RunnerID)
	body.InstanceID = strings.TrimSpace(body.InstanceID)
	if body.RunnerID == "" || body.InstanceID == "" || body.Version == 0 {
		respondError(w, http.StatusBadRequest, "invalid_request", "runner_id, instance_id and version are required")
		return
	}
	scopeKey := acpRevocationKey(body.RunnerID, body.InstanceID, body.Version)
	rows, err := r.listPendingACPRevocations(req.Context())
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_revocation_error", err.Error())
		return
	}
	found := false
	for _, row := range rows {
		if row.ScopeKey == scopeKey {
			found = true
			break
		}
	}
	if !found {
		respondError(w, http.StatusNotFound, "acp_revocation_not_found", "no pending revocation matches the given runner, instance and version")
		return
	}
	cfg, err := r.store.LoadAll()
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_config_error", err.Error())
		return
	}
	referenced := false
	for _, ref := range acpReferencesForRunner(cfg, body.RunnerID) {
		if ref.InstanceID == body.InstanceID && ref.Version == body.Version {
			referenced = true
			break
		}
	}
	if err := r.cancelPendingACPRevocationRow(req.Context(), scopeKey); err != nil {
		respondError(w, http.StatusInternalServerError, "acp_revocation_error", err.Error())
		return
	}
	note := "the pending revocation was abandoned; the credential stays at the runner until it is revoked again explicitly"
	if referenced {
		note = "the pending revocation was obsolete: the config graph references the credential again"
	}
	respondJSON(w, http.StatusOK, map[string]any{
		"status":   "cancelled",
		"runner":   body.RunnerID,
		"instance": body.InstanceID,
		"version":  body.Version,
		"note":     note,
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
		rotate:     rotate,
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
	// untouched. A generation that is already gone at the runner is a
	// completed cleanup, not a failure.
	if version != acp.CredentialVersion {
		revoked, err := runner.Revoke(req.Context(), acprunner.RevokeRequest{
			InstanceID: acp.CredentialInstance,
			Version:    version,
		})
		if err != nil {
			if acpRevocationAlreadyGone(err) {
				respondJSON(w, http.StatusOK, map[string]any{
					"status":   "revoked",
					"provider": key,
					"note":     "the generation is already gone at the runner",
				})
				return
			}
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
	// freshRef captures the runner-scoped reference as of the serialized
	// commit, so the runner revoke below always targets the credential the
	// durable graph actually cleared, never a stale snapshot.
	var freshRef acprunner.CredentialReference
	_, commitErr := r.configGraphService().CommitACP(req.Context(), currentRevision, nextRevision, func(fresh *config.Config) error {
		def, ok := fresh.ProviderDefs[key]
		if !ok || def.Protocol != config.ProtocolACP || def.ACP == nil {
			return fmt.Errorf("%w: provider %q changed before revocation", errACPProviderChanged, key)
		}
		if def.ACP.RunnerID != acp.RunnerID {
			return fmt.Errorf("%w: provider %q moved to runner %q before revocation", errACPProviderChanged, key, def.ACP.RunnerID)
		}
		if def.ACP.CredentialInstance != acp.CredentialInstance || def.ACP.CredentialVersion != version {
			return fmt.Errorf("%w: the active credential moved on before revocation", errACPReferenceChanged)
		}
		freshRef = acprunner.CredentialReference{
			InstanceID:    def.ACP.CredentialInstance,
			Version:       def.ACP.CredentialVersion,
			GraphRevision: def.ACP.CredentialRevision,
			ProfileID:     def.ACP.ProfileID,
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
			// runner-only cleanup without touching the graph. An already-gone
			// generation is a completed cleanup.
			revoked, err := runner.Revoke(req.Context(), acprunner.RevokeRequest{
				InstanceID: acp.CredentialInstance,
				Version:    version,
			})
			if err != nil {
				if acpRevocationAlreadyGone(err) {
					respondJSON(w, http.StatusOK, map[string]any{
						"status":   "revoked",
						"provider": key,
						"note":     "the generation is already gone at the runner; the active credential reference moved on concurrently and was left unchanged",
					})
					return
				}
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
	// is published. The graph-commit hook recorded the revocation intent in
	// the commit transaction itself, so even a crash before this point leaves
	// a durable retryable row. Revoke at the runner using the reference
	// captured at commit; on success clear the durable row, on failure leave
	// it for every reconcile (startup, manual and per-runner) to retry and
	// the admin to cancel, instead of the revocation being lost to a log
	// line.
	revoked, revokeErr := runner.Revoke(req.Context(), acprunner.RevokeRequest{
		InstanceID: freshRef.InstanceID,
		Version:    freshRef.Version,
	})
	if revokeErr != nil {
		if acpRevocationAlreadyGone(revokeErr) {
			// The generation is already gone at the runner (revoked earlier,
			// collected by a reconcile or unknown to a rebuilt runner): the
			// revocation intent is satisfied. The hook recorded a durable row
			// with the commit; clear it so reconcile does not retry it.
			if err := r.cancelPendingACPRevocationRow(req.Context(), acpRevocationKey(acp.RunnerID, freshRef.InstanceID, freshRef.Version)); err != nil {
				slog.Warn("acp pending revocation was already complete but could not be cleared",
					"provider", key, "instance", freshRef.InstanceID, "version", freshRef.Version, "error", err)
			}
			respondJSON(w, http.StatusOK, map[string]any{
				"status":   "revoked",
				"provider": key,
				"revision": strconv.FormatUint(nextRevision, 10),
				"note":     "the generation is already gone at the runner",
			})
			return
		}
		r.recordPendingACPRevocation(req.Context(), acp.RunnerID, freshRef.InstanceID, freshRef.Version,
			nextRevision, revokeErr.Error())
		slog.Warn("acp revocation committed but the runner revoke failed; the pending revocation is persisted and reconcile retries it",
			"provider", key, "instance", freshRef.InstanceID, "version", freshRef.Version, "error", revokeErr)
		respondJSON(w, http.StatusBadGateway, map[string]any{
			"status":   "revoked_pending_runner",
			"provider": key,
			"revision": strconv.FormatUint(nextRevision, 10),
			"error":    revokeErr.Error(),
			"note":     "the graph reference is cleared and the pending revocation is persisted; reconcile retries it automatically or POST /acp/revocations/cancel abandons it",
		})
		return
	}
	// The runner revoke completed: clear the durable intent the commit
	// recorded so reconcile does not issue a redundant retry.
	if err := r.cancelPendingACPRevocationRow(req.Context(), acpRevocationKey(acp.RunnerID, freshRef.InstanceID, freshRef.Version)); err != nil {
		slog.Warn("acp pending revocation completed but could not be cleared",
			"provider", key, "instance", freshRef.InstanceID, "version", freshRef.Version, "error", err)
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
	if acp.Address != p.address || acp.ServerName != p.serverName || acp.CAFile != p.caFile ||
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
