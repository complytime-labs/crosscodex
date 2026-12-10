//go:build !integration

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	pb "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	"github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1/crosscodexv1connect"
	"github.com/complytime-labs/crosscodex/internal/catalog"
	"github.com/complytime-labs/crosscodex/internal/gateway"
	"github.com/complytime-labs/crosscodex/internal/gateway/backend"
	"github.com/complytime-labs/crosscodex/pkg/authn"
	"github.com/complytime-labs/crosscodex/pkg/config"
	"github.com/complytime-labs/crosscodex/pkg/llmclient"
	"github.com/complytime-labs/crosscodex/pkg/llmclient/llmclienttest"
	"github.com/complytime-labs/crosscodex/pkg/llmextract"
	"github.com/complytime-labs/crosscodex/pkg/oscal"
	"github.com/complytime-labs/crosscodex/pkg/prompt"
	"github.com/complytime-labs/crosscodex/pkg/prompt/prompttest"
	"github.com/complytime-labs/crosscodex/pkg/storage"
	"github.com/complytime-labs/crosscodex/pkg/storage/storagetest"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

// unstructuredIngestion stands in for crosscodex-ingestion 1.8. It finds no
// structure in any document: with allow_unstructured it stores the document's
// lines as schema 1.8 output under structure_method none (titled by its first
// line unless that line is "untitled") in the calling tenant's store, and
// without it fails the conversion with reason no_structure, as the real
// service does.
type unstructuredIngestion struct {
	crosscodexv1connect.UnimplementedIngestionServiceHandler

	stores func(tenantID string) *storagetest.Fake

	mu       sync.Mutex
	docs     map[string]*pb.Document
	requests []*pb.ConvertDocumentRequest
}

func (f *unstructuredIngestion) ConvertDocument(_ context.Context, req *connect.Request[pb.ConvertDocumentRequest]) (*connect.Response[pb.ConvertDocumentResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req.Msg)
	tenantID := req.Msg.GetTenantContext().GetTenantId()
	id := fmt.Sprintf("d-%d", len(f.requests))
	if !req.Msg.GetAllowUnstructured() {
		f.docs[id] = &pb.Document{ConversionStatus: pb.JobStatus_JOB_STATUS_FAILED, Error: &pb.Error{
			Code: pb.ErrorCode_ERROR_CODE_INVALID_ARGUMENT, Message: "no structure found in INGESTION-SECRET",
			Details: map[string]string{"reason": "no_structure"}}}
		return connect.NewResponse(&pb.ConvertDocumentResponse{DocumentId: id}), nil
	}
	lines := strings.Split(string(req.Msg.GetContent()), "\n")
	var title any = lines[0]
	if lines[0] == "untitled" {
		title = nil
	}
	elements := make([]map[string]any, 0, len(lines))
	for i, line := range lines[1:] {
		elements = append(elements, map[string]any{"element_id": fmt.Sprintf("e-%d", i), "type": "paragraph",
			"content": line, "level": nil, "parent_id": nil, "page": 1})
	}
	out, err := json.Marshal(map[string]any{"schema_version": "1.8", "elements": elements, "metadata": map[string]any{
		"title": title, "structure_method": "none", "dropped": []any{},
		"structure": map[string]any{"warnings": []any{"no_structure_found"}}}})
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	key := "documents/" + id + "/structured.json"
	if err := f.stores(tenantID).Put(context.Background(), key, strings.NewReader(string(out))); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	f.docs[id] = &pb.Document{ConversionStatus: pb.JobStatus_JOB_STATUS_COMPLETED,
		StructuredJsonUri: "file:///srv/objects/" + tenantID + "/" + key}
	return connect.NewResponse(&pb.ConvertDocumentResponse{DocumentId: id}), nil
}

func (f *unstructuredIngestion) GetDocument(_ context.Context, req *connect.Request[pb.GetDocumentRequest]) (*connect.Response[pb.GetDocumentResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return connect.NewResponse(&pb.GetDocumentResponse{Document: f.docs[req.Msg.GetDocumentId()]}), nil
}

func (f *unstructuredIngestion) allowed() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]bool, len(f.requests))
	for i, r := range f.requests {
		out[i] = r.GetAllowUnstructured()
	}
	return out
}

