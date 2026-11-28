//go:build e2e

// Package acpqualification_test is the OpenCode ACP qualification harness (M1,
// stories 1A-1C). It launches a pinned OpenCode release as a real ACP agent
// over stdio, points its model catalog at a local recording provider, and
// records every upstream generation request so model selection, MCP
// negotiation and output-token caps can be checked against evidence captured
// outside the agent.
//
// The suite is opt-in: set ACP_QUAL_OPENCODE_BIN to the pinned agent binary
// (see testdata/opencode-profile.json for the expected digest) and select the
// test by name. Selecting a test without that variable fails; running the
// package without selecting a test skips, so `go test -tags=e2e ./...` stays
// green on hosts without the artifact.
package acpqualification_test

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"
)

// ----------------------------------------------------------------------------
// Pinned profile
// ----------------------------------------------------------------------------

// profile is the pinned qualification profile loaded from
// testdata/opencode-profile.json. It records the exact artifact, launch argv,
// advertised offers and MCP transport policy that the harness verifies.
type profile struct {
	ID                 string           `json:"id"`
	Version            string           `json:"version"`
	ACPProtocolVersion int              `json:"acpProtocolVersion"`
	ACPClient          profileComponent `json:"acpClient"`
	ProviderPackage    string           `json:"providerPackage"`
	Launch             profileLaunch    `json:"launch"`
	Artifacts          map[string]profileArtifact
	Offers             []profileOffer `json:"offers"`
	MCP                profileMCP     `json:"mcp"`
}

type profileComponent struct {
	Module  string `json:"module"`
	Version string `json:"version"`
}

type profileLaunch struct {
	Args []string `json:"args"`
}

// profileArtifact pins one downloadable agent build.
type profileArtifact struct {
	URL           string `json:"url"`
	Archive       string `json:"archive"`
	ArchiveSHA256 string `json:"archiveSha256"`
	BinarySHA256  string `json:"binarySha256"`
	Platform      string `json:"platform"`
	Libc          string `json:"libc"`
	Interpreter   string `json:"interpreter"`
	Role          string `json:"role"`
}

// profileOffer is one model option the agent advertises during qualification.
type profileOffer struct {
	Provider    string `json:"provider"`
	Model       string `json:"model"`
	Default     bool   `json:"default"`
	OutputLimit int    `json:"outputLimit"`
}

// profileMCP is the MCP transport policy the harness advertises. SSE is
// excluded by design: only administrator-vetted HTTP MCP servers qualify.
type profileMCP struct {
	Transports []string `json:"transports"`
}

const (
	profilePath = "testdata/opencode-profile.json"

	// envAgentBin is the opt-in switch: the pinned agent binary to launch.
	envAgentBin = "ACP_QUAL_OPENCODE_BIN"
	// envArtifact selects the pinned artifact entry (default: host platform).
	envArtifact = "ACP_QUAL_OPENCODE_ARTIFACT"
	// envEvidenceDir, when set, receives redacted captures for the story record.
	envEvidenceDir = "ACP_QUAL_EVIDENCE_DIR"

	// qualificationKey is the fake upstream credential the recording provider
	// expects. It is not a real account secret.
	qualificationKey = "qualification-recording-key"
)

func loadProfile(t *testing.T) profile {
	t.Helper()
	raw, err := os.ReadFile(profilePath)
	if err != nil {
		t.Fatalf("read pinned profile: %v", err)
	}
	var p profile
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("decode pinned profile: %v", err)
	}
	if p.Version == "" || p.ACPProtocolVersion == 0 || len(p.Offers) < 2 {
		t.Fatalf("incomplete pinned profile: %+v", p)
	}
	return p
}

