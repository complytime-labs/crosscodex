//go:build !integration

package catalog_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"connectrpc.com/connect"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	crosscodexv1 "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	"github.com/complytime-labs/crosscodex/internal/catalog"
	"github.com/complytime-labs/crosscodex/pkg/callersafe"
	"github.com/complytime-labs/crosscodex/pkg/config"
	"github.com/complytime-labs/crosscodex/pkg/llmclient"
	"github.com/complytime-labs/crosscodex/pkg/llmclient/llmclienttest"
	"github.com/complytime-labs/crosscodex/pkg/llmextract"
	"github.com/complytime-labs/crosscodex/pkg/oscal"
	"github.com/complytime-labs/crosscodex/pkg/prompt"
	"github.com/complytime-labs/crosscodex/pkg/prompt/prompttest"
	"github.com/complytime-labs/crosscodex/pkg/storage"
	"github.com/complytime-labs/crosscodex/pkg/storage/storagetest"
	"github.com/complytime-labs/crosscodex/pkg/telemetry/telemetrytest"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

// policyElements is a prose document: two requirements, each a heading line
// and a body, and a closing note that belongs to no requirement.
var policyElements = []map[string]any{
	{"element_id": "p-1", "content": "AC-1 Access policy"},
	{"element_id": "p-2", "content": "The organization shall define an access policy."},
	{"element_id": "p-3", "content": "AC-2 Account management"},
	{"element_id": "p-4", "content": "The organization shall manage accounts."},
	{"element_id": "p-5", "content": "This handbook is reviewed yearly."},
}

// unstructuredPolicy is ingestion 1.8 output for policyElements under
// structure_method none, titled title (nil for none).
func unstructuredPolicy(title any) []byte {
	els := make([]map[string]any, len(policyElements))
	for i, e := range policyElements {
		els[i] = map[string]any{"element_id": e["element_id"], "content": e["content"]}
	}
	return withMetadataKey(asUnstructured(ingestionDoc("1.8", els...), "1.8"), "title", title)
}

// twoControls is a model answer citing chunk elements e1..e4 of
// policyElements as two controls.
const twoControls = `[{"id":"AC-1","title":"Access policy","elements":["e1","e2"]},{"id":"AC-2","title":"Account management","elements":["e3","e4"]}]`

// oneControl is another answer to the same chunk: one control of four elements.
const oneControl = `[{"id":"AC-1","title":"Access","elements":["e1","e2","e3","e4"]}]`

func extractionReply(content string) *llmclient.CompletionResponse {
	return &llmclient.CompletionResponse{Model: "extract-model-v1", Deployment: "dep-1",
		Choices: []llmclient.CompletionChoice{{Message: llmclient.ChatMessage{Role: llmclient.RoleAssistant, Content: content}, FinishReason: "stop"}}}
}

// extractionPrompts fakes the prompt registry: structured-extract 2.0.0,
// rendered as a system message and a user message holding the document.
func extractionPrompts() *prompttest.Fake {
	return &prompttest.Fake{
		ResolveFunc: func(_ context.Context, name string) (*prompt.PromptSpec, error) {
			return &prompt.PromptSpec{Name: name, Version: "2.0.0",
				Templates: prompt.TemplateSet{System: "system", User: "${document}"}}, nil
		},
		RenderFunc: func(_ context.Context, name string, vars map[string]string) (*prompt.ResolvedPrompt, error) {
			user, err := prompt.SubstitutePlaceholders("${document}", vars)
			if err != nil {
				return nil, err
			}
			return &prompt.ResolvedPrompt{Name: name, Version: "2.0.0", Messages: []prompt.Message{
				{Role: prompt.RoleSystem, Content: "system"}, {Role: prompt.RoleUser, Content: user}}}, nil
		},
	}
}

// extractionSettings puts the whole policy document in one chunk.
func extractionSettings() config.LLMExtractionConfig {
	return config.LLMExtractionConfig{Enabled: true, Model: "extract-model", ChunkChars: 12000, MaxChunks: 16,
		MaxControlsPerChunk: 200, MaxTokens: 4096, Temperature: 0, MaxStored: 256, Concurrency: 2, Timeout: time.Minute}
}

