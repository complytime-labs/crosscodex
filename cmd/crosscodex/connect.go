package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	connectrpc "connectrpc.com/connect"
	pb "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	"github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1/crosscodexv1connect"
	"github.com/complytime-labs/crosscodex/internal/gateway"
	"github.com/complytime-labs/crosscodex/internal/version"
	"github.com/complytime-labs/crosscodex/pkg/config"
	"github.com/complytime-labs/crosscodex/pkg/telemetry"
)

const (
	defaultEndpoint   = "localhost:50051"
	healthRetries     = 5
	healthBaseBackoff = 100 * time.Millisecond
)

type embeddedDaemon struct {
	server            *gateway.Server
	port              int
	pidFile           string
	resources         *embeddedResources
	shutdownTelemetry func(context.Context) error
}

func (d *embeddedDaemon) stop() {
	if d == nil {
		return
	}
	if d.server != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := d.server.Shutdown(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "daemon shutdown error: %v\n", err)
		}
	}
	if d.resources != nil {
		d.resources.close()
	}
	if d.pidFile != "" {
		os.Remove(d.pidFile)
	}
	// Last, so spans emitted while shutting down the server are flushed.
	if d.shutdownTelemetry != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := d.shutdownTelemetry(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "telemetry shutdown error: %v\n", err)
		}
	}
}

func connect(ctx context.Context, state *cliState, flagEndpoint string) error {
	envEndpoint := os.Getenv("CROSSCODEX_ENDPOINT")
	cfgEndpoint := ""
	if state.cfg != nil {
		cfgEndpoint = state.cfg.Endpoint
	}

	endpoint := resolveEndpoint(flagEndpoint, envEndpoint, cfgEndpoint)
	explicitEndpoint := flagEndpoint != "" || envEndpoint != "" || cfgEndpoint != ""

	hostPort, schemeTLS := parseEndpoint(endpoint)
	var clientCfg config.ClientConfig
	if state.cfg != nil {
		clientCfg = *state.cfg
	}
	if clientUsesTLS(schemeTLS, clientCfg) {
		httpClient, err := tlsHTTPClient(ctx, clientCfg.TLS)
		if err != nil {
			return fmt.Errorf("configure client TLS: %w", err)
		}
		state.client, state.adminClient, state.cleaningClient = newTLSGatewayClient(hostPort, httpClient)
	} else {
		state.client, state.adminClient, state.cleaningClient = connectClient(hostPort)
	}
	timeout := healthTimeout(state.cfg)
	healthErr := healthCheck(ctx, state.client, timeout)
	if healthErr == nil {
		return nil
	}

	if explicitEndpoint {
		return healthFailure(endpoint, timeout, healthErr)
	}

	stateDir := xdgStateDir()
	pidPath := filepath.Join(stateDir, "daemon.pid")
	if port, alive := readPIDFile(pidPath); alive && port > 0 {
		ep := fmt.Sprintf("localhost:%d", port)
		state.client, state.adminClient, state.cleaningClient = connectClient(ep)
		if healthCheck(ctx, state.client, timeout) == nil {
			return nil
		}
	}

	return startEmbeddedDaemon(ctx, state, stateDir, pidPath)
}

