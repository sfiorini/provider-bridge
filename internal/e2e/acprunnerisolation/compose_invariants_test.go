// Package acprunnerisolation_test holds the container-side gates for the ACP
// runner packaging (story 3B).
//
// Two layers, deliberately separated by cost:
//
//   - The compose/Dockerfile invariants in this file need no container runtime.
//     They run on every `go test ./...` and fail when the shipped example
//     deployment loses an isolation property (read-only root, nonroot UID,
//     process/resource bounds, private network, no published port, no host
//     state mounts, secrets as files and not as environment, per-instance
//     credential volume, pinned artifacts, a configuration whose paths and
//     port match the Compose mounts).
//   - TestRunnerIsolation (isolation_test.go, build tag `e2e`) runs two real
//     runner containers. It is opt-in because it needs a container runtime and
//     two locally built images.
//
// The invariants are assertions about text and structure, not about Docker's
// interpretation: they are a drift alarm between the Dockerfile, the example
// Compose service, the example runner configuration and the test recipe. The
// live gate is the only thing that proves the runtime behaviour.
package acprunnerisolation_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	repoRoot         = "../../.."
	exampleCompose   = "docker-compose.example.yml"
	exampleRunner    = "config.acp-runner.example.yml"
	runnerDockerfile = "Dockerfile.acp-runner"
	testRecipe       = "internal/e2e/acprunnerisolation/testdata/two-instance.compose.yml"

	runnerUID     = "65532"
	runnerGID     = "65532"
	privatePort   = "38441"
	configSecret  = "/run/secrets/acp-runner/config.yml"
	credentialDir = "/var/lib/acp-runner/credentials"
	workspaceDir  = "/var/lib/acp-runner/workspaces"
)

// --- compose schema (only the fields the invariants read) --------------------

type composeFile struct {
	Services map[string]composeService `yaml:"services"`
	Networks map[string]composeNetwork `yaml:"networks"`
	Volumes  map[string]composeVolume  `yaml:"volumes"`
	Secrets  map[string]composeSecret  `yaml:"secrets"`
}

type composeService struct {
	Image         string                   `yaml:"image"`
	Build         *composeBuild            `yaml:"build"`
	Profiles      []string                 `yaml:"profiles"`
	ContainerName string                   `yaml:"container_name"`
	Restart       string                   `yaml:"restart"`
	ReadOnly      *bool                    `yaml:"read_only"`
	User          string                   `yaml:"user"`
	CapDrop       []string                 `yaml:"cap_drop"`
	SecurityOpt   []string                 `yaml:"security_opt"`
	CPUS          string                   `yaml:"cpus"`
	MemLimit      string                   `yaml:"mem_limit"`
	MemswapLimit  string                   `yaml:"memswap_limit"`
	PidsLimit     *int64                   `yaml:"pids_limit"`
	Ulimits       map[string]composeUlimit `yaml:"ulimits"`
	Logging       *composeLogging          `yaml:"logging"`
	Ports         []string                 `yaml:"ports"`
	Expose        []string                 `yaml:"expose"`
	Networks      []string                 `yaml:"networks"`
	Secrets       []composeServiceSecret   `yaml:"secrets"`
	Volumes       []any                    `yaml:"volumes"`
	Tmpfs         []string                 `yaml:"tmpfs"`
	Environment   map[string]any           `yaml:"environment"`
	EnvFile       []string                 `yaml:"env_file"`
	Command       []string                 `yaml:"command"`
}

type composeBuild struct {
	Context    string            `yaml:"context"`
	Dockerfile string            `yaml:"dockerfile"`
	Args       map[string]string `yaml:"args"`
}

type composeUlimit struct {
	Soft int64 `yaml:"soft"`
	Hard int64 `yaml:"hard"`
}

type composeLogging struct {
	Driver  string            `yaml:"driver"`
	Options map[string]string `yaml:"options"`
}

type composeServiceSecret struct {
	Source string `yaml:"source"`
	Target string `yaml:"target"`
	Mode   string `yaml:"mode"`
	UID    string `yaml:"uid"`
	GID    string `yaml:"gid"`
}

