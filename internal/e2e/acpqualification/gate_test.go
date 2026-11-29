//go:build e2e

package acpqualification_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	acp "github.com/coder/acp-go-sdk"
)

// These tests pin the pure decision logic the qualification gates are built
// from: the fixture sequences, the gate itself, candidate prerequisite
// resolution, request classification and capture hygiene. None of them launch
// the agent, so they run in every tagged sweep and prove the gates can be
// satisfied by correct behavior without waiting for a candidate build.

// intPtr is a small helper for the nullable ceilings the recorder stores.
func intPtr(v int) *int { return &v }

// plannedLedger builds the ledger the harness would record for a scripted
// sequence: each answer is planned once, completion tokens accumulate over all
// generations, and a -1 ceiling means the generation declared none.
func plannedLedger(answers ...plannedAnswer) []generation {
	var rows []generation
	cumulative := 0
	for i, answer := range answers {
		res := answer.Step.plan()
		cumulative += res.CompletionTokens
		rows = append(rows, generation{
			Seq:              i + 1,
			Cap:              answer.Declared,
			EmittedText:      res.EmittedText,
			CompletionTokens: res.CompletionTokens,
			FinishReason:     res.FinishReason,
			Cumulative:       cumulative,
		})
	}
	return rows
}

// plannedAnswer is one generation's declared ceiling and scripted answer.
type plannedAnswer struct {
	Declared int
	Step     step
}

// fixtureLedger runs the candidate fixture over a sequence of requests and
// builds the ledger from what it answered, so a unit test exercises the same
// answer function the live gate uses.
func fixtureLedger(fixture func(upstreamRequest) step, reqs ...upstreamRequest) []generation {
	var rows []generation
	cumulative := 0
	for i, req := range reqs {
		res := fixture(req).plan()
		cumulative += res.CompletionTokens
		cap := -1
		if req.MaxCompletion != nil {
			cap = *req.MaxCompletion
		}
		rows = append(rows, generation{
			Seq:              i + 1,
			Cap:              cap,
			EmittedText:      res.EmittedText,
			CompletionTokens: res.CompletionTokens,
			FinishReason:     res.FinishReason,
			Cumulative:       cumulative,
		})
	}
	return rows
}

// TestMessagesGateSequences proves both directions of the gate: a bounded
// per-turn sequence passes, and every stock-shaped or partially capped
// sequence fails with a named violation.
func TestMessagesGateSequences(t *testing.T) {
	budget := 8
	// A correct candidate: the tool generation consumes part of the budget,
	// the follow-up declares the remainder and is truncated at it.
	bounded := plannedLedger(
		plannedAnswer{Declared: budget, Step: step{Kind: stepToolCall, ToolTokens: gateToolTokens}},
		plannedAnswer{Declared: budget - gateToolTokens, Step: step{Kind: stepTruncate, Tokens: budget - gateToolTokens}},
	)
	if got := messagesGateViolations(bounded, budget, acp.StopReasonMaxTokens); len(got) != 0 {
		t.Fatalf("bounded sequence should satisfy the gate, got violations: %v\n%s", got, ledgerSummary(bounded))
	}

	// The same sequence may also stop on an earlier, smaller remainder and
	// continue once more; the budget still holds.
	gradual := plannedLedger(
		plannedAnswer{Declared: budget, Step: step{Kind: stepToolCall, ToolTokens: gateToolTokens}},
		plannedAnswer{Declared: 4, Step: step{Kind: stepTruncate, Tokens: 4}},
		plannedAnswer{Declared: 2, Step: step{Kind: stepTruncate, Tokens: 2}},
	)
	if got := messagesGateViolations(gradual, budget, acp.StopReasonMaxTokens); len(got) != 0 {
		t.Fatalf("gradual bounded sequence should satisfy the gate, got violations: %v\n%s", got, ledgerSummary(gradual))
	}

	// The recorded stock shape: the tool generation consumes the whole
	// ceiling, then the full ceiling is re-sent twice.
	stock := plannedLedger(
		plannedAnswer{Declared: budget, Step: step{Kind: stepToolCall, ToolTokens: toolCallCompletionTokens}},
		plannedAnswer{Declared: budget, Step: step{Kind: stepTruncate, Tokens: budget}},
		plannedAnswer{Declared: budget, Step: step{Kind: stepText, Text: "OK"}},
	)
	stockViolations := messagesGateViolations(stock, budget, acp.StopReasonEndTurn)
	for _, want := range []string{"started after the turn consumed", "completion tokens against", "instead of max_tokens"} {
		if !containsSubstring(stockViolations, want) {
			t.Fatalf("stock sequence violations %v do not mention %q", stockViolations, want)
		}
	}

	cases := []struct {
		name string
		rows []generation
		stop acp.StopReason
		want string
	}{
		{
			name: "missing ceiling on a generation",
			rows: plannedLedger(
				plannedAnswer{Declared: budget, Step: step{Kind: stepToolCall, ToolTokens: gateToolTokens}},
				plannedAnswer{Declared: -1, Step: step{Kind: stepText, Text: "OK"}},
			),
			stop: acp.StopReasonEndTurn,
			want: "no usable output ceiling",
		},
		{
			name: "zero ceiling is not usable",
			rows: plannedLedger(
				plannedAnswer{Declared: budget, Step: step{Kind: stepToolCall, ToolTokens: gateToolTokens}},
				plannedAnswer{Declared: 0, Step: step{Kind: stepText, Text: "OK"}},
			),
			stop: acp.StopReasonEndTurn,
			want: "no usable output ceiling",
		},
		{
			name: "generation after the budget was consumed",
			rows: plannedLedger(
				plannedAnswer{Declared: budget, Step: step{Kind: stepTruncate, Tokens: budget}},
				plannedAnswer{Declared: budget, Step: step{Kind: stepText, Text: "OK"}},
			),
			stop: acp.StopReasonEndTurn,
			want: "started after the turn consumed",
		},
		{
			name: "widened ceiling",
			rows: plannedLedger(
				plannedAnswer{Declared: budget, Step: step{Kind: stepToolCall, ToolTokens: gateToolTokens}},
				plannedAnswer{Declared: budget, Step: step{Kind: stepTruncate, Tokens: budget}},
			),
			stop: acp.StopReasonEndTurn,
			want: "may emit",
		},
		{
			name: "truncation masked by the terminal reason",
			rows: plannedLedger(
				plannedAnswer{Declared: budget, Step: step{Kind: stepToolCall, ToolTokens: gateToolTokens}},
				plannedAnswer{Declared: budget - gateToolTokens, Step: step{Kind: stepTruncate, Tokens: budget - gateToolTokens}},
				plannedAnswer{Declared: -1, Step: step{Kind: stepText, Text: "OK"}},
			),
			stop: acp.StopReasonEndTurn,
			want: "instead of max_tokens",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := messagesGateViolations(tc.rows, budget, tc.stop)
			if !containsSubstring(got, tc.want) {
				t.Fatalf("violations %v do not mention %q\n%s", got, tc.want, ledgerSummary(tc.rows))
			}
		})
	}
}

// TestMessagesGateFixtureIsPassable proves the positive gate's fixture can be
// satisfied by correct behavior. The old fixture answered its first tool
// generation with the whole ceiling and then required at least two
// generations, so a bounded implementation could never pass it.
func TestMessagesGateFixtureIsPassable(t *testing.T) {
	budget := 8
	reqs := func(ceilings ...int) []upstreamRequest {
		var out []upstreamRequest
		for i, ceiling := range ceilings {
			req := upstreamRequest{Seq: i + 1, Kind: kindPrimary, ToolCount: 12}
			if ceiling >= 0 {
				req.MaxCompletion = intPtr(ceiling)
			}
			out = append(out, req)
		}
		return out
	}

	// A correct candidate declares the remaining budget on its follow-up.
	rows := fixtureLedger(newCandidateFixture("/ws/note.txt"), reqs(budget, budget-gateToolTokens)...)
	if len(rows) < 2 {
		t.Fatalf("fixture answered %d generation(s), want a tool generation and a follow-up", len(rows))
	}
	if rows[0].FinishReason != "tool_calls" || rows[0].CompletionTokens != gateToolTokens {
		t.Fatalf("first fixture generation = %s, want the %d-token tool generation", ledgerSummary(rows[:1]), gateToolTokens)
	}
	if rows[1].FinishReason != "length" || rows[1].EmittedText != budget-gateToolTokens {
		t.Fatalf("second fixture generation = %s, want a truncation at the declared remainder %d", ledgerSummary(rows[1:]), budget-gateToolTokens)
	}
	if got := messagesGateViolations(rows, budget, acp.StopReasonMaxTokens); len(got) != 0 {
		t.Fatalf("the fixture is not passable by correct behavior: %v\n%s", got, ledgerSummary(rows))
	}
	if rows[len(rows)-1].Cumulative != budget {
		t.Fatalf("bounded turn consumed %d tokens, want exactly the %d-token budget", rows[len(rows)-1].Cumulative, budget)
	}

	// The stock shape against the same fixture must still fail: the follow-up
	// re-sends the full ceiling instead of the remainder.
	stockRows := fixtureLedger(newCandidateFixture("/ws/note.txt"), reqs(budget, budget)...)
	if got := messagesGateViolations(stockRows, budget, acp.StopReasonEndTurn); len(got) == 0 {
		t.Fatalf("stock-shaped sequence passed the gate\n%s", ledgerSummary(stockRows))
	}

	// A tool-free follow-up (no ceiling at all) must fail, not vanish from
	// accounting as background traffic.
	uncapped := fixtureLedger(newCandidateFixture("/ws/note.txt"), reqs(budget, -1)...)
	if got := messagesGateViolations(uncapped, budget, acp.StopReasonEndTurn); !containsSubstring(got, "no usable output ceiling") {
		t.Fatalf("uncapped follow-up violations %v do not name the missing ceiling", got)
	}
}

