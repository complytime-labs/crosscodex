package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/complytime-labs/crosscodex/internal/version"
	"github.com/complytime-labs/crosscodex/pkg/config"
	"github.com/complytime-labs/crosscodex/pkg/telemetry"
)

func printUsage() {
	fmt.Print(`CrossCodex Daemon

Usage:
  crosscodexd [--role ROLE] [command]

Flags:
  --version     Print version information and exit (same as the version command)
  --role ROLE   Service role to run: all, gateway, pipeline, worker, graph
                (also: analysis, synthesis -- aliases for pipeline)
                Overrides the "role" config value / CROSSCODEX_ROLE env var.
                Defaults to "all".

Available Commands:
  healthcheck Probe this role's /healthz (exit 0 = healthy): HTTP on health.addr for graph,
              pipeline and worker; HTTPS on server.addr for gateway and all
  admin       On-host admin operations (retention scan, reconcile artifacts, adjudicate artifacts, backup run|list|verify|restore; see 'crosscodexd admin')
  migrate     Apply schema migrations, set restricted role passwords and provision the default tenant, as database.migration_dsn (run before starting the daemon)
  version     Print version information

Running crosscodexd with no arguments starts the daemon with role "all".
Use Ctrl+C or SIGTERM to stop.
`)
}

func printVersion() {
	info := version.GetInfo()
	fmt.Printf("crosscodexd %s (commit: %s, built: %s, go: %s, %s/%s)\n",
		info.Version, info.GitCommit, info.BuildDate,
		info.GoVersion, info.OS, info.Arch)
}

// effectiveRole returns the role to run: the CLI flag if set, otherwise the
// config-loaded value.
func effectiveRole(flagRole, cfgRole string) string {
	if flagRole != "" {
		return flagRole
	}
	return cfgRole
}

func main() {
	os.Exit(runMain(os.Args[1:]))
}

// runMain parses args, dispatches a subcommand or starts the daemon, and
// returns the process exit code.
func runMain(args []string) int {
	flags := flag.NewFlagSet("crosscodexd", flag.ContinueOnError)
	flags.Usage = printUsage
	role := flags.String("role", "", "service role to run (all, gateway, worker, graph)")
	showVersion := flags.Bool("version", false, "print version information and exit")

	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}

	if *showVersion {
		printVersion()
		return 0
	}

	if flags.NArg() > 0 {
		switch flags.Arg(0) {
		case "healthcheck":
			return runHealthcheck(*role)
		case "admin":
			return runAdmin(flags.Args()[1:])
		case "migrate":
			return runMigrate(flags.Args()[1:])
		case "version":
			printVersion()
			return 0
		case "help", "--help", "-h":
			printUsage()
			return 0
		default:
			fmt.Fprintf(os.Stderr, "unknown command: %s\n", flags.Arg(0))
			fmt.Fprintln(os.Stderr, `Run "crosscodexd help" for usage.`)
			return 1
		}
	}

	return run(*role)
}

// run executes the daemon and returns the process exit code. Deferred
// cleanup runs before returning, so main can safely call os.Exit on the
// result without skipping it.
func run(roleFlag string) int {
	info := version.GetInfo()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	fmt.Printf("crosscodexd %s starting\n", info.Version)

	loader := config.NewLoader()
	cfg, err := loader.Load(ctx)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load configuration: %v\n", err)
		return 1
	}

	role := effectiveRole(roleFlag, cfg.Role)
	if role != cfg.Role {
		canonical, err := config.ResolveRole(role)
		if err != nil {
			fmt.Fprintf(os.Stderr, "--role: %v\n", err)
			return 1
		}
		cfg.Role = canonical
	}
	if err := config.RequireSharedNATS(cfg.Role, cfg.NATS.URL); err != nil {
		fmt.Fprintf(os.Stderr, "role: %v\n", err)
		return 1
	}
	if err := config.RequireHealthAddr(cfg.Role, cfg.Health.Addr); err != nil {
		fmt.Fprintf(os.Stderr, "role: %v\n", err)
		return 1
	}

	// Install a stderr handler before telemetry.Init wraps the default.
	// Wrapping slog's built-in handler instead would deadlock on the first
	// log call: that handler writes through the log package, which
	// slog.SetDefault redirects back into the wrapper.
	slog.SetDefault(newLogger(os.Stderr, cfg.Logging))

	// Init must precede bootstrap: resources capture tracers, meters, and the
	// propagator from the otel globals at construction time. Its shutdown is
	// deferred first so it runs last, flushing spans emitted by rt.stop.
	shutdownTelemetry, err := telemetry.Init(ctx, cfg.Observability,
		telemetry.WithServiceName("crosscodexd"),
		telemetry.WithServiceVersion(info.Version),
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "initialize telemetry: %v\n", err)
		return 1
	}
	defer func() {
		flushCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := shutdownTelemetry(flushCtx); err != nil {
			fmt.Fprintf(os.Stderr, "shutdown telemetry: %v\n", err)
		}
	}()

	rt, err := bootstrap(ctx, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "bootstrap: %v\n", err)
		return 1
	}
	defer rt.close()

	if err := rt.start(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "start %s role: %v\n", cfg.Role, err)
		return 1
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := rt.stop(stopCtx); err != nil {
			fmt.Fprintf(os.Stderr, "stop %s role: %v\n", cfg.Role, err)
		}
	}()

	fmt.Printf("crosscodexd %s role started\n", cfg.Role)

	<-ctx.Done()
	stop()
	fmt.Println("crosscodexd shutting down")
	return 0
}

// newLogger returns a logger that writes to w in the configured format
// (json, or text otherwise) at the configured level (warn when empty, the
// config default). The config loader has already rejected any other value.
func newLogger(w io.Writer, cfg config.LoggingConfig) *slog.Logger {
	level := slog.LevelWarn
	switch cfg.Level {
	case "debug":
		level = slog.LevelDebug
	case "info":
		level = slog.LevelInfo
	case "error":
		level = slog.LevelError
	}
	opts := &slog.HandlerOptions{Level: level}
	if cfg.Format == "json" {
		return slog.New(slog.NewJSONHandler(w, opts))
	}
	return slog.New(slog.NewTextHandler(w, opts))
}
