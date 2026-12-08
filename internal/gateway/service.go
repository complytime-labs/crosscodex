package gateway

import (
	"context"
	"log/slog"
	"time"

	"connectrpc.com/connect"

	pb "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	crosscodexv1connect "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1/crosscodexv1connect"
	"github.com/complytime-labs/crosscodex/pkg/attestation"
	"github.com/complytime-labs/crosscodex/pkg/authn"
	"github.com/complytime-labs/crosscodex/pkg/config"
	"github.com/complytime-labs/crosscodex/pkg/storage"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

var _ crosscodexv1connect.GatewayServiceHandler = (*Service)(nil)

type Service struct {
	authn         *authn.Registry
	ingestion     IngestionBackend
	catalog       CatalogBackend
	pipeline      PipelineBackend
	graph         GraphBackend
	mappings      MappingsBackend
	candidates    CandidatesBackend
	crosswalk     CrosswalkBackend
	feedback      FeedbackBackend
	admin         AdminBackend
	attestor      AttestorResolver
	attestStore   storage.Provider
	tracer        trace.Tracer
	meter         metric.Meter
	logger        *slog.Logger
	maxUploadSize int
	// llmExtraction is nil when no catalog backend can extract controls
	// with an LLM; see WithLLMExtraction.
	llmExtraction *config.LLMExtractionConfig

	requestsTotal   metric.Int64Counter
	requestDuration metric.Int64Histogram
	authFailures    metric.Int64Counter
}

type ServiceOption func(*Service)

func NewService(opts ...ServiceOption) *Service {
	s := &Service{
		logger: slog.Default(),
	}
	for _, opt := range opts {
		opt(s)
	}

	if s.meter != nil {
		var err error
		s.requestsTotal, err = s.meter.Int64Counter("crosscodex.gateway.requests.total")
		if err != nil {
			s.logger.Warn("failed to create requests counter", "error", err)
		}

		s.requestDuration, err = s.meter.Int64Histogram("crosscodex.gateway.request.duration_ms")
		if err != nil {
			s.logger.Warn("failed to create request duration histogram", "error", err)
		}

		s.authFailures, err = s.meter.Int64Counter("crosscodex.gateway.auth.failures.total")
		if err != nil {
			s.logger.Warn("failed to create auth failures counter", "error", err)
		}
	}

	if s.maxUploadSize == 0 {
		s.maxUploadSize = 128 * 1024 * 1024 // 128MB default
	}

	return s
}

func WithMaxUploadSize(size int) ServiceOption {
	return func(s *Service) { s.maxUploadSize = size }
}

// WithLLMExtraction tells the gateway that its catalog backend extracts the
// controls of a document with no recognisable structure with an LLM, under
// cfg (catalog.llm_extraction). With it, an import without a mapping asks
// ingestion to return such a document unstructured (allow_unstructured)
// when extraction is enabled for the tenant and the import does not refuse
// it; without it, ingestion refuses such a document. Wiring contract:
// cmd/crosscodexd passes cfg.Catalog.LLMExtraction exactly when it gives the
// catalog service an extractor (catalog.WithControlExtractor); the embedded
// CLI daemon, which has no LLM client, passes nothing.
func WithLLMExtraction(cfg config.LLMExtractionConfig) ServiceOption {
	return func(s *Service) { s.llmExtraction = &cfg }
}

func WithAuthn(r *authn.Registry) ServiceOption {
	return func(s *Service) { s.authn = r }
}

func WithIngestionBackend(b IngestionBackend) ServiceOption {
	return func(s *Service) { s.ingestion = b }
}

func WithCatalogBackend(b CatalogBackend) ServiceOption {
	return func(s *Service) { s.catalog = b }
}

func WithPipelineBackend(b PipelineBackend) ServiceOption {
	return func(s *Service) { s.pipeline = b }
}

func WithGraphBackend(b GraphBackend) ServiceOption {
	return func(s *Service) { s.graph = b }
}

func WithMappingsBackend(b MappingsBackend) ServiceOption {
	return func(s *Service) { s.mappings = b }
}

// WithCandidatesBackend wires the backend behind ListJobCandidates. It has no
// pkg/config field: the daemon passes its results service (the same value as
// WithMappingsBackend), and without it ListJobCandidates fails closed with an
// unavailable error.
func WithCandidatesBackend(b CandidatesBackend) ServiceOption {
	return func(s *Service) { s.candidates = b }
}

// WithCrosswalkBackend wires the backend behind GetCrosswalk. It has no
// pkg/config field: the daemon passes its graph service (the same value as
// WithGraphBackend), and without it GetCrosswalk fails closed with an
// unavailable error.
func WithCrosswalkBackend(b CrosswalkBackend) ServiceOption {
	return func(s *Service) { s.crosswalk = b }
}

func WithFeedbackBackend(b FeedbackBackend) ServiceOption {
	return func(s *Service) { s.feedback = b }
}

func WithAdminBackend(b AdminBackend) ServiceOption {
	return func(s *Service) { s.admin = b }
}

// AttestorResolver returns the generator that signs tenantID's catalog
// imports, or nil when attestation is disabled for that tenant.
type AttestorResolver func(tenantID string) attestation.Generator

// WithAttestor makes every catalog import (SubmitDocument, StreamDocument)
// sign an in-toto ingest link with resolve's generator for the caller's
// tenant and store it in store, which must route each call to the tenant on
// its context. It has no pkg/config field of its own: the daemon and the
// embedded CLI build resolve from the attestation section (through
// internal/pipeline.NewAttestors, so imports and jobs share each tenant's key
// pair). Without it, imports are not attested.
func WithAttestor(resolve AttestorResolver, store storage.Provider) ServiceOption {
	return func(s *Service) {
		s.attestor = resolve
		s.attestStore = store
	}
}

func WithTelemetry(t trace.Tracer, m metric.Meter) ServiceOption {
	return func(s *Service) {
		s.tracer = t
		s.meter = m
	}
}

func WithLogger(l *slog.Logger) ServiceOption {
	return func(s *Service) { s.logger = l }
}

func buildTenantContext(identity *authn.Identity) *pb.TenantContext {
	return &pb.TenantContext{
		TenantId: identity.TenantID,
	}
}

func (s *Service) recordMetrics(ctx context.Context, method string, start time.Time, code connect.Code) {
	if s.requestsTotal != nil {
		s.requestsTotal.Add(ctx, 1,
			metric.WithAttributes(
				attribute.String("method", method),
				attribute.String("status", code.String()),
			))
	}
	if s.requestDuration != nil {
		s.requestDuration.Record(ctx, time.Since(start).Milliseconds(),
			metric.WithAttributes(attribute.String("method", method)))
	}
}