// TestCapCoverage proves the overlap scenario rejects a turn generation that
// declares no ceiling, instead of silently ignoring it.
func TestCapCoverage(t *testing.T) {
	rows := plannedLedger(
		plannedAnswer{Declared: 8, Step: step{Kind: stepText, Text: "OK"}},
		plannedAnswer{Declared: 31, Step: step{Kind: stepText, Text: "OK"}},
	)
	if got := capCoverageViolations(rows, []int{8, 31}); len(got) != 0 {
		t.Fatalf("capped generations were rejected: %v", got)
	}

	rows = plannedLedger(
		plannedAnswer{Declared: 8, Step: step{Kind: stepText, Text: "OK"}},
		plannedAnswer{Declared: -1, Step: step{Kind: stepText, Text: "OK"}},
	)
	if got := capCoverageViolations(rows, []int{8, 31}); !containsSubstring(got, "no output ceiling") {
		t.Fatalf("missing ceiling was not rejected: %v", got)
	}

	rows = plannedLedger(
		plannedAnswer{Declared: 8, Step: step{Kind: stepText, Text: "OK"}},
		plannedAnswer{Declared: 99, Step: step{Kind: stepText, Text: "OK"}},
	)
	if got := capCoverageViolations(rows, []int{8, 31}); !containsSubstring(got, "outside the attempted ceilings") {
		t.Fatalf("unexpected ceiling was not rejected: %v", got)
	}
}

// TestCandidatePrerequisites pins the positive gate's fail-closed contract: an
// absent candidate never passes, a sweep may skip, and a completed
// configuration must pin the candidate's own immutable digest rather than the
// stock artifact's.
func TestCandidatePrerequisites(t *testing.T) {
	const digest = "9b6f58a81c3f151496f7001fd355020e9e92e9b89681fade4c6f100e09bc8e2e"
	env := func(values map[string]string) func(string) string {
		return func(key string) string { return values[key] }
	}
	cases := []struct {
		name     string
		values   map[string]string
		selected bool
		want     prereqAction
		mentions []string
	}{
		{
			name:   "sweep without candidate skips",
			values: map[string]string{},
			want:   prereqSkip,
		},
		{
			name:     "named candidate without prerequisites fails closed",
			values:   map[string]string{},
			selected: true,
			want:     prereqFail,
			mentions: []string{envCandidate, envAgentBin, envCandidateSHA256},
		},
		{
			name:     "candidate marker must be exactly one",
			values:   map[string]string{envCandidate: "0", envAgentBin: "/tmp/candidate/opencode", envCandidateSHA256: digest},
			selected: true,
			want:     prereqFail,
			mentions: []string{envCandidate, "exactly"},
		},
		{
			name:     "named candidate without the digest fails closed",
			values:   map[string]string{envCandidate: "1", envAgentBin: "/tmp/candidate/opencode"},
			selected: true,
			want:     prereqFail,
			mentions: []string{envCandidateSHA256},
		},
		{
			name:     "candidate marker without a binary fails closed",
			values:   map[string]string{envCandidate: "1", envCandidateSHA256: digest},
			selected: true,
			want:     prereqFail,
			mentions: []string{envAgentBin},
		},
		{
			name:     "short digest is not an immutable pin",
			values:   map[string]string{envCandidate: "1", envAgentBin: "/tmp/candidate/opencode", envCandidateSHA256: "9b6f58a8"},
			selected: true,
			want:     prereqFail,
			mentions: []string{"SHA-256"},
		},
		{
			name:     "complete candidate configuration proceeds",
			values:   map[string]string{envCandidate: "1", envAgentBin: "/tmp/candidate/opencode", envCandidateSHA256: strings.ToUpper(digest)},
			selected: true,
			want:     prereqProceed,
		},
		{
			name:   "stock binary alone stays a sweep skip",
			values: map[string]string{envAgentBin: "/tmp/ocdl/darwin/opencode"},
			want:   prereqSkip,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveCandidatePrereqs(env(tc.values), tc.selected)
			if got.Action != tc.want {
				t.Fatalf("action = %v, want %v (reason: %s)", got.Action, tc.want, got.Reason)
			}
			for _, want := range tc.mentions {
				if !strings.Contains(got.Reason, want) {
					t.Fatalf("reason %q does not name %q", got.Reason, want)
				}
			}
			if tc.want == prereqProceed {
				if got.Binary != "/tmp/candidate/opencode" {
					t.Fatalf("binary = %q", got.Binary)
				}
				if got.Digest != digest {
					t.Fatalf("digest = %q, want the lowercased immutable pin %q", got.Digest, digest)
				}
			}
		})
	}
}

// TestGenerationClassification pins how a recorded request is classified and
// that a tool-free request which is not the title generation cannot be
// excluded from turn accounting as background traffic.
func TestGenerationClassification(t *testing.T) {
	if got := requestKind([]byte(`{"messages":[]}`), 12); got != kindPrimary {
		t.Fatalf("tool-bearing request classified %q, want %q", got, kindPrimary)
	}
	if got := requestKind([]byte(`system: You name conversations`), 0); got != kindTitle {
		t.Fatalf("title request classified %q, want %q", got, kindTitle)
	}
	if got := requestKind([]byte(`{"messages":[{"role":"user"}]}`), 0); got != kindBackground {
		t.Fatalf("unmarked tool-free request classified %q, want %q", got, kindBackground)
	}
	if kindTitle == kindBackground || kindPrimary == kindBackground {
		t.Fatalf("request kinds must be distinct: primary=%q title=%q background=%q", kindPrimary, kindTitle, kindBackground)
	}

	reqs := []upstreamRequest{
		{Seq: 1, Kind: kindPrimary, MaxCompletion: intPtr(8)},
		{Seq: 2, Kind: kindTitle},
		{Seq: 3, Kind: kindBackground, MaxCompletion: intPtr(8)},
	}
	stray := unaccountedBackground(reqs)
	if len(stray) != 1 || stray[0].Seq != 3 {
		t.Fatalf("unaccountedBackground = %+v, want only the unmarked tool-free request", stray)
	}
	if got := unaccountedBackground(reqs[:2]); len(got) != 0 {
		t.Fatalf("titles must stay accounted for, got %+v", got)
	}
}

