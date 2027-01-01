package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"connectrpc.com/connect"
	pb "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	crosscodexv1connect "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1/crosscodexv1connect"
	"github.com/complytime-labs/crosscodex/pkg/authn"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

type ctxKey int

const ctxKeyClientIP ctxKey = iota

func clientIPFromContext(ctx context.Context) string {
	ip, _ := ctx.Value(ctxKeyClientIP).(string)
	return ip
}

// clientIPMiddleware stores the peer address; TLS state is stored by
// authn.TLSStateMiddleware.
func clientIPMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := context.WithValue(r.Context(), ctxKeyClientIP, r.RemoteAddr)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func isHealthProc(procedure string) bool {
	return procedure == crosscodexv1connect.GatewayServiceHealthProcedure
}

func identityFromContext(ctx context.Context) *authn.Identity {
	return authn.IdentityFromContext(ctx)
}

type connectAuthInterceptor struct {
	service      *Service
	tenantStatus TenantStatusChecker
}

func (s *Service) connectAuthInterceptor(tenantStatus TenantStatusChecker) connect.Interceptor {
	return &connectAuthInterceptor{service: s, tenantStatus: tenantStatus}
}

func (i *connectAuthInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		if !req.Spec().IsClient && isHealthProc(req.Spec().Procedure) {
			return next(ctx, req)
		}

		tlsState := authn.TLSStateFromContext(ctx)
		if tlsState == nil {
			i.service.recordAuthFailure(ctx, "no_tls")
			return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("TLS required"))
		}

		authReq := &authn.Request{
			Method:   authn.AuthMethodMTLS,
			TLSState: tlsState,
			ClientIP: clientIPFromContext(ctx),
		}

		identity, err := i.service.authn.Authenticate(ctx, authReq)
		if err != nil {
			i.service.recordAuthFailure(ctx, "auth_failed")
			i.service.logger.WarnContext(ctx, "client certificate refused", "client_ip", authReq.ClientIP, "error", err)
			return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authentication failed"))
		}

		ctx = authn.WithIdentity(ctx, identity)

		ctx, err = tenant.WithTenant(ctx, identity.TenantID)
		if err != nil {
			// The tenant ID comes from the client's own certificate, and the
			// validation error holds only that ID and the format rule, so the
			// holder gets the actionable text.
			i.service.recordAuthFailure(ctx, "invalid_tenant")
			i.service.logger.WarnContext(ctx, "client certificate names an invalid tenant ID", "subject", identity.Subject, "error", err)
			return nil, connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("%w. Ask an operator to issue a client certificate for a valid tenant ID", err))
		}
		ctx = tenant.WithUser(ctx, identity.Subject)
		if err := i.checkTenantActive(ctx, identity.TenantID); err != nil {
			return nil, err
		}
		if err := checkRequestedTenant(req.Any(), identity.TenantID); err != nil {
			i.service.recordAuthFailure(ctx, "tenant_mismatch")
			return nil, err
		}

		return next(ctx, req)
	}
}

// tenantScopedRequest is a request message that carries a TenantContext.
type tenantScopedRequest interface {
	GetTenantContext() *pb.TenantContext
}

// checkRequestedTenant refuses a request whose tenant_context names a tenant
// other than the one its client certificate authenticates. Handlers replace
// the request's tenant with the caller's, so without this check a request for
// another tenant (a CLI --tenant flag, a script) would silently act on, and
// return, the caller's own tenant's data as if it were the one asked for. An
// empty tenant_context means "my tenant" and passes. The message echoes only
// the requested ID and the caller's own tenant, never another tenant's data.
// The advice fits both kinds of request, because the message cannot tell them
// apart: the --tenant flag is optional on most commands but required on
// "crosscodex admin retention|hold|cleaning".
func checkRequestedTenant(msg any, authenticated string) error {
	scoped, ok := msg.(tenantScopedRequest)
	if !ok {
		return nil
	}
	requested := scoped.GetTenantContext().GetTenantId()
	if requested == "" || requested == authenticated {
		return nil
	}
	return connect.NewError(connect.CodePermissionDenied, fmt.Errorf(
		"request names tenant %q, but your client certificate authenticates tenant %q, and a request acts only on its "+
			"certificate's tenant. Name your certificate's tenant in the request (--tenant %q), or omit the tenant where it "+
			"is optional, or connect with a certificate issued for tenant %q", requested, authenticated, authenticated, requested))
}

func (i *connectAuthInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

func (i *connectAuthInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		if !conn.Spec().IsClient && isHealthProc(conn.Spec().Procedure) {
			return next(ctx, conn)
		}

		tlsState := authn.TLSStateFromContext(ctx)
		if tlsState == nil {
			i.service.recordAuthFailure(ctx, "no_tls")
			return connect.NewError(connect.CodeUnauthenticated, errors.New("TLS required"))
		}

		authReq := &authn.Request{
			Method:   authn.AuthMethodMTLS,
			TLSState: tlsState,
			ClientIP: clientIPFromContext(ctx),
		}

		identity, err := i.service.authn.Authenticate(ctx, authReq)
		if err != nil {
			i.service.recordAuthFailure(ctx, "auth_failed")
			i.service.logger.WarnContext(ctx, "client certificate refused", "client_ip", authReq.ClientIP, "error", err)
			return connect.NewError(connect.CodeUnauthenticated, errors.New("authentication failed"))
		}

		ctx = authn.WithIdentity(ctx, identity)

		ctx, err = tenant.WithTenant(ctx, identity.TenantID)
		if err != nil {
			i.service.recordAuthFailure(ctx, "invalid_tenant")
			i.service.logger.WarnContext(ctx, "client certificate names an invalid tenant ID", "subject", identity.Subject, "error", err)
			return connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("%w. Ask an operator to issue a client certificate for a valid tenant ID", err))
		}
		ctx = tenant.WithUser(ctx, identity.Subject)
		if err := i.checkTenantActive(ctx, identity.TenantID); err != nil {
			return err
		}

		return next(ctx, conn)
	}
}

// checkTenantActive refuses a tenant that is suspended or has no tenants
// row. A failed lookup also refuses (fail closed); its detail is logged here
// and withheld from the caller (CWE-209).
func (i *connectAuthInterceptor) checkTenantActive(ctx context.Context, tenantID string) error {
	active, err := i.tenantStatus.TenantActive(ctx, tenantID)
	if err != nil {
		i.service.logger.ErrorContext(ctx, "tenant status check failed", "tenant", tenantID, "error", err)
		i.service.recordAuthFailure(ctx, "tenant_status_error")
		return connect.NewError(connect.CodeUnavailable, errors.New("tenant status could not be checked; retry later"))
	}
	if !active {
		i.service.recordAuthFailure(ctx, "tenant_inactive")
		return connect.NewError(connect.CodePermissionDenied, fmt.Errorf(
			"tenant %q is suspended or not provisioned; requests are refused until an operator runs 'crosscodexd admin tenant resume --tenant %s' (or 'crosscodexd admin tenant create' if it does not exist)",
			tenantID, tenantID))
	}
	return nil
}

func (s *Service) recordAuthFailure(ctx context.Context, reason string) {
	if s.authFailures != nil {
		s.authFailures.Add(ctx, 1,
			metric.WithAttributes(attribute.String("reason", reason)))
	}
}
