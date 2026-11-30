package acprunner

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"
)

// ----------------------------------------------------------------------------
// Test fixtures
// ----------------------------------------------------------------------------

const (
	testInstanceID = "inst-1"
	testSecret     = "sk-test-write-only-secret"
	testRevision   = uint64(7)
	testGeneration = uint64(4242)
)

// newTestProfile builds the helper-agent profile. Every spawning test uses the
// real test binary as the agent, so process handling is never mocked.
func newTestProfile(t *testing.T, scenario string) Profile {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test executable: %v", err)
	}
	logPath := filepath.Join(t.TempDir(), "helper.log")
	return Profile{
		ID:            "helper",
		AgentVersion:  "1.2.3",
		Executable:    exe,
		CredentialEnv: "HELPER_API_KEY",
		AuthMethods:   []string{"api-key"},
		ModelConfigID: "model",
		PromptCaps:    PromptCapabilities{Text: true, PublicReasoning: true},
		PermissionModes: PermissionPolicies{
			Deny:          true,
			WorkspaceRead: true,
		},
		Env: map[string]string{
			"ACPRUNNER_HELPER":          "1",
			"ACPRUNNER_HELPER_SCENARIO": scenario,
			"ACPRUNNER_HELPER_LOG":      logPath,
		},
	}
}

func helperLogPath(profile Profile) string { return profile.Env["ACPRUNNER_HELPER_LOG"] }

type testManager struct {
	manager *Manager
	creds   *CredentialStore
	profile Profile
	dirs    string
}

func newTestManager(t *testing.T, profile Profile, opts ...ManagerOption) *testManager {
	t.Helper()
	creds, err := OpenCredentialStore(t.TempDir(), testGeneration)
	if err != nil {
		t.Fatalf("open credential store: %v", err)
	}
	t.Cleanup(func() { _ = creds.Close() })
	staged, err := creds.Stage(StageRequest{
		InstanceID:    testInstanceID,
		ProfileID:     profile.ID,
		AuthMethod:    "api-key",
		Secret:        testSecret,
		GraphRevision: testRevision,
	})
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	if _, err := creds.Bind(BindRequest{InstanceID: testInstanceID, Version: staged.Version, StageID: staged.StageID, GraphRevision: testRevision}); err != nil {
		t.Fatalf("bind: %v", err)
	}
	workspaces := t.TempDir()
	manager, err := NewManager(
		Identity{RunnerID: "runner-test", Generation: testGeneration},
		[]Profile{profile},
		creds,
		workspaces,
		Limits{StartupTimeout: 30 * time.Second, TurnTimeout: 30 * time.Second, CancelGrace: 3 * time.Second, KillTimeout: 3 * time.Second, PermissionTimeout: time.Second},
		opts...,
	)
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = manager.Shutdown(ctx)
	})
	return &testManager{manager: manager, creds: creds, profile: profile, dirs: workspaces}
}

func (tm *testManager) turnRequest(overrides func(*TurnRequest)) TurnRequest {
	req := TurnRequest{
		TurnID:            "turn-" + time.Now().Format("150405.000000"),
		InstanceID:        testInstanceID,
		CredentialVersion: 1,
		ProfileID:         tm.profile.ID,
		ModelOption:       "recorder/rec-a",
		Prompt:            "Reply OK",
		PermissionMode:    PermissionDeny,
	}
	if overrides != nil {
		overrides(&req)
	}
	return req
}

// recordSink records the ordered stream and blocks on the terminal.
type recordSink struct {
	mu        sync.Mutex
	updates   []TurnUpdate
	terminals []TurnResult
	terminal  chan TurnResult
}

func newRecordSink() *recordSink {
	return &recordSink{terminal: make(chan TurnResult, 1)}
}

func (s *recordSink) Update(u TurnUpdate) error {
	s.mu.Lock()
	s.updates = append(s.updates, u)
	s.mu.Unlock()
	return nil
}

func (s *recordSink) Terminal(r TurnResult) error {
	s.mu.Lock()
	s.terminals = append(s.terminals, r)
	s.mu.Unlock()
	s.terminal <- r
	return nil
}

func (s *recordSink) snapshot() ([]TurnUpdate, []TurnResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]TurnUpdate(nil), s.updates...), append([]TurnResult(nil), s.terminals...)
}

func (s *recordSink) wait(t *testing.T, timeout time.Duration) TurnResult {
	t.Helper()
	select {
	case res := <-s.terminal:
		return res
	case <-time.After(timeout):
		updates, _ := s.snapshot()
		t.Fatalf("timed out waiting for a terminal result; updates=%d", len(updates))
		return TurnResult{}
	}
}

func (s *recordSink) countKind(kind string) int {
	updates, _ := s.snapshot()
	count := 0
	for _, u := range updates {
		if u.Kind == kind {
			count++
		}
	}
	return count
}

// readHelperLog decodes the helper's JSON-lines record.
func readHelperLog(t *testing.T, path string) []map[string]any {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []map[string]any
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var entry map[string]any
		if err := json.Unmarshal(sc.Bytes(), &entry); err == nil {
			out = append(out, entry)
		}
	}
	return out
}

func waitHelperEvent(t *testing.T, path, event string, timeout time.Duration) map[string]any {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		for _, entry := range readHelperLog(t, path) {
			if entry["event"] == event {
				return entry
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	entries := readHelperLog(t, path)
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e["event"].(string))
	}
	t.Fatalf("helper never logged %q; events: %v", event, names)
	return nil
}

func helperEvents(t *testing.T, path string) []string {
	t.Helper()
	entries := readHelperLog(t, path)
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if name, ok := e["event"].(string); ok {
			out = append(out, name)
		}
	}
	return out
}

