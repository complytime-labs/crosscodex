package backend

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"time"

	connect "connectrpc.com/connect"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	pb "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	"github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1/crosscodexv1connect"
	"github.com/complytime-labs/crosscodex/pkg/config"
	"github.com/complytime-labs/crosscodex/pkg/storage"
	"github.com/complytime-labs/crosscodex/pkg/storage/storagetest"
	"github.com/complytime-labs/crosscodex/pkg/telemetry/telemetrytest"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

// fakeIngestionServer fakes the crosscodex-ingestion IngestionService. Like
// the real service it refuses a request without a tenant, and it records only
// the requests it accepts. document decides each GetDocument answer from the
// 1-based call number.
type fakeIngestionServer struct {
	crosscodexv1connect.UnimplementedIngestionServiceHandler

	convertErr error
	getErr     error
	document   func(call int) *pb.Document

	mu       sync.Mutex
	converts []*pb.ConvertDocumentRequest
	gets     []*pb.GetDocumentRequest
}

func (f *fakeIngestionServer) ConvertDocument(_ context.Context, req *connect.Request[pb.ConvertDocumentRequest]) (*connect.Response[pb.ConvertDocumentResponse], error) {
	if req.Msg.GetTenantContext().GetTenantId() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("tenant_id is required"))
	}
	f.mu.Lock()
	f.converts = append(f.converts, req.Msg)
	f.mu.Unlock()
	if f.convertErr != nil {
		return nil, f.convertErr
	}
	return connect.NewResponse(&pb.ConvertDocumentResponse{DocumentId: "doc-1", Status: pb.JobStatus_JOB_STATUS_PENDING}), nil
}

func (f *fakeIngestionServer) GetDocument(_ context.Context, req *connect.Request[pb.GetDocumentRequest]) (*connect.Response[pb.GetDocumentResponse], error) {
	if req.Msg.GetTenantContext().GetTenantId() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("tenant_id is required"))
	}
	f.mu.Lock()
	f.gets = append(f.gets, req.Msg)
	call := len(f.gets)
	f.mu.Unlock()
	if f.getErr != nil {
		return nil, f.getErr
	}
	return connect.NewResponse(&pb.GetDocumentResponse{Document: f.document(call)}), nil
}

func (f *fakeIngestionServer) recorded() (converts []*pb.ConvertDocumentRequest, gets []*pb.GetDocumentRequest) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*pb.ConvertDocumentRequest(nil), f.converts...), append([]*pb.GetDocumentRequest(nil), f.gets...)
}

// pastDeadline reports deadline but never reports Err or Done, like a context
// whose deadline has passed before its timer fired.
type pastDeadline struct {
	context.Context
	deadline time.Time
}

func (c pastDeadline) Deadline() (time.Time, bool) { return c.deadline, true }

// serveIngestion starts fake over gRPC on HTTP/2 with TLS, the protocol the
// real service speaks, and returns a client for it.
func serveIngestion(fake *fakeIngestionServer) (crosscodexv1connect.IngestionServiceClient, *httptest.Server) {
	_, handler := crosscodexv1connect.NewIngestionServiceHandler(fake)
	srv := httptest.NewUnstartedServer(handler)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	DeferCleanup(srv.Close)
	return crosscodexv1connect.NewIngestionServiceClient(srv.Client(), srv.URL, connect.WithGRPC()), srv
}

