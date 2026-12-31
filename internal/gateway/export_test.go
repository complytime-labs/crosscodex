package gateway

import (
	"context"
	"crypto/tls"

	"connectrpc.com/connect"
	"github.com/complytime-labs/crosscodex/pkg/authn"
)

// Export unexported functions for external test packages.

var ExportIdentityFromContext = identityFromContext
var ExportBuildTenantContext = buildTenantContext
var ExportHandleStreamedDocument = (*Service).handleStreamedDocument
var ExportPublicError = (*Service).publicError

// ExportContextWithIdentity injects an authn.Identity into a context
// using authn.WithIdentity, allowing external _test packages
// to set up authenticated contexts without the Connect auth interceptor.
func ExportContextWithIdentity(ctx context.Context, id *authn.Identity) context.Context {
	return authn.WithIdentity(ctx, id)
}

// ExportAuthInterceptor builds the Connect auth interceptor NewServer installs.
func ExportAuthInterceptor(s *Service, ts TenantStatusChecker) connect.Interceptor {
	return s.connectAuthInterceptor(ts)
}

// ExportContextWithTLSState stores a TLS state the way authn.TLSStateMiddleware does.
func ExportContextWithTLSState(ctx context.Context, state *tls.ConnectionState) context.Context {
	return authn.WithTLSState(ctx, state)
}

// ExportMaxMessageBytes is the request message limit NewServer sets for s.
var ExportMaxMessageBytes = (*Service).maxMessageBytes

// ExportGateRPC wraps an RPC handler the way NewServer does, with a chosen
// deadline for reading a Health request.
var ExportGateRPC = (*Service).gateRPC