func indexOf(values []string, want string) int {
	for i, v := range values {
		if v == want {
			return i
		}
	}
	return -1
}

func workspaceEntries(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// ----------------------------------------------------------------------------
// Session lifecycle
// ----------------------------------------------------------------------------

func TestTurnSelectsModelBeforePrompt(t *testing.T) {
	tm := newTestManager(t, newTestProfile(t, "text"))
	sink := newRecordSink()
	req := tm.turnRequest(func(r *TurnRequest) { r.ModelOption = "recorder/rec-b" })

	start, err := tm.manager.StartTurn(context.Background(), 1, req, sink)
	if err != nil {
		t.Fatalf("start turn: %v", err)
	}
	if start.AppliedModelOption != "recorder/rec-b" {
		t.Fatalf("applied model option = %q, want recorder/rec-b", start.AppliedModelOption)
	}
	if start.SessionID == "" || start.LeaseID == "" {
		t.Fatalf("incomplete start response: %+v", start)
	}
	if start.RunnerGeneration != testGeneration {
		t.Fatalf("generation = %d, want %d", start.RunnerGeneration, testGeneration)
	}
	if start.ACPProtocolVersion != 1 {
		t.Fatalf("ACP protocol version = %d, want 1", start.ACPProtocolVersion)
	}
	if start.AgentVersion != "1.2.3" {
		t.Fatalf("agent version = %q", start.AgentVersion)
	}

	result := sink.wait(t, 20*time.Second)
	if result.Outcome != OutcomeSuccess || result.StopReason != "end_turn" {
		t.Fatalf("terminal = %+v", result)
	}
	if result.Usage == nil || result.Usage.InputTokens != 11 || result.Usage.OutputTokens != 3 || result.Usage.TotalTokens != 14 {
		t.Fatalf("usage = %+v, want agent-reported 11/3/14", result.Usage)
	}
	if result.Usage.Source != "agent-reported" {
		t.Fatalf("usage source = %q", result.Usage.Source)
	}

	updates, terminals := sink.snapshot()
	if len(terminals) != 1 {
		t.Fatalf("terminals = %d, want exactly 1", len(terminals))
	}
	if len(updates) != 3 {
		t.Fatalf("updates = %d, want 3", len(updates))
	}
	for i, u := range updates {
		if u.Seq != uint64(i+1) {
			t.Fatalf("update %d seq = %d, want %d", i, u.Seq, i+1)
		}
		if u.Kind != UpdateText {
			t.Fatalf("update %d kind = %q, want text", i, u.Kind)
		}
		if u.TurnID != req.TurnID {
			t.Fatalf("update %d turn id = %q", i, u.TurnID)
		}
	}
	if got := updates[0].Text + updates[1].Text + updates[2].Text; got != "abc" {
		t.Fatalf("text = %q, want abc", got)
	}
	if result.Seq != 4 {
		t.Fatalf("terminal seq = %d, want 4", result.Seq)
	}

	logPath := helperLogPath(tm.profile)
	events := helperEvents(t, logPath)
	initIdx := indexOf(events, "initialize")
	newIdx := indexOf(events, "session_new")
	setIdx := indexOf(events, "set_config_option")
	promptIdx := indexOf(events, "prompt")
	if initIdx < 0 || newIdx < 0 || setIdx < 0 || promptIdx < 0 {
		t.Fatalf("missing lifecycle events: %v", events)
	}
	if !(initIdx < newIdx && newIdx < setIdx && setIdx < promptIdx) {
		t.Fatalf("lifecycle order wrong: %v", events)
	}

	startLog := waitHelperEvent(t, logPath, "start", 5*time.Second)
	sum := sha256.Sum256([]byte(testSecret))
	if startLog["apiKeySha"] != hex.EncodeToString(sum[:8]) {
		t.Fatalf("agent did not receive the staged secret: %v", startLog["apiKeySha"])
	}
	if startLog["hostKeyPresent"] != false {
		t.Fatalf("agent inherited a host provider key")
	}
	if startLog["workspaceIsPrivate"] != true {
		t.Fatalf("agent cwd is not a private attempt workspace: %v", startLog)
	}
	if entries := workspaceEntries(t, tm.dirs); len(entries) != 0 {
		t.Fatalf("workspace root not erased: %v", entries)
	}
}

func TestTurnRejectsUnadvertisedModelBeforePrompt(t *testing.T) {
	tm := newTestManager(t, newTestProfile(t, "reject-model"))
	sink := newRecordSink()
	req := tm.turnRequest(func(r *TurnRequest) { r.ModelOption = "recorder/not-advertised" })
	if _, err := tm.manager.StartTurn(context.Background(), 1, req, sink); !errors.Is(err, ErrTurnModelUnpinned) {
		t.Fatalf("error = %v, want ErrTurnModelUnpinned", err)
	}
	events := helperEvents(t, helperLogPath(tm.profile))
	if indexOf(events, "prompt") >= 0 {
		t.Fatalf("prompt was dispatched after an invalid selection: %v", events)
	}
	if indexOf(events, "session_new") < 0 {
		t.Fatalf("agent never created the session: %v", events)
	}
	if entries := workspaceEntries(t, tm.dirs); len(entries) != 0 {
		t.Fatalf("workspace root not erased: %v", entries)
	}
}

func TestTurnRejectsUnconfirmedModel(t *testing.T) {
	tm := newTestManager(t, newTestProfile(t, "model-mismatch"))
	sink := newRecordSink()
	req := tm.turnRequest(func(r *TurnRequest) { r.ModelOption = "recorder/rec-b" })
	if _, err := tm.manager.StartTurn(context.Background(), 1, req, sink); !errors.Is(err, ErrTurnModelMismatch) {
		t.Fatalf("error = %v, want ErrTurnModelMismatch", err)
	}
	if indexOf(helperEvents(t, helperLogPath(tm.profile)), "prompt") >= 0 {
		t.Fatalf("prompt was dispatched without a confirmed model option")
	}
}

func TestTurnMapsStopReasons(t *testing.T) {
	cases := []struct {
		scenario string
		outcome  string
		stop     string
	}{
		{"max-tokens", OutcomeIncomplete, "max_tokens"},
		{"refusal", OutcomeSuccess, "refusal"},
		{"unsolicited-cancel", OutcomeFailure, "cancelled"},
		{"unknown-stop", OutcomeFailure, "mystery_stop"},
	}
	for _, tc := range cases {
		t.Run(tc.scenario, func(t *testing.T) {
			tm := newTestManager(t, newTestProfile(t, tc.scenario))
			sink := newRecordSink()
			if _, err := tm.manager.StartTurn(context.Background(), 1, tm.turnRequest(nil), sink); err != nil {
				t.Fatalf("start turn: %v", err)
			}
			result := sink.wait(t, 20*time.Second)
			if result.Outcome != tc.outcome {
				t.Fatalf("outcome = %q, want %q (%+v)", result.Outcome, tc.outcome, result)
			}
			if result.StopReason != tc.stop {
				t.Fatalf("stop reason = %q, want %q", result.StopReason, tc.stop)
			}
			if tc.outcome == OutcomeFailure && result.Failure == nil {
				t.Fatalf("failure outcome without a typed failure")
			}
		})
	}
}

func TestTurnDeniesFilesystemAndTerminal(t *testing.T) {
	tm := newTestManager(t, newTestProfile(t, "capabilities"))
	sink := newRecordSink()
	if _, err := tm.manager.StartTurn(context.Background(), 1, tm.turnRequest(nil), sink); err != nil {
		t.Fatalf("start turn: %v", err)
	}
	result := sink.wait(t, 20*time.Second)
	if result.Outcome != OutcomeSuccess {
		t.Fatalf("terminal = %+v", result)
	}
	calls := waitHelperEvent(t, helperLogPath(tm.profile), "capability_calls", 5*time.Second)
	if calls["fsDenied"] != true || calls["terminalDenied"] != true {
		t.Fatalf("runner did not deny client capabilities: %v", calls)
	}
	updates, _ := sink.snapshot()
	denied := 0
	for _, u := range updates {
		if u.Kind == UpdateDiagnostic && u.Diagnostic != nil && u.Diagnostic.Code == "capability_denied" {
			denied++
		}
	}
	if denied != 2 {
		t.Fatalf("capability denials = %d, want 2", denied)
	}
}

func TestPermissionPolicyDecisions(t *testing.T) {
	t.Run("denies outside workspace", func(t *testing.T) {
		tm := newTestManager(t, newTestProfile(t, "permission"))
		sink := newRecordSink()
		req := tm.turnRequest(func(r *TurnRequest) { r.PermissionMode = PermissionWorkspaceRead })
		if _, err := tm.manager.StartTurn(context.Background(), 1, req, sink); err != nil {
			t.Fatalf("start turn: %v", err)
		}
		result := sink.wait(t, 20*time.Second)
		if result.Outcome != OutcomeSuccess {
			t.Fatalf("terminal = %+v", result)
		}
		decision := waitHelperEvent(t, helperLogPath(tm.profile), "permission_result", 5*time.Second)
		if decision["selected"] != "reject" {
			t.Fatalf("agent permission decision = %v, want reject", decision)
		}
		updates, _ := sink.snapshot()
		if len(updates) == 0 || updates[0].Kind != UpdatePermission || updates[0].Permission.Decision != "denied" {
			t.Fatalf("missing denied permission update: %+v", updates)
		}
	})

	t.Run("allows workspace read", func(t *testing.T) {
		tm := newTestManager(t, newTestProfile(t, "permission-inside"))
		sink := newRecordSink()
		req := tm.turnRequest(func(r *TurnRequest) { r.PermissionMode = PermissionWorkspaceRead })
		if _, err := tm.manager.StartTurn(context.Background(), 1, req, sink); err != nil {
			t.Fatalf("start turn: %v", err)
		}
		if result := sink.wait(t, 20*time.Second); result.Outcome != OutcomeSuccess {
			t.Fatalf("terminal = %+v", result)
		}
		decision := waitHelperEvent(t, helperLogPath(tm.profile), "permission_result", 5*time.Second)
		if decision["selected"] != "allow" {
			t.Fatalf("agent permission decision = %v, want allow", decision)
		}
	})
}

func TestPermissionAllowSelectsOnlyAllowOnce(t *testing.T) {
	response, err := allowOnce([]acp.PermissionOption{
		{OptionId: "always", Kind: acp.PermissionOptionKindAllowAlways},
		{OptionId: "once", Kind: acp.PermissionOptionKindAllowOnce},
	})
	if err != nil {
		t.Fatalf("allowOnce: %v", err)
	}
	if response.Outcome.Selected == nil || string(response.Outcome.Selected.OptionId) != "once" {
		t.Fatalf("selected outcome = %+v, want allow_once", response.Outcome)
	}
	response, err = allowOnce([]acp.PermissionOption{{OptionId: "always", Kind: acp.PermissionOptionKindAllowAlways}})
	if err != nil {
		t.Fatalf("allowOnce without allow_once: %v", err)
	}
	if response.Outcome.Cancelled == nil || response.Outcome.Cancelled.Outcome != "cancelled" {
		t.Fatalf("allow_always-only response = %+v, want cancelled", response.Outcome)
	}
}

func TestRedactionMatcherSurvivesInterleavedEventWithoutReordering(t *testing.T) {
	sink := newRecordSink()
	turn := &activeTurn{
		id:              "redact-boundary",
		sink:            sink,
		redactedSecrets: []string{"secret"},
		pendingText:     map[string]string{},
		finished:        make(chan TurnResult, 1),
	}
	if !turn.emit(TurnUpdate{Kind: UpdateText, Text: "sec"}) {
		t.Fatal("first text update failed")
	}
	if !turn.emit(TurnUpdate{Kind: UpdateTool, Tool: &ToolDiagnostic{Title: "tool"}}) {
		t.Fatal("tool update failed")
	}
	if !turn.emit(TurnUpdate{Kind: UpdateText, Text: "ret"}) {
		t.Fatal("second text update failed")
	}
	updates, _ := sink.snapshot()
	if len(updates) != 1 || updates[0].Kind != UpdateTool {
		t.Fatalf("updates = %+v, split credential leaked across event boundary", updates)
	}

	turn = &activeTurn{id: "redact-mismatch", sink: newRecordSink(), redactedSecrets: []string{"secret"}, pendingText: map[string]string{}, finished: make(chan TurnResult, 1)}
	turn.emit(TurnUpdate{Kind: UpdateText, Text: "sec"})
	turn.emit(TurnUpdate{Kind: UpdateTool, Tool: &ToolDiagnostic{Title: "tool"}})
	turn.emit(TurnUpdate{Kind: UpdateText, Text: "XYZ"})
	updates, _ = turn.sink.(*recordSink).snapshot()
	if len(updates) != 2 || updates[0].Kind != UpdateTool || updates[1].Text != "XYZ" {
		t.Fatalf("non-secret continuation was reordered or dropped: %+v", updates)
	}

	turn = &activeTurn{id: "redact-overlap", sink: newRecordSink(), redactedSecrets: []string{"abc", "abcd"}, pendingText: map[string]string{}, finished: make(chan TurnResult, 1)}
	turn.emit(TurnUpdate{Kind: UpdateText, Text: "a"})
	turn.emit(TurnUpdate{Kind: UpdateTool, Tool: &ToolDiagnostic{Title: "tool"}})
	turn.emit(TurnUpdate{Kind: UpdateText, Text: "bc"})
	turn.emit(TurnUpdate{Kind: UpdateReasoning, Text: "thinking"})
	turn.emit(TurnUpdate{Kind: UpdateText, Text: "d"})
	updates, _ = turn.sink.(*recordSink).snapshot()
	if len(updates) != 2 || updates[0].Kind != UpdateTool || updates[1].Kind != UpdateReasoning {
		t.Fatalf("overlapping split credential leaked or changed event order: %+v", updates)
	}
}

func TestCancelDuringPermissionCallback(t *testing.T) {
	policyStarted := make(chan struct{}, 1)
	policy := func(ctx context.Context, req PermissionContext) (PermissionDecision, error) {
		select {
		case policyStarted <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return PermissionDecision{Allow: false, Reason: "cancelled while resolving"}, ctx.Err()
	}
	tm := newTestManager(t, newTestProfile(t, "permission-inside"),
		WithPermissionPolicy(policy))
	// Keep the policy's own deadline short so its goroutine drains quickly.
	tm.manager.limits.PermissionTimeout = 200 * time.Millisecond
	sink := newRecordSink()
	req := tm.turnRequest(func(r *TurnRequest) { r.PermissionMode = PermissionWorkspaceRead })
	stream, err := tm.manager.StartTurn(context.Background(), 1, req, sink)
	if err != nil {
		t.Fatalf("start turn: %v", err)
	}
	select {
	case <-policyStarted:
	case <-time.After(10 * time.Second):
		t.Fatalf("permission policy was never called")
	}
	cancelCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := tm.manager.CancelTurn(cancelCtx, stream.TurnID)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if !res.Found || res.Terminal == nil || res.Terminal.Outcome != OutcomeCancelled {
		t.Fatalf("cancel result = %+v", res)
	}
	if got := waitHelperEvent(t, helperLogPath(tm.profile), "permission_result", 5*time.Second); got["cancelled"] != true {
		t.Fatalf("permission outcome = %v, want cancelled", got)
	}
	if tm.manager.ActiveTurns() != 0 {
		t.Fatalf("turn still active after cancellation")
	}
	if entries := workspaceEntries(t, tm.dirs); len(entries) != 0 {
		t.Fatalf("workspace root not erased: %v", entries)
	}
}

func TestCancelStalledTurnReapsProcessGroup(t *testing.T) {
	tm := newTestManager(t, newTestProfile(t, "grandchild"))
	sink := newRecordSink()
	stream, err := tm.manager.StartTurn(context.Background(), 1, tm.turnRequest(nil), sink)
	if err != nil {
		t.Fatalf("start turn: %v", err)
	}
	child := waitHelperEvent(t, helperLogPath(tm.profile), "grandchild", 10*time.Second)
	pid := int(child["pid"].(float64))
	cancelCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := tm.manager.CancelTurn(cancelCtx, stream.TurnID)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if res.Terminal == nil || res.Terminal.Outcome != OutcomeCancelled {
		t.Fatalf("cancel terminal = %+v", res.Terminal)
	}
	waitProcessGone(t, pid, 10*time.Second)
	if tm.creds.StatusAll()[0].Versions[0].Leases != 0 {
		t.Fatalf("credential lease was not released")
	}
}

func TestCancelEscalatesWhenAgentIgnoresSignals(t *testing.T) {
	tm := newTestManager(t, newTestProfile(t, "ignore-signals"))
	tm.manager.limits.CancelGrace = 150 * time.Millisecond
	tm.manager.limits.KillTimeout = 150 * time.Millisecond
	sink := newRecordSink()
	stream, err := tm.manager.StartTurn(context.Background(), 1, tm.turnRequest(nil), sink)
	if err != nil {
		t.Fatalf("start turn: %v", err)
	}
	if _, err := waitHelperEvent(t, helperLogPath(tm.profile), "prompt", 10*time.Second), error(nil); err != nil {
		t.Fatalf("prompt never started")
	}
	started := time.Now()
	cancelCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := tm.manager.CancelTurn(cancelCtx, stream.TurnID)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("cancellation was not bounded: %s", elapsed)
	}
	if res.Terminal == nil || res.Terminal.Outcome != OutcomeCancelled {
		t.Fatalf("cancel terminal = %+v", res.Terminal)
	}
	if tm.manager.ActiveTurns() != 0 {
		t.Fatalf("turn still active after escalating kill")
	}
}

func TestUnsupportedPromptCapsRejectedBeforeStart(t *testing.T) {
	profile := newTestProfile(t, "text")
	profile.PromptCaps.Image = false
	tm := newTestManager(t, profile)
	sink := newRecordSink()
	req := tm.turnRequest(func(r *TurnRequest) {
		r.Images = []PromptImage{{MediaType: "image/png", Data: []byte("fake")}}
	})
	if _, err := tm.manager.StartTurn(context.Background(), 1, req, sink); !errors.Is(err, ErrTurnPromptCaps) {
		t.Fatalf("error = %v, want ErrTurnPromptCaps", err)
	}
	if _, err := os.Stat(helperLogPath(profile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("agent was started for an unsupported prompt: %v", err)
	}
}

func TestTurnRejectsExplicitOutputTokenCaps(t *testing.T) {
	tm := newTestManager(t, newTestProfile(t, "text"))
	cap := 8
	cases := map[string]func(*TurnRequest){
		"maxTokens":           func(r *TurnRequest) { r.MaxTokens = &cap },
		"maxOutputTokens":     func(r *TurnRequest) { r.MaxOutputTokens = &cap },
		"maxCompletionTokens": func(r *TurnRequest) { r.MaxCompletionTokens = &cap },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			req := tm.turnRequest(mutate)
			if _, err := tm.manager.StartTurn(context.Background(), 1, req, newRecordSink()); !errors.Is(err, ErrTurnTokenCap) {
				t.Fatalf("error = %v, want ErrTurnTokenCap", err)
			}
			if _, err := os.Stat(helperLogPath(tm.profile)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("agent was started for a rejected token cap")
			}
		})
	}
}