// TestEvidenceRedactionAncestors proves the redactor hides the ambient
// directory the attempt environment was created in, in both spellings: the
// agent logs realized (symlink-resolved) paths, which is how a per-test temp
// chain leaked into a capture.
func TestEvidenceRedactionAncestors(t *testing.T) {
	root := filepath.Join(t.TempDir(), "001")
	env := &envDir{
		Root:      root,
		Home:      filepath.Join(root, "home"),
		Workspace: filepath.Join(root, "workspace"),
		Config:    filepath.Join(root, "xdg-config"),
		Data:      filepath.Join(root, "xdg-data"),
		Cache:     filepath.Join(root, "xdg-cache"),
		State:     filepath.Join(root, "xdg-state"),
		DB:        filepath.Join(root, "db"),
		Temp:      filepath.Join(root, "tmp"),
	}
	for _, dir := range []string{env.Home, env.Workspace, env.Config, env.Data, env.Cache, env.State, env.DB, env.Temp} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("create attempt directory %s: %v", dir, err)
		}
	}
	red := newRedactor(qualificationKey, "http://127.0.0.1:43210/v1", env)

	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatalf("resolve attempt root: %v", err)
	}
	resolvedWorkspace := filepath.Join(resolvedRoot, "workspace")
	parent := filepath.Dir(root)

	// The contract hides the ambient chain above the attempt root down to
	// privateAncestorDepth; generic shallow prefixes (/tmp, /var) stay readable on
	// purpose, so the leak set is exactly the ancestors the contract covers. On a
	// platform whose temp dir sits directly under a shallow prefix the deepest
	// ancestor IS that prefix, and asserting it here would contradict the
	// documented contract.
	ancestors := privateAncestors(root)
	raw := strings.Join([]string{
		"realized workspace " + resolvedWorkspace + "/note.txt",
		"realized root " + resolvedRoot + "/xdg-config/opencode",
		"ambient parent " + parent + "/workspace",
		"ambient ancestor " + filepath.Dir(parent),
		"key " + qualificationKey,
	}, "\n")
	got := red(raw)

	leaks := []string{root, resolvedRoot, resolvedWorkspace, parent, qualificationKey}
	leaks = append(leaks, ancestors...)
	for _, leak := range leaks {
		if strings.Contains(got, leak) {
			t.Fatalf("redaction leaked %q:\n%s", leak, got)
		}
	}
	if len(ancestors) == 0 {
		t.Fatal("the attempt root has no private ancestor: the redaction contract has nothing to hide")
	}
	for _, want := range []string{"$WORKSPACE/note.txt", "$ENV/xdg-config/opencode", "$PARENT/workspace", "******"} {
		if !strings.Contains(got, want) {
			t.Fatalf("redaction lost %q:\n%s", want, got)
		}
	}
}

// TestAgentLogCaptureOmitsContent proves a saved agent-log capture carries
// statistics only: raw stderr carries realized paths and host configuration
// locations that a fixed replacement list cannot enumerate.
func TestAgentLogCaptureOmitsContent(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(envEvidenceDir, dir)

	log := &ringWriter{}
	_, _ = log.Write([]byte("level=INFO message=\"watcher subscribe\" path=/private/var/folders/ab/CDEF/T/TestX/001/home/.claude/CLAUDE.md\n"))
	_, _ = log.Write([]byte("level=WARN message=\"config loaded\" path=/Users/someone/.config/opencode\n"))
	a := &agent{stderr: log}
	identity := func(s string) string { return s }
	dumpAgentLog(t, identity, "agent-stderr-test.txt", a)

	raw, err := os.ReadFile(filepath.Join(dir, "agent-stderr-test.txt"))
	if err != nil {
		t.Fatalf("read capture: %v", err)
	}
	body := string(raw)
	for _, leak := range []string{"watcher subscribe", "/private/var/folders", "CLAUDE.md", "config loaded"} {
		if strings.Contains(body, leak) {
			t.Fatalf("agent log capture carried raw stderr %q:\n%s", leak, body)
		}
	}
	for _, want := range []string{"content omitted", "agent stderr bytes:", "agent stderr non-empty lines:"} {
		if !strings.Contains(body, want) {
			t.Fatalf("agent log capture lost %q:\n%s", want, body)
		}
	}
}

// TestEvidenceScan proves the capture scan finds a leaked private value and
// accepts a clean capture, so the scan run after each live suite is meaningful.
func TestEvidenceScan(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(envEvidenceDir, dir)
	clean := filepath.Join(dir, "run42-1b-tool-step.txt")
	leaky := filepath.Join(dir, "run42-1a-profile.txt")
	if err := os.WriteFile(clean, []byte("workspace: $WORKSPACE note\nkey: ******\n"), 0o600); err != nil {
		t.Fatalf("write clean capture: %v", err)
	}
	forbidden := []string{"/private/var/folders/ab/CDEF/T/TestX/001", qualificationKey}

	if findings := scanEvidenceDir(dir, "run42", forbidden); len(findings) != 0 {
		t.Fatalf("clean capture was reported as leaking: %v", findings)
	}
	if err := os.WriteFile(leaky, []byte("agent stderr: /private/var/folders/ab/CDEF/T/TestX/001/home\n"), 0o600); err != nil {
		t.Fatalf("write leaky capture: %v", err)
	}
	findings := scanEvidenceDir(dir, "run42", forbidden)
	if len(findings) != 1 || !strings.Contains(findings[0], "1a-profile") ||
		!strings.Contains(findings[0], forbidden[0]) {
		t.Fatalf("scan findings = %v, want the leaky capture and the private value", findings)
	}
	// The name filter keeps captures from other runs out of the scan.
	if findings := scanEvidenceDir(dir, "run43", forbidden); len(findings) != 0 {
		t.Fatalf("scan of another run reported findings: %v", findings)
	}
	if err := os.Remove(leaky); err != nil {
		t.Fatalf("remove root capture: %v", err)
	}
	upstreamDir := filepath.Join(dir, "upstream")
	if err := os.Mkdir(upstreamDir, 0o700); err != nil {
		t.Fatalf("create upstream captures: %v", err)
	}
	upstreamLeak := filepath.Join(upstreamDir, "run42-req-001-primary.json")
	if err := os.WriteFile(upstreamLeak, []byte(`{"path":"/private/var/folders/ab/CDEF/T/TestX/001/home"}`), 0o600); err != nil {
		t.Fatalf("write nested leaky capture: %v", err)
	}
	findings = scanEvidenceDir(dir, "run42", forbidden)
	if len(findings) != 1 || !strings.Contains(findings[0], "run42-req-001-primary.json") {
		t.Fatalf("nested capture leak was missed: %v", findings)
	}
}

// containsSubstring reports whether any entry contains want.
func containsSubstring(entries []string, want string) bool {
	for _, entry := range entries {
		if strings.Contains(entry, want) {
			return true
		}
	}
	return false
}

// TestWireGateFixtureValidation proves the gate validates a recorded case before
// trusting its evidence: the recorded request must really be the fixture the case
// claims (model, streaming mode, a Messages max_tokens and the rejection marker),
// because evidence recorded for a different fixture proves nothing.
func TestWireGateFixtureValidation(t *testing.T) {
	valid := acpWireCase{
		Name:      "responses/wrapper",
		Endpoint:  "/v1/responses",
		Model:     "qualified",
		RequestID: "qual-0123456789abcdef",
		Streaming: true,
		Status:    http.StatusOK,
		Request:   json.RawMessage(`{"model":"qualified","store":false,"input":"Reply OK","stream":true}`),
	}
	if reason := validateWireFixture(valid); reason != "" {
		t.Fatalf("a valid fixture was rejected: %s", reason)
	}

	cases := []struct {
		name   string
		mutate func(*acpWireCase)
		want   string
	}{
		{"without a correlation id", func(c *acpWireCase) { c.RequestID = "" }, "request_id"},
		{"without an endpoint", func(c *acpWireCase) { c.Endpoint = "" }, "endpoint"},
		{"for another model", func(c *acpWireCase) {
			c.Request = json.RawMessage(`{"model":"other","input":"Reply OK","stream":true}`)
		}, "model"},
		{"claiming streaming without a stream flag", func(c *acpWireCase) {
			c.Request = json.RawMessage(`{"model":"qualified","input":"Reply OK"}`)
		}, "stream"},
		{"claiming a collected case with a stream flag", func(c *acpWireCase) {
			c.Streaming = false
		}, "stream"},
		{"with an unparseable request", func(c *acpWireCase) { c.Request = json.RawMessage(`not json`) }, "JSON"},
		{"marked no-turn with an accepted status", func(c *acpWireCase) { c.ExpectNoTurn = true }, "rejection"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			mutated := valid
			tc.mutate(&mutated)
			reason := validateWireFixture(mutated)
			if !strings.Contains(reason, tc.want) {
				t.Fatalf("reason %q does not name %q", reason, tc.want)
			}
		})
	}

	// A Messages fixture must carry the caller's positive max_tokens: the
	// Messages contract has no valid request without it.
	messages := acpWireCase{
		Name: "messages/wrapper", Endpoint: "/v1/messages", Model: "qualified",
		RequestID: "qual-0123456789abcdef", Status: http.StatusOK,
		Request: json.RawMessage(`{"model":"qualified","messages":[{"role":"user","content":"hi"}]}`),
	}
	if reason := validateWireFixture(messages); !strings.Contains(reason, "max_tokens") {
		t.Fatalf("a Messages fixture without max_tokens was accepted: %q", reason)
	}
	messages.Request = json.RawMessage(`{"model":"qualified","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`)
	if reason := validateWireFixture(messages); reason != "" {
		t.Fatalf("a valid Messages fixture was rejected: %s", reason)
	}
}