// composeMount is the long-syntax volume mount.
type composeMount struct {
	Type   string `yaml:"type"`
	Source string `yaml:"source"`
	Target string `yaml:"target"`
	Volume *struct {
		NoCopy bool `yaml:"nocopy"`
	} `yaml:"volume"`
}

type composeNetwork struct {
	Internal bool `yaml:"internal"`
}

type composeVolume struct {
	Name       string            `yaml:"name"`
	Driver     string            `yaml:"driver"`
	DriverOpts map[string]string `yaml:"driver_opts"`
	External   bool              `yaml:"external"`
}

type composeSecret struct {
	File     string `yaml:"file"`
	External bool   `yaml:"external"`
}

// runnerConfig is the subset of config.acp-runner.example.yml the invariants
// cross-check against the Compose service.
type runnerConfig struct {
	Runner struct {
		ID             string `yaml:"id"`
		Listen         string `yaml:"listen"`
		BridgeIdentity string `yaml:"bridgeIdentity"`
		SelfHealth     *bool  `yaml:"selfHealth"`
		TLS            struct {
			CertFile     string `yaml:"certFile"`
			KeyFile      string `yaml:"keyFile"`
			ClientCAFile string `yaml:"clientCAFile"`
			ServerName   string `yaml:"serverName"`
		} `yaml:"tls"`
		CredentialDir string `yaml:"credentialDir"`
		WorkspaceDir  string `yaml:"workspaceDir"`
	} `yaml:"runner"`
	Profiles []struct {
		ID            string   `yaml:"id"`
		Executable    string   `yaml:"executable"`
		Args          []string `yaml:"args"`
		AuthMethods   []string `yaml:"authMethods"`
		ModelConfigID string   `yaml:"modelConfigId"`
		AgentVersion  string   `yaml:"agentVersion"`
	} `yaml:"profiles"`
}

// --- helpers ----------------------------------------------------------------

func loadCompose(t *testing.T, rel string) composeFile {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot, rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	var file composeFile
	if err := yaml.Unmarshal(raw, &file); err != nil {
		t.Fatalf("parse %s: %v", rel, err)
	}
	if len(file.Services) == 0 {
		t.Fatalf("%s has no services", rel)
	}
	return file
}

// mounts returns the long-syntax mounts of a service, failing on short syntax
// so a host bind cannot hide in the string form.
func mounts(t *testing.T, name string, svc composeService) []composeMount {
	t.Helper()
	out := make([]composeMount, 0, len(svc.Volumes))
	for i, entry := range svc.Volumes {
		raw, ok := entry.(map[string]any)
		if !ok {
			t.Fatalf("%s volumes[%d] uses short syntax (%v); the example must spell out type/source/target", name, i, entry)
		}
		encoded, err := yaml.Marshal(raw)
		if err != nil {
			t.Fatalf("%s volumes[%d]: %v", name, i, err)
		}
		var mount composeMount
		if err := yaml.Unmarshal(encoded, &mount); err != nil {
			t.Fatalf("%s volumes[%d]: %v", name, i, err)
		}
		out = append(out, mount)
	}
	return out
}

func secretSources(svc composeService) map[string]composeServiceSecret {
	out := make(map[string]composeServiceSecret, len(svc.Secrets))
	for _, secret := range svc.Secrets {
		out[secret.Source] = secret
	}
	return out
}

func requireContains(t *testing.T, where string, values []string, want string) {
	t.Helper()
	for _, value := range values {
		if value == want || strings.HasPrefix(value, want+":") {
			return
		}
	}
	t.Fatalf("%s: expected %q, got %v", where, want, values)
}

func requireNoHostMount(t *testing.T, where string, mount composeMount) {
	t.Helper()
	if mount.Type != "volume" {
		t.Fatalf("%s: mount %s is type %q; only named volumes and tmpfs are allowed", where, mount.Target, mount.Type)
	}
	if mount.Target == "/var/run/docker.sock" || strings.HasPrefix(mount.Target, "/var/run/") {
		t.Fatalf("%s: mount %s would expose a runtime socket", where, mount.Target)
	}
}

