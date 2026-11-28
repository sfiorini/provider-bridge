//go:build e2e

// Container isolation gate for the ACP runner (story 3B).
//
// TestRunnerIsolation is the `Q TestRunnerIsolation` gate from the milestone
// plan. It starts two real runner containers from
// testdata/two-instance.compose.yml, on two separate private networks, with two
// distinct canary credentials, and then proves from inside those networks that:
//
//   - both instances become ready independently (runner/health, self identity);
//   - the gateway identity reaches them and the other peer identities do not:
//     an unrelated CA-signed peer and the *sibling instance's* certificate are
//     both refused at the transport boundary;
//   - the two credential volumes are disjoint, and neither runner mounts a host
//     path, a runtime socket or a shared credential parent;
//   - a staged canary stays inside its instance: it is absent from every log,
//     error, container metadata document and probe output, and its fingerprint
//     is the only thing returned;
//   - two turns run simultaneously on the two instances and each produces one
//     typed terminal result, tagged with its own instance and generation;
//   - no unapproved destination is reachable: a public address and the sibling
//     runner's listener are both denied.
//
// The suite is opt-in, and it fails (never skips) when it is named explicitly
// and the infrastructure is absent — the same rule as the M1 qualification
// harness, so `go test -tags=e2e ./...` stays green on hosts without a container
// runtime while `-run '^TestRunnerIsolation$'` can never pass without running.
//
// Requirements:
//
//	ACP_RUNNER_ISOLATION=1                 opt-in switch
//	ACP_ISO_RUNNER_IMAGE=<ref>             providerbridge/acp-runner:local
//	ACP_ISO_PROBE_IMAGE=<ref>              providerbridge/acp-isolation-probe:local
//	docker + the compose plugin on PATH
//
// Optional:
//
//	ACP_RUNNER_ISOLATION_KEY=<secret>      temporary real credential; when set
//	                                       the simultaneous turns must succeed
//	ACP_RUNNER_ISOLATION_KEEP=1            keep containers and volumes for
//	                                       inspection after the run
package acprunnerisolation_test

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	envOptIn  = "ACP_RUNNER_ISOLATION"
	envRunner = "ACP_ISO_RUNNER_IMAGE"
	envProbe  = "ACP_ISO_PROBE_IMAGE"
	envKey    = "ACP_RUNNER_ISOLATION_KEY"
	envKeep   = "ACP_RUNNER_ISOLATION_KEEP"

	recipeFile        = "testdata/two-instance.compose.yml"
	canaryEnv         = "ACP_PROBE_SECRET"
	composeTimeout    = 3 * time.Minute
	probeDialTimeout  = 3 * time.Minute
	turnProbeTimeout  = 6 * time.Minute
	graphRevisionUsed = "7"
)

