//go:build !integration

package gateway_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"strings"
	"time"

	"connectrpc.com/connect"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"
	"go.opentelemetry.io/otel/codes"
	"google.golang.org/protobuf/proto"

	pb "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	"github.com/complytime-labs/crosscodex/internal/gateway"
	"github.com/complytime-labs/crosscodex/pkg/attestation"
	"github.com/complytime-labs/crosscodex/pkg/storage/storagetest"
	"github.com/complytime-labs/crosscodex/pkg/telemetry"
	"github.com/complytime-labs/crosscodex/pkg/telemetry/telemetrytest"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

// importDocument runs one catalog import RPC for content.
type importDocument func(svc *gateway.Service, ctx context.Context, content []byte) (*pb.SubmitDocumentResponse, error)

func submitDocument(svc *gateway.Service, ctx context.Context, content []byte) (*pb.SubmitDocumentResponse, error) {
	resp, err := svc.SubmitDocument(ctx, connect.NewRequest(&pb.SubmitDocumentRequest{
		Source: &pb.SubmitDocumentRequest_Content{Content: content},
	}))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

func streamDocument(svc *gateway.Service, ctx context.Context, content []byte) (*pb.SubmitDocumentResponse, error) {
	resp, err := gateway.ExportHandleStreamedDocument(svc, ctx, time.Now(), &pb.StreamDocumentMetadata{}, content)
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

// failingSigner is a Generator whose CreateLink fails; the gateway calls
// nothing else on it.
type failingSigner struct{ attestation.Generator }

func (failingSigner) CreateLink(context.Context, string, []attestation.Artifact, []attestation.Artifact, ...attestation.LinkOption) (*attestation.SignedLink, error) {
	return nil, errors.New("hsm at 10.0.0.7 refused to sign")
}

var _ = Describe("catalog import attestation", func() {
	// The ingestion backend's document ID is the document's storage key, as
	// PassthroughIngestion's is; the link is stored under it.
	const docID = "documents/doc-1.json"
	const ingestKey = "attestation/ingest/" + docID
	content := []byte(`{"catalog":{"uuid":"c"}}`)

	var (
		gen     attestation.Generator
		store   *storagetest.Fake
		tp      *telemetrytest.TestProvider
		ctx     context.Context
		logs    *bytes.Buffer
		forA    gateway.AttestorResolver
		service func(resolve gateway.AttestorResolver, extra ...gateway.ServiceOption) *gateway.Service
	)

	BeforeEach(func() {
		kp, err := attestation.NewEphemeralKeyProvider()
		Expect(err).NotTo(HaveOccurred())
		gen, err = attestation.NewGenerator(kp)
		Expect(err).NotTo(HaveOccurred())
		store = &storagetest.Fake{}
		tp, err = telemetrytest.NewTestProvider()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { _ = tp.Shutdown(context.Background()) })

		tctx, err := tenant.WithTenant(userCtx("user-a"), "tenant-a")
		Expect(err).NotTo(HaveOccurred())
		ctx, _ = tp.TracerProvider().Tracer("test").Start(tctx, "client")

		logs = &bytes.Buffer{}
		forA = func(tenantID string) attestation.Generator {
			if tenantID == "tenant-a" {
				return gen
			}
			return nil
		}
		service = func(resolve gateway.AttestorResolver, extra ...gateway.ServiceOption) *gateway.Service {
			return newTestService(append([]gateway.ServiceOption{
				gateway.WithAttestor(resolve, store),
				gateway.WithIngestionBackend(&mockIngestion{convertFn: func(context.Context, *connect.Request[pb.ConvertDocumentRequest]) (*connect.Response[pb.ConvertDocumentResponse], error) {
					return connect.NewResponse(&pb.ConvertDocumentResponse{DocumentId: docID}), nil
				}}),
				gateway.WithTelemetry(tp.TracerProvider().Tracer("test"), tp.MeterProvider().Meter("test")),
				gateway.WithLogger(slog.New(slog.NewJSONHandler(logs, nil))),
			}, extra...)...)
		}
	})

	DescribeTable("stores a signed ingest link binding the uploaded bytes to the catalog",
		func(run importDocument, step string) {
			_, err := run(service(forA), ctx, content)
			Expect(err).NotTo(HaveOccurred())

			objects := store.Objects()
			Expect(objects).To(HaveLen(1))
			Expect(objects).To(HaveKey(ingestKey))
			link, err := gen.Verify(context.Background(), objects[ingestKey])
			Expect(err).NotTo(HaveOccurred())
			Expect(link.Step).To(Equal(step))

			sum := sha256.Sum256(content)
			digest := hex.EncodeToString(sum[:])
			Expect(link.Materials).To(ConsistOf(attestation.Artifact{URI: "document://tenant-a/" + docID, Digest: digest}))
			Expect(link.Products).To(ConsistOf(HaveField("URI", "catalog://tenant-a/cat-1")))
			Expect(link.ByProducts).To(HaveKeyWithValue("content_hash", digest))
			Expect(link.ByProducts).To(HaveKeyWithValue("trace_id", telemetry.TraceIDFromContext(ctx)))
			Expect(telemetry.TraceIDFromContext(ctx)).NotTo(BeEmpty())
		},
		Entry("SubmitDocument", importDocument(submitDocument), "gateway.SubmitDocument"),
		Entry("StreamDocument", importDocument(streamDocument), "gateway.StreamDocument"),
	)

	DescribeTable("records the document slug, the stored label and the resolved version in the ingest link",
		func(requested string) {
			cat := &mockCatalog{parseFn: func(context.Context, *connect.Request[pb.ParseCatalogRequest]) (*connect.Response[pb.ParseCatalogResponse], error) {
				return connect.NewResponse(&pb.ParseCatalogResponse{
					CatalogId:    "cat-1",
					Version:      "nist-800-53 @ rev5 (2026-01-02 · abc123)",
					VersionLabel: "rev5",
				}), nil
			}}
			svc := service(forA, gateway.WithCatalogBackend(cat))

			_, err := svc.SubmitDocument(ctx, connect.NewRequest(&pb.SubmitDocumentRequest{
				Source:       &pb.SubmitDocumentRequest_Content{Content: content},
				DocumentSlug: "nist-800-53",
				VersionLabel: requested,
			}))
			Expect(err).NotTo(HaveOccurred())

			link, err := gen.Verify(context.Background(), store.Objects()[ingestKey])
			Expect(err).NotTo(HaveOccurred())
			Expect(link.ByProducts).To(HaveKeyWithValue("document_slug", "nist-800-53"))
			Expect(link.ByProducts).To(HaveKeyWithValue("version_label", "rev5"))
			Expect(link.ByProducts).To(HaveKeyWithValue("version", "nist-800-53 @ rev5 (2026-01-02 · abc123)"))
		},
		Entry("an explicit label", "rev5"),
		Entry("no explicit label (OSCAL or fallback label stored)", ""),
		Entry("a requested label the catalog did not store", "other"),
	)

	DescribeTable("forwards the ingestion mapping to the catalog and records it, with its sha256, only when the import named one",
		func(mapping, sha string, wantForwarded string, want types.GomegaMatcher) {
			var parsed *pb.ParseCatalogRequest
			cat := &mockCatalog{parseFn: func(_ context.Context, req *connect.Request[pb.ParseCatalogRequest]) (*connect.Response[pb.ParseCatalogResponse], error) {
				parsed = req.Msg
				return connect.NewResponse(&pb.ParseCatalogResponse{CatalogId: "cat-1", IngestionMappingSha256: sha}), nil
			}}

			_, err := service(forA, gateway.WithCatalogBackend(cat)).SubmitDocument(ctx, connect.NewRequest(&pb.SubmitDocumentRequest{
				Source:           &pb.SubmitDocumentRequest_Content{Content: content},
				IngestionMapping: mapping,
			}))
			Expect(err).NotTo(HaveOccurred())
			Expect(parsed.GetIngestionMapping()).To(Equal(wantForwarded))

			link, err := gen.Verify(context.Background(), store.Objects()[ingestKey])
			Expect(err).NotTo(HaveOccurred())
			Expect(link.ByProducts).To(want)
		},
		Entry("a mapped import records its mapping ID and the mapping file's sha256",
			"owasp-asvs-5.0.0-json", strings.Repeat("ab", 32), "owasp-asvs-5.0.0-json",
			And(HaveKeyWithValue("ingestion_mapping", "owasp-asvs-5.0.0-json"),
				HaveKeyWithValue("ingestion_mapping_sha256", strings.Repeat("ab", 32)))),
		Entry("an import without a mapping forwards none and records neither key", "", "", "",
			And(Not(HaveKey("ingestion_mapping")), Not(HaveKey("ingestion_mapping_sha256")))),
	)

	DescribeTable("records how ingestion structured the document, and returns it, only when ingestion reported a method",
		func(method string, want types.GomegaMatcher) {
			cat := &mockCatalog{parseFn: func(context.Context, *connect.Request[pb.ParseCatalogRequest]) (*connect.Response[pb.ParseCatalogResponse], error) {
				return connect.NewResponse(&pb.ParseCatalogResponse{CatalogId: "cat-1", IngestionStructureMethod: method}), nil
			}}

			resp, err := service(forA, gateway.WithCatalogBackend(cat)).SubmitDocument(ctx, connect.NewRequest(&pb.SubmitDocumentRequest{
				Source: &pb.SubmitDocumentRequest_Content{Content: content},
			}))
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.Msg.GetIngestionStructureMethod()).To(Equal(method))

			link, err := gen.Verify(context.Background(), store.Objects()[ingestKey])
			Expect(err).NotTo(HaveOccurred())
			Expect(link.ByProducts).To(want)
		},
		Entry("a guessed import records its method", "heading", HaveKeyWithValue("ingestion_structure_method", "heading")),
		Entry("a mapped import records mapping", "mapping", HaveKeyWithValue("ingestion_structure_method", "mapping")),
		Entry("OSCAL, which has no method, records no key", "", Not(HaveKey("ingestion_structure_method"))),
	)

	DescribeTable("records the HTML profile and its sha256 only when ingestion applied one",
		func(profile, sha string, want types.GomegaMatcher) {
			cat := &mockCatalog{parseFn: func(context.Context, *connect.Request[pb.ParseCatalogRequest]) (*connect.Response[pb.ParseCatalogResponse], error) {
				return connect.NewResponse(&pb.ParseCatalogResponse{
					CatalogId: "cat-1", IngestionHtmlProfile: profile, IngestionHtmlProfileSha256: sha,
				}), nil
			}}

			_, err := service(forA, gateway.WithCatalogBackend(cat)).SubmitDocument(ctx, connect.NewRequest(&pb.SubmitDocumentRequest{
				Source: &pb.SubmitDocumentRequest_Content{Content: content},
			}))
			Expect(err).NotTo(HaveOccurred())

			link, err := gen.Verify(context.Background(), store.Objects()[ingestKey])
			Expect(err).NotTo(HaveOccurred())
			Expect(link.ByProducts).To(want)
		},
		Entry("an HTML conversion records the profile id and file hash", "eurlex", strings.Repeat("cd", 32),
			And(HaveKeyWithValue("ingestion_html_profile", "eurlex"),
				HaveKeyWithValue("ingestion_html_profile_sha256", strings.Repeat("cd", 32)))),
		Entry("a source with no profile (OSCAL, PDF) records neither key", "", "",
			And(Not(HaveKey("ingestion_html_profile")), Not(HaveKey("ingestion_html_profile_sha256")))),
	)

	It("returns the conversion report the catalog backend reported, unchanged, from both RPCs", func() {
		report := &pb.IngestionConversionReport{
			DroppedCounts:         []*pb.IngestionDroppedCount{{Type: "row", Count: 2}, {Type: "table", Count: 1}},
			DroppedEntries:        []*pb.IngestionDroppedEntry{{Type: "row", Page: 3, Reason: "row 1 of table 1 does not match"}},
			StructureWarnings:     []string{"mapping_rows_dropped"},
			MappingContentDropped: true,
		}
		cat := &mockCatalog{parseFn: func(context.Context, *connect.Request[pb.ParseCatalogRequest]) (*connect.Response[pb.ParseCatalogResponse], error) {
			return connect.NewResponse(&pb.ParseCatalogResponse{
				CatalogId: "cat-1", IngestionStructureMethod: "mapping", IngestionConversionReport: report,
			}), nil
		}}
		for _, run := range []importDocument{submitDocument, streamDocument} {
			resp, err := run(service(forA, gateway.WithCatalogBackend(cat)), ctx, content)
			Expect(err).NotTo(HaveOccurred())
			Expect(proto.Equal(resp.GetIngestionConversionReport(), report)).To(BeTrue())
		}
	})

	const canaryReason = "CANARY-reason-text"

	DescribeTable("records what a conversion left out as a count, never as reason text, and the mapping verdict only for a mapping",
		func(method string, report *pb.IngestionConversionReport, want types.GomegaMatcher) {
			cat := &mockCatalog{parseFn: func(context.Context, *connect.Request[pb.ParseCatalogRequest]) (*connect.Response[pb.ParseCatalogResponse], error) {
				return connect.NewResponse(&pb.ParseCatalogResponse{
					CatalogId: "cat-1", IngestionStructureMethod: method, IngestionConversionReport: report,
				}), nil
			}}

			_, err := service(forA, gateway.WithCatalogBackend(cat)).SubmitDocument(ctx, connect.NewRequest(&pb.SubmitDocumentRequest{
				Source: &pb.SubmitDocumentRequest_Content{Content: content},
			}))
			Expect(err).NotTo(HaveOccurred())

			link, err := gen.Verify(context.Background(), store.Objects()[ingestKey])
			Expect(err).NotTo(HaveOccurred())
			Expect(link.ByProducts).To(want)
			for key, value := range link.ByProducts {
				Expect(value).NotTo(ContainSubstring(canaryReason), "byproduct %q", key)
			}
		},
		Entry("a mapping that dropped rows and a table records every key", "mapping",
			&pb.IngestionConversionReport{
				DroppedCounts:         []*pb.IngestionDroppedCount{{Type: "row", Count: 2}, {Type: "table", Count: 1}},
				DroppedEntries:        []*pb.IngestionDroppedEntry{{Type: "row", Page: 1, Reason: canaryReason}},
				StructureWarnings:     []string{"mapping_rows_dropped"},
				MappingContentDropped: true,
			},
			And(HaveKeyWithValue("ingestion_dropped_total", "3"),
				HaveKeyWithValue("ingestion_dropped_counts", "row=2,table=1"),
				HaveKeyWithValue("ingestion_structure_warnings", "mapping_rows_dropped"),
				HaveKeyWithValue("ingestion_mapping_content_dropped", "true"))),
		Entry("an empty report under a mapping records a zero total and a false verdict only", "mapping",
			&pb.IngestionConversionReport{},
			And(HaveKeyWithValue("ingestion_dropped_total", "0"),
				HaveKeyWithValue("ingestion_mapping_content_dropped", "false"),
				Not(HaveKey("ingestion_dropped_counts")), Not(HaveKey("ingestion_structure_warnings")))),
		Entry("an empty report under a guessed structure records a zero total only", "heading",
			&pb.IngestionConversionReport{},
			And(HaveKeyWithValue("ingestion_dropped_total", "0"),
				Not(HaveKey("ingestion_dropped_counts")), Not(HaveKey("ingestion_structure_warnings")),
				Not(HaveKey("ingestion_mapping_content_dropped")))),
		Entry("a guessed structure never records the mapping verdict", "table",
			&pb.IngestionConversionReport{
				DroppedCounts:         []*pb.IngestionDroppedCount{{Type: "table", Count: 1}},
				MappingContentDropped: true,
			},
			And(HaveKeyWithValue("ingestion_dropped_total", "1"),
				Not(HaveKey("ingestion_mapping_content_dropped")))),
		Entry("no report (OSCAL) records none of the four keys", "", (*pb.IngestionConversionReport)(nil),
			And(Not(HaveKey("ingestion_dropped_total")), Not(HaveKey("ingestion_dropped_counts")),
				Not(HaveKey("ingestion_structure_warnings")), Not(HaveKey("ingestion_mapping_content_dropped")))),
	)

	DescribeTable("signs the content-loss verdict, the cause tally and the body-row total",
		func(method string, report *pb.IngestionConversionReport, want types.GomegaMatcher) {
			cat := &mockCatalog{parseFn: func(context.Context, *connect.Request[pb.ParseCatalogRequest]) (*connect.Response[pb.ParseCatalogResponse], error) {
				return connect.NewResponse(&pb.ParseCatalogResponse{
					CatalogId: "cat-1", IngestionStructureMethod: method, IngestionConversionReport: report,
				}), nil
			}}

			_, err := service(forA, gateway.WithCatalogBackend(cat)).SubmitDocument(ctx, connect.NewRequest(&pb.SubmitDocumentRequest{
				Source: &pb.SubmitDocumentRequest_Content{Content: content},
			}))
			Expect(err).NotTo(HaveOccurred())

			link, err := gen.Verify(context.Background(), store.Objects()[ingestKey])
			Expect(err).NotTo(HaveOccurred())
			Expect(link.ByProducts).To(want)
		},
		Entry("an undetermined verdict is signed with no body-row total", "heading",
			&pb.IngestionConversionReport{ContentLoss: pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_UNDETERMINED, UnreadableTableBodyRows: 9},
			And(HaveKeyWithValue("ingestion_content_loss", "undetermined"),
				Not(HaveKey("ingestion_unreadable_table_body_rows")), Not(HaveKey("ingestion_dropped_causes")))),
		Entry("a catalog service that predates the verdict is signed as undetermined", "heading",
			&pb.IngestionConversionReport{},
			And(HaveKeyWithValue("ingestion_content_loss", "undetermined"),
				Not(HaveKey("ingestion_unreadable_table_body_rows")))),
		Entry("a verdict this gateway does not know is signed as undetermined", "heading",
			&pb.IngestionConversionReport{ContentLoss: pb.IngestionContentLoss(99), UnreadableTableBodyRows: 4},
			And(HaveKeyWithValue("ingestion_content_loss", "undetermined"),
				Not(HaveKey("ingestion_unreadable_table_body_rows")))),
		Entry("a clean verdict is signed with an explicit zero body-row total", "heading",
			&pb.IngestionConversionReport{ContentLoss: pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_NOT_REPORTED},
			And(HaveKeyWithValue("ingestion_content_loss", "not_reported"),
				HaveKeyWithValue("ingestion_unreadable_table_body_rows", "0"),
				Not(HaveKey("ingestion_dropped_causes")))),
		Entry("a reported loss is signed with the body-row total", "heading",
			&pb.IngestionConversionReport{ContentLoss: pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_REPORTED, UnreadableTableBodyRows: 31},
			And(HaveKeyWithValue("ingestion_content_loss", "reported"),
				HaveKeyWithValue("ingestion_unreadable_table_body_rows", "31"))),
		Entry("cause counts are signed sorted by cause whatever order they arrive in", "table",
			&pb.IngestionConversionReport{
				ContentLoss: pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_REPORTED,
				DroppedCauseCounts: []*pb.IngestionDroppedCauseCount{
					{Cause: "unreadable", Count: 2, Loss: true}, {Cause: "declared_drop", Count: 3},
				},
			},
			HaveKeyWithValue("ingestion_dropped_causes", "declared_drop=3,unreadable=2")),
		Entry("a mapping signs the new keys beside its mapping verdict", "mapping",
			&pb.IngestionConversionReport{
				ContentLoss:           pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_REPORTED,
				DroppedCounts:         []*pb.IngestionDroppedCount{{Type: "row", Count: 2}},
				DroppedCauseCounts:    []*pb.IngestionDroppedCauseCount{{Cause: "unreadable", Count: 2, Loss: true}},
				MappingContentDropped: true,
			},
			And(HaveKeyWithValue("ingestion_content_loss", "reported"),
				HaveKeyWithValue("ingestion_dropped_causes", "unreadable=2"),
				HaveKeyWithValue("ingestion_dropped_total", "2"),
				HaveKeyWithValue("ingestion_dropped_counts", "row=2"),
				HaveKeyWithValue("ingestion_mapping_content_dropped", "true"))),
		Entry("a guessed structure keeps its four keys unchanged beside the new ones", "heading",
			&pb.IngestionConversionReport{
				ContentLoss:        pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_NOT_REPORTED,
				DroppedCounts:      []*pb.IngestionDroppedCount{{Type: "table", Count: 1}},
				StructureWarnings:  []string{"w"},
				DroppedCauseCounts: []*pb.IngestionDroppedCauseCount{{Cause: "declared_drop", Count: 1}},
			},
			And(HaveKeyWithValue("ingestion_dropped_total", "1"),
				HaveKeyWithValue("ingestion_dropped_counts", "table=1"),
				HaveKeyWithValue("ingestion_structure_warnings", "w"),
				Not(HaveKey("ingestion_mapping_content_dropped")),
				HaveKeyWithValue("ingestion_content_loss", "not_reported"),
				HaveKeyWithValue("ingestion_dropped_causes", "declared_drop=1"),
				HaveKeyWithValue("ingestion_unreadable_table_body_rows", "0"))),
		Entry("no report (OSCAL) signs none of the three keys", "", (*pb.IngestionConversionReport)(nil),
			And(Not(HaveKey("ingestion_content_loss")), Not(HaveKey("ingestion_dropped_causes")),
				Not(HaveKey("ingestion_unreadable_table_body_rows")))),
	)

	DescribeTable("fails the import, without leaking the cause, when the link cannot be stored",
		func(run importDocument) {
			store.PutFunc = func(context.Context, string, io.Reader) error {
				return errors.New("s3 bucket secret-bucket: AccessDenied for role arn:aws:iam::123:role/x")
			}

			_, err := run(service(forA), ctx, content)
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnavailable))
			Expect(err.Error()).To(And(
				ContainSubstring("cat-1"), ContainSubstring("imported but not attested"), ContainSubstring("re-run the same import")))
			Expect(err.Error()).NotTo(Or(ContainSubstring("secret-bucket"), ContainSubstring("AccessDenied")))
			Expect(bytes.Count(logs.Bytes(), []byte("secret-bucket"))).To(Equal(1), "the cause is logged once for an operator")
			Expect(store.Objects()).To(BeEmpty())
		},
		Entry("SubmitDocument", importDocument(submitDocument)),
		Entry("StreamDocument", importDocument(streamDocument)),
	)

	It("marks the handler span as failed, carrying the cause for an operator, when the link cannot be stored", func() {
		store.PutFunc = func(context.Context, string, io.Reader) error {
			return errors.New("s3 bucket secret-bucket: AccessDenied")
		}

		_, err := submitDocument(service(forA), ctx, content)
		Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnavailable))

		span := telemetrytest.FindSpan(tp.GetSpans(), "gateway.SubmitDocument")
		Expect(span).NotTo(BeNil())
		Expect(span.Status().Code).To(Equal(codes.Error))
		Expect(span.Events()).To(ContainElement(HaveField("Name", "exception")))
		Expect(span.Status().Description).NotTo(ContainSubstring("secret-bucket"), "the status text is not the cause")
	})

	DescribeTable("fails the import, without leaking the cause, when the link cannot be signed",
		func(run importDocument) {
			_, err := run(service(func(string) attestation.Generator { return failingSigner{} }), ctx, content)
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnavailable))
			Expect(err.Error()).To(And(
				ContainSubstring("cat-1"), ContainSubstring("imported but not attested"), ContainSubstring("re-run the same import")))
			Expect(err.Error()).NotTo(ContainSubstring("10.0.0.7"))
			Expect(bytes.Count(logs.Bytes(), []byte("10.0.0.7"))).To(Equal(1), "the cause is logged once for an operator")
			Expect(store.Objects()).To(BeEmpty())
		},
		Entry("SubmitDocument", importDocument(submitDocument)),
		Entry("StreamDocument", importDocument(streamDocument)),
	)

	// Through the server, the auth interceptor puts the tenant on every
	// request's context, so the narrowest seam that reaches attestIngest
	// without one is the handler itself: an identity but no tenant.
	DescribeTable("fails the import closed, without leaking the cause, when the context carries no tenant",
		func(run importDocument) {
			noTenant, _ := tp.TracerProvider().Tracer("test").Start(userCtx("user-a"), "client")
			resolved := false

			_, err := run(service(func(string) attestation.Generator { resolved = true; return gen }), noTenant, content)
			Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnavailable))
			Expect(err.Error()).To(And(
				ContainSubstring("cat-1"), ContainSubstring("imported but not attested"),
				ContainSubstring("re-run the same import"), ContainSubstring("error reference")))
			Expect(err.Error()).NotTo(ContainSubstring(tenant.ErrNoTenant.Error()))
			Expect(bytes.Count(logs.Bytes(), []byte(tenant.ErrNoTenant.Error()))).To(Equal(1), "the cause is logged once for an operator")
			Expect(resolved).To(BeFalse(), "no generator is chosen without a tenant")
			Expect(store.Objects()).To(BeEmpty())
		},
		Entry("SubmitDocument", importDocument(submitDocument)),
		Entry("StreamDocument", importDocument(streamDocument)),
	)

	DescribeTable("stores no link for a tenant whose attestation is disabled",
		func(run importDocument) {
			resp, err := run(service(func(string) attestation.Generator { return nil }), ctx, content)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.GetCatalogId()).To(Equal("cat-1"))
			Expect(store.Objects()).To(BeEmpty())
		},
		Entry("SubmitDocument", importDocument(submitDocument)),
		Entry("StreamDocument", importDocument(streamDocument)),
	)

	It("stores nothing for StartAnalysis, which the pipeline attests", func() {
		svc := service(forA, gateway.WithPipelineBackend(&mockPipeline{
			createJobFn: func(context.Context, *connect.Request[pb.CreateJobRequest]) (*connect.Response[pb.CreateJobResponse], error) {
				return connect.NewResponse(&pb.CreateJobResponse{JobId: "job-1"}), nil
			},
		}))

		_, err := svc.StartAnalysis(ctx, connect.NewRequest(&pb.StartAnalysisRequest{SourceCatalogId: "cat-1", TargetCatalogId: "cat-1"}))
		Expect(err).NotTo(HaveOccurred())
		Expect(store.Objects()).To(BeEmpty())
	})
})