// TestExampleRunnerComposeIsolation asserts the shipped example deployment: the
// opt-in runner, its limits, its private network, its mounts and its secrets.
func TestExampleRunnerComposeIsolation(t *testing.T) {
	file := loadCompose(t, exampleCompose)

	svc, ok := file.Services["acp-runner"]
	if !ok {
		t.Fatalf("%s has no acp-runner service", exampleCompose)
	}

	// Opt-in: a default `docker compose up` must stay gateway-only.
	requireContains(t, "acp-runner.profiles", svc.Profiles, "acp")
	if len(svc.Profiles) != 1 {
		t.Fatalf("acp-runner must be gated by exactly one profile, got %v", svc.Profiles)
	}

	if svc.ReadOnly == nil || !*svc.ReadOnly {
		t.Fatalf("acp-runner must set read_only: true")
	}
	if svc.User != runnerUID+":"+runnerGID {
		t.Fatalf("acp-runner must run as %s:%s, got %q", runnerUID, runnerGID, svc.User)
	}
	requireContains(t, "acp-runner.cap_drop", svc.CapDrop, "ALL")
	requireContains(t, "acp-runner.security_opt", svc.SecurityOpt, "no-new-privileges:true")

	// Quotas and process bounds.
	if svc.PidsLimit == nil || *svc.PidsLimit <= 0 {
		t.Fatalf("acp-runner must bound the process count (pids_limit)")
	}
	if svc.PidsLimit != nil && *svc.PidsLimit > 1024 {
		t.Fatalf("acp-runner pids_limit %d is not a meaningful bound", *svc.PidsLimit)
	}
	if svc.MemLimit == "" || svc.MemswapLimit == "" {
		t.Fatalf("acp-runner must bound memory (mem_limit and memswap_limit)")
	}
	if svc.CPUS == "" {
		t.Fatalf("acp-runner must bound CPU")
	}
	if svc.Logging == nil || svc.Logging.Driver != "json-file" {
		t.Fatalf("acp-runner must bound its logs with a json-file driver")
	}
	if svc.Logging.Options["max-size"] == "" || svc.Logging.Options["max-file"] == "" {
		t.Fatalf("acp-runner log rotation must set max-size and max-file")
	}
	if _, ok := svc.Ulimits["nofile"]; !ok {
		t.Fatalf("acp-runner must bound open files (ulimits.nofile)")
	}

	// Private listener: never published, never on the default network.
	if len(svc.Ports) != 0 {
		t.Fatalf("acp-runner must not publish a port, got %v", svc.Ports)
	}
	requireContains(t, "acp-runner.expose", svc.Expose, privatePort)
	if len(svc.Networks) != 1 || svc.Networks[0] != "acp-runner" {
		t.Fatalf("acp-runner must join only the private runner network, got %v", svc.Networks)
	}
	network, ok := file.Networks["acp-runner"]
	if !ok || !network.Internal {
		t.Fatalf("network acp-runner must be declared internal: true")
	}
	// The gateway is the only other member.
	gateway, ok := file.Services["providerbridge"]
	if !ok {
		t.Fatalf("%s has no providerbridge service", exampleCompose)
	}
	requireContains(t, "providerbridge.networks", gateway.Networks, "acp-runner")

	// Configuration and identity travel as files, never as environment.
	if len(svc.Environment) != 0 {
		t.Fatalf("acp-runner must not take environment at all (secrets belong in files), got %v", svc.Environment)
	}
	if len(svc.EnvFile) != 0 {
		t.Fatalf("acp-runner must not read an env_file, got %v", svc.EnvFile)
	}
	secrets := secretSources(svc)
	for _, source := range []string{"acp-runner-config", "acp-runner-tls-cert", "acp-runner-tls-key", "acp-runner-bridge-ca"} {
		secret, ok := secrets[source]
		if !ok {
			t.Fatalf("acp-runner must mount secret %q", source)
		}
		if !strings.HasPrefix(secret.Target, "/run/secrets/acp-runner/") {
			t.Fatalf("secret %q target %q must live under /run/secrets/acp-runner/", source, secret.Target)
		}
		if secret.Mode != "0400" {
			t.Fatalf("secret %q must be mode 0400, got %q", source, secret.Mode)
		}
		if secret.UID != runnerUID || secret.GID != runnerGID {
			t.Fatalf("secret %q must be owned %s:%s, got %s:%s", source, runnerUID, runnerGID, secret.UID, secret.GID)
		}
		if declaration, ok := file.Secrets[source]; !ok {
			t.Fatalf("secret %q is not declared at the top level", source)
		} else if declaration.File == "" && !declaration.External {
			t.Fatalf("secret %q has no file or external source", source)
		}
	}

	// Exactly two mounts: one durable credential volume, one ephemeral
	// workspace volume. Both per instance, both named.
	serviceMounts := mounts(t, "acp-runner", svc)
	if len(serviceMounts) != 2 {
		t.Fatalf("acp-runner must mount exactly the two state volumes, got %d: %v", len(serviceMounts), serviceMounts)
	}
	byTarget := map[string]composeMount{}
	for _, mount := range serviceMounts {
		requireNoHostMount(t, "acp-runner", mount)
		byTarget[mount.Target] = mount
	}
	credentialsMount, ok := byTarget[credentialDir]
	if !ok || credentialsMount.Source != "acp-runner-credentials" {
		t.Fatalf("acp-runner must mount the per-instance credential volume at %s, got %v", credentialDir, credentialsMount)
	}
	workspaceMount, ok := byTarget[workspaceDir]
	if !ok || workspaceMount.Source != "acp-runner-workspaces" {
		t.Fatalf("acp-runner must mount the ephemeral workspace volume at %s, got %v", workspaceDir, workspaceMount)
	}

	// The workspace volume is size-limited, ephemeral and owned by the runner
	// UID (the runner chmods it to 0700 on startup and must own it to do so).
	workspaceVolume, ok := file.Volumes["acp-runner-workspaces"]
	if !ok {
		t.Fatalf("volume acp-runner-workspaces is not declared")
	}
	if workspaceVolume.Driver != "local" {
		t.Fatalf("workspace volume driver must be local, got %q", workspaceVolume.Driver)
	}
	if workspaceVolume.DriverOpts["type"] != "tmpfs" || workspaceVolume.DriverOpts["device"] != "tmpfs" {
		t.Fatalf("workspace volume must be a tmpfs volume, got %v", workspaceVolume.DriverOpts)
	}
	options := workspaceVolume.DriverOpts["o"]
	for _, want := range []string{"size=", "uid=" + runnerUID, "gid=" + runnerGID, "mode=0700"} {
		if !strings.Contains(options, want) {
			t.Fatalf("workspace volume options must contain %q, got %q", want, options)
		}
	}

	// The credential volume is durable and belongs to this instance alone.
	if _, ok := file.Volumes["acp-runner-credentials"]; !ok {
		t.Fatalf("volume acp-runner-credentials is not declared")
	}
	for name, other := range file.Services {
		if name == "acp-runner" {
			continue
		}
		for _, mount := range other.Volumes {
			if text, ok := mount.(string); ok && strings.Contains(text, "acp-runner-credentials") {
				t.Fatalf("service %q mounts the runner credential volume: %s", name, text)
			}
			if raw, ok := mount.(map[string]any); ok && raw["source"] == "acp-runner-credentials" {
				t.Fatalf("service %q mounts the runner credential volume", name)
			}
		}
	}

	// /tmp is scratch only.
	if len(svc.Tmpfs) == 0 {
		t.Fatalf("acp-runner must provide a bounded tmpfs for /tmp")
	}
	tmpfs := strings.Join(svc.Tmpfs, ",")
	for _, want := range []string{"/tmp:size=", "noexec", "nosuid", "nodev"} {
		if !strings.Contains(tmpfs, want) {
			t.Fatalf("acp-runner tmpfs must contain %q, got %q", want, tmpfs)
		}
	}

	// Nothing may bind a host path anywhere in the example.
	for name, service := range file.Services {
		for _, mount := range service.Volumes {
			if raw, ok := mount.(map[string]any); ok && raw["type"] == "bind" {
				t.Fatalf("service %q uses a bind mount: %v", name, raw)
			}
			if text, ok := mount.(string); ok && strings.Contains(text, "docker.sock") {
				t.Fatalf("service %q mounts the Docker socket: %s", name, text)
			}
		}
	}
}

