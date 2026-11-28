package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"providerbridge/internal/acprunner"
)

// certBundle is the throwaway mutual-TLS material a runner deployment mounts.
type certBundle struct {
	certFile string
	keyFile  string
	caFile   string
}

func writeTestCerts(t *testing.T, cn string) certBundle {
	t.Helper()
	dir := t.TempDir()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ca key: %v", err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "runner-cli-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("ca cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse ca: %v", err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("leaf key: %v", err)
	}
	leafTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: cn},
		DNSNames:     []string{cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("leaf cert: %v", err)
	}
	leafPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	keyDER, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatalf("leaf key marshal: %v", err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	bundle := certBundle{
		certFile: filepath.Join(dir, "runner.crt"),
		keyFile:  filepath.Join(dir, "runner.key"),
		caFile:   filepath.Join(dir, "ca.crt"),
	}
	for path, body := range map[string][]byte{bundle.certFile: leafPEM, bundle.keyFile: keyPEM, bundle.caFile: caPEM} {
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	return bundle
}

func writeRunnerConfig(t *testing.T, bundle certBundle, runnerID, listen, executable string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "runner.yml")
	body := fmt.Sprintf(`runner:
  id: %s
  listen: %s
  bridgeIdentity: provider-bridge
  tls:
    certFile: %s
    keyFile: %s
    clientCAFile: %s
  credentialDir: %s
  workspaceDir: %s
limits:
  startupTimeout: 30s
  turnTimeout: 30s
  cancelGrace: 3s
  killTimeout: 3s
profiles:
  - id: opencode
    agentVersion: "2.4.2"
    executable: %s
    args: ["acp"]
    credentialEnv: OPENCODE_API_KEY
    authMethods: ["api-key"]
    modelConfigId: model
    permissionModes:
      deny: true
      workspaceRead: true
    promptCaps:
      text: true
      image: false
`, runnerID, listen, bundle.certFile, bundle.keyFile, bundle.caFile,
		filepath.Join(dir, "credentials"), filepath.Join(dir, "workspaces"), executable)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func TestRunRequiresConfig(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run(nil, &out, &errOut); code != exitStartupErr {
		t.Fatalf("exit = %d, want %d", code, exitStartupErr)
	}
	if !strings.Contains(errOut.String(), "-config is required") {
		t.Fatalf("stderr = %q", errOut.String())
	}
}

func TestPrintIdentity(t *testing.T) {
	bundle := writeTestCerts(t, "runner-cli")
	path := writeRunnerConfig(t, bundle, "runner-cli", "127.0.0.1:39999", "/bin/echo")
	var out, errOut bytes.Buffer
	if code := run([]string{"-config", path, "-print-identity"}, &out, &errOut); code != exitOK {
		t.Fatalf("exit = %d, stderr = %s", code, errOut.String())
	}
	for _, want := range []string{"runner=runner-cli", "profiles=1", "bridge=provider-bridge", "generation="} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("stdout = %q, want %q", out.String(), want)
		}
	}
}

func TestInvalidConfigRejected(t *testing.T) {
	bundle := writeTestCerts(t, "runner-cli")
	path := writeRunnerConfig(t, bundle, "runner-cli", "127.0.0.1:39999", "relative-agent")
	var out, errOut bytes.Buffer
	if code := run([]string{"-config", path, "-print-identity"}, &out, &errOut); code != exitStartupErr {
		t.Fatalf("exit = %d, want %d", code, exitStartupErr)
	}
	if !strings.Contains(errOut.String(), "absolute") {
		t.Fatalf("stderr = %q", errOut.String())
	}
	var levelOut, levelErr bytes.Buffer
	if code := run([]string{"-config", path, "-log-level", "loud"}, &levelOut, &levelErr); code != exitStartupErr {
		t.Fatalf("exit for bad log level = %d, want %d", code, exitStartupErr)
	}
}

func TestCheckAgainstLiveRunner(t *testing.T) {
	bundle := writeTestCerts(t, "runner-cli")
	path := writeRunnerConfig(t, bundle, "runner-cli", "127.0.0.1:0", "/bin/echo")

	serverTLS, err := acprunner.ServerTLSConfig(bundle.certFile, bundle.keyFile, bundle.caFile)
	if err != nil {
		t.Fatalf("server TLS: %v", err)
	}
	cfg, err := acprunner.LoadConfig(path)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	server, err := acprunner.NewServer(acprunner.ServerConfig{
		Identity:       acprunner.Identity{RunnerID: "runner-cli", Generation: 123},
		BridgeIdentity: "provider-bridge",
		SelfHealth:     cfg.SelfHealthAllowed(),
		Profiles:       cfg.Profiles(),
		Limits:         cfg.EffectiveLimits(),
		CredentialDir:  cfg.Runner.CredentialDir,
		WorkspaceDir:   cfg.Runner.WorkspaceDir,
		TLS:            serverTLS,
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(ctx, tls.NewListener(raw, serverTLS)) }()
	t.Cleanup(func() {
		cancel()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutdownCancel()
		_ = server.Shutdown(shutdownCtx)
		<-serveDone
	})

	var out, errOut bytes.Buffer
	code := run([]string{"-config", path, "-check", "-check-addr", raw.Addr().String()}, &out, &errOut)
	if code != exitOK {
		t.Fatalf("check exit = %d, stderr = %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), "ready") {
		t.Fatalf("check stdout = %q", out.String())
	}

	// A closed port is a readiness failure, not a pass.
	if code := run([]string{"-config", path, "-check", "-check-addr", "127.0.0.1:1"}, &out, &errOut); code != exitRuntimeErr {
		t.Fatalf("check against a closed port exit = %d, want %d", code, exitRuntimeErr)
	}
}

func TestCheckAddress(t *testing.T) {
	cases := map[string]string{
		"0.0.0.0:38441": "127.0.0.1:38441",
		"[::]:38441":    "127.0.0.1:38441",
		":38441":        "127.0.0.1:38441",
		"10.0.0.5:9000": "10.0.0.5:9000",
	}
	for in, want := range cases {
		if got := checkAddress(in); got != want {
			t.Fatalf("checkAddress(%q) = %q, want %q", in, got, want)
		}
	}
}
