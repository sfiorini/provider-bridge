package api

import (
	"net/http"
	"time"

	"providerbridge/internal/service/configgraph"
	"sync"

	"providerbridge/internal/extension/plugin"
	"providerbridge/internal/service/runtime"
	"providerbridge/internal/service/stats"
	"providerbridge/internal/service/store"
)

// ConfigStore subset used by the API handlers.
type ConfigStore interface {
	store.ConfigStore
}

// Router holds dependencies for all API handlers.
type Router struct {
	graphOnce  sync.Once
	graph      *configgraph.Service
	store      store.ConfigStore
	runtime    *runtime.Runtime
	stats      *stats.SessionStats
	registry   *plugin.Registry
	acpFactory ACPRunnerFactory
	acpLogins  *acpLoginStore
	// acpStartupRetryBackoff is the base backoff of the retryable ACP startup
	// recovery; zero selects the production default of one second.
	acpStartupRetryBackoff time.Duration
	// acpMu serializes the ACP credential lifecycle (enrollment, rotation,
	// revocation, reconciliation) inside this process. Graph commits stay
	// serialized by the config graph writer lock; this mutex adds the runner
	// half (stage/bind/revoke/reconcile ordering) so a reconcile can never
	// observe a half-committed lifecycle and revoke a newer credential.
	acpMu sync.Mutex
	// handler is the fully wrapped HTTP handler (auth middleware included).
	handler http.Handler
	server  interface {
		ListSessions() []SessionInfo
		CurrentConfig() ConfigAccessor
	}
}

// configAccessor allows reading the current auth token.
type ConfigAccessor interface {
	AuthToken() string
}

// SessionInfo is a public representation of an active session.
type SessionInfo struct {
	Key       string `json:"key"`
	Model     string `json:"model,omitempty"`
	CreatedAt string `json:"created_at"`
	LastUsed  string `json:"last_used"`
}

// NewRouter creates the HTTP handler that serves the /api/v1 endpoints.
func NewRouter(cfg ConfigStore, rt *runtime.Runtime, st *stats.SessionStats, reg *plugin.Registry, srv interface {
	ListSessions() []SessionInfo
	CurrentConfig() ConfigAccessor
}, opts ...RouterOption) *Router {
	r := &Router{
		store:     cfg,
		runtime:   rt,
		stats:     st,
		registry:  reg,
		acpLogins: newACPLoginStore(),
		server:    srv,
	}
	for _, opt := range opts {
		opt(r)
	}

	// Install the atomic graph-commit hook: every graph write records the
	// ACP revocation intent (with the recoverable runner transport) in the
	// same SQLite transaction as the graph change, so no ACP-changing path
	// and no crash window can lose it. Idempotent: a store shared by several
	// router instances (tests) re-installs the same stateless hook.
	if hookSetter, ok := cfg.(store.GraphCommitHookSetter); ok {
		hookSetter.SetGraphCommitHook(acpGraphCommitHook{})
	}

	mux := http.NewServeMux()

	// Auth middleware for all API routes.
	authMW := AuthMiddleware(func() string {
		return r.server.CurrentConfig().AuthToken()
	}, func() bool { return r.store != nil })

	// Register all routes using Go 1.22+ pattern matching.
	registerRoutes(mux, r)

	r.handler = authMW(mux)
	return r
}

// ServeHTTP serves the /api/v1 surface through the auth-wrapped mux.
func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.handler.ServeHTTP(w, req)
}

// withACPStagingLock serializes staging and discard with guarded apply.
func (r *Router) withACPStagingLock(handler http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		r.acpMu.Lock()
		defer r.acpMu.Unlock()
		handler(w, req)
	}
}