func TestMCPAllowlistAndNegotiation(t *testing.T) {
	profile := newTestProfile(t, "text")
	profile.MCP = []MCPServer{{Name: "docs", Transport: "http", URL: "http://127.0.0.1:9/mcp"}}
	tm := newTestManager(t, profile)

	t.Run("unknown server rejected", func(t *testing.T) {
		req := tm.turnRequest(func(r *TurnRequest) { r.MCP = []string{"unapproved"} })
		if _, err := tm.manager.StartTurn(context.Background(), 1, req, newRecordSink()); !errors.Is(err, ErrTurnMCP) {
			t.Fatalf("error = %v, want ErrTurnMCP", err)
		}
	})

	t.Run("allowlisted server negotiated", func(t *testing.T) {
		sink := newRecordSink()
		req := tm.turnRequest(func(r *TurnRequest) { r.MCP = []string{"docs"} })
		start, err := tm.manager.StartTurn(context.Background(), 1, req, sink)
		if err != nil {
			t.Fatalf("start turn: %v", err)
		}
		if len(start.NegotiatedMCP) != 1 || start.NegotiatedMCP[0] != "docs" {
			t.Fatalf("negotiated MCP = %v", start.NegotiatedMCP)
		}
		if result := sink.wait(t, 20*time.Second); result.Outcome != OutcomeSuccess {
			t.Fatalf("terminal = %+v", result)
		}
		entry := waitHelperEvent(t, helperLogPath(profile), "session_new", 5*time.Second)
		servers, _ := entry["mcp"].([]any)
		if len(servers) != 1 || servers[0] != "docs/http" {
			t.Fatalf("agent saw MCP servers %v", entry["mcp"])
		}
	})
}

