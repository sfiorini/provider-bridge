package acprunner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	acp "github.com/coder/acp-go-sdk"
)

// Turn outcome values. Exactly one terminal result is produced per turn.
const (
	OutcomeSuccess    = "success"
	OutcomeIncomplete = "incomplete"
	OutcomeFailure    = "failure"
	OutcomeCancelled  = "cancelled"
)

// Ordered update kinds carried by the runner RPC.
const (
	UpdateText       = "text"
	UpdateReasoning  = "reasoning"
	UpdateTool       = "tool"
	UpdatePermission = "permission"
	UpdateUsage      = "usage"
	UpdateDiagnostic = "diagnostic"
)

// Permission modes a profile may allow.
const (
	PermissionDeny          = "deny"
	PermissionWorkspaceRead = "workspace-read"
)

// Turn errors are stable codes the gateway can map onto protocol-native
// failures without parsing runner messages.
var (
	ErrTurnUnknown       = errors.New("acprunner: unknown turn")
	ErrTurnDuplicate     = errors.New("acprunner: turn already exists")
	ErrTurnShuttingDown  = errors.New("acprunner: runner is shutting down")
	ErrTurnLimit         = errors.New("acprunner: concurrent turn limit reached")
	ErrTurnProfile       = errors.New("acprunner: unknown profile")
	ErrTurnPromptCaps    = errors.New("acprunner: profile cannot represent the requested prompt")
	ErrTurnPrompt        = errors.New("acprunner: invalid prompt")
	ErrTurnPermission    = errors.New("acprunner: permission mode is not allowed for the profile")
	ErrTurnMCP           = errors.New("acprunner: MCP server is not allowed for the profile")
	ErrTurnModelUnpinned = errors.New("acprunner: model option is not advertised by the agent")
	ErrTurnModelMismatch = errors.New("acprunner: agent did not confirm the requested model option")
	ErrTurnProtocol      = errors.New("acprunner: unsupported ACP protocol version")
	ErrTurnTokenCap      = errors.New("acprunner: per-turn output token caps are not enforceable on this artifact")
	ErrReapTimeout       = errors.New("acprunner: process did not reap within the timeout")
)

// Limits bounds every runner resource. Zero values resolve to defaults.
type Limits struct {
	StartupTimeout    time.Duration
	TurnTimeout       time.Duration
	CancelGrace       time.Duration
	KillTimeout       time.Duration
	PermissionTimeout time.Duration
	ShutdownGrace     time.Duration
	StageTimeout      time.Duration
	LeaseTTL          time.Duration
	MaxFrameBytes     int
	MaxUpdates        int
	MaxDiagnostic     int
	MaxConcurrent     int
	MaxPromptBytes    int
}

// Sanitized applies defaults and floors so a hostile configuration cannot
// remove a bound that the runner relies on for its own safety.
func (l Limits) Sanitized() Limits {
	apply := func(v *time.Duration, def time.Duration) {
		if *v <= 0 {
			*v = def
		}
	}
	apply(&l.StartupTimeout, DefaultStartupTimeout)
	apply(&l.TurnTimeout, DefaultTurnTimeout)
	apply(&l.CancelGrace, DefaultCancelGrace)
	apply(&l.KillTimeout, DefaultKillTimeout)
	apply(&l.PermissionTimeout, DefaultPermissionTimeout)
	apply(&l.ShutdownGrace, DefaultShutdownGrace)
	apply(&l.StageTimeout, DefaultStageTimeout)
	apply(&l.LeaseTTL, DefaultLeaseTTL)
	if l.MaxFrameBytes <= 0 {
		l.MaxFrameBytes = DefaultMaxFrameBytes
	}
	if l.MaxUpdates <= 0 {
		l.MaxUpdates = DefaultMaxUpdates
	}
	if l.MaxDiagnostic <= 0 {
		l.MaxDiagnostic = DefaultMaxDiagnostic
	}
	if l.MaxConcurrent <= 0 {
		l.MaxConcurrent = DefaultMaxConcurrent
	}
	if l.MaxPromptBytes <= 0 {
		l.MaxPromptBytes = DefaultMaxPromptBytes
	}
	return l
}

// PromptCapabilities is what a profile can represent end to end.
type PromptCapabilities struct {
	Text            bool
	Image           bool
	PublicReasoning bool
}

// PermissionPolicies lists the permission modes an administrator allowed.
type PermissionPolicies struct {
	Deny          bool
	WorkspaceRead bool
}

// MCPServer is one administrator-vetted MCP endpoint.
type MCPServer struct {
	Name      string `json:"name"`
	Transport string `json:"transport"`
	URL       string `json:"url"`
	Required  bool   `json:"required"`
}

// Profile is one installed agent profile. Consumers can select its ID only.
type Profile struct {
	ID              string
	AgentVersion    string
	Executable      string
	Args            []string
	CredentialEnv   string
	AuthMethods     []string
	ModelConfigID   string
	PromptCaps      PromptCapabilities
	PermissionModes PermissionPolicies
	MCP             []MCPServer
	// Env is fixed, administrator-supplied environment. {workspace} and
	// {root} are substituted per attempt; credentials are never set here.
	Env map[string]string
	// EnvPassthrough copies named variables from the runner environment.
	EnvPassthrough []string
	Notes          map[string]string
}

// ProfileInfo is the safe, secret-free profile inventory handed to the
// gateway.
type ProfileInfo struct {
	ID              string             `json:"id"`
	AgentVersion    string             `json:"agentVersion"`
	AuthMethods     []string           `json:"authMethods"`
	ModelConfigID   string             `json:"modelConfigId"`
	PromptCaps      PromptCapabilities `json:"promptCaps"`
	PermissionModes []string           `json:"permissionModes"`
	MCP             []MCPServer        `json:"mcpServers"`
	Notes           map[string]string  `json:"notes,omitempty"`
}

// PromptImage is one inline image block. Only profiles that negotiated image
// support accept it.
type PromptImage struct {
	MediaType string `json:"mediaType"`
	Data      []byte `json:"data"`
}

// TurnRequest is one turn. It is deliberately narrow: a single user text turn
// (plus images when negotiated), an exact model option, and a permission mode.
// Anything a profile cannot represent is rejected before a process starts.
type TurnRequest struct {
	TurnID            string        `json:"turnId"`
	InstanceID        string        `json:"instanceId"`
	CredentialVersion uint64        `json:"credentialVersion"`
	ProfileID         string        `json:"profileId"`
	ModelOption       string        `json:"modelOption"`
	Prompt            string        `json:"prompt"`
	Images            []PromptImage `json:"images,omitempty"`
	PermissionMode    string        `json:"permissionMode,omitempty"`
	MCP               []string      `json:"mcp,omitempty"`
	// TurnTimeout may tighten (never widen) the runner turn bound.
	TurnTimeout time.Duration `json:"turnTimeout,omitempty"`
	// Output token caps are called out explicitly instead of being ignored.
	// ACP v1 has no per-turn token limit and no shipping OpenCode artifact
	// enforces a cumulative one (story 1C), so any of these fields is refused
	// with unsupported_capability before a process starts. An Anthropic
	// Messages request must therefore be served by an eligible HTTP member.
	MaxOutputTokens     *int `json:"maxOutputTokens,omitempty"`
	MaxTokens           *int `json:"maxTokens,omitempty"`
	MaxCompletionTokens *int `json:"maxCompletionTokens,omitempty"`
}

// TurnStart is returned once the agent has negotiated, the session exists and
// the exact model option is confirmed. Only then is the prompt dispatched.
type TurnStart struct {
	TurnID             string    `json:"turnId"`
	SessionID          string    `json:"sessionId"`
	InstanceID         string    `json:"instanceId"`
	ProfileID          string    `json:"profileId"`
	CredentialVersion  uint64    `json:"credentialVersion"`
	LeaseID            string    `json:"leaseId"`
	RunnerGeneration   uint64    `json:"runnerGeneration"`
	AppliedModelOption string    `json:"appliedModelOption"`
	NegotiatedMCP      []string  `json:"negotiatedMcp,omitempty"`
	AgentVersion       string    `json:"agentVersion,omitempty"`
	ACPProtocolVersion int       `json:"acpProtocolVersion"`
	AcceptedAt         time.Time `json:"acceptedAt"`
}

// ToolDiagnostic is one agent tool notification. It is diagnostic only: the
// gateway never turns it into a client tool call.
type ToolDiagnostic struct {
	ToolCallID string `json:"toolCallId,omitempty"`
	Title      string `json:"title,omitempty"`
	Kind       string `json:"kind,omitempty"`
	Status     string `json:"status,omitempty"`
}

// PermissionEvent records a permission request and the decision the runner
// enforced. The runner never forwards agent permission prompts to consumers.
type PermissionEvent struct {
	ToolCallID string `json:"toolCallId,omitempty"`
	Title      string `json:"title,omitempty"`
	Kind       string `json:"kind,omitempty"`
	Decision   string `json:"decision"`
	Mode       string `json:"mode"`
	Reason     string `json:"reason,omitempty"`
}

// TurnUsage is agent-reported usage. It is never synthesized: absent usage is
// omitted rather than recorded as a measured zero, and only a billable source
// may be priced.
type TurnUsage struct {
	InputTokens   int    `json:"inputTokens"`
	OutputTokens  int    `json:"outputTokens"`
	ThoughtTokens *int   `json:"thoughtTokens,omitempty"`
	TotalTokens   int    `json:"totalTokens"`
	Source        string `json:"source"`
}