// registerRoutes registers all API endpoints with the mux.
func registerRoutes(mux *http.ServeMux, r *Router) {
	// Provider endpoints
	mux.HandleFunc("GET /providers", r.handleListProviders)
	mux.HandleFunc("GET /providers/{key}", r.handleGetProvider)
	mux.HandleFunc("PUT /providers/{key}", r.withACPStagingLock(r.handleUpsertProvider))
	mux.HandleFunc("PATCH /providers/{key}", r.withACPStagingLock(r.handleUpsertProvider))
	mux.HandleFunc("DELETE /providers/{key}", r.withACPStagingLock(r.handleDeleteProvider))
	mux.HandleFunc("POST /providers/{key}/test", r.handleTestProvider)

	// ACP runner management endpoints. Guarded separately: they fail closed
	// when no management token is configured.
	acp := acpGuard(func() string { return r.server.CurrentConfig().AuthToken() })
	mux.HandleFunc("GET /acp/runners/{runner}/health", acp(r.handleACPRunnerHealth))
	mux.HandleFunc("GET /acp/runners/{runner}/profiles", acp(r.handleACPRunnerProfiles))
	mux.HandleFunc("POST /acp/runners/{runner}/probe", acp(r.handleACPRunnerProbe))
	mux.HandleFunc("POST /acp/runners/{runner}/reconcile", acp(r.handleACPRunnerReconcile))
	mux.HandleFunc("GET /acp/providers/{key}/credential", acp(r.handleACPProviderCredential))
	mux.HandleFunc("POST /acp/providers/{key}/probe", acp(r.handleACPProviderProbe))
	mux.HandleFunc("POST /acp/providers/{key}/enroll", acp(r.handleACPProviderEnroll))
	mux.HandleFunc("POST /acp/providers/{key}/bind", acp(r.handleACPProviderBind))
	mux.HandleFunc("POST /acp/providers/{key}/rotate", acp(r.handleACPProviderRotate))
	mux.HandleFunc("POST /acp/providers/{key}/revoke", acp(r.handleACPProviderRevoke))
	mux.HandleFunc("POST /acp/providers/{key}/offers", acp(r.handleACPProviderOffer))
	mux.HandleFunc("POST /acp/providers/{key}/login", acp(r.handleACPProviderLogin))
	mux.HandleFunc("GET /acp/login/callback", acp(r.handleACPLoginCallback))
	mux.HandleFunc("POST /acp/reconcile", acp(r.handleACPReconcile))
	mux.HandleFunc("GET /acp/revocations", acp(r.handleACPListRevocations))
	mux.HandleFunc("POST /acp/revocations/cancel", acp(r.handleACPCancelRevocation))
	mux.HandleFunc("POST /acp/revocations/retry", acp(r.handleACPRetryRevocation))

	// Offer endpoints
	mux.HandleFunc("POST /providers/{key}/offers", r.withACPStagingLock(r.handleCreateOffer))
	mux.HandleFunc("PATCH /providers/{key}/offers/{model}", r.withACPStagingLock(r.handleUpdateOffer))
	mux.HandleFunc("DELETE /providers/{key}/offers/{model}", r.withACPStagingLock(r.handleDeleteOffer))

	// Model endpoints
	mux.HandleFunc("GET /models", r.handleListModels)
	mux.HandleFunc("GET /models/{slug}", r.handleGetModel)
	mux.HandleFunc("PUT /models/{slug}", r.withACPStagingLock(r.handlePutModel))
	mux.HandleFunc("DELETE /models/{slug}", r.withACPStagingLock(r.handleDeleteModel))

	// Route endpoints
	mux.HandleFunc("GET /routes", r.handleListRoutes)
	mux.HandleFunc("GET /routes/{alias}", r.handleGetRoute)
	mux.HandleFunc("PUT /routes/{alias}", r.withACPStagingLock(r.handlePutRoute))
	mux.HandleFunc("DELETE /routes/{alias}", r.withACPStagingLock(r.handleDeleteRoute))

	// Settings endpoints
	mux.HandleFunc("GET /defaults", r.handleGetDefaults)
	mux.HandleFunc("PUT /defaults", r.withACPStagingLock(r.handlePutDefaults))
	mux.HandleFunc("GET /web-search", r.handleGetWebSearch)
	mux.HandleFunc("PUT /web-search", r.withACPStagingLock(r.handlePutWebSearch))
	mux.HandleFunc("GET /extensions", r.handleListExtensions)
	mux.HandleFunc("GET /extensions/{name}", r.handleGetExtension)
	mux.HandleFunc("PUT /extensions/{name}", r.withACPStagingLock(r.handlePutExtension))

	// Config endpoints
	mux.HandleFunc("GET /config/graph", r.handleGetConfigGraph)
	mux.HandleFunc("PATCH /config/graph", r.handlePatchConfigGraph)
	mux.HandleFunc("POST /config/graph/validate", r.handleValidateConfigGraph)
	mux.HandleFunc("POST /config/resources/{kind}", r.handleCreateConfigResource)
	mux.HandleFunc("DELETE /config/resources/{kind}/{id}", r.handleDeleteConfigResource)
	mux.HandleFunc("GET /config/effective", r.handleGetConfigEffective)
	mux.HandleFunc("GET /config/export", r.handleGetConfigExport)
	mux.HandleFunc("POST /config/import", r.withACPStagingLock(r.handlePostConfigImport))
	mux.HandleFunc("POST /config/validate", r.handlePostConfigValidate)

	// Changes endpoints
	mux.HandleFunc("GET /changes", r.handleListChanges)
	mux.HandleFunc("POST /changes/apply", r.handlePostChangesApply)
	mux.HandleFunc("POST /changes/discard", r.withACPStagingLock(r.handlePostChangesDiscard))

	// Status / Stats / Logs / Version
	mux.HandleFunc("GET /status", r.handleGetStatus)
	mux.HandleFunc("GET /status/providers", r.handleGetStatusProviders)
	mux.HandleFunc("GET /sessions", r.handleGetSessions)
	mux.HandleFunc("GET /stats", r.handleGetStats)
	mux.HandleFunc("GET /stats/summary", r.handleGetStatsSummary)
	mux.HandleFunc("GET /stats/usage", r.handleGetStatsUsage)
	mux.HandleFunc("GET /logs", r.handleGetLogs)
	mux.HandleFunc("GET /logs/recent", r.handleGetLogsRecent)
	mux.HandleFunc("GET /logs/stream", r.handleGetLogsStream)
	mux.HandleFunc("GET /version", r.handleGetVersion)
}