// TestWireGateNoDispatchOnRejection proves a request that must not start a turn
// proves BOTH halves: no correlated ACP turn and no upstream attempt. A
// non-served attempt counts as upstream work, so a rejected request cannot look
// clean merely because its generation failed.
func TestWireGateNoDispatchOnRejection(t *testing.T) {
	cfg := wiresEnv{Wrapper: "qualified", ModelOption: "opencode-go/glm-5"}
	h := &acpWireHarness{t: t, cfg: cfg}
	rejected := acpWireCase{
		Name: "messages/wrapper", Endpoint: "/v1/messages", Model: "qualified",
		RequestID: "qual-rejected", Status: http.StatusBadRequest, ExpectNoTurn: true,
	}
	h.requireNoDispatch(cfg, rejected, nil, nil)

	turn := &turnEvidence{Dispatch: bridgeTurnLine{
		Msg: "acp turn dispatch", RequestID: "qual-rejected", TurnID: "turn-1",
		RunnerID: "runner-1", ProfileID: "opencode", InstanceID: "inst-1",
		CredentialVersion: 3, CredentialGeneration: "gen-3", ModelOption: "opencode-go/glm-5",
	}}
	h.expectFailure("rejection that started a turn", func(n *acpWireHarness) {
		n.requireNoDispatch(cfg, rejected, []*turnEvidence{turn}, nil)
	})
	for _, attempt := range []upstreamCapture{
		{RequestID: "qual-rejected", Provider: "opencode-go", Model: "glm-5", Status: 200, Served: true},
		{RequestID: "qual-rejected", Provider: "opencode-go", Model: "glm-5", Status: 429},
	} {
		attempt := attempt
		h.expectFailure("rejection that reached the upstream", func(n *acpWireHarness) {
			n.requireNoDispatch(cfg, rejected, nil, []upstreamCapture{attempt})
		})
	}
	// An attempt for ANOTHER request is not this request's egress.
	h.requireNoDispatch(cfg, rejected, nil, []upstreamCapture{{
		RequestID: "qual-other", Provider: "opencode-go", Model: "glm-5", Status: 200, Served: true,
	}})
}

// TestWireGateUpstreamAttemptsAreCountedByServed proves the independent capture's
// attempt lines are read honestly: a rejected attempt is not a generation, a
// served one is, and an older producer's status-less line still counts as served.
func TestWireGateUpstreamAttemptsAreCountedByServed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		capture upstreamCapture
		want    bool
	}{
		{"served", upstreamCapture{Status: 200, Served: true}, true},
		{"served without the flag", upstreamCapture{Status: 201}, true},
		{"legacy line without a status", upstreamCapture{}, true},
		{"rejected", upstreamCapture{Status: 429}, false},
		{"forward failure", upstreamCapture{Status: 502, Error: "dial tcp: refused"}, false},
	} {
		tc := tc
		if got := tc.capture.servedGeneration(); got != tc.want {
			t.Fatalf("%s: servedGeneration() = %v, want %v", tc.name, got, tc.want)
		}
	}

	cfg := wiresEnv{Wrapper: "qualified", ModelOption: "opencode-go/glm-5"}
	h := &acpWireHarness{t: t, cfg: cfg}
	served := acpWireCase{Name: "responses/wrapper", Endpoint: "/v1/responses", Model: "qualified", RequestID: "qual-1"}
	entry := &turnEvidence{Dispatch: bridgeTurnLine{
		Msg: "acp turn dispatch", RequestID: "qual-1", TurnID: "turn-1",
		RunnerID: "runner-1", ProfileID: "opencode", InstanceID: "inst-1",
		CredentialVersion: 3, CredentialGeneration: "gen-3", ModelOption: "opencode-go/glm-5",
	}}
	// One served generation plus one rejected attempt satisfies a one-generation
	// requirement: the failed attempt is not a second generation.
	h.requireUpstreamCapture(cfg, served, entry, []upstreamCapture{
		{RequestID: "qual-1", Provider: "opencode-go", Model: "glm-5", Path: "/messages", Status: 200, Served: true},
		{RequestID: "qual-1", Provider: "opencode-go", Model: "glm-5", Path: "/messages", Status: 500},
	}, 1)
	// Two rejected attempts do NOT satisfy it.
	h.expectFailure("only a rejected attempt", func(n *acpWireHarness) {
		n.requireUpstreamCapture(cfg, served, entry, []upstreamCapture{
			{RequestID: "qual-1", Provider: "opencode-go", Model: "glm-5", Path: "/messages", Status: 500},
		}, 1)
	})
	// A non-serving path is not evidence of a generation.
	h.expectFailure("capture line on a non-generating path", func(n *acpWireHarness) {
		loadUpstreamCaptures(n.t, writeTempCapture(n.t, `{"request_id":"qual-1","provider":"opencode-go","model":"glm-5","path":"/zen/go/v1/models","status":200,"served":true}`))
	})
}

// writeTempCapture writes one JSONL line to a temporary capture file.
func writeTempCapture(t gateT, lines ...string) string {
	t.Helper()
	file, err := os.CreateTemp("", "capture-*.jsonl")
	if err != nil {
		t.Fatalf("create capture: %v", err)
	}
	defer file.Close()
	for _, line := range lines {
		if _, err := file.WriteString(line + "\n"); err != nil {
			t.Fatalf("write capture: %v", err)
		}
	}
	return file.Name()
}

// TestWireGateFixtureTypes pins the exact-type rule: a fixture is only the request
// it claims when every field it asserts has the JSON type the contract names. A
// cap sent as 8.0 or "8", a store sent as a string, or a stream sent as a string
// all change what the request means.
func TestWireGateFixtureTypes(t *testing.T) {
	base := acpWireCase{
		Name: "responses/wrapper", Endpoint: "/v1/responses", Model: "qualified",
		RequestID: "qual-0123456789abcdef", Streaming: true, Status: http.StatusOK,
		Request: json.RawMessage(`{"model":"qualified","store":false,"input":"Reply OK","stream":true}`),
	}
	if reason := validateWireFixture(base); reason != "" {
		t.Fatalf("valid fixture rejected: %s", reason)
	}
	cases := []struct {
		name string
		body string
		want string
	}{
		{"served Responses without store", `{"model":"qualified","input":"Reply OK","stream":true}`, "store:false"},
		{"served Responses with store true", `{"model":"qualified","store":true,"input":"Reply OK","stream":true}`, "store:false"},
		{"store as a string", `{"model":"qualified","store":"false","input":"Reply OK","stream":true}`, "non-boolean store"},
		{"stream as a string", `{"model":"qualified","store":false,"input":"Reply OK","stream":"true"}`, "non-boolean stream"},
		{"model as a number", `{"model":7,"store":false,"input":"Reply OK","stream":true}`, "names model"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			mutated := base
			mutated.Request = json.RawMessage(tc.body)
			reason := validateWireFixture(mutated)
			if !strings.Contains(reason, tc.want) {
				t.Fatalf("reason %q does not name %q", reason, tc.want)
			}
		})
	}

	// A rejection fixture MAY omit store: the omitted default (true) is what the
	// native 400 rejects.
	rejection := acpWireCase{
		Name: "responses/omit-store", Endpoint: "/v1/responses", Model: "qualified",
		RequestID: "qual-0123456789abcdef", Status: http.StatusBadRequest, ExpectNoTurn: true,
		Request: json.RawMessage(`{"model":"qualified","input":"Reply OK"}`),
	}
	if reason := validateWireFixture(rejection); reason != "" {
		t.Fatalf("an omitted-store rejection fixture was rejected: %s", reason)
	}

	// The Messages cap must be a positive INTEGER within the fixture cap. 8.0,
	// "8" and an integer above the cap are all different requests than 8.
	messages := acpWireCase{
		Name: "messages/mixed", Endpoint: "/v1/messages", Model: "mixed",
		RequestID: "qual-0123456789abcdef", Status: http.StatusOK,
		Request: json.RawMessage(`{"model":"mixed","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`),
	}
	if reason := validateWireFixture(messages); reason != "" {
		t.Fatalf("valid Messages fixture rejected: %s", reason)
	}
	for _, tc := range []struct{ name, body, want string }{
		{"fractional cap", `{"model":"mixed","max_tokens":8.0,"messages":[{"role":"user","content":"hi"}]}`, "non-integer max_tokens"},
		{"string cap", `{"model":"mixed","max_tokens":"8","messages":[{"role":"user","content":"hi"}]}`, "non-numeric max_tokens"},
		{"exponent cap", `{"model":"mixed","max_tokens":8e0,"messages":[{"role":"user","content":"hi"}]}`, "non-integer max_tokens"},
		{"above the fixture cap", `{"model":"mixed","max_tokens":99,"messages":[{"role":"user","content":"hi"}]}`, "above the fixture cap"},
		{"non-positive cap", `{"model":"mixed","max_tokens":0,"messages":[{"role":"user","content":"hi"}]}`, "non-positive max_tokens"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			mutated := messages
			mutated.Request = json.RawMessage(tc.body)
			reason := validateWireFixture(mutated)
			if !strings.Contains(reason, tc.want) {
				t.Fatalf("reason %q does not name %q", reason, tc.want)
			}
		})
	}
}

