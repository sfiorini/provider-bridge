// Command acp-runner-isolation-probe is the test-only driver for the container
// isolation gate (story 3B, `TestRunnerIsolation`).
//
// It is not a product binary and it is not built by the release pipeline: it
// exists so the isolation test can make an assertion from *inside* the runner
// network namespace instead of trusting the host's point of view. Each mode is
// one narrowly scoped check, prints a single JSON object on stdout and uses the
// exit code as the verdict:
//
//	health      dial as the gateway and require runner/health to answer
//	profiles    dial as the gateway and print the installed profile inventory
//	discover    run one disposable session and report the advertised model options
//	denied      dial and require the handshake to be REFUSED
//	egress      connect to -target and require the outcome given by -expect
//	stage       stage+bind a write-only canary credential for one instance
//	turn        start one turn and report the typed terminal result
//
// Certificate material is read from the fixed mount layout the recipe provides
// (`/run/secrets/pki/{ca.crt,<peer>.crt,<peer>.key}`); -ca, -cert and -key
// override it. Credentials are never taken from argv: the canary secret arrives
// in ACP_PROBE_SECRET so it does not appear in a process list, and the probe
// never prints it. It prints only fingerprints, identities, counts and typed
// errors so the test can scan its output for leakage like any other evidence
// source.
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"providerbridge/internal/acprunner"
)

// Exit codes: 0 the expectation held, 1 the expectation was violated,
// 2 the probe itself could not run (bad flags, unreadable material).
const (
	exitOK         = 0
	exitViolated   = 1
	exitInvalidUse = 2
)

// secretEnv carries the canary credential.
const secretEnv = "ACP_PROBE_SECRET"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

type probe struct {
	mode       string
	addr       string
	serverName string
	bridgeID   string
	runnerID   string
	certFile   string
	keyFile    string
	caFile     string
	instanceID string
	profileID  string
	authMethod string
	graphRev   uint64
	model      string
	prompt     string
	target     string
	expect     string
	timeout    time.Duration
}

func run(args []string, stdout, stderr *os.File) int {
	flags := flag.NewFlagSet("acp-runner-isolation-probe", flag.ContinueOnError)
	flags.SetOutput(stderr)
	p := &probe{}
	flags.StringVar(&p.mode, "mode", "", "health|profiles|denied|egress|stage|turn")
	flags.StringVar(&p.addr, "addr", "", "runner RPC address (host:port)")
	flags.StringVar(&p.serverName, "server-name", "", "expected runner certificate identity")
	flags.StringVar(&p.bridgeID, "bridge-id", "provider-bridge", "bridge identity to announce")
	flags.StringVar(&p.runnerID, "runner-id", "", "expected runner identity")
	flags.StringVar(&p.certFile, "cert", "", "client certificate file")
	flags.StringVar(&p.keyFile, "key", "", "client key file")
	flags.StringVar(&p.caFile, "ca", "/run/secrets/pki/ca.crt", "CA that signed the runner certificate")
	flags.StringVar(&p.instanceID, "instance", "", "instance ID")
	flags.StringVar(&p.profileID, "profile", "", "installed profile ID")
	flags.StringVar(&p.authMethod, "auth-method", "api-key", "credential auth method")
	flags.Uint64Var(&p.graphRev, "graph-revision", 1, "expected graph revision")
	flags.StringVar(&p.model, "model", "", "exact model option value")
	flags.StringVar(&p.prompt, "prompt", "Reply with exactly: OK", "turn prompt")
	flags.StringVar(&p.target, "target", "", "egress target host:port")
	flags.StringVar(&p.expect, "expect", "", "expected outcome for the mode")
	flags.DurationVar(&p.timeout, "timeout", 60*time.Second, "overall deadline")
	if err := flags.Parse(args); err != nil {
		return exitInvalidUse
	}
	if p.timeout <= 0 {
		p.timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), p.timeout)
	defer cancel()

	report, err := p.run(ctx)
	if err != nil {
		// A violated expectation is data: print why, then fail.
		_ = json.NewEncoder(stdout).Encode(map[string]any{
			"mode":        p.mode,
			"expectation": "failed",
			"error":       err.Error(),
		})
		fmt.Fprintf(stderr, "probe %s: %v\n", p.mode, err)
		return exitViolated
	}
	report["mode"] = p.mode
	report["expectation"] = "held"
	if err := json.NewEncoder(stdout).Encode(report); err != nil {
		return exitInvalidUse
	}
	return exitOK
}

func (p *probe) run(ctx context.Context) (map[string]any, error) {
	switch p.mode {
	case "health", "profiles", "stage", "discover", "turn":
		return p.withBridge(ctx)
	case "denied":
		return p.denied(ctx)
	case "egress":
		return p.egress(ctx)
	case "":
		return nil, errors.New("-mode is required")
	default:
		return nil, fmt.Errorf("unknown -mode %q", p.mode)
	}
}