// Usage sources. The source is part of the contract, not a label: only
// UsageSourceAgentReported is a measurement of turn consumption.
const (
	// UsageSourceAgentReported is the usage the agent reported for the prompt
	// turn itself: verified and billable.
	UsageSourceAgentReported = "agent-reported"
	// UsageSourceAgentContext is the agent's context-window occupancy update.
	// It reports how full the model's window is, never how many tokens this turn
	// consumed, so it is diagnostic and must not be billed or forwarded as
	// token usage.
	UsageSourceAgentContext = "agent-context"
)

// Billable reports whether this usage is a verified measurement of turn
// consumption. Only the agent-reported prompt source is trusted: the
// context-window source is diagnostic, and an absent or unrecognized source is
// unverified, so neither may be billed.
func (u *TurnUsage) Billable() bool {
	return u != nil && u.Source == UsageSourceAgentReported
}

// DiagnosticEvent is a runner-side diagnostic, safe to log and forward.
type DiagnosticEvent struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// TurnUpdate is one ordered update. Seq is strictly increasing per turn and the
// terminal result carries the last Seq.
type TurnUpdate struct {
	TurnID     string           `json:"turnId"`
	Seq        uint64           `json:"seq"`
	Kind       string           `json:"kind"`
	Text       string           `json:"text,omitempty"`
	Tool       *ToolDiagnostic  `json:"tool,omitempty"`
	Permission *PermissionEvent `json:"permission,omitempty"`
	Usage      *TurnUsage       `json:"usage,omitempty"`
	Diagnostic *DiagnosticEvent `json:"diagnostic,omitempty"`
}

// TurnError is the typed failure carried by a terminal result.
type TurnError struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	Retryable bool   `json:"retryable,omitempty"`
}

// TurnResult is the single terminal result of a turn.
type TurnResult struct {
	Seq               uint64     `json:"seq"`
	TurnID            string     `json:"turnId"`
	SessionID         string     `json:"sessionId,omitempty"`
	InstanceID        string     `json:"instanceId"`
	ProfileID         string     `json:"profileId"`
	ModelOption       string     `json:"modelOption,omitempty"`
	CredentialVersion uint64     `json:"credentialVersion"`
	LeaseID           string     `json:"leaseId"`
	RunnerGeneration  uint64     `json:"runnerGeneration"`
	Outcome           string     `json:"outcome"`
	StopReason        string     `json:"stopReason,omitempty"`
	Usage             *TurnUsage `json:"usage,omitempty"`
	Failure           *TurnError `json:"failure,omitempty"`
	AcceptedAt        time.Time  `json:"acceptedAt"`
	EndedAt           time.Time  `json:"endedAt"`
}

// Sink receives the ordered update stream and the terminal result. Implemented
// by the RPC connection; tests use a recording sink.
type Sink interface {
	Update(TurnUpdate) error
	Terminal(TurnResult) error
}

// PermissionDecision is the outcome of one permission policy evaluation.
type PermissionDecision struct {
	Allow  bool
	Reason string
}

// PermissionPolicy lets tests install a policy that blocks; production uses the
// built-in mode evaluator only.
type PermissionPolicy func(ctx context.Context, req PermissionContext) (PermissionDecision, error)

// PermissionContext is what a policy sees.
type PermissionContext struct {
	Mode      string
	ToolCall  acp.ToolCallUpdate
	Options   []acp.PermissionOption
	Workspace string
}

// Manager owns agent sessions, turn lifetime and the credential leases turns
// hold. One Manager per runner process.
type Manager struct {
	identity      Identity
	profiles      map[string]Profile
	limits        Limits
	creds         *CredentialStore
	workspaceRoot string
	log           *slog.Logger
	now           func() time.Time
	policy        PermissionPolicy

	mu      sync.Mutex
	turns   map[string]*activeTurn
	closed  bool
	started time.Time
	wg      sync.WaitGroup
}

// ManagerOption customizes a Manager (tests inject a clock and a policy).
type ManagerOption func(*Manager)

// WithManagerClock overrides the manager clock (tests only).
func WithManagerClock(now func() time.Time) ManagerOption {
	return func(m *Manager) {
		if now != nil {
			m.now = now
		}
	}
}

// WithPermissionPolicy installs a custom permission policy (tests only).
func WithPermissionPolicy(p PermissionPolicy) ManagerOption {
	return func(m *Manager) {
		if p != nil {
			m.policy = p
		}
	}
}

// WithManagerLogger sets the manager logger.
func WithManagerLogger(log *slog.Logger) ManagerOption {
	return func(m *Manager) {
		if log != nil {
			m.log = log
		}
	}
}

// NewManager builds a manager and sweeps workspaces left by a previous
// generation. Both the credential volume and workspace root must already
// exist.
func NewManager(identity Identity, profiles []Profile, creds *CredentialStore, workspaceRoot string, limits Limits, opts ...ManagerOption) (*Manager, error) {
	if creds == nil {
		return nil, fmt.Errorf("%w: credential store is required", ErrConfig)
	}
	if !filepath.IsAbs(workspaceRoot) {
		return nil, fmt.Errorf("%w: workspace root must be an absolute path", ErrConfig)
	}
	if err := os.MkdirAll(workspaceRoot, 0o700); err != nil {
		return nil, fmt.Errorf("%w: create workspace root: %v", ErrConfig, err)
	}
	if err := os.Chmod(workspaceRoot, 0o700); err != nil {
		return nil, fmt.Errorf("%w: restrict workspace root: %v", ErrConfig, err)
	}
	m := &Manager{
		identity:      identity,
		profiles:      map[string]Profile{},
		limits:        limits.Sanitized(),
		creds:         creds,
		workspaceRoot: workspaceRoot,
		log:           slog.Default(),
		now:           func() time.Time { return time.Now().UTC() },
		turns:         map[string]*activeTurn{},
		started:       time.Now().UTC(),
	}
	for _, opt := range opts {
		opt(m)
	}
	for _, p := range profiles {
		if _, dup := m.profiles[p.ID]; dup {
			return nil, fmt.Errorf("%w: duplicate profile %q", ErrConfig, p.ID)
		}
		m.profiles[p.ID] = p
	}
	m.sweepWorkspaces()
	return m, nil
}

// Limits returns the effective limits.
func (m *Manager) Limits() Limits { return m.limits }

// Identity returns the runner identity.
func (m *Manager) Identity() Identity { return m.identity }

// Credentials returns the credential store.
func (m *Manager) Credentials() *CredentialStore { return m.creds }

// ActiveTurns reports the number of live turns.
func (m *Manager) ActiveTurns() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.turns)
}

// Profiles returns the safe inventory, ordered by ID.
func (m *Manager) Profiles() []ProfileInfo {
	ids := make([]string, 0, len(m.profiles))
	for id := range m.profiles {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]ProfileInfo, 0, len(ids))
	for _, id := range ids {
		p := m.profiles[id]
		info := ProfileInfo{
			ID:            p.ID,
			AgentVersion:  p.AgentVersion,
			AuthMethods:   append([]string(nil), p.AuthMethods...),
			ModelConfigID: p.ModelConfigID,
			PromptCaps:    p.PromptCaps,
			MCP:           append([]MCPServer(nil), p.MCP...),
			Notes:         p.Notes,
		}
		if p.PermissionModes.Deny {
			info.PermissionModes = append(info.PermissionModes, PermissionDeny)
		}
		if p.PermissionModes.WorkspaceRead {
			info.PermissionModes = append(info.PermissionModes, PermissionWorkspaceRead)
		}
		out = append(out, info)
	}
	return out
}

// Profile returns one profile.
func (m *Manager) Profile(id string) (Profile, bool) {
	p, ok := m.profiles[id]
	return p, ok
}

// StartTurn validates the request, takes the credential lease, starts and
// negotiates the agent, creates the session and confirms the exact model
// option before returning. The prompt itself runs asynchronously and reports
// through sink. Returning an error means no generation was dispatched.
func (m *Manager) StartTurn(ctx context.Context, connID uint64, req TurnRequest, sink Sink) (*TurnStart, error) {
	if sink == nil {
		return nil, fmt.Errorf("%w: sink is required", ErrTurnPrompt)
	}
	profile, err := m.validateTurn(req)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, ErrTurnShuttingDown
	}
	if _, dup := m.turns[req.TurnID]; dup {
		m.mu.Unlock()
		return nil, ErrTurnDuplicate
	}
	if len(m.turns) >= m.limits.MaxConcurrent {
		m.mu.Unlock()
		return nil, ErrTurnLimit
	}
	lease, err := m.creds.AcquireLease(LeaseRequest{
		InstanceID: req.InstanceID,
		Version:    req.CredentialVersion,
		ProfileID:  req.ProfileID,
		Owner:      req.TurnID,
		TTL:        m.limits.LeaseTTL,
	})
	if err != nil {
		m.mu.Unlock()
		return nil, err
	}
	turnCtx, cancel := context.WithTimeout(context.Background(), m.turnTimeout(req))
	turn := &activeTurn{
		limits:     m.limits,
		id:         req.TurnID,
		connID:     connID,
		request:    req,
		profile:    profile,
		lease:      lease,
		sink:       sink,
		ctx:        turnCtx,
		cancel:     cancel,
		cancelCh:   make(chan struct{}),
		finished:   make(chan TurnResult, 1),
		acceptedAt: m.now(),
	}
	m.turns[req.TurnID] = turn
	m.wg.Add(1)
	m.mu.Unlock()

	stopStartup := context.AfterFunc(ctx, cancel)
	start, err := m.prepare(turnCtx, turn)
	stopStartup()
	if err != nil {
		m.abortTurn(turn)
		if turn.reapFailed {
			return nil, ErrReapTimeout
		}
		return nil, turn.safeError(err)
	}
	turn.mu.Lock()
	turn.sessionID = acp.SessionId(start.SessionID)
	turn.appliedModel = start.AppliedModelOption
	turn.mu.Unlock()

	go func() {
		defer m.wg.Done()
		result := m.runPrompt(turn)
		m.finishTurn(turn, result)
	}()
	safe := *start
	turn.scrub(&safe.SessionID, &safe.AgentVersion, &safe.AppliedModelOption)
	return &safe, nil
}