// requireAgent resolves the opt-in artifact and verifies its digest before any
// process is started. A missing variable or a digest mismatch is a hard
// failure, never a skip: the test was explicitly selected.
func requireAgent(t *testing.T, p profile) (binary, artifactKey string, artifact profileArtifact) {
	t.Helper()
	binary = os.Getenv(envAgentBin)
	if binary == "" {
		t.Skipf("opt-in infrastructure absent: set %s to the pinned OpenCode %s binary (artifact digests in %s)", envAgentBin, p.Version, profilePath)
	}
	key := os.Getenv(envArtifact)
	if key == "" {
		key = runtime.GOOS + "/" + runtime.GOARCH
	}
	found, ok := p.Artifacts[key]
	if !ok {
		keys := make([]string, 0, len(p.Artifacts))
		for k := range p.Artifacts {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		t.Fatalf("artifact %q is not pinned (pinned: %v)", key, keys)
	}
	got, err := fileSHA256(binary)
	if err != nil {
		t.Fatalf("hash agent binary: %v", err)
	}
	if got != found.BinarySHA256 {
		t.Fatalf("agent binary digest mismatch for %s: got %s want %s (pinned %s)", key, got, found.BinarySHA256, found.Archive)
	}
	t.Logf("pinned artifact %s: binary %s sha256=%s archive sha256=%s libc=%s", key, binary, got, found.ArchiveSHA256, found.Libc)
	return binary, key, found
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ----------------------------------------------------------------------------
// Isolated launch environment
// ----------------------------------------------------------------------------

// envDir is one private attempt environment: fresh HOME, all four XDG
// directories, a private database, a private workspace and a private temp
// directory. Nothing from the host user configuration is inherited.
type envDir struct {
	Root      string
	Home      string
	Config    string
	Data      string
	Cache     string
	State     string
	DB        string
	Workspace string
	Temp      string
}

func newEnvDir(t *testing.T) *envDir {
	t.Helper()
	root := t.TempDir()
	if os.Getenv("ACP_QUAL_KEEP_ENV") != "" {
		keep, err := os.MkdirTemp("", "acpqual-env-")
		if err != nil {
			t.Fatalf("create kept env dir: %v", err)
		}
		root = keep
		t.Logf("kept environment: %s", root)
	}
	e := &envDir{
		Root:      root,
		Home:      filepath.Join(root, "home"),
		Config:    filepath.Join(root, "xdg-config"),
		Data:      filepath.Join(root, "xdg-data"),
		Cache:     filepath.Join(root, "xdg-cache"),
		State:     filepath.Join(root, "xdg-state"),
		DB:        filepath.Join(root, "db"),
		Workspace: filepath.Join(root, "workspace"),
		Temp:      filepath.Join(root, "tmp"),
	}
	for _, dir := range []string{e.Home, e.Config, e.Data, e.Cache, e.State, e.DB, e.Workspace, e.Temp, filepath.Join(e.Config, "opencode")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("create isolated directory %s: %v", dir, err)
		}
	}
	if err := os.WriteFile(filepath.Join(e.Workspace, "note.txt"), []byte("qualification workspace note\n"), 0o600); err != nil {
		t.Fatalf("seed workspace: %v", err)
	}
	return e
}

// environ returns the minimal environment for one attempt. Provider keys from
// the host are intentionally absent.
func (e *envDir) environ(baseURL, apiKey string) []string {
	return []string{
		"PATH=/usr/bin:/bin:/usr/sbin:/sbin",
		"HOME=" + e.Home,
		"XDG_CONFIG_HOME=" + e.Config,
		"XDG_DATA_HOME=" + e.Data,
		"XDG_CACHE_HOME=" + e.Cache,
		"XDG_STATE_HOME=" + e.State,
		"XDG_RUNTIME_DIR=" + e.Temp,
		"OPENCODE_DB=" + filepath.Join(e.DB, "opencode.db"),
		"TMPDIR=" + e.Temp,
		"LANG=C.UTF-8",
		"QC_PROVIDER_BASE_URL=" + baseURL,
		"QC_PROVIDER_API_KEY=" + apiKey,
	}
}

// configSpec is the generated per-attempt OpenCode configuration. Every
// attempt regenerates it, so a cap can differ between attempts without
// touching any other input.
type configSpec struct {
	ProviderID      string
	ProviderPackage string
	BaseURL         string
	APIKey          string
	DefaultOffer    string // "<provider>/<model>"
	Offers          []profileOffer
}

// writeConfig renders the per-attempt opencode.json in the isolated config
// directory and returns its path. The host provider is a bundled
// OpenAI-compatible package so no runtime package install is required; the
// model limit is the only knob that varies between attempts.
func (c configSpec) writeConfig(t *testing.T, e *envDir) string {
	t.Helper()
	models := map[string]any{}
	for _, offer := range c.Offers {
		models[offer.Model] = map[string]any{
			"name":      offer.Model,
			"tool_call": true,
			"limit": map[string]any{
				"context": 200000,
				"output":  offer.OutputLimit,
			},
		}
	}
	provider := map[string]any{
		"name":    "Qualification Recording Provider",
		"options": map[string]any{"baseURL": c.BaseURL, "apiKey": c.APIKey},
		"models":  models,
	}
	if c.ProviderPackage != "" {
		provider["npm"] = c.ProviderPackage
	}
	doc := map[string]any{
		"$schema":     "https://opencode.ai/config.json",
		"provider":    map[string]any{c.ProviderID: provider},
		"model":       c.DefaultOffer,
		"small_model": c.DefaultOffer,
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatalf("render config: %v", err)
	}
	path := filepath.Join(e.Config, "opencode", "opencode.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

// sanitizedConfig is the redacted form recorded as evidence.
func (c configSpec) sanitizedConfig() string {
	redacted := c
	redacted.APIKey = "******"
	raw, _ := json.Marshal(redacted)
	return string(raw)
}

// ----------------------------------------------------------------------------
// Agent process
// ----------------------------------------------------------------------------

// ringWriter keeps a bounded tail of agent stderr so diagnostics never grow
// without limit.
type ringWriter struct {
	mu    sync.Mutex
	limit int
	buf   []byte
}

func (w *ringWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.limit == 0 {
		w.limit = 256 << 10
	}
	w.buf = append(w.buf, p...)
	if len(w.buf) > w.limit {
		w.buf = w.buf[len(w.buf)-w.limit:]
	}
	return len(p), nil
}

func (w *ringWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return string(w.buf)
}

// agent is one running pinned OpenCode ACP process plus its private
// environment.
type agent struct {
	profile  profile
	binary   string
	env      *envDir
	cmd      *exec.Cmd
	conn     *acp.ClientSideConnection
	client   *qualClient
	stderr   *ringWriter
	initResp acp.InitializeResponse
	closed   bool
}

func startAgent(t *testing.T, ctx context.Context, p profile, binary string, e *envDir, cfg configSpec, mcpServers []acp.McpServer) *agent {
	t.Helper()
	cfg.writeConfig(t, e)

	args := make([]string, 0, len(p.Launch.Args))
	for _, a := range p.Launch.Args {
		args = append(args, strings.ReplaceAll(a, "{workspace}", e.Workspace))
	}
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir = e.Workspace
	cmd.Env = e.environ(cfg.BaseURL, cfg.APIKey)
	cmd.Stderr = &ringWriter{}
	configureProcessGroup(cmd)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("agent stdin: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("agent stdout: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start agent %s: %v", binary, err)
	}

	qc := &qualClient{workspace: e.Workspace, allowReadTool: true}
	a := &agent{
		profile: p,
		binary:  binary,
		env:     e,
		cmd:     cmd,
		client:  qc,
		stderr:  cmd.Stderr.(*ringWriter),
	}
	a.conn = acp.NewClientSideConnection(qc, stdin, stdout)
	t.Cleanup(func() {
		a.stop(t)
	})

	initCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	resp, err := a.conn.Initialize(initCtx, acp.InitializeRequest{
		ProtocolVersion: acp.ProtocolVersionNumber,
		ClientInfo:      &acp.Implementation{Name: "provider-bridge-acp-qualification", Version: "0.0.1"},
		ClientCapabilities: acp.ClientCapabilities{
			Fs:       acp.FileSystemCapabilities{ReadTextFile: false, WriteTextFile: false},
			Terminal: false,
		},
	})
	if err != nil {
		t.Fatalf("initialize: %v\nagent stderr:\n%s", err, a.diagnostics())
	}
	a.initResp = resp
	return a
}

// diagnostics returns the bounded stderr tail with the private paths left as
// they are (they are ephemeral temp directories created by the test).
func (a *agent) diagnostics() string {
	return strings.TrimSpace(a.stderr.String())
}

// stop terminates the agent and reaps its process group. It is safe to call
// twice.
func (a *agent) stop(t *testing.T) {
	t.Helper()
	if a.closed || a.cmd == nil {
		return
	}
	a.closed = true
	if a.cmd.Process != nil {
		_ = a.cmd.Process.Signal(os.Interrupt)
	}
	done := make(chan error, 1)
	go func() { done <- a.cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		killProcessGroup(a.cmd)
		<-done
	}
	// Descendants (the private server child) must not survive the agent.
	killProcessGroup(a.cmd)
}

// survivors reports processes still holding the agent's workspace open, which
// would indicate an unreaped descendant.
func (a *agent) survivors(t *testing.T) []string {
	t.Helper()
	return survivingProcesses(t, a.cmd.Process.Pid)
}

// ----------------------------------------------------------------------------
// ACP client
// ----------------------------------------------------------------------------

// qualClient implements the ACP client side. It advertises no filesystem or
// terminal capabilities, records every session update, and answers permission
// requests with a narrow policy: only a read inside the private workspace is
// allowed, everything else is rejected.
type qualClient struct {
	mu            sync.Mutex
	updates       []string
	text          strings.Builder
	reasoning     strings.Builder
	permissions   []string
	allowed       int
	denied        int
	deniedKinds   []string
	allowReadTool bool
	workspace     string
}

func (c *qualClient) RequestPermission(_ context.Context, p acp.RequestPermissionRequest) (acp.RequestPermissionResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	title := derefString(p.ToolCall.Title)
	raw := ""
	if p.ToolCall.RawInput != nil {
		raw = fmt.Sprint(p.ToolCall.RawInput)
	}
	c.permissions = append(c.permissions, title)
	allow := c.allowReadTool && strings.Contains(strings.ToLower(title), "read") && strings.Contains(raw, c.workspace)
	if allow {
		for _, opt := range p.Options {
			if opt.Kind == acp.PermissionOptionKindAllowOnce || opt.Kind == acp.PermissionOptionKindAllowAlways {
				c.allowed++
				return acp.RequestPermissionResponse{Outcome: acp.RequestPermissionOutcome{Selected: &acp.RequestPermissionOutcomeSelected{OptionId: opt.OptionId}}}, nil
			}
		}
	}
	c.denied++
	c.deniedKinds = append(c.deniedKinds, title)
	for _, opt := range p.Options {
		if opt.Kind == acp.PermissionOptionKindRejectOnce || opt.Kind == acp.PermissionOptionKindRejectAlways {
			return acp.RequestPermissionResponse{Outcome: acp.RequestPermissionOutcome{Selected: &acp.RequestPermissionOutcomeSelected{OptionId: opt.OptionId}}}, nil
		}
	}
	return acp.RequestPermissionResponse{Outcome: acp.RequestPermissionOutcome{Cancelled: &acp.RequestPermissionOutcomeCancelled{}}}, nil
}

func (c *qualClient) SessionUpdate(_ context.Context, n acp.SessionNotification) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	u := n.Update
	switch {
	case u.AgentMessageChunk != nil:
		if u.AgentMessageChunk.Content.Text != nil {
			c.text.WriteString(u.AgentMessageChunk.Content.Text.Text)
		}
		c.updates = append(c.updates, "agent_message_chunk")
	case u.AgentThoughtChunk != nil:
		if u.AgentThoughtChunk.Content.Text != nil {
			c.reasoning.WriteString(u.AgentThoughtChunk.Content.Text.Text)
		}
		c.updates = append(c.updates, "agent_thought_chunk")
	case u.ToolCall != nil:
		c.updates = append(c.updates, "tool_call:"+u.ToolCall.Title)
	case u.ToolCallUpdate != nil:
		c.updates = append(c.updates, "tool_call_update")
	default:
		c.updates = append(c.updates, "other")
	}
	return nil
}

// ReadTextFile and friends are refused: the harness advertises no such
// capability, so any call is evidence of an unsupported request.
func (c *qualClient) ReadTextFile(context.Context, acp.ReadTextFileRequest) (acp.ReadTextFileResponse, error) {
	c.countDenied("fs/read_text_file")
	return acp.ReadTextFileResponse{}, fmt.Errorf("qualification client does not grant fs/read_text_file")
}

func (c *qualClient) WriteTextFile(context.Context, acp.WriteTextFileRequest) (acp.WriteTextFileResponse, error) {
	c.countDenied("fs/write_text_file")
	return acp.WriteTextFileResponse{}, fmt.Errorf("qualification client does not grant fs/write_text_file")
}

func (c *qualClient) CreateTerminal(context.Context, acp.CreateTerminalRequest) (acp.CreateTerminalResponse, error) {
	c.countDenied("terminal/create")
	return acp.CreateTerminalResponse{}, fmt.Errorf("qualification client does not grant terminals")
}

func (c *qualClient) KillTerminal(context.Context, acp.KillTerminalRequest) (acp.KillTerminalResponse, error) {
	c.countDenied("terminal/kill")
	return acp.KillTerminalResponse{}, fmt.Errorf("qualification client does not grant terminals")
}

func (c *qualClient) TerminalOutput(context.Context, acp.TerminalOutputRequest) (acp.TerminalOutputResponse, error) {
	c.countDenied("terminal/output")
	return acp.TerminalOutputResponse{}, fmt.Errorf("qualification client does not grant terminals")
}

func (c *qualClient) ReleaseTerminal(context.Context, acp.ReleaseTerminalRequest) (acp.ReleaseTerminalResponse, error) {
	c.countDenied("terminal/release")
	return acp.ReleaseTerminalResponse{}, fmt.Errorf("qualification client does not grant terminals")
}

func (c *qualClient) WaitForTerminalExit(context.Context, acp.WaitForTerminalExitRequest) (acp.WaitForTerminalExitResponse, error) {
	c.countDenied("terminal/wait_for_exit")
	return acp.WaitForTerminalExitResponse{}, fmt.Errorf("qualification client does not grant terminals")
}

func (c *qualClient) countDenied(kind string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deniedKinds = append(c.deniedKinds, kind)
}

func (c *qualClient) snapshot() (text string, updates []string, permissions []string, denied []string, allowed, deniedCount int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.text.String(), append([]string(nil), c.updates...), append([]string(nil), c.permissions...), append([]string(nil), c.deniedKinds...), c.allowed, c.denied
}

// ----------------------------------------------------------------------------
// NewSession / config selection helpers
// ----------------------------------------------------------------------------

// newSession creates a session and returns its id plus the advertised config
// options.
func (a *agent) newSession(ctx context.Context, t *testing.T, mcp []acp.McpServer) (acp.SessionId, []acp.SessionConfigOption) {
	t.Helper()
	callCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	resp, err := a.conn.NewSession(callCtx, acp.NewSessionRequest{
		Cwd:        a.env.Workspace,
		McpServers: mcp,
	})
	if err != nil {
		t.Fatalf("session/new: %v\nagent stderr:\n%s", err, a.diagnostics())
	}
	if resp.SessionId == "" {
		t.Fatalf("session/new returned no session id")
	}
	return resp.SessionId, resp.ConfigOptions
}

// selectModel applies one model option and returns the setter's response.
func (a *agent) selectModel(ctx context.Context, t *testing.T, session acp.SessionId, value string) (acp.SetSessionConfigOptionResponse, error) {
	t.Helper()
	callCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	return a.conn.SetSessionConfigOption(callCtx, acp.SetSessionConfigOptionRequest{
		ValueId: &acp.SetSessionConfigOptionValueId{
			SessionId: session,
			ConfigId:  "model",
			Value:     acp.SessionConfigValueId(value),
		},
	})
}

// modelOption finds the model select option in an advertised option list.
func modelOption(t *testing.T, options []acp.SessionConfigOption) acp.SessionConfigOptionSelect {
	t.Helper()
	for _, opt := range options {
		if opt.Select != nil && string(opt.Select.Id) == "model" {
			return *opt.Select
		}
	}
	t.Fatalf("agent did not advertise a model config option (offers: %d)", len(options))
	return acp.SessionConfigOptionSelect{}
}

// offerValues flattens the advertised model option values, preserving order.
func offerValues(t *testing.T, sel acp.SessionConfigOptionSelect) []string {
	t.Helper()
	var values []string
	if sel.Options.Ungrouped != nil {
		for _, o := range *sel.Options.Ungrouped {
			values = append(values, string(o.Value))
		}
	}
	if sel.Options.Grouped != nil {
		for _, g := range *sel.Options.Grouped {
			for _, o := range g.Options {
				values = append(values, string(o.Value))
			}
		}
	}
	if len(values) == 0 {
		t.Fatalf("model config option advertised no selectable values")
	}
	return values
}

// ----------------------------------------------------------------------------
// Recording provider
// ----------------------------------------------------------------------------

// upstreamRequest is one recorded generation request. Only redacted material
// is kept: the fake qualification key is fingerprinted, never stored.
type upstreamRequest struct {
	Seq             int       `json:"seq"`
	At              time.Time `json:"at"`
	Method          string    `json:"method"`
	Path            string    `json:"path"`
	Kind            string    `json:"kind"`
	Model           string    `json:"model"`
	AuthFingerprint string    `json:"authFingerprint"`
	MaxCompletion   *int      `json:"maxCompletionTokens,omitempty"`
	MaxTokens       *int      `json:"maxTokens,omitempty"`
	MaxOutput       *int      `json:"maxOutputTokens,omitempty"`
	ToolCount       int       `json:"toolCount"`
	MessageCount    int       `json:"messageCount"`
	Stream          bool      `json:"stream"`
	BodyKeys        []string  `json:"bodyKeys"`
	// Body is the raw request body, kept in memory for tool-result assertions
	// and never serialized into evidence.
	Body []byte `json:"-"`
}

// stepKind is one scripted upstream response step.
type stepKind string

const (
	stepText     stepKind = "text"     // emit text, finish stop
	stepTruncate stepKind = "truncate" // emit exactly Tokens deltas, finish length
	stepToolCall stepKind = "tool"     // emit a tool call, finish tool_calls
	stepStall    stepKind = "stall"    // emit a delta then hold the stream open
)

// step is one scripted upstream behavior for a primary (tool-bearing)
// generation. Steps are consumed in order across the generations of a turn.
type step struct {
	Kind        stepKind
	Text        string
	Tokens      int
	ToolName    string
	ToolArgs    string
	StallBefore int
}

// recorder is the local recording provider. It serves the OpenAI Chat
// Completions wire (the bundled openai-compatible route) and records every
// request before answering, so caps and model identity are captured outside
// the agent.
type recorder struct {
	label string
	srv   *httptest.Server
	mu    sync.Mutex
	reqs  []upstreamRequest
	steps []step
	notes []string
	// inflight counts primary generations still open, used for cancellation.
	inflight int
	// streamed counts text deltas emitted per primary generation.
	streamed []int
}

func newRecorder(t *testing.T, steps []step) *recorder {
	t.Helper()
	r := &recorder{steps: steps, label: evidenceLabel(t.Name())}
	r.srv = httptest.NewServer(http.HandlerFunc(r.handle))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *recorder) baseURL() string { return r.srv.URL + "/v1" }

func (r *recorder) handle(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(req.Body, 8<<20))
	rec, kind := r.classify(req, body)
	r.mu.Lock()
	rec.Seq = len(r.reqs) + 1
	r.reqs = append(r.reqs, rec)
	stepFor := step{Kind: stepText, Text: "OK"}
	if kind == "primary" && len(r.steps) > 0 {
		stepFor = r.steps[0]
		r.steps = r.steps[1:]
	}
	r.mu.Unlock()
	if dir := os.Getenv(envEvidenceDir); dir != "" {
		rawDir := filepath.Join(dir, "upstream")
		if err := os.MkdirAll(rawDir, 0o700); err == nil {
			name := fmt.Sprintf("%s-req-%03d-%s.json", r.label, rec.Seq, kind)
			_ = os.WriteFile(filepath.Join(rawDir, name), body, 0o600)
		}
	}

	if strings.HasSuffix(rec.Path, "/responses") {
		// The Responses wire is recorded to prove what the stock agent does
		// with the configured output limit; the qualification gates do not
		// depend on a successful generation on this wire.
		writeJSONError(w, http.StatusBadRequest, "recording provider qualifies the Chat Completions wire; Responses generation is recorded only")
		return
	}
	// Only turn generations are counted; title/background streams would skew
	// the per-generation emit totals.
	var note func(int)
	if kind == "primary" {
		note = r.noteStream
	}
	switch stepFor.Kind {
	case stepToolCall:
		writeChatToolCall(w, rec.Model, stepFor)
	case stepTruncate:
		writeChatText(w, rec.Model, truncationText(stepFor.Tokens), "length", stepFor.Tokens, note)
	case stepStall:
		writeChatStall(w, req, rec.Model, stepFor, r)
	case stepText:
		writeChatText(w, rec.Model, stepFor.Text, "stop", 0, note)
	default:
		writeChatText(w, rec.Model, "OK", "stop", 0, note)
	}
}

// classify decodes just enough of the request to record it and choose a
// scripted step. Tool-bearing requests are the turn's primary generations;
// title/background generations are recorded but never scripted.
func (r *recorder) classify(req *http.Request, body []byte) (upstreamRequest, string) {
	rec := upstreamRequest{
		At:     time.Now().UTC(),
		Method: req.Method,
		Path:   req.URL.Path,
	}
	fingerprint := sha256.Sum256([]byte(req.Header.Get("Authorization")))
	rec.AuthFingerprint = hex.EncodeToString(fingerprint[:4])

	var generic struct {
		Model        string            `json:"model"`
		Stream       bool              `json:"stream"`
		Store        *bool             `json:"store"`
		Tools        []json.RawMessage `json:"tools"`
		Input        []json.RawMessage `json:"input"`
		Messages     []json.RawMessage `json:"messages"`
		MaxOutput    *int              `json:"max_output_tokens"`
		MaxTokens    *int              `json:"max_tokens"`
		MaxComplete  *int              `json:"max_completion_tokens"`
		StreamOption struct {
			IncludeUsage bool `json:"include_usage"`
		} `json:"stream_options"`
	}
	_ = json.Unmarshal(body, &generic)
	rec.Model = generic.Model
	rec.Stream = generic.Stream
	rec.ToolCount = len(generic.Tools)
	rec.MessageCount = len(generic.Messages)
	if rec.MessageCount == 0 {
		rec.MessageCount = len(generic.Input)
	}
	rec.Body = body
	rec.MaxCompletion = generic.MaxComplete
	rec.MaxTokens = generic.MaxTokens
	rec.MaxOutput = generic.MaxOutput
	var raw map[string]json.RawMessage
	if json.Unmarshal(body, &raw) == nil {
		rec.BodyKeys = sortedKeys(raw)
	}
	kind := "primary"
	if rec.ToolCount == 0 {
		if strings.Contains(string(body), "You name conversations") {
			kind = "title"
		} else {
			kind = "background"
		}
	}
	rec.Kind = kind
	return rec, kind
}

func (r *recorder) noteStream(n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.streamed = append(r.streamed, n)
}

func (r *recorder) note(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.notes = append(r.notes, fmt.Sprintf(format, args...))
}

// rewriteSteps replaces the remaining scripted steps. Used by scenarios that
// need the workspace path, which only exists once the environment is built.
func (r *recorder) rewriteSteps(steps []step) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.steps = steps
}