// policyDocument is a prose document: a title line, two requirements of two
// lines each, and a closing note.
const policyDocument = "Policy Handbook\nAC-1 Access policy\nThe organization shall define an access policy.\n" +
	"AC-2 Account management\nThe organization shall manage accounts.\nThis handbook is reviewed yearly."

var _ = Describe("catalog import of a document with no structure, gateway to stored extraction", func() {
	const answerTwo = `[{"id":"AC-1","title":"Access policy","elements":["e1","e2"]},{"id":"AC-2","title":"Account management","elements":["e3","e4"]}]`
	const answerOne = `[{"id":"AC-1","elements":["e1","e2","e3","e4"]}]`

	var (
		stores    map[string]*storagetest.Fake
		storesMu  sync.Mutex
		ingestion *unstructuredIngestion
		llm       *llmclienttest.Fake
		answer    string
		settings  config.LLMExtractionConfig
	)

	storeOf := func(tenantID string) *storagetest.Fake {
		storesMu.Lock()
		defer storesMu.Unlock()
		if stores[tenantID] == nil {
			stores[tenantID] = &storagetest.Fake{}
		}
		return stores[tenantID]
	}

	BeforeEach(func() {
		stores = map[string]*storagetest.Fake{}
		ingestion = &unstructuredIngestion{stores: storeOf, docs: map[string]*pb.Document{}}
		answer = answerTwo
		llm = &llmclienttest.Fake{CompleteFunc: func(context.Context, *llmclient.CompletionRequest) (*llmclient.CompletionResponse, error) {
			return &llmclient.CompletionResponse{Model: "extract-v1", Deployment: "dep-1", Choices: []llmclient.CompletionChoice{
				{Message: llmclient.ChatMessage{Role: llmclient.RoleAssistant, Content: answer}, FinishReason: "stop"}}}, nil
		}}
		settings = config.LLMExtractionConfig{Enabled: true, Model: "extract", ChunkChars: 12000, MaxChunks: 16,
			MaxControlsPerChunk: 200, MaxTokens: 4096, Concurrency: 2, Timeout: time.Minute}
	})

	// newGateway wires the gateway, the ingestion client and the catalog
	// service with its extractor as buildIngestGateway does, over one
	// tenant-routing store. The catalog has no store, so the stored
	// extraction is what the specs read.
	newGateway := func() *gateway.Service {
		GinkgoHelper()
		_, handler := crosscodexv1connect.NewIngestionServiceHandler(ingestion)
		srv := httptest.NewUnstartedServer(handler)
		srv.EnableHTTP2 = true
		srv.StartTLS()
		DeferCleanup(srv.Close)
		router := storage.NewTenantRouter(func(tenantID string) (storage.Provider, error) { return storeOf(tenantID), nil })
		client, err := backend.NewIngestionClient(
			crosscodexv1connect.NewIngestionServiceClient(srv.Client(), srv.URL, connect.WithGRPC()), router,
			backend.StorageBackend{Kind: "local", Root: "/srv/objects"},
			config.IngestionConfig{PollInterval: 5 * time.Millisecond, ConvertTimeout: time.Minute, MaxDocumentBytes: 1 << 20})
		Expect(err).NotTo(HaveOccurred())
		ext, err := llmextract.New(llm, &prompttest.Fake{
			ResolveFunc: func(_ context.Context, name string) (*prompt.PromptSpec, error) {
				return &prompt.PromptSpec{Name: name, Version: "2.0.0", Templates: prompt.TemplateSet{System: "s", User: "${document}"}}, nil
			},
			RenderFunc: func(_ context.Context, name string, vars map[string]string) (*prompt.ResolvedPrompt, error) {
				return &prompt.ResolvedPrompt{Name: name, Version: "2.0.0", Messages: []prompt.Message{
					{Role: prompt.RoleSystem, Content: "s"}, {Role: prompt.RoleUser, Content: vars["document"]}}}, nil
			},
		})
		Expect(err).NotTo(HaveOccurred())
		catalogSvc := catalog.NewService(catalog.WithParser(oscal.NewParser("")), catalog.WithStorage(router),
			catalog.WithIngestionImport(true), catalog.WithControlExtractor(ext), catalog.WithLLMExtraction(settings, nil))
		return gateway.NewService(gateway.WithIngestionBackend(client), gateway.WithCatalogBackend(catalogSvc),
			gateway.WithLLMExtraction(settings))
	}
	submit := func(gw *gateway.Service, tenantID, content string, mode pb.LlmExtractionMode) (*pb.SubmitDocumentResponse, error) {
		GinkgoHelper()
		ctx, err := tenant.WithTenant(context.Background(), tenantID)
		Expect(err).NotTo(HaveOccurred())
		ctx = authn.WithIdentity(ctx, &authn.Identity{Subject: "user", TenantID: tenantID, Roles: []string{"user"}, Method: authn.AuthMethodMTLS})
		resp, err := gw.SubmitDocument(ctx, connect.NewRequest(&pb.SubmitDocumentRequest{
			Source: &pb.SubmitDocumentRequest_Content{Content: []byte(content)}, LlmExtractionMode: mode,
		}))
		if err != nil {
			return nil, err
		}
		return resp.Msg, nil
	}
	keys := func(tenantID, prefix string) []string {
		var out []string
		for k := range storeOf(tenantID).Objects() {
			if strings.HasPrefix(k, prefix) {
				out = append(out, k)
			}
		}
		return out
	}
	const unspecified = pb.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED

	It("imports the controls with text grounded in the document, then reuses the extraction with no LLM call", func() {
		gw := newGateway()

		first, err := submit(gw, "tenant-a", policyDocument, unspecified)

		Expect(err).NotTo(HaveOccurred())
		Expect(ingestion.allowed()).To(Equal([]bool{true}))
		Expect(first.GetIngestionStructureMethod()).To(Equal("none"))
		Expect(first.GetLlmExtraction().GetControls()).To(Equal(int32(2)))
		Expect(first.GetLlmExtraction().GetCalls()).To(Equal(int32(1)))
		Expect(first.GetLlmExtraction().GetUnassignedElements()).To(Equal(int32(1)))
		Expect(first.GetIngestionConversionReport().GetContentLoss()).To(Equal(pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_REPORTED))
		blobs := keys("tenant-a", "llm-extractions/")
		Expect(blobs).To(Equal([]string{"llm-extractions/" + first.GetLlmExtraction().GetRecipeHash() + ".json"}))
		var rec struct {
			Items []struct{ ID, Text string } `json:"items"`
		}
		Expect(json.Unmarshal(storeOf("tenant-a").Objects()[blobs[0]], &rec)).To(Succeed())
		Expect(rec.Items).To(HaveLen(2))
		Expect(rec.Items[0].ID).To(Equal("AC-1"))
		Expect(rec.Items[0].Text).To(Equal("AC-1 Access policy\nThe organization shall define an access policy."))
		Expect(rec.Items[1].Text).To(Equal("AC-2 Account management\nThe organization shall manage accounts."))

		answer = answerOne
		again, err := submit(gw, "tenant-a", policyDocument, unspecified)

		Expect(err).NotTo(HaveOccurred())
		Expect(llm.CompleteRequests()).To(HaveLen(1))
		Expect(again.GetCatalogId()).To(Equal(first.GetCatalogId()))
		Expect(again.GetLlmExtraction().GetReused()).To(BeTrue())
		Expect(again.GetLlmExtraction().GetCalls()).To(BeZero())
	})

	It("extracts again under REEXTRACT, and a different answer makes a different catalog", func() {
		gw := newGateway()
		first, err := submit(gw, "tenant-a", policyDocument, unspecified)
		Expect(err).NotTo(HaveOccurred())
		answer = answerOne

		second, err := submit(gw, "tenant-a", policyDocument, pb.LlmExtractionMode_LLM_EXTRACTION_MODE_REEXTRACT)

		Expect(err).NotTo(HaveOccurred())
		Expect(llm.CompleteRequests()).To(HaveLen(2))
		Expect(second.GetLlmExtraction().GetReused()).To(BeFalse())
		Expect(second.GetCatalogId()).NotTo(Equal(first.GetCatalogId()))
	})

	DescribeTable("refuses through ingestion, with no LLM call and nothing stored, when extraction is not used",
		func(setup func(), mode pb.LlmExtractionMode) {
			setup()
			gw := newGateway()

			_, err := submit(gw, "tenant-a", policyDocument, mode)

			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
			Expect(err).To(MatchError(ContainSubstring("LLM extraction was not used for this import")))
			Expect(err).NotTo(MatchError(ContainSubstring("INGESTION-SECRET")))
			Expect(ingestion.allowed()).To(Equal([]bool{false}))
			Expect(llm.CompleteRequests()).To(BeEmpty())
			Expect(storeOf("tenant-a").Objects()).To(BeEmpty())
		},
		Entry("the import refusing extraction", func() {}, pb.LlmExtractionMode_LLM_EXTRACTION_MODE_REFUSE),
		Entry("extraction disabled for the tenant", func() {
			settings.TenantOverrides = map[string]config.LLMExtractionOverride{"tenant-a": {Enabled: new(bool)}}
		}, unspecified),
	)

	DescribeTable("refuses before any LLM call and discards the converted document",
		func(setup func(), content string, want ...string) {
			setup()
			gw := newGateway()

			_, err := submit(gw, "tenant-a", content, unspecified)

			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
			for _, w := range want {
				Expect(err).To(MatchError(ContainSubstring(w)))
			}
			Expect(llm.CompleteRequests()).To(BeEmpty())
			Expect(storeOf("tenant-a").Objects()).To(BeEmpty())
		},
		Entry("a document with no title imported without a name", func() {},
			"untitled"+policyDocument[len("Policy Handbook"):], "--name"),
		Entry("a document over max_chunks", func() { settings.ChunkChars, settings.MaxChunks = 40, 2 },
			policyDocument, "over catalog.llm_extraction.max_chunks=2"),
	)

	It("stores no extraction when the model's answer is malformed twice", func() {
		answer = "I could not find any requirements."
		gw := newGateway()

		_, err := submit(gw, "tenant-a", policyDocument, unspecified)

		Expect(connect.CodeOf(err)).To(Equal(connect.CodeInternal))
		Expect(llm.CompleteRequests()).To(HaveLen(2))
		Expect(keys("tenant-a", "llm-extractions/")).To(BeEmpty())
	})

	// The catalog service is in-process, as buildIngestGateway wires it, so its
	// vouched advice crosses to publicError intact.
	It("tells the import user what to do when an LLM call times out, without the cause or the storage key", func() {
		llm.CompleteFunc = func(context.Context, *llmclient.CompletionRequest) (*llmclient.CompletionResponse, error) {
			return nil, fmt.Errorf(`LLM gateway request timed out: %w: Post "https://litellm:4443/v1/chat/completions": context deadline exceeded`, llmclient.ErrTimeout)
		}
		gw := newGateway()

		_, err := submit(gw, "tenant-a", policyDocument, unspecified)

		Expect(connect.CodeOf(err)).To(Equal(connect.CodeUnavailable))
		var ce *connect.Error
		Expect(errors.As(err, &ce)).To(BeTrue())
		Expect(ce.Message()).To(MatchRegexp(`^LLM extraction failed: the model server did not answer .* within llm\.timeout.* Nothing was stored\. .* Error reference [0-9a-f]{32}: give it to an operator`))
		Expect(ce.Message()).NotTo(ContainSubstring("litellm"))
		Expect(ce.Message()).NotTo(ContainSubstring("documents/"))
		Expect(keys("tenant-a", "llm-extractions/")).To(BeEmpty())
	})

	It("does not let tenant B reuse tenant A's stored extraction", func() {
		gw := newGateway()
		a, err := submit(gw, "tenant-a", policyDocument, unspecified)
		Expect(err).NotTo(HaveOccurred())

		b, err := submit(gw, "tenant-b", policyDocument, unspecified)

		Expect(err).NotTo(HaveOccurred())
		Expect(b.GetLlmExtraction().GetReused()).To(BeFalse())
		Expect(b.GetLlmExtraction().GetRecipeHash()).To(Equal(a.GetLlmExtraction().GetRecipeHash()))
		Expect(llm.CompleteRequests()).To(HaveLen(2))
		Expect(keys("tenant-b", "llm-extractions/")).To(HaveLen(1))
		Expect(b.GetCatalogId()).NotTo(Equal(a.GetCatalogId()))
	})
})