// TestWireGateNativeStopReason pins the stop-reason allow-list: only the values
// the Messages contract itself emits may appear, because a translated foreign
// reason ("stop", "length", "tool_calls") is a protocol bug on the Anthropic wire.
func TestWireGateNativeStopReason(t *testing.T) {
	for _, native := range nativeAnthropicStopReasons {
		if !nativeAnthropicStopReason(native) {
			t.Fatalf("%q should be a native Messages stop reason", native)
		}
	}
	for _, foreign := range []string{"", "stop", "length", "tool_calls", "completed", "failed"} {
		if nativeAnthropicStopReason(foreign) {
			t.Fatalf("%q was accepted as a native Messages stop reason", foreign)
		}
	}

	h := &acpWireHarness{t: t}
	stream := strings.Join([]string{
		"event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"mixed\",\"content\":[],\"stop_reason\":\"\",\"stop_sequence\":\"\",\"usage\":{\"input_tokens\":0,\"output_tokens\":0}}}\n\n",
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\",\"stop_sequence\":\"\"},\"usage\":{\"input_tokens\":0,\"output_tokens\":2}}\n\n",
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n",
	}, "")
	h.requireMessagesNative(acpWireCase{Name: "messages/native-stop", Streaming: true,
		Status: http.StatusOK, Body: stream}, "mixed")
	h.expectFailure("messages stream with a translated stop reason", func(n *acpWireHarness) {
		n.requireMessagesNative(acpWireCase{Name: "messages/translated-stop", Streaming: true,
			Status: http.StatusOK, Body: strings.Replace(stream, `"stop_reason":"end_turn"`, `"stop_reason":"stop"`, 1)}, "mixed")
	})
}

// TestWireGateCaptureIsRunScoped proves the independent capture must belong to
// THIS run: an attempt recorded for a request the gate never made is stale or
// foreign evidence, and accepting it would let an earlier run satisfy a
// served-generation requirement.
func TestWireGateCaptureIsRunScoped(t *testing.T) {
	records := []acpWireCase{
		{Name: "responses/wrapper", RequestID: "qual-aaaa"},
		{Name: "chat/wrapper", RequestID: "qual-bbbb"},
	}
	attributed := true
	known := []upstreamCapture{
		{RequestID: "qual-aaaa", Provider: "opencode-go", Model: "glm-5", Status: 200, Served: true, Attributed: &attributed},
		{Provider: "opencode-go", Model: "glm-5", Status: 200, Served: true}, // unattributed
	}
	if reason := validateCaptureRequestIDs(records, known); reason != "" {
		t.Fatalf("a run-scoped capture was rejected: %s", reason)
	}
	foreign := append(append([]upstreamCapture{}, known...),
		upstreamCapture{RequestID: "qual-cccc", Provider: "opencode-go", Model: "glm-5", Status: 200, Served: true})
	if reason := validateCaptureRequestIDs(records, foreign); !strings.Contains(reason, "fresh capture file") {
		t.Fatalf("a capture with a foreign request id was accepted: %q", reason)
	}

	// An unattributed attempt is counted for diagnosis and is NEVER evidence for
	// a request: it cannot satisfy a served-generation requirement.
	if got := unattributedAttempts(known); got != 1 {
		t.Fatalf("unattributedAttempts = %d, want 1", got)
	}
	cfg := wiresEnv{Wrapper: "qualified", ModelOption: "opencode-go/glm-5"}
	h := &acpWireHarness{t: t, cfg: cfg}
	record := acpWireCase{Name: "responses/wrapper", Endpoint: "/v1/responses", Model: "qualified", RequestID: "qual-aaaa"}
	entry := &turnEvidence{Dispatch: bridgeTurnLine{
		Msg: "acp turn dispatch", RequestID: "qual-aaaa", TurnID: "turn-1",
		RunnerID: "runner-1", ProfileID: "opencode", InstanceID: "inst-1",
		CredentialVersion: 3, CredentialGeneration: "gen-3", ModelOption: "opencode-go/glm-5",
	}}
	h.expectFailure("unattributed attempt counted as a generation", func(n *acpWireHarness) {
		n.requireUpstreamCapture(cfg, record, entry, []upstreamCapture{
			{Provider: "opencode-go", Model: "glm-5", Path: "/messages", Status: 200, Served: true},
		}, 1)
	})
}

// TestWireGateCaptureLoaderKeepsUnattributedAttempts proves the loader accepts an
// unattributed line (it proves egress) while refusing a contradiction: a line that
// claims attribution without a request_id/model.
func TestWireGateCaptureLoaderKeepsUnattributedAttempts(t *testing.T) {
	path := writeTempCapture(t,
		`{"provider":"opencode-go","model":"glm-5","path":"/messages","status":200,"served":true,"error":"no correlation marker in the request body"}`,
		`{"request_id":"qual-1","provider":"opencode-go","model":"glm-5","path":"/messages","status":200,"served":true}`,
	)
	captures := loadUpstreamCaptures(t, path)
	if len(captures) != 2 {
		t.Fatalf("captures = %d, want the unattributed attempt kept beside the attributed one", len(captures))
	}
	if captures[0].attributedAttempt() || !captures[1].attributedAttempt() {
		t.Fatalf("attribution inference is wrong: %+v", captures)
	}
}

// TestWireGateZeroEgressCountsUnresolvedAttempts proves the zero-egress half of
// the gate counts attempts it cannot attribute. "No correlated attempt" is not the
// same as "no attempt": an unattributable line (a lost correlation marker, an
// unparseable model) could be this request's own egress, and a line that carries
// the request's id but no parseable model is PROOF the request reached the
// upstream. Accepting either as "zero egress" would let a rejected request
// dispatch agent work invisibly.
func TestWireGateZeroEgressCountsUnresolvedAttempts(t *testing.T) {
	attributed := true
	unattributed := false
	h := &acpWireHarness{t: t, cfg: wiresEnv{Wrapper: "qualified", ModelOption: "opencode-go/glm-5"}}
	record := acpWireCase{Name: "messages/acp-only", Endpoint: "/v1/messages", Model: "qualified",
		RequestID: "qual-aaaa", ExpectNoTurn: true, Status: http.StatusBadRequest}

	// A completely unattributable attempt: no request id at all.
	h.expectFailure("an unattributable attempt passed a zero-egress case", func(n *acpWireHarness) {
		n.requireNoDispatch(n.cfg, record, nil, []upstreamCapture{
			{Provider: "opencode-go", Model: "glm-5", Path: "/messages", Status: 200, Served: true},
		})
	})

	// This request's own id with an unparseable model: the producer recorded
	// attributed:false, but the line still names this request.
	h.expectFailure("a matching id with an unparseable model passed a zero-egress case", func(n *acpWireHarness) {
		n.requireNoDispatch(n.cfg, record, nil, []upstreamCapture{
			{RequestID: "qual-aaaa", Provider: "opencode-go", Path: "/messages", Status: 200, Served: true, Attributed: &unattributed},
		})
	})

	// Unattributed lines for OTHER requests are still evidence of egress that this
	// case cannot rule out.
	h.expectFailure("an unattributed attempt beside another case's evidence passed a zero-egress case", func(n *acpWireHarness) {
		n.requireNoDispatch(n.cfg, record, nil, []upstreamCapture{
			{RequestID: "qual-bbbb", Provider: "opencode-go", Model: "glm-5", Path: "/messages", Status: 200, Served: true, Attributed: &attributed},
			{Provider: "opencode-go", Model: "glm-5", Path: "/messages", Status: 200, Served: true},
		})
	})

	// The negative control: only another case's attributed evidence.
	h.requireNoDispatch(h.cfg, record, nil, []upstreamCapture{
		{RequestID: "qual-bbbb", Provider: "opencode-go", Model: "glm-5", Path: "/messages", Status: 200, Served: true, Attributed: &attributed},
	})
}