func TestProbeDiscoversExactOptions(t *testing.T) {
	tm := newTestManager(t, newTestProfile(t, "text"))
	result, err := tm.manager.Probe(context.Background(), 1, ProbeRequest{
		InstanceID:        testInstanceID,
		ProfileID:         tm.profile.ID,
		CredentialVersion: 1,
	})
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if result.AgentVersion != "1.2.3" || result.ACPProtocolVersion != 1 {
		t.Fatalf("probe identity = %+v", result)
	}
	if !result.MCPHTTP || result.MCPSse {
		t.Fatalf("probe MCP caps = http:%v sse:%v", result.MCPHTTP, result.MCPSse)
	}
	if result.CurrentModelOption != "recorder/rec-a" {
		t.Fatalf("current model option = %q", result.CurrentModelOption)
	}
	if len(result.ModelOptions) != 2 || result.ModelOptions[0].Value != "recorder/rec-a" || !result.ModelOptions[0].Default {
		t.Fatalf("model options = %+v", result.ModelOptions)
	}
	if result.Prompt != nil {
		t.Fatalf("probe performed a generation without being asked")
	}
	if indexOf(helperEvents(t, helperLogPath(tm.profile)), "prompt") >= 0 {
		t.Fatalf("probe dispatched a prompt")
	}
	if entries := workspaceEntries(t, tm.dirs); len(entries) != 0 {
		t.Fatalf("probe workspace not erased: %v", entries)
	}
	if leases := tm.creds.StatusAll()[0].Versions[0].Leases; leases != 0 {
		t.Fatalf("probe leaked %d lease(s)", leases)
	}
}