func startEmbeddedDaemon(ctx context.Context, state *cliState, stateDir, pidPath string) error {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}

	if state.fullCfg == nil {
		return fmt.Errorf("configuration not loaded")
	}

	// Init must precede building the embedded gateway, whose otelconnect
	// interceptor captures the otel globals at construction time.
	shutdownTelemetry, err := telemetry.Init(ctx, state.fullCfg.Observability,
		telemetry.WithServiceName("crosscodex"),
		telemetry.WithServiceVersion(version.GetInfo().Version),
	)
	if err != nil {
		return fmt.Errorf("initialize telemetry: %w", err)
	}
	started := false
	defer func() {
		if !started {
			(&embeddedDaemon{shutdownTelemetry: shutdownTelemetry}).stop()
		}
	}()

	// Bootstrap PKI
	pkiDir := filepath.Join(stateDir, "pki")
	if err := ensurePKI(pkiDir); err != nil {
		return fmt.Errorf("bootstrap PKI: %w", err)
	}
	paths := pkiPaths(pkiDir)
	defaultAttestationKeyPaths(state.fullCfg, pkiDir)

	// Logger level derives from the CLI verbosity flags / config baseline
	// (see resolveLogLevel); defaults to WARN when no flags or config apply.
	embeddedLogger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: state.logLevel,
	}))

	// Build service with real backends
	svc, adminSvc, resources, err := buildEmbeddedService(ctx, state.fullCfg, paths.ClientCert, embeddedLogger)
	if err != nil {
		return err
	}

	// Configure TLS for the server
	tlsCfg := config.TLSConfig{
		Mode: "mutual",
		CA:   paths.CACert,
		Cert: paths.ServerCert,
		Key:  paths.ServerKey,
	}

	srv, err := gateway.NewServer(ctx, gateway.ServerConfig{
		TenantStatus: gateway.NewPoolTenantStatus(resources.dbPool),
		Addr:         "localhost:0",
		TLS:          tlsCfg,
		Service:      svc,
		Admin:        adminSvc,
		Logger:       embeddedLogger,
	})
	if err != nil {
		resources.close()
		return fmt.Errorf("create embedded daemon: %w", err)
	}

	if err := srv.Start(); err != nil {
		resources.close()
		return fmt.Errorf("start embedded daemon: %w", err)
	}

	srvAddr := srv.Addr()
	_, portStr, err := splitHostPort(srvAddr)
	if err != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		resources.close()
		return fmt.Errorf("parse gRPC address: %w", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		resources.close()
		return fmt.Errorf("parse port: %w", err)
	}

	if err := writePIDFile(pidPath, port); err != nil {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		resources.close()
		return fmt.Errorf("write PID file: %w", err)
	}

	// Connect with mTLS
	var lastErr error
	for i := range healthRetries {
		time.Sleep(healthBaseBackoff * time.Duration(1<<i))
		client, adminClient, cleaningClient, err := connectClientWithTLS(srvAddr, paths)
		if err != nil {
			lastErr = err
			continue
		}
		state.client = client
		state.adminClient = adminClient
		state.cleaningClient = cleaningClient
		if lastErr = healthCheck(ctx, state.client, healthTimeout(state.cfg)); lastErr == nil {
			state.daemon = &embeddedDaemon{
				server:            srv,
				port:              port,
				pidFile:           pidPath,
				resources:         resources,
				shutdownTelemetry: shutdownTelemetry,
			}
			started = true
			return nil
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	resources.close()
	os.Remove(pidPath)
	return fmt.Errorf("embedded daemon started but failed health check after %d retries: %w", healthRetries, lastErr)
}

func connectClient(endpoint string) (crosscodexv1connect.GatewayServiceClient, crosscodexv1connect.AdminServiceClient, crosscodexv1connect.EdgeCleaningServiceClient) {
	baseURL := "http://" + endpoint
	return crosscodexv1connect.NewGatewayServiceClient(http.DefaultClient, baseURL),
		crosscodexv1connect.NewAdminServiceClient(http.DefaultClient, baseURL),
		crosscodexv1connect.NewEdgeCleaningServiceClient(http.DefaultClient, baseURL)
}

// healthTimeout is how long the CLI waits for a health check answer:
// cli.health_timeout, or its default when no configuration is loaded.
func healthTimeout(cfg *config.ClientConfig) time.Duration {
	if cfg == nil || cfg.HealthTimeout <= 0 {
		return config.DefaultCLIHealthTimeout
	}
	return cfg.HealthTimeout
}

// healthFailure explains a failed health check of the daemon at endpoint,
// told apart by the RPC's error code: no answer within timeout (the daemon
// may only be busy) versus no connection (daemon down or wrong endpoint).
// Any other failure, such as a daemon reporting itself unhealthy, keeps the
// generic advice.
func healthFailure(endpoint string, timeout time.Duration, err error) error {
	switch connectrpc.CodeOf(err) {
	case connectrpc.CodeDeadlineExceeded:
		return fmt.Errorf("crosscodexd at %s did not answer its health check within %s: %w\n\n"+
			"  The daemon may be busy (for example just after a job started) or the endpoint may be unreachable.\n"+
			"  Retry the command. To wait longer, raise cli.health_timeout in your config file (now %s)",
			endpoint, timeout, err, timeout)
	case connectrpc.CodeUnavailable:
		return fmt.Errorf("cannot connect to crosscodexd at %s: %w\n\n"+
			"  Is the daemon running? Check with:\n    crosscodex version\n\n"+
			"  Or start it manually:\n    crosscodexd\n\n"+
			"  Is the endpoint right? Check --endpoint, CROSSCODEX_ENDPOINT and cli.endpoint", endpoint, err)
	}
	return fmt.Errorf("crosscodexd at %s failed its health check: %w\n\n  Is the daemon running? Check with:\n    crosscodex version\n\n  Or start it manually:\n    crosscodexd", endpoint, err)
}

// healthCheck fails closed: any status other than HEALTHY is an error that
// names each dependency the daemon reports as not healthy. It waits at most
// timeout for the daemon's answer.
func healthCheck(ctx context.Context, client crosscodexv1connect.GatewayServiceClient, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	resp, err := client.Health(ctx, connectrpc.NewRequest(&pb.HealthRequest{}))
	if err != nil {
		return fmt.Errorf("health check: %w", err)
	}
	status := resp.Msg.GetStatus()
	if status == pb.HealthStatus_HEALTH_STATUS_HEALTHY {
		return nil
	}
	var failing []string
	for name, dep := range resp.Msg.GetServices() {
		if dep.GetStatus() != pb.HealthStatus_HEALTH_STATUS_HEALTHY {
			failing = append(failing, name+": "+dep.GetMessage())
		}
	}
	if len(failing) == 0 {
		return fmt.Errorf("daemon reports %s", status)
	}
	slices.Sort(failing)
	return fmt.Errorf("daemon reports %s (%s)", status, strings.Join(failing, "; "))
}

func disconnect(state *cliState) {
	state.client = nil
	state.adminClient = nil
	state.cleaningClient = nil
	if state.daemon != nil {
		state.daemon.stop()
		state.daemon = nil
	}
}

func resolveEndpoint(flag, env, cfg string) string {
	if flag != "" {
		return flag
	}
	if env != "" {
		return env
	}
	if cfg != "" {
		return cfg
	}
	return defaultEndpoint
}

func xdgStateDir() string {
	if dir := os.Getenv("XDG_STATE_HOME"); dir != "" {
		return filepath.Join(dir, "crosscodex")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "crosscodex")
}

func readPIDFile(path string) (port int, alive bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	lines := strings.SplitN(strings.TrimSpace(string(data)), "\n", 2)
	if len(lines) < 2 {
		return 0, false
	}
	pid, err := strconv.Atoi(lines[0])
	if err != nil {
		return 0, false
	}
	port, err = strconv.Atoi(lines[1])
	if err != nil {
		return 0, false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return port, false
	}
	// On Unix, FindProcess always succeeds. Signal 0 tests existence.
	err = proc.Signal(syscall.Signal(0))
	return port, err == nil
}

func writePIDFile(path string, port int) error {
	content := fmt.Sprintf("%d\n%d\n", os.Getpid(), port)
	return os.WriteFile(path, []byte(content), 0o600)
}

// cliLoadOptions returns the loader options every CLI load uses, for the
// --profile value profile, followed by extra. The commands that check a
// config edit load through it too, so they check what the CLI will load.
func cliLoadOptions(profile string, extra ...config.Option) []config.Option {
	var opts []config.Option
	if profile != "" {
		opts = append(opts, config.WithProfile(profile))
	}
	return append(opts, extra...)
}

func loadConfig(state *cliState, profile string) error {
	cfg, err := config.NewLoader().Load(context.Background(), cliLoadOptions(profile)...)
	if err != nil {
		return fmt.Errorf("load configuration: %w", err)
	}
	state.fullCfg = cfg
	clientCfg := cfg.CLIConfig()
	state.cfg = &clientCfg
	return nil
}

var localCommands = map[string]bool{
	"project init":          true,
	"project list":          true,
	"project config":        true,
	"project status":        true,
	"config show":           true,
	"config get":            true,
	"config set":            true,
	"config unset":          true,
	"config profiles":       true,
	"catalog validate":      true,
	"catalog content-hash":  true,
	"results verify":        true,
	"version":               true,
	"completion":            true,
	"completion bash":       true,
	"completion zsh":        true,
	"completion fish":       true,
	"completion powershell": true,
	"help":                  true,
	"prompt list":           true,
	"prompt show":           true,
	"prompt layer":          true,
}

func needsConnection(cmdPath string) bool {
	// Strip root command name prefix (e.g., "crosscodex " from "crosscodex project init")
	if i := strings.Index(cmdPath, " "); i >= 0 {
		cmdPath = cmdPath[i+1:]
	}
	return !localCommands[cmdPath]
}

func splitHostPort(addr string) (host, port string, err error) {
	idx := strings.LastIndex(addr, ":")
	if idx == -1 {
		return "", "", fmt.Errorf("invalid address: %s", addr)
	}
	return addr[:idx], addr[idx+1:], nil
}