func (p *probe) tlsConfig() (*tls.Config, error) {
	if p.caFile == "" {
		return nil, errors.New("-ca is required")
	}
	if p.serverName == "" {
		return nil, errors.New("-server-name is required")
	}
	return acprunner.ClientTLSConfig(p.certFile, p.keyFile, p.caFile, p.serverName)
}

func (p *probe) dial(ctx context.Context) (*acprunner.Client, error) {
	if p.addr == "" {
		return nil, errors.New("-addr is required")
	}
	cfg, err := p.tlsConfig()
	if err != nil {
		return nil, err
	}
	return acprunner.Dial(ctx, acprunner.DialConfig{
		Address:  p.addr,
		TLS:      cfg,
		BridgeID: p.bridgeID,
		RunnerID: p.runnerID,
	})
}

// denied requires the RPC handshake to be refused: either the TLS layer rejects
// the certificate or the runner rejects the peer identity before dispatching
// anything.
func (p *probe) denied(ctx context.Context) (map[string]any, error) {
	client, err := p.dial(ctx)
	if err != nil {
		return map[string]any{"denied": true, "stage": "dial", "reason": redactHandshake(err)}, nil
	}
	defer client.Close()
	hsCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := client.Health(hsCtx); err != nil {
		return map[string]any{"denied": true, "stage": "health", "reason": redactHandshake(err)}, nil
	}
	return nil, errors.New("unauthorized peer reached runner/health: the runner accepted a certificate it must refuse")
}