// CancelTurn asks one turn to stop: it sends ACP session/cancel exactly once,
// drains until the agent acknowledges within the grace period, then terminates
// and reaps the process group. It is idempotent.
func (m *Manager) CancelTurn(ctx context.Context, turnID string) (CancelResult, error) {
	id := turnID
	m.mu.Lock()
	t := m.turns[id]
	m.mu.Unlock()
	if t == nil {
		return CancelResult{TurnID: id}, nil
	}
	return m.cancelAttempt(ctx, t)
}

func (m *Manager) cancelAttempt(ctx context.Context, t *activeTurn) (CancelResult, error) {
	t.requestCancel(m.log)
	r := CancelResult{TurnID: t.id, Found: true}
	select {
	case result := <-t.finished:
		t.finished <- result
		r.Terminal = &result
		if result.Failure != nil && result.Failure.Code == "reap_timeout" {
			return r, ErrReapTimeout
		}
		return r, nil
	case <-ctx.Done():
		return r, ctx.Err()
	case <-time.After(m.limits.CancelGrace + 4*m.limits.KillTimeout):
		return r, ErrReapTimeout
	}
}

// CancelResult reports a cancellation attempt.
type CancelResult struct {
	TurnID   string      `json:"turnId"`
	Found    bool        `json:"found"`
	Terminal *TurnResult `json:"terminal,omitempty"`
}

// CancelLeases cancels exactly the turns owning the given leases, which is what
// credential revocation needs. Turns on other instances or versions keep
// running.
func (m *Manager) CancelLeases(ctx context.Context, leases []Lease) ([]string, error) {
	m.mu.Lock()
	var turns []*activeTurn
	for _, l := range leases {
		if t := m.turns[l.Owner]; t != nil && t.lease.ID == l.ID && t.lease.Generation == l.Generation && t.lease.InstanceID == l.InstanceID && t.lease.Version == l.Version {
			turns = append(turns, t)
		}
	}
	m.mu.Unlock()
	return m.cancelAttempts(ctx, turns)
}

func (m *Manager) cancelAttempts(ctx context.Context, turns []*activeTurn) ([]string, error) {
	for _, t := range turns {
		t.requestCancel(m.log)
	}
	var ids []string
	var failure error
	for _, t := range turns {
		if _, err := m.cancelAttempt(ctx, t); err == nil {
			ids = append(ids, t.id)
		} else {
			failure = errors.Join(failure, err)
		}
	}
	sort.Strings(ids)
	return ids, failure
}

// Shutdown stops accepting turns, cancels live ones and waits for cleanup
// within the configured grace period.
func (m *Manager) Shutdown(ctx context.Context) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	turns := make([]*activeTurn, 0, len(m.turns))
	for _, t := range m.turns {
		turns = append(turns, t)
	}
	m.mu.Unlock()
	for _, t := range turns {
		t.requestCancel(m.log)
	}
	done := make(chan struct{})
	go func() {
		m.wg.Wait()
		close(done)
	}()
	grace := m.limits.ShutdownGrace
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining < grace {
			grace = remaining
		}
	}
	if grace > 0 {
		select {
		case <-done:
			return nil
		case <-time.After(grace):
		}
	}
	for _, t := range turns {
		t.killProcessGroup()
	}
	select {
	case <-done:
		return nil
	case <-time.After(m.limits.KillTimeout):
		return ErrReapTimeout
	}
}

// --- validation -----------------------------------------------------------

func (m *Manager) validateTurn(req TurnRequest) (Profile, error) {
	if strings.TrimSpace(req.TurnID) == "" || len(req.TurnID) > 128 {
		return Profile{}, fmt.Errorf("%w: turn id is required", ErrTurnPrompt)
	}
	if strings.ContainsAny(req.TurnID, "\x00\r\n \t") {
		return Profile{}, fmt.Errorf("%w: turn id contains control characters", ErrTurnPrompt)
	}
	profile, ok := m.profiles[req.ProfileID]
	if !ok {
		return Profile{}, fmt.Errorf("%w: %q", ErrTurnProfile, req.ProfileID)
	}
	if req.ProfileID == "" {
		return Profile{}, ErrTurnProfile
	}
	if req.MaxOutputTokens != nil || req.MaxTokens != nil || req.MaxCompletionTokens != nil {
		return Profile{}, fmt.Errorf("%w: ACP v1 cannot enforce a per-turn output cap; route this request to an eligible HTTP member", ErrTurnTokenCap)
	}
	if strings.TrimSpace(req.ModelOption) == "" {
		return Profile{}, fmt.Errorf("%w: exact model option is required", ErrTurnModelUnpinned)
	}
	if len(req.Images) > 0 && !profile.PromptCaps.Image {
		return Profile{}, fmt.Errorf("%w: images are not negotiated for profile %q", ErrTurnPromptCaps, profile.ID)
	}
	if req.CredentialVersion > 0 && profile.CredentialEnv == "" {
		return Profile{}, fmt.Errorf("%w: profile %q declares no credentialEnv, so a credentialed turn could never inject the secret it is charged with", ErrUnsupportedAuth, profile.ID)
	}
	if req.Prompt == "" && len(req.Images) == 0 {
		return Profile{}, fmt.Errorf("%w: prompt is empty", ErrTurnPrompt)
	}
	if len(req.Prompt) > m.limits.MaxPromptBytes {
		return Profile{}, fmt.Errorf("%w: prompt exceeds %d bytes", ErrTurnPromptCaps, m.limits.MaxPromptBytes)
	}
	if err := validatePermission(profile, req.PermissionMode); err != nil {
		return Profile{}, err
	}
	if _, err := m.mcpServers(profile, req.MCP); err != nil {
		return Profile{}, err
	}
	return profile, nil
}

func validatePermission(profile Profile, mode string) error {
	if mode == "" {
		mode = PermissionDeny
	}
	switch mode {
	case PermissionDeny:
		if !profile.PermissionModes.Deny {
			return fmt.Errorf("%w: %q", ErrTurnPermission, mode)
		}
	case PermissionWorkspaceRead:
		if !profile.PermissionModes.WorkspaceRead {
			return fmt.Errorf("%w: %q", ErrTurnPermission, mode)
		}
	default:
		return fmt.Errorf("%w: %q", ErrTurnPermission, mode)
	}
	return nil
}

func (m *Manager) mcpServers(profile Profile, requested []string) ([]MCPServer, error) {
	if len(requested) == 0 {
		return nil, nil
	}
	allowed := map[string]MCPServer{}
	for _, srv := range profile.MCP {
		allowed[srv.Name] = srv
	}
	seen := map[string]bool{}
	out := make([]MCPServer, 0, len(requested))
	for _, name := range requested {
		if seen[name] {
			return nil, fmt.Errorf("%w: %q is requested twice", ErrTurnMCP, name)
		}
		seen[name] = true
		srv, ok := allowed[name]
		if !ok {
			return nil, fmt.Errorf("%w: %q is not installed for profile %q", ErrTurnMCP, name, profile.ID)
		}
		out = append(out, srv)
	}
	return out, nil
}

func (m *Manager) turnTimeout(req TurnRequest) time.Duration {
	limit := m.limits.TurnTimeout
	if req.TurnTimeout > 0 && req.TurnTimeout < limit {
		return req.TurnTimeout
	}
	return limit
}

// --- turn preparation -----------------------------------------------------