// TestRunnerConfigMatchesCompose keeps config.acp-runner.example.yml, the
// image's configuration path and the Compose mounts in agreement. A runner that
// starts with a stale path fails at boot, so drift here is expensive.
func TestRunnerConfigMatchesCompose(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot, exampleRunner))
	if err != nil {
		t.Fatalf("read %s: %v", exampleRunner, err)
	}
	var cfg runnerConfig
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("parse %s: %v", exampleRunner, err)
	}

	if cfg.Runner.ID != "acp-runner" {
		t.Fatalf("runner.id must equal the container identity acp-runner, got %q", cfg.Runner.ID)
	}
	if cfg.Runner.BridgeIdentity != "provider-bridge" {
		t.Fatalf("runner.bridgeIdentity must be provider-bridge, got %q", cfg.Runner.BridgeIdentity)
	}
	if cfg.Runner.SelfHealth == nil || !*cfg.Runner.SelfHealth {
		t.Fatalf("runner.selfHealth must be true so the container readiness probe needs no gateway credential")
	}
	if !strings.HasSuffix(cfg.Runner.Listen, ":"+privatePort) {
		t.Fatalf("runner.listen must use the private port %s, got %q", privatePort, cfg.Runner.Listen)
	}
	if cfg.Runner.CredentialDir != credentialDir {
		t.Fatalf("runner.credentialDir must match the Compose mount %q, got %q", credentialDir, cfg.Runner.CredentialDir)
	}
	if cfg.Runner.WorkspaceDir != workspaceDir {
		t.Fatalf("runner.workspaceDir must match the Compose mount %q, got %q", workspaceDir, cfg.Runner.WorkspaceDir)
	}
	if cfg.Runner.TLS.CertFile != "/run/secrets/acp-runner/tls.crt" ||
		cfg.Runner.TLS.KeyFile != "/run/secrets/acp-runner/tls.key" ||
		cfg.Runner.TLS.ClientCAFile != "/run/secrets/acp-runner/bridge-ca.crt" {
		t.Fatalf("runner.tls paths must match the Compose secret targets, got %+v", cfg.Runner.TLS)
	}

	if len(cfg.Profiles) == 0 {
		t.Fatalf("%s must document at least one profile", exampleRunner)
	}
	for i, profile := range cfg.Profiles {
		if profile.ID == "opencode" && profile.Executable != "/opt/opencode/opencode" {
			t.Fatalf("profiles[%d] must use the executable installed by the pinned OpenCode image", i)
		}
		if profile.ID == "" || profile.Executable == "" || profile.ModelConfigID == "" {
			t.Fatalf("profiles[%d] must declare id, executable and modelConfigId", i)
		}
		if len(profile.AuthMethods) == 0 {
			t.Fatalf("profiles[%d] must declare its supported auth methods", i)
		}
	}
}