func (p *probe) egress(ctx context.Context) (map[string]any, error) {
	if p.target == "" {
		return nil, errors.New("-target is required")
	}
	want := p.expect
	if want == "" {
		want = "denied"
	}
	dialer := net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", p.target)
	reachable := err == nil
	if conn != nil {
		_ = conn.Close()
	}
	out := map[string]any{"target": p.target, "reachable": reachable, "expected": want}
	if err != nil {
		out["reason"] = err.Error()
	}
	switch want {
	case "denied":
		if reachable {
			return nil, fmt.Errorf("egress to %s succeeded but must be denied", p.target)
		}
		return out, nil
	case "allowed":
		if !reachable {
			return nil, fmt.Errorf("egress to %s was denied but must be allowed: %v", p.target, err)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("unknown -expect %q (denied|allowed)", want)
	}
}

func (p *probe) withBridge(ctx context.Context) (map[string]any, error) {
	client, err := p.dial(ctx)
	if err != nil {
		return nil, fmt.Errorf("dial as bridge: %w", err)
	}
	defer client.Close()

	switch p.mode {
	case "health":
		health, err := client.Health(ctx)
		if err != nil {
			return nil, fmt.Errorf("health: %w", err)
		}
		if !health.OK {
			return nil, errors.New("runner reported not ready")
		}
		return map[string]any{
			"runnerId":    health.RunnerID,
			"generation":  health.Generation,
			"profiles":    health.Profiles,
			"activeTurns": health.ActiveTurns,
		}, nil

	case "profiles":
		profiles, err := client.Profiles(ctx)
		if err != nil {
			return nil, fmt.Errorf("profiles: %w", err)
		}
		ids := make([]string, 0, len(profiles))
		for _, prof := range profiles {
			ids = append(ids, prof.ID)
		}
		return map[string]any{"profileIds": ids, "count": len(ids)}, nil

	case "discover":
		return p.discover(ctx, client)

	case "stage":
		return p.stage(ctx, client)

	case "turn":
		return p.turn(ctx, client)

	default:
		return nil, fmt.Errorf("unknown bridge mode %q", p.mode)
	}
}

// boundVersion returns the single active credential version of one instance.
func (p *probe) boundVersion(ctx context.Context, client *acprunner.Client) (uint64, error) {
	if p.instanceID == "" {
		return 0, errors.New("-instance is required")
	}
	statuses, err := client.Status(ctx, p.instanceID)
	if err != nil {
		return 0, fmt.Errorf("status: %w", err)
	}
	bound := uint64(0)
	for _, status := range statuses {
		if status.BoundVersion > 0 {
			bound = status.BoundVersion
		}
	}
	if bound == 0 {
		return 0, fmt.Errorf("instance %q has no bound credential version", p.instanceID)
	}
	return bound, nil
}

// discover runs one disposable session and reports the model options the
// installed artifact actually advertises. The isolation test uses this instead
// of inventing a model ID: whatever is reported here is what the turn then
// requests.
func (p *probe) discover(ctx context.Context, client *acprunner.Client) (map[string]any, error) {
	if p.profileID == "" {
		return nil, errors.New("-profile is required")
	}
	bound, err := p.boundVersion(ctx, client)
	if err != nil {
		return nil, err
	}
	result, err := client.Probe(ctx, acprunner.ProbeRequest{
		InstanceID:        p.instanceID,
		ProfileID:         p.profileID,
		CredentialVersion: bound,
	})
	if err != nil {
		return nil, fmt.Errorf("probe: %w", err)
	}
	options := make([]map[string]any, 0, len(result.ModelOptions))
	for _, option := range result.ModelOptions {
		options = append(options, map[string]any{"value": option.Value, "name": option.Name, "default": option.Default})
	}
	return map[string]any{
		"profileId":          result.ProfileID,
		"agentVersion":       result.AgentVersion,
		"modelConfigId":      result.ModelConfigID,
		"modelOptions":       options,
		"currentModelOption": result.CurrentModelOption,
		"mcpHttp":            result.MCPHTTP,
		"mcpSse":             result.MCPSse,
		"authMethods":        result.AuthMethods,
	}, nil
}

// stage writes one canary credential version and binds it, so the test can
// prove the secret reached the right per-instance volume without ever reading
// it back: only a fingerprint is returned.
func (p *probe) stage(ctx context.Context, client *acprunner.Client) (map[string]any, error) {
	if p.instanceID == "" || p.profileID == "" {
		return nil, errors.New("-instance and -profile are required")
	}
	secret := os.Getenv(secretEnv)
	if secret == "" {
		return nil, fmt.Errorf("%s is required", secretEnv)
	}
	staged, err := client.Stage(ctx, acprunner.StageRequest{
		InstanceID:    p.instanceID,
		ProfileID:     p.profileID,
		AuthMethod:    p.authMethod,
		Secret:        secret,
		GraphRevision: p.graphRev,
	})
	if err != nil {
		return nil, fmt.Errorf("stage: %w", err)
	}
	bound, err := client.Bind(ctx, acprunner.BindRequest{
		StageID:       staged.StageID,
		InstanceID:    p.instanceID,
		Version:       staged.Version,
		GraphRevision: p.graphRev,
	})
	if err != nil {
		return nil, fmt.Errorf("bind: %w", err)
	}
	if bound.Fingerprint == "" {
		return nil, errors.New("bind returned no fingerprint")
	}
	return map[string]any{
		"instanceId":    bound.InstanceID,
		"profileId":     bound.ProfileID,
		"version":       bound.Version,
		"fingerprint":   bound.Fingerprint,
		"graphRevision": bound.GraphRevision,
		"leaksCanary":   strings.Contains(bound.Fingerprint, secret),
	}, nil
}

// turn starts exactly one turn and reports its typed terminal result. With a
// fake credential the expected outcome is a typed failure or cancellation, never
// a silent success and never a leaked secret.
func (p *probe) turn(ctx context.Context, client *acprunner.Client) (map[string]any, error) {
	if p.instanceID == "" || p.profileID == "" || p.model == "" {
		return nil, errors.New("-instance, -profile and -model are required")
	}
	bound, err := p.boundVersion(ctx, client)
	if err != nil {
		return nil, err
	}
	turnID := fmt.Sprintf("%s-turn-%d", p.instanceID, time.Now().UnixNano())
	stream, err := client.StartTurn(ctx, acprunner.TurnRequest{
		TurnID:            turnID,
		InstanceID:        p.instanceID,
		CredentialVersion: bound,
		ProfileID:         p.profileID,
		ModelOption:       p.model,
		Prompt:            p.prompt,
	})
	if err != nil {
		// A refused start is a typed result too (e.g. unconfirmed model option).
		return map[string]any{
			"turnId":    turnID,
			"terminal":  "start_refused",
			"failure":   redactHandshake(err),
			"startedAt": time.Now().UTC().Format(time.RFC3339Nano),
		}, nil
	}
	start := stream.Start()
	var text strings.Builder
	var permission, tool int
	for event := range stream.Events() {
		if event.Update != nil {
			if event.Update.Text != "" {
				text.WriteString(event.Update.Text)
			}
			if event.Update.Permission != nil {
				permission++
			}
			if event.Update.Tool != nil {
				tool++
			}
			continue
		}
		if event.Terminal == nil {
			continue
		}
		terminal := event.Terminal
		out := map[string]any{
			"turnId":            terminal.TurnID,
			"outcome":           terminal.Outcome,
			"stopReason":        terminal.StopReason,
			"instanceId":        terminal.InstanceID,
			"profileId":         terminal.ProfileID,
			"credentialVersion": terminal.CredentialVersion,
			"generation":        terminal.RunnerGeneration,
			"appliedModel":      start.AppliedModelOption,
			"sessionId":         start.SessionID,
			"textBytes":         text.Len(),
			"permissionEvents":  permission,
			"toolEvents":        tool,
			"leaksCanary":       strings.Contains(text.String(), os.Getenv(secretEnv)),
		}
		if terminal.Failure != nil {
			out["failureCode"] = terminal.Failure.Code
			out["failureMessage"] = redactHandshake(errors.New(terminal.Failure.Message))
		}
		return out, nil
	}
	return nil, errors.New("turn stream closed without a terminal result")
}

// redactHandshake keeps probe output free of paths and material: only the typed
// cause is reported.
func redactHandshake(err error) string {
	if err == nil {
		return ""
	}
	text := err.Error()
	if marker := strings.Index(text, "acprunner: "); marker >= 0 {
		text = text[marker+len("acprunner: "):]
	}
	return text
}
