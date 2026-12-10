//go:build !integration

package gateway_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"connectrpc.com/connect"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.opentelemetry.io/otel/trace"

	pb "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	"github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1/crosscodexv1connect"
	"github.com/complytime-labs/crosscodex/internal/gateway"
	"github.com/complytime-labs/crosscodex/internal/gateway/backend"
	"github.com/complytime-labs/crosscodex/pkg/callersafe"
	"github.com/complytime-labs/crosscodex/pkg/config"
	"github.com/complytime-labs/crosscodex/pkg/storage/storagetest"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

// failedConversionRPC is an ingestion service whose every conversion fails
// with code and message. Only the two RPCs the ingestion client calls are implemented;
// the embedded nil interface makes any other call panic.
type failedConversionRPC struct {
	crosscodexv1connect.IngestionServiceClient
	code    pb.ErrorCode
	message string
}

func (failedConversionRPC) ConvertDocument(context.Context, *connect.Request[pb.ConvertDocumentRequest]) (*connect.Response[pb.ConvertDocumentResponse], error) {
	return connect.NewResponse(&pb.ConvertDocumentResponse{DocumentId: "doc-1", Status: pb.JobStatus_JOB_STATUS_PENDING}), nil
}

func (r failedConversionRPC) GetDocument(context.Context, *connect.Request[pb.GetDocumentRequest]) (*connect.Response[pb.GetDocumentResponse], error) {
	return connect.NewResponse(&pb.GetDocumentResponse{Document: &pb.Document{
		DocumentId: "doc-1", ConversionStatus: pb.JobStatus_JOB_STATUS_FAILED, Error: &pb.Error{Code: r.code, Message: r.message},
	}}), nil
}

