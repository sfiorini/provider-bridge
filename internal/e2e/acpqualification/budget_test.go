//go:build e2e

package acpqualification_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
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
// under overlapping attempts, records the exact ceiling at the upstream
// boundary on every generation, and exercises a tool result followed by
// another generation, a natural stop, cancellation and a clean relaunch.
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

	// The same offer, the same prompt and the same provider are used for both
	// attempts; only the configured output limit differs. Launch order is
	// reversed on the second pass so the result cannot depend on ordering.
	t.Run("concurrent-caps-same-offer", func(t *testing.T) {
		for _, order := range [][2]int{{8, 31}, {31, 8}} {
			order := order
			t.Run(fmt.Sprintf("order-%d-then-%d", order[0], order[1]), func(t *testing.T) {
				t.Parallel()
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
				defer cancel()

				a := newAttempt(t, ctx, p, binary, offer, order[0], []step{{Kind: stepTruncate, Tokens: order[0]}})
				b := newAttempt(t, ctx, p, binary, offer, order[1], []step{{Kind: stepTruncate, Tokens: order[1]}})

				var wg sync.WaitGroup
				results := make([]acp.PromptResponse, 2)
				errs := make([]error, 2)
				for i, att := range []*attempt{a, b} {
					wg.Add(1)
					go func(i int, att *attempt) {
						defer wg.Done()
						results[i], errs[i] = att.prompt(ctx, capPrompt)
					}(i, att)
				}
				wg.Wait()

				for i, att := range []*attempt{a, b} {
					if errs[i] != nil {
						t.Fatalf("attempt cap=%d failed: %v", att.cap, errs[i])
					}
					primary := att.rec.primary()
					if len(primary) == 0 {
						t.Fatalf("attempt cap=%d recorded no turn generation", att.cap)
					}
					for _, gen := range primary {
						if gen.MaxCompletion == nil {
							t.Fatalf("attempt cap=%d: a generation carried no max_completion_tokens (wire keys %v)", att.cap, gen.BodyKeys)
						}
						if *gen.MaxCompletion != att.cap {
							t.Fatalf("attempt cap=%d: generation #%d carried max_completion_tokens=%d, want the exact ceiling %d",
								att.cap, gen.Seq, *gen.MaxCompletion, att.cap)
						}
					}
					// The first generation must be truncated at the ceiling and
					// reported as max_tokens when it is the terminal step.
					emitted := att.rec.emitted()
					if emitted[0] != att.cap {
						t.Fatalf("attempt cap=%d: first generation emitted %d tokens, want %d", att.cap, emitted[0], att.cap)
					}
					if results[i].StopReason != acp.StopReasonMaxTokens && results[i].StopReason != acp.StopReasonEndTurn {
						t.Fatalf("attempt cap=%d: stop reason %q", att.cap, results[i].StopReason)
					}
				}
				aEmitted, bEmitted := a.rec.emitted(), b.rec.emitted()
				evidence(t, "1b-concurrent-"+fmt.Sprint(order[0])+"-"+fmt.Sprint(order[1])+".txt",
					"artifact: "+artifactKey,
					"offer: "+offer.Provider+"/"+offer.Model,
					"caps: "+fmt.Sprint(order[0])+","+fmt.Sprint(order[1]),
					"attempt A config: "+a.cfg.sanitizedConfig(),
					"attempt B config: "+b.cfg.sanitizedConfig(),
					"attempt A generations: "+fmt.Sprint(len(a.rec.primary()))+" caps="+capsOf(a.rec.primary())+" emitted="+fmt.Sprint(aEmitted),
					"attempt B generations: "+fmt.Sprint(len(b.rec.primary()))+" caps="+capsOf(b.rec.primary())+" emitted="+fmt.Sprint(bEmitted),
					"attempt A stop: "+string(results[0].StopReason)+" usage: "+fmt.Sprintf("%+v", results[0].Usage),
					"attempt B stop: "+string(results[1].StopReason)+" usage: "+fmt.Sprintf("%+v", results[1].Usage),
					"attempt A upstream:", a.rec.summary(),
					"attempt B upstream:", b.rec.summary(),
				)
			})
		}
	})

	// A tool result followed by another generation, then an automatic
	// continuation after truncation. This is the shape a coding turn takes, and
	// the one a caller-supplied cap has to bound.
	t.Run("tool-step-second-generation", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		cap := offer.OutputLimit
		if cap == 0 {
			cap = 8
		}
		a := newAttempt(t, ctx, p, binary, offer, cap, nil)
		a.rec.rewriteSteps([]step{
			{Kind: stepToolCall, ToolName: "read", ToolArgs: fmt.Sprintf(`{"path":%q}`, filepath.Join(a.env.Workspace, "note.txt"))},
			{Kind: stepTruncate, Tokens: cap},
		})

		result, err := a.prompt(ctx, capPrompt)
		if err != nil {
			t.Fatalf("prompt with tool step: %v", err)
		}
		primary := a.rec.primary()
		if len(primary) < 2 {
			t.Fatalf("expected a follow-up generation after the tool result, recorded %d:\n%s", len(primary), a.rec.summary())
		}
		first, second := primary[0], primary[1]
		if first.MaxCompletion == nil || *first.MaxCompletion != cap {
			t.Fatalf("first generation cap = %s, want %d", optInt(first.MaxCompletion), cap)
		}
		if first.ToolCount == 0 {
			t.Fatalf("first generation carried no tool declarations")
		}
		if second.MaxCompletion == nil {
			t.Fatalf("second generation carried no max_completion_tokens; the agent stopped enforcing the cap after a tool result")
		}
		// A real tool round trip: the follow-up must carry the file content.
		if !strings.Contains(string(second.Body), "qualification workspace note") {
			t.Fatalf("second generation did not include the read tool result (file content absent from %d-byte body)", len(second.Body))
		}
		if second.MessageCount <= first.MessageCount {
			t.Fatalf("second generation did not grow the transcript (messages %d -> %d)", first.MessageCount, second.MessageCount)
		}
		// Stock behavior after a truncation: the agent continues the turn on its
		// own, with the full ceiling again. Recorded here, gated in
		// TestOpenCodeMessagesCapGate.
		continued := false
		for _, gen := range primary[2:] {
			if strings.Contains(string(gen.Body), continuationMarker) {
				continued = true
			}
		}
		if result.StopReason != acp.StopReasonMaxTokens && result.StopReason != acp.StopReasonEndTurn {
			t.Errorf("turn stop reason %q", result.StopReason)
		}
		emitted := a.rec.emitted()
		evidence(t, "1b-tool-step.txt",
			"artifact: "+artifactKey,
			"offer: "+offer.Provider+"/"+offer.Model+" cap="+fmt.Sprint(cap),
			"config: "+a.cfg.sanitizedConfig(),
			"generations: "+fmt.Sprint(len(primary))+" caps="+capsOf(primary),
			"emitted text deltas per generation: "+fmt.Sprint(emitted),
			"cumulative emitted: "+fmt.Sprint(sum(emitted))+" cap="+fmt.Sprint(cap),
			"automatic continuation after truncation: "+boolString(continued),
			"turn stop reason: "+string(result.StopReason),
			"permission requests: "+fmt.Sprint(a.agent.client.permissions),
			"upstream:", a.rec.summary(),
		)
	})

	// A natural stop in the follow-up generation: the turn ends normally.
	t.Run("tool-step-natural-stop", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		cap := offer.OutputLimit
		if cap == 0 {
			cap = 8
		}
		a := newAttempt(t, ctx, p, binary, offer, cap, nil)
		a.rec.rewriteSteps([]step{
			{Kind: stepToolCall, ToolName: "read", ToolArgs: fmt.Sprintf(`{"path":%q}`, filepath.Join(a.env.Workspace, "note.txt"))},
			{Kind: stepText, Text: "OK"},
		})
		result, err := a.prompt(ctx, capPrompt)
		if err != nil {
			t.Fatalf("prompt: %v", err)
		}
		primary := a.rec.primary()
		if len(primary) != 2 {
			t.Fatalf("expected two generations, recorded %d:\n%s", len(primary), a.rec.summary())
		}
		if result.StopReason != acp.StopReasonEndTurn {
			t.Fatalf("stop reason %q, want end_turn for a natural follow-up stop", result.StopReason)
		}
		evidence(t, "1b-masking.txt",
			"artifact: "+artifactKey,
			"offer: "+offer.Provider+"/"+offer.Model+" cap="+fmt.Sprint(cap),
			"generations: 2 caps="+capsOf(primary),
			"turn stop reason: "+string(result.StopReason),
			"upstream:", a.rec.summary(),
		)
	})

	// Natural stop alone: one generation, no truncation.
	t.Run("natural-stop", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		a := newAttempt(t, ctx, p, binary, offer, offer.OutputLimit, nil)
		a.rec.rewriteSteps([]step{{Kind: stepText, Text: "OK"}})
		result, err := a.prompt(ctx, capPrompt)
		if err != nil {
			t.Fatalf("prompt: %v", err)
		}
		if result.StopReason != acp.StopReasonEndTurn {
			t.Fatalf("stop reason %q, want end_turn", result.StopReason)
		}
		primary := a.rec.primary()
		if len(primary) != 1 {
			t.Fatalf("recorded %d generations, want 1", len(primary))
		}
		if primary[0].MaxCompletion == nil || *primary[0].MaxCompletion != offer.OutputLimit {
			t.Fatalf("generation cap = %s, want %d", optInt(primary[0].MaxCompletion), offer.OutputLimit)
		}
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
		primary := rec.primary()
		gen := primary[0]
		if gen.Path != "/v1/responses" {
			t.Fatalf("builtin openai provider used path %q, want /v1/responses", gen.Path)
		}
		if gen.MaxOutput != nil || gen.MaxTokens != nil || gen.MaxCompletion != nil {
			t.Fatalf("builtin openai provider forwarded an output limit (%s/%s/%s); expected none",
				optInt(gen.MaxOutput), optInt(gen.MaxTokens), optInt(gen.MaxCompletion))
		}
		evidence(t, "1b-responses-wire-limit.txt",
			"artifact: "+artifactKey,
			"provider: builtin openai (Responses wire)",
			"configured limit.output: 8",
			"config: "+cfg.sanitizedConfig(),
			"recorded body keys: "+strings.Join(gen.BodyKeys, ","),
			"max_output_tokens: absent",
			"generation error: "+fmt.Sprint(promptErr),
			"upstream:", rec.summary(),
		)
		agent.stop(t)
	})

	// Cancellation mid-generation, process-group reaping, database inspection
	// and a clean relaunch on the same private environment.
	t.Run("cancellation-and-clean-relaunch", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		a := newAttempt(t, ctx, p, binary, offer, offer.OutputLimit, nil)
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

		// Shut the agent down and prove the process group is empty.
		a.agent.stop(t)
		if survivors := a.agent.survivors(t); len(survivors) > 0 {
			t.Fatalf("process group leaked after cancellation: %v", survivors)
		}
		rows, types := inspectOpenCodeDB(t, a.env)
		workspace := listWorkspace(t, a.env.Workspace)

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
		evidence(t, "1b-cancellation.txt",
			"artifact: "+artifactKey,
			"offer: "+offer.Provider+"/"+offer.Model+" cap="+fmt.Sprint(offer.OutputLimit),
			"cancelled stop reason: "+string(outcome.resp.StopReason),
			"generations after cancel: "+fmt.Sprint(len(a.rec.primary())),
			"process group after stop: empty",
			"private db: "+filepath.Join(a.env.DB, "opencode.db")+" rows="+fmt.Sprint(rows)+" types="+strings.Join(types, ","),
			"workspace entries: "+strings.Join(workspace, ","),
			"relaunch stop reason: "+string(result.StopReason),
			"upstream:", a.rec.summary(),
		)
	})
}