func TestRunnerIsolation(t *testing.T) {
	requireIsolationInfrastructure(t)

	pki := newPKI(t)
	project := projectName(t)
	docker := &dockerCLI{t: t, project: project}

	t.Cleanup(func() {
		if os.Getenv(envKeep) == "1" {
			t.Logf("keeping compose project %q (%s=1)", project, envKeep)
			return
		}
		if err := docker.compose("down", "-v", "--remove-orphans"); err != nil {
			t.Logf("compose down: %v", err)
		}
	})

	if err := docker.compose("up", "-d", "--wait", "--wait-timeout", "180", "--no-build"); err != nil {
		t.Fatalf("compose up: %v", err)
	}

	t.Run("readiness", func(t *testing.T) {
		for i, instance := range pki.instances {
			out := docker.probe(t, instance.probeService(), nil, invocation{
				mode:       "health",
				addr:       instance.serviceAddr(),
				serverName: instance.id,
				runnerID:   instance.id,
				cert:       "/run/secrets/pki/bridge.crt",
				key:        "/run/secrets/pki/bridge.key",
			})
			if got := out.str("runnerId"); got != instance.id {
				t.Fatalf("%s: health reported runner %q, want %q", instance.id, got, instance.id)
			}
			if out.int("profiles") < 1 {
				t.Fatalf("%s: health reported no installed profile", instance.id)
			}
			if out.int("generation") == 0 {
				t.Fatalf("%s: health reported generation 0", instance.id)
			}
			t.Logf("%s ready: generation=%d profiles=%d (instance %s)", instance.id, out.int("generation"), out.int("profiles"), pki.instances[i].instanceID)
		}
	})

	t.Run("unauthorized_peer_denied", func(t *testing.T) {
		for _, instance := range pki.instances {
			// An unrelated certificate signed by the same CA.
			docker.probe(t, instance.probeService(), nil, invocation{
				mode:       "denied",
				addr:       instance.serviceAddr(),
				serverName: instance.id,
				runnerID:   instance.id,
				cert:       "/run/secrets/pki/impostor.crt",
				key:        "/run/secrets/pki/impostor.key",
			})
			// The sibling instance's certificate: cross-instance impersonation.
			docker.probe(t, instance.probeService(), nil, invocation{
				mode:       "denied",
				addr:       instance.serviceAddr(),
				serverName: instance.id,
				runnerID:   instance.id,
				cert:       "/run/secrets/pki/other.crt",
				key:        "/run/secrets/pki/other.key",
			})
			t.Logf("%s: unrelated and sibling identities both refused", instance.id)
		}
	})

	t.Run("unapproved_destination_denied", func(t *testing.T) {
		for i, instance := range pki.instances {
			docker.probe(t, instance.probeService(), nil, invocation{
				mode:   "egress",
				target: "1.1.1.1:443",
				expect: "denied",
			})
			sibling := pki.instances[(i+1)%len(pki.instances)]
			docker.probe(t, instance.probeService(), nil, invocation{
				mode:   "egress",
				target: sibling.serviceAddr(),
				expect: "denied",
			})
			t.Logf("%s: public egress and sibling listener %s both denied", instance.id, sibling.serviceAddr())
		}
	})

	t.Run("credential_canaries", func(t *testing.T) {
		fingerprints := map[string]string{}
		for _, instance := range pki.instances {
			out := docker.probe(t, instance.probeService(), map[string]string{canaryEnv: instance.canary}, invocation{
				mode:       "stage",
				addr:       instance.serviceAddr(),
				serverName: instance.id,
				runnerID:   instance.id,
				cert:       "/run/secrets/pki/bridge.crt",
				key:        "/run/secrets/pki/bridge.key",
				instance:   instance.instanceID,
				profile:    runnerProfileID,
				authMethod: "api-key",
				graphRev:   graphRevisionUsed,
			})
			if got := out.str("instanceId"); got != instance.instanceID {
				t.Fatalf("%s: staged for instance %q, want %q", instance.id, got, instance.instanceID)
			}
			if out.bool("leaksCanary") {
				t.Fatalf("%s: probe reported canary material in its own output", instance.id)
			}
			fingerprint := out.str("fingerprint")
			if fingerprint == "" {
				t.Fatalf("%s: no fingerprint returned", instance.id)
			}
			fingerprints[instance.id] = fingerprint
			t.Logf("%s: bound credential version %d, fingerprint %s", instance.id, out.int("version"), fingerprint)
		}
		first, second := pki.instances[0], pki.instances[1]
		if fingerprints[first.id] == fingerprints[second.id] {
			t.Fatalf("both instances returned the same fingerprint: the canaries are not distinct")
		}
		assertDisjointCredentialVolumes(t, docker, pki)
	})

	t.Run("simultaneous_turns", func(t *testing.T) {
		secret := os.Getenv(envKey)
		expect := "typed"
		if secret != "" {
			expect = "success"
			for _, instance := range pki.instances {
				docker.probe(t, instance.probeService(), map[string]string{canaryEnv: secret}, invocation{
					mode:       "stage",
					addr:       instance.serviceAddr(),
					serverName: instance.id,
					runnerID:   instance.id,
					cert:       "/run/secrets/pki/bridge.crt",
					key:        "/run/secrets/pki/bridge.key",
					instance:   instance.instanceID,
					profile:    runnerProfileID,
					authMethod: "api-key",
					graphRev:   graphRevisionUsed,
				})
			}
		}

		models := make([]string, len(pki.instances))
		for i, instance := range pki.instances {
			out := docker.probe(t, instance.probeService(), nil, invocation{
				mode:       "discover",
				addr:       instance.serviceAddr(),
				serverName: instance.id,
				runnerID:   instance.id,
				cert:       "/run/secrets/pki/bridge.crt",
				key:        "/run/secrets/pki/bridge.key",
				instance:   instance.instanceID,
				profile:    runnerProfileID,
			})
			models[i] = pickModelOption(out)
			if models[i] == "" {
				t.Fatalf("%s: the artifact advertised no selectable model option; a qualified turn is impossible", instance.id)
			}
			t.Logf("%s: agent %s advertises model option %q", instance.id, out.str("agentVersion"), models[i])
		}

		type outcome struct {
			index int
			out   probeOutput
			err   error
		}
		results := make([]outcome, len(pki.instances))
		var wg sync.WaitGroup
		started := time.Now()
		for i, instance := range pki.instances {
			wg.Add(1)
			go func(i int, instance pkiInstance) {
				defer wg.Done()
				out, err := docker.tryProbe(t, instance.probeService(), map[string]string{canaryEnv: secretForTurn(secret, instance)}, invocation{
					mode:       "turn",
					addr:       instance.serviceAddr(),
					serverName: instance.id,
					runnerID:   instance.id,
					cert:       "/run/secrets/pki/bridge.crt",
					key:        "/run/secrets/pki/bridge.key",
					instance:   instance.instanceID,
					profile:    runnerProfileID,
					model:      models[i],
					timeout:    fmt.Sprintf("%ds", int(turnProbeTimeout/time.Second)),
				})
				results[i] = outcome{index: i, out: out, err: err}
			}(i, instance)
		}
		wg.Wait()
		elapsed := time.Since(started)

		seen := map[string]bool{}
		for _, res := range results {
			instance := pki.instances[res.index]
			if res.err != nil {
				t.Fatalf("%s: turn probe failed: %v", instance.id, res.err)
			}
			out := res.out
			if got := out.str("instanceId"); got != instance.instanceID {
				t.Fatalf("%s: terminal was tagged with instance %q", instance.id, got)
			}
			if out.int("generation") == 0 {
				t.Fatalf("%s: terminal carried generation 0", instance.id)
			}
			if out.bool("leaksCanary") {
				t.Fatalf("%s: the turn text contained the credential", instance.id)
			}
			terminal := out.str("outcome")
			if terminal == "" {
				terminal = out.str("terminal")
			}
			if terminal == "" {
				t.Fatalf("%s: no typed terminal result: %s", instance.id, out.raw)
			}
			switch expect {
			case "success":
				if terminal != "success" {
					t.Fatalf("%s: expected a successful turn, got %q (failure %s)", instance.id, terminal, out.str("failureCode"))
				}
			default:
				if terminal == "failure" && out.str("failureCode") == "" {
					t.Fatalf("%s: failure without a typed code", instance.id)
				}
			}
			seen[instance.instanceID] = true
			t.Logf("%s: terminal=%s stop=%q generation=%d applied=%q", instance.id, terminal, out.str("stopReason"), out.int("generation"), out.str("appliedModel"))
		}
		if len(seen) != len(pki.instances) {
			t.Fatalf("expected one terminal per instance, got %d distinct instances", len(seen))
		}
		t.Logf("both turns settled in %s (expectation: %s)", elapsed.Round(time.Millisecond), expect)
		if expect == "typed" {
			t.Logf("NOTE: with a fake credential the turns are expected to fail at the provider; live generation on the containerized artifact needs %s and stays unqualified (story 1C)", envKey)
		}
	})

	t.Run("no_secret_in_evidence", func(t *testing.T) {
		var evidence bytes.Buffer
		logs, err := docker.output("logs", "--no-color")
		if err != nil {
			t.Fatalf("compose logs: %v", err)
		}
		evidence.WriteString(logs)
		for _, instance := range pki.instances {
			inspect, err := docker.dockerOutput("inspect", docker.container(instance.service))
			if err != nil {
				t.Fatalf("inspect %s: %v", instance.service, err)
			}
			evidence.WriteString(inspect)
		}
		for _, instance := range pki.instances {
			if strings.Contains(evidence.String(), instance.canary) {
				t.Fatalf("canary for %s leaked into logs or container metadata", instance.id)
			}
		}
		t.Logf("scanned %d bytes of logs and container metadata for %d canaries: none present", evidence.Len(), len(pki.instances))
	})
}