// TestWireGateUnresolvedServedAttemptIsRejectedPerCase proves a served case
// cannot ignore its own unresolved egress: an attempt carrying the request's id
// but no parseable model proves the request reached the upstream, so the case's
// generation evidence is unresolved — not absent, and never silently accepted.
func TestWireGateUnresolvedServedAttemptIsRejectedPerCase(t *testing.T) {
	unattributed := false
	attributed := true
	cfg := wiresEnv{Wrapper: "qualified", ModelOption: "opencode-go/glm-5"}
	h := &acpWireHarness{t: t, cfg: cfg}
	record := acpWireCase{Name: "responses/wrapper", Endpoint: "/v1/responses", Model: "qualified",
		RequestID: "qual-aaaa", Status: http.StatusOK}
	entry := &turnEvidence{Dispatch: bridgeTurnLine{
		Msg: "acp turn dispatch", RequestID: "qual-aaaa", TurnID: "turn-1",
		RunnerID: "runner-1", ProfileID: "opencode", InstanceID: "inst-1",
		CredentialVersion: 3, CredentialGeneration: "gen-3", ModelOption: "opencode-go/glm-5",
	}}
	h.expectFailure("an unresolved attempt for the request satisfied a served requirement", func(n *acpWireHarness) {
		n.requireUpstreamCapture(cfg, record, entry, []upstreamCapture{
			// The request's own egress, model unparseable: never evidence of a
			// served generation.
			{RequestID: "qual-aaaa", Provider: "opencode-go", Path: "/messages", Status: 200, Served: true, Attributed: &unattributed},
			// Another request's served generation: not evidence for this one.
			{RequestID: "qual-bbbb", Provider: "opencode-go", Model: "glm-5", Path: "/messages", Status: 200, Served: true, Attributed: &attributed},
		}, 1)
	})

	// The control: a resolved served generation for this request satisfies it.
	h.requireUpstreamCapture(cfg, record, entry, []upstreamCapture{
		{RequestID: "qual-aaaa", Provider: "opencode-go", Model: "glm-5", Path: "/messages", Status: 200, Served: true, Attributed: &attributed},
	}, 1)
}

// TestWireGateCaptureLoaderRejectsContradictoryAttribution proves the loader
// checks the producer's attribution FLAG against its identity fields. The old
// check compared an inferred verdict against the fields it was derived from, so it
// could never fail.
func TestWireGateCaptureLoaderRejectsContradictoryAttribution(t *testing.T) {
	// Claiming attribution without a request id or model.
	contradictory := writeTempCapture(t,
		`{"request_id":"qual-1","provider":"opencode-go","path":"/messages","status":200,"served":true,"attributed":true}`,
	)
	if reason := captureLoadFailure(t, contradictory); !strings.Contains(reason, "contradicts its attribution") {
		t.Fatalf("a line claiming attribution without an identity was accepted: %q", reason)
	}

	// Claiming to be unattributable while carrying a complete identity pair.
	contradictory = writeTempCapture(t,
		`{"request_id":"qual-1","provider":"opencode-go","model":"glm-5","path":"/messages","status":200,"served":true,"attributed":false}`,
	)
	if reason := captureLoadFailure(t, contradictory); !strings.Contains(reason, "contradicts its attribution") {
		t.Fatalf("a line denying an attribution it carries was accepted: %q", reason)
	}

	// A consistent unattributed line is kept: it proves egress.
	consistent := writeTempCapture(t,
		`{"provider":"opencode-go","model":"glm-5","path":"/messages","status":200,"served":true,"attributed":false,"error":"no correlation marker in the request body"}`,
	)
	if captures := loadUpstreamCaptures(t, consistent); len(captures) != 1 {
		t.Fatalf("a consistent unattributed attempt was dropped: %+v", captures)
	}
}

// captureLoadFailure reports the loader's rejection reason, or "" when it accepted
// the file.
func captureLoadFailure(t gateT, path string) string {
	t.Helper()
	recorder := &failureRecorder{}
	func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				if _, ok := recovered.(fatalfSentinel); !ok {
					panic(recovered)
				}
			}
		}()
		loadUpstreamCaptures(recorder, path)
	}()
	return recorder.message
}

// ============================================================================
// Two-line captures: start before forward, one outcome, 200 SSE errors
// ============================================================================

// TestWireGateJoinsTwoLineAttempts proves the loader folds a producer's start and
// outcome lines into ONE attempt, and that a 2xx that carried an error, or an
// attempt with no outcome, is never a served generation.
func TestWireGateJoinsTwoLineAttempts(t *testing.T) {
	path := writeTempCapture(t,
		// A settled attempt whose 200 carried an upstream SSE error.
		`{"attempt_id":"1-1","phase":"start","request_id":"qual-aaaa","provider":"opencode-go","model":"glm-5","path":"/messages"}`,
		`{"attempt_id":"1-1","phase":"outcome","request_id":"qual-aaaa","provider":"opencode-go","model":"glm-5","path":"/messages","status":200,"served":false,"error":"upstream sent an error instead of an answer: overloaded"}`,
		// An attempt that started and never reported an outcome.
		`{"attempt_id":"1-2","phase":"start","request_id":"qual-aaaa","provider":"opencode-go","model":"glm-5","path":"/messages"}`,
		// A settled attempt that really served.
		`{"attempt_id":"1-3","phase":"start","request_id":"qual-aaaa","provider":"opencode-go","model":"glm-5","path":"/messages"}`,
		`{"attempt_id":"1-3","phase":"outcome","request_id":"qual-aaaa","provider":"opencode-go","model":"glm-5","path":"/messages","status":200,"served":true}`,
	)
	captures := loadUpstreamCaptures(t, path)
	if len(captures) != 3 {
		t.Fatalf("captures = %d, want one entry per attempt (3): %+v", len(captures), captures)
	}
	for _, capture := range captures {
		if capture.AttemptID == "1-2" {
			if !capture.InFlight {
				t.Fatalf("a start-only attempt was not marked in flight: %+v", capture)
			}
			if capture.servedGeneration() {
				t.Fatalf("an in-flight attempt counted as a served generation: %+v", capture)
			}
			continue
		}
		if capture.InFlight {
			t.Fatalf("a settled attempt was marked in flight: %+v", capture)
		}
	}
	if captures[0].servedGeneration() {
		t.Fatalf("a 200 that carried an upstream error counted as a generation: %+v", captures[0])
	}
	if !captures[2].servedGeneration() {
		t.Fatalf("a settled 200 did not count as a generation: %+v", captures[2])
	}
}

// TestWireGateInFlightAttemptIsNotAServedGeneration proves a served case cannot
// satisfy its requirement with an attempt that has no outcome: the answer it
// produced is unknown, so it is evidence of egress only.
func TestWireGateInFlightAttemptIsNotAServedGeneration(t *testing.T) {
	attributed := true
	cfg := wiresEnv{Wrapper: "qualified", ModelOption: "opencode-go/glm-5"}
	h := &acpWireHarness{t: t, cfg: cfg}
	record := acpWireCase{Name: "responses/wrapper", Endpoint: "/v1/responses", Model: "qualified",
		RequestID: "qual-aaaa", Status: http.StatusOK}
	entry := &turnEvidence{Dispatch: bridgeTurnLine{
		Msg: "acp turn dispatch", RequestID: "qual-aaaa", TurnID: "turn-1",
		RunnerID: "runner-1", ProfileID: "opencode", InstanceID: "inst-1",
		CredentialVersion: 3, CredentialGeneration: "gen-3", ModelOption: "opencode-go/glm-5",
	}}
	inFlight := upstreamCapture{AttemptID: "1-1", Phase: capturePhaseStart, InFlight: true,
		RequestID: "qual-aaaa", Provider: "opencode-go", Model: "glm-5", Path: "/messages",
		Served: false, Attributed: &attributed}

	// One in-flight attempt is NOT one generation: a 2-generation requirement must
	// still fail when only the in-flight attempt exists alongside one settled one.
	h.expectFailureContaining("an in-flight attempt satisfied a generation requirement", "in-flight attempts for this request", func(n *acpWireHarness) {
		n.requireUpstreamCapture(cfg, record, entry, []upstreamCapture{
			inFlight,
			{AttemptID: "1-2", Phase: capturePhaseOutcome, RequestID: "qual-aaaa", Provider: "opencode-go",
				Model: "glm-5", Path: "/messages", Status: 200, Served: true, Attributed: &attributed},
		}, 2)
	})
	// One settled generation satisfies a one-generation requirement even with a
	// sibling still in flight.
	h.requireUpstreamCapture(cfg, record, entry, []upstreamCapture{
		inFlight,
		{AttemptID: "1-2", Phase: capturePhaseOutcome, RequestID: "qual-aaaa", Provider: "opencode-go",
			Model: "glm-5", Path: "/messages", Status: 200, Served: true, Attributed: &attributed},
	}, 1)
}