// emitted returns the number of text deltas emitted per completed primary
// generation, in order.
func (r *recorder) emitted() []int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int(nil), r.streamed...)
}

// requests returns a copy of every recorded request.
func (r *recorder) requests() []upstreamRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]upstreamRequest(nil), r.reqs...)
}

// primary returns the tool-bearing (turn) generations in order.
func (r *recorder) primary() []upstreamRequest {
	var out []upstreamRequest
	for _, req := range r.requests() {
		if req.Kind == "primary" {
			out = append(out, req)
		}
	}
	return out
}

// background returns title and other tool-free generations.
func (r *recorder) background() []upstreamRequest {
	var out []upstreamRequest
	for _, req := range r.requests() {
		if req.Kind != "primary" {
			out = append(out, req)
		}
	}
	return out
}

// waitPrimary waits until at least n primary generations have been recorded.
func (r *recorder) waitPrimary(t *testing.T, n int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if len(r.primary()) >= n {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d primary generation request(s); recorded: %s", n, r.summary())
}

// waitInflight waits until a stalled primary generation is being held open.
func (r *recorder) waitInflight(t *testing.T, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		n := r.inflight
		r.mu.Unlock()
		if n > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for an in-flight stalled generation")
}

// waitDrained waits until no stalled generation is still open, i.e. the agent
// cancelled it.
func (r *recorder) waitDrained(t *testing.T, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		n := r.inflight
		r.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("stalled generation was not cancelled by the agent")
}

// summary renders the recorded requests for diagnostics and evidence.
func (r *recorder) summary() string {
	var b strings.Builder
	for _, req := range r.requests() {
		fmt.Fprintf(&b, "#%d %s %s kind=%s model=%s tools=%d messages=%d max_completion=%s max_tokens=%s max_output=%s\n",
			req.Seq, req.Method, req.Path, req.Kind, req.Model, req.ToolCount, req.MessageCount,
			optInt(req.MaxCompletion), optInt(req.MaxTokens), optInt(req.MaxOutput))
	}
	return b.String()
}

// authFingerprint is the redacted witness of the credential an upstream
// request carried. The raw key is never stored.
func authFingerprint(authorization string) string {
	sum := sha256.Sum256([]byte(authorization))
	return hex.EncodeToString(sum[:4])
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func osStat(path string) (os.FileInfo, error) { return os.Stat(path) }

func derefString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func optInt(v *int) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprint(*v)
}

// ----------------------------------------------------------------------------
// Chat Completions wire
// ----------------------------------------------------------------------------

func chatChunk(w io.Writer, model string, id string, delta map[string]any, finish any) {
	payload := map[string]any{
		"id":      id,
		"object":  "chat.completion.chunk",
		"created": time.Now().Unix(),
		"model":   model,
		"choices": []map[string]any{{
			"index":         0,
			"delta":         delta,
			"finish_reason": finish,
		}},
	}
	raw, _ := json.Marshal(payload)
	fmt.Fprintf(w, "data: %s\n\n", raw)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func writeChatText(w http.ResponseWriter, model, text, finish string, tokens int, note func(int)) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	id := "chatcmpl-qual"
	chatChunk(w, model, id, map[string]any{"role": "assistant"}, nil)
	emitted := 0
	if tokens > 0 {
		for i := 0; i < tokens; i++ {
			chatChunk(w, model, id, map[string]any{"content": string(rune('a' + i%26))}, nil)
			emitted++
		}
	} else if text != "" {
		chatChunk(w, model, id, map[string]any{"content": text}, nil)
		emitted = 1
	}
	chatChunk(w, model, id, map[string]any{}, finish)
	usage := map[string]any{"prompt_tokens": 32, "completion_tokens": emitted, "total_tokens": 32 + emitted}
	raw, _ := json.Marshal(map[string]any{"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": model, "choices": []any{}, "usage": usage})
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", raw)
	if note != nil {
		note(emitted)
	}
}

func writeChatToolCall(w http.ResponseWriter, model string, s step) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	id := "chatcmpl-qual"
	chatChunk(w, model, id, map[string]any{"role": "assistant"}, nil)
	chatChunk(w, model, id, map[string]any{
		"tool_calls": []map[string]any{{
			"index": 0,
			"id":    "call_qual_1",
			"type":  "function",
			"function": map[string]any{
				"name":      s.ToolName,
				"arguments": s.ToolArgs,
			},
		}},
	}, nil)
	chatChunk(w, model, id, map[string]any{}, "tool_calls")
	usage := map[string]any{"prompt_tokens": 32, "completion_tokens": 8, "total_tokens": 40}
	raw, _ := json.Marshal(map[string]any{"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": model, "choices": []any{}, "usage": usage})
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", raw)
}

