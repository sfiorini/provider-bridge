//go:build e2e

package acpqualification_test

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// TestQualificationSelection pins the rule that separates an explicit
// qualification command from a package sweep. It runs without the agent
// artifact (it never launches anything), so it is safe in `go test -tags=e2e
// ./...` and in CI.
//
// The contract:
//   - no -run selector, or a selector matching every qualification test, is a
//     sweep: the artifact-gated tests may skip;
//   - a selector that names some but not all qualification tests is a
//     deliberate request: those tests must fail when the artifact is absent.
func TestQualificationSelection(t *testing.T) {
	cases := []struct {
		name    string
		pattern string
		test    string
		want    bool
	}{
		{name: "no selector sweeps", pattern: "", test: "TestOpenCodeProfile", want: false},
		{name: "bare test prefix sweeps every qualification test", pattern: "TestOpenCode", test: "TestOpenCodeBudget", want: false},
		{name: "unanchored broad selector sweeps", pattern: "Test", test: "TestOpenCodeProfile", want: false},
		{name: "exact profile selection is explicit", pattern: "^TestOpenCodeProfile$", test: "TestOpenCodeProfile", want: true},
		{name: "exact budget selection is explicit", pattern: "^TestOpenCodeBudget$", test: "TestOpenCodeBudget", want: true},
		{name: "subtest selection is explicit", pattern: "TestOpenCodeBudget/natural-stop", test: "TestOpenCodeBudget", want: true},
		{name: "exact stock gate is explicit", pattern: "^TestOpenCodeMessagesCapGateStock$", test: "TestOpenCodeMessagesCapGateStock", want: true},
		{name: "anchored positive gate does not select the stock gate", pattern: "^TestOpenCodeMessagesCapGate$", test: "TestOpenCodeMessagesCapGateStock", want: false},
		{name: "exact wire gate is explicit", pattern: "^TestRealAgentWires$", test: "TestRealAgentWires", want: true},
		{name: "the wire gate is not swept by the OpenCode prefix", pattern: "^TestOpenCode", test: "TestRealAgentWires", want: false},
		{name: "two named tests stay explicit", pattern: "^TestOpenCodeProfile$|^TestOpenCodeBudget$", test: "TestOpenCodeProfile", want: true},
		{name: "unrelated selector does not select this test", pattern: "^TestSomethingElse$", test: "TestOpenCodeProfile", want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := qualificationSelection(tc.pattern, tc.test, qualificationFamily(tc.test)); got != tc.want {
				t.Fatalf("qualificationSelection(%q, %q) = %v, want %v", tc.pattern, tc.test, got, tc.want)
			}
		})
	}
}

// TestQualificationTestList keeps qualificationTests in sync with the package
// source. A new agent-launching test that is missing from the list would make
// explicit selection of it skip instead of fail, which is exactly the bug the
// list exists to prevent.
func TestQualificationTestList(t *testing.T) {
	source, err := packageTestFunctions("TestOpenCode")
	if err != nil {
		t.Fatalf("scan package source: %v", err)
	}
	wires, err := packageTestFunctions("TestRealAgentWires")
	if err != nil {
		t.Fatalf("scan package source: %v", err)
	}
	source = append(source, wires...)
	sort.Strings(source)
	listed := append(append([]string(nil), qualificationTests...), wireQualificationTests...)
	sort.Strings(listed)

	if strings.Join(source, ",") != strings.Join(listed, ",") {
		t.Fatalf("qualificationTests is out of sync with the package source:\n defined: %v\n listed:  %v", source, listed)
	}
	for _, name := range qualificationTests {
		if !strings.HasPrefix(name, "Test") {
			t.Fatalf("qualificationTests entry %q is not a test name", name)
		}
	}
}

// packageTestFunctions returns the top-level test functions in this package
// whose names carry the given prefix.
func packageTestFunctions(prefix string) ([]string, error) {
	entries, err := os.ReadDir(".")
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	var names []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(".", name), nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || fn.Name == nil {
				continue
			}
			if strings.HasPrefix(fn.Name.Name, prefix) {
				names = append(names, fn.Name.Name)
			}
		}
	}
	return names, nil
}

// TestEvidenceRedaction proves captures cannot carry private paths or the
// recording credential: every evidence line goes through the attempt redactor.
func TestEvidenceRedaction(t *testing.T) {
	env := &envDir{
		Root:      "/tmp/acpqual-env-1234",
		Home:      "/tmp/acpqual-env-1234/home",
		Workspace: "/tmp/acpqual-env-1234/workspace",
	}
	red := newRedactor(qualificationKey, "http://127.0.0.1:43210/v1", env)

	raw := strings.Join([]string{
		"agent stderr: open /tmp/acpqual-env-1234/workspace/note.txt",
		"config apiKey=" + qualificationKey,
		"recorder http://127.0.0.1:43210/v1/chat/completions",
		"home /tmp/acpqual-env-1234/home",
	}, "\n")
	got := red(raw)

	for _, leak := range []string{env.Root, env.Workspace, env.Home, qualificationKey, "http://127.0.0.1:43210"} {
		if strings.Contains(got, leak) {
			t.Fatalf("redaction leaked %q:\n%s", leak, got)
		}
	}
	for _, want := range []string{"$WORKSPACE/note.txt", "******", "$RECORDER/chat/completions", "$HOME"} {
		if !strings.Contains(got, want) {
			t.Fatalf("redaction lost %q:\n%s", want, got)
		}
	}
}

