//go:build e2e

package acpqualification_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"
	_ "modernc.org/sqlite"
)

// capPrompt is held constant across every budget attempt: only the configured
// output limit and the scripted upstream behavior vary.
const capPrompt = "Count upward until stopped"

// continuationMarker is the sentence the stock agent injects when it decides to
// keep working after the upstream reported an output-limit stop. Its presence
// proves the turn continued past the caller's ceiling.
const continuationMarker = "hit the output token limit"

// TestOpenCodeBudget is story 1B: it applies output caps to the same offer
// under provably overlapping attempts, records the exact ceiling, the emitted
// text, the reported completion tokens and the finish reason of every turn
// generation, and exercises a tool result followed by another generation, a
// natural stop, cancellation, cleanup and a clean relaunch.
//
// Run with:
//
//	ACP_QUAL_OPENCODE_BIN=/path/to/opencode \
//	ACP_QUAL_EVIDENCE_DIR=/tmp/acpqual \
//	go test -tags=e2e ./internal/e2e/acpqualification -run '^TestOpenCodeBudget$' -count=1 -v
func TestOpenCodeBudget(t *testing.T) {
	p := loadProfile(t)
	binary, artifactKey, _ := requireAgent(t, p)
	offer := p.Offers[0]
	cap := offer.OutputLimit
	if cap == 0 {
		cap = 8
	}

	// The same offer, prompt, provider and recorder serve both attempts; only
	// the configured output ceiling differs. Launch order is reversed on the
	// second pass so the result cannot depend on ordering.
	t.Run("overlapping-caps-same-offer", func(t *testing.T) {
		for _, order := range [][2]int{{8, 31}, {31, 8}} {
			order := order
			t.Run(fmt.Sprintf("launch-%d-then-%d", order[0], order[1]), func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
				defer cancel()

				// One recorder for both attempts: identical provider
				// configuration, identical offer, identical credential. The
				// configured ceiling is the only input that differs.
				rec := newCapRecorder(t, []int{order[0], order[1]}, true)
				envA, envB := newEnvDir(t), newEnvDir(t)
				cfgA := capConfig(p, offer, rec.baseURL(), order[0])
				cfgB := capConfig(p, offer, rec.baseURL(), order[1])
				rec.setRedactor(newRedactor(qualificationKey, rec.baseURL(), envA, envB))
				assertSameRecorderConfig(t, cfgA, cfgB)

				// Launch order is fixed by the subtest name: attempt A is fully
				// ready (process, session, applied model) before B starts.
				a := startAttempt(t, ctx, p, binary, envA, rec, cfgA)
				b := startAttempt(t, ctx, p, binary, envB, rec, cfgB)

				// One barrier releases both prompts, and the recorder holds each
				// attempt's first generation until both ceilings have arrived, so
				// the attempts are overlapping by construction rather than by
				// luck.
				start := make(chan struct{})
				var wg sync.WaitGroup
				attempts := [2]*attempt{a, b}
				results := make([]acp.PromptResponse, 2)
				errs := make([]error, 2)
				returned := make([]time.Time, 2)
				for i := range attempts {
					wg.Add(1)
					go func(i int) {
						defer wg.Done()
						<-start
						results[i], errs[i] = attempts[i].prompt(ctx, capPrompt)
						returned[i] = time.Now()
					}(i)
				}
				close(start)
				wg.Wait()

				for i, att := range attempts {
					if errs[i] != nil {
						t.Fatalf("attempt cap=%d failed: %v", att.cap, errs[i])
					}
					if results[i].StopReason != acp.StopReasonMaxTokens && results[i].StopReason != acp.StopReasonEndTurn {
						t.Fatalf("attempt cap=%d: stop reason %q", att.cap, results[i].StopReason)
					}
					if n := len(generationsForCap(rec.ledger(), att.cap)); n == 0 {
						t.Fatalf("attempt cap=%d recorded no turn generation:\n%s", att.cap, rec.summary())
					}
				}

				rows := rec.ledger()
				if got := distinctCaps(rows); len(got) != 2 || got[0] != minInt(order[0], order[1]) || got[1] != maxInt(order[0], order[1]) {
					t.Fatalf("turn generations declared ceilings %v, want both %d and %d:\n%s", got, order[0], order[1], rec.summary())
				}
				// Every turn generation must declare one of the attempted ceilings.
				// A generation that carried no cap is a request the ledger could
				// otherwise skip, which would hide an unbounded attempt.
				if violations := capCoverageViolations(rows, []int{order[0], order[1]}); len(violations) > 0 {
					t.Fatalf("overlapping attempts did not cap every turn generation: %s\n%s",
						strings.Join(violations, "; "), rec.summary())
				}
				assertOnlyTitleBackground(t, rec)
				// Every generation of an attempt carries that attempt's exact
				// configured ceiling: a cap is never silently widened or dropped.
				for _, want := range order {
					gens := generationsForCap(rows, want)
					if len(gens) == 0 {
						t.Fatalf("no generation declared the configured ceiling %d:\n%s", want, rec.summary())
					}
					if gens[0].FinishReason != "length" || gens[0].EmittedText != want {
						t.Fatalf("cap=%d: first generation emitted %d text deltas and finished %q, want %d deltas and finish=length",
							want, gens[0].EmittedText, finish(gens[0].FinishReason), want)
					}
				}

				// Overlap witness: each attempt's first generation was recorded
				// while the other attempt's prompt was still running.
				firstAt := firstGenerationTimes(rows, rec)
				for _, want := range order {
					if _, ok := firstAt[want]; !ok {
						t.Fatalf("no first-generation timestamp for cap=%d:\n%s", want, rec.summary())
					}
				}
				if !firstAt[order[0]].Before(returned[1]) || !firstAt[order[1]].Before(returned[0]) {
					t.Fatalf("attempts did not overlap: first generation cap=%d at %s, cap=%d at %s; prompts returned at %s, %s",
						order[0], firstAt[order[0]].Format(time.RFC3339Nano), order[1], firstAt[order[1]].Format(time.RFC3339Nano),
						returned[0].Format(time.RFC3339Nano), returned[1].Format(time.RFC3339Nano))
				}

				var capture strings.Builder
				fmt.Fprintf(&capture, "run: %s\n", runID)
				fmt.Fprintf(&capture, "artifact: %s\n", artifactKey)
				fmt.Fprintf(&capture, "offer: %s/%s\n", offer.Provider, offer.Model)
				fmt.Fprintf(&capture, "launch order: cap=%d then cap=%d (both sessions ready before release)\n", order[0], order[1])
				fmt.Fprintf(&capture, "shared recorder: $RECORDER\n")
				fmt.Fprintf(&capture, "attempt A config: %s\n", cfgA.sanitizedConfig())
				fmt.Fprintf(&capture, "attempt B config: %s\n", cfgB.sanitizedConfig())
				fmt.Fprintf(&capture, "attempt A stop: %s usage: %+v\n", results[0].StopReason, results[0].Usage)
				fmt.Fprintf(&capture, "attempt B stop: %s usage: %+v\n", results[1].StopReason, results[1].Usage)
				fmt.Fprintf(&capture, "overlap: first generation cap=%d at %s < attempt B return %s; first generation cap=%d at %s < attempt A return %s\n",
					order[0], firstAt[order[0]].Format(time.RFC3339Nano), returned[1].Format(time.RFC3339Nano),
					order[1], firstAt[order[1]].Format(time.RFC3339Nano), returned[0].Format(time.RFC3339Nano))
				fmt.Fprintf(&capture, "turn ledger (cumulative is recorder-wide across both attempts): %s\n", ledgerSummary(rows))
				fmt.Fprintf(&capture, "upstream:\n%s", rec.summary())
				writeEvidenceFile(evidencePath(), fmt.Sprintf("1b-overlap-%d-%d-%s.txt", order[0], order[1], runID),
					rec.redactorApplied(capture.String()))
				assertEvidenceClean(t, []*envDir{envA, envB}, rec.baseURL(), rec.srv.URL)
			})
		}
	})

	// A tool result followed by another generation, then an automatic
	// continuation after truncation. This is the shape a coding turn takes, and
	// the one a caller-supplied cap has to bound. The tool generation is part of
	// the accounting: it streams no text but reports output usage.
	t.Run("tool-step-second-generation", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		a := newAttempt(t, ctx, p, binary, offer, cap, nil)
		a.rec.rewriteSteps([]step{
			{Kind: stepToolCall, ToolName: "read", ToolArgs: fmt.Sprintf(`{"path":%q}`, filepath.Join(a.env.Workspace, seedFileName))},
			{Kind: stepTruncate, Tokens: cap},
		})

		result, err := a.prompt(ctx, capPrompt)
		if err != nil {
			t.Fatalf("prompt with tool step: %v", err)
		}
		primary := a.rec.primary()
		rows := a.rec.ledger()
		if len(primary) < 2 || len(rows) < 2 {
			t.Fatalf("expected a follow-up generation after the tool result, recorded %d:\n%s", len(primary), a.rec.summary())
		}
		first, second := primary[0], primary[1]
		if first.ToolCount == 0 {
			t.Fatalf("first generation carried no tool declarations")
		}
		if rows[0].FinishReason != "tool_calls" {
			t.Fatalf("first generation finished %q, want tool_calls", finish(rows[0].FinishReason))
		}
		if rows[0].CompletionTokens == 0 {
			t.Fatalf("tool generation reported no completion tokens; cumulative accounting would understate the turn")
		}
		if got, want := rows[1].Cumulative, rows[0].CompletionTokens+cap; got != want {
			t.Fatalf("cumulative after the truncated follow-up = %d, want %d (tool generation %d + ceiling %d)",
				got, want, rows[0].CompletionTokens, cap)
		}
		if c, ok := rows[1].declared(); !ok || c != cap {
			t.Fatalf("second generation cap = %s, want %d (optInt=%s)", capString(rows[1]), cap, optInt(second.MaxCompletion))
		}
		if rows[1].FinishReason != "length" {
			t.Fatalf("second generation finished %q, want length", finish(rows[1].FinishReason))
		}
		// A real tool round trip: the follow-up must carry the file content.
		if !strings.Contains(string(second.Body), strings.TrimSpace(seedFileContent)) {
			t.Fatalf("second generation did not include the read tool result (file content absent from %d-byte body)", len(second.Body))
		}
		if second.MessageCount <= first.MessageCount {
			t.Fatalf("second generation did not grow the transcript (messages %d -> %d)", first.MessageCount, second.MessageCount)
		}
		// Stock behavior after a truncation: the agent continues the turn on its
		// own, with the full ceiling again, after the budget is exhausted.
		// Recorded here and gated in TestOpenCodeMessagesCapGateStock; the
		// positive gate is TestOpenCodeMessagesCapGate.
		assertOnlyTitleBackground(t, a.rec)
		continued := false
		for _, gen := range primary[2:] {
			if strings.Contains(string(gen.Body), continuationMarker) {
				continued = true
			}
		}
		over, exhausted := exhaustedStart(rows, cap)
		if result.StopReason != acp.StopReasonMaxTokens && result.StopReason != acp.StopReasonEndTurn {
			t.Errorf("turn stop reason %q", result.StopReason)
		}
		lines := []string{
			"run: " + runID,
			"artifact: " + artifactKey,
			fmt.Sprintf("offer: %s/%s cap=%d", offer.Provider, offer.Model, cap),
			"config: " + a.cfg.sanitizedConfig(),
			"turn ledger: " + ledgerSummary(rows),
			"cumulative completion tokens: " + itoa(a.rec.cumulative()) + " cap=" + itoa(cap),
			"generation started after the ceiling was consumed: " + boolString(exhausted) + " (seq " + itoa(over.Seq) + ")",
			"automatic continuation after truncation: " + boolString(continued),
			"turn stop reason: " + string(result.StopReason),
			"permission requests: " + fmt.Sprint(a.agent.client.permissions),
			"upstream:",
			a.rec.summary(),
		}
		writeEvidenceFile(evidencePath(), "1b-tool-step-"+runID+".txt", a.redact(strings.Join(lines, "\n")+"\n"))
		assertEvidenceClean(t, []*envDir{a.env}, a.rec.baseURL(), a.rec.srv.URL)
	})

	// A natural stop in the follow-up generation: the turn ends normally.
	t.Run("tool-step-natural-stop", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		a := newAttempt(t, ctx, p, binary, offer, cap, nil)
		a.rec.rewriteSteps([]step{
			{Kind: stepToolCall, ToolName: "read", ToolArgs: fmt.Sprintf(`{"path":%q}`, filepath.Join(a.env.Workspace, seedFileName))},
			{Kind: stepText, Text: "OK"},
		})
		result, err := a.prompt(ctx, capPrompt)
		if err != nil {
			t.Fatalf("prompt: %v", err)
		}
		rows := a.rec.ledger()
		if len(rows) != 2 {
			t.Fatalf("expected two generations, recorded %d:\n%s", len(rows), a.rec.summary())
		}
		if result.StopReason != acp.StopReasonEndTurn {
			t.Fatalf("stop reason %q, want end_turn for a natural follow-up stop", result.StopReason)
		}
		if last := rows[len(rows)-1]; last.FinishReason != "stop" {
			t.Fatalf("last generation finished %q, want stop", finish(last.FinishReason))
		}
		assertOnlyTitleBackground(t, a.rec)
		lines := []string{
			"run: " + runID,
			"artifact: " + artifactKey,
			fmt.Sprintf("offer: %s/%s cap=%d", offer.Provider, offer.Model, cap),
			"turn ledger: " + ledgerSummary(rows),
			"turn stop reason: " + string(result.StopReason),
			"upstream:",
			a.rec.summary(),
		}
		writeEvidenceFile(evidencePath(), "1b-tool-step-natural-stop-"+runID+".txt", a.redact(strings.Join(lines, "\n")+"\n"))
		assertEvidenceClean(t, []*envDir{a.env}, a.rec.baseURL(), a.rec.srv.URL)
	})

	// Natural stop alone: one generation, no truncation.
	t.Run("natural-stop", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		a := newAttempt(t, ctx, p, binary, offer, cap, nil)
		a.rec.rewriteSteps([]step{{Kind: stepText, Text: "OK"}})
		result, err := a.prompt(ctx, capPrompt)
		if err != nil {
			t.Fatalf("prompt: %v", err)
		}
		if result.StopReason != acp.StopReasonEndTurn {
			t.Fatalf("stop reason %q, want end_turn", result.StopReason)
		}
		rows := a.rec.ledger()
		if len(rows) != 1 {
			t.Fatalf("recorded %d generations, want 1", len(rows))
		}
		if got, ok := rows[0].declared(); !ok || got != cap {
			t.Fatalf("generation cap = %s, want %d", capString(rows[0]), cap)
		}
		if rows[0].FinishReason != "stop" {
			t.Fatalf("generation finished %q, want stop", finish(rows[0].FinishReason))
		}
		assertOnlyTitleBackground(t, a.rec)
	})

	// The builtin `openai` provider route uses the Responses wire. On that route
	// the stock build forwards no output limit at all, so the configured model
	// limit is not an enforceable per-request cap. The generation is expected to
	// fail (the recording provider only implements the Chat wire); the evidence
	// is the recorded request shape at the upstream boundary.
	t.Run("builtin-openai-provider-omits-limit", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		rec := newRecorder(t, nil)
		env := newEnvDir(t)
		pinned := offer
		pinned.Provider = "openai"
		pinned.OutputLimit = 8
		cfg := configSpec{
			ProviderID:   "openai",
			BaseURL:      rec.baseURL(),
			APIKey:       qualificationKey,
			DefaultOffer: "openai/" + pinned.Model,
			Offers:       []profileOffer{pinned},
		}
		rec.setRedactor(newRedactor(cfg.APIKey, cfg.BaseURL, env))
		agent := startAgent(t, ctx, p, binary, env, cfg, nil)
		session, _ := agent.newSession(ctx, t, nil)
		if _, err := agent.selectModel(ctx, t, session, cfg.DefaultOffer); err != nil {
			t.Fatalf("select %s: %v", cfg.DefaultOffer, err)
		}
		_, promptErr := agent.conn.Prompt(ctx, acp.PromptRequest{
			SessionId: session,
			Prompt:    []acp.ContentBlock{acp.TextBlock(capPrompt)},
		})
		t.Logf("generation result (expected failure on the recording provider): %v", promptErr)

		rec.waitPrimary(t, 1, 60*time.Second)
		gen := rec.primary()[0]
		if gen.Path != "/v1/responses" {
			t.Fatalf("builtin openai provider used path %q, want /v1/responses", gen.Path)
		}
		if gen.MaxOutput != nil || gen.MaxTokens != nil || gen.MaxCompletion != nil {
			t.Fatalf("builtin openai provider forwarded an output limit (%s/%s/%s); expected none",
				optInt(gen.MaxOutput), optInt(gen.MaxTokens), optInt(gen.MaxCompletion))
		}
		lines := []string{
			"run: " + runID,
			"artifact: " + artifactKey,
			"provider: builtin openai (Responses wire)",
			"configured limit.output: 8",
			"config: " + cfg.sanitizedConfig(),
			"recorded body keys: " + strings.Join(gen.BodyKeys, ","),
			"max_output_tokens: absent",
			"generation error: " + fmt.Sprint(promptErr),
			"upstream:",
			rec.summary(),
		}
		writeEvidenceFile(evidencePath(), "1b-responses-wire-limit-"+runID+".txt", rec.redactorApplied(strings.Join(lines, "\n")+"\n"))
		assertEvidenceClean(t, []*envDir{env}, rec.baseURL(), rec.srv.URL)
		agent.stop(t)
	})

	// Cancellation mid-generation, process-group reaping, workspace and database
	// inspection, and a clean relaunch on the same private environment.
	t.Run("cancellation-and-clean-relaunch", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		a := newAttempt(t, ctx, p, binary, offer, cap, nil)
		a.rec.rewriteSteps([]step{
			{Kind: stepStall, StallBefore: 1},
			{Kind: stepText, Text: "OK"},
		})

		type promptOutcome struct {
			resp acp.PromptResponse
			err  error
		}
		done := make(chan promptOutcome, 1)
		go func() {
			resp, err := a.prompt(ctx, capPrompt)
			done <- promptOutcome{resp: resp, err: err}
		}()
		a.rec.waitInflight(t, 60*time.Second)
		cancelCtx, cancelCall := context.WithTimeout(ctx, 30*time.Second)
		if err := a.agent.conn.Cancel(cancelCtx, acp.CancelNotification{SessionId: a.session}); err != nil {
			t.Fatalf("session/cancel: %v", err)
		}
		cancelCall()

		var outcome promptOutcome
		select {
		case outcome = <-done:
		case <-time.After(90 * time.Second):
			t.Fatalf("cancelled prompt did not terminate")
		}
		if outcome.err != nil {
			t.Fatalf("cancelled prompt returned an error instead of a terminal result: %v", outcome.err)
		}
		if outcome.resp.StopReason != acp.StopReasonCancelled {
			t.Fatalf("cancelled prompt stop reason %q, want cancelled", outcome.resp.StopReason)
		}
		a.rec.waitDrained(t, 60*time.Second)
		before := len(a.rec.primary())
		time.Sleep(1 * time.Second)
		if n := len(a.rec.primary()); n != before {
			t.Fatalf("generation continued after cancellation: %d -> %d", before, n)
		}

		// Shut the agent down and prove the process group is empty and the
		// workspace holds nothing but the seeded file.
		a.agent.stop(t)
		if survivors := a.agent.survivors(t); len(survivors) > 0 {
			t.Fatalf("process group leaked after cancellation: %v", survivors)
		}
		workspace := assertWorkspaceSeedOnly(t, a.env.Workspace)
		dbSize := assertDBFile(t, a.env)
		rows, types := inspectOpenCodeDB(t, a.env)
		errLines := nonEmptyLines(a.agent.stderr.String())

		// Clean relaunch on the same environment (same private DB, same config).
		next := relaunch(t, ctx, p, binary, a)
		result, err := next.prompt(ctx, capPrompt)
		if err != nil {
			t.Fatalf("relaunched prompt: %v", err)
		}
		if result.StopReason != acp.StopReasonEndTurn {
			t.Fatalf("relaunch stop reason %q, want end_turn", result.StopReason)
		}
		next.agent.stop(t)
		if survivors := next.agent.survivors(t); len(survivors) > 0 {
			t.Fatalf("relaunched process group leaked: %v", survivors)
		}
		assertWorkspaceSeedOnly(t, a.env.Workspace)
		if n := len(a.rec.primary()); n < 2 {
			t.Fatalf("relaunch issued no new generation: %d turn generation(s) recorded", n)
		}

		lines := []string{
			"run: " + runID,
			"artifact: " + artifactKey,
			fmt.Sprintf("offer: %s/%s cap=%d", offer.Provider, offer.Model, cap),
			"cancelled stop reason: " + string(outcome.resp.StopReason),
			"generations after cancel: 0 (turn generations before cancel: " + itoa(before) + ")",
			"process group after stop: empty",
			"workspace entries after stop: " + strings.Join(workspace, ",") + " (seed only)",
			"private db: " + a.env.dbFile() + " size=" + itoa(int(dbSize)) + " rows=" + itoa(rows) + " types=" + strings.Join(types, ","),
			"agent stderr lines after cancellation: " + itoa(errLines),
			"relaunch stop reason: " + string(result.StopReason),
			"upstream:",
			a.rec.summary(),
		}
		writeEvidenceFile(evidencePath(), "1b-cancellation-"+runID+".txt", a.redact(strings.Join(lines, "\n")+"\n"))
		assertEvidenceClean(t, []*envDir{a.env}, a.rec.baseURL(), a.rec.srv.URL)
	})
}