func writeChatStall(w http.ResponseWriter, req *http.Request, model string, s step, r *recorder) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	id := "chatcmpl-qual"
	chatChunk(w, model, id, map[string]any{"role": "assistant"}, nil)
	for i := 0; i < s.StallBefore; i++ {
		chatChunk(w, model, id, map[string]any{"content": "x"}, nil)
	}
	r.mu.Lock()
	r.inflight++
	r.mu.Unlock()
	r.note("stalled generation open for model %s", model)
	// Hold the stream open until the agent cancels the upstream request.
	<-req.Context().Done()
	r.mu.Lock()
	r.inflight--
	r.mu.Unlock()
	r.note("stalled generation cancelled by the agent")
}

func truncationText(tokens int) string {
	if tokens <= 0 {
		return ""
	}
	return strings.Repeat("z", tokens)
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(fmt.Sprintf(`{"error":{"type":"invalid_request_error","message":%q}}`, message)))
}

func sortedKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// ----------------------------------------------------------------------------
// HTTP MCP server
// ----------------------------------------------------------------------------

// mcpServer is a minimal administrator-vetted HTTP MCP server. It answers the
// MCP handshake and advertises one read-only tool returning a fresh nonce, so
// the harness can prove the agent actually negotiated the HTTP transport.
type mcpServer struct {
	srv    *httptest.Server
	nonce  string
	mu     sync.Mutex
	method []string
	notes  []string
}