// TestProfileDescriptor pins the profile file itself: both shipping
// architectures the deployment needs (linux/amd64 reference host and
// linux/arm64) must be present, every artifact must be digest-pinned by both
// archive and binary, and the policy fields must stay meaningful. It needs no
// agent artifact, so it runs in every tagged sweep. Agent-launching tests keep
// the TestOpenCode prefix, which is what TestQualificationTestList scans for.
func TestProfileDescriptor(t *testing.T) {
	raw, err := os.ReadFile(profilePath)
	if err != nil {
		t.Fatalf("read pinned profile: %v", err)
	}
	var p profile
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("decode pinned profile: %v", err)
	}
	sha256Hex := regexp.MustCompile(`^[0-9a-f]{64}$`)

	if p.ID == "" || p.Version == "" {
		t.Fatalf("profile must pin an id and a version: %+v", p)
	}
	if p.ACPProtocolVersion != 1 {
		t.Fatalf("profile ACP protocol version = %d, want 1", p.ACPProtocolVersion)
	}
	if p.ACPClient.Module == "" || p.ACPClient.Version == "" {
		t.Fatalf("profile must pin the ACP client SDK: %+v", p.ACPClient)
	}
	if len(p.Launch.Args) == 0 {
		t.Fatalf("profile must pin the launch argv")
	}
	if !regexp.MustCompile(`^v\d+\.\d+\.\d+$`).MatchString(p.ACPClient.Version) {
		t.Fatalf("ACP client SDK version %q is not a v-pinned release", p.ACPClient.Version)
	}

	for _, required := range []string{"linux/amd64", "linux/arm64"} {
		if _, ok := p.Artifacts[required]; !ok {
			t.Fatalf("profile must pin the %s shipping artifact; pinned: %v", required, artifactKeys(p))
		}
	}
	for key, a := range p.Artifacts {
		if a.Platform != key {
			t.Fatalf("artifact %q declares platform %q", key, a.Platform)
		}
		if !strings.Contains(a.URL, "/v"+p.Version+"/"+a.Archive) {
			t.Fatalf("artifact %q URL %q does not address the release tag v%s and archive %s", key, a.URL, p.Version, a.Archive)
		}
		if !sha256Hex.MatchString(a.ArchiveSHA256) {
			t.Fatalf("artifact %q archive digest %q is not a pinned SHA-256", key, a.ArchiveSHA256)
		}
		if !sha256Hex.MatchString(a.BinarySHA256) {
			t.Fatalf("artifact %q binary digest %q is not a pinned SHA-256", key, a.BinarySHA256)
		}
		switch a.Role {
		case "shipping", "qualification-host":
		default:
			t.Fatalf("artifact %q has unknown role %q", key, a.Role)
		}
		if strings.HasPrefix(key, "linux/") && a.Libc != "glibc" {
			t.Fatalf("artifact %q must pin the glibc build, got libc %q", key, a.Libc)
		}
		if strings.HasPrefix(key, "linux/") && !strings.Contains(a.Interpreter, "ld-linux") {
			t.Fatalf("artifact %q must pin its ELF interpreter, got %q", key, a.Interpreter)
		}
	}

	if len(p.Offers) < 2 {
		t.Fatalf("profile must pin at least two offers, got %d", len(p.Offers))
	}
	defaults := 0
	for _, offer := range p.Offers {
		if offer.Provider == "" || offer.Model == "" {
			t.Fatalf("offer with empty provider or model: %+v", offer)
		}
		if offer.OutputLimit <= 0 {
			t.Fatalf("offer %s/%s must pin a positive output limit, got %d", offer.Provider, offer.Model, offer.OutputLimit)
		}
		if offer.Default {
			defaults++
		}
	}
	if defaults != 1 {
		t.Fatalf("profile must pin exactly one default offer, got %d", defaults)
	}
	if len(p.MCP.Transports) != 1 || p.MCP.Transports[0] != "http" {
		t.Fatalf("profile MCP policy must be exactly [http] (SSE excluded), got %v", p.MCP.Transports)
	}
}

func artifactKeys(p profile) []string {
	keys := make([]string, 0, len(p.Artifacts))
	for k := range p.Artifacts {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
