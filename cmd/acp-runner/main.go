// Command acp-runner is the private ACP runner process.
//
// It binds one mutually authenticated RPC endpoint on a private network, owns
// one credential volume and one workspace root, and launches administrator-
// installed agent profiles on demand. It never serves consumers directly and
// never reads gateway configuration: the gateway reaches it only through the
// versioned RPC in internal/acprunner.
//
// Deployment (story 3B) starts it with one YAML file, a private network, a
// write-only credential volume and an ephemeral workspace mount. The container
// readiness probe is `acp-runner -config <file> -check`.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"log/slog"

	"providerbridge/internal/acprunner"
)

const (
	exitOK         = 0
	exitRuntimeErr = 1
	exitStartupErr = 2
	progName       = "acp-runner"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet(progName, flag.ContinueOnError)
	flags.SetOutput(stderr)
	configPath := flags.String("config", "", "Path to the runner YAML configuration")
	listen := flags.String("listen", "", "Override runner.listen")
	check := flags.Bool("check", false, "Dial the runner RPC endpoint with the runner identity and exit 0 when healthy")
	checkAddr := flags.String("check-addr", "", "Address used by -check (defaults to runner.listen)")
	printIdentity := flags.Bool("print-identity", false, "Print the runner identity and generation as JSON and exit")
	logLevel := flags.String("log-level", "info", "Log level: debug, info, warn, error")
	if err := flags.Parse(args); err != nil {
		return exitStartupErr
	}
	if *configPath == "" {
		fmt.Fprintln(stderr, "acp-runner: -config is required")
		return exitStartupErr
	}
	level, err := parseLevel(*logLevel)
	if err != nil {
		fmt.Fprintf(stderr, "acp-runner: %v\n", err)
		return exitStartupErr
	}
	log := slog.New(slog.NewJSONHandler(stderr, &slog.HandlerOptions{Level: level}))
	slog.SetDefault(log)

	cfg, err := acprunner.LoadConfig(*configPath)
	if err != nil {
		fmt.Fprintf(stderr, "acp-runner: %v\n", err)
		return exitStartupErr
	}
	if *listen != "" {
		cfg.Runner.Listen = *listen
	}
	generation := cfg.Runner.Generation
	if generation == 0 {
		generation = uint64(time.Now().UTC().UnixNano())
	}
	if generation == 0 {
		generation = 1
	}
	identity := acprunner.Identity{RunnerID: cfg.Runner.ID, Generation: generation}

	if *printIdentity {
		fmt.Fprintf(stdout, "runner=%s generation=%d listen=%s profiles=%d bridge=%s\n",
			identity.RunnerID, identity.Generation, cfg.Runner.Listen, len(cfg.Profile), cfg.Runner.BridgeIdentity)
		return exitOK
	}
	if *check {
		addr := *checkAddr
		if addr == "" {
			addr = checkAddress(cfg.Runner.Listen)
		}
		if err := checkRunner(context.Background(), cfg, identity, addr); err != nil {
			fmt.Fprintf(stderr, "acp-runner: readiness check failed: %v\n", err)
			return exitRuntimeErr
		}
		fmt.Fprintf(stdout, "ready generation=%d\n", identity.Generation)
		return exitOK
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	tlsCfg, err := acprunner.ServerTLSConfig(cfg.Runner.TLS.CertFile, cfg.Runner.TLS.KeyFile, cfg.Runner.TLS.ClientCAFile)
	if err != nil {
		fmt.Fprintf(stderr, "acp-runner: %v\n", err)
		return exitStartupErr
	}
	server, err := acprunner.NewServer(acprunner.ServerConfig{
		Identity:       identity,
		BridgeIdentity: cfg.Runner.BridgeIdentity,
		SelfHealth:     cfg.SelfHealthAllowed(),
		Profiles:       cfg.Profiles(),
		Limits:         cfg.EffectiveLimits(),
		CredentialDir:  cfg.Runner.CredentialDir,
		WorkspaceDir:   cfg.Runner.WorkspaceDir,
		TLS:            tlsCfg,
		Logger:         log,
	})
	if err != nil {
		fmt.Fprintf(stderr, "acp-runner: %v\n", err)
		return exitStartupErr
	}

	rawListener, err := net.Listen("tcp", cfg.Runner.Listen)
	if err != nil {
		fmt.Fprintf(stderr, "acp-runner: listen %s: %v\n", cfg.Runner.Listen, err)
		_ = server.Shutdown(context.Background())
		return exitStartupErr
	}
	log.Info("acp-runner ready",
		"runner", identity.RunnerID,
		"generation", identity.Generation,
		"listen", cfg.Runner.Listen,
		"profiles", len(cfg.Profile),
		"bridge", cfg.Runner.BridgeIdentity)

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- server.Serve(ctx, tls.NewListener(rawListener, tlsCfg))
	}()

	exit := exitOK
	select {
	case <-ctx.Done():
		log.Info("acp-runner shutting down")
	case err := <-serveErr:
		if err != nil {
			log.Error("acp-runner serve failed", "error", err)
			exit = exitRuntimeErr
		}
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.EffectiveLimits().ShutdownGrace+cfg.EffectiveLimits().KillTimeout)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil && !errors.Is(err, context.Canceled) {
		log.Error("acp-runner shutdown incomplete", "error", err)
		exit = exitRuntimeErr
	}
	_ = rawListener.Close()
	return exit
}

func checkRunner(ctx context.Context, cfg acprunner.Config, identity acprunner.Identity, addr string) error {
	tlsCfg, err := acprunner.ClientTLSConfig(
		cfg.Runner.TLS.CertFile,
		cfg.Runner.TLS.KeyFile,
		cfg.Runner.TLS.ClientCAFile,
		cfg.ProbeServerName(),
	)
	if err != nil {
		return err
	}
	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	client, err := acprunner.Dial(dialCtx, acprunner.DialConfig{
		Address:  addr,
		TLS:      tlsCfg,
		BridgeID: cfg.Runner.BridgeIdentity,
		RunnerID: cfg.Runner.ID,
	})
	if err != nil {
		return err
	}
	defer client.Close()
	health, err := client.Health(dialCtx)
	if err != nil {
		return err
	}
	if !health.OK || health.RunnerID != identity.RunnerID {
		return fmt.Errorf("unexpected health response: %+v", health)
	}
	return nil
}

// checkAddress turns an unspecified listen address into a loopback address so
// -check works inside a container.
func checkAddress(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return listen
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		return net.JoinHostPort("127.0.0.1", port)
	}
	return listen
}

func parseLevel(name string) (slog.Level, error) {
	switch name {
	case "debug":
		return slog.LevelDebug, nil
	case "info", "":
		return slog.LevelInfo, nil
	case "warn":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("unknown log level %q", name)
	}
}