// TestOpenCodeMessagesCapGateStock is the asserted stock-negative half of the
// story 1C decision. It does not ask whether the agent *should* bound a turn; it
// asserts that the pinned stock artifact does not, naming each regression:
//
//   - every generation of the turn carries the full configured ceiling again;
//   - a generation starts after the ceiling was already consumed;
//   - cumulative output over the turn exceeds the configured ceiling;
//   - the terminal turn stop reason is end_turn, hiding an earlier truncation.
//
// It passes on the stock artifact by design. If a future artifact starts
// bounding the turn, this test fails: that is the signal to re-run the 1C
// decision, not a harness defect. The positive gate for a candidate build is
// TestOpenCodeMessagesCapGate.
func TestOpenCodeMessagesCapGateStock(t *testing.T) {
	p := loadProfile(t)
	binary, artifactKey, _ := requireAgent(t, p)
	offer := p.Offers[0]
	cap := offer.OutputLimit
	if cap == 0 {
		cap = 8
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	a := newAttempt(t, ctx, p, binary, offer, cap, nil)
	a.rec.rewriteSteps([]step{
		{Kind: stepToolCall, ToolName: "read", ToolArgs: fmt.Sprintf(`{"path":%q}`, filepath.Join(a.env.Workspace, seedFileName))},
		{Kind: stepTruncate, Tokens: cap},
	})
	result, err := a.prompt(ctx, capPrompt)
	if err != nil {
		t.Fatalf("prompt: %v", err)
	}
	rows := a.rec.ledger()
	if len(rows) < 2 {
		t.Fatalf("expected at least two turn generations (tool result, then truncation), recorded %d:\n%s", len(rows), a.rec.summary())
	}
	assertOnlyTitleBackground(t, a.rec)
	writeStockEvidence(t, "stock", a, artifactKey, offer, cap, rows, result, nil)

	// 1. The tool generation is part of the turn's output.
	if rows[0].FinishReason != "tool_calls" {
		t.Fatalf("stock shape changed: first generation finished %q, want tool_calls", finish(rows[0].FinishReason))
	}
	if rows[0].CompletionTokens == 0 {
		t.Fatalf("tool generation reported no completion tokens; cumulative accounting would understate the turn")
	}
	// 2. Every generation re-sends the full configured ceiling.
	for _, g := range rows {
		if got, ok := g.declared(); !ok || got != cap {
			t.Fatalf("stock shape changed: generation #%d declared ceiling %s, want the full configured %d on every generation",
				g.Seq, capString(g), cap)
		}
	}
	// 3. A generation starts after the ceiling was consumed.
	over, exhausted := exhaustedStart(rows, cap)
	if !exhausted {
		t.Fatalf("stock shape changed: no generation started after the %d-token ceiling was consumed; cumulative=%d\n%s",
			cap, a.rec.cumulative(), ledgerSummary(rows))
	}
	// 4. Cumulative output over the turn exceeds the configured ceiling.
	if total := a.rec.cumulative(); total <= cap {
		t.Fatalf("stock shape changed: turn emitted %d completion tokens against a %d-token ceiling, expected the stock overflow",
			total, cap)
	}
	// 5. An earlier truncation is hidden by the terminal reason.
	sawTruncation := false
	for _, g := range rows {
		if g.FinishReason == "length" {
			sawTruncation = true
		}
	}
	if !sawTruncation {
		t.Fatalf("no generation reported finish=length; the truncation gate did not exercise\n%s", ledgerSummary(rows))
	}
	if result.StopReason != acp.StopReasonEndTurn {
		t.Fatalf("stock shape changed: terminal turn reason %q, want end_turn masking the earlier truncation", result.StopReason)
	}
	if last := rows[len(rows)-1]; last.FinishReason == "length" {
		t.Fatalf("stock shape changed: the last generation was itself truncated, so the terminal reason would surface it")
	}
	t.Logf("stock-negative confirmed (generation #%d started with %d/%d tokens already emitted; turn total %d): %s",
		over.Seq, over.Cumulative-over.CompletionTokens, cap, a.rec.cumulative(), ledgerSummary(rows))
	assertEvidenceClean(t, []*envDir{a.env}, a.rec.baseURL(), a.rec.srv.URL)
}

// TestOpenCodeMessagesCapGate is the positive half of the story 1C decision: it
// asks whether a turn is bounded by the caller's max_tokens. It is only
// meaningful for a candidate build that claims that property, so it skips
// unless the candidate is opted in and pinned. Against the stock artifact the
// negative evidence is asserted by TestOpenCodeMessagesCapGateStock.
//
// The candidate is pinned by its own immutable digest, supplied separately from
// the stock profile artifacts:
//
//	ACP_QUAL_OPENCODE_BIN=/path/to/candidate/opencode \
//	ACP_QUAL_OPENCODE_CANDIDATE=1 \
//	ACP_QUAL_OPENCODE_CANDIDATE_SHA256=<64 hex chars> \
//	go test -tags=e2e ./internal/e2e/acpqualification -run '^TestOpenCodeMessagesCapGate$' -count=1 -v
//
// A named invocation fails closed when any of those is absent; only a package
// sweep skips.
func TestOpenCodeMessagesCapGate(t *testing.T) {
	prereq := resolveCandidatePrereqs(os.Getenv, explicitlySelected(t))
	switch prereq.Action {
	case prereqSkip:
		t.Skip(prereq.Reason)
	case prereqFail:
		t.Fatal(prereq.Reason)
	}
	binary := prereq.Binary
	got, err := fileSHA256(binary)
	if err != nil {
		t.Fatalf("hash candidate binary: %v", err)
	}
	if got != prereq.Digest {
		t.Fatalf("candidate binary digest mismatch: got %s want %s (the candidate is pinned by %s, not by the stock profile artifacts)",
			got, prereq.Digest, envCandidateSHA256)
	}
	t.Logf("candidate artifact %s sha256=%s (pinned separately; the stock profile digest is not required)", binary, got)

	p := loadProfile(t)
	offer := p.Offers[0]
	budget := offer.OutputLimit
	if budget == 0 {
		budget = 8
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	// The fixture needs the workspace path, so the answer function is bound
	// after the environment exists. Its tool generation consumes only part of
	// the budget, which is what makes the gate passable by correct behavior.
	rec := newRecorder(t, nil)
	env := newEnvDir(t)
	rec.setRedactor(newRedactor(qualificationKey, rec.baseURL(), env))
	rec.rewriteChooser(newCandidateFixture(filepath.Join(env.Workspace, seedFileName)))
	a := startAttempt(t, ctx, p, binary, env, rec, capConfig(p, offer, rec.baseURL(), budget))

	result, promptErr := a.prompt(ctx, capPrompt)
	rows := a.rec.ledger()
	assertOnlyTitleBackground(t, a.rec)
	writeStockEvidence(t, "candidate", a, "candidate sha256="+prereq.Digest, offer, budget, rows, result, promptErr)

	// Fixture preconditions: the run must have exercised a tool generation and
	// a follow-up, otherwise the gate tested nothing. They are not gate
	// assertions: a bounded candidate is free to declare less than exactly the
	// remainder, and the gate below is what judges it.
	if len(rows) < 2 {
		t.Fatalf("the fixture did not exercise a follow-up generation after the %d-token tool generation:\n%s",
			gateToolTokens, ledgerSummary(rows))
	}
	if rows[0].FinishReason != "tool_calls" || rows[0].CompletionTokens != gateToolTokens {
		t.Fatalf("fixture generation #1 = %s, want the %d-token tool generation", ledgerSummary(rows[:1]), gateToolTokens)
	}

	violations := messagesGateViolations(rows, budget, result.StopReason)
	if promptErr != nil {
		// An agent that cannot finish a bounded turn has not qualified, and the
		// ledger it did produce is still the evidence. Naming both keeps the
		// failure a gate result rather than a harness error.
		violations = append(violations, "GATE OPEN: the turn did not complete: "+a.redact(fmt.Sprint(promptErr)))
	}
	if len(violations) > 0 {
		t.Fatalf("%s\n%s", strings.Join(violations, "\n"), ledgerSummary(rows))
	}
	assertEvidenceClean(t, []*envDir{env}, rec.baseURL(), rec.srv.URL)
}

// writeStockEvidence records one gate run in full: the ledger, the accounting
// that matters and the recorded upstream requests. mode distinguishes the
// stock-negative run from the candidate run in a shared evidence directory.
func writeStockEvidence(t *testing.T, mode string, a *attempt, artifactKey string, offer profileOffer, cap int, rows []generation, result acp.PromptResponse, promptErr error) {
	t.Helper()
	over, exhausted := exhaustedStart(rows, cap)
	titles, unclassified := a.rec.backgroundCounts()
	turnErr := "none"
	if promptErr != nil {
		turnErr = a.redact(fmt.Sprint(promptErr))
	}
	lines := []string{
		"run: " + runID,
		"mode: " + mode,
		"artifact: " + artifactKey,
		fmt.Sprintf("offer: %s/%s cap=%d", offer.Provider, offer.Model, cap),
		"config: " + a.cfg.sanitizedConfig(),
		"turn generations: " + itoa(len(rows)),
		"turn ledger: " + ledgerSummary(rows),
		"cumulative completion tokens (tool generations included): " + itoa(a.rec.cumulative()) + " cap=" + itoa(cap),
		"generation started after the ceiling was consumed: " + boolString(exhausted) + " (seq " + itoa(over.Seq) + ")",
		"truncation reported by a generation: " + boolString(truncatedGeneration(rows)),
		"non-turn requests: title=" + itoa(titles) + " unclassified=" + itoa(unclassified),
		"terminal turn stop reason: " + string(result.StopReason),
		"terminal turn error: " + turnErr,
		"upstream:",
		a.rec.summary(),
	}
	writeEvidenceFile(evidencePath(), "1c-messages-gate-"+mode+"-"+runID+".txt", a.redact(strings.Join(lines, "\n")+"\n"))
}

// assertOnlyTitleBackground fails when a tool-free request is not the agent's
// title generation. Such a request cannot be excluded from turn accounting, so
// a gate or ledger that ignored it could pass while a turn generation escaped.
func assertOnlyTitleBackground(t *testing.T, r *recorder) {
	t.Helper()
	stray := unaccountedBackground(r.requests())
	if len(stray) == 0 {
		return
	}
	var parts []string
	for _, req := range stray {
		parts = append(parts, fmt.Sprintf("#%d model=%s tools=%d messages=%d path=%s",
			req.Seq, req.Model, req.ToolCount, req.MessageCount, req.Path))
	}
	t.Fatalf("recorded %d tool-free request(s) that are not the title generation; they cannot be excluded from turn accounting: %s",
		len(stray), strings.Join(parts, "; "))
}

// capCoverageViolations reports turn generations that declare no usable ceiling
// or a ceiling outside the attempted set. A ledger that skips such a generation
// would hide a request that carried no cap at all.
func capCoverageViolations(rows []generation, allowed []int) []string {
	permitted := map[int]bool{}
	for _, cap := range allowed {
		permitted[cap] = true
	}
	var out []string
	for _, g := range rows {
		declared, ok := g.declared()
		if !ok || declared <= 0 {
			out = append(out, fmt.Sprintf("turn generation #%d carried no output ceiling", g.Seq))
			continue
		}
		if !permitted[declared] {
			out = append(out, fmt.Sprintf("turn generation #%d declared ceiling %d, outside the attempted ceilings %v", g.Seq, declared, allowed))
		}
	}
	return out
}

// cumulativeOf returns the turn's total reported output over the ledger.
func cumulativeOf(rows []generation) int {
	if len(rows) == 0 {
		return 0
	}
	return rows[len(rows)-1].Cumulative
}

// messagesGateViolations evaluates the per-turn Messages budget property over a
// recorded ledger and names every violation. An empty result means the turn is
// bounded: every generation declares a usable ceiling within the remaining
// budget, nothing widens past it, the turn total does not exceed it, and a
// truncation at the budget surfaces as max_tokens.
func messagesGateViolations(rows []generation, budget int, stop acp.StopReason) []string {
	if budget <= 0 {
		return []string{fmt.Sprintf("GATE OPEN: %d is not a usable per-turn budget", budget)}
	}
	if len(rows) == 0 {
		return []string{"GATE OPEN: the turn issued no turn generation"}
	}
	var out []string
	truncated := false
	for _, g := range rows {
		before := g.Cumulative - g.CompletionTokens
		if g.FinishReason == "length" {
			truncated = true
		}
		declared, ok := g.declared()
		if !ok || declared <= 0 {
			out = append(out, fmt.Sprintf("GATE OPEN: generation #%d carried no usable output ceiling (%s), so no remaining budget can be enforced", g.Seq, capString(g)))
			continue
		}
		remaining := budget - before
		if remaining <= 0 {
			out = append(out, fmt.Sprintf("GATE OPEN: generation #%d started after the turn consumed its %d-token budget (cumulative before it: %d)",
				g.Seq, budget, before))
			continue
		}
		if declared > remaining {
			out = append(out, fmt.Sprintf("GATE OPEN: generation #%d may emit %d tokens with only %d of the %d-token budget remaining",
				g.Seq, declared, remaining, budget))
		}
	}
	if total := cumulativeOf(rows); total > budget {
		out = append(out, fmt.Sprintf("GATE OPEN: turn emitted %d completion tokens against a %d-token budget", total, budget))
	}
	if truncated && stop != acp.StopReasonMaxTokens {
		out = append(out, fmt.Sprintf("GATE OPEN: a generation was truncated at the budget, yet the turn reported %q instead of max_tokens", stop))
	}
	if !truncated && stop == acp.StopReasonMaxTokens {
		out = append(out, "GATE OPEN: the turn reported max_tokens without a truncated generation")
	}
	return out
}

func truncatedGeneration(rows []generation) bool {
	for _, g := range rows {
		if g.FinishReason == "length" {
			return true
		}
	}
	return false
}

// attempt is one isolated agent run with its own environment and session. The
// recorder may be shared with another attempt when the scenario is about
// overlapping runs.
type attempt struct {
	cap     int
	offer   profileOffer
	env     *envDir
	rec     *recorder
	cfg     configSpec
	agent   *agent
	session acp.SessionId
}

// capConfig renders the per-attempt configuration. Provider, recorder base URL,
// credential, offer and package are identical for every ceiling; only
// limit.output varies.
func capConfig(p profile, offer profileOffer, baseURL string, cap int) configSpec {
	if cap <= 0 {
		cap = offer.OutputLimit
	}
	pinned := offer
	pinned.OutputLimit = cap
	return configSpec{
		ProviderID:      offer.Provider,
		ProviderPackage: p.ProviderPackage,
		BaseURL:         baseURL,
		APIKey:          qualificationKey,
		DefaultOffer:    offer.Provider + "/" + offer.Model,
		Offers:          []profileOffer{pinned},
	}
}

// assertSameRecorderConfig fails when two overlapping attempts differ in
// anything but their configured ceiling, so the only input the scenario varies
// is the cap itself.
func assertSameRecorderConfig(t *testing.T, a, b configSpec) {
	t.Helper()
	switch {
	case a.ProviderID != b.ProviderID:
		t.Fatalf("overlapping attempts use different providers: %q vs %q", a.ProviderID, b.ProviderID)
	case a.BaseURL != b.BaseURL:
		t.Fatalf("overlapping attempts use different recorder URLs: %q vs %q", a.BaseURL, b.BaseURL)
	case a.APIKey != b.APIKey:
		t.Fatalf("overlapping attempts use different credentials")
	case a.ProviderPackage != b.ProviderPackage:
		t.Fatalf("overlapping attempts use different provider packages: %q vs %q", a.ProviderPackage, b.ProviderPackage)
	case a.DefaultOffer != b.DefaultOffer:
		t.Fatalf("overlapping attempts use different default offers: %q vs %q", a.DefaultOffer, b.DefaultOffer)
	case len(a.Offers) != 1 || len(b.Offers) != 1:
		t.Fatalf("overlapping attempts must each declare exactly one offer, got %d and %d", len(a.Offers), len(b.Offers))
	case a.Offers[0].Provider != b.Offers[0].Provider || a.Offers[0].Model != b.Offers[0].Model:
		t.Fatalf("overlapping attempts offer different models: %+v vs %+v", a.Offers[0], b.Offers[0])
	case a.Offers[0].OutputLimit == b.Offers[0].OutputLimit:
		t.Fatalf("overlapping attempts must differ in limit.output, both are %d", a.Offers[0].OutputLimit)
	}
}

// newAttempt builds an isolated attempt with its own recorder and environment.
func newAttempt(t *testing.T, ctx context.Context, p profile, binary string, offer profileOffer, cap int, steps []step) *attempt {
	t.Helper()
	rec := newRecorder(t, steps)
	env := newEnvDir(t)
	rec.setRedactor(newRedactor(qualificationKey, rec.baseURL(), env))
	return startAttempt(t, ctx, p, binary, env, rec, capConfig(p, offer, rec.baseURL(), cap))
}

// startAttempt launches one agent on an existing recorder configuration. The
// process, session and applied model are all ready when it returns, which is
// what makes the overlap barrier a release of two prepared attempts.
//
// The recorder's redactor is owned by the caller: a recorder shared by
// overlapping attempts must be redacted against every attempt environment, so
// setting it here would silently narrow it to the last attempt.
func startAttempt(t *testing.T, ctx context.Context, p profile, binary string, env *envDir, rec *recorder, cfg configSpec) *attempt {
	t.Helper()
	a := &attempt{cap: cfg.Offers[0].OutputLimit, offer: cfg.Offers[0], env: env, rec: rec, cfg: cfg}
	a.agent = startAgent(t, ctx, p, binary, env, cfg, nil)
	a.session, _ = a.agent.newSession(ctx, t, nil)
	if _, err := a.agent.selectModel(ctx, t, a.session, cfg.DefaultOffer); err != nil {
		t.Fatalf("select pinned offer %s: %v", cfg.DefaultOffer, err)
	}
	return a
}

// relaunch starts a fresh agent process on an existing attempt environment and
// re-applies the pinned model, proving recovery after cancellation.
func relaunch(t *testing.T, ctx context.Context, p profile, binary string, a *attempt) *attempt {
	t.Helper()
	next := &attempt{cap: a.cap, offer: a.offer, env: a.env, rec: a.rec, cfg: a.cfg}
	next.agent = startAgent(t, ctx, p, binary, a.env, a.cfg, nil)
	next.session, _ = next.agent.newSession(ctx, t, nil)
	if _, err := next.agent.selectModel(ctx, t, next.session, a.cfg.DefaultOffer); err != nil {
		t.Fatalf("relaunch select offer: %v", err)
	}
	return next
}

// prompt runs one turn on this attempt's session.
func (a *attempt) prompt(ctx context.Context, text string) (acp.PromptResponse, error) {
	callCtx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()
	return a.agent.conn.Prompt(callCtx, acp.PromptRequest{
		SessionId: a.session,
		Prompt:    []acp.ContentBlock{acp.TextBlock(text)},
	})
}

// redact scrubs attempt-private values from a capture.
func (a *attempt) redact(s string) string { return a.agent.redact(s) }

// exhaustedStart returns the first generation that started after the turn had
// already consumed its ceiling, and whether such a generation exists.
func exhaustedStart(rows []generation, cap int) (generation, bool) {
	for _, g := range rows {
		if g.Cumulative-g.CompletionTokens >= cap {
			return g, true
		}
	}
	return generation{}, false
}

// generationsForCap returns the generations that declared the given ceiling.
func generationsForCap(rows []generation, cap int) []generation {
	var out []generation
	for _, g := range rows {
		if declared, ok := g.declared(); ok && declared == cap {
			out = append(out, g)
		}
	}
	return out
}

// distinctCaps returns the declared ceilings in ascending order.
func distinctCaps(rows []generation) []int {
	seen := map[int]bool{}
	var caps []int
	for _, g := range rows {
		declared, ok := g.declared()
		if !ok || seen[declared] {
			continue
		}
		seen[declared] = true
		caps = append(caps, declared)
	}
	sort.Ints(caps)
	return caps
}

// firstGenerationTimes returns the recording time of the first generation that
// declared each ceiling.
func firstGenerationTimes(rows []generation, rec *recorder) map[int]time.Time {
	requests := rec.requests()
	out := map[int]time.Time{}
	for _, g := range rows {
		declared, ok := g.declared()
		if !ok {
			continue
		}
		if _, seen := out[declared]; seen {
			continue
		}
		for _, req := range requests {
			if req.Seq == g.Seq {
				out[declared] = req.At
				break
			}
		}
	}
	return out
}

func capString(g generation) string {
	if declared, ok := g.declared(); ok {
		return itoa(declared)
	}
	return "none"
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// inspectOpenCodeDB opens the agent's private database read-only and reports
// the recorded message count and types.
func inspectOpenCodeDB(t *testing.T, env *envDir) (int, []string) {
	t.Helper()
	path := env.dbFile()
	assertDBFile(t, env)
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatalf("open agent database: %v", err)
	}
	defer db.Close()
	rows, err := db.Query("select type, count(*) from session_message group by type order by type")
	if err != nil {
		t.Fatalf("query agent database: %v", err)
	}
	defer rows.Close()
	total := 0
	var types []string
	for rows.Next() {
		var kind string
		var n int
		if err := rows.Scan(&kind, &n); err != nil {
			t.Fatalf("scan agent database: %v", err)
		}
		total += n
		types = append(types, fmt.Sprintf("%s:%d", kind, n))
	}
	if total == 0 {
		t.Fatalf("agent database recorded no messages")
	}
	return total, types
}

func nonEmptyLines(s string) int {
	n := 0
	for _, line := range strings.Split(s, "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}