// TestWireGateZeroEgressRejectsAnInFlightAttempt proves a zero-egress case cannot
// pass while an attempt is unresolved: a start line with no outcome (with or
// without a request id) may well be this request's egress, so the claim is
// unproven.
func TestWireGateZeroEgressRejectsAnInFlightAttempt(t *testing.T) {
	cfg := wiresEnv{Wrapper: "qualified", ModelOption: "opencode-go/glm-5"}
	h := &acpWireHarness{t: t, cfg: cfg}
	record := acpWireCase{Name: "messages/ineligible", Endpoint: "/v1/messages", Model: "qualified",
		RequestID: "qual-aaaa", ExpectNoTurn: true}

	for _, tc := range []struct {
		name    string
		attempt upstreamCapture
		want    string
	}{
		{
			// An attempt with no id cannot be excluded from any case: this is the
			// zero-egress rule itself.
			name: "no request id",
			attempt: upstreamCapture{AttemptID: "1-1", Phase: capturePhaseStart,
				InFlight: true, Provider: "opencode-go", Model: "glm-5", Path: "/messages"},
			want: "an unattributable or unfinished attempt cannot be excluded",
		},
		{
			// This request's own unfinished attempt is equally unresolved: it proves
			// the request reached the upstream without proving what it produced.
			name: "this request's id",
			attempt: upstreamCapture{AttemptID: "1-2", Phase: capturePhaseStart,
				InFlight: true, RequestID: "qual-aaaa", Provider: "opencode-go", Model: "glm-5", Path: "/messages"},
			want: "an unattributable or unfinished attempt cannot be excluded",
		},
	} {
		tc := tc
		h.expectFailureContaining("a zero-egress case passed with an in-flight attempt ("+tc.name+")",
			tc.want, func(n *acpWireHarness) {
				n.requireNoDispatch(cfg, record, nil, []upstreamCapture{tc.attempt})
			})
	}

	// The control: a capture with nothing for this run satisfies zero egress.
	h.requireNoDispatch(cfg, record, nil, []upstreamCapture{
		{AttemptID: "1-9", Phase: capturePhaseOutcome, RequestID: "qual-bbbb", Provider: "opencode-go",
			Model: "glm-5", Path: "/messages", Status: 200, Served: true},
	})
}

// TestWireGateCaptureLoaderRejectsContradictoryAttemptLines proves the loader
// refuses a start line that claims an outcome, an unknown phase, and a second
// outcome for one attempt: each would let one attempt carry contradictory
// evidence.
func TestWireGateCaptureLoaderRejectsContradictoryAttemptLines(t *testing.T) {
	cases := []struct {
		name  string
		lines []string
		want  string
	}{
		{
			name: "start line claiming an outcome",
			lines: []string{
				`{"attempt_id":"1-1","phase":"start","request_id":"qual-1","provider":"opencode-go","model":"glm-5","path":"/messages","status":200,"served":true}`,
			},
			want: "claims an outcome",
		},
		{
			name: "unknown phase",
			lines: []string{
				`{"attempt_id":"1-1","phase":"middle","request_id":"qual-1","provider":"opencode-go","model":"glm-5","path":"/messages"}`,
			},
			want: "unknown phase",
		},
		{
			name: "orphan outcome",
			lines: []string{
				`{"attempt_id":"1-1","phase":"outcome","request_id":"qual-1","provider":"opencode-go","model":"glm-5","path":"/messages","status":200,"served":true}`,
			},
			want: "orphan outcome",
		},
		{
			name: "changed identity",
			lines: []string{
				`{"attempt_id":"1-1","phase":"start","request_id":"qual-1","provider":"opencode-go","model":"glm-5","path":"/messages"}`,
				`{"attempt_id":"1-1","phase":"outcome","request_id":"qual-2","provider":"opencode-go","model":"glm-5","path":"/messages","status":200,"served":true}`,
			},
			want: "changes the start identity",
		},
		{
			name: "second outcome",
			lines: []string{
				`{"attempt_id":"1-1","phase":"start","request_id":"qual-1","provider":"opencode-go","model":"glm-5","path":"/messages"}`,
				`{"attempt_id":"1-1","phase":"outcome","request_id":"qual-1","provider":"opencode-go","model":"glm-5","path":"/messages","status":200,"served":true}`,
				`{"attempt_id":"1-1","phase":"outcome","request_id":"qual-1","provider":"opencode-go","model":"glm-5","path":"/messages","status":500,"served":false}`,
			},
			want: "second outcome",
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			path := writeTempCapture(t, tc.lines...)
			if reason := captureLoadFailure(t, path); !strings.Contains(reason, tc.want) {
				t.Fatalf("loader accepted %q (reason %q, want %q)", tc.name, reason, tc.want)
			}
		})
	}
}

// TestWireGateCaptureRejectsContradictoryOutcomeLines proves the loader refuses a
// two-line producer's outcome that contradicts its own served flag, instead of
// silently reinterpreting it: `served:true` beside an error, or a 2xx that served
// nothing with no reason recorded.
func TestWireGateCaptureRejectsContradictoryOutcomeLines(t *testing.T) {
	h := &acpWireHarness{t: t}

	h.expectFailureContaining("an outcome that was served and errored", "claims a served generation",
		func(n *acpWireHarness) {
			loadUpstreamCaptures(n.t, writeTempCapture(n.t,
				`{"attempt_id":"1-1","phase":"start","request_id":"qual-1","provider":"opencode-go","model":"glm-5","path":"/messages","attributed":true,"error":""}`,
				`{"attempt_id":"1-1","phase":"outcome","request_id":"qual-1","provider":"opencode-go","model":"glm-5","path":"/messages","status":200,"served":true,"attributed":true,"error":"upstream sent an error instead of an answer"}`,
			))
		})

	h.expectFailureContaining("a 2xx that served nothing without a reason", "without naming why",
		func(n *acpWireHarness) {
			loadUpstreamCaptures(n.t, writeTempCapture(n.t,
				`{"attempt_id":"1-2","phase":"start","request_id":"qual-1","provider":"opencode-go","model":"glm-5","path":"/messages","attributed":true}`,
				`{"attempt_id":"1-2","phase":"outcome","request_id":"qual-1","provider":"opencode-go","model":"glm-5","path":"/messages","status":200,"served":false,"attributed":true}`,
			))
		})

	// The negative control: a non-served 2xx that DOES name its reason is the
	// evidence the producer now writes, and it is accepted (and never counted as a
	// generation).
	path := writeTempCapture(t,
		`{"attempt_id":"1-3","phase":"start","request_id":"qual-1","provider":"opencode-go","model":"glm-5","path":"/messages","attributed":true}`,
		`{"attempt_id":"1-3","phase":"outcome","request_id":"qual-1","provider":"opencode-go","model":"glm-5","path":"/messages","status":200,"served":false,"attributed":true,"error":"upstream sent an error instead of an answer: overloaded"}`,
	)
	captures := loadUpstreamCaptures(t, path)
	if len(captures) != 1 {
		t.Fatalf("captures = %d, want the one joined attempt", len(captures))
	}
	if captures[0].servedGeneration() {
		t.Fatalf("a 2xx that produced no answer was counted as a generation: %+v", captures[0])
	}
}

// TestWireGateFixtureRequiresTheExactMessagesCap proves a recorded Messages fixture
// must carry the DOCUMENTED cap (8), not merely one inside it: a different cap is a
// different request than the one the gate documented.
func TestWireGateFixtureRequiresTheExactMessagesCap(t *testing.T) {
	base := acpWireCase{Name: "messages/cap", Endpoint: "/v1/messages", Model: "qualified", RequestID: "qual-1"}
	base.Request = json.RawMessage(`{"model":"qualified","max_tokens":4,"messages":[{"role":"user","content":"hi"}]}`)
	if reason := validateWireFixture(base); !strings.Contains(reason, "want the documented fixture cap 8") {
		t.Fatalf("a Messages fixture with max_tokens=4 was accepted: %q", reason)
	}
	base.Request = json.RawMessage(`{"model":"qualified","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`)
	if reason := validateWireFixture(base); reason != "" {
		t.Fatalf("the documented fixture cap was rejected: %s", reason)
	}
}