// --- gate -------------------------------------------------------------------

// requireIsolationInfrastructure enforces the opt-in rule: named explicitly and
// not configured is a failure, not a skip.
func requireIsolationInfrastructure(t *testing.T) {
	t.Helper()
	missing := make([]string, 0, 4)
	if os.Getenv(envOptIn) != "1" {
		missing = append(missing, envOptIn+"=1")
	}
	if os.Getenv(envRunner) == "" {
		missing = append(missing, envRunner+"=<runner image>")
	}
	if os.Getenv(envProbe) == "" {
		missing = append(missing, envProbe+"=<probe image>")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		missing = append(missing, "docker on PATH")
	}
	if len(missing) > 0 {
		message := "runner isolation gate is not configured: missing " + strings.Join(missing, ", ") +
			"\n  build the images first:\n" +
			"    docker build --build-arg GO_BUILDER_IMAGE=<golang@sha256:...> -f Dockerfile.acp-runner -t providerbridge/acp-runner:local .\n" +
			"    docker build --build-arg GO_BUILDER_IMAGE=<golang@sha256:...> -f internal/e2e/acprunnerisolation/testdata/probe.Dockerfile -t providerbridge/acp-isolation-probe:local ."
		if namedExplicitly(t.Name()) {
			t.Fatalf("%s", message)
		}
		t.Skip(message)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "docker", "info", "--format", "{{.ServerVersion}}").CombinedOutput(); err != nil {
		message := fmt.Sprintf("docker is present but not usable: %v\n%s", err, out)
		if namedExplicitly(t.Name()) {
			t.Fatalf("%s", message)
		}
		t.Skip(message)
	}
}

