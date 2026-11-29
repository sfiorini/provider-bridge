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
)

var (
	errACPProviderMissing = errors.New("acp: provider not found")
	errACPProviderNotACP  = errors.New("acp: provider is not configured for protocol \"acp\"")
	errACPSaveUnsupported = errors.New("acp: config store does not support atomic revision writes")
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

func sessionHash(req *http.Request) string {
	sum := sha256.Sum256([]byte(req.Header.Get("Authorization")))
	return hex.EncodeToString(sum[:])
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

func (r *Router) acpProviderByRunner(runnerID string) (*config.Config, config.ACPProviderConfig, string, error) {
	cfg, err := r.store.LoadAll()
	if err != nil {
		return nil, config.ACPProviderConfig{}, "", fmt.Errorf("load config for acp runner %q: %w", runnerID, err)
	}
	for key, def := range cfg.ProviderDefs {
		if def.Protocol == config.ProtocolACP && def.ACP != nil && def.ACP.RunnerID == runnerID {
			return cfg, *def.ACP, key, nil
		}
	}
	return nil, config.ACPProviderConfig{}, "", errACPProviderMissing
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
	cfg, acp, key, err := r.acpProviderByRunner(runnerID)
	if err != nil {
		respondACPProviderError(w, err)
		return
	}
	refs := acpReferencesForRunner(cfg, runnerID)
	runner, err := r.acpRunner(req.Context(), acp)
	if err != nil {
		respondACPError(w, err)
		return
	}
	defer runner.Close()
	result, err := runner.Reconcile(req.Context(), acprunner.ReconcileRequest{References: refs})
	if err != nil {
		respondACPError(w, err)
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{
		"provider": key, "runner": runnerID, "references": refs, "result": result,
	})
}

func (r *Router) handleACPReconcile(w http.ResponseWriter, req *http.Request) {
	cfg, err := r.store.LoadAll()
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_config_error", err.Error())
		return
	}
	type runnerGroup struct {
		acp config.ACPProviderConfig
	}
	groups := make(map[string]runnerGroup)
	for _, def := range cfg.ProviderDefs {
		if def.Protocol != config.ProtocolACP || def.ACP == nil {
			continue
		}
		if _, ok := groups[def.ACP.RunnerID]; !ok {
			groups[def.ACP.RunnerID] = runnerGroup{acp: *def.ACP}
		}
	}
	results := make(map[string]any, len(groups))
	for runnerID, group := range groups {
		refs := acpReferencesForRunner(cfg, runnerID)
		runner, err := r.acpRunner(req.Context(), group.acp)
		if err != nil {
			results[runnerID] = map[string]any{"error": err.Error()}
			continue
		}
		result, err := runner.Reconcile(req.Context(), acprunner.ReconcileRequest{References: refs})
		runner.Close()
		if err != nil {
			results[runnerID] = map[string]any{"error": err.Error()}
			continue
		}
		results[runnerID] = map[string]any{"references": refs, "result": result}
	}
	respondJSON(w, http.StatusOK, map[string]any{"runners": results})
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

func (r *Router) enrollOrRotateACP(w http.ResponseWriter, req *http.Request, key string, body acpEnrollRequest, rotate bool) {
	cfg, err := r.store.LoadAll()
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_config_error", err.Error())
		return
	}
	def, exists := cfg.ProviderDefs[key]
	if exists {
		if def.Protocol != config.ProtocolACP || def.ACP == nil {
			respondACPProviderError(w, errACPProviderNotACP)
			return
		}
		if rotate && (def.ACP.CredentialInstance == "" || def.ACP.CredentialVersion == 0) {
			respondError(w, http.StatusConflict, "acp_not_bound", "provider has no bound credential to rotate")
			return
		}
	} else {
		if rotate {
			respondACPProviderError(w, errACPProviderMissing)
			return
		}
		def = config.ProviderDef{
			Protocol: config.ProtocolACP,
			ACP: &config.ACPProviderConfig{
				RunnerID:   strings.TrimSpace(body.RunnerID),
				Address:    strings.TrimSpace(body.Address),
				ServerName: strings.TrimSpace(body.ServerName),
				CAFile:     strings.TrimSpace(body.CAFile),
				CertFile:   strings.TrimSpace(body.CertFile),
				KeyFile:    strings.TrimSpace(body.KeyFile),
				BridgeID:   strings.TrimSpace(body.BridgeID),
			},
		}
	}
	if body.ProfileID != "" {
		def.ACP.ProfileID = strings.TrimSpace(body.ProfileID)
	}
	if strings.TrimSpace(def.ACP.RunnerID) == "" || strings.TrimSpace(def.ACP.Address) == "" {
		respondError(w, http.StatusBadRequest, "missing_runner", "runner_id and address are required")
		return
	}
	if def.ACP.ProfileID == "" {
		respondError(w, http.StatusBadRequest, "missing_profile", "profile_id is required")
		return
	}
	instanceID := strings.TrimSpace(body.InstanceID)
	if instanceID == "" {
		instanceID = def.ACP.CredentialInstance
	}
	if instanceID == "" {
		instanceID = key
	}
	def.ACP.CredentialInstance = instanceID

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

	runner, err := r.acpRunner(req.Context(), *def.ACP)
	if err != nil {
		respondACPError(w, err)
		return
	}
	defer runner.Close()

	profile, err := acpFindProfile(req.Context(), runner, def.ACP.ProfileID)
	if err != nil {
		respondACPError(w, err)
		return
	}
	authMethod := strings.TrimSpace(body.AuthMethod)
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

	staged, err := runner.Stage(req.Context(), acprunner.StageRequest{
		InstanceID:    instanceID,
		ProfileID:     def.ACP.ProfileID,
		AuthMethod:    authMethod,
		Secret:        body.Secret,
		GraphRevision: nextRevision,
	})
	if err != nil {
		respondACPError(w, err)
		return
	}

	def.ACP.CredentialInstance = staged.InstanceID
	if def.ACP.CredentialInstance == "" {
		def.ACP.CredentialInstance = instanceID
	}
	def.ACP.CredentialVersion = staged.Version
	def.ACP.CredentialRevision = nextRevision
	cfg.ProviderDefs[key] = def

	if err := r.commitACPConfig(req.Context(), cfg, currentRevision, nextRevision); err != nil {
		// The stage lost the graph race: remove it so it cannot linger.
		_, _ = runner.Revoke(req.Context(), acprunner.RevokeRequest{
			InstanceID: staged.InstanceID, Version: staged.Version,
		})
		if errors.Is(err, errACPRevisionConflict) {
			respondError(w, http.StatusConflict, "revision_conflict", "the config graph changed before the ACP credential could be committed")
			return
		}
		if errors.Is(err, errACPSaveUnsupported) {
			respondError(w, http.StatusNotImplemented, "acp_unsupported_store", err.Error())
			return
		}
		respondError(w, http.StatusInternalServerError, "acp_commit_error", err.Error())
		return
	}

	bound, err := runner.Bind(req.Context(), acprunner.BindRequest{
		StageID:       staged.StageID,
		InstanceID:    def.ACP.CredentialInstance,
		Version:       staged.Version,
		GraphRevision: nextRevision,
	})
	if err != nil {
		respondJSON(w, http.StatusBadGateway, map[string]any{
			"status":   "unbound",
			"provider": key,
			"revision": strconv.FormatUint(nextRevision, 10),
			"staged":   staged,
			"error":    err.Error(),
		})
		return
	}

	r.publishACPConfig(cfg)
	respondJSON(w, http.StatusOK, map[string]any{
		"status":     "bound",
		"provider":   key,
		"revision":   strconv.FormatUint(nextRevision, 10),
		"credential": bound,
	})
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
	info, err := runner.Bind(req.Context(), acprunner.BindRequest{
		StageID:       body.StageID,
		InstanceID:    acp.CredentialInstance,
		Version:       acp.CredentialVersion,
		GraphRevision: body.GraphRevision,
	})
	if err != nil {
		respondACPError(w, err)
		return
	}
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
	activeVersion := version == acp.CredentialVersion
	runner, err := r.acpRunner(req.Context(), acp)
	if err != nil {
		respondACPError(w, err)
		return
	}
	defer runner.Close()
	revoked, err := runner.Revoke(req.Context(), acprunner.RevokeRequest{
		InstanceID: acp.CredentialInstance,
		Version:    version,
	})
	if err != nil {
		respondACPError(w, err)
		return
	}

	if !activeVersion {
		respondJSON(w, http.StatusOK, map[string]any{
			"status":   "revoked",
			"provider": key,
			"revoked":  revoked,
			"note":     "the active credential reference was left unchanged",
		})
		return
	}
	def := cfg.ProviderDefs[key]
	def.ACP.CredentialInstance = ""
	def.ACP.CredentialVersion = 0
	def.ACP.CredentialRevision = 0
	cfg.ProviderDefs[key] = def

	currentRevision, err := r.store.CurrentRevision()
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_revision_error", err.Error())
		return
	}
	if body.BaseRevision != "" && body.BaseRevision != currentRevision {
		respondJSON(w, http.StatusConflict, map[string]any{
			"status":  "revoked_uncommitted",
			"error":   "base_revision does not match the current revision",
			"revoked": revoked,
		})
		return
	}
	nextRevision, err := nextACPRevision(currentRevision)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_revision_error", err.Error())
		return
	}
	if err := r.commitACPConfig(req.Context(), cfg, currentRevision, nextRevision); err != nil {
		status := http.StatusInternalServerError
		code := "acp_commit_error"
		if errors.Is(err, errACPRevisionConflict) {
			status = http.StatusConflict
			code = "revision_conflict"
		}
		respondJSON(w, status, map[string]any{
			"status":  "revoked_uncommitted",
			"error":   map[string]string{"code": code, "message": err.Error()},
			"revoked": revoked,
		})
		return
	}
	r.publishACPConfig(cfg)
	respondJSON(w, http.StatusOK, map[string]any{
		"status":   "revoked",
		"provider": key,
		"revision": strconv.FormatUint(nextRevision, 10),
		"revoked":  revoked,
	})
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
	state, expires, err := r.acpLoginsStore().create(key, profileID, authMethod, sessionHash(req))
	if err != nil {
		respondError(w, http.StatusInternalServerError, "acp_login_state_error", err.Error())
		return
	}
	respondJSON(w, http.StatusOK, map[string]any{
		"provider":   key,
		"state":      state,
		"expires_at": expires.UTC().Format(time.RFC3339),
	})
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

func (r *Router) commitACPConfig(ctx context.Context, cfg *config.Config, expected string, next uint64) error {
	committer, ok := r.store.(interface {
		SaveConfigAtRevision(context.Context, *config.Config, string, string) (string, error)
	})
	if !ok {
		return errACPSaveUnsupported
	}
	_, err := committer.SaveConfigAtRevision(ctx, cfg, expected, strconv.FormatUint(next, 10))
	if err != nil {
		if isRevisionConflict(err) {
			return errACPRevisionConflict
		}
		return err
	}
	return nil
}

var errACPRevisionConflict = errors.New("acp: config graph revision conflict")

func isRevisionConflict(err error) bool {
	return errors.Is(err, errACPRevisionConflict) || errors.Is(err, store.ErrRevisionConflict)
}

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

func (r *Router) publishACPConfig(cfg *config.Config) {
	if r.runtime == nil {
		return
	}
	if err := r.runtime.Reload(*cfg); err != nil {
		slog.Default().Warn("acp config committed but runtime publish failed", "error", err)
	}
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