func (m *Manager) prepare(ctx context.Context, turn *activeTurn) (*TurnStart, error) {
	profile := turn.profile
	mcp, err := m.mcpServers(profile, turn.request.MCP)
	if err != nil {
		return nil, err
	}
	dirs, err := m.newAttemptDirs(turn.id)
	if err != nil {
		return nil, err
	}
	turn.mu.Lock()
	turn.dirs = dirs
	turn.mu.Unlock()

	var secret []byte
	if turn.lease.ID != "" {
		loaded, _, err := m.creds.Secret(turn.lease.ID)
		if err != nil {
			return nil, err
		}
		secret = loaded
		defer zero(secret)
		// Agent diagnostics must never carry the credential back to the
		// gateway, so the staged secret is redacted from every emission.
		turn.mu.Lock()
		turn.redactedSecrets = append(turn.redactedSecrets, string(secret))
		turn.mu.Unlock()
	}

	args := make([]string, 0, len(profile.Args))
	for _, a := range profile.Args {
		args = append(args, expandPlaceholders(a, dirs))
	}
	cmd := exec.Command(profile.Executable, args...)
	cmd.Dir = dirs.Workspace
	cmd.Env = m.environ(profile, dirs, secret)
	stderr := newRingBuffer(m.limits.MaxDiagnostic)
	cmd.Stderr = stderr
	configureProcessGroup(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("%w: agent stdin: %v", ErrTurnProfile, err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("%w: agent stdout: %v", ErrTurnProfile, err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("%w: start agent %q: %v", ErrTurnProfile, profile.Executable, err)
	}
	turn.mu.Lock()
	turn.cmd = cmd
	turn.stdin = stdin
	turn.stderr = stderr
	turn.waitDone = make(chan struct{})
	waitDone := turn.waitDone
	turn.mu.Unlock()
	go func() {
		_ = cmd.Wait()
		close(waitDone)
	}()

	client := &agentClient{manager: m, turn: turn}
	// The SDK starts its reader in the constructor. Gate its first read until
	// its diagnostic logger is installed, including for malformed agent output.
	ready := make(chan struct{})
	conn := acp.NewClientSideConnection(client, stdin, gatedReader{Reader: stdout, ready: ready})
	conn.SetLogger(slog.New(slog.DiscardHandler))
	close(ready)
	turn.mu.Lock()
	turn.conn = conn
	turn.mu.Unlock()

	startCtx, cancel := context.WithTimeout(ctx, m.limits.StartupTimeout)
	defer cancel()
	initResp, err := conn.Initialize(startCtx, acp.InitializeRequest{
		ProtocolVersion: acp.ProtocolVersionNumber,
		ClientInfo:      &acp.Implementation{Name: "provider-bridge-acp-runner", Version: RunnerVersion},
		ClientCapabilities: acp.ClientCapabilities{
			Fs:       acp.FileSystemCapabilities{ReadTextFile: false, WriteTextFile: false},
			Terminal: false,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("%w: ACP initialize: %v%s", ErrTurnProtocol, err, turn.diagnosticsSuffix())
	}
	if initResp.ProtocolVersion != acp.ProtocolVersionNumber {
		return nil, fmt.Errorf("%w: agent negotiated version %d, runner requires %d", ErrTurnProtocol, initResp.ProtocolVersion, acp.ProtocolVersionNumber)
	}
	var agentVersion string
	if initResp.AgentInfo != nil {
		agentVersion = strings.TrimSpace(initResp.AgentInfo.Version)
	}
	httpMCP := initResp.AgentCapabilities.McpCapabilities.Http
	if len(mcp) > 0 && !httpMCP {
		return nil, fmt.Errorf("%w: agent does not advertise HTTP MCP", ErrTurnMCP)
	}

	sessionResp, err := conn.NewSession(startCtx, acp.NewSessionRequest{
		Cwd:        dirs.Workspace,
		McpServers: toACPMcpServers(mcp),
	})
	if err != nil {
		return nil, fmt.Errorf("%w: session/new: %v%s", ErrTurnProfile, err, turn.diagnosticsSuffix())
	}
	if sessionResp.SessionId == "" {
		return nil, fmt.Errorf("%w: session/new returned no session id", ErrTurnProfile)
	}
	advertised, current := modelOptions(sessionResp.ConfigOptions, profile.ModelConfigID)
	turn.mu.Lock()
	turn.advertised = advertised
	turn.currentModel = current
	turn.agentVersion = agentVersion
	turn.acpVersion = int(initResp.ProtocolVersion)
	turn.mcpHTTP = httpMCP
	if initResp.AgentCapabilities.McpCapabilities.Sse {
		turn.mcpSSE = true
	}
	turn.mu.Unlock()
	applied := ""
	if turn.request.ModelOption != "" {
		applied, err = m.applyModelOption(startCtx, conn, sessionResp, profile, turn.request.ModelOption)
		if err != nil {
			return nil, err
		}
	}
	return &TurnStart{
		TurnID:             turn.id,
		SessionID:          string(sessionResp.SessionId),
		InstanceID:         turn.request.InstanceID,
		ProfileID:          profile.ID,
		CredentialVersion:  turn.request.CredentialVersion,
		LeaseID:            turn.lease.ID,
		RunnerGeneration:   m.identity.Generation,
		AppliedModelOption: applied,
		NegotiatedMCP:      mcpNames(mcp),
		AgentVersion:       agentVersion,
		ACPProtocolVersion: int(initResp.ProtocolVersion),
		AcceptedAt:         turn.acceptedAt,
	}, nil
}

// applyModelOption selects the exact model option and refuses to prompt unless
// the agent confirms the requested value. A profile that cannot confirm
// selection must never label its default output as a requested model.
func (m *Manager) applyModelOption(ctx context.Context, conn *acp.ClientSideConnection, session acp.NewSessionResponse, profile Profile, requested string) (string, error) {
	option, ok := findConfigOption(session.ConfigOptions, profile.ModelConfigID)
	if !ok {
		return "", fmt.Errorf("%w: agent advertised no %q config option", ErrTurnModelUnpinned, profile.ModelConfigID)
	}
	if !optionAdvertises(option, requested) {
		return "", fmt.Errorf("%w: %q is not one of the advertised values", ErrTurnModelUnpinned, requested)
	}
	resp, err := conn.SetSessionConfigOption(ctx, acp.SetSessionConfigOptionRequest{
		ValueId: &acp.SetSessionConfigOptionValueId{
			SessionId: session.SessionId,
			ConfigId:  acp.SessionConfigId(profile.ModelConfigID),
			Value:     acp.SessionConfigValueId(requested),
		},
	})
	if err != nil {
		return "", fmt.Errorf("%w: set_config_option(%s): %v", ErrTurnModelMismatch, requested, err)
	}
	confirmed, ok := findConfigOption(resp.ConfigOptions, profile.ModelConfigID)
	if !ok {
		return "", fmt.Errorf("%w: setter response omitted the %q option", ErrTurnModelMismatch, profile.ModelConfigID)
	}
	if string(confirmed.CurrentValue) != requested {
		return "", fmt.Errorf("%w: agent confirmed %q instead of %q", ErrTurnModelMismatch, confirmed.CurrentValue, requested)
	}
	return requested, nil
}

func (m *Manager) runPrompt(turn *activeTurn) TurnResult {
	result := TurnResult{
		TurnID:            turn.id,
		InstanceID:        turn.request.InstanceID,
		ProfileID:         turn.profile.ID,
		ModelOption:       turn.appliedModel,
		CredentialVersion: turn.request.CredentialVersion,
		LeaseID:           turn.lease.ID,
		RunnerGeneration:  m.identity.Generation,
		AcceptedAt:        turn.acceptedAt,
	}
	turn.mu.Lock()
	result.SessionID = string(turn.sessionID)
	turn.mu.Unlock()

	blocks, err := promptBlocks(turn.request)
	if err != nil {
		result.Outcome = OutcomeFailure
		result.Failure = &TurnError{Code: "prompt_invalid", Message: err.Error()}
		m.cleanup(turn)
		result.EndedAt = m.now()
		return result
	}
	if turn.cancelRequested() {
		result.Outcome = OutcomeCancelled
		result.StopReason = string(acp.StopReasonCancelled)
		m.cleanup(turn)
		result.EndedAt = m.now()
		return result
	}
	promptResp, promptErr := turn.conn.Prompt(turn.ctx, acp.PromptRequest{
		SessionId: turn.sessionID,
		Prompt:    blocks,
	})
	result.Usage = usageFromACP(promptResp.Usage)
	result.StopReason = string(promptResp.StopReason)
	switch {
	case promptErr != nil:
		switch {
		case turn.cancelRequested():
			result.Outcome = OutcomeCancelled
			result.StopReason = string(acp.StopReasonCancelled)
		case turn.ctx.Err() != nil:
			result.Outcome = OutcomeFailure
			result.Failure = &TurnError{Code: "turn_timeout", Message: "runner turn deadline exhausted", Retryable: false}
		default:
			result.Outcome = OutcomeFailure
			result.Failure = &TurnError{Code: "agent_prompt_failed", Message: promptErr.Error(), Retryable: false}
		}
	case turn.cancelRequested():
		result.Outcome = OutcomeCancelled
		result.StopReason = string(acp.StopReasonCancelled)
	default:
		switch promptResp.StopReason {
		case acp.StopReasonEndTurn:
			result.Outcome = OutcomeSuccess
		case acp.StopReasonMaxTokens:
			result.Outcome = OutcomeIncomplete
		case acp.StopReasonMaxTurnRequests:
			result.Outcome = OutcomeIncomplete
		case acp.StopReasonRefusal:
			result.Outcome = OutcomeSuccess
		case acp.StopReasonCancelled:
			// Unsolicited cancellation is a failure, never a successful stop.
			result.Outcome = OutcomeFailure
			result.Failure = &TurnError{Code: "agent_cancelled_unsolicited", Message: "agent cancelled the turn without a bridge cancellation"}
		default:
			result.Outcome = OutcomeFailure
			result.Failure = &TurnError{Code: "agent_stop_unsupported", Message: fmt.Sprintf("unsupported stop reason %q", promptResp.StopReason)}
		}
	}
	m.cleanup(turn)
	result.EndedAt = m.now()
	return result
}

// cleanup closes the session, erases the workspace and stops and reaps the
// process group. Agent stderr stays in the bounded buffer (redacted when it is
// quoted in an error); it is never forwarded as a turn update. The credential
// lease is released by finishTurn after cleanup.
func (m *Manager) cleanup(turn *activeTurn) {
	turn.mu.Lock()
	conn := turn.conn
	sessionID := turn.sessionID
	turn.mu.Unlock()
	if conn != nil && sessionID != "" {
		closeCtx, cancel := context.WithTimeout(context.Background(), m.limits.KillTimeout)
		_, _ = conn.CloseSession(closeCtx, acp.CloseSessionRequest{SessionId: sessionID})
		cancel()
	}
	turn.closeStdin()
	turn.stopProcessGroup(m.limits.KillTimeout)
	turn.mu.Lock()
	dirs := turn.dirs
	turn.mu.Unlock()
	if dirs != nil && !turn.reapFailed {
		if err := os.RemoveAll(dirs.Root); err != nil {
			m.log.Warn("acprunner workspace cleanup failed", "turn", turn.id, "error", err)
		}
	}
}

func (m *Manager) finishTurn(turn *activeTurn, result TurnResult) {
	m.releaseAttempt(turn)
	turn.finish(result)
	turn.cancel()
}

// releaseAttempt keeps a timed-out process counted against capacity until reaped.
func (m *Manager) releaseAttempt(turn *activeTurn) {
	release := func() {
		m.creds.ReleaseLease(turn.lease.ID)
		m.mu.Lock()
		delete(m.turns, turn.id)
		m.mu.Unlock()
	}
	if !turn.reapFailed {
		release()
		return
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		<-turn.waitDone
		if turn.dirs != nil {
			if err := os.RemoveAll(turn.dirs.Root); err != nil {
				m.log.Warn("acprunner workspace cleanup failed", "turn", turn.id, "error", err)
			}
		}
		release()
	}()
}

func (m *Manager) abortTurn(turn *activeTurn) {
	turn.mu.Lock()
	conn := turn.conn
	sessionID := turn.sessionID
	dirs := turn.dirs
	turn.mu.Unlock()
	if conn != nil && sessionID != "" {
		closeCtx, cancel := context.WithTimeout(context.Background(), m.limits.KillTimeout)
		_, _ = conn.CloseSession(closeCtx, acp.CloseSessionRequest{SessionId: sessionID})
		cancel()
	}
	turn.closeStdin()
	turn.stopProcessGroup(m.limits.KillTimeout)
	if dirs != nil && !turn.reapFailed {
		_ = os.RemoveAll(dirs.Root)
	}
	m.releaseAttempt(turn)
	turn.cancel()
	res := TurnResult{TurnID: turn.id, Outcome: OutcomeCancelled}
	if turn.reapFailed {
		res.Outcome = OutcomeFailure
		res.Failure = &TurnError{Code: "reap_timeout", Message: ErrReapTimeout.Error()}
	}
	turn.finished <- res
	m.wg.Done()
}

// --- attempt directories and environment ---------------------------------

type attemptDirs struct {
	Root      string
	Workspace string
	Home      string
	Config    string
	Data      string
	Cache     string
	State     string
	DB        string
	Temp      string
}

func (m *Manager) newAttemptDirs(turnID string) (*attemptDirs, error) {
	suffix, err := randomHex(8)
	if err != nil {
		return nil, err
	}
	root := filepath.Join(m.workspaceRoot, "t-"+suffix)
	d := &attemptDirs{
		Root:      root,
		Workspace: filepath.Join(root, "workspace"),
		Home:      filepath.Join(root, "home"),
		Config:    filepath.Join(root, "xdg-config"),
		Data:      filepath.Join(root, "xdg-data"),
		Cache:     filepath.Join(root, "xdg-cache"),
		State:     filepath.Join(root, "xdg-state"),
		DB:        filepath.Join(root, "db"),
		Temp:      filepath.Join(root, "tmp"),
	}
	for _, dir := range []string{d.Workspace, d.Home, d.Config, d.Data, d.Cache, d.State, d.DB, d.Temp} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			_ = os.RemoveAll(root)
			return nil, fmt.Errorf("%w: create attempt directory: %v", ErrTurnProfile, err)
		}
	}
	return d, nil
}

func (m *Manager) environ(profile Profile, d *attemptDirs, secret []byte) []string {
	env := []string{
		"PATH=/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin",
		"HOME=" + d.Home,
		"XDG_CONFIG_HOME=" + d.Config,
		"XDG_DATA_HOME=" + d.Data,
		"XDG_CACHE_HOME=" + d.Cache,
		"XDG_STATE_HOME=" + d.State,
		"XDG_RUNTIME_DIR=" + d.Temp,
		"TMPDIR=" + d.Temp,
		"LANG=C.UTF-8",
		"TZ=UTC",
	}
	if profile.CredentialEnv != "" && len(secret) > 0 {
		env = append(env, profile.CredentialEnv+"="+string(secret))
	}
	keys := make([]string, 0, len(profile.Env))
	for k := range profile.Env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		env = append(env, k+"="+expandPlaceholders(profile.Env[k], d))
	}
	for _, name := range profile.EnvPassthrough {
		if v, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+v)
		}
	}
	return env
}