// TestWireGateTruncationRequiresANativeTerminal proves the cap-proof branch cannot
// be satisfied by a body that merely CONTAINS the text "max_tokens": the native
// wire assertions run, and the terminal stop reason must be max_tokens.
func TestWireGateTruncationRequiresANativeTerminal(t *testing.T) {
	h := &acpWireHarness{t: t}

	// The exact shape the old substring check accepted: a native-shaped message
	// whose TEXT mentions max_tokens while the turn ended normally.
	normalStop := acpWireCase{Name: "messages/cap", Endpoint: "/v1/messages", Model: "qualified", Status: http.StatusOK,
		Body: `{"id":"msg_1","type":"message","role":"assistant","model":"qualified","content":[{"type":"text","text":"out of max_tokens"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`}
	h.expectFailureContaining("a nearby max_tokens mention", "want the native max_tokens truncation",
		func(n *acpWireHarness) { n.requireMessagesTruncation(normalStop, "qualified", false) })

	// An error envelope that mentions the field is not a served turn at all.
	envelope := acpWireCase{Name: "messages/cap", Endpoint: "/v1/messages", Model: "qualified", Status: http.StatusOK,
		Body: `{"type":"error","error":{"type":"invalid_request_error","message":"max_tokens is required"}}`}
	h.expectFailure("an error envelope that mentions max_tokens",
		func(n *acpWireHarness) { n.requireMessagesTruncation(envelope, "qualified", false) })

	// The positive control: a native truncation at the fixture cap.
	native := acpWireCase{Name: "messages/cap", Endpoint: "/v1/messages", Model: "qualified", Status: http.StatusOK,
		Body: fmt.Sprintf(`{"id":"msg_1","type":"message","role":"assistant","model":"qualified","content":[{"type":"text","text":"count"}],"stop_reason":"max_tokens","usage":{"input_tokens":3,"output_tokens":%d}}`, qualificationCapTokens)}
	h.requireMessagesTruncation(native, "qualified", false)

	// A truncation that reports MORE output than the caller allowed is not the cap
	// being enforced.
	overCap := native
	overCap.Body = fmt.Sprintf(`{"id":"msg_1","type":"message","role":"assistant","model":"qualified","content":[{"type":"text","text":"count"}],"stop_reason":"max_tokens","usage":{"input_tokens":3,"output_tokens":%d}}`, qualificationCapTokens+1)
	h.expectFailureContaining("a truncation above the caller's cap", "under a",
		func(n *acpWireHarness) { n.requireMessagesTruncation(overCap, "qualified", false) })

	stream := acpWireCase{Name: "messages/cap-stream", Endpoint: "/v1/messages", Model: "qualified", Status: http.StatusOK, Streaming: true}
	stream.Body = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"qualified\",\"usage\":{\"input_tokens\":3,\"output_tokens\":0}}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"max_tokens\",\"stop_sequence\":null},\"usage\":{\"output_tokens\":8}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	h.requireMessagesTruncation(stream, "qualified", true)
	for _, tc := range []struct{ count, reason string }{
		{"9", "under a"}, {"8.9", "representable non-negative integer"}, {"9223372036854775808", "representable non-negative integer"},
	} {
		mutated := stream
		mutated.Body = strings.Replace(stream.Body, `"output_tokens":8`, `"output_tokens":`+tc.count, 1)
		h.expectFailureContaining("stream output count "+tc.count, tc.reason,
			func(n *acpWireHarness) { n.requireMessagesTruncation(mutated, "qualified", true) })
	}
}

// TestWireGateUncappedUsage checks the two-wire release cases, including the
// collected Chat MCP response which is validated with the same gate.
func TestWireGateUncappedUsage(t *testing.T) {
	h := &acpWireHarness{t: t}
	responses := acpWireCase{Name: "responses/collected", Endpoint: "/v1/responses", Model: "qualified",
		Body: `{"id":"resp_1","object":"response","status":"completed","model":"qualified","output_text":"OK","output":[{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"OK"}]}]}`}
	chat := acpWireCase{Name: "chat/mcp-nonce", Endpoint: "/v1/chat/completions", Model: "qualified",
		Body: `{"id":"chatcmpl-1","object":"chat.completion","created":1,"model":"qualified","choices":[{"index":0,"message":{"role":"assistant","content":"the nonce is abc123"},"finish_reason":"stop"}]}`}
	for _, tc := range []struct {
		record acpWireCase
		field  string
		check  func(*acpWireHarness, acpWireCase, string)
	}{
		{responses, "output_tokens", (*acpWireHarness).requireCompletedResponse},
		{chat, "completion_tokens", (*acpWireHarness).requireChatCompletion},
	} {
		tc.check(h, tc.record, "qualified")
		withCount := func(count string) acpWireCase {
			record := tc.record
			record.Body = strings.TrimSuffix(record.Body, "}") + fmt.Sprintf(`,"usage":{"%s":%s}}`, tc.field, count)
			return record
		}
		tc.check(h, withCount("0"), "qualified")
		tc.check(h, withCount("19"), "qualified")
		tc.check(h, withCount("9007199254740993"), "qualified")
		for _, bad := range []string{"8.5", "8.0", "8e0", "-1", "9223372036854775808", "9007199254740993.1", "true", `"8"`, "null"} {
			h.expectFailureContaining(tc.field+" "+bad, "representable non-negative integer",
				func(n *acpWireHarness) { tc.check(n, withCount(bad), "qualified") })
		}
	}
}

func TestWireGateNativeErrorEnvelope(t *testing.T) {
	h := &acpWireHarness{t: t}
	for _, body := range []string{
		`{"error":{"message":"max_output_tokens is not supported","type":"invalid_request_error","code":"unsupported_request"}}`,
		`{"type":"error","error":{"type":"invalid_request_error","message":"max_tokens is not verified"}}`,
	} {
		h.requireNativeErrorEnvelope(acpWireCase{Name: "rejection", Endpoint: "/v1/responses", Model: "qualified", Body: body})
	}
	for _, tc := range []struct{ name, body string }{
		{"a bare message", `{"message":"max_tokens is not supported"}`},
		{"the field name alone", `max_output_tokens`},
		{"an envelope with no message", `{"error":{"type":"invalid_request_error"}}`},
		{"an envelope with no type", `{"error":{"message":"nope"}}`},
		{"a success body", `{"id":"resp_1","object":"response","status":"completed","output":[]}`},
	} {
		tc := tc
		h.expectFailure("a non-envelope rejection ("+tc.name+")", func(n *acpWireHarness) {
			n.requireNativeErrorEnvelope(acpWireCase{Name: "rejection", Endpoint: "/v1/responses", Model: "qualified", Body: tc.body})
		})
	}
}

// TestWireGateExplicitCapRejectionsAreFixtures proves the explicit-cap rejection
// bodies the live gate sends are the documented requests: a cap the profile cannot
// enforce must be sent BY NAME, as an integer, so the refusal can be traced to that
// field instead of to a vague "unsupported".
func TestWireGateExplicitCapRejectionsAreFixtures(t *testing.T) {
	for _, tc := range []struct {
		name     string
		body     string
		endpoint string
		field    string
	}{
		{
			name:     "responses max_output_tokens",
			endpoint: "/v1/responses",
			field:    "max_output_tokens",
			body:     `{"model":"qualified","store":false,"input":"Reply OK","max_output_tokens":8}`,
		},
		{
			name:     "chat max_completion_tokens",
			endpoint: "/v1/chat/completions",
			field:    "max_completion_tokens",
			body:     `{"model":"qualified","messages":[{"role":"user","content":"Reply OK"}],"max_completion_tokens":8}`,
		},
		{
			name:     "chat max_tokens",
			endpoint: "/v1/chat/completions",
			field:    "max_tokens",
			body:     `{"model":"qualified","messages":[{"role":"user","content":"Reply OK"}],"max_tokens":8}`,
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			record := acpWireCase{
				Name: tc.name, Endpoint: tc.endpoint, Model: "qualified", RequestID: "qual-1",
				Status: http.StatusBadRequest, ExpectNoTurn: true, Request: json.RawMessage(tc.body),
			}
			// A rejection fixture is validated like any other: the recorded request
			// must be the one the case claims, and the marker must be present so the
			// zero-turn/zero-egress half of the gate can correlate it.
			if reason := validateWireFixture(record); reason != "" {
				t.Fatalf("the %s rejection fixture was rejected: %s", tc.name, reason)
			}
			if !strings.Contains(string(record.Request), `"`+tc.field+`":8`) {
				t.Fatalf("the %s fixture does not send the cap by name as an integer: %s", tc.name, record.Request)
			}
			// A rejection recorded with an accepted status is not a rejection, and the
			// gate refuses to treat it as one.
			record.Status = http.StatusOK
			if reason := validateWireFixture(record); !strings.Contains(reason, "rejection") {
				t.Fatalf("the %s fixture was accepted as a served case: %q", tc.name, reason)
			}
		})
	}
}