var _ = Describe("ParseCatalog with unstructured ingestion output", func() {
	const (
		tenantA = "tenant-1"
		docID   = "documents/d-1/structured.json"
	)
	var (
		ms       *mockStore
		stg      *storagetest.Fake
		llm      *llmclienttest.Fake
		settings config.LLMExtractionConfig
		answer   string
	)

	BeforeEach(func() {
		ms = newMockStore()
		stg = &storagetest.Fake{}
		settings = extractionSettings()
		answer = twoControls
		llm = &llmclienttest.Fake{CompleteFunc: func(context.Context, *llmclient.CompletionRequest) (*llmclient.CompletionResponse, error) {
			return extractionReply(answer), nil
		}}
	})

	newService := func(store storage.Provider, opts ...catalog.ServiceOption) *catalog.Service {
		GinkgoHelper()
		ext, err := llmextract.New(llm, extractionPrompts())
		Expect(err).NotTo(HaveOccurred())
		return catalog.NewService(append([]catalog.ServiceOption{
			catalog.WithParser(oscal.NewParser("")), catalog.WithStore(ms), catalog.WithStorage(store),
			catalog.WithIngestionImport(true), catalog.WithControlExtractor(ext),
			catalog.WithLLMExtraction(settings, map[string]string{"extract-model": "rev-1"}),
		}, opts...)...)
	}
	// importAs stores data as docID in tenantID's storage and imports it.
	importAs := func(svc *catalog.Service, store storage.Provider, tenantID string, data []byte, name string, mode crosscodexv1.LlmExtractionMode) (*crosscodexv1.ParseCatalogResponse, error) {
		GinkgoHelper()
		ctx, err := tenant.WithTenant(context.Background(), tenantID)
		Expect(err).NotTo(HaveOccurred())
		Expect(store.Put(ctx, docID, bytes.NewReader(data))).To(Succeed())
		resp, err := svc.ParseCatalog(context.Background(), connect.NewRequest(&crosscodexv1.ParseCatalogRequest{
			TenantContext: &crosscodexv1.TenantContext{TenantId: tenantID}, DocumentId: docID,
			CatalogName: name, LlmExtractionMode: mode,
		}))
		if err != nil {
			return nil, err
		}
		return resp.Msg, nil
	}
	importDoc := func(svc *catalog.Service, mode crosscodexv1.LlmExtractionMode) (*crosscodexv1.ParseCatalogResponse, error) {
		GinkgoHelper()
		return importAs(svc, stg, tenantA, unstructuredPolicy("Policy Handbook"), "", mode)
	}
	extractionKeys := func(fake *storagetest.Fake) []string {
		var keys []string
		for k := range fake.Objects() {
			if strings.HasPrefix(k, "llm-extractions/") {
				keys = append(keys, k)
			}
		}
		return keys
	}

	It("imports the controls the model found, their text taken from the document, and reports how", func() {
		resp, err := importDoc(newService(stg), crosscodexv1.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED)

		Expect(err).NotTo(HaveOccurred())
		Expect(resp.IngestionStructureMethod).To(Equal("none"))
		meta, adaptErr := catalog.AdaptIngestionOutput(unstructuredPolicy("Policy Handbook"))
		Expect(adaptErr).To(MatchError(catalog.ErrUnstructuredIngestionOutput))
		r := resp.LlmExtraction
		Expect(r).NotTo(BeNil())
		Expect(r.Model).To(Equal("extract-model"))
		Expect(r.ModelRevision).To(Equal("rev-1"))
		Expect(r.PromptName).To(Equal("structured-extract"))
		Expect(r.PromptVersion).To(Equal("2.0.0"))
		Expect(r.PromptTemplateSha256).To(MatchRegexp(`^[0-9a-f]{64}$`))
		Expect(r.RecipeHash).To(MatchRegexp(`^[0-9a-f]{64}$`))
		Expect(llm.CompleteRequests()).To(HaveLen(1))
		Expect(llm.CompleteRequests()[0].JobID).To(Equal("import-" + r.RecipeHash))
		Expect(r.IngestionContentHash).To(Equal(meta.ContentHash))
		Expect(r.Chunks).To(Equal(int32(1)))
		Expect(r.Calls).To(Equal(int32(1)))
		Expect(r.Controls).To(Equal(int32(2)))
		Expect(r.UnassignedElements).To(Equal(int32(1)))
		Expect(r.Reused).To(BeFalse())
		Expect(r.ObservedModels).To(Equal([]string{"extract-model-v1"}))
		Expect(r.ObservedDeployments).To(Equal([]string{"dep-1"}))
		Expect(resp.IngestionConversionReport.ContentLoss).To(Equal(crosscodexv1.IngestionContentLoss_INGESTION_CONTENT_LOSS_REPORTED))

		cat := ms.catalogRecords[resp.CatalogId]
		Expect(cat).NotTo(BeNil())
		Expect(cat.Name).To(Equal("Policy Handbook"))
		Expect(cat.Format).To(Equal(catalog.FormatIngestion))
		Expect(cat.ExtractorName).To(Equal(catalog.LLMExtractorName))
		Expect(cat.ExtractorVersion).To(Equal("2.0.0"))
		Expect(cat.ContentHash).To(MatchRegexp(`^[0-9a-f]{64}$`))
		Expect(cat.ContentHash).NotTo(Equal(meta.ContentHash))
		statements := map[string]string{}
		for _, c := range ms.controlRecords {
			statements[c.Identifier] = c.Statement
		}
		Expect(statements).To(Equal(map[string]string{
			"AC-1": "AC-1 Access policy\nThe organization shall define an access policy.",
			"AC-2": "AC-2 Account management\nThe organization shall manage accounts.",
		}))
		Expect(extractionKeys(stg)).To(Equal([]string{"llm-extractions/" + r.RecipeHash + ".json"}))
	})

	It("reuses the stored extraction on re-import: no LLM call, the same catalog, reported as reused", func() {
		tp, err := telemetrytest.NewTestProvider()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(tp.Shutdown(context.Background())).To(Succeed()) })
		svc := newService(stg, catalog.WithMeter(tp.MeterProvider().Meter("test")))
		first, err := importDoc(svc, crosscodexv1.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED)
		Expect(err).NotTo(HaveOccurred())
		answer = oneControl

		again, err := importDoc(svc, crosscodexv1.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED)

		Expect(err).NotTo(HaveOccurred())
		Expect(llm.CompleteRequests()).To(HaveLen(1))
		Expect(again.CatalogId).To(Equal(first.CatalogId))
		Expect(again.LlmExtraction.Reused).To(BeTrue())
		Expect(again.LlmExtraction.Calls).To(BeZero())
		Expect(again.LlmExtraction.Controls).To(Equal(int32(2)))
		Expect(again.LlmExtraction.RecipeHash).To(Equal(first.LlmExtraction.RecipeHash))
		Expect(structuredOutcomes(tp)).To(Equal(map[outcome]int64{{"llm_extract", "structured"}: 1, {"llm_extract", "reused"}: 1}))
	})

	It("extracts again under REEXTRACT, replacing the stored extraction, and a different answer is a different catalog", func() {
		svc := newService(stg)
		first, err := importDoc(svc, crosscodexv1.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED)
		Expect(err).NotTo(HaveOccurred())
		answer = oneControl

		second, err := importDoc(svc, crosscodexv1.LlmExtractionMode_LLM_EXTRACTION_MODE_REEXTRACT)

		Expect(err).NotTo(HaveOccurred())
		Expect(llm.CompleteRequests()).To(HaveLen(2))
		Expect(second.LlmExtraction.Reused).To(BeFalse())
		Expect(second.LlmExtraction.Controls).To(Equal(int32(1)))
		Expect(second.LlmExtraction.RecipeHash).To(Equal(first.LlmExtraction.RecipeHash))
		Expect(second.CatalogId).NotTo(Equal(first.CatalogId))
		Expect(extractionKeys(stg)).To(HaveLen(1))

		third, err := importDoc(svc, crosscodexv1.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED)
		Expect(err).NotTo(HaveOccurred())
		Expect(third.LlmExtraction.Reused).To(BeTrue())
		Expect(third.CatalogId).To(Equal(second.CatalogId))
	})

	DescribeTable("refuses before any LLM call, storing nothing",
		func(prepare func(), useService func() *catalog.Service, data func() []byte, name string, mode crosscodexv1.LlmExtractionMode,
			wantCode connect.Code, wantResult string, want ...string) {
			prepare()
			tp, err := telemetrytest.NewTestProvider()
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { Expect(tp.Shutdown(context.Background())).To(Succeed()) })
			svc := useService()
			if svc == nil {
				svc = newService(stg, catalog.WithMeter(tp.MeterProvider().Meter("test")))
			}
			before := len(stg.Objects())

			_, err = importAs(svc, stg, tenantA, data(), name, mode)

			Expect(connect.CodeOf(err)).To(Equal(wantCode))
			for _, w := range want {
				Expect(err).To(MatchError(ContainSubstring(w)))
			}
			Expect(err).To(MatchError(ContainSubstring("Nothing was stored")))
			Expect(err.Error()).NotTo(ContainSubstring("organization shall"))
			Expect(llm.CompleteRequests()).To(BeEmpty())
			Expect(ms.catalogRecords).To(BeEmpty())
			Expect(ms.controlRecords).To(BeEmpty())
			Expect(extractionKeys(stg)).To(BeEmpty())
			Expect(stg.Objects()).To(HaveLen(before + 1)) // only the converted document
			if wantResult != "" {
				Expect(structuredOutcomes(tp)).To(Equal(map[outcome]int64{{"llm_extract", wantResult}: 1}))
			}
		},
		Entry("extraction disabled for the tenant",
			func() {
				off := false
				settings.TenantOverrides = map[string]config.LLMExtractionOverride{tenantA: {Enabled: &off}}
			}, func() *catalog.Service { return nil }, func() []byte { return unstructuredPolicy("Policy Handbook") }, "",
			crosscodexv1.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED,
			connect.CodeFailedPrecondition, "disabled", "catalog.llm_extraction.enabled is false", "--mapping"),
		Entry("the import refusing extraction",
			func() {}, func() *catalog.Service { return nil }, func() []byte { return unstructuredPolicy("Policy Handbook") }, "",
			crosscodexv1.LlmExtractionMode_LLM_EXTRACTION_MODE_REFUSE,
			connect.CodeFailedPrecondition, "refused", "--no-llm-extraction", "--mapping"),
		Entry("no extractor wired",
			func() {}, func() *catalog.Service {
				return catalog.NewService(catalog.WithParser(oscal.NewParser("")), catalog.WithStore(ms), catalog.WithStorage(stg),
					catalog.WithIngestionImport(true), catalog.WithLLMExtraction(extractionSettings(), nil))
			}, func() []byte { return unstructuredPolicy("Policy Handbook") }, "",
			crosscodexv1.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED,
			connect.CodeFailedPrecondition, "", "no LLM client", "--mapping"),
		Entry("a document with no title imported without a name",
			func() {}, func() *catalog.Service { return nil }, func() []byte { return unstructuredPolicy(nil) }, "",
			crosscodexv1.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED,
			connect.CodeInvalidArgument, "unnamed", "--name"),
		Entry("a document over max_chunks",
			func() { settings.ChunkChars, settings.MaxChunks = 40, 2 }, func() *catalog.Service { return nil },
			func() []byte { return unstructuredPolicy("Policy Handbook") }, "",
			crosscodexv1.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED,
			connect.CodeInvalidArgument, "too_many_chunks",
			"needs 5 LLM extraction calls (one per chunk of catalog.llm_extraction.chunk_chars=40), over catalog.llm_extraction.max_chunks=2", "Split the document"),
	)

	It("refuses an unknown llm_extraction_mode before reading the document", func() {
		_, err := importDoc(newService(stg), crosscodexv1.LlmExtractionMode(7))

		Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
		Expect(err).To(MatchError(ContainSubstring("llm_extraction_mode 7 is not one of")))
		Expect(llm.CompleteRequests()).To(BeEmpty())
		Expect(ms.catalogRecords).To(BeEmpty())
	})

	DescribeTable("stores nothing when the extraction fails",
		func(setup func(), wantCode connect.Code, wantResult string, want ...string) {
			setup()
			tp, err := telemetrytest.NewTestProvider()
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { Expect(tp.Shutdown(context.Background())).To(Succeed()) })

			_, err = importDoc(newService(stg, catalog.WithMeter(tp.MeterProvider().Meter("test"))), crosscodexv1.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED)

			Expect(connect.CodeOf(err)).To(Equal(wantCode))
			for _, w := range want {
				Expect(err).To(MatchError(ContainSubstring(w)))
			}
			Expect(err.Error()).NotTo(ContainSubstring("organization shall"))
			Expect(ms.catalogRecords).To(BeEmpty())
			Expect(ms.controlRecords).To(BeEmpty())
			Expect(extractionKeys(stg)).To(BeEmpty())
			Expect(structuredOutcomes(tp)).To(Equal(map[outcome]int64{{"llm_extract", wantResult}: 1}))
		},
		Entry("a malformed answer, twice", func() { answer = "The organization shall define an access policy." },
			connect.CodeInternal, "malformed", "the model twice answered", "Nothing was stored", "Retry the import"),
		Entry("an answer with no controls", func() { answer = "[]" },
			connect.CodeInvalidArgument, "no_controls", "no controls could be extracted from document", "Nothing was stored", "--mapping"),
		Entry("catalog.llm_extraction.timeout elapsing", func() {
			settings.Timeout = 50 * time.Millisecond
			llm.CompleteFunc = func(ctx context.Context, _ *llmclient.CompletionRequest) (*llmclient.CompletionResponse, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			}
		}, connect.CodeDeadlineExceeded, "timeout", "catalog.llm_extraction.timeout", "Nothing was stored"),
		Entry("one LLM call outlasting llm.timeout", func() {
			llm.CompleteFunc = func(context.Context, *llmclient.CompletionRequest) (*llmclient.CompletionResponse, error) {
				return nil, fmt.Errorf("LLM gateway request timed out: %w", llmclient.ErrTimeout)
			}
		}, connect.CodeUnavailable, "call_timeout", "llm.timeout", "Nothing was stored", "catalog.llm_extraction.concurrency"),
	)

	// The gateway withholds the text of these codes (CWE-209), so the advice
	// reaches the import user only as a vouched message, which must not carry
	// the cause, the model's answer, or the document's storage key (an import
	// that failed never gave the caller one).
	DescribeTable("vouches for advice the import user can act on, built without the cause or the document's storage key",
		func(setup func(), wantCode connect.Code, want ...string) {
			setup()
			_, err := importDoc(newService(stg), crosscodexv1.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED)

			Expect(connect.CodeOf(err)).To(Equal(wantCode))
			msg, ok := callersafe.Message(err)
			Expect(ok).To(BeTrue(), "the error must carry a vouched message: %v", err)
			for _, w := range want {
				Expect(msg).To(ContainSubstring(w))
			}
			for _, leak := range []string{docID, "d-1", "litellm", "organization shall", "chunk 1", "50ms"} {
				Expect(msg).NotTo(ContainSubstring(leak))
			}
			Expect(extractionKeys(stg)).To(BeEmpty())
		},
		Entry("a malformed answer, twice", func() { answer = "The organization shall define an access policy." },
			connect.CodeInternal, "the model twice answered", "Nothing was stored", "Retry the import", "--mapping <id>", "catalog.llm_extraction.model"),
		Entry("catalog.llm_extraction.timeout elapsing", func() {
			settings.Timeout = 50 * time.Millisecond
			llm.CompleteFunc = func(ctx context.Context, _ *llmclient.CompletionRequest) (*llmclient.CompletionResponse, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			}
		}, connect.CodeDeadlineExceeded, "did not finish within catalog.llm_extraction.timeout", "Nothing was stored", "Retry the import later",
			"split the document", "raise catalog.llm_extraction.timeout"),
		Entry("one LLM call outlasting llm.timeout", func() {
			llm.CompleteFunc = func(context.Context, *llmclient.CompletionRequest) (*llmclient.CompletionResponse, error) {
				return nil, fmt.Errorf(`LLM gateway request timed out: %w: Post "https://litellm:4443/v1/chat/completions": context deadline exceeded`, llmclient.ErrTimeout)
			}
		}, connect.CodeUnavailable, "did not answer one of the document's extraction calls within llm.timeout", "busy", "Nothing was stored", "Retry the import later",
			"raise llm.timeout", "catalog.llm_extraction.timeout_retries", "catalog.llm_extraction.chunk_chars", "catalog.llm_extraction.concurrency"),
	)

	It("vouches for advice when the request's own deadline ends the extraction", func() {
		llm.CompleteFunc = func(ctx context.Context, _ *llmclient.CompletionRequest) (*llmclient.CompletionResponse, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		tenantCtx, err := tenant.WithTenant(context.Background(), tenantA)
		Expect(err).NotTo(HaveOccurred())
		Expect(stg.Put(tenantCtx, docID, bytes.NewReader(unstructuredPolicy("Policy Handbook")))).To(Succeed())
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()

		_, err = newService(stg).ParseCatalog(ctx, connect.NewRequest(&crosscodexv1.ParseCatalogRequest{
			TenantContext: &crosscodexv1.TenantContext{TenantId: tenantA}, DocumentId: docID,
		}))

		Expect(connect.CodeOf(err)).To(Equal(connect.CodeDeadlineExceeded))
		msg, ok := callersafe.Message(err)
		Expect(ok).To(BeTrue(), "the error must carry a vouched message: %v", err)
		Expect(msg).To(ContainSubstring("the request's deadline passed"))
		Expect(msg).To(ContainSubstring("Nothing was stored"))
		Expect(msg).NotTo(ContainSubstring(docID))
		Expect(extractionKeys(stg)).To(BeEmpty())
	})

	It("makes two calls for a malformed answer, then stores nothing", func() {
		answer = "not json"

		_, err := importDoc(newService(stg), crosscodexv1.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED)

		Expect(err).To(HaveOccurred())
		Expect(llm.CompleteRequests()).To(HaveLen(2))
	})

	It("re-sends a timed-out call under catalog.llm_extraction.timeout_retries and reports it, then reuses with none", func() {
		settings.TimeoutRetries = 1
		timedOut := false
		llm.CompleteFunc = func(context.Context, *llmclient.CompletionRequest) (*llmclient.CompletionResponse, error) {
			if !timedOut {
				timedOut = true
				return nil, fmt.Errorf("LLM gateway request timed out: %w", llmclient.ErrTimeout)
			}
			return extractionReply(answer), nil
		}
		svc := newService(stg)

		first, err := importDoc(svc, crosscodexv1.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED)
		Expect(err).NotTo(HaveOccurred())
		Expect(first.LlmExtraction.GetCalls()).To(Equal(int32(2)))
		Expect(first.LlmExtraction.GetTimeoutRetries()).To(Equal(int32(1)))

		again, err := importDoc(svc, crosscodexv1.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED)
		Expect(err).NotTo(HaveOccurred())
		Expect(again.LlmExtraction.GetReused()).To(BeTrue())
		Expect(again.LlmExtraction.GetCalls()).To(BeZero())
		Expect(again.LlmExtraction.GetTimeoutRetries()).To(BeZero())
		Expect(again.LlmExtraction.GetRecipeHash()).To(Equal(first.LlmExtraction.GetRecipeHash()))
	})

	It("does not re-send a timed-out call when catalog.llm_extraction.timeout_retries is 0", func() {
		llm.CompleteFunc = func(context.Context, *llmclient.CompletionRequest) (*llmclient.CompletionResponse, error) {
			return nil, fmt.Errorf("LLM gateway request timed out: %w", llmclient.ErrTimeout)
		}

		_, err := importDoc(newService(stg), crosscodexv1.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED)

		Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnavailable))
		Expect(llm.CompleteRequests()).To(HaveLen(1))
		Expect(extractionKeys(stg)).To(BeEmpty())
	})

	DescribeTable("does not reuse a stored extraction it cannot trust, extracting again and replacing it",
		func(tamper func(stored []byte) []byte) {
			svc := newService(stg)
			first, err := importDoc(svc, crosscodexv1.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED)
			Expect(err).NotTo(HaveOccurred())
			key := "llm-extractions/" + first.LlmExtraction.RecipeHash + ".json"
			ctx, err := tenant.WithTenant(context.Background(), tenantA)
			Expect(err).NotTo(HaveOccurred())
			Expect(stg.Put(ctx, key, bytes.NewReader(tamper(stg.Objects()[key])))).To(Succeed())

			again, err := importDoc(svc, crosscodexv1.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED)

			Expect(err).NotTo(HaveOccurred())
			Expect(again.LlmExtraction.Reused).To(BeFalse())
			Expect(llm.CompleteRequests()).To(HaveLen(2))
			Expect(again.CatalogId).To(Equal(first.CatalogId))
			Expect(catalog.ExportDecodeExtractionRecord(stg.Objects()[key], first.LlmExtraction.RecipeHash, mustElements())).To(Succeed())
		},
		Entry("not JSON", func([]byte) []byte { return []byte("not json") }),
		Entry("an unknown field", func(b []byte) []byte { return append(b[:len(b)-1], []byte(`,"extra":1}`)...) }),
		Entry("data after the record", func(b []byte) []byte { return append(b, []byte(` {}`)...) }),
		Entry("another recipe", func(b []byte) []byte { return rewriteRecord(b, "recipe_hash", strings.Repeat("0", 64)) }),
		Entry("items that do not match their digest", func(b []byte) []byte {
			return bytes.Replace(b, []byte("manage accounts"), []byte("delete accounts"), 1)
		}),
		Entry("text that is not the cited elements', digest resealed", func(b []byte) []byte {
			sealed, err := catalog.ExportSealExtractionRecord(bytes.Replace(b, []byte("manage accounts"), []byte("delete accounts"), 1))
			Expect(err).NotTo(HaveOccurred())
			return sealed
		}),
		Entry("another model", func(b []byte) []byte { return rewriteRecord(b, "model", "other-model") }),
		Entry("another model revision", func(b []byte) []byte { return rewriteRecord(b, "model_revision", "rev-9") }),
		Entry("another prompt version", func(b []byte) []byte { return rewriteRecord(b, "prompt_version", "9.9.9") }),
		Entry("another prompt template", func(b []byte) []byte { return rewriteRecord(b, "prompt_template_sha256", strings.Repeat("1", 64)) }),
		Entry("another converted document", func(b []byte) []byte { return rewriteRecord(b, "ingestion_content_hash", strings.Repeat("2", 64)) }),
		Entry("another chunk size", func(b []byte) []byte { return rewriteRecord(b, "chunk_chars", 99) }),
		Entry("an unassigned count its items do not give", func(b []byte) []byte { return rewriteReport(b, "unassigned_elements", 0) }),
		Entry("a chunk count the document does not give", func(b []byte) []byte { return rewriteReport(b, "chunks", 7) }),
		Entry("fewer calls than chunks", func(b []byte) []byte { return rewriteReport(b, "calls", 0) }),
		Entry("more chunks without controls than chunks", func(b []byte) []byte { return rewriteReport(b, "chunks_without_controls", 2) }),
		Entry("an unknown rejection reason", func(b []byte) []byte { return rewriteReport(b, "rejected", map[string]int{"bogus": 1}) }),
		Entry("an observed model with a control character", func(b []byte) []byte {
			return rewriteRecord(b, "observed", []map[string]string{{"model": "m\x1b[31m", "deployment": ""}})
		}),
		Entry("an ID the document does not print, resealed", func(b []byte) []byte {
			return rewriteItems(b, func(items []map[string]any) { items[0]["id"] = "INJECT-1" })
		}),
		Entry("an uncleaned title, resealed", func(b []byte) []byte {
			return rewriteItems(b, func(items []map[string]any) { items[0]["title"] = "Access\x1b[31m policy" })
		}),
		Entry("an item citing elements another item claims, resealed", func(b []byte) []byte {
			return rewriteItems(b, func(items []map[string]any) { items[1]["refs"], items[1]["text"] = items[0]["refs"], items[0]["text"] })
		}),
	)

	It("reuses an extraction whose model listed the controls out of document order", func() {
		answer = `[{"id":"AC-2","title":"Account management","elements":["e3","e4"]},{"id":"AC-1","title":"Access policy","elements":["e1","e2"]}]`
		svc := newService(stg)
		first, err := importDoc(svc, crosscodexv1.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED)
		Expect(err).NotTo(HaveOccurred())

		again, err := importDoc(svc, crosscodexv1.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED)

		Expect(err).NotTo(HaveOccurred())
		Expect(again.LlmExtraction.Reused).To(BeTrue())
		Expect(llm.CompleteRequests()).To(HaveLen(1))
		Expect(again.CatalogId).To(Equal(first.CatalogId))
	})

	It("keeps each tenant's extraction to itself: tenant B extracts again rather than reuse tenant A's", func() {
		stores := map[string]*storagetest.Fake{}
		router := storage.NewTenantRouter(func(tenantID string) (storage.Provider, error) {
			stores[tenantID] = &storagetest.Fake{}
			return stores[tenantID], nil
		})
		svc := newService(router)
		a, err := importAs(svc, router, tenantA, unstructuredPolicy("Policy Handbook"), "", crosscodexv1.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED)
		Expect(err).NotTo(HaveOccurred())
		storedA := stores[tenantA].Objects()

		b, err := importAs(svc, router, "tenant-2", unstructuredPolicy("Policy Handbook"), "", crosscodexv1.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED)

		Expect(err).NotTo(HaveOccurred())
		Expect(b.LlmExtraction.Reused).To(BeFalse())
		Expect(llm.CompleteRequests()).To(HaveLen(2))
		Expect(b.LlmExtraction.RecipeHash).To(Equal(a.LlmExtraction.RecipeHash))
		Expect(extractionKeys(stores["tenant-2"])).To(HaveLen(1))
		Expect(stores[tenantA].Objects()).To(Equal(storedA))
		for _, req := range llm.CompleteRequests() {
			Expect([]string{tenantA, "tenant-2"}).To(ContainElement(req.TenantID))
		}
	})
	Describe("retention: at most max_stored records per tenant, the oldest evicted first", func() {
		var (
			tp      *telemetrytest.TestProvider
			logs    *bytes.Buffer
			tick    int64
			advance int64
		)
		BeforeEach(func() {
			var err error
			tp, err = telemetrytest.NewTestProvider()
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { Expect(tp.Shutdown(context.Background())).To(Succeed()) })
			logs = &bytes.Buffer{}
			tick, advance = 1_000_000, 10
			stg.Clock = func() time.Time { tick += advance; return time.Unix(tick, 0) }
		})
		limited := func(maxStored int, store storage.Provider) *catalog.Service {
			GinkgoHelper()
			settings.MaxStored = maxStored
			return newService(store, catalog.WithMeter(tp.MeterProvider().Meter("test")),
				catalog.WithLogger(slog.New(slog.NewJSONHandler(logs, nil))))
		}
		doc := func(svc *catalog.Service, n int, mode crosscodexv1.LlmExtractionMode) *crosscodexv1.ParseCatalogResponse {
			GinkgoHelper()
			resp, err := importAs(svc, stg, tenantA, unstructuredNote(fmt.Sprintf("Handbook %d", n), fmt.Sprintf("Note %d.", n)), "", mode)
			Expect(err).NotTo(HaveOccurred())
			return resp
		}
		const unspecified = crosscodexv1.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED
		keyOf := func(resp *crosscodexv1.ParseCatalogResponse) string {
			return "llm-extractions/" + resp.LlmExtraction.RecipeHash + ".json"
		}
		warnings := func() []map[string]any {
			var out []map[string]any
			for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
				var rec map[string]any
				Expect(json.Unmarshal([]byte(line), &rec)).To(Succeed())
				if rec["level"] == "WARN" {
					out = append(out, rec)
				}
			}
			return out
		}

		It("evicts the oldest record past the limit, keeps its catalog, and extracts that document again on re-import", func() {
			svc := limited(2, stg)
			one, two, three := doc(svc, 1, unspecified), doc(svc, 2, unspecified), doc(svc, 3, unspecified)

			Expect(stg.Objects()).NotTo(HaveKey(keyOf(one)))
			Expect(stg.Objects()).To(HaveKey(keyOf(two)))
			Expect(stg.Objects()).To(HaveKey(keyOf(three)))
			Expect(extractionKeys(stg)).To(HaveLen(2))
			Expect(ms.catalogRecords).To(HaveKey(one.CatalogId))
			Expect(ms.controlRecords).To(HaveLen(6))
			Expect(evictionOutcomes(tp)).To(Equal(map[string]int64{"evicted": 1}))
			Expect(warnings()).To(BeEmpty())

			again := doc(svc, 1, unspecified)

			Expect(again.LlmExtraction.Reused).To(BeFalse())
			Expect(llm.CompleteRequests()).To(HaveLen(4))
			Expect(stg.Objects()).To(HaveKey(keyOf(one)))
			Expect(extractionKeys(stg)).To(HaveLen(2))
		})

		It("logs one INFO line per eviction pass that evicted, with the tenant, the count and the limit, and none otherwise", func() {
			infos := func() []map[string]any {
				var out []map[string]any
				for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
					var rec map[string]any
					Expect(json.Unmarshal([]byte(line), &rec)).To(Succeed())
					if rec["level"] == "INFO" && strings.Contains(fmt.Sprint(rec["msg"]), "evicted") {
						out = append(out, rec)
					}
				}
				return out
			}
			svc := limited(2, stg)
			doc(svc, 1, unspecified)
			doc(svc, 2, unspecified)
			Expect(infos()).To(BeEmpty(), "nothing evicted yet")

			doc(svc, 3, unspecified)

			Expect(infos()).To(HaveLen(1))
			rec := infos()[0]
			Expect(rec["tenant"]).To(Equal(tenantA))
			Expect(rec["evicted"]).To(BeEquivalentTo(1))
			Expect(rec["max_stored"]).To(BeEquivalentTo(2))
			Expect(rec["msg"]).To(ContainSubstring("catalog.llm_extraction.max_stored"))
			Expect(logs.String()).NotTo(ContainSubstring("organization shall"))
			Expect(logs.String()).NotTo(ContainSubstring("Handbook"))

			doc(limited(2, stg), 3, unspecified)
			Expect(infos()).To(HaveLen(1), "a reused record evicts nothing, so logs nothing")
		})

		It("breaks a LastModified tie by key: of equal records the smaller key goes first", func() {
			advance = 0
			svc := limited(2, stg)
			one, two := doc(svc, 1, unspecified), doc(svc, 2, unspecified)
			three := doc(svc, 3, unspecified)

			older := min(keyOf(one), keyOf(two))
			newer := max(keyOf(one), keyOf(two))
			Expect(stg.Objects()).NotTo(HaveKey(older))
			Expect(stg.Objects()).To(HaveKey(newer))
			Expect(stg.Objects()).To(HaveKey(keyOf(three)))
		})

		It("never evicts the record just written, even when its timestamp is the oldest", func() {
			advance = -10
			svc := limited(1, stg)
			one := doc(svc, 1, unspecified)
			two := doc(svc, 2, unspecified)

			Expect(extractionKeys(stg)).To(Equal([]string{keyOf(two)}))
			Expect(stg.Objects()).NotTo(HaveKey(keyOf(one)))
		})

		It("evicts after a REEXTRACT too, keeping the record it rewrote", func() {
			one, two := doc(limited(2, stg), 1, unspecified), doc(limited(2, stg), 2, unspecified)
			Expect(extractionKeys(stg)).To(HaveLen(2))

			again := doc(limited(1, stg), 2, crosscodexv1.LlmExtractionMode_LLM_EXTRACTION_MODE_REEXTRACT)

			Expect(again.LlmExtraction.RecipeHash).To(Equal(two.LlmExtraction.RecipeHash))
			Expect(extractionKeys(stg)).To(Equal([]string{keyOf(two)}))
			Expect(stg.Objects()).NotTo(HaveKey(keyOf(one)))
		})

		It("is FIFO, not LRU: reusing a record neither evicts nor refreshes it", func() {
			svc := limited(2, stg)
			one, two := doc(svc, 1, unspecified), doc(svc, 2, unspecified)

			reused := doc(limited(1, stg), 1, unspecified)

			Expect(reused.LlmExtraction.Reused).To(BeTrue())
			Expect(extractionKeys(stg)).To(ConsistOf(keyOf(one), keyOf(two)))
			Expect(evictionOutcomes(tp)).To(BeEmpty())

			three := doc(svc, 3, unspecified)

			Expect(stg.Objects()).NotTo(HaveKey(keyOf(one)))
			Expect(extractionKeys(stg)).To(ConsistOf(keyOf(two), keyOf(three)))
		})

		It("neither deletes nor counts objects under the prefix that are not extraction records", func() {
			ctx, err := tenant.WithTenant(context.Background(), tenantA)
			Expect(err).NotTo(HaveOccurred())
			foreign := []string{
				"llm-extractions/notes.txt", "llm-extractions/" + strings.Repeat("A", 64) + ".json",
				"llm-extractions/" + strings.Repeat("a", 63) + ".json", "llm-extractions/sub/" + strings.Repeat("a", 64) + ".json",
			}
			for _, k := range foreign {
				Expect(stg.Put(ctx, k, strings.NewReader("keep"))).To(Succeed())
			}
			svc := limited(2, stg)
			one, two := doc(svc, 1, unspecified), doc(svc, 2, unspecified)

			Expect(evictionOutcomes(tp)).To(BeEmpty())
			doc(svc, 3, unspecified)

			Expect(stg.Objects()).NotTo(HaveKey(keyOf(one)))
			Expect(stg.Objects()).To(HaveKey(keyOf(two)))
			for _, k := range foreign {
				Expect(stg.Objects()).To(HaveKeyWithValue(k, []byte("keep")))
			}
			Expect(evictionOutcomes(tp)).To(Equal(map[string]int64{"evicted": 1}))
		})

		It("still succeeds when listing fails: record and catalog stored, one warning, the error counted", func() {
			stg.ListFunc = func(context.Context, string) ([]storage.ObjectMetadata, error) {
				return nil, fmt.Errorf("list is down")
			}
			svc := limited(1, stg)
			doc(svc, 1, unspecified)

			two := doc(svc, 2, unspecified)

			Expect(stg.Objects()).To(HaveKey(keyOf(two)))
			Expect(ms.catalogRecords).To(HaveKey(two.CatalogId))
			Expect(evictionOutcomes(tp)).To(Equal(map[string]int64{"error": 2}))
			Expect(warnings()).To(HaveLen(2))
			w := warnings()[1]
			Expect(w["tenant"]).To(Equal(tenantA))
			Expect(fmt.Sprint(w["error"])).To(ContainSubstring("list is down"))
			Expect(logs.String()).NotTo(ContainSubstring("organization shall"))
		})

		It("still succeeds when a delete fails: nothing is lost, one warning per import, the error counted", func() {
			svc := limited(2, stg)
			one, two := doc(svc, 1, unspecified), doc(svc, 2, unspecified)
			stg.DeleteFunc = func(context.Context, string) error { return fmt.Errorf("delete is denied") }

			three := doc(svc, 3, unspecified)

			Expect(extractionKeys(stg)).To(ConsistOf(keyOf(one), keyOf(two), keyOf(three)))
			Expect(ms.catalogRecords).To(HaveKey(three.CatalogId))
			Expect(evictionOutcomes(tp)).To(Equal(map[string]int64{"error": 1}))
			Expect(warnings()).To(HaveLen(1))
			Expect(fmt.Sprint(warnings()[0]["error"])).To(ContainSubstring("delete is denied"))
			Expect(warnings()[0]["tenant"]).To(Equal(tenantA))
		})

		It("never lets one tenant's imports evict another tenant's records", func() {
			stores := map[string]*storagetest.Fake{}
			router := storage.NewTenantRouter(func(tenantID string) (storage.Provider, error) {
				stores[tenantID] = &storagetest.Fake{Clock: stg.Clock}
				return stores[tenantID], nil
			})
			svc := limited(1, router)
			note := func(n int) []byte { return unstructuredNote("Handbook", fmt.Sprintf("Note %d.", n)) }
			a, err := importAs(svc, router, tenantA, note(1), "", unspecified)
			Expect(err).NotTo(HaveOccurred())
			storedA := stores[tenantA].Objects()

			_, err = importAs(svc, router, "tenant-2", note(1), "", unspecified)
			Expect(err).NotTo(HaveOccurred())
			b, err := importAs(svc, router, "tenant-2", note(2), "", unspecified)
			Expect(err).NotTo(HaveOccurred())

			Expect(stores["tenant-2"].Objects()).To(HaveKey(keyOf(b)))
			Expect(stores["tenant-2"].Objects()).NotTo(HaveKey(keyOf(a)))
			Expect(extractionKeys(stores["tenant-2"])).To(HaveLen(1))
			Expect(stores[tenantA].Objects()).To(Equal(storedA))
		})
	})
})

