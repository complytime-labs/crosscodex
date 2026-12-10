package main

import (
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	pb "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
)

var _ = Describe("catalog import with LLM extraction", func() {
	document := []byte("AC-1 The organization shall define an access policy.\n")
	extraction := func() *pb.LlmExtractionReport {
		return &pb.LlmExtractionReport{
			Model: "extract", PromptName: "structured-extract", PromptVersion: "2.0.0", RecipeHash: "r1",
			Chunks: 3, Calls: 4, Controls: 12, UnassignedElements: 2, ChunksWithoutControls: 1,
			ObservedModels: []string{"extract-v1"}, ObservedDeployments: []string{"dep-1"}, IngestionContentHash: "h1",
		}
	}
	extracted := func(r *pb.LlmExtractionReport, report *pb.IngestionConversionReport) *pb.SubmitDocumentResponse {
		return &pb.SubmitDocumentResponse{DocumentId: "doc-1", CatalogId: "cat-1", IngestionStructureMethod: "none",
			LlmExtraction: r, IngestionConversionReport: report}
	}

	DescribeTable("sends the extraction mode the flags choose",
		func(want pb.LlmExtractionMode, args ...string) {
			gw := &importGateway{resp: extracted(extraction(), nil)}
			_, err := serveCatalogCmdFile(gw, "policy.pdf", document)(append([]string{"import", "--plain"}, args...)...)
			Expect(err).NotTo(HaveOccurred())
			Expect(gw.metadata.GetLlmExtractionMode()).To(Equal(want))
		},
		Entry("no flag: reuse a stored extraction, else extract", pb.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED),
		Entry("--no-llm-extraction: refuse", pb.LlmExtractionMode_LLM_EXTRACTION_MODE_REFUSE, "--no-llm-extraction"),
		Entry("--re-extract: extract again", pb.LlmExtractionMode_LLM_EXTRACTION_MODE_REEXTRACT, "--re-extract"),
	)

	It("refuses --no-llm-extraction with --re-extract before uploading anything", func() {
		gw := &importGateway{resp: extracted(extraction(), nil)}

		_, err := serveCatalogCmdFile(gw, "policy.pdf", document)("import", "--plain", "--no-llm-extraction", "--re-extract")

		Expect(err).To(MatchError(And(ContainSubstring("no-llm-extraction"), ContainSubstring("re-extract"))))
		Expect(gw.metadata).To(BeNil())
		Expect(gw.content).To(BeEmpty())
	})

	It("explains in --help what extraction costs, that it is best effort, and both flags", func() {
		out, err := serveCatalogCmdFile(&importGateway{resp: extracted(extraction(), nil)}, "policy.pdf", document)("import", "--help")

		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(And(ContainSubstring("one LLM call per chunk"), ContainSubstring("best effort"),
			ContainSubstring("--no-llm-extraction"), ContainSubstring("--re-extract"), ContainSubstring("catalog.llm_extraction.max_chunks")))
	})

	DescribeTable("prints how the LLM found the controls, the cost and what to review",
		func(r *pb.LlmExtractionReport, want ...string) {
			gw := &importGateway{resp: extracted(r, nil)}
			out, err := serveCatalogCmdFile(gw, "policy.pdf", document)("import", "--plain")
			Expect(err).NotTo(HaveOccurred())
			for _, w := range want {
				Expect(out).To(ContainSubstring(w))
			}
		},
		Entry("a fresh extraction", extraction(),
			"Structure: extracted by LLM (model extract, prompt structured-extract@2.0.0), best effort: controls 12, chunks 3, LLM calls 4; "+
				"paragraphs in no control 2. Review the controls before analysis (crosscodex catalog controls cat-1); "+
				"for the document's own IDs import it with --mapping <id>\n"),
		Entry("a reused extraction", func() *pb.LlmExtractionReport {
			r := extraction()
			r.Calls, r.Reused = 0, true
			return r
		}(), "LLM calls 0, reused from an earlier import;"),
		Entry("calls re-sent after a timeout", func() *pb.LlmExtractionReport {
			r := extraction()
			r.Calls, r.TimeoutRetries = 5, 1
			return r
		}(), "LLM calls 5 (1 re-sent after a timeout);"),
		Entry("rejected model answers, by reason", func() *pb.LlmExtractionReport {
			r := extraction()
			r.Rejected = map[string]int32{"overlap": 2, "duplicate_id": 1}
			return r
		}(), "Model answers dropped or repaired: duplicate_id 1, overlap 2\n"),
		Entry("an escape sequence in the model alias cannot reach the terminal", func() *pb.LlmExtractionReport {
			r := extraction()
			r.Model = "ext\x1b[31mract"
			return r
		}(), `(model ext\x1b[31mract,`),
	)

	It("does not mention timeouts when no call was re-sent", func() {
		out, err := serveCatalogCmdFile(&importGateway{resp: extracted(extraction(), nil)}, "policy.pdf", document)("import", "--plain")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("re-sent"))
	})

	It("prints no rejection line when the model's answers were all kept", func() {
		out, err := serveCatalogCmdFile(&importGateway{resp: extracted(extraction(), nil)}, "policy.pdf", document)("import", "--plain")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("Model answers dropped"))
	})

	DescribeTable("warns about paragraphs no control holds, and about converter losses only when there are some",
		func(causes []*pb.IngestionDroppedCauseCount, wantConverter bool) {
			report := &pb.IngestionConversionReport{ContentLoss: pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_REPORTED, DroppedCauseCounts: causes}
			out, err := serveCatalogCmdFile(&importGateway{resp: extracted(extraction(), report)}, "policy.pdf", document)("import", "--plain")
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(ContainSubstring("Warning: document text is in no extracted control (paragraphs: 2). That text was not imported; compare the catalog with the document before relying on it.\n"))
			if wantConverter {
				Expect(out).To(ContainSubstring("Warning: the converter lost content it could not read or export (export_failed: 1)."))
			} else {
				Expect(out).NotTo(ContainSubstring("the converter lost content"))
			}
		},
		Entry("only unassigned paragraphs", nil, false),
		Entry("unassigned paragraphs and a converter loss",
			[]*pb.IngestionDroppedCauseCount{{Cause: "export_failed", Count: 1, Loss: true}}, true),
	)

	It("carries the extraction report in JSON, with empty lists and map rather than null", func() {
		r := extraction()
		r.ObservedDeployments = nil
		out, err := serveCatalogCmdFile(&importGateway{resp: extracted(r, nil)}, "policy.pdf", document)("import", "--json")
		Expect(err).NotTo(HaveOccurred())
		var got struct {
			Method string         `json:"ingestion_structure_method"`
			LLM    map[string]any `json:"llm_extraction"`
		}
		Expect(json.Unmarshal([]byte(out), &got)).To(Succeed())
		Expect(got.Method).To(Equal("none"))
		Expect(got.LLM).To(And(HaveKeyWithValue("recipe_hash", "r1"), HaveKeyWithValue("ingestion_content_hash", "h1"),
			HaveKeyWithValue("calls", BeNumerically("==", 4)), HaveKeyWithValue("timeout_retries", BeNumerically("==", 0)), HaveKeyWithValue("reused", false),
			HaveKeyWithValue("observed_deployments", BeEmpty()), HaveKeyWithValue("rejected", BeEmpty())))
	})

	It("omits llm_extraction from JSON for an import the LLM did not structure", func() {
		out, err := serveCatalogCmdFile(&importGateway{resp: &pb.SubmitDocumentResponse{DocumentId: "d", CatalogId: "c", IngestionStructureMethod: "heading"}},
			"policy.pdf", document)("import", "--json")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("llm_extraction"))
	})
})