func expandPlaceholders(value string, d *attemptDirs) string {
	replacer := strings.NewReplacer(
		"{workspace}", d.Workspace,
		"{root}", d.Root,
		"{home}", d.Home,
		"{db}", d.DB,
		"{tmp}", d.Temp,
	)
	return replacer.Replace(value)
}

// sweepWorkspaces removes workspaces owned by a previous generation.
func (m *Manager) sweepWorkspaces() {
	entries, err := os.ReadDir(m.workspaceRoot)
	if err != nil {
		return
	}
	removed := 0
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "t-") {
			continue
		}
		if err := os.RemoveAll(filepath.Join(m.workspaceRoot, entry.Name())); err == nil {
			removed++
		}
	}
	if removed > 0 {
		m.log.Info("acprunner swept stale workspaces", "count", removed)
	}
}

func promptBlocks(req TurnRequest) ([]acp.ContentBlock, error) {
	blocks := make([]acp.ContentBlock, 0, 1+len(req.Images))
	if req.Prompt != "" {
		blocks = append(blocks, acp.TextBlock(req.Prompt))
	}
	for _, img := range req.Images {
		if img.MediaType == "" || len(img.Data) == 0 {
			return nil, fmt.Errorf("%w: image block is incomplete", ErrTurnPrompt)
		}
		if len(img.Data) > 8<<20 {
			return nil, fmt.Errorf("%w: image exceeds the size limit", ErrTurnPrompt)
		}
		blocks = append(blocks, acp.ImageBlock(string(img.Data), img.MediaType))
	}
	if len(blocks) == 0 {
		return nil, fmt.Errorf("%w: prompt is empty", ErrTurnPrompt)
	}
	return blocks, nil
}

func toACPMcpServers(servers []MCPServer) []acp.McpServer {
	out := make([]acp.McpServer, 0, len(servers))
	for _, srv := range servers {
		if srv.Transport != "http" {
			continue
		}
		cfg := acp.McpServerHttpInline{Name: srv.Name, Url: srv.URL, Headers: []acp.HttpHeader{}}
		out = append(out, acp.McpServer{Http: &cfg})
	}
	return out
}

func mcpNames(servers []MCPServer) []string {
	out := make([]string, 0, len(servers))
	for _, srv := range servers {
		out = append(out, srv.Name)
	}
	return out
}

func findConfigOption(options []acp.SessionConfigOption, id string) (acp.SessionConfigOptionSelect, bool) {
	for _, opt := range options {
		if opt.Select != nil && string(opt.Select.Id) == id {
			return *opt.Select, true
		}
	}
	return acp.SessionConfigOptionSelect{}, false
}

func optionAdvertises(opt acp.SessionConfigOptionSelect, value string) bool {
	if opt.Options.Ungrouped != nil {
		for _, o := range *opt.Options.Ungrouped {
			if string(o.Value) == value {
				return true
			}
		}
	}
	if opt.Options.Grouped != nil {
		for _, group := range *opt.Options.Grouped {
			for _, o := range group.Options {
				if string(o.Value) == value {
					return true
				}
			}
		}
	}
	return false
}

// modelOptions flattens the advertised values of one config option and
// reports the current value.
func modelOptions(options []acp.SessionConfigOption, id string) ([]ModelOption, string) {
	opt, ok := findConfigOption(options, id)
	if !ok {
		return nil, ""
	}
	current := string(opt.CurrentValue)
	var out []ModelOption
	add := func(o acp.SessionConfigSelectOption) {
		out = append(out, ModelOption{Value: string(o.Value), Name: o.Name, Default: string(o.Value) == current})
	}
	if opt.Options.Ungrouped != nil {
		for _, o := range *opt.Options.Ungrouped {
			add(o)
		}
	}
	if opt.Options.Grouped != nil {
		for _, group := range *opt.Options.Grouped {
			for _, o := range group.Options {
				add(o)
			}
		}
	}
	return out, current
}

func usageFromACP(usage *acp.Usage) *TurnUsage {
	if usage == nil {
		return nil
	}
	return &TurnUsage{
		InputTokens:   usage.InputTokens,
		OutputTokens:  usage.OutputTokens,
		ThoughtTokens: usage.ThoughtTokens,
		TotalTokens:   usage.TotalTokens,
		Source:        UsageSourceAgentReported,
	}
}

// --- active turn ----------------------------------------------------------

type activeTurn struct {
	emitMu     sync.Mutex
	limits     Limits
	exceeded   bool
	reapFailed bool
	id         string
	connID     uint64
	request    TurnRequest
	profile    Profile
	lease      Lease
	sink       Sink
	ctx        context.Context
	cancel     context.CancelFunc
	cancelCh   chan struct{}
	acceptedAt time.Time

	mu               sync.Mutex
	seq              uint64
	terminalSent     bool
	sinkBroken       bool
	cancelled        bool
	cancelSent       bool
	permissionClosed bool
	sessionID        acp.SessionId
	appliedModel     string
	advertised       []ModelOption
	currentModel     string
	agentVersion     string
	acpVersion       int
	mcpHTTP          bool
	mcpSSE           bool
	conn             *acp.ClientSideConnection
	cmd              *exec.Cmd
	stdin            io.WriteCloser
	stderr           *ringBuffer
	dirs             *attemptDirs
	redactedSecrets  []string
	pendingText      map[string]string
	redactionCarry   map[string]string
	waitDone         chan struct{}
	finished         chan TurnResult
	stopped          bool
}

func (t *activeTurn) emit(update TurnUpdate) bool {
	t.emitMu.Lock()
	defer t.emitMu.Unlock()
	t.mu.Lock()
	if t.terminalSent || t.sinkBroken {
		t.mu.Unlock()
		return false
	}
	if t.limits.MaxUpdates > 0 && t.seq >= uint64(t.limits.MaxUpdates) {
		t.exceeded = true
		t.mu.Unlock()
		t.requestCancel(slog.Default())
		return false
	}
	// Keep possible credential prefixes across semantic events without emitting
	// them later out of order. streamText suppresses the continuation if a later
	// delta completes a secret; otherwise it discards the old-position prefix.
	if update.Kind != UpdateText && update.Kind != UpdateReasoning {
		if t.redactionCarry == nil {
			t.redactionCarry = make(map[string]string)
		}
		for kind, pending := range t.pendingText {
			if pending != "" {
				t.redactionCarry[kind] += pending
			}
		}
		clear(t.pendingText)
	}
	if update.Kind == UpdateText || update.Kind == UpdateReasoning {
		update.Text = t.streamText(update.Kind, update.Text)
		if update.Text == "" {
			t.mu.Unlock()
			return true
		}
	}
	t.scrubUpdate(&update)
	t.seq++
	update.Seq = t.seq
	update.TurnID = t.id
	t.mu.Unlock()
	if err := t.sink.Update(update); err != nil {
		t.markSinkBroken()
		return false
	}
	return true
}

