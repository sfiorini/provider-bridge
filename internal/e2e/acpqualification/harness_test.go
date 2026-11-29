//go:build e2e

// Package acpqualification_test is the OpenCode ACP qualification harness (M1,
// stories 1A-1C). It launches a pinned OpenCode release as a real ACP agent
// over stdio, points its model catalog at a local recording provider, and
// records every upstream generation request so model selection, MCP
// negotiation and output-token caps can be checked against evidence captured
// outside the agent.
//
// The suite is opt-in: set ACP_QUAL_OPENCODE_BIN to the pinned agent binary
// (see testdata/opencode-profile.json for the expected digests). A test that
// the -run selector names specifically fails when that variable is absent, so
// an explicitly selected qualification command can never pass without the
// artifact. Running the package without naming one of the qualification tests
// skips them, so `go test -tags=e2e ./...` stays green on hosts without the
// artifact. Tests that never launch the agent (the profile descriptor and the
// selector checks) always run.
package acpqualification_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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
	// envKeepEnv keeps each attempt environment on disk for inspection.
	envKeepEnv = "ACP_QUAL_KEEP_ENV"
	// envCandidate marks the agent under test as a candidate build that claims
	// the per-turn Messages budget. Stock artifacts must leave it unset: the
	// positive Messages gate is only meaningful for a candidate.
	envCandidate = "ACP_QUAL_OPENCODE_CANDIDATE"
	// envCandidateSHA256 pins the candidate build's own digest. A candidate is
	// never checked against the stock artifact digests in the profile: it is
	// immutable by this separately supplied SHA-256, which the harness verifies
	// before launch.
	envCandidateSHA256 = "ACP_QUAL_OPENCODE_CANDIDATE_SHA256"

	// qualificationKey is the fake upstream credential the recording provider
	// expects. It is not a real account secret and it is never written to
	// evidence, only fingerprinted.
	qualificationKey = "qualification-recording-key"
)

// qualificationTests lists every test in this package that launches the pinned
// agent, in file order. It drives explicit-selection detection: a -run
// selector that names one of them (but not all of them) was a deliberate
// request for that test and must fail, not skip, when the artifact is missing.
// TestQualificationTestList keeps the list in sync with the package source.
var qualificationTests = []string{
	"TestOpenCodeProfile",
	"TestOpenCodeBudget",
	"TestOpenCodeMessagesCapGateStock",
	"TestOpenCodeMessagesCapGate",
}

// wireQualificationTests lists the deployment-gated tests of this package (the
// live bridge/runner wire matrix). It is a separate family: a bare
// `-run TestOpenCode` sweep of the agent-launching tests must still count as a
// sweep, while naming one of these deployments explicitly must fail when the
// deployment coordinates are absent.
var wireQualificationTests = []string{
	"TestRealAgentWires",
}

// qualificationFamily returns the gated-test family a test belongs to.
func qualificationFamily(name string) []string {
	for _, candidate := range wireQualificationTests {
		if candidate == name {
			return wireQualificationTests
		}
	}
	return qualificationTests
}

// selectedTopLevelPattern returns the top-level element of the -test.run
// selector, or "" when the flag was not passed.
func selectedTopLevelPattern() string {
	f := flag.Lookup("test.run")
	if f == nil {
		return ""
	}
	raw := f.Value.String()
	if raw == "" {
		return ""
	}
	return strings.SplitN(raw, "/", 2)[0]
}

// qualificationSelection reports whether pattern selects this test
// specifically instead of sweeping the package. Sweeps (no -run, or a selector
// matching every qualification test in the test's family) stay skippable; an
// exact selection must fail when the pinned infrastructure is absent. Only the
// top-level element of the /-separated selector is considered, so selecting a
// subtest is still a selection of its top-level test.
func qualificationSelection(pattern, name string, all []string) bool {
	if pattern == "" {
		return false
	}
	top := strings.SplitN(pattern, "/", 2)[0]
	matched, selected := 0, false
	for _, candidate := range all {
		ok, err := regexp.MatchString(top, candidate)
		if err != nil || !ok {
			continue
		}
		matched++
		if candidate == name {
			selected = true
		}
	}
	if !selected {
		return false
	}
	// A single-test family is never swept by naming it; there is no broader
	// selector inside the family to distinguish from.
	return len(all) == 1 || matched < len(all)
}