// TestRunnerDockerfileIsolation asserts the image cannot lose the properties the
// Compose service relies on: digest-pinned inputs, the qualified agent artifact,
// an init process, a nonroot UID and the same configuration path everywhere.
func TestRunnerDockerfileIsolation(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot, runnerDockerfile))
	if err != nil {
		t.Fatalf("read %s: %v", runnerDockerfile, err)
	}
	text := string(raw)
	firstFrom := strings.Index(text, "\nFROM ")
	globalAgent := strings.Index(text, "\nARG AGENT_IMAGE=")
	if firstFrom < 0 || globalAgent < 0 || globalAgent > firstFrom {
		t.Fatal("AGENT_IMAGE must be declared globally before the first FROM")
	}

	for _, want := range []struct{ needle, why string }{
		{"ARG GO_BUILDER_IMAGE", "the Go builder must be an explicit build argument"},
		{"@sha256:[0-9a-f]{64}$", "the Go builder must be refused unless digest-pinned"},
		{"ARG AGENT_IMAGE", "the agent artifact must be an explicit build argument"},
		{"COPY --from=builder --chown=65532:65532 /out/acp-runner", "the runner binary must be owned by the runner UID"},
		{"USER 65532:65532", "the image must run as the nonroot runner UID"},
		{"ENTRYPOINT [\"/usr/bin/tini\", \"--\", \"/usr/local/bin/acp-runner\"]", "an init process must be PID 1 so descendants are reaped"},
		{"install -d -o 65532 -g 65532 -m 0700", "state directories must be created with the runner UID"},
		{configSecret, "the image default and healthcheck must use the Compose configuration path"},
		{"-check", "readiness must dial the runner identity and require health"},
		{credentialDir, "the credential volume target must exist in the image"},
		{workspaceDir, "the workspace volume target must exist in the image"},
		{"tini version ${TINI_VERSION}", "the only added package must be version-asserted"},
	} {
		if !strings.Contains(text, want.needle) {
			t.Fatalf("%s must contain %q (%s)", runnerDockerfile, want.needle, want.why)
		}
	}
	if strings.Contains(text, "USER root\n\nCOPY") {
		t.Fatalf("%s must not leave the build as root at the end", runnerDockerfile)
	}
}