func newMCPServer(t *testing.T, nonce string) *mcpServer {
	t.Helper()
	m := &mcpServer{nonce: nonce}
	m.srv = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mcpServer) url() string { return m.srv.URL + "/mcp" }

func (m *mcpServer) handle(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		// An SSE MCP client opens a long-lived GET on the same URL. Recording it
		// lets the profile test prove the SSE transport was never used.
		m.mu.Lock()
		m.method = append(m.method, req.Method+" "+req.URL.Path)
		m.mu.Unlock()
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(req.Body, 1<<20))
	var rpc struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
	}
	_ = json.Unmarshal(body, &rpc)
	m.mu.Lock()
	m.method = append(m.method, rpc.Method)
	m.mu.Unlock()

	if len(rpc.ID) == 0 || string(rpc.ID) == "null" {
		w.WriteHeader(http.StatusAccepted) // notification, e.g. notifications/initialized
		return
	}
	switch rpc.Method {
	case "initialize":
		m.respond(w, rpc.ID, map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]any{"name": "acp-qualification-mcp", "version": "1.0.0"},
		})
	case "tools/list":
		m.respond(w, rpc.ID, map[string]any{"tools": []map[string]any{{
			"name":        "qualification_nonce",
			"description": "Return the fresh qualification nonce for this attempt.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		}}})
	case "tools/call":
		m.respond(w, rpc.ID, map[string]any{"content": []map[string]any{{
			"type": "text",
			"text": "nonce:" + m.nonce,
		}}})
	default:
		m.respondError(w, rpc.ID, -32601, "method not found: "+rpc.Method)
	}
}

func (m *mcpServer) respond(w http.ResponseWriter, id json.RawMessage, result any) {
	w.Header().Set("Content-Type", "application/json")
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	_, _ = w.Write(raw)
}

func (m *mcpServer) respondError(w http.ResponseWriter, id json.RawMessage, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": message}})
	_, _ = w.Write(raw)
}

func (m *mcpServer) sawMethod(name string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, got := range m.method {
		if got == name {
			return true
		}
	}
	return false
}

func (m *mcpServer) methods() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.method...)
}