// explicitlySelected reports whether the running test was named by -run.
func explicitlySelected(t *testing.T) bool {
	t.Helper()
	name := strings.SplitN(t.Name(), "/", 2)[0]
	return qualificationSelection(selectedTopLevelPattern(), name, qualificationFamily(name))
}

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
// process is started. A digest mismatch is always a hard failure. A missing
// variable fails when the test was explicitly selected and skips only during a
// package sweep, so `go test -tags=e2e ./...` stays green on hosts without the
// artifact while a named qualification command cannot pass vacuously.
func requireAgent(t *testing.T, p profile) (binary, artifactKey string, artifact profileArtifact) {
	t.Helper()
	binary = os.Getenv(envAgentBin)
	if binary == "" {
		if explicitlySelected(t) {
			t.Fatalf("%s was explicitly selected but %s is not set: export the digest-pinned OpenCode %s binary (pinned digests in %s) or drop -run to sweep the package",
				t.Name(), envAgentBin, p.Version, profilePath)
		}
		t.Skipf("opt-in infrastructure absent (package sweep): set %s to the pinned OpenCode %s binary (artifact digests in %s)", envAgentBin, p.Version, profilePath)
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

// prereqAction is what the positive Messages gate must do with the candidate
// configuration it was given.
type prereqAction int

const (
	prereqProceed prereqAction = iota
	prereqSkip
	prereqFail
)

func (a prereqAction) String() string {
	switch a {
	case prereqProceed:
		return "proceed"
	case prereqSkip:
		return "skip"
	default:
		return "fail"
	}
}

// candidatePrereqs is the resolved candidate invocation: the binary to launch,
// the immutable digest it must match, and what to do with the request.
type candidatePrereqs struct {
	Action prereqAction
	Binary string
	Digest string
	Reason string
}

// sha256Hex matches a full lower-case SHA-256 digest. A short or malformed
// digest is not an immutable pin and must not be accepted.
var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// resolveCandidatePrereqs decides what the positive Messages gate does with the
// environment it was given.
//
// A candidate build is never verified against the profile's stock artifact
// digests: it is pinned separately by its own immutable SHA-256. An explicitly
// selected gate fails closed when that pin is absent, because a named candidate
// invocation must never pass without the candidate it names. A package sweep
// may skip, so `go test -tags=e2e ./...` stays green on hosts without a
// candidate.
func resolveCandidatePrereqs(getenv func(string) string, selected bool) candidatePrereqs {
	binary := strings.TrimSpace(getenv(envAgentBin))
	digest := strings.ToLower(strings.TrimSpace(getenv(envCandidateSHA256)))
	marker := strings.TrimSpace(getenv(envCandidate))

	if marker == "" {
		reason := fmt.Sprintf("positive Messages gate: set %s to the candidate binary, %s=1 for a candidate build, and pin it with %s (the stock negative is asserted by TestOpenCodeMessagesCapGateStock)",
			envAgentBin, envCandidate, envCandidateSHA256)
		if selected {
			return candidatePrereqs{Action: prereqFail, Reason: reason}
		}
		return candidatePrereqs{Action: prereqSkip, Reason: reason}
	}
	if marker != "1" {
		return candidatePrereqs{Action: prereqFail, Reason: fmt.Sprintf(
			"%s must be exactly \"1\" to opt into the positive Messages gate; got %q",
			envCandidate, marker)}
	}

	var missing []string
	if binary == "" {
		missing = append(missing, envAgentBin)
	}
	if digest == "" {
		missing = append(missing, envCandidateSHA256)
	}
	if len(missing) > 0 {
		return candidatePrereqs{Action: prereqFail, Reason: fmt.Sprintf(
			"%s=1 claims a candidate build but %s missing: pin the candidate binary with its own immutable digest",
			envCandidate, strings.Join(missing, " and "))}
	}
	if !sha256Hex.MatchString(digest) {
		return candidatePrereqs{Action: prereqFail, Reason: fmt.Sprintf(
			"%s=%q is not a full SHA-256 digest: the candidate must be pinned by 64 lower-case hex characters",
			envCandidateSHA256, digest)}
	}
	return candidatePrereqs{Action: prereqProceed, Binary: binary, Digest: digest}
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
	if os.Getenv(envKeepEnv) != "" {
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
	if err := os.WriteFile(filepath.Join(e.Workspace, seedFileName), []byte(seedFileContent), 0o600); err != nil {
		t.Fatalf("seed workspace: %v", err)
	}
	return e
}

const (
	// seedFileName is the only file the harness puts in the private workspace.
	// Every attempt must leave the workspace holding exactly this file.
	seedFileName    = "note.txt"
	seedFileContent = "qualification workspace note\n"
)

// dbFile is the agent's private database path. OPENCODE_DB, the inspection
// helper and the post-run assertion all read it from here, so a directory can
// never be mistaken for the database.
func (e *envDir) dbFile() string { return filepath.Join(e.DB, "opencode.db") }

// environ returns the minimal environment for one attempt. Provider keys from
// the host are intentionally absent; the only credential present is the fake
// recording key the generated config carries.
func (e *envDir) environ() []string {
	return []string{
		"PATH=/usr/bin:/bin:/usr/sbin:/sbin",
		"HOME=" + e.Home,
		"XDG_CONFIG_HOME=" + e.Config,
		"XDG_DATA_HOME=" + e.Data,
		"XDG_CACHE_HOME=" + e.Cache,
		"XDG_STATE_HOME=" + e.State,
		"XDG_RUNTIME_DIR=" + e.Temp,
		"OPENCODE_DB=" + e.dbFile(),
		"TMPDIR=" + e.Temp,
		"LANG=C.UTF-8",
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
// Evidence redaction
// ----------------------------------------------------------------------------

// privateAncestorDepth is the minimum path depth at which an ancestor of an
// attempt root is treated as private. Generic prefixes (/tmp, /var,
// /var/folders) stay readable; the per-user and per-test chain above the
// attempt root does not.
const privateAncestorDepth = 3

// redactor scrubs attempt-private values from any text that leaves the process:
// evidence captures and test diagnostics both go through it. Agent stderr and
// request bodies carry the full transcript, workspace paths and the provider
// credential, so neither is ever written raw.
//
// Each attempt path is registered twice: as the harness spelled it and as the
// agent realized it (symlink-resolved). The agent logs realized paths, so the
// literal spelling alone leaves the ambient directory visible. Ancestors of the
// attempt root are scrubbed too: they identify the machine, the user's temp
// tree and the test run.
//
// Replacements are applied longest-first so a nested path is not partially
// rewritten by its parent.
func newRedactor(apiKey, baseURL string, envs ...*envDir) func(string) string {
	var pairs [][2]string
	add := func(from, to string) {
		if from == "" || len(from) < 2 {
			return
		}
		pairs = append(pairs, [2]string{from, to})
		if resolved, err := filepath.EvalSymlinks(from); err == nil && resolved != from {
			pairs = append(pairs, [2]string{resolved, to})
		}
	}
	for _, e := range envs {
		add(e.Workspace, "$WORKSPACE")
		add(e.Home, "$HOME")
		add(e.Root, "$ENV")
		for _, ancestor := range privateAncestors(e.Root) {
			add(ancestor, "$PARENT")
		}
	}
	if apiKey != "" {
		pairs = append(pairs, [2]string{apiKey, "******"})
	}
	if baseURL != "" {
		pairs = append(pairs, [2]string{baseURL, "$RECORDER"})
	}
	sort.SliceStable(pairs, func(i, j int) bool { return len(pairs[i][0]) > len(pairs[j][0]) })
	return func(s string) string {
		for _, p := range pairs {
			if p[0] != "" {
				s = strings.ReplaceAll(s, p[0], p[1])
			}
		}
		return s
	}
}

// privateAncestors returns the ancestors of path that are deep enough to
// identify a private location, nearest first. Generic shallow prefixes are
// left alone so ordinary log text is not mangled.
func privateAncestors(path string) []string {
	var out []string
	for dir := filepath.Dir(filepath.Clean(path)); ; dir = filepath.Dir(dir) {
		parent := filepath.Dir(dir)
		if parent == dir {
			return out
		}
		if pathDepth(dir) >= privateAncestorDepth {
			out = append(out, dir)
		}
	}
}

// pathDepth counts the non-empty segments of an absolute path.
func pathDepth(path string) int {
	depth := 0
	for _, segment := range strings.Split(filepath.Clean(path), string(filepath.Separator)) {
		if segment != "" {
			depth++
		}
	}
	return depth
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
	// redact scrubs attempt-private values from diagnostics and evidence.
	redact func(string) string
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
	cmd.Env = e.environ()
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
		redact:  newRedactor(cfg.APIKey, cfg.BaseURL, e),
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

// diagnostics returns the bounded, redacted stderr tail.
func (a *agent) diagnostics() string {
	return strings.TrimSpace(a.redact(a.stderr.String()))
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

// Request kinds recorded at the upstream boundary. Turn (primary) generations
// are the caller's turn and carry output accounting. Title generations are the
// agent's own per-session title request and are excluded. Any other tool-free
// request is recorded as background and must not be silently excluded: a turn
// generation that lost its tool declarations would otherwise vanish from the
// ledger and from every gate.
const (
	kindPrimary    = "primary"
	kindTitle      = "title"
	kindBackground = "background"
)

// titleInstructionMarker is the instruction the agent embeds in its title
// generation. It is the only tool-free request the qualification understands as
// background traffic.
const titleInstructionMarker = "You name conversations"

// requestKind classifies one recorded request from its declarations and body.
func requestKind(body []byte, toolCount int) string {
	if toolCount > 0 {
		return kindPrimary
	}
	if strings.Contains(string(body), titleInstructionMarker) {
		return kindTitle
	}
	return kindBackground
}

// unaccountedBackground returns tool-free requests that are not the title
// generation. They cannot be excluded from turn accounting, so a gate that finds
// one must fail closed instead of ignoring it.
func unaccountedBackground(reqs []upstreamRequest) []upstreamRequest {
	var out []upstreamRequest
	for _, req := range reqs {
		if req.Kind == kindBackground {
			out = append(out, req)
		}
	}
	return out
}

// upstreamRequest is one recorded generation request. Only redacted material
// is kept: the fake qualification key is fingerprinted, never stored, and the
// raw body never reaches evidence (see capture).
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

	// Generation records what this provider answered with, written before the
	// stream starts so accounting never depends on a parallel slice that can
	// drift out of step with the request list.
	Generation generationResult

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

// toolCallCompletionTokens is the completion usage the recorder reports for a
// tool-call generation when a step does not override it. The generation streams
// no text, but it still consumes output, so per-turn accounting has to count
// it.
const toolCallCompletionTokens = 8

// gateToolTokens is the output a tool generation consumes in the positive
// Messages gate fixture. It must be smaller than the pinned ceiling: a fixture
// whose first generation consumes the whole budget cannot be satisfied by a
// correct per-turn implementation.
const gateToolTokens = 2

// step is one scripted upstream behavior for a primary (tool-bearing)
// generation. Steps are consumed in order across the generations of a turn.
type step struct {
	Kind        stepKind
	Text        string
	Tokens      int
	ToolName    string
	ToolArgs    string
	ToolTokens  int
	StallBefore int
}

// generationResult is the deterministic answer the recorder gives for one
// generation: the text deltas it emits, the finish reason it puts on the wire
// and the completion tokens it reports in its usage block. Tool generations
// are part of the accounting because they are part of the turn's output.
type generationResult struct {
	EmittedText      int    `json:"emittedTextDeltas"`
	FinishReason     string `json:"finishReason"`
	CompletionTokens int    `json:"completionTokens"`
	ToolCalls        int    `json:"toolCalls"`
}

// plan derives the answer for one scripted step. It is the single source of
// truth: the record and the wire writer both use it, so the ledger can never
// disagree with what was streamed.
func (s step) plan() generationResult {
	switch s.Kind {
	case stepToolCall:
		tokens := s.ToolTokens
		if tokens <= 0 {
			tokens = toolCallCompletionTokens
		}
		return generationResult{EmittedText: 0, FinishReason: "tool_calls", CompletionTokens: tokens, ToolCalls: 1}
	case stepTruncate:
		return generationResult{EmittedText: s.Tokens, FinishReason: "length", CompletionTokens: s.Tokens}
	case stepStall:
		// The generation never finishes: the agent cancels it.
		return generationResult{EmittedText: s.StallBefore, FinishReason: "", CompletionTokens: 0}
	default:
		emitted := 0
		if s.Text != "" {
			emitted = 1
		}
		return generationResult{EmittedText: emitted, FinishReason: "stop", CompletionTokens: emitted}
	}
}

// generation is one primary (turn) generation with the accounting the
// qualification needs: the ceiling it declared, the text it emitted, the
// completion tokens it reported, its finish reason and the running cumulative
// output of the turn up to and including it.
type generation struct {
	Seq              int
	Cap              int // -1 when the generation declared no ceiling
	EmittedText      int
	CompletionTokens int
	FinishReason     string
	Cumulative       int
}

// declared reports whether the generation carried an output ceiling and, if
// so, its value.
func (g generation) declared() (int, bool) { return g.Cap, g.Cap >= 0 }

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
	// chooser, when set, replaces the sequential step list: it picks the
	// answer from the request itself, which keeps concurrent attempts with
	// different ceilings deterministic.
	chooser func(upstreamRequest) step
	// overlapWant, when > 0, holds the first generation of each distinct
	// ceiling until that many ceilings have arrived, so overlapping attempts
	// are in flight together by construction rather than by luck.
	overlapWant int
	overlapSeen map[int]bool
	overlapCh   chan struct{}
	// redact scrubs attempt-private values from captures.
	redact func(string) string
	// inflight counts primary generations still open, used for cancellation.
	inflight int
}

func newRecorder(t *testing.T, steps []step) *recorder {
	t.Helper()
	r := &recorder{steps: steps, label: evidenceLabel(t.Name()) + "-" + runID}
	r.srv = httptest.NewServer(http.HandlerFunc(r.handle))
	t.Cleanup(r.srv.Close)
	return r
}

// newCapRecorder builds the recorder for overlapping attempts that differ only
// in their configured output ceiling. Every generation is answered from the
// request's own ceiling, so the two attempts cannot consume each other's
// scripted steps. When overlap is set, the first generation of each ceiling is
// held until every ceiling has arrived.
func newCapRecorder(t *testing.T, caps []int, overlap bool) *recorder {
	t.Helper()
	r := newRecorder(t, nil)
	seen := map[int]bool{}
	var mu sync.Mutex
	r.chooser = func(rec upstreamRequest) step {
		mu.Lock()
		defer mu.Unlock()
		if rec.MaxCompletion == nil {
			return step{Kind: stepText, Text: "OK"}
		}
		cap := *rec.MaxCompletion
		if seen[cap] {
			return step{Kind: stepText, Text: "OK"}
		}
		seen[cap] = true
		return step{Kind: stepTruncate, Tokens: cap}
	}
	if overlap {
		r.overlapWant = len(caps)
		r.overlapSeen = map[int]bool{}
		r.overlapCh = make(chan struct{})
	}
	return r
}

// maxFixtureTruncations bounds how many follow-up generations the candidate
// fixture answers with a truncation. The tool generation consumes
// gateToolTokens and every truncation consumes at least one of the remaining
// tokens, so a correct implementation cannot need a seventh truncation; the
// bound only stops a widening implementation (stock) from looping until the
// prompt timeout.
const maxFixtureTruncations = 6

// newCandidateFixture is the answer function for the positive Messages gate.
// Its first primary generation is a tool call that consumes only part of the
// budget, and each follow-up is truncated at the ceiling the request declares
// (exactly what a real upstream does). A bounded implementation therefore
// consumes the remaining budget and can terminate on max_tokens, while an
// implementation that re-sends the full ceiling widens past the remainder and
// is caught. A follow-up that declares no usable ceiling is answered with a
// natural stop, so the turn ends and the gate can name the missing ceiling
// instead of hanging.
func newCandidateFixture(toolPath string) func(upstreamRequest) step {
	var mu sync.Mutex
	primary := 0
	truncations := 0
	return func(rec upstreamRequest) step {
		mu.Lock()
		defer mu.Unlock()
		primary++
		if primary == 1 {
			return step{Kind: stepToolCall, ToolName: "read", ToolArgs: fmt.Sprintf(`{"path":%q}`, toolPath), ToolTokens: gateToolTokens}
		}
		if rec.MaxCompletion != nil && *rec.MaxCompletion > 0 && truncations < maxFixtureTruncations {
			truncations++
			return step{Kind: stepTruncate, Tokens: *rec.MaxCompletion}
		}
		return step{Kind: stepText, Text: "OK"}
	}
}

func (r *recorder) baseURL() string { return r.srv.URL + "/v1" }

// awaitOverlap blocks the first generation of each distinct ceiling until all
// expected ceilings have arrived. A timeout releases the generation so a
// missing attempt surfaces as an assertion failure instead of a hang.
func (r *recorder) awaitOverlap(cap int) {
	r.mu.Lock()
	if r.overlapSeen == nil {
		r.mu.Unlock()
		return
	}
	r.overlapSeen[cap] = true
	if len(r.overlapSeen) >= r.overlapWant {
		if r.overlapCh != nil {
			close(r.overlapCh)
			r.overlapCh = nil
		}
		r.mu.Unlock()
		return
	}
	ch := r.overlapCh
	r.mu.Unlock()
	select {
	case <-ch:
	case <-time.After(60 * time.Second):
	}
}

func (r *recorder) handle(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(req.Body, 8<<20))
	rec, kind := r.classify(req, body)
	stepFor := step{Kind: stepText, Text: "OK"}
	if kind == kindPrimary {
		if chooser := r.chooserFor(); chooser != nil {
			stepFor = chooser(rec)
		} else {
			stepFor = r.nextStep()
		}
	}
	res := stepFor.plan()
	rec = r.record(rec, res)
	r.capture(rec)
	if kind == kindPrimary && r.overlapWanted() && rec.MaxCompletion != nil {
		r.awaitOverlap(*rec.MaxCompletion)
	}

	if strings.HasSuffix(rec.Path, "/responses") {
		// The Responses wire is recorded to prove what the stock agent does
		// with the configured output limit; the qualification gates do not
		// depend on a successful generation on this wire.
		writeJSONError(w, http.StatusBadRequest, "recording provider qualifies the Chat Completions wire; Responses generation is recorded only")
		return
	}
	switch stepFor.Kind {
	case stepToolCall:
		writeChatToolCall(w, rec.Model, stepFor, res)
	case stepTruncate:
		writeChatText(w, rec.Model, stepFor, res)
	case stepStall:
		writeChatStall(w, req, rec.Model, stepFor, r)
	default:
		writeChatText(w, rec.Model, stepFor, res)
	}
}

// record assigns the request its sequence and the answer it will stream, and
// returns the stored record. Nothing in the record depends on a later lookup.
func (r *recorder) record(rec upstreamRequest, res generationResult) upstreamRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec.Seq = len(r.reqs) + 1
	rec.Generation = res
	r.reqs = append(r.reqs, rec)
	return rec
}

func (r *recorder) chooserFor() func(upstreamRequest) step {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.chooser
}

func (r *recorder) overlapWanted() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.overlapWant > 0
}

func (r *recorder) nextStep() step {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.steps) == 0 {
		return step{Kind: stepText, Text: "OK"}
	}
	next := r.steps[0]
	r.steps = r.steps[1:]
	return next
}

// capture writes a redacted per-generation summary into the evidence
// directory. The raw body is deliberately not written: it carries the full
// transcript, workspace paths and tool results.
func (r *recorder) capture(rec upstreamRequest) {
	dir, red := os.Getenv(envEvidenceDir), r.redactor()
	if dir == "" || red == nil {
		return
	}
	summary := struct {
		Seq             int              `json:"seq"`
		At              string           `json:"at"`
		Path            string           `json:"path"`
		Kind            string           `json:"kind"`
		Model           string           `json:"model"`
		AuthFingerprint string           `json:"authFingerprint"`
		MaxCompletion   *int             `json:"maxCompletionTokens,omitempty"`
		MaxTokens       *int             `json:"maxTokens,omitempty"`
		MaxOutput       *int             `json:"maxOutputTokens,omitempty"`
		ToolCount       int              `json:"toolCount"`
		MessageCount    int              `json:"messageCount"`
		Stream          bool             `json:"stream"`
		BodyKeys        []string         `json:"bodyKeys"`
		Generation      generationResult `json:"generation"`
	}{
		Seq: rec.Seq, At: rec.At.Format(time.RFC3339Nano), Path: rec.Path, Kind: rec.Kind,
		Model: rec.Model, AuthFingerprint: rec.AuthFingerprint,
		MaxCompletion: rec.MaxCompletion, MaxTokens: rec.MaxTokens, MaxOutput: rec.MaxOutput,
		ToolCount: rec.ToolCount, MessageCount: rec.MessageCount, Stream: rec.Stream,
		BodyKeys: rec.BodyKeys, Generation: rec.Generation,
	}
	raw, err := json.MarshalIndent(summary, "", "  ")
	if err != nil {
		return
	}
	name := fmt.Sprintf("%s-req-%03d-%s.json", r.label, rec.Seq, rec.Kind)
	writeEvidenceFile(filepath.Join(dir, "upstream"), name, red(string(raw)))
}

func (r *recorder) redactor() func(string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.redact
}

// redactorApplied scrubs text with the recorder's attempt redactor. Captures
// assembled outside a single agent (the shared-recorder overlap evidence) use
// it.
func (r *recorder) redactorApplied(s string) string {
	if red := r.redactor(); red != nil {
		return red(s)
	}
	return s
}

// setRedactor attaches the attempt's redactor once its environment exists.
func (r *recorder) setRedactor(red func(string) string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.redact = red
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
	fingerprint := authFingerprint(req.Header.Get("Authorization"))
	rec.AuthFingerprint = fingerprint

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
	rec.Kind = requestKind(body, rec.ToolCount)
	return rec, rec.Kind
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

// rewriteChooser installs an answer function that derives each generation from
// the request itself. Used when the script depends on what the agent declares
// (the candidate fixture truncates at the declared ceiling) or on the attempt
// environment.
func (r *recorder) rewriteChooser(chooser func(upstreamRequest) step) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.chooser = chooser
}

// ledger returns the turn generations in order, each with the ceiling it
// declared, the text it emitted, the completion tokens it reported, its finish
// reason and the running cumulative output of the turn.
//
// Tool generations are included: they stream no text but still report
// completion usage, so a ledger built only from text deltas understates a turn
// and misaligns generation indexes. Background and title generations are
// excluded: they are not part of the caller's turn.
func (r *recorder) ledger() []generation {
	var out []generation
	cumulative := 0
	for _, req := range r.primary() {
		cap := -1
		if req.MaxCompletion != nil {
			cap = *req.MaxCompletion
		}
		cumulative += req.Generation.CompletionTokens
		out = append(out, generation{
			Seq:              req.Seq,
			Cap:              cap,
			EmittedText:      req.Generation.EmittedText,
			CompletionTokens: req.Generation.CompletionTokens,
			FinishReason:     req.Generation.FinishReason,
			Cumulative:       cumulative,
		})
	}
	return out
}

// cumulative returns the turn's total reported output tokens.
func (r *recorder) cumulative() int {
	rows := r.ledger()
	if len(rows) == 0 {
		return 0
	}
	return rows[len(rows)-1].Cumulative
}

// ledgerSummary renders the ledger for diagnostics and evidence.
func ledgerSummary(rows []generation) string {
	parts := make([]string, 0, len(rows))
	for _, g := range rows {
		cap := "none"
		if c, ok := g.declared(); ok {
			cap = itoa(c)
		}
		parts = append(parts, fmt.Sprintf("#%d cap=%s emitted_text=%d completion=%d finish=%s cumulative=%d",
			g.Seq, cap, g.EmittedText, g.CompletionTokens, finish(g.FinishReason), g.Cumulative))
	}
	return strings.Join(parts, "; ")
}

func finish(reason string) string {
	if reason == "" {
		return "none"
	}
	return reason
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
		if req.Kind == kindPrimary {
			out = append(out, req)
		}
	}
	return out
}

// background returns title and other tool-free generations.
func (r *recorder) background() []upstreamRequest {
	var out []upstreamRequest
	for _, req := range r.requests() {
		if req.Kind != kindPrimary {
			out = append(out, req)
		}
	}
	return out
}

// backgroundCounts reports how many tool-free requests were titles and how many
// were unclassified. A gate records both, and fails when the unclassified count
// is non-zero.
func (r *recorder) backgroundCounts() (titles, unclassified int) {
	for _, req := range r.requests() {
		switch req.Kind {
		case kindTitle:
			titles++
		case kindBackground:
			unclassified++
		}
	}
	return titles, unclassified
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

// summary renders the recorded requests for diagnostics. It carries no
// request content, so it is safe to print on failure.
func (r *recorder) summary() string {
	var b strings.Builder
	for _, req := range r.requests() {
		fmt.Fprintf(&b, "#%d %s %s kind=%s model=%s tools=%d messages=%d max_completion=%s max_tokens=%s max_output=%s finish=%s completion=%d\n",
			req.Seq, req.Method, req.Path, req.Kind, req.Model, req.ToolCount, req.MessageCount,
			optInt(req.MaxCompletion), optInt(req.MaxTokens), optInt(req.MaxOutput),
			finish(req.Generation.FinishReason), req.Generation.CompletionTokens)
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

// writeChatText streams one scripted text generation: Tokens synthetic deltas
// when the step asks for a token count, otherwise the step's text in a single
// delta. Both the delta count and the usage block come from step.plan, so the
// recorded accounting and the wire cannot disagree.
func writeChatText(w http.ResponseWriter, model string, s step, res generationResult) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	id := "chatcmpl-qual"
	chatChunk(w, model, id, map[string]any{"role": "assistant"}, nil)
	if s.Tokens > 0 {
		for i := 0; i < s.Tokens; i++ {
			chatChunk(w, model, id, map[string]any{"content": string(rune('a' + i%26))}, nil)
		}
	} else if s.Text != "" {
		chatChunk(w, model, id, map[string]any{"content": s.Text}, nil)
	}
	chatChunk(w, model, id, map[string]any{}, res.FinishReason)
	usage := map[string]any{"prompt_tokens": 32, "completion_tokens": res.CompletionTokens, "total_tokens": 32 + res.CompletionTokens}
	raw, _ := json.Marshal(map[string]any{"id": id, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": model, "choices": []any{}, "usage": usage})
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", raw)
}

func writeChatToolCall(w http.ResponseWriter, model string, s step, res generationResult) {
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
	chatChunk(w, model, id, map[string]any{}, res.FinishReason)
	usage := map[string]any{
		"prompt_tokens":     32,
		"completion_tokens": res.CompletionTokens,
		"total_tokens":      32 + res.CompletionTokens,
	}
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

// runID distinguishes captures produced by different runs of the same test from
// the same build: overlapping attempts, parallel orders and repeated sweeps must
// never overwrite each other's evidence.
var runID = fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())

// evidencePath is the capture directory, or "" when captures are disabled.
func evidencePath() string { return os.Getenv(envEvidenceDir) }

// writeEvidenceFile writes one capture, creating its directory. It is a no-op
// when captures are disabled, and every caller passes text that has already
// been redacted.
func writeEvidenceFile(dir, name, body string) {
	if dir == "" || name == "" {
		return
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600)
}

// evidence writes a redacted capture into ACP_QUAL_EVIDENCE_DIR when set. Every
// line passes through the attempt's redactor, so no capture can carry a private
// path, the recorder URL or the recording credential.
func evidence(t *testing.T, red func(string) string, name string, lines ...string) {
	t.Helper()
	dir := os.Getenv(envEvidenceDir)
	if dir == "" {
		return
	}
	if red == nil {
		t.Fatalf("refusing to write evidence %s without a redactor", name)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Logf("evidence dir unavailable: %v", err)
		return
	}
	body := red(strings.Join(lines, "\n") + "\n")
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Logf("write evidence %s: %v", name, err)
	}
}

// agentLogStats reports the size of the agent's stderr without exposing a byte
// of it.
func agentLogStats(stderr string) (bytes, lines int) {
	return len(stderr), nonEmptyLines(stderr)
}

// dumpAgentLog records the agent's stderr as a structured summary. The content
// is deliberately omitted: the agent logs realized (symlink-resolved) paths,
// host configuration locations and its own environment, none of which a fixed
// replacement list can enumerate. Test diagnostics still carry the redacted
// tail, but a saved capture carries statistics only.
func dumpAgentLog(t *testing.T, red func(string) string, name string, a *agent) {
	t.Helper()
	bytes, lines := agentLogStats(a.stderr.String())
	evidence(t, red, name,
		"agent stderr: content omitted from the capture; the redacted tail stays in the test log",
		"agent stderr bytes: "+itoa(bytes),
		"agent stderr non-empty lines: "+itoa(lines),
	)
}

// forbiddenTokens is the set of private values no capture may contain: the
// attempt environment in both spellings, the ambient directory it was created
// in, the recording credential and the loopback endpoints used by the run.
func forbiddenTokens(envs []*envDir, extra ...string) []string {
	tokens := append([]string(nil), extra...)
	add := func(value string) {
		if value != "" {
			tokens = append(tokens, value)
			if resolved, err := filepath.EvalSymlinks(value); err == nil && resolved != value {
				tokens = append(tokens, resolved)
			}
		}
	}
	for _, e := range envs {
		for _, path := range []string{e.Root, e.Home, e.Workspace, e.Config, e.Data, e.Cache, e.State, e.DB, e.Temp} {
			add(path)
		}
		for _, ancestor := range privateAncestors(e.Root) {
			add(ancestor)
		}
	}
	return tokens
}

// scanEvidenceDir reports captures written by one run that still contain a
// forbidden value. Files are filtered by name so a shared evidence directory
// is scanned only for this run; a name filter of "" scans every capture.
func scanEvidenceDir(dir, nameFilter string, forbidden []string) []string {
	if dir == "" {
		return nil
	}
	var findings []string
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			findings = append(findings, fmt.Sprintf("%s: unreadable evidence path: %v", path, walkErr))
			return nil
		}
		if entry.IsDir() || (nameFilter != "" && !strings.Contains(entry.Name(), nameFilter)) {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			findings = append(findings, fmt.Sprintf("%s: unreadable capture metadata: %v", path, err))
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			findings = append(findings, fmt.Sprintf("%s: unreadable capture: %v", path, err))
			return nil
		}
		body := string(raw)
		for _, token := range forbidden {
			if token != "" && strings.Contains(body, token) {
				findings = append(findings, fmt.Sprintf("%s: contains private value %q", path, token))
				break
			}
		}
		return nil
	})
	if err != nil {
		findings = append(findings, fmt.Sprintf("%s: unreadable evidence directory: %v", dir, err))
	}
	return findings
}

// assertEvidenceClean scans the captures this run wrote and fails on any leaked
// private value. It is a no-op when captures are disabled.
func assertEvidenceClean(t *testing.T, envs []*envDir, extra ...string) {
	t.Helper()
	dir := evidencePath()
	if dir == "" {
		return
	}
	if findings := scanEvidenceDir(dir, runID, forbiddenTokens(envs, extra...)); len(findings) > 0 {
		t.Fatalf("saved captures leak private values:\n%s", strings.Join(findings, "\n"))
	}
}

// ----------------------------------------------------------------------------
// misc helpers
// ----------------------------------------------------------------------------

// assertWorkspaceSeedOnly asserts the private workspace holds exactly the seeded
// note after the attempt, and returns the observed entries for evidence.
func assertWorkspaceSeedOnly(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("list workspace: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	if len(names) != 1 || names[0] != seedFileName {
		t.Fatalf("workspace not cleaned up: entries %v, want exactly [%s]", names, seedFileName)
	}
	return names
}

// assertDBFile asserts the private database exists as a regular, non-empty
// file at exactly the path the agent was told to use, and returns its size.
// Asserting the directory the file lives in would pass even if the agent wrote
// nowhere.
func assertDBFile(t *testing.T, env *envDir) int64 {
	t.Helper()
	path := env.dbFile()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("private database missing at %s (OPENCODE_DB): %v", path, err)
	}
	if info.IsDir() {
		t.Fatalf("OPENCODE_DB path %s is a directory, want the agent's database file", path)
	}
	if !info.Mode().IsRegular() {
		t.Fatalf("OPENCODE_DB path %s is not a regular file: %s", path, info.Mode())
	}
	if info.Size() == 0 {
		t.Fatalf("private database %s is empty", path)
	}
	return info.Size()
}