var _ = Describe("IngestionClient", func() {
	const (
		callerTenant = "tenant-a"
		otherTenant  = "tenant-b-secret"
		root         = "/srv/crosscodex/objects"
		bucket       = "crosscodex-objects"
		outputKey    = "documents/doc-1/document.json"
		// ingestionSecret stands in for detail the ingestion service puts in
		// its errors (worker paths, library traces). It may be logged by the
		// gateway but never returned to the caller (CWE-209).
		ingestionSecret = "docling worker /opt/secret-model-path crashed"
	)
	local := StorageBackend{Kind: "local", Root: root}
	s3 := StorageBackend{Kind: "s3", Bucket: bucket}

	var (
		store *storagetest.Fake
		fake  *fakeIngestionServer
		cfg   config.IngestionConfig
		tp    *telemetrytest.TestProvider
	)

	tenantCtx := func() context.Context {
		ctx, err := tenant.WithTenant(context.Background(), callerTenant)
		Expect(err).NotTo(HaveOccurred())
		return ctx
	}
	contentReq := func(content []byte) *connect.Request[pb.ConvertDocumentRequest] {
		return connect.NewRequest(&pb.ConvertDocumentRequest{
			TenantContext: &pb.TenantContext{TenantId: callerTenant},
			Source:        &pb.ConvertDocumentRequest_Content{Content: content},
		})
	}
	completed := func(uri string) func(int) *pb.Document {
		return func(int) *pb.Document {
			return &pb.Document{DocumentId: "doc-1", ConversionStatus: pb.JobStatus_JOB_STATUS_COMPLETED, StructuredJsonUri: uri}
		}
	}
	newClient := func(rpc crosscodexv1connect.IngestionServiceClient, sb StorageBackend) *IngestionClient {
		c, err := NewIngestionClient(rpc, store, sb, cfg,
			WithIngestionClientTelemetry(tp.TracerProvider().Tracer("test"), tp.MeterProvider().Meter("test")))
		Expect(err).NotTo(HaveOccurred())
		return c
	}
	// outcomes returns the conversion counter's value per outcome label.
	outcomes := func() map[string]int64 {
		m := telemetrytest.FindMetric(tp.GetMetrics(), "crosscodex.ingestion.conversions.total")
		if m == nil {
			return nil
		}
		sum, ok := m.Data.(metricdata.Sum[int64])
		Expect(ok).To(BeTrue(), "counter data is %T", m.Data)
		got := map[string]int64{}
		for _, dp := range sum.DataPoints {
			v, _ := dp.Attributes.Value(attribute.Key("outcome"))
			got[v.AsString()] += dp.Value
		}
		return got
	}
	// expectWithheldCode asserts err is a Connect error whose code the gateway's
	// publicError withholds (logs, then replaces the message), never a
	// caller-actionable code that would pass ingestion's text through.
	expectWithheldCode := func(err error, want connect.Code) {
		var ce *connect.Error
		Expect(errors.As(err, &ce)).To(BeTrue(), "want a *connect.Error, got %T: %v", err, err)
		Expect(ce.Code()).To(Equal(want))
		Expect([]connect.Code{connect.CodeInternal, connect.CodeUnavailable, connect.CodeDeadlineExceeded}).To(ContainElement(ce.Code()))
	}

	BeforeEach(func() {
		store = &storagetest.Fake{}
		fake = &fakeIngestionServer{}
		cfg = config.IngestionConfig{PollInterval: 5 * time.Millisecond, ConvertTimeout: 5 * time.Second, MaxDocumentBytes: 16}
		var err error
		tp, err = telemetrytest.NewTestProvider()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(tp.Shutdown(context.Background())).To(Succeed()) })
	})

	DescribeTable("returns the output's storage key once ingestion completes",
		func(sb StorageBackend, uri string) {
			Expect(store.Put(tenantCtx(), outputKey, strings.NewReader(`{"schema_version":"1.0"}`))).To(Succeed())
			fake.document = func(call int) *pb.Document {
				if call < 3 {
					return &pb.Document{DocumentId: "doc-1", ConversionStatus: pb.JobStatus_JOB_STATUS_RUNNING}
				}
				return completed(uri)(call)
			}
			rpc, _ := serveIngestion(fake)

			resp, err := newClient(rpc, sb).ConvertDocument(tenantCtx(), contentReq([]byte("%PDF-1.7")))
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.Msg.GetDocumentId()).To(Equal(outputKey))
			Expect(resp.Msg.GetStatus()).To(Equal(pb.JobStatus_JOB_STATUS_COMPLETED))

			rc, err := store.Get(tenantCtx(), resp.Msg.GetDocumentId())
			Expect(err).NotTo(HaveOccurred())
			body, err := io.ReadAll(rc)
			Expect(err).NotTo(HaveOccurred())
			Expect(rc.Close()).To(Succeed())
			Expect(string(body)).To(Equal(`{"schema_version":"1.0"}`))

			converts, gets := fake.recorded()
			Expect(converts).To(HaveLen(1))
			Expect(converts[0].GetTenantContext().GetTenantId()).To(Equal(callerTenant))
			Expect(converts[0].GetContent()).To(Equal([]byte("%PDF-1.7")))
			Expect(gets).To(HaveLen(3), "polls until COMPLETED")
			for _, g := range gets {
				Expect(g.GetDocumentId()).To(Equal("doc-1"))
				Expect(g.GetTenantContext().GetTenantId()).To(Equal(callerTenant))
			}

			span := telemetrytest.FindSpan(tp.GetSpans(), "IngestionClient.ConvertDocument")
			Expect(span).NotTo(BeNil())
			v, ok := telemetrytest.SpanAttribute(span, "tenant.id")
			Expect(ok).To(BeTrue())
			Expect(v.AsString()).To(Equal(callerTenant))
			v, ok = telemetrytest.SpanAttribute(span, "operation")
			Expect(ok).To(BeTrue())
			Expect(v.AsString()).To(Equal("convert_document"))
			hist := telemetrytest.FindMetric(tp.GetMetrics(), "crosscodex.ingestion.conversion.duration_ms")
			Expect(hist).NotTo(BeNil())
			Expect(telemetrytest.HistogramCount(hist)).To(BeNumerically("==", 1))
			Expect(outcomes()).To(Equal(map[string]int64{"completed": 1}))
		},
		Entry("local backend, file:// URI", local, "file://"+root+"/"+callerTenant+"/"+outputKey),
		Entry("s3 backend, s3:// URI", s3, "s3://"+bucket+"/"+callerTenant+"/"+outputKey),
	)

	Describe("max_document_bytes", func() {
		BeforeEach(func() {
			Expect(store.Put(tenantCtx(), outputKey, strings.NewReader("{}"))).To(Succeed())
			fake.document = completed("file://" + root + "/" + callerTenant + "/" + outputKey)
		})

		It("accepts a document of exactly max_document_bytes", func() {
			rpc, _ := serveIngestion(fake)
			_, err := newClient(rpc, local).ConvertDocument(tenantCtx(), contentReq([]byte(strings.Repeat("x", 16))))
			Expect(err).NotTo(HaveOccurred())
			converts, _ := fake.recorded()
			Expect(converts).To(HaveLen(1))
		})

		It("rejects one byte more before sending anything to ingestion", func() {
			rpc, _ := serveIngestion(fake)
			before := store.Objects()
			_, err := newClient(rpc, local).ConvertDocument(tenantCtx(), contentReq([]byte(strings.Repeat("x", 17))))
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeResourceExhausted))
			Expect(err.Error()).To(ContainSubstring("17 bytes"))
			Expect(err.Error()).To(ContainSubstring("ingestion.max_document_bytes (16)"))
			converts, gets := fake.recorded()
			Expect(converts).To(BeEmpty(), "the fake accepts this tenant-scoped request, so zero calls proves none was sent")
			Expect(gets).To(BeEmpty())
			Expect(store.Objects()).To(Equal(before))
			Expect(outcomes()).To(Equal(map[string]int64{"rejected": 1}))
		})
	})

	It("refuses source_uri without calling ingestion, since fetching URLs is not wired", func() {
		rpc, _ := serveIngestion(fake)
		_, err := newClient(rpc, local).ConvertDocument(tenantCtx(), connect.NewRequest(&pb.ConvertDocumentRequest{
			TenantContext: &pb.TenantContext{TenantId: callerTenant},
			Source:        &pb.ConvertDocumentRequest_SourceUri{SourceUri: "https://example.org/catalog.pdf"},
		}))
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnimplemented))
		Expect(err.Error()).To(ContainSubstring("upload the document's content instead"))
		converts, _ := fake.recorded()
		Expect(converts).To(BeEmpty())
	})

	It("refuses a request with no tenant on the context without calling ingestion", func() {
		rpc, _ := serveIngestion(fake)
		_, err := newClient(rpc, local).ConvertDocument(context.Background(), contentReq([]byte("x")))
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnauthenticated))
		converts, _ := fake.recorded()
		Expect(converts).To(BeEmpty())
	})

	DescribeTable("withholds ingestion's text when conversion does not complete",
		func(status pb.JobStatus) {
			fake.document = func(int) *pb.Document {
				return &pb.Document{DocumentId: "doc-1", ConversionStatus: status,
					Error: &pb.Error{Code: pb.ErrorCode_ERROR_CODE_INTERNAL, Message: ingestionSecret}}
			}
			rpc, _ := serveIngestion(fake)
			_, err := newClient(rpc, local).ConvertDocument(tenantCtx(), contentReq([]byte("x")))
			expectWithheldCode(err, connect.CodeInternal)
			Expect(err.Error()).To(ContainSubstring(`ingestion could not convert document "doc-1"`))
			Expect(err.Error()).To(ContainSubstring(ingestionSecret), "the cause must reach publicError's log")
			Expect(store.Objects()).To(BeEmpty())
			Expect(outcomes()).To(Equal(map[string]int64{"failed": 1}))
		},
		Entry("FAILED", pb.JobStatus_JOB_STATUS_FAILED),
		Entry("CANCELLED", pb.JobStatus_JOB_STATUS_CANCELLED),
		Entry("UNSPECIFIED", pb.JobStatus_JOB_STATUS_UNSPECIFIED),
	)

	DescribeTable("withholds ingestion's text for a failure the caller cannot fix by changing the input",
		func(status pb.JobStatus, ingErr *pb.Error, want connect.Code) {
			fake.document = func(int) *pb.Document {
				return &pb.Document{DocumentId: "doc-1", ConversionStatus: status, Error: ingErr}
			}
			rpc, _ := serveIngestion(fake)
			_, err := newClient(rpc, local).ConvertDocument(tenantCtx(), contentReq([]byte("x")))
			expectWithheldCode(err, want)
			Expect(store.Objects()).To(BeEmpty())
			Expect(outcomes()).To(Equal(map[string]int64{"failed": 1}))
		},
		Entry("FAILED with INTERNAL becomes Internal", pb.JobStatus_JOB_STATUS_FAILED,
			&pb.Error{Code: pb.ErrorCode_ERROR_CODE_INTERNAL, Message: ingestionSecret}, connect.CodeInternal),
		Entry("FAILED with UNAVAILABLE stays Unavailable, so clients may retry", pb.JobStatus_JOB_STATUS_FAILED,
			&pb.Error{Code: pb.ErrorCode_ERROR_CODE_UNAVAILABLE, Message: ingestionSecret}, connect.CodeUnavailable),
		Entry("FAILED with no error code becomes Internal", pb.JobStatus_JOB_STATUS_FAILED,
			&pb.Error{Message: ingestionSecret}, connect.CodeInternal),
		Entry("FAILED with no error becomes Internal", pb.JobStatus_JOB_STATUS_FAILED, nil, connect.CodeInternal),
		Entry("CANCELLED with INVALID_ARGUMENT becomes Internal", pb.JobStatus_JOB_STATUS_CANCELLED,
			&pb.Error{Code: pb.ErrorCode_ERROR_CODE_INVALID_ARGUMENT, Message: ingestionSecret}, connect.CodeInternal),
	)

	DescribeTable("reports ingestion rejecting the input with a caller-actionable code and its own advice, logging ingestion's text",
		func(ingCode pb.ErrorCode, mapping string, want connect.Code, problem, advice string) {
			var logs bytes.Buffer
			fake.document = func(int) *pb.Document {
				return &pb.Document{DocumentId: "doc-1", ConversionStatus: pb.JobStatus_JOB_STATUS_FAILED,
					Error: &pb.Error{Code: ingCode, Message: ingestionSecret}}
			}
			rpc, _ := serveIngestion(fake)
			c, err := NewIngestionClient(rpc, store, local, cfg,
				WithIngestionClientTelemetry(tp.TracerProvider().Tracer("test"), tp.MeterProvider().Meter("test")),
				WithIngestionClientLogger(slog.New(slog.NewTextHandler(&logs, nil))))
			Expect(err).NotTo(HaveOccurred())
			req := contentReq([]byte("{}"))
			req.Msg.Mapping = mapping

			_, err = c.ConvertDocument(tenantCtx(), req)
			Expect(connect.CodeOf(err)).To(Equal(want))
			Expect(err).To(MatchError(ContainSubstring(`the ingestion service rejected document "doc-1" ` + problem)))
			Expect(err).To(MatchError(ContainSubstring(advice)))
			Expect(err).To(MatchError(MatchRegexp(`error reference [0-9a-f]{32}`)))
			Expect(err.Error()).NotTo(ContainSubstring(ingestionSecret), "ingestion's text is not returned (CWE-209)")

			ref := regexp.MustCompile(`error reference ([0-9a-f]{32})`).FindStringSubmatch(err.Error())[1]
			Expect(logs.String()).To(ContainSubstring(ingestionSecret))
			Expect(logs.String()).To(ContainSubstring("error_ref=" + ref))
			Expect(logs.String()).To(ContainSubstring("tenant=" + callerTenant))
			Expect(store.Objects()).To(BeEmpty())
			Expect(outcomes()).To(Equal(map[string]int64{"rejected": 1}))
		},
		Entry("INVALID_ARGUMENT with no reason, without a mapping: InvalidArgument, naming a damaged or unaccepted file or a missing --mapping",
			pb.ErrorCode_ERROR_CODE_INVALID_ARGUMENT, "", connect.CodeInvalidArgument, "as invalid input",
			"the file may be damaged or in a format the service does not accept, or it is a JSON, CSV or XLSX structured source, which must be imported with --mapping <id>"),
		Entry("INVALID_ARGUMENT with no reason, without a mapping: also names a document in which no controls were found",
			pb.ErrorCode_ERROR_CODE_INVALID_ARGUMENT, "", connect.CodeInvalidArgument, "as invalid input",
			"or no controls were found in a document, which needs a document mapping, named with --mapping the same way (crosscodex-ingestion README \"Document mappings\")"),
		Entry("INVALID_ARGUMENT with no reason, with a mapping: InvalidArgument, naming a mapping misfit, malformed file or structured limit",
			pb.ErrorCode_ERROR_CODE_INVALID_ARGUMENT, "owasp-asvs-5.0.0-json", connect.CodeInvalidArgument, "as invalid input",
			`the file may not fit mapping "owasp-asvs-5.0.0-json" (its format or layout), be malformed, or exceed the service's limits for structured sources`),
		Entry("RESOURCE_EXHAUSTED without a mapping: ResourceExhausted, told to split, raise the limits or retry",
			pb.ErrorCode_ERROR_CODE_RESOURCE_EXHAUSTED, "", connect.CodeResourceExhausted, "for exceeding a conversion limit",
			"Split the document and import the parts, or ask an operator to raise the ingestion service's limits; if the service was busy, a later retry may succeed"),
		Entry("RESOURCE_EXHAUSTED with a mapping: the same advice",
			pb.ErrorCode_ERROR_CODE_RESOURCE_EXHAUSTED, "owasp-asvs-5.0.0-json", connect.CodeResourceExhausted, "for exceeding a conversion limit",
			"Split the document and import the parts, or ask an operator to raise the ingestion service's limits; if the service was busy, a later retry may succeed"),
	)

	Describe("ingestion's machine-readable reason", func() {
		const mapping = "owasp-asvs-5.0.0-json"
		genericAdvice := "the file may be damaged or in a format the service does not accept, or it is a JSON, CSV or XLSX structured source"
		newLoggingClient := func(rpc crosscodexv1connect.IngestionServiceClient, logs *bytes.Buffer) *IngestionClient {
			c, err := NewIngestionClient(rpc, store, local, cfg,
				WithIngestionClientTelemetry(tp.TracerProvider().Tracer("test"), tp.MeterProvider().Meter("test")),
				WithIngestionClientLogger(slog.New(slog.NewTextHandler(logs, nil))))
			Expect(err).NotTo(HaveOccurred())
			return c
		}

		DescribeTable("a FAILED job's reason selects the advice, never ingestion's text",
			func(details map[string]string, mapping, advice string) {
				var logs bytes.Buffer
				fake.document = func(int) *pb.Document {
					return &pb.Document{DocumentId: "doc-1", ConversionStatus: pb.JobStatus_JOB_STATUS_FAILED,
						Error: &pb.Error{Code: pb.ErrorCode_ERROR_CODE_INVALID_ARGUMENT, Message: ingestionSecret, Details: details}}
				}
				rpc, _ := serveIngestion(fake)
				req := contentReq([]byte("{}"))
				req.Msg.Mapping = mapping

				_, err := newLoggingClient(rpc, &logs).ConvertDocument(tenantCtx(), req)
				Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
				Expect(err).To(MatchError(ContainSubstring(`the ingestion service rejected document "doc-1" as invalid input: ` + advice)))
				Expect(err).To(MatchError(ContainSubstring("error reference")))
				Expect(err.Error()).NotTo(ContainSubstring(ingestionSecret), "ingestion's text is not returned (CWE-209)")
				Expect(logs.String()).To(ContainSubstring(ingestionSecret))
				Expect(outcomes()).To(Equal(map[string]int64{"rejected": 1}))
			},
			Entry("unsupported_format", map[string]string{"reason": "unsupported_format"}, "",
				"the file's detected type is not one the service accepts (PDF, DOCX, HTML or plain text; JSON, CSV or XLSX only with --mapping <id>)"),
			Entry("unreadable_document", map[string]string{"reason": "unreadable_document"}, "",
				"the file is damaged or could not be parsed; export it again from its source and import that"),
			Entry("source_url_refused", map[string]string{"reason": "source_url_refused"}, "",
				"the source URL is not one the service may fetch, or it did not return the document; upload the file instead"),
			Entry("hash_mismatch", map[string]string{"reason": "hash_mismatch"}, "",
				"the content does not match its declared SHA-256; send the file again"),
			Entry("mapping_unknown", map[string]string{"reason": "mapping_unknown"}, mapping,
				fmt.Sprintf("mapping %q is not registered on the ingestion server; ask an operator for the registered IDs", mapping)),
			Entry("mapping_format_mismatch", map[string]string{"reason": "mapping_format_mismatch"}, mapping,
				fmt.Sprintf("mapping %q reads a different file type than this file; pick the mapping for this file type", mapping)),
			Entry("mapping_no_fit", map[string]string{"reason": "mapping_no_fit"}, mapping,
				fmt.Sprintf("the file's layout does not fit mapping %q; check that it is the document the mapping was written for, or import it with the mapping that fits", mapping)),
			Entry("a mapping reason with an empty mapping", map[string]string{"reason": "mapping_unknown"}, "",
				`mapping "" is not registered on the ingestion server; ask an operator for the registered IDs`),
			Entry("structured_source_invalid", map[string]string{"reason": "structured_source_invalid"}, "",
				"the structured source is malformed or exceeds the service's limits for structured sources"),
			Entry("structured_needs_mapping", map[string]string{"reason": "structured_needs_mapping"}, "",
				"JSON, CSV and XLSX sources must be imported with --mapping <id> (API field ingestion_mapping); ask an operator for the registered IDs"),
			Entry("repeated_ids", map[string]string{"reason": "repeated_ids"}, "",
				"the controls guessed from the document repeat an identifier; import it with a document mapping (--mapping <id>)"),
			Entry("no_structure", map[string]string{"reason": "no_structure"}, "",
				"no controls were found: the document has no headings, tables or numbered lines the service recognises, and LLM extraction was not used for this import (catalog.llm_extraction.enabled is false for this tenant, or the import asked to refuse it). Ask an operator to enable it, import without --no-llm-extraction, or import with a document mapping (--mapping <id>)"),
			Entry("no_content", map[string]string{"reason": "no_content"}, "",
				"the document contains no text (a scanned image without OCR text converts to nothing)"),
			Entry("an absent reason gets the generic advice", nil, "", genericAdvice),
			Entry("an unknown reason gets the generic advice, not echoed", map[string]string{"reason": "future_reason_xyz"}, "", genericAdvice),
			Entry("an unknown reason with a mapping gets the mapping advice", map[string]string{"reason": "future_reason_xyz"}, mapping,
				fmt.Sprintf("the file may not fit mapping %q", mapping)),
		)

		It("never prints an unknown reason", func() {
			fake.document = func(int) *pb.Document {
				return &pb.Document{DocumentId: "doc-1", ConversionStatus: pb.JobStatus_JOB_STATUS_FAILED,
					Error: &pb.Error{Code: pb.ErrorCode_ERROR_CODE_INVALID_ARGUMENT, Message: ingestionSecret,
						Details: map[string]string{"reason": "future_reason_xyz"}}}
			}
			rpc, _ := serveIngestion(fake)
			_, err := newClient(rpc, local).ConvertDocument(tenantCtx(), contentReq([]byte("{}")))
			Expect(err.Error()).NotTo(ContainSubstring("future_reason_xyz"))
		})

		Describe("on the ConvertDocument call itself (x-error-reason trailer)", func() {
			trailerErr := func(reason string) error {
				err := connect.NewError(connect.CodeInvalidArgument, errors.New(ingestionSecret))
				if reason != "" {
					err.Meta().Set("x-error-reason", reason)
				}
				return err
			}
			convert := func(mapping string) (string, error) {
				var logs bytes.Buffer
				rpc, _ := serveIngestion(fake)
				req := contentReq([]byte("{}"))
				req.Msg.Mapping = mapping
				_, err := newLoggingClient(rpc, &logs).ConvertDocument(tenantCtx(), req)
				return logs.String(), err
			}

			DescribeTable("a known reason returns InvalidArgument with the table's advice",
				func(mapping, advice string) {
					fake.convertErr = trailerErr("hash_mismatch")
					logs, err := convert(mapping)
					Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
					Expect(err).To(MatchError(ContainSubstring("the ingestion service refused the request as invalid: " + advice)))
					Expect(err).To(MatchError(MatchRegexp(`error reference [0-9a-f]{32}`)))
					Expect(err.Error()).NotTo(ContainSubstring(ingestionSecret), "ingestion's text is not returned (CWE-209)")
					Expect(logs).To(ContainSubstring(ingestionSecret))
					Expect(outcomes()).To(Equal(map[string]int64{"rejected": 1}))
				},
				Entry("without a mapping", "", "the content does not match its declared SHA-256; send the file again"),
				Entry("with a mapping", mapping, "the content does not match its declared SHA-256; send the file again"),
			)

			It("formats a mapping reason with the request's mapping", func() {
				fake.convertErr = trailerErr("mapping_unknown")
				_, err := convert(mapping)
				Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
				Expect(err).To(MatchError(ContainSubstring(fmt.Sprintf("mapping %q is not registered on the ingestion server", mapping))))
			})

			DescribeTable("an absent or unknown reason keeps today's behaviour",
				func(reason, mapping string, want connect.Code) {
					fake.convertErr = trailerErr(reason)
					_, err := convert(mapping)
					Expect(connect.CodeOf(err)).To(Equal(want))
					Expect(err.Error()).NotTo(ContainSubstring("future_reason_xyz"))
					if want == connect.CodeInvalidArgument {
						Expect(err).To(MatchError(ContainSubstring(fmt.Sprintf("the ingestion service refused the request (mapping %q) as invalid", mapping))))
						Expect(err.Error()).NotTo(ContainSubstring(ingestionSecret))
					}
				},
				Entry("absent reason with a mapping: the mapping message", "", mapping, connect.CodeInvalidArgument),
				Entry("unknown reason with a mapping: the mapping message", "future_reason_xyz", mapping, connect.CodeInvalidArgument),
				Entry("absent reason without a mapping: Internal", "", "", connect.CodeInternal),
				Entry("unknown reason without a mapping: Internal", "future_reason_xyz", "", connect.CodeInternal),
			)
		})
	})

	It("gives up after convert_timeout when ingestion never completes", func() {
		cfg.ConvertTimeout = 100 * time.Millisecond
		fake.document = func(int) *pb.Document {
			return &pb.Document{DocumentId: "doc-1", ConversionStatus: pb.JobStatus_JOB_STATUS_RUNNING}
		}
		rpc, _ := serveIngestion(fake)
		start := time.Now()
		_, err := newClient(rpc, local).ConvertDocument(tenantCtx(), contentReq([]byte("x")))
		Expect(time.Since(start)).To(BeNumerically("<", 3*time.Second), "bounded by convert_timeout, not by the caller")
		expectWithheldCode(err, connect.CodeDeadlineExceeded)
		Expect(err.Error()).To(ContainSubstring(`document "doc-1" did not finish converting within ingestion.convert_timeout (100ms)`))
		_, gets := fake.recorded()
		Expect(len(gets)).To(BeNumerically(">=", 1))
		Expect(store.Objects()).To(BeEmpty())
		Expect(outcomes()).To(Equal(map[string]int64{"timeout": 1}))
	})

	It("stops when the caller cancels and reports the caller's cancellation", func() {
		fake.document = func(int) *pb.Document {
			return &pb.Document{DocumentId: "doc-1", ConversionStatus: pb.JobStatus_JOB_STATUS_RUNNING}
		}
		rpc, _ := serveIngestion(fake)
		ctx, cancel := context.WithCancel(tenantCtx())
		done := make(chan error, 1)
		go func() {
			_, err := newClient(rpc, local).ConvertDocument(ctx, contentReq([]byte("x")))
			done <- err
		}()
		Eventually(func() int { _, gets := fake.recorded(); return len(gets) }).Should(BeNumerically(">=", 1))
		cancel()
		var err error
		Eventually(done).Should(Receive(&err))
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeCanceled))
		Expect(err.Error()).NotTo(ContainSubstring(ingestionSecret))
		Expect(outcomes()).To(Equal(map[string]int64{"canceled": 1}))
	})

	// A context's Err is set by a timer that can fire after its deadline has
	// passed. In that window connect sends a zero grpc-timeout, so the RPC
	// fails with DeadlineExceeded while Err is still nil. pastDeadline is a
	// context frozen in that window.
	DescribeTable("classifies an RPC failure by the deadline, even before the context's timer has fired",
		func(callerExpired, convExpired bool, wantOutcome string, wantCode connect.Code, wantText string) {
			past, future := time.Now().Add(-time.Millisecond), time.Now().Add(time.Hour)
			deadline := func(expired bool) time.Time {
				if expired {
					return past
				}
				return future
			}
			ctx := pastDeadline{Context: tenantCtx(), deadline: deadline(callerExpired)}
			convCtx := pastDeadline{Context: tenantCtx(), deadline: deadline(convExpired)}
			rpcErr := connect.NewError(connect.CodeDeadlineExceeded, context.DeadlineExceeded)

			outcome, err := newClient(nil, local).rpcFailure(ctx, convCtx, "GetDocument", "doc-1", rpcErr)
			Expect(outcome).To(Equal(wantOutcome))
			Expect(connect.CodeOf(err)).To(Equal(wantCode))
			Expect(err).To(MatchError(ContainSubstring(wantText)))
		},
		Entry("convert_timeout passed: a timeout", false, true, "timeout", connect.CodeDeadlineExceeded,
			`document "doc-1" did not finish converting within ingestion.convert_timeout`),
		Entry("the caller's deadline passed: the caller's request ended", true, true, "canceled", connect.CodeDeadlineExceeded,
			"the request ended before ingestion finished"),
		Entry("no deadline passed: an RPC error, withheld as Internal", false, false, "error", connect.CodeInternal,
			`ingestion GetDocument for document "doc-1" failed`),
	)

	It("reports an unreachable ingestion service as Unavailable", func() {
		rpc, srv := serveIngestion(fake)
		srv.Close()
		_, err := newClient(rpc, local).ConvertDocument(tenantCtx(), contentReq([]byte("x")))
		expectWithheldCode(err, connect.CodeUnavailable)
		Expect(err.Error()).To(ContainSubstring("ingestion ConvertDocument"))
		Expect(store.Objects()).To(BeEmpty())
		Expect(outcomes()).To(Equal(map[string]int64{"error": 1}))
	})

	DescribeTable("never passes an ingestion RPC error through as a caller-actionable code",
		func(onConvert bool, code connect.Code, want connect.Code) {
			rpcErr := connect.NewError(code, errors.New(ingestionSecret))
			if onConvert {
				fake.convertErr = rpcErr
			} else {
				fake.getErr = rpcErr
			}
			rpc, _ := serveIngestion(fake)
			_, err := newClient(rpc, local).ConvertDocument(tenantCtx(), contentReq([]byte("x")))
			expectWithheldCode(err, want)
			Expect(err.Error()).To(ContainSubstring(ingestionSecret), "the cause must reach publicError's log")
			Expect(store.Objects()).To(BeEmpty())
		},
		Entry("ConvertDocument InvalidArgument becomes Internal", true, connect.CodeInvalidArgument, connect.CodeInternal),
		Entry("ConvertDocument ResourceExhausted becomes Internal", true, connect.CodeResourceExhausted, connect.CodeInternal),
		Entry("ConvertDocument PermissionDenied becomes Internal", true, connect.CodePermissionDenied, connect.CodeInternal),
		Entry("ConvertDocument Unavailable stays Unavailable", true, connect.CodeUnavailable, connect.CodeUnavailable),
		Entry("GetDocument NotFound becomes Internal", false, connect.CodeNotFound, connect.CodeInternal),
		Entry("GetDocument FailedPrecondition becomes Internal", false, connect.CodeFailedPrecondition, connect.CodeInternal),
		Entry("GetDocument Internal stays Internal", false, connect.CodeInternal, connect.CodeInternal),
	)

	Describe("mapping", func() {
		const mapping = "owasp-asvs-5.0.0-json"
		mappedReq := func() *connect.Request[pb.ConvertDocumentRequest] {
			req := contentReq([]byte("{}"))
			req.Msg.Mapping = mapping
			return req
		}

		DescribeTable("sends the request's mapping to ingestion unchanged",
			func(want string) {
				Expect(store.Put(tenantCtx(), outputKey, strings.NewReader("{}"))).To(Succeed())
				fake.document = completed("file://" + root + "/" + callerTenant + "/" + outputKey)
				req := contentReq([]byte("{}"))
				req.Msg.Mapping = want
				rpc, _ := serveIngestion(fake)
				_, err := newClient(rpc, local).ConvertDocument(tenantCtx(), req)
				Expect(err).NotTo(HaveOccurred())
				converts, _ := fake.recorded()
				Expect(converts).To(HaveLen(1))
				Expect(converts[0].GetMapping()).To(Equal(want))
			},
			Entry("a mapping ID", mapping),
			Entry("no mapping for a document", ""),
		)

		DescribeTable("sends the request's allow_unstructured to ingestion unchanged",
			func(allow bool) {
				Expect(store.Put(tenantCtx(), outputKey, strings.NewReader("{}"))).To(Succeed())
				fake.document = completed("file://" + root + "/" + callerTenant + "/" + outputKey)
				req := contentReq([]byte("text"))
				req.Msg.AllowUnstructured = allow
				rpc, _ := serveIngestion(fake)
				_, err := newClient(rpc, local).ConvertDocument(tenantCtx(), req)
				Expect(err).NotTo(HaveOccurred())
				converts, _ := fake.recorded()
				Expect(converts).To(HaveLen(1))
				Expect(converts[0].GetAllowUnstructured()).To(Equal(allow))
			},
			Entry("allowed, for an import whose catalog service extracts", true),
			Entry("not allowed", false),
		)

		It("reports ingestion refusing a mapped request as InvalidArgument with its own advice, logging ingestion's text", func() {
			var logs bytes.Buffer
			fake.convertErr = connect.NewError(connect.CodeInvalidArgument, errors.New(ingestionSecret))
			rpc, _ := serveIngestion(fake)
			c, err := NewIngestionClient(rpc, store, local, cfg,
				WithIngestionClientTelemetry(tp.TracerProvider().Tracer("test"), tp.MeterProvider().Meter("test")),
				WithIngestionClientLogger(slog.New(slog.NewTextHandler(&logs, nil))))
			Expect(err).NotTo(HaveOccurred())

			_, err = c.ConvertDocument(tenantCtx(), mappedReq())
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
			Expect(err).To(MatchError(ContainSubstring(`the ingestion service refused the request (mapping "` + mapping + `") as invalid`)))
			Expect(err).To(MatchError(ContainSubstring("If the mapping ID is not registered on the ingestion server, ask an operator for the registered IDs")))
			Expect(err.Error()).NotTo(ContainSubstring("matches the mapping's format"), "a file/mapping mismatch is not this error")
			Expect(err).To(MatchError(MatchRegexp(`error reference [0-9a-f]{32}`)))
			Expect(err.Error()).NotTo(ContainSubstring(ingestionSecret), "ingestion's text is not returned (CWE-209)")

			ref := regexp.MustCompile(`error reference ([0-9a-f]{32})`).FindStringSubmatch(err.Error())[1]
			Expect(logs.String()).To(ContainSubstring(ingestionSecret))
			Expect(logs.String()).To(ContainSubstring("error_ref=" + ref))
			Expect(logs.String()).To(ContainSubstring("tenant=" + callerTenant))
			Expect(store.Objects()).To(BeEmpty())
			Expect(outcomes()).To(Equal(map[string]int64{"rejected": 1}))
		})

		DescribeTable("keeps withholding other ingestion refusals of a mapped request",
			func(onConvert bool, code, want connect.Code) {
				rpcErr := connect.NewError(code, errors.New(ingestionSecret))
				if onConvert {
					fake.convertErr = rpcErr
				} else {
					fake.getErr = rpcErr
				}
				rpc, _ := serveIngestion(fake)
				_, err := newClient(rpc, local).ConvertDocument(tenantCtx(), mappedReq())
				expectWithheldCode(err, want)
				Expect(err.Error()).To(ContainSubstring(ingestionSecret), "the cause must reach publicError's log")
			},
			Entry("ConvertDocument PermissionDenied becomes Internal", true, connect.CodePermissionDenied, connect.CodeInternal),
			Entry("GetDocument InvalidArgument becomes Internal", false, connect.CodeInvalidArgument, connect.CodeInternal),
		)
	})

	It("rejects an output URI in another tenant, naming neither it nor the tenant, and stores nothing", func() {
		uri := "file://" + root + "/" + otherTenant + "/" + outputKey
		fake.document = completed(uri)
		rpc, _ := serveIngestion(fake)
		_, err := newClient(rpc, local).ConvertDocument(tenantCtx(), contentReq([]byte("x")))
		expectWithheldCode(err, connect.CodeInternal)
		Expect(err).To(MatchError(ErrUnresolvableURI))
		Expect(err.Error()).NotTo(ContainSubstring(otherTenant))
		Expect(err.Error()).NotTo(ContainSubstring(uri))
		Expect(err.Error()).NotTo(ContainSubstring(root))
		Expect(store.Objects()).To(BeEmpty())
		Expect(outcomes()).To(Equal(map[string]int64{"error": 1}))
	})

	It("reports a relative local storage root as a server misconfiguration, not a bad URI", func() {
		fake.document = completed("file://" + root + "/" + callerTenant + "/" + outputKey)
		rpc, _ := serveIngestion(fake)
		_, err := newClient(rpc, StorageBackend{Kind: "local", Root: "relative/objects"}).ConvertDocument(tenantCtx(), contentReq([]byte("x")))
		expectWithheldCode(err, connect.CodeInternal)
		Expect(err).NotTo(MatchError(ErrUnresolvableURI))
		Expect(err.Error()).To(ContainSubstring("absolute path"))
		Expect(store.Objects()).To(BeEmpty())
	})

	It("fails when ingestion reports completion but the output is not in the tenant's storage", func() {
		fake.document = completed("file://" + root + "/" + callerTenant + "/" + outputKey)
		rpc, _ := serveIngestion(fake)
		_, err := newClient(rpc, local).ConvertDocument(tenantCtx(), contentReq([]byte("x")))
		expectWithheldCode(err, connect.CodeInternal)
		Expect(err.Error()).To(ContainSubstring("share the same storage backend"))
		Expect(store.Objects()).To(BeEmpty())
	})

	It("does not turn a storage error while checking the output into a caller-actionable code", func() {
		store.ExistsFunc = func(context.Context, string) (bool, error) {
			return false, fmt.Errorf("stat /srv/crosscodex/objects/%s: %w", callerTenant, storage.ErrNotFound)
		}
		fake.document = completed("file://" + root + "/" + callerTenant + "/" + outputKey)
		rpc, _ := serveIngestion(fake)
		_, err := newClient(rpc, local).ConvertDocument(tenantCtx(), contentReq([]byte("x")))
		expectWithheldCode(err, connect.CodeInternal)
	})

	It("refuses an invalid ingestion configuration at construction", func() {
		rpc, _ := serveIngestion(fake)
		_, err := NewIngestionClient(rpc, store, local, config.IngestionConfig{PollInterval: 0, ConvertTimeout: time.Minute, MaxDocumentBytes: 1})
		Expect(err).To(MatchError(config.ErrInvalidConfig))
		Expect(err.Error()).To(ContainSubstring("ingestion.poll_interval"))
	})

	Describe("DiscardDocument", func() {
		var client *IngestionClient
		BeforeEach(func() {
			rpc, _ := serveIngestion(fake)
			client = newClient(rpc, local)
		})

		It("deletes the ingestion output object", func() {
			Expect(store.Put(tenantCtx(), outputKey, strings.NewReader("{}"))).To(Succeed())
			Expect(store.Put(tenantCtx(), "documents/doc-2/document.json", strings.NewReader("{}"))).To(Succeed())
			Expect(client.DiscardDocument(tenantCtx(), outputKey)).To(Succeed())
			Expect(store.Objects()).To(HaveLen(1))
			Expect(store.Objects()).To(HaveKey("documents/doc-2/document.json"))
			Expect(telemetrytest.FindSpan(tp.GetSpans(), "IngestionClient.DiscardDocument")).NotTo(BeNil())
		})

		It("is idempotent when the object is already gone", func() {
			Expect(client.DiscardDocument(tenantCtx(), outputKey)).To(Succeed())
			store.DeleteFunc = func(context.Context, string) error { return storage.ErrNotFound }
			Expect(client.DiscardDocument(tenantCtx(), outputKey)).To(Succeed())
		})

		It("returns a storage failure with the document it was discarding, leaving the object in place", func() {
			Expect(store.Put(tenantCtx(), outputKey, strings.NewReader("{}"))).To(Succeed())
			boom := errors.New("disk is read-only")
			store.DeleteFunc = func(context.Context, string) error { return boom }
			err := client.DiscardDocument(tenantCtx(), outputKey)
			Expect(err).To(MatchError(boom))
			Expect(err.Error()).To(ContainSubstring("discard document " + outputKey))
			Expect(store.Objects()).To(HaveKey(outputKey))
		})
	})
})