// TestOpenCodeMessagesCapGate is the story 1B/1C decision gate for Anthropic
// Messages: a caller-supplied max_tokens must bound the whole turn, so a
// generation after the ceiling was reached may not exceed the remaining
// budget. On the stock pinned artifact the agent continues the turn on its own
// and re-sends the full configured ceiling, so the turn can emit a multiple of
// the requested maximum. A failure here is the recorded evidence that keeps
// Messages excluded; it is not a harness defect.
func TestOpenCodeMessagesCapGate(t *testing.T) {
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
		{Kind: stepToolCall, ToolName: "read", ToolArgs: fmt.Sprintf(`{"path":%q}`, filepath.Join(a.env.Workspace, "note.txt"))},
		{Kind: stepTruncate, Tokens: cap},
	})
	result, err := a.prompt(ctx, capPrompt)
	if err != nil {
		t.Fatalf("prompt: %v", err)
	}
	primary := a.rec.primary()
	emitted := a.rec.emitted()
	if len(primary) < 2 {
		t.Fatalf("expected at least two generations, recorded %d:\n%s", len(primary), a.rec.summary())
	}
	// Sum the tokens emitted before the last generation started.
	usedBefore := 0
	for i := 0; i < len(emitted)-1; i++ {
		usedBefore += emitted[i]
	}
	last := primary[len(primary)-1]
	remaining := cap - usedBefore
	evidence(t, "1b-cap-gate.txt",
		"artifact: "+artifactKey,
		"offer: "+offer.Provider+"/"+offer.Model+" cap="+fmt.Sprint(cap),
		"generations: "+fmt.Sprint(len(primary))+" caps="+capsOf(primary),
		"emitted per generation: "+fmt.Sprint(emitted),
		"emitted before last generation: "+fmt.Sprint(usedBefore)+" remaining budget: "+fmt.Sprint(remaining),
		"last generation may emit up to: "+optInt(last.MaxCompletion),
		"cumulative emitted: "+fmt.Sprint(sum(emitted)),
		"turn stop reason: "+string(result.StopReason),
		"upstream:", a.rec.summary(),
	)

	if last.MaxCompletion == nil {
		t.Fatalf("GATE OPEN: the follow-up generation carried no output limit, so no remaining budget can be enforced")
	}
	if remaining <= 0 {
		t.Fatalf("GATE OPEN: the turn already consumed its %d-token cap, yet the agent started another generation (cap=%d) instead of terminating", cap, *last.MaxCompletion)
	}
	if *last.MaxCompletion > remaining {
		t.Fatalf("GATE OPEN: follow-up generation may emit up to %d tokens with only %d of the %d-token cap remaining",
			*last.MaxCompletion, remaining, cap)
	}
	if got := sum(emitted); got > cap {
		t.Fatalf("GATE OPEN: turn emitted %d tokens against a %d-token cap", got, cap)
	}
}