func TestProbeAppliesModelAndOptionalPrompt(t *testing.T) {
	tm := newTestManager(t, newTestProfile(t, "text"))
	result, err := tm.manager.Probe(context.Background(), 1, ProbeRequest{
		InstanceID:        testInstanceID,
		ProfileID:         tm.profile.ID,
		CredentialVersion: 1,
		ModelOption:       "recorder/rec-b",
		Prompt:            "Reply OK",
	})
	if err != nil {
		t.Fatalf("probe: %v", err)
	}
	if result.AppliedModelOption != "recorder/rec-b" {
		t.Fatalf("applied option = %q", result.AppliedModelOption)
	}
	if result.Prompt == nil || result.Prompt.Outcome != OutcomeSuccess || result.Prompt.StopReason != "end_turn" {
		t.Fatalf("probe prompt = %+v", result.Prompt)
	}
	if _, err := tm.manager.Probe(context.Background(), 1, ProbeRequest{
		InstanceID:        testInstanceID,
		ProfileID:         tm.profile.ID,
		CredentialVersion: 1,
		ModelOption:       "recorder/nope",
	}); !errors.Is(err, ErrTurnModelUnpinned) {
		t.Fatalf("invalid option error = %v, want ErrTurnModelUnpinned", err)
	}
}

func TestUnsupportedACPProtocolRejected(t *testing.T) {
	tm := newTestManager(t, newTestProfile(t, "protocol-2"))
	_, err := tm.manager.StartTurn(context.Background(), 1, tm.turnRequest(nil), newRecordSink())
	if !errors.Is(err, ErrTurnProtocol) {
		t.Fatalf("error = %v, want ErrTurnProtocol", err)
	}
}