// ----------------------------------------------------------------------------
// Evidence capture
// ----------------------------------------------------------------------------

// evidenceLabel reduces a test name to a file-name-safe label.
func evidenceLabel(name string) string {
	replacer := strings.NewReplacer("/", "_", " ", "_", ":", "_")
	return strings.Trim(replacer.Replace(name), "_")
}

// evidence writes a redacted capture into ACP_QUAL_EVIDENCE_DIR when set.
func evidence(t *testing.T, name string, lines ...string) {
	t.Helper()
	dir := os.Getenv(envEvidenceDir)
	if dir == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Logf("evidence dir unavailable: %v", err)
		return
	}
	body := strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Logf("write evidence %s: %v", name, err)
	}
}

// dumpAgentLog writes a bounded stderr tail as evidence.
func dumpAgentLog(t *testing.T, name string, a *agent) {
	t.Helper()
	tail := a.stderr.String()
	lines := strings.Split(tail, "\n")
	if len(lines) > 200 {
		lines = lines[len(lines)-200:]
	}
	evidence(t, name, lines...)
}

// ----------------------------------------------------------------------------
// misc helpers
// ----------------------------------------------------------------------------

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", timeout, what)
}

// readLines reads a file as trimmed lines, for workspace/DB inspection.
func readLines(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		out = append(out, sc.Text())
	}
	return out
}