func namedExplicitly(name string) bool {
	run := flag.Lookup("test.run")
	if run == nil || run.Value.String() == "" {
		return false
	}
	matched, err := regexp.MatchString(run.Value.String(), name)
	return err == nil && matched
}

// --- docker driver ----------------------------------------------------------

type dockerCLI struct {
	t       *testing.T
	project string
}

func (d *dockerCLI) container(service string) string { return d.project + "-" + service }

// output runs one compose command in the recipe's project.
func (d *dockerCLI) output(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), composeTimeout)
	defer cancel()
	full := []string{"compose", "-f", recipeFile, "-p", d.project}
	if len(args) > 0 && args[0] == "run" {
		// Probe services are profile-gated so `up` never starts them.
		full = append(full, "--profile", "probe")
	}
	full = append(full, args...)
	cmd := exec.CommandContext(ctx, "docker", full...)
	cmd.Env = os.Environ()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("docker %s: %w\n%s", strings.Join(full, " "), err, stderr.String())
	}
	return stdout.String(), nil
}

func (d *dockerCLI) compose(args ...string) error {
	_, err := d.output(args...)
	return err
}

// dockerOutput runs a plain `docker` command (container inspection is not a
// compose subcommand).
func (d *dockerCLI) dockerOutput(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), composeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = os.Environ()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String(), fmt.Errorf("docker %s: %w\n%s", strings.Join(args, " "), err, stderr.String())
	}
	return stdout.String(), nil
}

// probe runs one probe container and requires it to succeed.
func (d *dockerCLI) probe(t *testing.T, service string, env map[string]string, inv invocation) probeOutput {
	t.Helper()
	out, err := d.tryProbe(t, service, env, inv)
	if err != nil {
		t.Fatalf("%s probe %s: %v", service, inv.mode, err)
	}
	return out
}

func (d *dockerCLI) tryProbe(t *testing.T, service string, env map[string]string, inv invocation) (probeOutput, error) {
	t.Helper()
	run := []string{"run", "--rm", "-T", "--no-deps"}
	for key, value := range env {
		if value != "" {
			run = append(run, "-e", key+"="+value)
		}
	}
	run = append(run, service)
	ctx, cancel := context.WithTimeout(context.Background(), probeDialTimeout)
	defer cancel()
	full := append([]string{"compose", "-f", recipeFile, "-p", d.project, "--profile", "probe"}, append(run, inv.args()...)...)
	cmd := exec.CommandContext(ctx, "docker", full...)
	cmd.Env = os.Environ()
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return probeOutput{raw: stdout.String()}, fmt.Errorf("docker %s: %w\n%s\n%s", strings.Join(full, " "), err, stdout.String(), stderr.String())
	}
	out := parseProbeOutput(stdout.String())
	if out.raw == "" {
		return probeOutput{raw: stdout.String()}, fmt.Errorf("probe produced no JSON report:\n%s\n%s", stdout.String(), stderr.String())
	}
	return out, nil
}

// invocation is one probe call. Empty fields are omitted so each probe receives
// only the flags it uses.
type invocation struct {
	mode       string
	addr       string
	serverName string
	runnerID   string
	cert       string
	key        string
	instance   string
	profile    string
	authMethod string
	graphRev   string
	model      string
	prompt     string
	target     string
	expect     string
	timeout    string
}

func (inv invocation) args() []string {
	pairs := [][2]string{
		{"-mode", inv.mode},
		{"-addr", inv.addr},
		{"-server-name", inv.serverName},
		{"-runner-id", inv.runnerID},
		{"-cert", inv.cert},
		{"-key", inv.key},
		{"-instance", inv.instance},
		{"-profile", inv.profile},
		{"-auth-method", inv.authMethod},
		{"-graph-revision", inv.graphRev},
		{"-model", inv.model},
		{"-prompt", inv.prompt},
		{"-target", inv.target},
		{"-expect", inv.expect},
		{"-timeout", inv.timeout},
	}
	out := make([]string, 0, len(pairs)*2)
	for _, pair := range pairs {
		if pair[1] != "" {
			out = append(out, pair[0], pair[1])
		}
	}
	return out
}