// attempt is one isolated agent run with its own environment, config and
// recording provider.
type attempt struct {
	cap     int
	offer   profileOffer
	env     *envDir
	rec     *recorder
	cfg     configSpec
	agent   *agent
	session acp.SessionId
}

func newAttempt(t *testing.T, ctx context.Context, p profile, binary string, offer profileOffer, cap int, steps []step) *attempt {
	t.Helper()
	if cap <= 0 {
		cap = offer.OutputLimit
	}
	rec := newRecorder(t, steps)
	env := newEnvDir(t)
	pinned := offer
	pinned.OutputLimit = cap
	cfg := configSpec{
		ProviderID:      offer.Provider,
		ProviderPackage: p.ProviderPackage,
		BaseURL:         rec.baseURL(),
		APIKey:          qualificationKey,
		DefaultOffer:    offer.Provider + "/" + offer.Model,
		Offers:          []profileOffer{pinned},
	}
	a := &attempt{cap: cap, offer: pinned, env: env, rec: rec, cfg: cfg}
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

func (a *attempt) prompt(ctx context.Context, text string) (acp.PromptResponse, error) {
	callCtx, cancel := context.WithTimeout(ctx, 180*time.Second)
	defer cancel()
	return a.agent.conn.Prompt(callCtx, acp.PromptRequest{
		SessionId: a.session,
		Prompt:    []acp.ContentBlock{acp.TextBlock(text)},
	})
}

func capsOf(reqs []upstreamRequest) string {
	parts := make([]string, 0, len(reqs))
	for _, req := range reqs {
		parts = append(parts, optInt(req.MaxCompletion))
	}
	return strings.Join(parts, ",")
}

// inspectOpenCodeDB opens the agent's private database read-only and reports
// the recorded message count and types.
func inspectOpenCodeDB(t *testing.T, env *envDir) (int, []string) {
	t.Helper()
	path := filepath.Join(env.DB, "opencode.db")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("agent database missing at %s: %v", path, err)
	}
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

func listWorkspace(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("list workspace: %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func sum(values []int) int {
	total := 0
	for _, v := range values {
		total += v
	}
	return total
}