// TestTwoInstanceRecipeIsolation asserts the gate recipe actually tests what the
// story claims: two instances, separate networks, separate credential volumes
// and a cross-instance certificate that really belongs to the sibling.
func TestTwoInstanceRecipeIsolation(t *testing.T) {
	file := loadCompose(t, testRecipe)

	for _, name := range []string{"runner1", "runner2"} {
		svc, ok := file.Services[name]
		if !ok {
			t.Fatalf("%s has no %s service", testRecipe, name)
		}
		if svc.ReadOnly == nil || !*svc.ReadOnly {
			t.Fatalf("%s must run with a read-only root filesystem", name)
		}
		if svc.User != runnerUID+":"+runnerGID {
			t.Fatalf("%s must run as %s:%s, got %q", name, runnerUID, runnerGID, svc.User)
		}
		requireContains(t, name+".cap_drop", svc.CapDrop, "ALL")
		if len(svc.Ports) != 0 {
			t.Fatalf("%s must not publish a port, got %v", name, svc.Ports)
		}
		if svc.PidsLimit == nil || *svc.PidsLimit <= 0 {
			t.Fatalf("%s must bound the process count", name)
		}
		if len(svc.Networks) != 1 {
			t.Fatalf("%s must join exactly one private network, got %v", name, svc.Networks)
		}
		if !file.Networks[svc.Networks[0]].Internal {
			t.Fatalf("%s network %q must be internal", name, svc.Networks[0])
		}
		serviceMounts := mounts(t, name, svc)
		credentialMounts := 0
		for _, mount := range serviceMounts {
			requireNoHostMount(t, name, mount)
			if mount.Target == credentialDir {
				credentialMounts++
				if mount.Source != name+"-credentials" {
					t.Fatalf("%s must mount its own credential volume, got %q", name, mount.Source)
				}
			}
			if mount.Target == workspaceDir && mount.Source != name+"-workspaces" {
				t.Fatalf("%s must mount its own workspace volume, got %q", name, mount.Source)
			}
		}
		if credentialMounts != 1 {
			t.Fatalf("%s must mount exactly one credential volume, got %d", name, credentialMounts)
		}
	}

	if file.Services["runner1"].Networks[0] == file.Services["runner2"].Networks[0] {
		t.Fatalf("the two runners must not share a network")
	}

	// The probes must carry the sibling's identity, otherwise the
	// unauthorized-RPC assertion proves nothing.
	for probe, other := range map[string]string{"probe1": "runner2", "probe2": "runner1"} {
		svc, ok := file.Services[probe]
		if !ok {
			t.Fatalf("%s has no %s service", testRecipe, probe)
		}
		home := "runner1"
		if probe == "probe2" {
			home = "runner2"
		}
		if len(svc.Networks) != 1 || svc.Networks[0] != file.Services[home].Networks[0] {
			t.Fatalf("%s must share the network of %s", probe, home)
		}
		certs := secretSources(svc)
		for _, secret := range []string{"ca", "bridge-cert", "bridge-key", "impostor-cert", "impostor-key"} {
			if _, ok := certs[secret]; !ok {
				t.Fatalf("%s must carry %q", probe, secret)
			}
		}
		otherCert, ok := certs[other+"-cert"]
		if !ok || otherCert.Target != "/run/secrets/pki/other.crt" {
			t.Fatalf("%s must mount %s's certificate as the cross-instance identity", probe, other)
		}
		if _, ok := certs[other+"-key"]; !ok {
			t.Fatalf("%s must mount %s's key as the cross-instance identity", probe, other)
		}
	}
}