type probeOutput struct {
	raw    string
	fields map[string]any
}

func parseProbeOutput(raw string) probeOutput {
	lines := strings.Split(strings.TrimSpace(raw), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var fields map[string]any
		if err := json.Unmarshal([]byte(line), &fields); err != nil {
			continue
		}
		return probeOutput{raw: line, fields: fields}
	}
	return probeOutput{}
}

func (o probeOutput) str(key string) string {
	value, _ := o.fields[key].(string)
	return value
}

func (o probeOutput) int(key string) int {
	switch value := o.fields[key].(type) {
	case float64:
		return int(value)
	case int:
		return value
	}
	return 0
}

func (o probeOutput) bool(key string) bool {
	value, _ := o.fields[key].(bool)
	return value
}

// pickModelOption prefers a non-default advertised option (the story 1A lesson:
// the default is not proof of selection) and falls back to the current value.
func pickModelOption(out probeOutput) string {
	options, _ := out.fields["modelOptions"].([]any)
	for _, entry := range options {
		option, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		isDefault, _ := option["default"].(bool)
		value, _ := option["value"].(string)
		if value == "" || isDefault {
			continue
		}
		return value
	}
	return out.str("currentModelOption")
}

func secretForTurn(secret string, instance pkiInstance) string {
	if secret != "" {
		return secret
	}
	return instance.canary
}

// --- container metadata -----------------------------------------------------

type containerInspect struct {
	Config struct {
		Env []string `json:"Env"`
	} `json:"Config"`
	Mounts []struct {
		Type        string `json:"Type"`
		Name        string `json:"Name"`
		Source      string `json:"Source"`
		Destination string `json:"Destination"`
	} `json:"Mounts"`
}

func inspectContainer(t *testing.T, docker *dockerCLI, service string) containerInspect {
	t.Helper()
	raw, err := docker.dockerOutput("inspect", docker.container(service))
	if err != nil {
		t.Fatalf("inspect %s: %v", service, err)
	}
	var inspected []containerInspect
	if err := json.Unmarshal([]byte(raw), &inspected); err != nil {
		t.Fatalf("decode inspect %s: %v", service, err)
	}
	if len(inspected) != 1 {
		t.Fatalf("inspect %s returned %d objects", service, len(inspected))
	}
	return inspected[0]
}

// assertDisjointCredentialVolumes proves the two instances cannot read each
// other's credentials: different named volumes, one mount each, no host bind and
// no shared parent.
func assertDisjointCredentialVolumes(t *testing.T, docker *dockerCLI, pki *testPKI) {
	t.Helper()
	volumes := map[string]string{}
	for _, instance := range pki.instances {
		inspected := inspectContainer(t, docker, instance.service)
		credentialMounts := 0
		for _, mount := range inspected.Mounts {
			if mount.Type == "bind" {
				t.Fatalf("%s: %s is a host bind mount (%s); only named volumes are allowed", instance.id, mount.Destination, mount.Source)
			}
			if mount.Destination == credentialDir {
				credentialMounts++
				volumes[instance.id] = mount.Name
			}
			if strings.HasPrefix(mount.Destination, "/var/run/") {
				t.Fatalf("%s: %s exposes a runtime socket", instance.id, mount.Destination)
			}
		}
		if credentialMounts != 1 {
			t.Fatalf("%s: expected exactly one credential mount, got %d", instance.id, credentialMounts)
		}
		if volumes[instance.id] == "" {
			t.Fatalf("%s: credential mount has no volume name", instance.id)
		}
		for _, entry := range inspected.Config.Env {
			name, _, _ := strings.Cut(entry, "=")
			if strings.Contains(name, "SECRET") || strings.Contains(name, "TOKEN") || strings.HasSuffix(name, "_KEY") {
				t.Fatalf("%s: credential-shaped environment entry %q", instance.id, name)
			}
		}
	}
	if len(volumes) != 2 {
		t.Fatalf("expected two runner instances, got %d", len(volumes))
	}
	first, second := pki.instances[0].id, pki.instances[1].id
	if volumes[first] == volumes[second] {
		t.Fatalf("both runners mount the same credential volume %q", volumes[first])
	}
	t.Logf("credential volumes are disjoint: %s -> %s, %s -> %s", first, volumes[first], second, volumes[second])
}