// unstructuredNote is unstructuredPolicy with its closing note replaced, so
// each note makes a different document, and so a different recipe hash.
func unstructuredNote(title, note string) []byte {
	els := make([]map[string]any, len(policyElements))
	for i, e := range policyElements {
		els[i] = map[string]any{"element_id": e["element_id"], "content": e["content"]}
	}
	els[len(els)-1]["content"] = note
	return withMetadataKey(asUnstructured(ingestionDoc("1.8", els...), "1.8"), "title", title)
}

// evictionOutcomes sums crosscodex.catalog.llm_extraction.evicted.total by result.
func evictionOutcomes(tp *telemetrytest.TestProvider) map[string]int64 {
	GinkgoHelper()
	out := map[string]int64{}
	m := telemetrytest.FindMetric(tp.GetMetrics(), "crosscodex.catalog.llm_extraction.evicted.total")
	if m == nil {
		return out
	}
	sum, ok := m.Data.(metricdata.Sum[int64])
	Expect(ok).To(BeTrue())
	for _, dp := range sum.DataPoints {
		result, _ := dp.Attributes.Value("result")
		out[result.AsString()] += dp.Value
	}
	return out
}

// mustElements is policyElements as the adapter returns them.
func mustElements() []llmextract.Element {
	meta, err := catalog.AdaptIngestionOutput(unstructuredPolicy("Policy Handbook"))
	Expect(err).To(MatchError(catalog.ErrUnstructuredIngestionOutput))
	return meta.Elements
}

