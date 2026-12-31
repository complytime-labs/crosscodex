package gateway

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"connectrpc.com/connect"
	"connectrpc.com/otelconnect"

	pb "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	crosscodexv1connect "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1/crosscodexv1connect"
	"github.com/complytime-labs/crosscodex/internal/rpcserver"
	"github.com/complytime-labs/crosscodex/internal/version"
	"github.com/complytime-labs/crosscodex/pkg/authn"
	"github.com/complytime-labs/crosscodex/pkg/config"
)

type Server struct {
	rpc *rpcserver.Server
}

type ServerConfig struct {
	Addr         string
	TLS          config.TLSConfig
	DrainTimeout time.Duration
	Service      *Service
	// Admin, when non-nil, mounts the AdminService (retention/legal-hold RPCs)
	// on the same mux with the same interceptors as the GatewayService, plus
	// the gateway's error policy (publicError), which Service's handlers
	// apply themselves.
	Admin crosscodexv1connect.AdminServiceHandler
	// Cleaning, when non-nil, mounts the EdgeCleaningService on the same mux
	// with the same interceptors and error policy as Admin: internal/cleaning
	// returns raw store and graph errors. A split gateway passes
	// ConnectGraphBackend.Cleaning. Nil mounts a handler that refuses every
	// RPC with Unavailable, naming the daemon that serves edge cleaning.
	Cleaning crosscodexv1connect.EdgeCleaningServiceHandler
	// TenantStatus is required: the auth interceptor refuses every
	// non-health request from a tenant it reports inactive. Nil fails
	// NewServer (fail closed). The interceptor, and so this check, is
	// installed only when Service has an authn registry (WithAuthn).
	TenantStatus TenantStatusChecker
	Logger       *slog.Logger
}

func NewServer(ctx context.Context, cfg ServerConfig) (*Server, error) {
	if cfg.TenantStatus == nil {
		return nil, errors.New("gateway server: ServerConfig.TenantStatus is required so suspended tenants are refused; pass gateway.NewPoolTenantStatus(appPool)")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.DrainTimeout == 0 {
		cfg.DrainTimeout = 15 * time.Second
	}

	interceptors := []connect.Interceptor{
		rpcserver.NewRecoveryInterceptor(cfg.Logger),
	}
	if cfg.Service.authn != nil {
		interceptors = append(interceptors, cfg.Service.connectAuthInterceptor(cfg.TenantStatus))
	}

	otelInterceptor, err := otelconnect.NewInterceptor()
	if err == nil {
		interceptors = append([]connect.Interceptor{otelInterceptor}, interceptors...)
	}

	// Connect reads and decodes a whole unary request before it runs any
	// interceptor, so its size is limited here and callers with no client
	// certificate are refused by gateRPC, before the body is read.
	readLimits := connect.WithConditionalHandlerOptions(func(spec connect.Spec) []connect.HandlerOption {
		if isHealthProc(spec.Procedure) {
			return []connect.HandlerOption{connect.WithReadMaxBytes(maxHealthRequestBytes)}
		}
		return []connect.HandlerOption{connect.WithReadMaxBytes(cfg.Service.maxMessageBytes())}
	})

	path, handler := crosscodexv1connect.NewGatewayServiceHandler(
		cfg.Service,
		readLimits,
		connect.WithInterceptors(interceptors...),
	)

	mux := http.NewServeMux()
	mux.Handle(path, cfg.Service.gateRPC(healthBodyTimeout, handler))
	if cfg.Admin != nil {
		// internal/admin returns raw store errors, so the mount applies the
		// gateway's error policy; the second option chains it innermost.
		adminPath, adminHandler := crosscodexv1connect.NewAdminServiceHandler(
			cfg.Admin,
			readLimits,
			connect.WithInterceptors(interceptors...),
			connect.WithInterceptors(publicErrorInterceptor{service: cfg.Service}),
		)
		mux.Handle(adminPath, cfg.Service.gateRPC(healthBodyTimeout, adminHandler))
	}
	cleaningOpts := []connect.HandlerOption{readLimits, connect.WithInterceptors(interceptors...)}
	cleaning := cfg.Cleaning
	if cleaning == nil {
		// The refusal is Unavailable, whose message publicError withholds,
		// so this mount skips the error policy: the copy is fixed text.
		cleaning = noGraphRoleCleaning{}
	} else {
		cleaningOpts = append(cleaningOpts, connect.WithInterceptors(publicErrorInterceptor{service: cfg.Service}))
	}
	cleaningPath, cleaningHandler := crosscodexv1connect.NewEdgeCleaningServiceHandler(cleaning, cleaningOpts...)
	mux.Handle(cleaningPath, cfg.Service.gateRPC(healthBodyTimeout, cleaningHandler))
	mux.HandleFunc("GET /api/version", versionHandler)
	mux.HandleFunc("GET /healthz", healthzHandler(cfg.Service))

	var topHandler http.Handler = mux
	topHandler = authn.TLSStateMiddleware(clientIPMiddleware(topHandler))

	// Health probes stay unauthenticated even under mTLS -- the Connect
	// auth interceptor enforces mTLS on every other RPC, so the listener
	// itself only needs to accept (not require) a client cert.
	lis, tlsCfg, err := rpcserver.Listen(ctx, cfg.Addr, cfg.TLS, "gateway-server", tls.VerifyClientCertIfGiven)
	if err != nil {
		return nil, fmt.Errorf("create gateway listener: %w", err)
	}

	return &Server{rpc: rpcserver.New(lis, tlsCfg, topHandler, cfg.Logger)}, nil
}

func (s *Server) Start() error                       { return s.rpc.Start() }
func (s *Server) Addr() string                       { return s.rpc.Addr() }
func (s *Server) Shutdown(ctx context.Context) error { return s.rpc.Shutdown(ctx) }

func versionHandler(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	info := version.GetInfo()
	_ = json.NewEncoder(w).Encode(info)
}

func healthzHandler(svc *Service) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		resp, err := svc.Health(r.Context(), connect.NewRequest(&pb.HealthRequest{}))
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			// /healthz needs no client cert, so the backend error (which can
			// carry hosts, ports and roles) is logged, never returned (CWE-209).
			slog.WarnContext(r.Context(), "healthz: health check failed", "error", err)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"status":"unhealthy"}`)
			return
		}
		// Probes read only the status code, so anything short of HEALTHY
		// (DEGRADED, UNHEALTHY, UNSPECIFIED) is a 503: fail closed.
		if resp.Msg.GetStatus() != pb.HealthStatus_HEALTH_STATUS_HEALTHY {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(resp.Msg)
	}
}
