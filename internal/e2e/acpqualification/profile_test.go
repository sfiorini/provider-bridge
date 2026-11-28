//go:build e2e

package acpqualification_test

import (
	"context"
	"strings"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"
)

// TestOpenCodeProfile is story 1A: it verifies the pinned OpenCode artifact,
// ACP v1 negotiation, HTTP MCP negotiation, model-option discovery and a
// nondefault model switch witnessed by an independent recording provider. An
// invalid selection must be rejected without reaching the provider.
//
// Run with:
//
//	ACP_QUAL_OPENCODE_BIN=/path/to/opencode \
//	ACP_QUAL_EVIDENCE_DIR=/tmp/acpqual \
//	go test -tags=e2e ./internal/e2e/acpqualification -run '^TestOpenCodeProfile$' -count=1 -v
func TestOpenCodeProfile(t *testing.T) {
	p := loadProfile(t)
	binary, artifactKey, artifact := requireAgent(t, p)

	const apiKey = qualificationKey
	rec := newRecorder(t, []step{{Kind: stepText, Text: "OK"}})
	mcp := newMCPServer(t, "profile-nonce-1a")
	env := newEnvDir(t)
	rec.setRedactor(newRedactor(apiKey, rec.baseURL(), env))

	offers := p.Offers
	cfg := configSpec{
		ProviderID:      offers[0].Provider,
		ProviderPackage: p.ProviderPackage,
		BaseURL:         rec.baseURL(),
		APIKey:          apiKey,
		DefaultOffer:    offers[0].Provider + "/" + offers[0].Model,
		Offers:          offers,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	mcpServers := []acp.McpServer{{
		Http: &acp.McpServerHttpInline{
			Name:    "qualification-http",
			Url:     mcp.url(),
			Headers: []acp.HttpHeader{},
			Type:    "http",
		},
	}}
	agent := startAgent(t, ctx, p, binary, env, cfg, mcpServers)
	// The MCP endpoint is ephemeral loopback, like the recorder: redact it so
	// captures stay stable across runs.
	redact := func(s string) string { return strings.ReplaceAll(agent.redact(s), mcp.url(), "$MCP") }

	// --- SDK / schema negotiation -------------------------------------------
	if got := agent.initResp.ProtocolVersion; int(got) != p.ACPProtocolVersion {
		t.Fatalf("negotiated ACP protocol version %d, want pinned %d", got, p.ACPProtocolVersion)
	}
	if agent.initResp.AgentInfo == nil {
		t.Fatalf("initialize returned no agentInfo")
	}
	if got := agent.initResp.AgentInfo.Version; got != p.Version {
		t.Fatalf("agent reported version %q, want pinned %q", got, p.Version)
	}
	caps := agent.initResp.AgentCapabilities
	if !caps.McpCapabilities.Http {
		t.Fatalf("agent does not advertise HTTP MCP support: %+v", caps.McpCapabilities)
	}
	if caps.McpCapabilities.Sse {
		t.Fatalf("agent advertises SSE MCP support; the qualification profile excludes SSE transport")
	}
	if !contains(p.MCP.Transports, "http") || contains(p.MCP.Transports, "sse") {
		t.Fatalf("profile MCP policy must allow http and exclude sse: %v", p.MCP.Transports)
	}
	t.Logf("negotiated ACP v%d with %s %s; mcp http=%v sse=%v", agent.initResp.ProtocolVersion,
		agent.initResp.AgentInfo.Name, agent.initResp.AgentInfo.Version, caps.McpCapabilities.Http, caps.McpCapabilities.Sse)

	// --- session + model option discovery ------------------------------------
	session, options := agent.newSession(ctx, t, mcpServers)
	sel := modelOption(t, options)
	values := offerValues(t, sel)
	if len(values) < 2 {
		t.Fatalf("agent advertised %d model offers, want at least 2: %v", len(values), values)
	}
	for _, want := range offers {
		slug := want.Provider + "/" + want.Model
		if !contains(values, slug) {
			t.Fatalf("pinned offer %s was not advertised; agent offered %v", slug, values)
		}
	}

	// HTTP MCP must have been negotiated before the session was usable: the
	// agent performs the MCP handshake during session/new.
	if !mcp.sawMethod("initialize") {
		t.Fatalf("HTTP MCP server never received an initialize handshake; methods seen: %v", mcp.methods())
	}
	if !mcp.sawMethod("tools/list") {
		t.Fatalf("HTTP MCP server never received tools/list; methods seen: %v", mcp.methods())
	}
	// SSE transport exclusion: the agent advertises no SSE capability and the
	// harness advertises only an HTTP server, so a legacy SSE handshake cannot be
	// negotiated. The observed GET on the same URL is the Streamable HTTP
	// server-to-client stream, which belongs to the HTTP transport the profile
	// allows; it is recorded rather than forbidden.
	t.Logf("HTTP MCP methods observed: %v", mcp.methods())

	// --- nondefault selection is confirmed by the setter ---------------------
	current := string(sel.CurrentValue)
	if current != cfg.DefaultOffer {
		t.Fatalf("advertised default model %q, want %q", current, cfg.DefaultOffer)
	}
	// Switch to a pinned nondefault offer. Unrelated models may also be
	// advertised (other providers present in the host catalog); the pinned pair
	// is what qualification controls.
	var target string
	for _, offer := range offers {
		if !offer.Default {
			target = offer.Provider + "/" + offer.Model
			break
		}
	}
	if target == "" {
		t.Fatalf("pinned profile declares no nondefault offer")
	}
	if !contains(values, target) {
		t.Fatalf("pinned nondefault offer %s was not advertised; agent offered %v", target, values)
	}
	if target == current {
		t.Fatalf("pinned nondefault offer %s equals the advertised default", target)
	}
	t.Logf("agent advertised %d model offers; pinned default %s, switching to %s", len(values), current, target)

	before := len(rec.primary())
	setResp, err := agent.selectModel(ctx, t, session, target)
	if err != nil {
		t.Fatalf("session/set_config_option(%s): %v", target, err)
	}
	applied := modelOption(t, setResp.ConfigOptions)
	if got := string(applied.CurrentValue); got != target {
		t.Fatalf("setter confirmed %q, want %q", got, target)
	}
	if n := len(rec.primary()); n != before {
		t.Fatalf("model selection alone issued %d generation request(s)", n-before)
	}

	// --- prompt and independent upstream identity ---------------------------
	promptCtx, promptCancel := context.WithTimeout(ctx, 120*time.Second)
	defer promptCancel()
	result, err := agent.conn.Prompt(promptCtx, acp.PromptRequest{
		SessionId: session,
		Prompt:    []acp.ContentBlock{acp.TextBlock("Reply with exactly OK")},
	})
	if err != nil {
		t.Fatalf("session/prompt: %v\nagent stderr:\n%s", err, agent.diagnostics())
	}
	if result.StopReason != acp.StopReasonEndTurn {
		t.Fatalf("prompt stop reason %q, want end_turn (usage: %+v)", result.StopReason, result.Usage)
	}
	if len(rec.primary()) == 0 {
		text, updates, perms, denied, allowed, deniedN := agent.client.snapshot()
		t.Logf("stop=%q text=%q allowed=%d denied=%d perms=%v deniedKinds=%v updates=%v", result.StopReason, text, allowed, deniedN, perms, denied, updates)
		t.Logf("agent stderr tail:\n%s", agent.diagnostics())
	}
	rec.waitPrimary(t, 1, 30*time.Second)
	primary := rec.primary()
	if len(primary) != 1 {
		t.Fatalf("expected exactly one turn generation, recorded %d:\n%s", len(primary), rec.summary())
	}
	got := primary[0]
	if got.Model != offers[1].Model && got.Model != selectedModel(target) {
		t.Fatalf("upstream generation used model %q, want the selected offer %q", got.Model, target)
	}
	if got.Model != selectedModel(target) {
		t.Fatalf("upstream generation used model %q, want %q", got.Model, selectedModel(target))
	}
	if got.Path != "/v1/chat/completions" {
		t.Fatalf("upstream generation used path %q, want /v1/chat/completions", got.Path)
	}
	if got.ToolCount == 0 {
		t.Fatalf("turn generation carried no tool declarations; cannot distinguish it from background traffic")
	}
	// The recording provider is the independent upstream witness: it saw the
	// pinned credential and the selected model, not just the agent's own claim.
	wantFingerprint := fingerprintOf("Bearer " + apiKey)
	if got.AuthFingerprint != wantFingerprint {
		t.Fatalf("upstream request carried credential fingerprint %s, want %s", got.AuthFingerprint, wantFingerprint)
	}
	// Response text must reflect the scripted upstream answer.
	text, updates, perms, denied, _, _ := agent.client.snapshot()
	if !strings.Contains(text, "OK") {
		t.Fatalf("agent streamed %q, want the upstream text; updates=%v", text, updates)
	}
	if len(perms) != 0 {
		t.Logf("permission requests during plain turn: %v", perms)
	}
	if len(denied) != 0 {
		t.Logf("denied capability calls during plain turn: %v", denied)
	}
	assertOnlyTitleBackground(t, rec)

	// --- invalid selection suppresses generation ----------------------------
	if _, err := agent.selectModel(ctx, t, session, "unpinned/no-such-model"); err == nil {
		t.Fatalf("invalid model selection was accepted")
	} else {
		t.Logf("invalid selection rejected: %v", err)
	}
	// The harness deliberately does not prompt after a rejected selection; the
	// provider must see no further generation.
	time.Sleep(500 * time.Millisecond)
	if n := len(rec.primary()); n != 1 {
		t.Fatalf("upstream generation followed an invalid selection: %d turn request(s)\n%s", n, rec.summary())
	}

	// --- evidence -----------------------------------------------------------
	evidence(t, redact, "1a-profile-"+runID+".txt",
		"run: "+runID,
		"artifact: "+artifactKey,
		"artifact URL: "+artifact.URL,
		"artifact archive: "+artifact.Archive+" sha256="+artifact.ArchiveSHA256,
		"artifact binary sha256: "+artifact.BinarySHA256,
		"artifact platform: "+artifact.Platform+" libc="+artifact.Libc+" interpreter="+artifact.Interpreter,
		"descriptor: "+p.ID+" "+p.Version+" acp=v"+itoa(p.ACPProtocolVersion)+" sdk="+p.ACPClient.Module+"@"+p.ACPClient.Version,
		"launch argv: "+binary+" "+strings.Join(p.Launch.Args, " "),
		"config (sanitized): "+cfg.sanitizedConfig(),
		"provider package: "+p.ProviderPackage,
		"mcp url: $MCP methods="+strings.Join(mcp.methods(), ","),
		"negotiated: acp="+itoa(int(agent.initResp.ProtocolVersion))+" agent="+agent.initResp.AgentInfo.Name+"/"+agent.initResp.AgentInfo.Version,
		"mcp capabilities: http="+boolString(caps.McpCapabilities.Http)+" sse="+boolString(caps.McpCapabilities.Sse),
		"offers advertised: "+strings.Join(values, ","),
		"selected offer: "+target,
		"turn stop reason: "+string(result.StopReason),
		"turn ledger: "+ledgerSummary(rec.ledger()),
		"upstream requests:",
		rec.summary(),
	)
	dumpAgentLog(t, redact, "1a-agent-stderr-"+runID+".txt", agent)

	// Process group, database and workspace state after the session.
	agent.stop(t)
	if survivors := agent.survivors(t); len(survivors) > 0 {
		t.Fatalf("agent process group survived shutdown: %v", survivors)
	}
	dbSize := assertDBFile(t, env)
	messages, types := inspectOpenCodeDB(t, env)
	workspace := assertWorkspaceSeedOnly(t, env.Workspace)
	evidence(t, redact, "1a-cleanup-"+runID+".txt",
		"run: "+runID,
		"artifact: "+artifactKey,
		"process group after stop: empty",
		"private db: "+env.dbFile()+" size="+itoa(int(dbSize))+" messages="+itoa(messages)+" types="+strings.Join(types, ","),
		"workspace entries: "+strings.Join(workspace, ",")+" (seed only)",
	)
	assertEvidenceClean(t, []*envDir{env}, rec.baseURL(), rec.srv.URL, mcp.url())
}

func selectedModel(slug string) string {
	if i := strings.Index(slug, "/"); i >= 0 {
		return slug[i+1:]
	}
	return slug
}

func fingerprintOf(auth string) string {
	return authFingerprint(auth)
}

func contains(values []string, want string) bool {
	for _, v := range values {
		if v == want {
			return true
		}
	}
	return false
}

func boolString(v bool) string {
	if v {
		return "true"
	}
	return "false"
}
