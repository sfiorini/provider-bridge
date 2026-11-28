package acprunner

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Default limits. Every one is a bound the runner enforces itself; the gateway
// may tighten them per turn but can never widen them.
const (
	DefaultStartupTimeout    = 60 * time.Second
	DefaultTurnTimeout       = 15 * time.Minute
	DefaultCancelGrace       = 10 * time.Second
	DefaultKillTimeout       = 5 * time.Second
	DefaultPermissionTimeout = 20 * time.Second
	DefaultShutdownGrace     = 30 * time.Second
	DefaultStageTimeout      = 15 * time.Minute
	DefaultLeaseTTL          = time.Hour
	DefaultMaxFrameBytes     = 4 << 20
	DefaultMaxUpdates        = 200000
	DefaultMaxDiagnostic     = 64 << 10
	DefaultMaxConcurrent     = 8
	DefaultMaxPromptBytes    = 1 << 20
)

// Duration is a YAML duration such as "60s" or "15m".
type Duration time.Duration

// UnmarshalYAML decodes a duration string.
func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	var raw string
	if err := node.Decode(&raw); err != nil {
		return err
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", raw, err)
	}
	*d = Duration(parsed)
	return nil
}

// MarshalYAML encodes a duration string.
func (d Duration) MarshalYAML() (any, error) { return time.Duration(d).String(), nil }

// Std returns the duration as a time.Duration.
func (d Duration) Std() time.Duration { return time.Duration(d) }

// Config is the runner's complete configuration file. The gateway never
// supplies executable paths, environments, working directories or MCP
// endpoints: those are deployment inputs that belong to this file.
type Config struct {
	Runner  RunnerConfig  `yaml:"runner" json:"runner"`
	Limits  LimitsConfig  `yaml:"limits" json:"limits"`
	Profile []ProfileSpec `yaml:"profiles" json:"profiles"`
}

// RunnerConfig is the process identity, listener and storage layout.
type RunnerConfig struct {
	// ID is the runner identity this process presents and expects in its own
	// certificate. Mandatory.
	ID string `yaml:"id" json:"id"`
	// Listen is the private-network RPC address. Mandatory.
	Listen string `yaml:"listen" json:"listen"`
	// BridgeIdentity is the only peer identity allowed full RPC access. It
	// must equal the DNS name / common name in the bridge certificate.
	BridgeIdentity string `yaml:"bridgeIdentity" json:"bridgeIdentity"`
	// Generation optionally pins the runner generation. Zero derives a
	// monotonically increasing generation from the process start.
	Generation uint64 `yaml:"generation" json:"generation"`
	// TLS carries the mutual-TLS material.
	TLS TLSFiles `yaml:"tls" json:"tls"`
	// CredentialDir is the write-only credential volume.
	CredentialDir string `yaml:"credentialDir" json:"credentialDir"`
	// WorkspaceDir is the parent of per-session private workspaces.
	WorkspaceDir string `yaml:"workspaceDir" json:"workspaceDir"`
	// SelfHealth permits the runner's own identity to call runner/health, so
	// a container healthcheck needs no bridge credential. Defaults to true.
	SelfHealth *bool `yaml:"selfHealth" json:"selfHealth"`
}

// TLSFiles names the runner certificate, key and the CA that signed the
// bridge certificate.
type TLSFiles struct {
	CertFile     string `yaml:"certFile" json:"certFile"`
	KeyFile      string `yaml:"keyFile" json:"keyFile"`
	ClientCAFile string `yaml:"clientCAFile" json:"clientCAFile"`
	// ServerName is the identity used by -check when verifying the runner
	// certificate. Defaults to Runner.ID.
	ServerName string `yaml:"serverName" json:"serverName"`
}