type redactedError struct {
	message string
	cause   error
}

func (e redactedError) Error() string { return e.message }
func (e redactedError) Unwrap() error { return e.cause }
func (t *activeTurn) safeError(err error) error {
	msg := err.Error()
	t.scrub(&msg)
	return redactedError{msg, err}
}
func (t *activeTurn) scrub(fields ...*string) {
	for _, p := range fields {
		for _, secret := range t.redactedSecrets {
			if secret != "" {
				*p = strings.ReplaceAll(*p, secret, "******")
			}
		}
	}
}

// Keep a possible credential prefix private until the next delta resolves it.
func (t *activeTurn) streamText(kind, delta string) string {
	if len(t.redactedSecrets) == 0 {
		return delta
	}
	if t.pendingText == nil {
		t.pendingText = make(map[string]string)
	}
	if carry := t.redactionCarry[kind]; carry != "" {
		delete(t.redactionCarry, kind)
		combined := carry + delta
		fullEnd := 0
		stillPrefix := false
		for _, secret := range t.redactedSecrets {
			if !strings.HasPrefix(secret, carry) {
				continue
			}
			needed := len(secret) - len(carry)
			if len(combined) < len(secret) && strings.HasPrefix(secret, combined) {
				stillPrefix = true
			}
			if len(delta) >= needed && delta[:needed] == secret[len(carry):] {
				fullEnd = max(fullEnd, needed)
			}
		}
		if stillPrefix {
			t.redactionCarry[kind] = combined
			return ""
		}
		if fullEnd > 0 {
			delta = delta[fullEnd:]
		}
		// A disproven prefix is discarded at its original event position.
	}
	text := t.pendingText[kind] + delta
	t.scrub(&text)
	n := 0
	for _, secret := range t.redactedSecrets {
		for size := min(len(secret)-1, len(text)); size > n; size-- {
			if strings.HasSuffix(text, secret[:size]) {
				n = size
				break
			}
		}
	}
	t.pendingText[kind] = text[len(text)-n:]
	return text[:len(text)-n]
}

func (t *activeTurn) scrubUpdate(u *TurnUpdate) {
	t.scrub(&u.Text)
	if v := u.Tool; v != nil {
		t.scrub(&v.ToolCallID, &v.Title, &v.Kind, &v.Status)
	}
	if v := u.Permission; v != nil {
		t.scrub(&v.ToolCallID, &v.Title, &v.Kind, &v.Reason)
	}
	if v := u.Diagnostic; v != nil {
		t.scrub(&v.Message)
	}
}
func (t *activeTurn) emitDiagnostic(code, message string) {
	t.emit(TurnUpdate{Kind: UpdateDiagnostic, Diagnostic: &DiagnosticEvent{Code: code, Message: message}})
}

func (t *activeTurn) finish(result TurnResult) {
	t.emitMu.Lock()
	defer t.emitMu.Unlock()
	t.mu.Lock()
	if t.terminalSent {
		t.mu.Unlock()
		return
	}
	for _, kind := range []string{UpdateText, UpdateReasoning} {
		if text := t.pendingText[kind]; text != "" && !t.sinkBroken {
			// A stream can end while holding a suffix that might be the start of
			// a credential. Never flush that unresolved suffix to the client.
			for _, secret := range t.redactedSecrets {
				for size := min(len(secret)-1, len(text)); size > 0; size-- {
					if strings.HasSuffix(text, secret[:size]) {
						text = text[:len(text)-size] + "******"
						break
					}
				}
			}
			if t.limits.MaxUpdates > 0 && t.seq >= uint64(t.limits.MaxUpdates) {
				t.exceeded = true
				break
			}
			t.seq++
			update := TurnUpdate{TurnID: t.id, Seq: t.seq, Kind: kind, Text: text}
			t.mu.Unlock()
			err := t.sink.Update(update)
			t.mu.Lock()
			if err != nil {
				t.sinkBroken = true
			}
		}
	}
	if t.exceeded {
		result.Outcome = OutcomeFailure
		result.Failure = &TurnError{Code: "update_limit", Message: "agent exceeded update limit"}
	}
	if t.reapFailed {
		result.Outcome = OutcomeFailure
		result.Failure = &TurnError{Code: "reap_timeout", Message: ErrReapTimeout.Error()}
	}
	t.scrub(&result.SessionID, &result.StopReason, &result.ModelOption)
	if result.Failure != nil {
		t.scrub(&result.Failure.Message)
	}
	t.terminalSent = true
	t.seq++
	result.Seq = t.seq
	if result.TurnID == "" {
		result.TurnID = t.id
	}
	broken := t.sinkBroken
	t.mu.Unlock()
	if !broken {
		_ = t.sink.Terminal(result)
	}
	select {
	case t.finished <- result:
	default:
	}
}

func (t *activeTurn) markSinkBroken() {
	t.mu.Lock()
	already := t.sinkBroken
	t.sinkBroken = true
	t.mu.Unlock()
	if !already {
		t.requestCancel(slog.Default())
	}
}

func (t *activeTurn) cancelRequestedNow() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cancelled
}

func (t *activeTurn) cancelRequested() bool { return t.cancelRequestedNow() }

// requestCancel sends ACP session/cancel exactly once and fences new
// permission callbacks. Subsequent calls are no-ops.
func (t *activeTurn) requestCancel(log *slog.Logger) {
	t.mu.Lock()
	if t.cancelled {
		t.mu.Unlock()
		return
	}
	t.cancelled = true
	t.permissionClosed = true
	close(t.cancelCh)
	send := !t.cancelSent && t.conn != nil && t.sessionID != ""
	if send {
		t.cancelSent = true
	}
	conn := t.conn
	sessionID := t.sessionID
	t.mu.Unlock()
	go func() {
		select {
		case <-t.ctx.Done():
		case <-time.After(t.limits.CancelGrace):
		}
		t.mu.Lock()
		done := t.stopped
		t.mu.Unlock()
		if !done {
			t.cancel()
			t.killProcessGroup()
		}
	}()
	if send {
		go func() {
			cancelCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := conn.Cancel(cancelCtx, acp.CancelNotification{SessionId: sessionID}); err != nil {
				log.Warn("acprunner session/cancel failed", "turn", t.id)
			}
		}()
	}
}

func (t *activeTurn) closeStdin() {
	t.mu.Lock()
	stdin := t.stdin
	t.stdin = nil
	t.mu.Unlock()
	if stdin != nil {
		_ = stdin.Close()
	}
}

// stopProcessGroup asks the agent to exit (stdin is already closed), then
// escalates: SIGINT to the group, then SIGKILL. Wait is bounded; a process
// that cannot be reaped in time is reported instead of hanging the runner.
func (t *activeTurn) stopProcessGroup(timeout time.Duration) {
	t.mu.Lock()
	if t.stopped || t.cmd == nil {
		t.stopped = true
		t.mu.Unlock()
		return
	}
	t.stopped = true
	cmd := t.cmd
	waitDone := t.waitDone
	t.mu.Unlock()
	select {
	case <-waitDone:
		killProcessGroup(cmd)
		return
	case <-time.After(timeout):
	}
	interruptProcessGroup(cmd)
	select {
	case <-waitDone:
		killProcessGroup(cmd)
		return
	case <-time.After(timeout):
	}
	killProcessGroup(cmd)
	select {
	case <-waitDone:
	case <-time.After(timeout):
		t.mu.Lock()
		t.reapFailed = true
		t.mu.Unlock()
		t.emitDiagnostic("reap_timeout", ErrReapTimeout.Error())
	}
}

func (t *activeTurn) killProcessGroup() {
	t.mu.Lock()
	cmd := t.cmd
	t.mu.Unlock()
	if cmd != nil {
		killProcessGroup(cmd)
	}
}

func (t *activeTurn) diagnosticsSuffix() string {
	t.mu.Lock()
	stderr := t.stderr
	t.mu.Unlock()
	if stderr == nil {
		return ""
	}
	raw := stderr.String()
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	lines := 0
	for _, line := range strings.Split(raw, "\n") {
		if strings.TrimSpace(line) != "" {
			lines++
		}
	}
	return fmt.Sprintf("\nagent stderr: %d bytes across %d non-empty lines; content omitted", len(raw), lines)
}

// --- ACP client -----------------------------------------------------------

type gatedReader struct {
	io.Reader
	ready <-chan struct{}
}

func (r gatedReader) Read(p []byte) (int, error) {
	<-r.ready
	return r.Reader.Read(p)
}

// agentClient is the ACP client the runner presents to the agent. It grants no
// filesystem or terminal capability and answers permission prompts from the
// profile's narrow policy.
type agentClient struct {
	manager *Manager
	turn    *activeTurn
}

var _ acp.Client = (*agentClient)(nil)