func TestTurnLimitAndDuplicateTurn(t *testing.T) {
	tm := newTestManager(t, newTestProfile(t, "stall"))
	tm.manager.limits.MaxConcurrent = 1
	sink := newRecordSink()
	first := tm.turnRequest(func(r *TurnRequest) { r.TurnID = "turn-dup" })
	if _, err := tm.manager.StartTurn(context.Background(), 1, first, sink); err != nil {
		t.Fatalf("first start: %v", err)
	}
	if _, err := tm.manager.StartTurn(context.Background(), 1, first, newRecordSink()); !errors.Is(err, ErrTurnDuplicate) {
		t.Fatalf("duplicate error = %v, want ErrTurnDuplicate", err)
	}
	second := tm.turnRequest(func(r *TurnRequest) { r.TurnID = "turn-second" })
	if _, err := tm.manager.StartTurn(context.Background(), 1, second, newRecordSink()); !errors.Is(err, ErrTurnLimit) {
		t.Fatalf("limit error = %v, want ErrTurnLimit", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := tm.manager.CancelTurn(ctx, "turn-dup"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
}

func TestRevokedCredentialRejectsNewTurn(t *testing.T) {
	tm := newTestManager(t, newTestProfile(t, "text"))
	if _, err := tm.creds.Revoke(RevokeRequest{InstanceID: testInstanceID}); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	_, err := tm.manager.StartTurn(context.Background(), 1, tm.turnRequest(nil), newRecordSink())
	if !errors.Is(err, ErrCredentialRevoked) {
		t.Fatalf("error = %v, want ErrCredentialRevoked", err)
	}
}

func TestManagerShutdownCancelsLiveTurns(t *testing.T) {
	tm := newTestManager(t, newTestProfile(t, "stall"))
	sink := newRecordSink()
	if _, err := tm.manager.StartTurn(context.Background(), 1, tm.turnRequest(nil), sink); err != nil {
		t.Fatalf("start turn: %v", err)
	}
	waitHelperEvent(t, helperLogPath(tm.profile), "prompt", 10*time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := tm.manager.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if tm.manager.ActiveTurns() != 0 {
		t.Fatalf("turns still active after shutdown")
	}
	if _, err := tm.manager.StartTurn(context.Background(), 1, tm.turnRequest(nil), newRecordSink()); !errors.Is(err, ErrTurnShuttingDown) {
		t.Fatalf("start after shutdown error = %v", err)
	}
}

func TestTurnTimeoutFailsClosed(t *testing.T) {
	tm := newTestManager(t, newTestProfile(t, "stall"))
	tm.manager.limits.TurnTimeout = 300 * time.Millisecond
	sink := newRecordSink()
	if _, err := tm.manager.StartTurn(context.Background(), 1, tm.turnRequest(nil), sink); err != nil {
		t.Fatalf("start turn: %v", err)
	}
	result := sink.wait(t, 20*time.Second)
	if result.Outcome != OutcomeFailure || result.Failure == nil || result.Failure.Code != "turn_timeout" {
		t.Fatalf("terminal = %+v, want a turn_timeout failure", result)
	}
	if tm.manager.ActiveTurns() != 0 {
		t.Fatalf("timed out turn is still active")
	}
	if entries := workspaceEntries(t, tm.dirs); len(entries) != 0 {
		t.Fatalf("workspace not erased after timeout: %v", entries)
	}
}

func TestAgentStderrSecretIsRedacted(t *testing.T) {
	tm := newTestManager(t, newTestProfile(t, "stderr-secret"))
	_, err := tm.manager.StartTurn(context.Background(), 1, tm.turnRequest(nil), newRecordSink())
	if err == nil {
		t.Fatalf("start turn succeeded although the agent exited")
	}
	if strings.Contains(err.Error(), testSecret) {
		t.Fatalf("error leaked the credential: %v", err)
	}
	// The agent's stdout can close before exec's stderr-copy goroutine drains.
	// A summary is optional on that race; whenever present it must omit content.
	if strings.Contains(err.Error(), "agent stderr:") && !strings.Contains(err.Error(), "content omitted") {
		t.Fatalf("error exposed agent stderr rather than summarizing it: %v", err)
	}
	buffer := newRingBuffer(4096)
	_, _ = buffer.Write([]byte("agent diagnostics: HELPER_API_KEY=" + testSecret + "\n"))
	turn := &activeTurn{stderr: buffer}
	summary := turn.diagnosticsSuffix()
	if !strings.Contains(summary, "content omitted") || strings.Contains(summary, testSecret) {
		t.Fatalf("diagnostics summary is not redacted: %q", summary)
	}
}

func TestReapTimeoutIsBoundedAndReported(t *testing.T) {
	profile := newTestProfile(t, "ignore-signals")
	cmd := exec.Command(profile.Executable)
	cmd.Env = []string{
		"ACPRUNNER_HELPER=1",
		"ACPRUNNER_HELPER_SCENARIO=ignore-signals",
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	configureProcessGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	// waitDone is intentionally never closed: this asserts the bounded
	// escalation path reports a reap timeout instead of hanging.
	turn := &activeTurn{
		id:       "reap-timeout",
		cmd:      cmd,
		waitDone: make(chan struct{}),
		sink:     newRecordSink(),
		cancelCh: make(chan struct{}),
	}
	started := time.Now()
	turn.stopProcessGroup(50 * time.Millisecond)
	elapsed := time.Since(started)
	if elapsed > 2*time.Second {
		t.Fatalf("stopProcessGroup exceeded its bound: %s", elapsed)
	}
	updates, _ := turn.sink.(*recordSink).snapshot()
	sawTimeout := false
	for _, u := range updates {
		if u.Kind == UpdateDiagnostic && u.Diagnostic != nil && u.Diagnostic.Code == "reap_timeout" {
			sawTimeout = true
		}
	}
	if !sawTimeout {
		t.Fatalf("bounded reap timeout was not reported: %+v", updates)
	}
	killProcessGroup(cmd)
	_ = stdin.Close()
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("helper did not reap")
	}
}

func TestManagerSweepsStaleWorkspaces(t *testing.T) {
	root := t.TempDir()
	stale := filepath.Join(root, "t-stale")
	if err := os.MkdirAll(stale, 0o700); err != nil {
		t.Fatalf("create stale workspace: %v", err)
	}
	unrelated := filepath.Join(root, "keep-me")
	if err := os.MkdirAll(unrelated, 0o700); err != nil {
		t.Fatalf("create unrelated dir: %v", err)
	}
	creds, err := OpenCredentialStore(t.TempDir(), 5)
	if err != nil {
		t.Fatalf("open credential store: %v", err)
	}
	defer creds.Close()
	manager, err := NewManager(Identity{RunnerID: "r", Generation: 5}, nil, creds, root, Limits{})
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = manager.Shutdown(ctx)
	}()
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale workspace survived startup sweep")
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatalf("unrelated directory was removed: %v", err)
	}
}

// TestConfigValidation guards the deployment contract the packaging story
// depends on.
func TestConfigValidation(t *testing.T) {
	valid := Config{
		Runner: RunnerConfig{
			ID:             "runner-1",
			Listen:         "0.0.0.0:38441",
			BridgeIdentity: "bridge",
			TLS:            TLSFiles{CertFile: "/c", KeyFile: "/k", ClientCAFile: "/ca"},
			CredentialDir:  "/creds",
			WorkspaceDir:   "/work",
		},
		Profile: []ProfileSpec{{
			ID:            "helper",
			Executable:    "/usr/local/bin/agent",
			AuthMethods:   []string{"api-key"},
			ModelConfigID: "model",
			Permission:    PermissionModes{AllowDeny: true},
			MCPServers: []MCPServerSpec{{
				Name: "docs", Transport: "http", URL: "https://mcp.example.com/mcp",
			}},
		}},
	}
	if err := valid.Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	invalid := valid
	invalid.Profile = append([]ProfileSpec(nil), valid.Profile...)
	invalid.Profile[0].MCPServers = []MCPServerSpec{{Name: "docs", Transport: "sse", URL: "https://mcp.example.com/sse"}}
	if err := invalid.Validate(); err == nil || !strings.Contains(err.Error(), "transport") {
		t.Fatalf("SSE transport accepted: %v", err)
	}
	invalid = valid
	invalid.Profile = append([]ProfileSpec(nil), valid.Profile...)
	invalid.Profile[0].Executable = "agent"
	if err := invalid.Validate(); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("relative executable accepted: %v", err)
	}
	invalid = valid
	invalid.Profile = append([]ProfileSpec(nil), valid.Profile...)
	invalid.Profile[0].MCPServers = []MCPServerSpec{{Name: "docs", Transport: "http", URL: "https://user:pw@mcp.example.com/mcp"}}
	if err := invalid.Validate(); err == nil || !strings.Contains(err.Error(), "credentials") {
		t.Fatalf("MCP URL with embedded credentials accepted: %v", err)
	}
	if got := valid.EffectiveLimits(); got.StartupTimeout != DefaultStartupTimeout || got.MaxConcurrent != DefaultMaxConcurrent {
		t.Fatalf("defaults not applied: %+v", got)
	}
	invalid = valid
	invalid.Limits.TurnTimeout = Duration(30 * time.Minute)
	invalid.Limits.LeaseTTL = Duration(20 * time.Minute)
	if err := invalid.Validate(); err == nil || !strings.Contains(err.Error(), "leaseTTL") {
		t.Fatalf("lease shorter than turn plus cancellation grace accepted: %v", err)
	}
	invalid = valid
	invalid.Profile = append([]ProfileSpec(nil), valid.Profile...)
	invalid.Profile[0].CredentialEnv = "HELPER_API_KEY"
	invalid.Profile[0].Env = map[string]string{"HELPER_API_KEY": "leak"}
	if err := invalid.Validate(); err == nil || !strings.Contains(err.Error(), "credential variable") {
		t.Fatalf("credential variable duplicated in env: %v", err)
	}
	invalid = valid
	invalid.Profile = append([]ProfileSpec(nil), valid.Profile...)
	invalid.Profile[0].EnvPassthrough = []string{"OPENAI_API_KEY"}
	if err := invalid.Validate(); err == nil || !strings.Contains(err.Error(), "secrets") {
		t.Fatalf("provider key passthrough accepted: %v", err)
	}
	example, err := LoadConfig("../../config.acp-runner.example.yml")
	if err != nil {
		t.Fatalf("shipped example config rejected: %v", err)
	}
	if len(example.Profiles()) != 1 || example.Profiles()[0].Env["OPENCODE_DB"] == "" {
		t.Fatalf("example profile did not survive conversion: %+v", example.Profiles())
	}
}

func TestAgentSecretAcrossChunksAndTerminal(t *testing.T) {
	tm := newTestManager(t, newTestProfile(t, "echo-secret"))
	sink := newRecordSink()
	if _, err := tm.manager.StartTurn(context.Background(), 1, tm.turnRequest(nil), sink); err != nil {
		t.Fatal(err)
	}
	result := sink.wait(t, 10*time.Second)
	updates, _ := sink.snapshot()
	var text string
	for _, u := range updates {
		text += u.Text
	}
	if text != "before ****** after" || result.StopReason != "******" || result.Failure == nil || strings.Contains(result.Failure.Message, testSecret) {
		t.Fatal("agent credential was not redacted")
	}
}

func TestCredentialedProbeOccupiesSlotAndRevokes(t *testing.T) {
	tm := newTestManager(t, newTestProfile(t, "stall"))
	tm.manager.limits.MaxConcurrent = 1
	req := ProbeRequest{ProfileID: tm.profile.ID, InstanceID: testInstanceID, CredentialVersion: 1, Prompt: "wait"}
	done := make(chan error, 1)
	go func() { _, err := tm.manager.Probe(context.Background(), 17, req); done <- err }()
	waitHelperEvent(t, helperLogPath(tm.profile), "prompt", 10*time.Second)
	if _, err := tm.manager.Probe(context.Background(), 18, req); !errors.Is(err, ErrTurnLimit) {
		t.Fatalf("concurrency: %v", err)
	}
	revoke, err := tm.creds.Revoke(RevokeRequest{InstanceID: testInstanceID})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ids, err := tm.manager.CancelLeases(ctx, revoke.CancelledLeases)
	if err != nil || len(ids) != 1 {
		t.Fatalf("cancel probe: %v %v", ids, err)
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("revoked probe still active")
	}
}

func TestUpdateCountStopsAgent(t *testing.T) {
	tm := newTestManager(t, newTestProfile(t, "many"))
	tm.manager.limits.MaxUpdates = 2
	sink := newRecordSink()
	if _, err := tm.manager.StartTurn(context.Background(), 1, tm.turnRequest(nil), sink); err != nil {
		t.Fatal(err)
	}
	res := sink.wait(t, 10*time.Second)
	updates, _ := sink.snapshot()
	if len(updates) != 2 || res.Failure == nil || res.Failure.Code != "update_limit" {
		t.Fatalf("limit: updates=%d result=%+v", len(updates), res)
	}
}

func TestProbeReverifiesStagedAuthMethodAgainstProfile(t *testing.T) {
	// A staged version records the auth method it was enrolled with. If the
	// runner's profile inventory is reconfigured and no longer supports that
	// method, a probe must refuse to inject the secret instead of silently
	// verifying it through an auth model the profile no longer declares.
	tm := newTestManager(t, newTestProfile(t, "auth-verify"))
	staged, err := tm.creds.Stage(StageRequest{
		InstanceID:    "inst-authmodel",
		ProfileID:     tm.profile.ID,
		AuthMethod:    "api-key",
		Secret:        "valid-secret",
		GraphRevision: 9,
	})
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	reconfigured := tm.profile
	reconfigured.AuthMethods = []string{"oauth"}
	tm.manager.profiles[tm.profile.ID] = reconfigured

	_, err = tm.manager.Probe(context.Background(), 1, ProbeRequest{
		InstanceID:        "inst-authmodel",
		ProfileID:         tm.profile.ID,
		CredentialVersion: staged.Version,
		StageID:           staged.StageID,
		Prompt:            "Reply with exactly: OK",
	})
	if !errors.Is(err, ErrUnsupportedAuth) {
		t.Fatalf("probe with drifted auth model error = %v, want ErrUnsupportedAuth", err)
	}
	// The refusal happens before any agent process starts.
	for _, event := range helperEvents(t, helperLogPath(tm.profile)) {
		if event == "start" {
			t.Fatal("the rejected probe started an agent process")
		}
	}
}