// LimitsConfig bounds every runner resource.
type LimitsConfig struct {
	StartupTimeout    Duration `yaml:"startupTimeout" json:"startupTimeout"`
	TurnTimeout       Duration `yaml:"turnTimeout" json:"turnTimeout"`
	CancelGrace       Duration `yaml:"cancelGrace" json:"cancelGrace"`
	KillTimeout       Duration `yaml:"killTimeout" json:"killTimeout"`
	PermissionTimeout Duration `yaml:"permissionTimeout" json:"permissionTimeout"`
	ShutdownGrace     Duration `yaml:"shutdownGrace" json:"shutdownGrace"`
	StageTimeout      Duration `yaml:"stageTimeout" json:"stageTimeout"`
	LeaseTTL          Duration `yaml:"leaseTTL" json:"leaseTTL"`
	MaxFrameBytes     int      `yaml:"maxFrameBytes" json:"maxFrameBytes"`
	MaxUpdates        int      `yaml:"maxUpdatesPerTurn" json:"maxUpdatesPerTurn"`
	MaxDiagnostic     int      `yaml:"maxDiagnosticBytes" json:"maxDiagnosticBytes"`
	MaxConcurrent     int      `yaml:"maxConcurrentTurns" json:"maxConcurrentTurns"`
	MaxPromptBytes    int      `yaml:"maxPromptBytes" json:"maxPromptBytes"`
}

// ProfileSpec is one administrator-installed agent profile. Consumers cannot
// select or alter any of it.
type ProfileSpec struct {
	ID             string            `yaml:"id" json:"id"`
	AgentVersion   string            `yaml:"agentVersion" json:"agentVersion"`
	Executable     string            `yaml:"executable" json:"executable"`
	Args           []string          `yaml:"args" json:"args"`
	CredentialEnv  string            `yaml:"credentialEnv" json:"credentialEnv"`
	AuthMethods    []string          `yaml:"authMethods" json:"authMethods"`
	ModelConfigID  string            `yaml:"modelConfigId" json:"modelConfigId"`
	PromptCaps     PromptCapsSpec    `yaml:"promptCaps" json:"promptCaps"`
	Permission     PermissionModes   `yaml:"permissionModes" json:"permissionModes"`
	MCPServers     []MCPServerSpec   `yaml:"mcpServers" json:"mcpServers"`
	Env            map[string]string `yaml:"env" json:"env"`
	EnvPassthrough []string          `yaml:"envPassthrough" json:"envPassthrough"`
	Notes          map[string]string `yaml:"notes" json:"notes"`
}

// PromptCapsSpec declares what the profile can represent end to end. It is a
// tested matrix, not a guess: a false capability is rejected before any turn.
type PromptCapsSpec struct {
	Text            bool `yaml:"text" json:"text"`
	Image           bool `yaml:"image" json:"image"`
	PublicReasoning bool `yaml:"publicReasoning" json:"publicReasoning"`
}

// PermissionModes lists the permission policies an administrator allows for
// this profile.
type PermissionModes struct {
	AllowDeny          bool `yaml:"deny" json:"deny"`
	AllowWorkspaceRead bool `yaml:"workspaceRead" json:"workspaceRead"`
}

// MCPServerSpec is one administrator-vetted MCP server. Only HTTP transport is
// supported; SSE and stdio are rejected.
type MCPServerSpec struct {
	Name      string `yaml:"name" json:"name"`
	Transport string `yaml:"transport" json:"transport"`
	URL       string `yaml:"url" json:"url"`
	Required  bool   `yaml:"required" json:"required"`
}