// rewriteReport sets one key of a stored record's report.
func rewriteReport(data []byte, key string, value any) []byte {
	var rec map[string]any
	Expect(json.Unmarshal(data, &rec)).To(Succeed())
	rec["report"].(map[string]any)[key] = value
	out, err := json.Marshal(rec)
	Expect(err).NotTo(HaveOccurred())
	return out
}

// rewriteItems changes a stored record's items with edit, then reseals its
// items digest, so only the checks beyond the digest can catch the change.
func rewriteItems(data []byte, edit func(items []map[string]any)) []byte {
	var rec map[string]any
	Expect(json.Unmarshal(data, &rec)).To(Succeed())
	raw := rec["items"].([]any)
	items := make([]map[string]any, len(raw))
	for i, it := range raw {
		items[i] = it.(map[string]any)
	}
	edit(items)
	out, err := json.Marshal(rec)
	Expect(err).NotTo(HaveOccurred())
	sealed, err := catalog.ExportSealExtractionRecord(out)
	Expect(err).NotTo(HaveOccurred())
	return sealed
}

// rewriteRecord sets one top-level key of a stored record.
func rewriteRecord(data []byte, key string, value any) []byte {
	var rec map[string]any
	Expect(json.Unmarshal(data, &rec)).To(Succeed())
	rec[key] = value
	out, err := json.Marshal(rec)
	Expect(err).NotTo(HaveOccurred())
	return out
}