var _ = Describe("catalog inspect of an LLM-extracted catalog", func() {
	llmCatalog := &pb.Catalog{CatalogId: "cat-1", Name: "Policy", Provenance: &pb.ProvenanceMetadata{LineageMetadata: map[string]string{
		"content_hash": "abc", "extractor_name": "crosscodex-llm-extract", "extractor_version": "2.0.0"}}}

	It("says the catalog was extracted by an LLM, best effort, with the prompt version", func() {
		out, err := serveCatalogCmd(&importGateway{catalogs: []*pb.Catalog{llmCatalog}}, nil)("inspect", "cat-1", "--plain")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("Structure: extracted by LLM (prompt version 2.0.0), best effort"))
	})

	It("carries the extractor in JSON", func() {
		out, err := serveCatalogCmd(&importGateway{catalogs: []*pb.Catalog{llmCatalog}}, nil)("inspect", "cat-1", "--json")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(And(ContainSubstring(`"extractor_name": "crosscodex-llm-extract"`), ContainSubstring(`"extractor_version": "2.0.0"`)))
	})

	It("prints no LLM line for a catalog another extractor structured", func() {
		ingested := &pb.Catalog{CatalogId: "cat-2", Provenance: &pb.ProvenanceMetadata{LineageMetadata: map[string]string{
			"extractor_name": "crosscodex-ingestion", "extractor_version": "1.8"}}}
		out, err := serveCatalogCmd(&importGateway{catalogs: []*pb.Catalog{ingested}}, nil)("inspect", "cat-2", "--plain")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("extracted by LLM"))
	})
})