func (c *agentClient) RequestPermission(ctx context.Context, req acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	turn := c.turn
	turn.mu.Lock()
	closed := turn.permissionClosed
	turn.mu.Unlock()
	title := derefString(req.ToolCall.Title)
	cancel := func(reason string) (acp.RequestPermissionResponse, error) {
		turn.emit(TurnUpdate{Kind: UpdatePermission, Permission: &PermissionEvent{
			ToolCallID: string(req.ToolCall.ToolCallId),
			Title:      title,
			Kind:       derefKind(req.ToolCall.Kind),
			Decision:   "cancelled",
			Mode:       permissionMode(turn.request),
			Reason:     reason,
		}})
		return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
	}
	if closed {
		return cancel("turn cancelled")
	}
	decisionCh := make(chan PermissionDecision, 1)
	go func() {
		decision, err := c.decide(ctx, req)
		if err != nil {
			decision = PermissionDecision{Allow: false, Reason: err.Error()}
		}
		decisionCh <- decision
	}()
	select {
	case <-ctx.Done():
		return cancel("permission callback cancelled")
	case <-turn.cancelCh:
		return cancel("turn cancelled")
	case decision := <-decisionCh:
		// Prefer cancellation even if both the policy result and cancel signal
		// became ready in the same select turn.
		select {
		case <-ctx.Done():
			return cancel("permission callback cancelled")
		case <-turn.cancelCh:
			return cancel("turn cancelled")
		default:
		}
		event := &PermissionEvent{
			ToolCallID: string(req.ToolCall.ToolCallId),
			Title:      title,
			Kind:       derefKind(req.ToolCall.Kind),
			Mode:       permissionMode(turn.request),
			Reason:     decision.Reason,
		}
		if decision.Allow {
			response, allowed := allowOnceOption(req.Options)
			if allowed {
				event.Decision = "allowed"
			} else {
				event.Decision = "denied"
				event.Reason = "agent offered no allow_once permission option"
			}
			turn.emit(TurnUpdate{Kind: UpdatePermission, Permission: event})
			select {
			case <-ctx.Done():
				return cancel("permission callback cancelled")
			case <-turn.cancelCh:
				return cancel("turn cancelled")
			default:
			}
			return response, nil
		}
		event.Decision = "denied"
		turn.emit(TurnUpdate{Kind: UpdatePermission, Permission: event})
		return denyOnce(req.Options)
	}
}

func (c *agentClient) decide(ctx context.Context, req acp.RequestPermissionRequest) (PermissionDecision, error) {
	mode := permissionMode(c.turn.request)
	if mode != PermissionWorkspaceRead {
		return PermissionDecision{Allow: false, Reason: "permission mode denies all agent tool calls"}, nil
	}
	if derefKind(req.ToolCall.Kind) != "read" || len(req.ToolCall.Locations) == 0 || req.ToolCall.RawInput != nil || len(req.ToolCall.Content) > 0 {
		return PermissionDecision{Allow: false, Reason: "only read-only tools are permitted"}, nil
	}
	workspace := c.turn.dirs.Workspace
	for _, loc := range req.ToolCall.Locations {
		if !pathWithin(workspace, loc.Path) {
			return PermissionDecision{Allow: false, Reason: "read is outside the private workspace"}, nil
		}
	}
	if c.manager.policy != nil {
		policyCtx, cancel := context.WithTimeout(ctx, c.manager.limits.PermissionTimeout)
		defer cancel()
		return c.manager.policy(policyCtx, PermissionContext{
			Mode:      mode,
			ToolCall:  req.ToolCall,
			Options:   req.Options,
			Workspace: c.turn.dirs.Workspace,
		})
	}
	return PermissionDecision{Allow: true, Reason: "read-only tool inside the private workspace"}, nil
}

func (c *agentClient) SessionUpdate(_ context.Context, n acp.SessionNotification) error {
	u := n.Update
	turn := c.turn
	switch {
	case u.AgentMessageChunk != nil:
		if u.AgentMessageChunk.Content.Text != nil {
			turn.emit(TurnUpdate{Kind: UpdateText, Text: u.AgentMessageChunk.Content.Text.Text})
		}
	case u.AgentThoughtChunk != nil:
		if c.turn.profile.PromptCaps.PublicReasoning && u.AgentThoughtChunk.Content.Text != nil {
			turn.emit(TurnUpdate{Kind: UpdateReasoning, Text: u.AgentThoughtChunk.Content.Text.Text})
		}
	case u.ToolCall != nil:
		turn.emit(TurnUpdate{Kind: UpdateTool, Tool: &ToolDiagnostic{
			ToolCallID: string(u.ToolCall.ToolCallId),
			Title:      u.ToolCall.Title,
			Kind:       string(u.ToolCall.Kind),
			Status:     string(u.ToolCall.Status),
		}})
	case u.ToolCallUpdate != nil:
		turn.emit(TurnUpdate{Kind: UpdateTool, Tool: &ToolDiagnostic{
			ToolCallID: string(u.ToolCallUpdate.ToolCallId),
			Title:      derefString(u.ToolCallUpdate.Title),
			Kind:       derefKind(u.ToolCallUpdate.Kind),
			Status:     derefStatus(u.ToolCallUpdate.Status),
		}})
	case u.UsageUpdate != nil:
		// Context-window usage is diagnostic, not billable token usage.
		turn.emit(TurnUpdate{Kind: UpdateUsage, Usage: &TurnUsage{TotalTokens: u.UsageUpdate.Used, Source: UsageSourceAgentContext}})
	case u.AvailableCommandsUpdate != nil:
		turn.emitDiagnostic("agent_commands", "agent advertised available commands")
	case u.CurrentModeUpdate != nil:
		turn.emitDiagnostic("agent_mode", "agent reported a mode change")
	case u.Plan != nil:
		turn.emitDiagnostic("agent_plan", "agent reported a plan update")
	default:
		turn.emitDiagnostic("agent_update_unmapped", "agent sent an unmapped session update")
	}
	return nil
}

// The runner advertises no filesystem or terminal capability. A misbehaving
// agent that calls anyway gets a typed method-not-found error and a diagnostic,
// never a file.
func (c *agentClient) ReadTextFile(context.Context, acp.ReadTextFileRequest) (acp.ReadTextFileResponse, error) {
	return acp.ReadTextFileResponse{}, c.denyCapability("fs/read_text_file")
}

func (c *agentClient) WriteTextFile(context.Context, acp.WriteTextFileRequest) (acp.WriteTextFileResponse, error) {
	return acp.WriteTextFileResponse{}, c.denyCapability("fs/write_text_file")
}

func (c *agentClient) CreateTerminal(context.Context, acp.CreateTerminalRequest) (acp.CreateTerminalResponse, error) {
	return acp.CreateTerminalResponse{}, c.denyCapability("terminal/create")
}

func (c *agentClient) KillTerminal(context.Context, acp.KillTerminalRequest) (acp.KillTerminalResponse, error) {
	return acp.KillTerminalResponse{}, c.denyCapability("terminal/kill")
}

func (c *agentClient) TerminalOutput(context.Context, acp.TerminalOutputRequest) (acp.TerminalOutputResponse, error) {
	return acp.TerminalOutputResponse{}, c.denyCapability("terminal/output")
}

func (c *agentClient) ReleaseTerminal(context.Context, acp.ReleaseTerminalRequest) (acp.ReleaseTerminalResponse, error) {
	return acp.ReleaseTerminalResponse{}, c.denyCapability("terminal/release")
}

func (c *agentClient) WaitForTerminalExit(context.Context, acp.WaitForTerminalExitRequest) (acp.WaitForTerminalExitResponse, error) {
	return acp.WaitForTerminalExitResponse{}, c.denyCapability("terminal/wait_for_exit")
}

func (c *agentClient) denyCapability(method string) error {
	c.turn.emitDiagnostic("capability_denied", "agent called "+method+", which the runner does not advertise")
	return &acp.RequestError{Code: -32601, Message: "acprunner: client does not advertise " + method}
}

// --- small helpers --------------------------------------------------------

func permissionMode(req TurnRequest) string {
	if req.PermissionMode == "" {
		return PermissionDeny
	}
	return req.PermissionMode
}

func allowOnce(options []acp.PermissionOption) (acp.RequestPermissionResponse, error) {
	response, _ := allowOnceOption(options)
	return response, nil
}

func allowOnceOption(options []acp.PermissionOption) (acp.RequestPermissionResponse, bool) {
	for _, opt := range options {
		if opt.Kind == acp.PermissionOptionKindAllowOnce {
			return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeSelected(opt.OptionId)}, true
		}
	}
	response, _ := denyOnce(options)
	return response, false
}

func denyOnce(options []acp.PermissionOption) (acp.RequestPermissionResponse, error) {
	for _, opt := range options {
		if opt.Kind == acp.PermissionOptionKindRejectOnce || opt.Kind == acp.PermissionOptionKindRejectAlways {
			return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeSelected(opt.OptionId)}, nil
		}
	}
	return acp.RequestPermissionResponse{Outcome: acp.NewRequestPermissionOutcomeCancelled()}, nil
}

func pathWithin(root, path string) bool {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return false
	}
	// The workspace root is often reached through a symlink (/var, /tmp on
	// macOS); compare resolved paths so an in-workspace read is not denied.
	absRoot, err = filepath.EvalSymlinks(absRoot)
	if err != nil {
		return false
	}
	if path == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	resolved, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		if _, statErr := os.Lstat(absPath); !errors.Is(statErr, os.ErrNotExist) {
			return false
		}
		parent, err := filepath.EvalSymlinks(filepath.Dir(absPath))
		if err != nil {
			return false
		}
		resolved = filepath.Join(parent, filepath.Base(absPath))
	}
	absPath = resolved
	rel, err := filepath.Rel(absRoot, absPath)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func derefStatus(v *acp.ToolCallStatus) string {
	if v == nil {
		return ""
	}
	return string(*v)
}

func derefKind(v *acp.ToolKind) string {
	if v == nil {
		return ""
	}
	return string(*v)
}

