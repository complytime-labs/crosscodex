//go:build !integration

package gateway_test

import (
	"context"
	"time"

	"connectrpc.com/connect"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"google.golang.org/protobuf/proto"

	pb "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	"github.com/complytime-labs/crosscodex/internal/gateway"
	"github.com/complytime-labs/crosscodex/pkg/attestation"
	"github.com/complytime-labs/crosscodex/pkg/config"
	"github.com/complytime-labs/crosscodex/pkg/storage/storagetest"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

var _ = Describe("catalog import with LLM extraction", func() {
	var (
		ctx       context.Context
		converted []*pb.ConvertDocumentRequest
		parsed    []*pb.ParseCatalogRequest
		ingestion *mockIngestion
		cat       *mockCatalog
	)

	enabled := func(overrides map[string]config.LLMExtractionOverride) gateway.ServiceOption {
		return gateway.WithLLMExtraction(config.LLMExtractionConfig{Enabled: true, Model: "m", TenantOverrides: overrides})
	}

	BeforeEach(func() {
		var err error
		ctx, err = tenant.WithTenant(userCtx("user-a"), "tenant-a")
		Expect(err).NotTo(HaveOccurred())
		converted, parsed = nil, nil
		ingestion = &mockIngestion{convertFn: func(_ context.Context, req *connect.Request[pb.ConvertDocumentRequest]) (*connect.Response[pb.ConvertDocumentResponse], error) {
			converted = append(converted, req.Msg)
			return connect.NewResponse(&pb.ConvertDocumentResponse{DocumentId: "documents/d-1/structured.json"}), nil
		}}
		cat = &mockCatalog{parseFn: func(_ context.Context, req *connect.Request[pb.ParseCatalogRequest]) (*connect.Response[pb.ParseCatalogResponse], error) {
			parsed = append(parsed, req.Msg)
			return connect.NewResponse(&pb.ParseCatalogResponse{CatalogId: "cat-1"}), nil
		}}
	})

	DescribeTable("asks ingestion to return an unstructured document only when the catalog will extract it, and forwards the mode",
		func(opt gateway.ServiceOption, mapping string, mode pb.LlmExtractionMode, stream bool, wantAllow bool) {
			opts := []gateway.ServiceOption{gateway.WithIngestionBackend(ingestion), gateway.WithCatalogBackend(cat)}
			if opt != nil {
				opts = append(opts, opt)
			}
			svc := newTestService(opts...)
			var err error
			if stream {
				_, err = gateway.ExportHandleStreamedDocument(svc, ctx, time.Now(),
					&pb.StreamDocumentMetadata{IngestionMapping: mapping, LlmExtractionMode: mode}, []byte("text"))
			} else {
				_, err = svc.SubmitDocument(ctx, connect.NewRequest(&pb.SubmitDocumentRequest{
					Source: &pb.SubmitDocumentRequest_Content{Content: []byte("text")}, IngestionMapping: mapping, LlmExtractionMode: mode,
				}))
			}

			Expect(err).NotTo(HaveOccurred())
			Expect(converted).To(HaveLen(1))
			Expect(converted[0].GetAllowUnstructured()).To(Equal(wantAllow))
			Expect(parsed).To(HaveLen(1))
			Expect(parsed[0].GetLlmExtractionMode()).To(Equal(mode))
		},
		Entry("extraction wired and enabled, default mode", enabled(nil), "", pb.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED, false, true),
		Entry("extraction wired and enabled, REEXTRACT", enabled(nil), "", pb.LlmExtractionMode_LLM_EXTRACTION_MODE_REEXTRACT, false, true),
		Entry("extraction wired and enabled, streamed", enabled(nil), "", pb.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED, true, true),
		Entry("the import refusing extraction", enabled(nil), "", pb.LlmExtractionMode_LLM_EXTRACTION_MODE_REFUSE, false, false),
		Entry("the import refusing extraction, streamed", enabled(nil), "", pb.LlmExtractionMode_LLM_EXTRACTION_MODE_REFUSE, true, false),
		Entry("a mapped import", enabled(nil), "some-mapping", pb.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED, false, false),
		Entry("extraction disabled for the caller's tenant",
			enabled(map[string]config.LLMExtractionOverride{"tenant-a": {Enabled: new(bool)}}), "", pb.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED, false, false),
		Entry("no extraction wired (as in the embedded daemon)", nil, "", pb.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED, false, false),
	)

	It("refuses an unknown llm_extraction_mode before converting anything", func() {
		svc := newTestService(gateway.WithIngestionBackend(ingestion), gateway.WithCatalogBackend(cat), enabled(nil))

		_, err := svc.SubmitDocument(ctx, connect.NewRequest(&pb.SubmitDocumentRequest{
			Source: &pb.SubmitDocumentRequest_Content{Content: []byte("text")}, LlmExtractionMode: pb.LlmExtractionMode(9),
		}))

		Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
		Expect(err).To(MatchError(ContainSubstring("llm_extraction_mode 9 is not one of")))
		Expect(converted).To(BeEmpty())
		Expect(parsed).To(BeEmpty())
	})

	It("returns the extraction report and records it in the ingest link", func() {
		report := &pb.LlmExtractionReport{
			Model: "m", PromptName: "structured-extract", PromptVersion: "2.0.0", RecipeHash: "r", PromptTemplateSha256: "t",
			ModelRevision: "rev-1", IngestionContentHash: "h", Chunks: 2, Calls: 3, Controls: 4, UnassignedElements: 1,
			ChunksWithoutControls: 1, Rejected: map[string]int32{"overlap": 2}, Reused: false, TimeoutRetries: 1,
			ObservedModels: []string{"m-v1"}, ObservedDeployments: []string{"dep-1"},
		}
		cat.parseFn = func(context.Context, *connect.Request[pb.ParseCatalogRequest]) (*connect.Response[pb.ParseCatalogResponse], error) {
			return connect.NewResponse(&pb.ParseCatalogResponse{CatalogId: "cat-1", IngestionStructureMethod: "none", LlmExtraction: report}), nil
		}
		kp, err := attestation.NewEphemeralKeyProvider()
		Expect(err).NotTo(HaveOccurred())
		gen, err := attestation.NewGenerator(kp)
		Expect(err).NotTo(HaveOccurred())
		store := &storagetest.Fake{}
		svc := newTestService(gateway.WithIngestionBackend(ingestion), gateway.WithCatalogBackend(cat), enabled(nil),
			gateway.WithAttestor(func(string) attestation.Generator { return gen }, store))

		resp, err := svc.SubmitDocument(ctx, connect.NewRequest(&pb.SubmitDocumentRequest{
			Source: &pb.SubmitDocumentRequest_Content{Content: []byte("text")},
		}))

		Expect(err).NotTo(HaveOccurred())
		Expect(proto.Equal(resp.Msg.GetLlmExtraction(), report)).To(BeTrue())
		link, err := gen.Verify(context.Background(), store.Objects()["attestation/ingest/documents/d-1/structured.json"])
		Expect(err).NotTo(HaveOccurred())
		Expect(link.ByProducts).To(HaveKeyWithValue("ingestion_structure_method", "none"))
		Expect(link.ByProducts).To(HaveKey("llm_extraction"))
		Expect(link.ByProducts["llm_extraction"]).To(And(
			HaveKeyWithValue("recipe_hash", "r"), HaveKeyWithValue("ingestion_content_hash", "h"),
			HaveKeyWithValue("prompt_name", "structured-extract"), HaveKeyWithValue("prompt_version", "2.0.0"),
			HaveKeyWithValue("prompt_template_sha256", "t"), HaveKeyWithValue("model", "m"), HaveKeyWithValue("model_revision", "rev-1"),
			HaveKeyWithValue("observed_models", ConsistOf("m-v1")), HaveKeyWithValue("observed_deployments", ConsistOf("dep-1")),
			HaveKeyWithValue("chunks", BeNumerically("==", 2)), HaveKeyWithValue("calls", BeNumerically("==", 3)),
			HaveKeyWithValue("timeout_retries", BeNumerically("==", 1)),
			HaveKeyWithValue("controls", BeNumerically("==", 4)), HaveKeyWithValue("unassigned_elements", BeNumerically("==", 1)),
			HaveKeyWithValue("chunks_without_controls", BeNumerically("==", 1)),
			HaveKeyWithValue("rejected", HaveKeyWithValue("overlap", BeNumerically("==", 2))),
			HaveKeyWithValue("reused", false),
		))
	})

	It("records no llm_extraction byproduct for an import the LLM did not structure", func() {
		kp, err := attestation.NewEphemeralKeyProvider()
		Expect(err).NotTo(HaveOccurred())
		gen, err := attestation.NewGenerator(kp)
		Expect(err).NotTo(HaveOccurred())
		store := &storagetest.Fake{}
		svc := newTestService(gateway.WithIngestionBackend(ingestion), gateway.WithCatalogBackend(cat), enabled(nil),
			gateway.WithAttestor(func(string) attestation.Generator { return gen }, store))

		resp, err := svc.SubmitDocument(ctx, connect.NewRequest(&pb.SubmitDocumentRequest{
			Source: &pb.SubmitDocumentRequest_Content{Content: []byte("text")},
		}))

		Expect(err).NotTo(HaveOccurred())
		Expect(resp.Msg.GetLlmExtraction()).To(BeNil())
		link, err := gen.Verify(context.Background(), store.Objects()["attestation/ingest/documents/d-1/structured.json"])
		Expect(err).NotTo(HaveOccurred())
		Expect(link.ByProducts).NotTo(HaveKey("llm_extraction"))
	})
})