// LoadConfig reads and validates a runner configuration file.
func LoadConfig(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read runner config: %w", err)
	}
	var cfg Config
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("decode runner config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

var credentialEnvName = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

// sensitiveEnvName reports names that look like provider secrets. The only
// secret an agent may receive is the staged credential in credentialEnv.
func sensitiveEnvName(name string) bool {
	upper := strings.ToUpper(name)
	if strings.Contains(upper, "PASSWORD") || strings.Contains(upper, "SECRET") {
		return true
	}
	for _, suffix := range []string{"_API_KEY", "_TOKEN", "_KEY"} {
		if strings.HasSuffix(upper, suffix) {
			return true
		}
	}
	return false
}

// Validate rejects incomplete or unsafe configuration. Every error names the
// field so a container start failure is actionable.
func (c *Config) Validate() error {
	var problems []string
	limits := c.EffectiveLimits()
	if limits.LeaseTTL < limits.TurnTimeout+limits.CancelGrace+4*limits.KillTimeout {
		problems = append(problems, "limits.leaseTTL must cover limits.turnTimeout plus cancellation and the bounded close/interrupt/kill reap window")
	}
	if strings.TrimSpace(c.Runner.ID) == "" {
		problems = append(problems, "runner.id is required")
	}
	if strings.TrimSpace(c.Runner.Listen) == "" {
		problems = append(problems, "runner.listen is required")
	}
	if strings.TrimSpace(c.Runner.BridgeIdentity) == "" {
		problems = append(problems, "runner.bridgeIdentity is required")
	}
	if c.Runner.TLS.CertFile == "" || c.Runner.TLS.KeyFile == "" {
		problems = append(problems, "runner.tls.certFile and runner.tls.keyFile are required")
	}
	if c.Runner.TLS.ClientCAFile == "" {
		problems = append(problems, "runner.tls.clientCAFile is required")
	}
	if strings.TrimSpace(c.Runner.CredentialDir) == "" {
		problems = append(problems, "runner.credentialDir is required")
	}
	if strings.TrimSpace(c.Runner.WorkspaceDir) == "" {
		problems = append(problems, "runner.workspaceDir is required")
	}
	if len(c.Profile) == 0 {
		problems = append(problems, "at least one profile is required")
	}
	seen := map[string]bool{}
	for i := range c.Profile {
		p := &c.Profile[i]
		prefix := fmt.Sprintf("profiles[%d]", i)
		if strings.TrimSpace(p.ID) == "" {
			problems = append(problems, prefix+".id is required")
		} else if seen[p.ID] {
			problems = append(problems, fmt.Sprintf("profiles[%d].id %q is duplicated", i, p.ID))
		}
		seen[p.ID] = true
		if !filepath.IsAbs(p.Executable) {
			problems = append(problems, prefix+".executable must be an absolute path")
		}
		if len(p.AuthMethods) == 0 {
			problems = append(problems, prefix+".authMethods must list at least one supported method")
		}
		if p.CredentialEnv != "" && !credentialEnvName.MatchString(p.CredentialEnv) {
			problems = append(problems, prefix+".credentialEnv must be an upper-case environment name")
		}
		for name := range p.Env {
			where := prefix + ".env." + name
			if !credentialEnvName.MatchString(name) {
				problems = append(problems, where+" must be an upper-case environment name")
			}
			if name == p.CredentialEnv {
				problems = append(problems, where+" must not be the credential variable")
			}
			if sensitiveEnvName(name) {
				problems = append(problems, where+" looks like a secret; use credentials instead")
			}
		}
		for _, name := range p.EnvPassthrough {
			where := prefix + ".envPassthrough"
			if !credentialEnvName.MatchString(name) {
				problems = append(problems, where+" entries must be upper-case environment names")
			}
			if p.CredentialEnv != "" && name == p.CredentialEnv {
				problems = append(problems, where+" must not name the credential variable")
			}
			if sensitiveEnvName(name) {
				problems = append(problems, where+" must not pass secrets to the agent")
			}
		}
		if strings.TrimSpace(p.ModelConfigID) == "" {
			problems = append(problems, prefix+".modelConfigId is required")
		}
		if !p.Permission.AllowDeny && !p.Permission.AllowWorkspaceRead {
			problems = append(problems, prefix+".permissionModes must allow at least one mode")
		}
		for j := range p.MCPServers {
			srv := p.MCPServers[j]
			where := fmt.Sprintf("%s.mcpServers[%d]", prefix, j)
			if strings.TrimSpace(srv.Name) == "" {
				problems = append(problems, where+".name is required")
			}
			if srv.Transport != "http" {
				problems = append(problems, where+".transport must be \"http\" (SSE and stdio are not qualified)")
			}
			u, err := url.Parse(srv.URL)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				problems = append(problems, where+".url must be an absolute http(s) URL")
			} else if u.User != nil {
				problems = append(problems, where+".url must not embed credentials")
			}
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("invalid runner config: %s", strings.Join(problems, "; "))
	}
	return nil
}

// EffectiveLimits resolves the configured limits with defaults applied.
func (c *Config) EffectiveLimits() Limits {
	l := Limits{
		StartupTimeout:    c.Limits.StartupTimeout.Std(),
		TurnTimeout:       c.Limits.TurnTimeout.Std(),
		CancelGrace:       c.Limits.CancelGrace.Std(),
		KillTimeout:       c.Limits.KillTimeout.Std(),
		PermissionTimeout: c.Limits.PermissionTimeout.Std(),
		ShutdownGrace:     c.Limits.ShutdownGrace.Std(),
		StageTimeout:      c.Limits.StageTimeout.Std(),
		LeaseTTL:          c.Limits.LeaseTTL.Std(),
		MaxFrameBytes:     c.Limits.MaxFrameBytes,
		MaxUpdates:        c.Limits.MaxUpdates,
		MaxDiagnostic:     c.Limits.MaxDiagnostic,
		MaxConcurrent:     c.Limits.MaxConcurrent,
		MaxPromptBytes:    c.Limits.MaxPromptBytes,
	}
	return l.Sanitized()
}

// Profiles resolves the profile specs into runtime profiles.
func (c *Config) Profiles() []Profile {
	out := make([]Profile, 0, len(c.Profile))
	for _, spec := range c.Profile {
		p := Profile{
			ID:            spec.ID,
			AgentVersion:  spec.AgentVersion,
			Executable:    spec.Executable,
			Args:          append([]string(nil), spec.Args...),
			CredentialEnv: spec.CredentialEnv,
			AuthMethods:   append([]string(nil), spec.AuthMethods...),
			ModelConfigID: spec.ModelConfigID,
			PromptCaps: PromptCapabilities{
				Text:            spec.PromptCaps.Text,
				Image:           spec.PromptCaps.Image,
				PublicReasoning: spec.PromptCaps.PublicReasoning,
			},
			PermissionModes: PermissionPolicies{
				Deny:          spec.Permission.AllowDeny,
				WorkspaceRead: spec.Permission.AllowWorkspaceRead,
			},
			Env: func() map[string]string {
				if len(spec.Env) == 0 {
					return nil
				}
				out := make(map[string]string, len(spec.Env))
				for k, v := range spec.Env {
					out[k] = v
				}
				return out
			}(),
			EnvPassthrough: append([]string(nil), spec.EnvPassthrough...),
			Notes:          spec.Notes,
		}
		for _, srv := range spec.MCPServers {
			p.MCP = append(p.MCP, MCPServer{Name: srv.Name, Transport: srv.Transport, URL: srv.URL, Required: srv.Required})
		}
		out = append(out, p)
	}
	return out
}

// SelfHealthAllowed reports whether the runner identity may call health.
func (c *Config) SelfHealthAllowed() bool {
	if c.Runner.SelfHealth == nil {
		return true
	}
	return *c.Runner.SelfHealth
}

// ProbeServerName is the identity -check verifies for the runner certificate.
func (c *Config) ProbeServerName() string {
	if c.Runner.TLS.ServerName != "" {
		return c.Runner.TLS.ServerName
	}
	return c.Runner.ID
}

// ErrConfig is returned for configuration problems.
var ErrConfig = errors.New("acprunner: invalid configuration")
