//go:build !integration

package gateway_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"log/slog"
	"math/big"

	"connectrpc.com/connect"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	pb "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	"github.com/complytime-labs/crosscodex/internal/gateway"
	"github.com/complytime-labs/crosscodex/pkg/authn"
	"github.com/complytime-labs/crosscodex/pkg/db"
	"github.com/complytime-labs/crosscodex/pkg/db/dbtest"
	"github.com/complytime-labs/crosscodex/pkg/telemetry/telemetrytest"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

// fakeTenantStatus is a TenantStatusChecker with a fixed answer.
type fakeTenantStatus struct {
	active bool
	err    error
	calls  int
	got    string
}

func (f *fakeTenantStatus) TenantActive(_ context.Context, tenantID string) (bool, error) {
	f.calls++
	f.got = tenantID
	return f.active, f.err
}

// fixedIdentity authenticates every mTLS request as one identity.
type fixedIdentity struct{ id *authn.Identity }

func (a fixedIdentity) Authenticate(context.Context, *authn.Request) (*authn.Identity, error) {
	return a.id, nil
}
func (fixedIdentity) SupportedMethods() []authn.AuthMethod {
	return []authn.AuthMethod{authn.AuthMethodMTLS}
}

// fakeStreamConn is a non-health streaming handler connection; only Spec is used.
type fakeStreamConn struct{ connect.StreamingHandlerConn }

func (fakeStreamConn) Spec() connect.Spec { return connect.Spec{Procedure: "/test.v1.Test/Stream"} }

var _ = Describe("auth interceptor tenant status check", func() {
	var (
		tp      *telemetrytest.TestProvider
		svc     *gateway.Service
		checker *fakeTenantStatus
		reached bool
	)

	authFailureReasons := func() []string {
		m := telemetrytest.FindMetric(tp.GetMetrics(), "crosscodex.gateway.auth.failures.total")
		if m == nil {
			return nil
		}
		var reasons []string
		for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
			v, _ := dp.Attributes.Value("reason")
			reasons = append(reasons, v.AsString())
		}
		return reasons
	}

	BeforeEach(func() {
		var err error
		tp, err = telemetrytest.NewTestProvider()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = tp.Shutdown(context.Background()) })
		reg, err := authn.NewRegistry(nil, []authn.Authenticator{
			fixedIdentity{id: &authn.Identity{Subject: "alice", TenantID: "acme", Method: authn.AuthMethodMTLS}},
		})
		Expect(err).NotTo(HaveOccurred())
		svc = gateway.NewService(
			gateway.WithAuthn(reg),
			gateway.WithTelemetry(tp.TracerProvider().Tracer("test"), tp.MeterProvider().Meter("test")),
		)
		checker = &fakeTenantStatus{}
		reached = false
	})

	tlsCtx := func() context.Context {
		return gateway.ExportContextWithTLSState(context.Background(), &tls.ConnectionState{})
	}

	// callUnary runs a non-health unary request through the interceptor.
	// connect.NewRequest has an empty Spec, so its procedure is never Health.
	callUnary := func() error {
		next := connect.UnaryFunc(func(context.Context, connect.AnyRequest) (connect.AnyResponse, error) {
			reached = true
			return nil, nil
		})
		_, err := gateway.ExportAuthInterceptor(svc, checker).WrapUnary(next)(tlsCtx(), connect.NewRequest(&pb.HealthRequest{}))
		return err
	}
	callStream := func() error {
		next := connect.StreamingHandlerFunc(func(context.Context, connect.StreamingHandlerConn) error {
			reached = true
			return nil
		})
		return gateway.ExportAuthInterceptor(svc, checker).WrapStreamingHandler(next)(tlsCtx(), fakeStreamConn{})
	}

	DescribeTable("lets an active tenant through",
		func(call func() error) {
			checker.active = true
			Expect(call()).To(Succeed())
			Expect(reached).To(BeTrue())
			Expect(checker.got).To(Equal("acme"))
			Expect(authFailureReasons()).To(BeEmpty())
		},
		Entry("unary", func() error { return callUnary() }),
		Entry("streaming", func() error { return callStream() }),
	)

	DescribeTable("refuses a suspended or unknown tenant with the operator's fix",
		func(call func() error) {
			checker.active = false
			err := call()
			Expect(connect.CodeOf(err)).To(Equal(connect.CodePermissionDenied))
			Expect(err.Error()).To(ContainSubstring(`tenant "acme" is suspended or not provisioned`))
			Expect(err.Error()).To(ContainSubstring("crosscodexd admin tenant resume --tenant acme"))
			Expect(reached).To(BeFalse())
			Expect(authFailureReasons()).To(Equal([]string{"tenant_inactive"}))
		},
		Entry("unary", func() error { return callUnary() }),
		Entry("streaming", func() error { return callStream() }),
	)

	// The tenant ID comes from the client's certificate, and the validation
	// text holds only that ID and the format rule, so the holder gets it.
	DescribeTable("refuses a certificate whose tenant ID is malformed, naming the rule",
		func(call func() error) {
			reg, err := authn.NewRegistry(nil, []authn.Authenticator{
				fixedIdentity{id: &authn.Identity{Subject: "alice", TenantID: "Bad_Tenant", Method: authn.AuthMethodMTLS}},
			})
			Expect(err).NotTo(HaveOccurred())
			logs := &bytes.Buffer{}
			svc = gateway.NewService(
				gateway.WithAuthn(reg),
				gateway.WithTelemetry(tp.TracerProvider().Tracer("test"), tp.MeterProvider().Meter("test")),
				gateway.WithLogger(slog.New(slog.NewTextHandler(logs, nil))),
			)
			checker.active = true

			err = call()
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnauthenticated))
			Expect(err.Error()).To(ContainSubstring(`tenant ID "Bad_Tenant" is invalid: it must be ` + tenant.IDRule))
			Expect(err.Error()).To(ContainSubstring("Ask an operator to issue a client certificate for a valid tenant ID"))
			Expect(reached).To(BeFalse())
			Expect(checker.calls).To(BeZero())
			Expect(authFailureReasons()).To(Equal([]string{"invalid_tenant"}))
			Expect(logs.String()).To(ContainSubstring("level=WARN"))
			Expect(logs.String()).To(ContainSubstring("subject=alice"))
			Expect(logs.String()).To(ContainSubstring(`tenant ID \"Bad_Tenant\" is invalid`))
		},
		Entry("unary", func() error { return callUnary() }),
		Entry("streaming", func() error { return callStream() }),
	)

	DescribeTable("fails closed without leaking detail when the check errors",
		func(call func() error) {
			checker.err = errors.New("dial tcp db-internal.example:5432: connection refused")
			err := call()
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnavailable))
			Expect(err.Error()).NotTo(ContainSubstring("db-internal"))
			Expect(reached).To(BeFalse())
			Expect(authFailureReasons()).To(Equal([]string{"tenant_status_error"}))
		},
		Entry("unary", func() error { return callUnary() }),
		Entry("streaming", func() error { return callStream() }),
	)
})