var _ = Describe("Backend errors at the gateway boundary", func() {
	// secret stands in for driver detail a backend might return unsanitized:
	// it names a database role, which must never reach a client (CWE-209).
	const secret = "pq: password authentication failed for user secret_admin"
	traceID := trace.TraceID{0x4b, 0xf9, 0x2f, 0x35, 0x77, 0xb3, 0x4d, 0xa6, 0xa3, 0xce, 0x92, 0x9d, 0x0e, 0x0e, 0x47, 0x36}

	var logs *bytes.Buffer

	// call runs one gateway RPC whose backend dependency fails with err. Each
	// call builds its own service so a chained RPC (SubmitDocument) can fail
	// at a chosen step while the steps before it succeed.
	type call func(ctx context.Context, err error) error

	newService := func(opts ...gateway.ServiceOption) *gateway.Service {
		return newTestService(append(opts, gateway.WithLogger(slog.New(slog.NewTextHandler(logs, nil))))...)
	}
	docRequest := connect.NewRequest(&pb.SubmitDocumentRequest{
		Source: &pb.SubmitDocumentRequest_Content{Content: []byte("test doc")},
	})

	// traceKind selects the span context ctxFor adds: none, one this server
	// started, or one the caller sent (whose trace ID the caller chose).
	type traceKind int
	const (
		noTrace traceKind = iota
		localTrace
		remoteTrace
	)

	// ctxFor adds the tenant the auth interceptor would set and a span
	// context of the given kind.
	ctxFor := func(base context.Context, kind traceKind) context.Context {
		ctx, err := tenant.WithTenant(base, "tenant-a")
		Expect(err).NotTo(HaveOccurred())
		if kind == noTrace {
			return ctx
		}
		return trace.ContextWithSpanContext(ctx, trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: traceID, SpanID: trace.SpanID{1, 2, 3, 4, 5, 6, 7, 8}, TraceFlags: trace.FlagsSampled,
			Remote: kind == remoteTrace,
		}))
	}

	message := func(err error) string {
		var ce *connect.Error
		Expect(errors.As(err, &ce)).To(BeTrue(), "expected a *connect.Error, got %v", err)
		return ce.Message()
	}

	// withheldRef asserts err carries the opaque message and returns its
	// error reference, which the log must carry too.
	refPattern := regexp.MustCompile(`^internal gateway error; the server logged the cause under error reference ([0-9a-f]{32})\. Retry the request, and if it keeps failing, give that reference to an operator$`)
	withheldRef := func(err error) string {
		m := refPattern.FindStringSubmatch(message(err))
		Expect(m).To(HaveLen(2), "message %q must be the opaque one with an error reference", message(err))
		Expect(logs.String()).To(ContainSubstring("error_ref=" + m[1]))
		return m[1]
	}

	BeforeEach(func() { logs = &bytes.Buffer{} })

	DescribeTable("for every handler that forwards a backend error",
		func(method string, base func() context.Context, rpc call) {
			subject := gateway.ExportIdentityFromContext(base()).Subject

			By("withholding a plain error behind an error reference and logging it in full, once, with who and where")
			err := rpc(ctxFor(base(), localTrace), errors.New(secret))
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInternal))
			withheldRef(err)
			Expect(message(err)).NotTo(ContainSubstring("secret_admin"))
			Expect(strings.Count(logs.String(), "secret_admin")).To(Equal(1), "the full error must be logged exactly once")
			Expect(logs.String()).To(ContainSubstring("level=ERROR"))
			Expect(logs.String()).To(ContainSubstring("method=" + method))
			Expect(logs.String()).To(ContainSubstring("trace_id=" + traceID.String()))
			Expect(logs.String()).To(ContainSubstring("tenant=tenant-a"))
			Expect(logs.String()).To(ContainSubstring("subject=" + subject))

			By("still giving a reference when there is no trace")
			logs.Reset()
			err = rpc(ctxFor(base(), noTrace), errors.New(secret))
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInternal))
			withheldRef(err)
			Expect(strings.Count(logs.String(), "secret_admin")).To(Equal(1))

			By("not logging a remote, caller-chosen trace ID as this server's")
			logs.Reset()
			err = rpc(ctxFor(base(), remoteTrace), errors.New(secret))
			withheldRef(err)
			Expect(logs.String()).NotTo(ContainSubstring(traceID.String()))

			By("withholding Internal and Unknown Connect errors too, since neither is the caller's to fix")
			for _, code := range []connect.Code{connect.CodeInternal, connect.CodeUnknown} {
				logs.Reset()
				err = rpc(ctxFor(base(), localTrace), connect.NewError(code, fmt.Errorf("list jobs: %w", errors.New(secret))))
				Expect(connect.CodeOf(err)).To(Equal(connect.CodeInternal), code.String())
				withheldRef(err)
				Expect(strings.Count(logs.String(), "secret_admin")).To(Equal(1), code.String())
			}

			By("withholding the message of a transient error but keeping its code, so client retries still work")
			logs.Reset()
			err = rpc(ctxFor(base(), localTrace), connect.NewError(connect.CodeUnavailable, errors.New("dial tcp 10.0.3.7:5432: "+secret)))
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnavailable))
			withheldRef(err)
			Expect(strings.Count(logs.String(), "secret_admin")).To(Equal(1))

			By("passing an actionable Connect error through unchanged, without logging it")
			for _, code := range []connect.Code{connect.CodeNotFound, connect.CodeInvalidArgument, connect.CodeFailedPrecondition, connect.CodePermissionDenied} {
				logs.Reset()
				backendErr := connect.NewError(code, errors.New("job job-9 not found: list jobs to find a valid job_id"))
				err = rpc(ctxFor(base(), localTrace), backendErr)
				Expect(err).To(BeIdenticalTo(backendErr), code.String())
				Expect(logs.String()).To(BeEmpty(), code.String())
			}
		},
		Entry("Health", "Health", func() context.Context { return userCtx("user-a") }, call(func(ctx context.Context, err error) error {
			_, e := newService(gateway.WithAdminBackend(&mockAdmin{
				healthCheckFn: func(context.Context, *connect.Request[pb.HealthCheckRequest]) (*connect.Response[pb.HealthCheckResponse], error) {
					return nil, err
				},
			})).Health(ctx, connect.NewRequest(&pb.HealthRequest{}))
			return e
		})),
		Entry("ListCatalogs", "ListCatalogs", func() context.Context { return userCtx("user-a") }, call(func(ctx context.Context, err error) error {
			_, e := newService(gateway.WithCatalogBackend(&mockCatalog{
				listCatalogsFn: func(context.Context, *connect.Request[pb.ListCatalogsRequest]) (*connect.Response[pb.ListCatalogsResponse], error) {
					return nil, err
				},
			})).ListCatalogs(ctx, connect.NewRequest(&pb.ListCatalogsRequest{}))
			return e
		})),
		Entry("GetCatalog", "GetCatalog", func() context.Context { return userCtx("user-a") }, call(func(ctx context.Context, err error) error {
			_, e := newService(gateway.WithCatalogBackend(&mockCatalog{
				getCatalogFn: func(context.Context, *connect.Request[pb.GetCatalogRequest]) (*connect.Response[pb.GetCatalogResponse], error) {
					return nil, err
				},
			})).GetCatalog(ctx, connect.NewRequest(&pb.GetCatalogRequest{CatalogId: "cat-1"}))
			return e
		})),
		Entry("RetireCatalogVersion", "RetireCatalogVersion", adminCtx, call(func(ctx context.Context, err error) error {
			_, e := newService(gateway.WithCatalogBackend(&mockCatalog{
				retireFn: func(context.Context, *connect.Request[pb.RetireCatalogVersionRequest]) (*connect.Response[pb.RetireCatalogVersionResponse], error) {
					return nil, err
				},
			})).RetireCatalogVersion(ctx, connect.NewRequest(&pb.RetireCatalogVersionRequest{DocumentSlug: "nist", VersionLabel: []string{"Rev 4"}}))
			return e
		})),
		Entry("SearchControls", "SearchControls", func() context.Context { return userCtx("user-a") }, call(func(ctx context.Context, err error) error {
			_, e := newService(gateway.WithCatalogBackend(&mockCatalog{
				searchControlsFn: func(context.Context, *connect.Request[pb.SearchControlsRequest]) (*connect.Response[pb.SearchControlsResponse], error) {
					return nil, err
				},
			})).SearchControls(ctx, connect.NewRequest(&pb.SearchControlsRequest{Query: "access"}))
			return e
		})),
		Entry("GetControl", "GetControl", func() context.Context { return userCtx("user-a") }, call(func(ctx context.Context, err error) error {
			_, e := newService(gateway.WithCatalogBackend(&mockCatalog{
				getControlFn: func(context.Context, *connect.Request[pb.GetControlRequest]) (*connect.Response[pb.GetControlResponse], error) {
					return nil, err
				},
			})).GetControl(ctx, connect.NewRequest(&pb.GetControlRequest{ControlId: "ac-1"}))
			return e
		})),
		Entry("GetJob", "GetJob", func() context.Context { return userCtx("user-a") }, call(func(ctx context.Context, err error) error {
			_, e := newService(gateway.WithPipelineBackend(&mockPipeline{
				getJobFn: func(context.Context, *connect.Request[pb.GetJobRequest]) (*connect.Response[pb.GetJobResponse], error) {
					return nil, err
				},
			})).GetJob(ctx, connect.NewRequest(&pb.GetJobRequest{JobId: "job-1"}))
			return e
		})),
		Entry("ListCatalogControls", "ListCatalogControls", func() context.Context { return userCtx("user-a") }, call(func(ctx context.Context, err error) error {
			_, e := newService(gateway.WithPipelineBackend(&mockPipeline{
				listCatalogControlsFn: func(context.Context, *connect.Request[pb.ListCatalogControlsRequest]) (*connect.Response[pb.ListCatalogControlsResponse], error) {
					return nil, err
				},
			})).ListCatalogControls(ctx, connect.NewRequest(&pb.ListCatalogControlsRequest{CatalogId: "cat-1"}))
			return e
		})),
		Entry("RenderPrompt", "RenderPrompt", func() context.Context { return userCtx("user-a") }, call(func(ctx context.Context, err error) error {
			_, e := newService(gateway.WithPipelineBackend(&mockPipeline{
				renderPromptFn: func(context.Context, *connect.Request[pb.RenderPromptRequest]) (*connect.Response[pb.RenderPromptResponse], error) {
					return nil, err
				},
			})).RenderPrompt(ctx, connect.NewRequest(&pb.RenderPromptRequest{Analyzer: "relationship"}))
			return e
		})),
		Entry("ListJobs", "ListJobs", func() context.Context { return userCtx("user-a") }, call(func(ctx context.Context, err error) error {
			_, e := newService(gateway.WithPipelineBackend(&mockPipeline{
				listJobsFn: func(context.Context, *connect.Request[pb.ListJobsRequest]) (*connect.Response[pb.ListJobsResponse], error) {
					return nil, err
				},
			})).ListJobs(ctx, connect.NewRequest(&pb.ListJobsRequest{}))
			return e
		})),
		// A non-admin's CancelJob first looks the job up to check ownership.
		Entry("CancelJob ownership lookup", "CancelJob", func() context.Context { return userCtx("user-a") }, call(func(ctx context.Context, err error) error {
			_, e := newService(gateway.WithPipelineBackend(&mockPipeline{
				getJobFn: func(context.Context, *connect.Request[pb.GetJobRequest]) (*connect.Response[pb.GetJobResponse], error) {
					return nil, err
				},
			})).CancelJob(ctx, connect.NewRequest(&pb.CancelJobRequest{JobId: "job-1"}))
			return e
		})),
		Entry("CancelJob", "CancelJob", adminCtx, call(func(ctx context.Context, err error) error {
			_, e := newService(gateway.WithPipelineBackend(&mockPipeline{
				cancelJobFn: func(context.Context, *connect.Request[pb.CancelJobRequest]) (*connect.Response[pb.CancelJobResponse], error) {
					return nil, err
				},
			})).CancelJob(ctx, connect.NewRequest(&pb.CancelJobRequest{JobId: "job-1"}))
			return e
		})),
		Entry("RetryJob ownership lookup", "RetryJob", func() context.Context { return userCtx("user-a") }, call(func(ctx context.Context, err error) error {
			_, e := newService(gateway.WithPipelineBackend(&mockPipeline{
				getJobFn: func(context.Context, *connect.Request[pb.GetJobRequest]) (*connect.Response[pb.GetJobResponse], error) {
					return nil, err
				},
			})).RetryJob(ctx, connect.NewRequest(&pb.RetryJobRequest{JobId: "job-1"}))
			return e
		})),
		Entry("RetryJob", "RetryJob", adminCtx, call(func(ctx context.Context, err error) error {
			_, e := newService(gateway.WithPipelineBackend(&mockPipeline{
				retryJobFn: func(context.Context, *connect.Request[pb.RetryJobRequest]) (*connect.Response[pb.RetryJobResponse], error) {
					return nil, err
				},
			})).RetryJob(ctx, connect.NewRequest(&pb.RetryJobRequest{JobId: "job-1"}))
			return e
		})),
		Entry("StartAnalysis catalog step", "StartAnalysis", func() context.Context { return userCtx("user-a") }, call(func(ctx context.Context, err error) error {
			_, e := newService(gateway.WithCatalogBackend(&mockCatalog{
				getCatalogFn: func(context.Context, *connect.Request[pb.GetCatalogRequest]) (*connect.Response[pb.GetCatalogResponse], error) {
					return nil, err
				},
			}), gateway.WithPipelineBackend(&mockPipeline{})).StartAnalysis(ctx, connect.NewRequest(&pb.StartAnalysisRequest{SourceCatalogId: "cat-1", TargetCatalogId: "cat-1"}))
			return e
		})),
		Entry("StartAnalysis pipeline step", "StartAnalysis", func() context.Context { return userCtx("user-a") }, call(func(ctx context.Context, err error) error {
			_, e := newService(gateway.WithCatalogBackend(&mockCatalog{}), gateway.WithPipelineBackend(&mockPipeline{
				createJobFn: func(context.Context, *connect.Request[pb.CreateJobRequest]) (*connect.Response[pb.CreateJobResponse], error) {
					return nil, err
				},
			})).StartAnalysis(ctx, connect.NewRequest(&pb.StartAnalysisRequest{SourceCatalogId: "cat-1", TargetCatalogId: "cat-1"}))
			return e
		})),
		Entry("ListJobMappings", "ListJobMappings", func() context.Context { return userCtx("user-a") }, call(func(ctx context.Context, err error) error {
			_, e := newService(gateway.WithMappingsBackend(&mockMappings{err: err})).
				ListJobMappings(ctx, connect.NewRequest(&pb.ListJobMappingsRequest{JobId: "job-1"}))
			return e
		})),
		Entry("ListJobCandidates", "ListJobCandidates", func() context.Context { return userCtx("user-a") }, call(func(ctx context.Context, err error) error {
			_, e := newService(gateway.WithCandidatesBackend(&mockCandidates{err: err})).
				ListJobCandidates(ctx, connect.NewRequest(&pb.ListJobCandidatesRequest{JobId: "job-1"}))
			return e
		})),
		Entry("GetCrosswalk", "GetCrosswalk", func() context.Context { return userCtx("user-a") }, call(func(ctx context.Context, err error) error {
			_, e := newService(gateway.WithCrosswalkBackend(&mockCrosswalk{err: err})).
				GetCrosswalk(ctx, connect.NewRequest(&pb.GetCrosswalkRequest{
					Mode: &pb.GetCrosswalkRequest_Pair{Pair: &pb.CrosswalkPair{CatalogA: "cat-a", CatalogB: "cat-b"}},
				}))
			return e
		})),
		Entry("GetControlMappings", "GetControlMappings", func() context.Context { return userCtx("user-a") }, call(func(ctx context.Context, err error) error {
			_, e := newService(gateway.WithMappingsBackend(&mockMappings{err: err})).
				GetControlMappings(ctx, connect.NewRequest(&pb.GetControlMappingsRequest{ControlId: "ac-1"}))
			return e
		})),
		Entry("QueryGraph", "QueryGraph", adminCtx, call(func(ctx context.Context, err error) error {
			_, e := newService(gateway.WithGraphBackend(&mockGraph{
				queryFn: func(context.Context, *connect.Request[pb.QueryRequest]) (*connect.Response[pb.QueryResponse], error) {
					return nil, err
				},
			})).QueryGraph(ctx, connect.NewRequest(&pb.QueryGraphRequest{Cypher: "MATCH (n) RETURN n"}))
			return e
		})),
		Entry("FindSimilar", "FindSimilar", func() context.Context { return userCtx("user-a") }, call(func(ctx context.Context, err error) error {
			_, e := newService(gateway.WithGraphBackend(&mockGraph{
				similaritySearchFn: func(context.Context, *connect.Request[pb.SimilaritySearchRequest]) (*connect.Response[pb.SimilaritySearchResponse], error) {
					return nil, err
				},
			})).FindSimilar(ctx, connect.NewRequest(&pb.FindSimilarRequest{ControlId: "ac-1"}))
			return e
		})),
		Entry("SubmitVote", "SubmitVote", func() context.Context { return userCtx("user-a") }, call(func(ctx context.Context, err error) error {
			_, e := newService(gateway.WithFeedbackBackend(&mockFeedback{
				submitVoteFn: func(context.Context, *connect.Request[pb.SubmitVoteRequest]) (*connect.Response[pb.SubmitVoteResponse], error) {
					return nil, err
				},
			})).SubmitVote(ctx, connect.NewRequest(&pb.SubmitVoteRequest{MappingId: "m-1"}))
			return e
		})),
		Entry("RecordDetermination", "RecordDetermination", func() context.Context { return userCtx("user-a") }, call(func(ctx context.Context, err error) error {
			_, e := newService(gateway.WithFeedbackBackend(&mockFeedback{
				recordDetermFn: func(context.Context, *connect.Request[pb.RecordDeterminationRequest]) (*connect.Response[pb.RecordDeterminationResponse], error) {
					return nil, err
				},
			})).RecordDetermination(ctx, connect.NewRequest(&pb.RecordDeterminationRequest{MappingId: "m-1"}))
			return e
		})),
		Entry("GetReviewQueue", "GetReviewQueue", adminCtx, call(func(ctx context.Context, err error) error {
			_, e := newService(gateway.WithFeedbackBackend(&mockFeedback{
				getReviewQueueFn: func(context.Context, *connect.Request[pb.GetReviewQueueRequest]) (*connect.Response[pb.GetReviewQueueResponse], error) {
					return nil, err
				},
			})).GetReviewQueue(ctx, connect.NewRequest(&pb.GetReviewQueueRequest{}))
			return e
		})),
		Entry("SubmitDocument ingestion step", "SubmitDocument", func() context.Context { return userCtx("user-a") }, call(func(ctx context.Context, err error) error {
			_, e := newService(gateway.WithIngestionBackend(&mockIngestion{
				convertFn: func(context.Context, *connect.Request[pb.ConvertDocumentRequest]) (*connect.Response[pb.ConvertDocumentResponse], error) {
					return nil, err
				},
			})).SubmitDocument(ctx, docRequest)
			return e
		})),
		Entry("SubmitDocument catalog step", "SubmitDocument", func() context.Context { return userCtx("user-a") }, call(func(ctx context.Context, err error) error {
			_, e := newService(gateway.WithCatalogBackend(&mockCatalog{
				parseFn: func(context.Context, *connect.Request[pb.ParseCatalogRequest]) (*connect.Response[pb.ParseCatalogResponse], error) {
					return nil, err
				},
			})).SubmitDocument(ctx, docRequest)
			return e
		})),
		Entry("StreamDocument ingestion step", "StreamDocument", func() context.Context { return userCtx("user-a") }, call(func(ctx context.Context, err error) error {
			svc := newService(gateway.WithIngestionBackend(&mockIngestion{
				convertFn: func(context.Context, *connect.Request[pb.ConvertDocumentRequest]) (*connect.Response[pb.ConvertDocumentResponse], error) {
					return nil, err
				},
			}))
			_, e := gateway.ExportHandleStreamedDocument(svc, ctx, time.Now(), &pb.StreamDocumentMetadata{}, []byte("test doc"))
			return e
		})),
	)

	// Unimplemented states a feature the deployment lacks, which the caller
	// can act on by sending a supported request instead.
	It("passes the passthrough ingestion's source_uri refusal through to the client", func() {
		svc := newService(gateway.WithIngestionBackend(backend.NewPassthroughIngestion(nil)))
		_, err := svc.SubmitDocument(ctxFor(userCtx("user-a"), localTrace), connect.NewRequest(&pb.SubmitDocumentRequest{
			Source: &pb.SubmitDocumentRequest_SourceUri{SourceUri: "s3://bucket/catalog.json"},
		}))
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnimplemented))
		Expect(message(err)).To(Equal("only inline content is supported; source_uri is not implemented"))
		Expect(logs.String()).To(BeEmpty())
	})

	It("withholds the ingestion client's conversion failure text and logs it once", func() {
		rpc := failedConversionRPC{message: "docling: " + secret}
		client, err := backend.NewIngestionClient(rpc, &storagetest.Fake{}, backend.StorageBackend{Kind: "local", Root: "/srv/objects"},
			config.IngestionConfig{PollInterval: time.Millisecond, ConvertTimeout: time.Second, MaxDocumentBytes: 1024})
		Expect(err).NotTo(HaveOccurred())

		_, err = newService(gateway.WithIngestionBackend(client)).SubmitDocument(ctxFor(userCtx("user-a"), localTrace), docRequest)
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeInternal))
		withheldRef(err)
		Expect(message(err)).NotTo(ContainSubstring("secret_admin"))
		Expect(strings.Count(logs.String(), "secret_admin")).To(Equal(1), "the ingestion text must be logged exactly once")
	})

	DescribeTable("returns the ingestion client's own advice for input the caller can fix, never ingestion's text, storing nothing",
		func(code pb.ErrorCode, want connect.Code, advice string) {
			store := &storagetest.Fake{}
			var clientLogs bytes.Buffer
			client, err := backend.NewIngestionClient(failedConversionRPC{code: code, message: "docling: " + secret}, store,
				backend.StorageBackend{Kind: "local", Root: "/srv/objects"},
				config.IngestionConfig{PollInterval: time.Millisecond, ConvertTimeout: time.Second, MaxDocumentBytes: 1024},
				backend.WithIngestionClientLogger(slog.New(slog.NewTextHandler(&clientLogs, nil))))
			Expect(err).NotTo(HaveOccurred())

			_, err = newService(gateway.WithIngestionBackend(client)).SubmitDocument(ctxFor(userCtx("user-a"), localTrace), docRequest)
			Expect(connect.CodeOf(err)).To(Equal(want))
			Expect(message(err)).To(ContainSubstring(advice))
			Expect(message(err)).To(MatchRegexp(`error reference [0-9a-f]{32}`))
			Expect(message(err)).NotTo(ContainSubstring("secret_admin"))
			Expect(logs.String()).To(BeEmpty(), "a caller-actionable code passes publicError unlogged")
			Expect(strings.Count(clientLogs.String(), "secret_admin")).To(Equal(1), "the client logs ingestion's text exactly once")
			Expect(store.Objects()).To(BeEmpty())
		},
		Entry("INVALID_ARGUMENT reaches the caller as InvalidArgument", pb.ErrorCode_ERROR_CODE_INVALID_ARGUMENT,
			connect.CodeInvalidArgument, "must be imported with --mapping <id>"),
		Entry("RESOURCE_EXHAUSTED reaches the caller as ResourceExhausted", pb.ErrorCode_ERROR_CODE_RESOURCE_EXHAUSTED,
			connect.CodeResourceExhausted, "Split the document and import the parts"),
	)

	// The policy is an allowlist: only codes a caller can act on keep their
	// message, so a code nobody classified fails closed.
	DescribeTable("maps every non-OK Connect code by the allowlist",
		func(code connect.Code, passThrough bool, wantCode connect.Code) {
			svc := newService()
			backendErr := connect.NewError(code, errors.New("dial tcp 10.0.3.7:5432: "+secret))
			err := gateway.ExportPublicError(svc, ctxFor(context.Background(), localTrace), "GetJob", backendErr)
			Expect(connect.CodeOf(err)).To(Equal(wantCode))
			if passThrough {
				Expect(err).To(BeIdenticalTo(backendErr))
				Expect(logs.String()).To(BeEmpty())
				return
			}
			withheldRef(err)
			Expect(strings.Count(logs.String(), "secret_admin")).To(Equal(1))
		},
		Entry("InvalidArgument passes through", connect.CodeInvalidArgument, true, connect.CodeInvalidArgument),
		Entry("NotFound passes through", connect.CodeNotFound, true, connect.CodeNotFound),
		Entry("AlreadyExists passes through", connect.CodeAlreadyExists, true, connect.CodeAlreadyExists),
		Entry("FailedPrecondition passes through", connect.CodeFailedPrecondition, true, connect.CodeFailedPrecondition),
		Entry("OutOfRange passes through", connect.CodeOutOfRange, true, connect.CodeOutOfRange),
		Entry("PermissionDenied passes through", connect.CodePermissionDenied, true, connect.CodePermissionDenied),
		Entry("Unauthenticated passes through", connect.CodeUnauthenticated, true, connect.CodeUnauthenticated),
		Entry("ResourceExhausted passes through", connect.CodeResourceExhausted, true, connect.CodeResourceExhausted),
		Entry("Canceled passes through", connect.CodeCanceled, true, connect.CodeCanceled),
		Entry("Unimplemented passes through", connect.CodeUnimplemented, true, connect.CodeUnimplemented),
		Entry("Unavailable is withheld but keeps its code", connect.CodeUnavailable, false, connect.CodeUnavailable),
		Entry("DeadlineExceeded is withheld but keeps its code", connect.CodeDeadlineExceeded, false, connect.CodeDeadlineExceeded),
		Entry("Aborted is withheld but keeps its code", connect.CodeAborted, false, connect.CodeAborted),
		Entry("Unknown is withheld as Internal", connect.CodeUnknown, false, connect.CodeInternal),
		Entry("Internal is withheld as Internal", connect.CodeInternal, false, connect.CodeInternal),
		Entry("DataLoss is withheld as Internal", connect.CodeDataLoss, false, connect.CodeInternal),
	)

	// A backend may vouch for a message with callersafe.Wrap; the cause it
	// wraps stays withheld. advice is the vouched message.
	const advice = "The model server did not answer in time. Nothing was stored. Retry the import later."
	vouchedPattern := regexp.MustCompile(`^` + regexp.QuoteMeta(advice) +
		` Error reference ([0-9a-f]{32}): give it to an operator if this keeps failing; the server logged the cause under it$`)
	// vouchedRef asserts err carries advice and an error reference, never the
	// cause, that the cause was logged once under that reference, and returns
	// the reference.
	vouchedRef := func(err error) string {
		m := vouchedPattern.FindStringSubmatch(message(err))
		Expect(m).To(HaveLen(2), "message %q must be the vouched advice with an error reference", message(err))
		Expect(message(err)).NotTo(ContainSubstring("secret_admin"))
		Expect(logs.String()).To(ContainSubstring("error_ref=" + m[1]))
		Expect(strings.Count(logs.String(), "secret_admin")).To(Equal(1), "the cause must be logged exactly once")
		return m[1]
	}
	marked := func(code connect.Code) error {
		return connect.NewError(code, callersafe.Wrap(advice, errors.New("dial tcp 10.0.3.7:5432: "+secret)))
	}

	DescribeTable("returns a backend's vouched message with an error reference, keeps the code by the allowlist, and never returns the cause",
		func(code, wantCode connect.Code) {
			err := gateway.ExportPublicError(newService(), ctxFor(context.Background(), localTrace), "SubmitDocument", marked(code))
			Expect(connect.CodeOf(err)).To(Equal(wantCode))
			vouchedRef(err)
		},
		Entry("Unavailable keeps its code", connect.CodeUnavailable, connect.CodeUnavailable),
		Entry("DeadlineExceeded keeps its code", connect.CodeDeadlineExceeded, connect.CodeDeadlineExceeded),
		Entry("Aborted keeps its code", connect.CodeAborted, connect.CodeAborted),
		Entry("Internal stays Internal", connect.CodeInternal, connect.CodeInternal),
		Entry("Unknown becomes Internal", connect.CodeUnknown, connect.CodeInternal),
		Entry("InvalidArgument, a pass-through code, keeps its code but not the cause", connect.CodeInvalidArgument, connect.CodeInvalidArgument),
	)

	It("returns the vouched message of a marked plain error as Internal", func() {
		err := gateway.ExportPublicError(newService(), ctxFor(context.Background(), localTrace), "GetJob",
			callersafe.Wrap(advice, errors.New(secret)))
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeInternal))
		vouchedRef(err)
	})

	DescribeTable("withholds an unmarked error even when its text reads like advice",
		func(code, wantCode connect.Code) {
			err := gateway.ExportPublicError(newService(), ctxFor(context.Background(), localTrace), "SubmitDocument",
				connect.NewError(code, errors.New(advice+": "+secret)))
			Expect(connect.CodeOf(err)).To(Equal(wantCode))
			withheldRef(err)
			Expect(message(err)).NotTo(ContainSubstring(advice))
		},
		Entry("Unavailable", connect.CodeUnavailable, connect.CodeUnavailable),
		Entry("DeadlineExceeded", connect.CodeDeadlineExceeded, connect.CodeDeadlineExceeded),
		Entry("Internal", connect.CodeInternal, connect.CodeInternal),
	)

	It("withholds a marked error whose message is not one printable line", func() {
		err := gateway.ExportPublicError(newService(), ctxFor(context.Background(), localTrace), "SubmitDocument",
			connect.NewError(connect.CodeUnavailable, callersafe.Wrap("Retry.\nlevel=ERROR forged", errors.New(secret))))
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnavailable))
		withheldRef(err)
		Expect(message(err)).NotTo(ContainSubstring("forged"))
	})

	// The catalog service is called in-process in every role that imports
	// documents, so its marked errors reach publicError as they were built.
	DescribeTable("returns the catalog service's vouched message on both document paths, keeping the blob",
		func(method string, run func(svc *gateway.Service, ctx context.Context) error) {
			discarded := 0
			svc := newService(
				gateway.WithIngestionBackend(&mockIngestion{discardFn: func(context.Context, string) error { discarded++; return nil }}),
				gateway.WithCatalogBackend(&mockCatalog{
					parseFn: func(context.Context, *connect.Request[pb.ParseCatalogRequest]) (*connect.Response[pb.ParseCatalogResponse], error) {
						return nil, marked(connect.CodeUnavailable)
					},
				}))
			err := run(svc, ctxFor(userCtx("user-a"), localTrace))
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnavailable))
			vouchedRef(err)
			Expect(logs.String()).To(ContainSubstring("method=" + method))
			Expect(discarded).To(BeZero(), "an Unavailable import may follow a stored catalog row, so the blob is kept as before")
		},
		Entry("SubmitDocument", "SubmitDocument", func(svc *gateway.Service, ctx context.Context) error {
			_, err := svc.SubmitDocument(ctx, docRequest)
			return err
		}),
		Entry("StreamDocument", "StreamDocument", func(svc *gateway.Service, ctx context.Context) error {
			_, err := gateway.ExportHandleStreamedDocument(svc, ctx, time.Now(), &pb.StreamDocumentMetadata{}, []byte("test doc"))
			return err
		}),
	)
})