func derefString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func randomHex(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("acprunner: generate attempt id: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

func zero(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

// ringBuffer keeps a bounded tail of agent diagnostics.
type ringBuffer struct {
	mu    sync.Mutex
	buf   []byte
	limit int
}

func newRingBuffer(limit int) *ringBuffer { return &ringBuffer{limit: limit} }

func (r *ringBuffer) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = append(r.buf, p...)
	if len(r.buf) > r.limit {
		r.buf = r.buf[len(r.buf)-r.limit:]
	}
	return len(p), nil
}

func (r *ringBuffer) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return string(r.buf)
}

// CancelConn cancels every turn owned by one RPC connection. A broken
// connection ends its turns; it never lets them keep running.
func (m *Manager) CancelConn(ctx context.Context, connID uint64) []string {
	m.mu.Lock()
	var turns []*activeTurn
	for _, t := range m.turns {
		if t.connID == connID {
			turns = append(turns, t)
		}
	}
	m.mu.Unlock()
	ids, _ := m.cancelAttempts(ctx, turns)
	return ids
}

// Probe creates a disposable session and reports the exact advertised model
// options. It never prompts unless the caller asked for an authentication
// test, and it always reaps the process and erases the workspace.
func (m *Manager) Probe(ctx context.Context, connID uint64, req ProbeRequest) (*ProbeResult, error) {
	profile, ok := m.profiles[req.ProfileID]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrTurnProfile, req.ProfileID)
	}
	if len(req.Images) > 0 && !profile.PromptCaps.Image {
		return nil, fmt.Errorf("%w: images are not negotiated for profile %q", ErrTurnPromptCaps, profile.ID)
	}
	if len(req.Prompt) > m.limits.MaxPromptBytes {
		return nil, fmt.Errorf("%w: prompt exceeds %d bytes", ErrTurnPromptCaps, m.limits.MaxPromptBytes)
	}
	if err := validatePermission(profile, req.PermissionMode); err != nil {
		return nil, err
	}
	// A credentialed probe must actually inject the staged or bound secret
	// into the agent process. A profile without a credential environment can
	// never verify authentication: its probe would run anonymously and
	// "succeed" regardless of the secret, so fail closed before a process
	// starts.
	if req.CredentialVersion > 0 && profile.CredentialEnv == "" {
		return nil, fmt.Errorf("%w: profile %q declares no credentialEnv, so a credentialed probe cannot inject the secret it is meant to verify", ErrUnsupportedAuth, profile.ID)
	}
	registered := false
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, ErrTurnShuttingDown
	}
	if len(m.turns) >= m.limits.MaxConcurrent {
		m.mu.Unlock()
		return nil, ErrTurnLimit
	}
	defer func() {
		if !registered {
			m.mu.Unlock()
		}
	}()
	suffix, err := randomHex(8)
	if err != nil {
		return nil, err
	}
	var lease Lease
	if req.CredentialVersion > 0 {
		if strings.TrimSpace(req.InstanceID) == "" {
			return nil, fmt.Errorf("%w: instance id is required with a credential version", ErrCredentialStore)
		}
		leaseReq := LeaseRequest{
			InstanceID: req.InstanceID,
			Version:    req.CredentialVersion,
			ProfileID:  profile.ID,
			Owner:      "probe-" + suffix,
			TTL:        m.limits.LeaseTTL,
		}
		var acquired Lease
		var err error
		if req.StageID != "" {
			// A staged probe verifies a not-yet-bound secret before the
			// gateway commits its graph reference. It requires the exact
			// stage identity and leaves the version staged.
			acquired, err = m.creds.AcquireStagedLease(leaseReq, req.StageID)
		} else {
			acquired, err = m.creds.AcquireLease(leaseReq)
		}
		if err != nil {
			return nil, err
		}
		lease = acquired
		// Re-verify the provider-specific auth model at probe time: the
		// version was staged against this profile's supported methods, but the
		// runner's profile inventory may have been reconfigured since. A probe
		// must never inject a secret through an auth method the profile no
		// longer supports.
		if _, info, secretErr := m.creds.Secret(lease.ID); secretErr != nil {
			m.creds.ReleaseLease(lease.ID)
			return nil, secretErr
		} else if !contains(profile.AuthMethods, info.AuthMethod) {
			m.creds.ReleaseLease(lease.ID)
			return nil, fmt.Errorf("%w: credential version %d of %q was staged with auth method %q, which profile %q no longer supports", ErrUnsupportedAuth, req.CredentialVersion, req.InstanceID, info.AuthMethod, profile.ID)
		}
	}
	turn := &activeTurn{
		limits:   m.limits,
		id:       "probe-" + suffix,
		connID:   connID,
		profile:  profile,
		lease:    lease,
		sink:     discardSink{},
		cancelCh: make(chan struct{}),
		finished: make(chan TurnResult, 1),
		request: TurnRequest{
			TurnID:            "probe-" + suffix,
			InstanceID:        req.InstanceID,
			CredentialVersion: req.CredentialVersion,
			ProfileID:         profile.ID,
			ModelOption:       req.ModelOption,
			Prompt:            req.Prompt,
			Images:            req.Images,
			PermissionMode:    req.PermissionMode,
			MCP:               req.MCP,
		},
	}
	turn.ctx, turn.cancel = context.WithTimeout(ctx, m.limits.TurnTimeout)
	m.turns[turn.id] = turn
	m.wg.Add(1)
	registered = true
	m.mu.Unlock()
	defer func() { m.finishTurn(turn, TurnResult{TurnID: turn.id}); m.wg.Done() }()
	defer turn.cancel()

	start, err := m.prepare(turn.ctx, turn)
	if err != nil {
		// Cleanup is bounded and must not leave the process or workspace.
		turn.closeStdin()
		turn.stopProcessGroup(m.limits.KillTimeout)
		if turn.dirs != nil && !turn.reapFailed {
			_ = os.RemoveAll(turn.dirs.Root)
		}
		if turn.reapFailed {
			return nil, ErrReapTimeout
		}
		return nil, turn.safeError(err)
	}
	turn.mu.Lock()
	turn.sessionID = acp.SessionId(start.SessionID)
	turn.mu.Unlock()
	result := &ProbeResult{
		ProfileID:          profile.ID,
		InstanceID:         req.InstanceID,
		CredentialVersion:  req.CredentialVersion,
		ACPProtocolVersion: start.ACPProtocolVersion,
		MCPHTTP:            turn.mcpHTTP,
		MCPSse:             turn.mcpSSE,
		AuthMethods:        append([]string(nil), profile.AuthMethods...),
		ModelConfigID:      profile.ModelConfigID,
		ModelOptions:       turn.advertised,
		CurrentModelOption: turn.currentModel,
		AppliedModelOption: start.AppliedModelOption,
		NegotiatedMCP:      start.NegotiatedMCP,
	}
	turn.mu.Lock()
	result.AgentVersion = turn.agentVersion
	turn.mu.Unlock()

	if req.Prompt != "" {
		blocks, blockErr := promptBlocks(turn.request)
		if blockErr != nil {
			m.cleanup(turn)
			return nil, blockErr
		}
		resp, promptErr := turn.conn.Prompt(turn.ctx, acp.PromptRequest{SessionId: acp.SessionId(start.SessionID), Prompt: blocks})
		probe := &ProbePrompt{StopReason: string(resp.StopReason), Usage: usageFromACP(resp.Usage)}
		switch {
		case promptErr != nil:
			probe.Outcome = OutcomeFailure
			probe.Error = &TurnError{Code: "agent_prompt_failed", Message: promptErr.Error()}
		case resp.StopReason == acp.StopReasonEndTurn:
			probe.Outcome = OutcomeSuccess
		case resp.StopReason == acp.StopReasonRefusal:
			// A probe is a verification generation (authentication test or
			// exact model selection): a refusal proves nothing, and a
			// vendor-rejected credential often surfaces exactly this way,
			// so refusal must never count as verification success. Consumer
			// turns keep mapping refusal to a successful stop.
			probe.Outcome = OutcomeFailure
			probe.Error = &TurnError{Code: "agent_refused", Message: "the agent refused the probe prompt; refusal is not authentication or selection proof"}
		case resp.StopReason == acp.StopReasonMaxTokens, resp.StopReason == acp.StopReasonMaxTurnRequests:
			probe.Outcome = OutcomeIncomplete
		case resp.StopReason == acp.StopReasonCancelled:
			probe.Outcome = OutcomeCancelled
		default:
			probe.Outcome = OutcomeFailure
			probe.Error = &TurnError{Code: "agent_stop_unsupported", Message: fmt.Sprintf("unsupported stop reason %q", resp.StopReason)}
		}
		result.Prompt = probe
	}
	m.cleanup(turn)
	if turn.reapFailed {
		return nil, ErrReapTimeout
	}
	if req.StageID != "" && result.Prompt != nil && result.Prompt.Outcome == OutcomeSuccess {
		if err := m.creds.protectProbedStage(lease.ID, req.StageID); err != nil {
			return nil, err
		}
		result.StageProtected = true
	}
	turn.scrub(&result.AgentVersion, &result.CurrentModelOption, &result.AppliedModelOption)
	for i := range result.ModelOptions {
		turn.scrub(&result.ModelOptions[i].Name, &result.ModelOptions[i].Value)
	}
	if result.Prompt != nil {
		turn.scrub(&result.Prompt.StopReason)
		if result.Prompt.Error != nil {
			turn.scrub(&result.Prompt.Error.Message)
		}
	}
	return result, nil
}

// discardSink absorbs probe updates.
type discardSink struct{}

func (discardSink) Update(TurnUpdate) error   { return nil }
func (discardSink) Terminal(TurnResult) error { return nil }