var _ = Describe("NewPoolTenantStatus", func() {
	It("asks tenant_is_active for the tenant", func() {
		var (
			query string
			args  []any
		)
		conn := &dbtest.Conn{QueryRowFunc: func(_ context.Context, q string, a ...any) db.Row {
			query, args = q, a
			return dbtest.Row(nil, true)
		}}
		active, err := gateway.NewPoolTenantStatus(conn).TenantActive(context.Background(), "acme")
		Expect(err).NotTo(HaveOccurred())
		Expect(active).To(BeTrue())
		Expect(query).To(ContainSubstring("tenant_is_active"))
		Expect(args).To(Equal([]any{"acme"}))
	})

	It("returns the query error", func() {
		conn := &dbtest.Conn{QueryRowFunc: func(context.Context, string, ...any) db.Row {
			return dbtest.Row(errors.New("boom"))
		}}
		_, err := gateway.NewPoolTenantStatus(conn).TenantActive(context.Background(), "acme")
		Expect(err).To(MatchError(ContainSubstring("boom")))
	})
})

var _ = Describe("auth interceptor certificate refusal", func() {
	// The caller is told only that authentication failed, so the log is where
	// an operator finds out why.
	DescribeTable("logs why, and does not tell the caller",
		func(call func(connect.Interceptor, context.Context) error) {
			x509Auth, err := authn.NewX509Authenticator(authn.X509Config{
				SingleTenant: true, DefaultTenant: "acme",
				Mappings: []authn.X509Mapping{{Match: authn.X509Match{Organization: "Acme"}, Roles: []string{authn.RoleReviewer}}},
			})
			Expect(err).NotTo(HaveOccurred())
			reg, err := authn.NewRegistry(nil, []authn.Authenticator{x509Auth})
			Expect(err).NotTo(HaveOccurred())
			var logs bytes.Buffer
			svc := gateway.NewService(gateway.WithAuthn(reg), gateway.WithLogger(slog.New(slog.NewTextHandler(&logs, nil))))
			ctx := gateway.ExportContextWithTLSState(context.Background(), &tls.ConnectionState{PeerCertificates: []*x509.Certificate{
				{SerialNumber: big.NewInt(42), Subject: pkix.Name{Organization: []string{"Acme"}}},
			}})

			err = call(gateway.ExportAuthInterceptor(svc, &fakeTenantStatus{active: true}), ctx)
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnauthenticated))
			Expect(err).To(MatchError(HaveSuffix("authentication failed")))
			Expect(err).NotTo(MatchError(ContainSubstring("common name")))
			Expect(logs.String()).To(ContainSubstring("client certificate refused"))
			Expect(logs.String()).To(ContainSubstring("has no common name (CN)"))
			Expect(logs.String()).To(ContainSubstring("serial 42"))
		},
		Entry("unary", func(i connect.Interceptor, ctx context.Context) error {
			_, err := i.WrapUnary(func(context.Context, connect.AnyRequest) (connect.AnyResponse, error) {
				Fail("the handler was reached")
				return nil, nil
			})(ctx, connect.NewRequest(&pb.HealthRequest{}))
			return err
		}),
		Entry("streaming", func(i connect.Interceptor, ctx context.Context) error {
			return i.WrapStreamingHandler(func(context.Context, connect.StreamingHandlerConn) error {
				Fail("the handler was reached")
				return nil
			})(ctx, fakeStreamConn{})
		}),
	)
})
