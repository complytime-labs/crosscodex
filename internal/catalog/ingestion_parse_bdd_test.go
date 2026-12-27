//go:build !integration

package catalog_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"connectrpc.com/connect"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	crosscodexv1 "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	"github.com/complytime-labs/crosscodex/internal/catalog"
	"github.com/complytime-labs/crosscodex/pkg/natsbus/natsbustest"
	"github.com/complytime-labs/crosscodex/pkg/oscal"
	"github.com/complytime-labs/crosscodex/pkg/storage/storagetest"
	"github.com/complytime-labs/crosscodex/pkg/telemetry/telemetrytest"
)

// canaryRoleless builds role-less output at schema version v: one paragraph
// whose content, and a metadata.title, are canaries a spec asserts never
// reach the error. With withMapping, metadata.source names the mapping
// "canary-mapping".
func canaryRoleless(v string, withMapping bool) []byte {
	data := withCatalogMeta(ingestionDoc(v, map[string]any{"element_id": "p", "content": "CANARY-CONTENT"}), "CANARY-TITLE", nil)
	if !withMapping {
		return data
	}
	var doc map[string]any
	Expect(json.Unmarshal(data, &doc)).To(Succeed())
	doc["metadata"].(map[string]any)["source"].(map[string]any)["mapping"] = map[string]any{
		"id": "canary-mapping", "sha256": hashMappingSHA, "mapping_version": 1}
	out, err := json.Marshal(doc)
	Expect(err).NotTo(HaveOccurred())
	return out
}

// outcome is one data point's attributes of crosscodex.catalog.structured.total.
type outcome struct{ tier, result string }

// structuredOutcomes sums crosscodex.catalog.structured.total by tier and result.
func structuredOutcomes(tp *telemetrytest.TestProvider) map[outcome]int64 {
	GinkgoHelper()
	m := telemetrytest.FindMetric(tp.GetMetrics(), "crosscodex.catalog.structured.total")
	Expect(m).NotTo(BeNil())
	sum, ok := m.Data.(metricdata.Sum[int64])
	Expect(ok).To(BeTrue())
	out := map[outcome]int64{}
	for _, dp := range sum.DataPoints {
		tier, _ := dp.Attributes.Value("tier")
		result, _ := dp.Attributes.Value("result")
		out[outcome{tier.AsString(), result.AsString()}] += dp.Value
	}
	return out
}

var _ = Describe("ParseCatalog with ingestion output", func() {
	const (
		tenantID = "tenant-1"
		docID    = "documents/d-1/structured.json"
		// fixtureCatalogName names catalogs whose fixture has no title; a
		// nameless import is refused, so specs not about naming supply one.
		fixtureCatalogName = "Fixture Catalog"
	)
	var (
		ms  *mockStore
		stg *storagetest.Fake
	)

	BeforeEach(func() {
		ms = newMockStore()
		stg = &storagetest.Fake{}
	})

	newService := func(opts ...catalog.ServiceOption) *catalog.Service {
		return catalog.NewService(append([]catalog.ServiceOption{
			catalog.WithParser(oscal.NewParser("")), catalog.WithStore(ms), catalog.WithStorage(stg),
			catalog.WithIngestionImport(true),
		}, opts...)...)
	}
	parse := func(svc *catalog.Service, data []byte, format crosscodexv1.CatalogFormat) (*crosscodexv1.ParseCatalogResponse, error) {
		Expect(stg.Put(context.Background(), docID, bytes.NewReader(data))).To(Succeed())
		resp, err := svc.ParseCatalog(context.Background(), connect.NewRequest(&crosscodexv1.ParseCatalogRequest{
			TenantContext: &crosscodexv1.TenantContext{TenantId: tenantID},
			DocumentId:    docID,
			Format:        format,
			CatalogName:   fixtureCatalogName,
		}))
		if err != nil {
			return nil, err
		}
		return resp.Msg, nil
	}
	// parseWith imports data as docID, naming mapping ("" for none).
	parseWith := func(svc *catalog.Service, data []byte, mapping string) (*crosscodexv1.ParseCatalogResponse, error) {
		GinkgoHelper()
		Expect(stg.Put(context.Background(), docID, bytes.NewReader(data))).To(Succeed())
		resp, err := svc.ParseCatalog(context.Background(), connect.NewRequest(&crosscodexv1.ParseCatalogRequest{
			TenantContext:    &crosscodexv1.TenantContext{TenantId: tenantID},
			DocumentId:       docID,
			IngestionMapping: mapping,
			CatalogName:      fixtureCatalogName,
		}))
		if err != nil {
			return nil, err
		}
		return resp.Msg, nil
	}
	// seed stores one unrelated catalog, so "unchanged" is checked against
	// existing data rather than an empty store.
	seed := func() {
		Expect(ms.UpsertCatalogWithTree(context.Background(),
			catalog.CatalogRecord{CatalogID: "seed", TenantID: tenantID, Name: "Seed"},
			[]catalog.ContainerRecord{{TenantID: tenantID, CatalogID: "seed", Key: "g1"}},
			[]catalog.ControlRecord{{TenantID: tenantID, CatalogID: "seed", ControlID: "seed/x", Identifier: "x"}},
		)).To(Succeed())
	}
	snapshot := func() (map[string]catalog.CatalogRecord, map[string]catalog.ControlRecord, []catalog.ContainerRecord) {
		cats := map[string]catalog.CatalogRecord{}
		for k, v := range ms.catalogRecords {
			cats[k] = *v
		}
		ctrls := map[string]catalog.ControlRecord{}
		for k, v := range ms.controlRecords {
			ctrls[k] = *v
		}
		return cats, ctrls, append([]catalog.ContainerRecord(nil), ms.containerRecords...)
	}
	expectUnchanged := func(cats map[string]catalog.CatalogRecord, ctrls map[string]catalog.ControlRecord, conts []catalog.ContainerRecord) {
		GinkgoHelper()
		gotCats, gotCtrls, gotConts := snapshot()
		Expect(gotCats).To(Equal(cats))
		Expect(gotCtrls).To(Equal(ctrls))
		Expect(gotConts).To(Equal(conts))
	}

	DescribeTable("imports a real converted document and records its provenance",
		func(fixture string) {
			data, _ := readIngestionFixture(fixture)
			var declared struct {
				SchemaVersion string `json:"schema_version"`
			}
			Expect(json.Unmarshal(data, &declared)).To(Succeed())

			resp, err := parse(newService(),
				data, crosscodexv1.CatalogFormat_CATALOG_FORMAT_UNSPECIFIED)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.Status).To(Equal(crosscodexv1.JobStatus_JOB_STATUS_COMPLETED))

			cat := ms.catalogRecords[resp.CatalogId]
			Expect(cat).NotTo(BeNil())
			Expect(cat.Format).To(Equal(catalog.FormatIngestion))
			Expect(cat.ObjectPath).To(Equal(docID))
			Expect(cat.SourceURI).To(Equal(docID))
			Expect(cat.ExtractorName).To(Equal(catalog.IngestionExtractorName))
			Expect(cat.ExtractorVersion).To(Equal(declared.SchemaVersion))
			// The CLI's content-hash command prints ContentIdentity; it must
			// equal what the daemon records.
			kind, hash, err := catalog.ContentIdentity(data)
			Expect(err).NotTo(HaveOccurred())
			Expect(kind).To(Equal(catalog.ContentKindIngestion))
			Expect(cat.ContentHash).To(Equal(hash))
			Expect(ms.controlRecords).NotTo(BeEmpty())
			for _, ctrl := range ms.controlRecords {
				Expect(ctrl.CatalogID).To(Equal(resp.CatalogId))
			}
		},
		Entry("a PDF conversion", "nist-sp800-171r3-excerpt-1.4.json"),
		Entry("an HTML conversion", "eurlex-nis2-32022L2555-1.4.json"),
	)

	DescribeTable("refuses role-less output below 1.4 without echoing it, stores nothing and counts it",
		func(data []byte, mapping string, minor int) {
			seed()
			cats, ctrls, conts := snapshot()
			tp, err := telemetrytest.NewTestProvider()
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { Expect(tp.Shutdown(context.Background())).To(Succeed()) })
			bus := &natsbustest.Fake{}

			_, err = parseWith(newService(catalog.WithTracer(tp.TracerProvider().Tracer("catalog")), catalog.WithMeter(tp.MeterProvider().Meter("test")),
				catalog.WithBus(bus)), data, mapping)

			Expect(connect.CodeOf(err)).To(Equal(connect.CodeFailedPrecondition))
			Expect(err).To(MatchError(catalog.ErrRolelessIngestionOutput))
			Expect(err).To(MatchError(And(ContainSubstring(fmt.Sprintf("schema 1.%d", minor)),
				ContainSubstring("1.4 or later"), ContainSubstring("--mapping"), ContainSubstring("Nothing was stored"))))
			Expect(err).NotTo(MatchError(Or(ContainSubstring("CANARY-CONTENT"), ContainSubstring("CANARY-TITLE"), ContainSubstring("canary-mapping"))))
			expectUnchanged(cats, ctrls, conts)
			Expect(bus.Published()).To(BeEmpty())
			Expect(structuredOutcomes(tp)).To(Equal(map[outcome]int64{{"none", "roleless"}: 1}))
			span := telemetrytest.FindSpan(tp.GetSpans(), "catalog.ParseCatalog")
			Expect(span).NotTo(BeNil())
			_, ok := telemetrytest.SpanAttribute(span, "structure.tier")
			Expect(ok).To(BeFalse())
		},
		Entry("a real PDF conversion (SP 800-171r3, 1.2)", mustReadFile("testdata/ingestion/nist-sp800-171r3-excerpt.json"), "", 2),
		Entry("a real HTML conversion (NIS2, 1.2)", mustReadFile("testdata/ingestion/eurlex-nis2-32022L2555.json"), "", 2),
		Entry("an inline 1.0 output", canaryRoleless("1.0", false), "", 0),
		Entry("an inline 1.1 output", canaryRoleless("1.1", false), "", 1),
		Entry("an inline 1.3 output naming the requested mapping", canaryRoleless("1.3", true), "canary-mapping", 3),
	)

	DescribeTable("refuses output of an unsupported schema as a failed precondition that names the accepted versions, stores nothing and counts it",
		func(data []byte, wantEcho string) {
			seed()
			cats, ctrls, conts := snapshot()
			tp, err := telemetrytest.NewTestProvider()
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { Expect(tp.Shutdown(context.Background())).To(Succeed()) })
			bus := &natsbustest.Fake{}

			_, err = parseWith(newService(catalog.WithMeter(tp.MeterProvider().Meter("test")), catalog.WithBus(bus)), data, "")

			Expect(connect.CodeOf(err)).To(Equal(connect.CodeFailedPrecondition))
			Expect(err).To(MatchError(catalog.ErrUnsupportedSchema))
			Expect(err).To(MatchError(And(ContainSubstring(wantEcho), ContainSubstring("schema 1.4 or later within major 1"),
				ContainSubstring("Upgrade or downgrade the ingestion service"), ContainSubstring("Nothing was stored"))))
			Expect(err).NotTo(MatchError(ContainSubstring("CANARY-CONTENT")))
			Expect(len(err.Error())).To(BeNumerically("<", 600), "an untrusted schema_version must not make the message unbounded")
			expectUnchanged(cats, ctrls, conts)
			Expect(bus.Published()).To(BeEmpty())
			Expect(structuredOutcomes(tp)).To(Equal(map[outcome]int64{{"none", "unsupported_schema"}: 1}))
		},
		Entry("a different major", ingestionDoc("2.0", map[string]any{"element_id": "p", "content": "CANARY-CONTENT"}), `schema_version "2.0"`),
		Entry("a schema_version that is not MAJOR.MINOR", ingestionDoc("v1", map[string]any{"element_id": "p", "content": "CANARY-CONTENT"}), `schema_version "v1"`),
		Entry("a hostile, oversized schema_version, echoed truncated and escaped",
			ingestionDoc("CANARY\n"+strings.Repeat("9", 5000), map[string]any{"element_id": "p"}), `schema_version "CANARY\n`),
		Entry("a null schema_version", []byte(`{"schema_version":null,"elements":[{"element_id":"p","type":"paragraph","content":"CANARY-CONTENT"}]}`), "schema_version is not MAJOR.MINOR"),
	)

	It("refuses unstructured 1.8 output without an extractor, without echoing it, stores nothing and counts it", func() {
		seed()
		cats, ctrls, conts := snapshot()
		tp, err := telemetrytest.NewTestProvider()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(tp.Shutdown(context.Background())).To(Succeed()) })
		bus := &natsbustest.Fake{}

		_, err = parseWith(newService(catalog.WithMeter(tp.MeterProvider().Meter("test")), catalog.WithBus(bus)),
			asUnstructured(canaryRoleless("1.8", false), "1.8"), "")

		Expect(connect.CodeOf(err)).To(Equal(connect.CodeFailedPrecondition))
		Expect(err).To(MatchError(And(ContainSubstring("no recognisable structure"), ContainSubstring("no LLM client"),
			ContainSubstring("--mapping"), ContainSubstring("Nothing was stored"))))
		Expect(err).NotTo(MatchError(Or(ContainSubstring("CANARY-CONTENT"), ContainSubstring("CANARY-TITLE"))))
		expectUnchanged(cats, ctrls, conts)
		Expect(bus.Published()).To(BeEmpty())
		Expect(structuredOutcomes(tp)).To(Equal(map[outcome]int64{{"llm_extract", "disabled"}: 1}))
	})

	It("refuses malformed role-less output as an internal error without echoing it, stores nothing and counts it", func() {
		seed()
		cats, ctrls, conts := snapshot()
		tp, err := telemetrytest.NewTestProvider()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(tp.Shutdown(context.Background())).To(Succeed()) })

		bus := &natsbustest.Fake{}

		_, err = parseWith(newService(catalog.WithMeter(tp.MeterProvider().Meter("test")), catalog.WithBus(bus)), dupElementIDs("1.2"), "")

		Expect(connect.CodeOf(err)).To(Equal(connect.CodeInternal))
		Expect(err).To(MatchError(ContainSubstring("the server logged the cause")))
		Expect(err).NotTo(MatchError(Or(ContainSubstring("CANARY-CONTENT"), ContainSubstring("CANARY-TITLE"))))
		expectUnchanged(cats, ctrls, conts)
		Expect(bus.Published()).To(BeEmpty())
		Expect(structuredOutcomes(tp)).To(Equal(map[outcome]int64{{"none", "invalid_output"}: 1}))
	})

	It("refuses role-less 1.4 output as an internal error, stores nothing and counts it", func() {
		seed()
		cats, ctrls, conts := snapshot()
		tp, err := telemetrytest.NewTestProvider()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(tp.Shutdown(context.Background())).To(Succeed()) })

		bus := &natsbustest.Fake{}

		_, err = parseWith(newService(catalog.WithMeter(tp.MeterProvider().Meter("test")), catalog.WithBus(bus)),
			withStructureMethod(ingestionDoc("1.4", paragraphEl), "heading"), "")

		Expect(connect.CodeOf(err)).To(Equal(connect.CodeInternal))
		Expect(err).To(MatchError(ContainSubstring("the server logged the cause")))
		expectUnchanged(cats, ctrls, conts)
		Expect(bus.Published()).To(BeEmpty())
		Expect(structuredOutcomes(tp)).To(Equal(map[outcome]int64{{"none", "invalid_output"}: 1}))
	})

	It("refuses role-less output as role-less even when its mapping differs from the request", func() {
		seed()
		cats, ctrls, conts := snapshot()
		tp, err := telemetrytest.NewTestProvider()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(tp.Shutdown(context.Background())).To(Succeed()) })
		data, _ := readIngestionFixture("nist-sp800-171r3-excerpt.json")

		_, err = parseWith(newService(catalog.WithMeter(tp.MeterProvider().Meter("test"))), data, "owasp-asvs-5.0.0-json")

		Expect(connect.CodeOf(err)).To(Equal(connect.CodeFailedPrecondition))
		Expect(err).To(MatchError(catalog.ErrRolelessIngestionOutput))
		Expect(err).NotTo(MatchError(ContainSubstring("the import asked for mapping")))
		expectUnchanged(cats, ctrls, conts)
		Expect(structuredOutcomes(tp)).To(Equal(map[outcome]int64{{"none", "roleless"}: 1}))
	})

	Describe("the conversion report", func() {
		const canary = "zzcanaryzz not read"
		var logs *bytes.Buffer
		BeforeEach(func() { logs = &bytes.Buffer{} })
		reportService := func(opts ...catalog.ServiceOption) *catalog.Service {
			return newService(append([]catalog.ServiceOption{
				catalog.WithLogger(slog.New(slog.NewTextHandler(logs, nil)))}, opts...)...)
		}
		mappingReport := `{"dropped":[` + strings.Join([]string{
			`{"type":"table","page":null,"reason":"a table"}`,
			droppedEntry("row", "3", canary), droppedEntry("furniture", "1", "margin"),
			droppedEntry("row", "4", "second row")}, ",") +
			`],"structure":{"warnings":["mapping_rows_dropped"]}}`

		It("returns the counts, entries, warning and verdict of a converted import", func() {
			// Six types in reverse sorted order, so a lost sort can never
			// match by chance.
			unsorted := `{"dropped":[` + strings.Join([]string{
				droppedEntry("table", "null", "a table"),
				droppedEntry("section", "1", "front matter"),
				droppedEntry("row", "3", canary), droppedEntry("row", "4", "second row"),
				droppedEntry("paragraph", "2", "too short"),
				droppedEntry("heading", "2", "unread heading"),
				droppedEntry("furniture", "1", "margin")}, ",") +
				`],"structure":{"warnings":["mapping_rows_dropped"]}}`

			resp, err := parseWith(reportService(), reportDoc("mapping", unsorted), "m")

			Expect(err).NotTo(HaveOccurred())
			rep := resp.GetIngestionConversionReport()
			Expect(rep).NotTo(BeNil())
			counts := map[string]int64{}
			var countTypes, entryTypes []string
			for _, c := range rep.GetDroppedCounts() {
				counts[c.GetType()] = c.GetCount()
				countTypes = append(countTypes, c.GetType())
			}
			for _, e := range rep.GetDroppedEntries() {
				entryTypes = append(entryTypes, e.GetType())
			}
			Expect(countTypes).To(Equal([]string{"furniture", "heading", "paragraph", "row", "section", "table"}))
			Expect(counts).To(Equal(map[string]int64{"furniture": 1, "heading": 1, "paragraph": 1, "row": 2, "section": 1, "table": 1}))
			Expect(entryTypes).To(Equal([]string{"furniture", "heading", "paragraph", "row", "row", "section", "table"}))
			rows := rep.GetDroppedEntries()[3:5]
			Expect(rows[0].GetPage()).To(Equal(int32(3)))
			Expect(rows[0].GetReason()).To(Equal(canary))
			Expect(rows[1].GetPage()).To(Equal(int32(4)))
			Expect(rep.GetDroppedEntries()[6].GetPage()).To(BeZero())
			Expect(rep.GetDroppedEntriesTruncated()).To(BeFalse())
			Expect(rep.GetStructureWarnings()).To(Equal([]string{"mapping_rows_dropped"}))
			Expect(rep.GetMappingContentDropped()).To(BeTrue())
		})

		It("returns an empty report, not nil, when nothing was left out", func() {
			resp, err := parseWith(reportService(), reportDoc("heading", `{"dropped":[]}`), "")

			Expect(err).NotTo(HaveOccurred())
			rep := resp.GetIngestionConversionReport()
			Expect(rep).NotTo(BeNil())
			Expect(rep.GetDroppedCounts()).To(BeEmpty())
			Expect(rep.GetDroppedEntries()).To(BeEmpty())
			Expect(rep.GetStructureWarnings()).To(BeEmpty())
			Expect(rep.GetMappingContentDropped()).To(BeFalse())
		})

		It("returns no report for an OSCAL import", func() {
			data := []byte(`{"catalog":{"uuid":"11111111-1111-4111-8111-111111111111","metadata":{"title":"T",` +
				`"last-modified":"2024-01-01T00:00:00Z","version":"1","oscal-version":"1.1.2"},` +
				`"controls":[{"id":"c1","title":"C1"}]}}`)

			resp, err := parse(reportService(), data, crosscodexv1.CatalogFormat_CATALOG_FORMAT_OSCAL)

			Expect(err).NotTo(HaveOccurred())
			Expect(resp.GetIngestionConversionReport()).To(BeNil())
		})

		It("refuses a malformed report as an internal error without its reason, stores nothing and counts it", func() {
			seed()
			cats, ctrls, conts := snapshot()
			tp, err := telemetrytest.NewTestProvider()
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { Expect(tp.Shutdown(context.Background())).To(Succeed()) })
			bus := &natsbustest.Fake{}
			bad := `{"dropped":[{"type":"row","page":1,"reason":"` + canary + `\u00e9"}]}`

			_, err = parseWith(reportService(catalog.WithMeter(tp.MeterProvider().Meter("test")), catalog.WithBus(bus)),
				reportDoc("heading", bad), "")

			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInternal))
			Expect(err).To(MatchError(ContainSubstring("the server logged the cause")))
			Expect(err).NotTo(MatchError(ContainSubstring("zzcanaryzz")))
			Expect(logs.String()).NotTo(ContainSubstring("zzcanaryzz"))
			expectUnchanged(cats, ctrls, conts)
			Expect(bus.Published()).To(BeEmpty())
			Expect(structuredOutcomes(tp)).To(Equal(map[outcome]int64{{"none", "invalid_output"}: 1}))
		})

		DescribeTable("refuses a schema 1.7 cause rule break as an internal error that logs the path and rule, stores nothing and counts it",
			func(schema, report, pathAndRule, canary string) {
				seed()
				cats, ctrls, conts := snapshot()
				tp, err := telemetrytest.NewTestProvider()
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { Expect(tp.Shutdown(context.Background())).To(Succeed()) })
				bus := &natsbustest.Fake{}

				_, err = parseWith(reportService(catalog.WithMeter(tp.MeterProvider().Meter("test")), catalog.WithBus(bus)),
					reportDoc("mapping", report, atSchema(schema)), "m")

				Expect(connect.CodeOf(err)).To(Equal(connect.CodeInternal))
				Expect(err).To(MatchError(ContainSubstring("the server logged the cause")))
				Expect(err).NotTo(MatchError(ContainSubstring(canary)))
				Expect(logs.String()).To(ContainSubstring(pathAndRule))
				Expect(logs.String()).NotTo(ContainSubstring(canary))
				expectUnchanged(cats, ctrls, conts)
				Expect(bus.Published()).To(BeEmpty())
				Expect(structuredOutcomes(tp)).To(Equal(map[outcome]int64{{"none", "invalid_output"}: 1}))
			},
			Entry("a cause that breaks the pattern", "1.7",
				droppedReport(droppedEntry("row", "1", "r", withCause("ZZcanaryZZ"))),
				"metadata.dropped[0].cause does not match", "ZZcanaryZZ"),
			Entry("a body_row_count that is not digits", "1.7",
				droppedReport(droppedEntry("table", "1", "r", withCause("unreadable"), withBodyRowCount(`"zzcanaryzz"`))),
				"metadata.dropped[0].body_row_count is not an integer", "zzcanaryzz"),
			Entry("a reason of 257 bytes", "1.7",
				droppedReport(droppedEntry("row", "1", "zzcanaryzz"+strings.Repeat("a", 247), withCause("rejoin_header"))),
				"metadata.dropped[0].reason is not 1 to 256 bytes", "zzcanaryzz"),
			Entry("a cause below schema 1.7", "1.6",
				droppedReport(droppedEntry("row", "1", "r", withCause("ZZcanaryZZ"))),
				"metadata.dropped[0].cause is not allowed below schema 1.7", "ZZcanaryZZ"),
		)

		DescribeTable("maps the content loss verdict to its API enum",
			func(loss catalog.ContentLoss, want crosscodexv1.IngestionContentLoss) {
				Expect(catalog.ExportConversionReportProto(catalog.ConversionReport{ContentLoss: loss}).GetContentLoss()).To(Equal(want))
			},
			Entry("undetermined", catalog.ContentLossUndetermined, crosscodexv1.IngestionContentLoss_INGESTION_CONTENT_LOSS_UNDETERMINED),
			Entry("not reported", catalog.ContentLossNotReported, crosscodexv1.IngestionContentLoss_INGESTION_CONTENT_LOSS_NOT_REPORTED),
			Entry("reported", catalog.ContentLossReported, crosscodexv1.IngestionContentLoss_INGESTION_CONTENT_LOSS_REPORTED),
			Entry("unspecified", catalog.ContentLossUnspecified, crosscodexv1.IngestionContentLoss_INGESTION_CONTENT_LOSS_UNSPECIFIED),
			Entry("a value out of range", catalog.ContentLoss(99), crosscodexv1.IngestionContentLoss_INGESTION_CONTENT_LOSS_UNSPECIFIED),
		)

		It("keeps an unset body row count unset and a zero one set", func() {
			zero, seven := int32(0), int32(7)

			out := catalog.ExportConversionReportProto(catalog.ConversionReport{Entries: []catalog.DroppedEntry{
				{Type: "row"}, {Type: "table", BodyRowCount: &zero}, {Type: "table", BodyRowCount: &seven}}})

			Expect(out.GetDroppedEntries()[0].BodyRowCount).To(BeNil())
			Expect(out.GetDroppedEntries()[1].BodyRowCount).NotTo(BeNil())
			Expect(out.GetDroppedEntries()[1].GetBodyRowCount()).To(BeZero())
			Expect(out.GetDroppedEntries()[2].GetBodyRowCount()).To(Equal(int32(7)))
		})

		It("returns each entry's cause and body row count, the cause counts and the body row total of a schema 1.7 import", func() {
			report := droppedReport(
				droppedEntry("table", "2", "header only", withCause("unreadable"), withBodyRowCount("0")),
				droppedEntry("row", "3", "a rejoined header", withCause("rejoin_header")),
				droppedEntry("table", "1", "a table", withCause("unreadable"), withBodyRowCount("7")),
				droppedEntry("row", "4", canary, withCause("unreadable")))

			resp, err := parseWith(reportService(), reportDoc("mapping", report, atSchema("1.7")), "m")

			Expect(err).NotTo(HaveOccurred())
			rep := resp.GetIngestionConversionReport()
			Expect(rep.GetContentLoss()).To(Equal(crosscodexv1.IngestionContentLoss_INGESTION_CONTENT_LOSS_REPORTED))
			Expect(rep.GetMappingContentDropped()).To(BeTrue())
			Expect(rep.GetUnreadableTableBodyRows()).To(Equal(int64(7)))
			var causeCounts []string
			for _, c := range rep.GetDroppedCauseCounts() {
				causeCounts = append(causeCounts, fmt.Sprintf("%s=%d loss=%t", c.GetCause(), c.GetCount(), c.GetLoss()))
			}
			Expect(causeCounts).To(Equal([]string{"rejoin_header=1 loss=false", "unreadable=3 loss=true"}))
			var entries []string
			for _, e := range rep.GetDroppedEntries() {
				body := "unset"
				if e.BodyRowCount != nil {
					body = fmt.Sprint(e.GetBodyRowCount())
				}
				entries = append(entries, e.GetType()+" "+e.GetCause()+" body="+body)
			}
			Expect(entries).To(Equal([]string{
				"row unreadable body=unset", "row rejoin_header body=unset",
				"table unreadable body=0", "table unreadable body=7"}))
		})

		It("returns no cause data for output below schema 1.7 and says its content loss is undetermined", func() {
			resp, err := parseWith(reportService(), reportDoc("mapping", mappingReport), "m")

			Expect(err).NotTo(HaveOccurred())
			rep := resp.GetIngestionConversionReport()
			Expect(rep.GetContentLoss()).To(Equal(crosscodexv1.IngestionContentLoss_INGESTION_CONTENT_LOSS_UNDETERMINED))
			Expect(rep.GetDroppedCauseCounts()).To(BeEmpty())
			Expect(rep.GetUnreadableTableBodyRows()).To(BeZero())
			for _, e := range rep.GetDroppedEntries() {
				Expect(e.GetCause()).To(BeEmpty())
				Expect(e.BodyRowCount).To(BeNil())
			}
		})

		It("logs the verdict word of a schema 1.7 import and neither its causes nor its reasons", func() {
			report := droppedReport(droppedEntry("row", "4", canary, withCause("zzcausezz_unreadable")))

			_, err := parseWith(reportService(), reportDoc("mapping", report, atSchema("1.7")), "m")

			Expect(err).NotTo(HaveOccurred())
			Expect(logs.String()).To(ContainSubstring("content_loss=reported"))
			Expect(logs.String()).NotTo(ContainSubstring("zzcausezz"))
			Expect(logs.String()).NotTo(ContainSubstring("zzcanaryzz"))
		})

		It("logs the dropped total and the verdict, and never a reason", func() {
			_, err := parseWith(reportService(), reportDoc("mapping", mappingReport), "m")

			Expect(err).NotTo(HaveOccurred())
			Expect(logs.String()).To(ContainSubstring("converted document imported by source IDs"))
			Expect(logs.String()).To(ContainSubstring("dropped_total=4"))
			Expect(logs.String()).To(ContainSubstring("mapping_content_dropped=true"))
			Expect(logs.String()).To(ContainSubstring("content_loss=undetermined"))
			Expect(logs.String()).NotTo(ContainSubstring("zzcanaryzz"))
		})
	})

	It("imports ingestion output without an oscal.Structure span", func() {
		tp, err := telemetrytest.NewTestProvider()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(tp.Shutdown(context.Background())).To(Succeed()) })
		data, _ := readIngestionFixture("eurlex-nis2-32022L2555-1.4.json")

		_, err = parseWith(newService(catalog.WithTracer(tp.TracerProvider().Tracer("catalog"))), data, "")

		Expect(err).NotTo(HaveOccurred())
		spans := tp.GetSpans()
		Expect(telemetrytest.FindSpan(spans, "catalog.ParseCatalog")).NotTo(BeNil(), "the tracer must be recording, or the absence check proves nothing")
		for _, sp := range spans {
			Expect(sp.Name()).NotTo(HavePrefix("oscal."))
		}
	})

	Context("when the import would store a catalog with no name", func() {
		namelessDoc := func(title any) []byte {
			return withCatalogMeta(ingestionDoc("1.3",
				withRole(heading("e-1", 1, nil, "Encoding"), "V1", "group", "Encoding", nil, nil),
				withRole(map[string]any{"element_id": "e-4", "content": "Verify one.", "parent_id": "e-1"},
					"V1.1", "control", nil, "Verify that one thing holds.", nil),
			), title, nil)
		}
		realPDF := func() []byte {
			data, _ := readIngestionFixture("nist-sp800-171r3-excerpt-1.4.json")
			return data
		}
		parseNamedErr := func(data []byte, name string) (*crosscodexv1.ParseCatalogResponse, error) {
			GinkgoHelper()
			Expect(stg.Put(context.Background(), docID, bytes.NewReader(data))).To(Succeed())
			resp, err := newService(catalog.WithBus(&natsbustest.Fake{})).ParseCatalog(context.Background(),
				connect.NewRequest(&crosscodexv1.ParseCatalogRequest{
					TenantContext: &crosscodexv1.TenantContext{TenantId: tenantID},
					DocumentId:    docID,
					CatalogName:   name,
				}))
			if err != nil {
				return nil, err
			}
			return resp.Msg, nil
		}

		DescribeTable("refuses it as invalid, says how to fix it and stores nothing",
			func(data []byte) {
				seed()
				cats, ctrls, conts := snapshot()
				bus := &natsbustest.Fake{}

				Expect(stg.Put(context.Background(), docID, bytes.NewReader(data))).To(Succeed())
				_, err := newService(catalog.WithBus(bus)).ParseCatalog(context.Background(),
					connect.NewRequest(&crosscodexv1.ParseCatalogRequest{
						TenantContext: &crosscodexv1.TenantContext{TenantId: tenantID},
						DocumentId:    docID,
					}))

				Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
				Expect(err).To(MatchError(And(
					ContainSubstring("has no title"), ContainSubstring("no catalog name was given"),
					ContainSubstring("crosscodex catalog import --name"), ContainSubstring("catalog_name"),
					ContainSubstring("Nothing was stored"))))
				expectUnchanged(cats, ctrls, conts)
				Expect(bus.Published()).To(BeEmpty())
			},
			Entry("a real PDF conversion without a title", realPDF()),
			Entry("output whose title is null", namelessDoc(nil)),
		)

		It("stores the catalog under the request's name when the output has no title", func() {
			resp, err := parseNamedErr(realPDF(), "NIST SP 800-171r3 (excerpt)")

			Expect(err).NotTo(HaveOccurred())
			Expect(ms.catalogRecords[resp.CatalogId].Name).To(Equal("NIST SP 800-171r3 (excerpt)"))
		})

		It("updates the stored name when the same content is imported again under another name", func() {
			data := realPDF()
			_, err := parseNamedErr(data, "")
			Expect(err).To(HaveOccurred())

			first, err := parseNamedErr(data, "First Name")
			Expect(err).NotTo(HaveOccurred())
			second, err := parseNamedErr(data, "Second Name")
			Expect(err).NotTo(HaveOccurred())

			Expect(second.CatalogId).To(Equal(first.CatalogId))
			Expect(ms.catalogRecords).To(HaveLen(1))
			Expect(ms.catalogRecords[first.CatalogId].Name).To(Equal("Second Name"))
		})
	})

	DescribeTable("refuses an unusable catalog_name before reading the document, naming the fix and storing nothing",
		func(name string) {
			seed()
			cats, ctrls, conts := snapshot()
			data, _ := readIngestionFixture("nist-sp800-171r3-excerpt-1.4.json")
			Expect(stg.Put(context.Background(), docID, bytes.NewReader(data))).To(Succeed())

			_, err := newService().ParseCatalog(context.Background(), connect.NewRequest(&crosscodexv1.ParseCatalogRequest{
				TenantContext: &crosscodexv1.TenantContext{TenantId: tenantID},
				DocumentId:    docID,
				CatalogName:   name,
			}))

			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
			Expect(err).To(MatchError(catalog.ErrInvalidCatalogName))
			expectUnchanged(cats, ctrls, conts)
		},
		Entry("a newline", "Name\nInjected: yes"),
		Entry("markup", "<b>Name</b>"),
		Entry("only whitespace", "   "),
		Entry("more than 200 bytes", strings.Repeat("a", 201)),
	)

	Context("when the output names its own controls and groups (schema 1.3 roles)", func() {
		asvsDoc := func() []byte {
			return withCatalogMeta(ingestionDoc("1.3",
				withRole(heading("e-1", 1, nil, "Encoding"), "V1", "group", "Encoding", nil, nil),
				withRole(heading("e-3", 2, "e-1", "Architecture"), "V1.1", "group", "Architecture", nil, nil),
				withRole(map[string]any{"element_id": "e-4", "content": "Verify one.", "parent_id": "e-3"},
					"V1.1.1", "control", nil, "Verify that one thing holds.", nil),
				withRole(map[string]any{"element_id": "e-5", "content": "Verify two.", "parent_id": "e-3"},
					"V1.1.2", "control", nil, "Verify that two things hold. Also, a second sentence follows here.", nil),
			), "Test Verification Standard", "5.0.0")
		}
		parseNamed := func(svc *catalog.Service, data []byte, name string) *crosscodexv1.ParseCatalogResponse {
			GinkgoHelper()
			Expect(stg.Put(context.Background(), docID, bytes.NewReader(data))).To(Succeed())
			resp, err := svc.ParseCatalog(context.Background(), connect.NewRequest(&crosscodexv1.ParseCatalogRequest{
				TenantContext: &crosscodexv1.TenantContext{TenantId: tenantID},
				DocumentId:    docID,
				CatalogName:   name,
			}))
			Expect(err).NotTo(HaveOccurred())
			return resp.Msg
		}

		It("stores the source's own IDs and groups", func() {
			resp, err := parse(newService(), asvsDoc(), crosscodexv1.CatalogFormat_CATALOG_FORMAT_UNSPECIFIED)
			Expect(err).NotTo(HaveOccurred())

			Expect(ms.controlRecords).To(HaveLen(2))
			Expect(ms.controlRecords).To(HaveKey(resp.CatalogId + "/V1.1.1"))
			Expect(ms.controlRecords).To(HaveKey(resp.CatalogId + "/V1.1.2"))
			Expect(ms.containerRecords).To(HaveLen(2))
			var identifiers []string
			for _, c := range ms.containerRecords {
				identifiers = append(identifiers, c.Identifier)
			}
			Expect(identifiers).To(ConsistOf("V1", "V1.1"))
			Expect(ms.catalogRecords[resp.CatalogId].Format).To(Equal(catalog.FormatIngestion))
			Expect(ms.catalogRecords[resp.CatalogId].ExtractorVersion).To(Equal("1.3"))
		})

		It("names the catalog and its version from the output's metadata", func() {
			resp := parseNamed(newService(), asvsDoc(), "")

			Expect(ms.catalogRecords[resp.CatalogId].Name).To(Equal("Test Verification Standard"))
			Expect(ms.catalogRecords[resp.CatalogId].Version).To(Equal("5.0.0"))
		})

		It("lets the request's catalog_name win over the output's title", func() {
			resp := parseNamed(newService(), asvsDoc(), "Operator Name")

			Expect(ms.catalogRecords[resp.CatalogId].Name).To(Equal("Operator Name"))
			Expect(ms.catalogRecords[resp.CatalogId].Version).To(Equal("5.0.0"))
		})

		DescribeTable("labels a document version from the output's catalog_version",
			func(catalogVersion any, expectLabel func(label string) bool) {
				data := withCatalogMeta(asvsDoc(), "Test Verification Standard", catalogVersion)
				Expect(stg.Put(context.Background(), docID, bytes.NewReader(data))).To(Succeed())

				resp, err := newService().ParseCatalog(context.Background(),
					connect.NewRequest(&crosscodexv1.ParseCatalogRequest{
						TenantContext: &crosscodexv1.TenantContext{TenantId: tenantID},
						DocumentId:    docID,
						DocumentSlug:  "test-verification-standard",
					}))
				Expect(err).NotTo(HaveOccurred())

				Expect(expectLabel(resp.Msg.VersionLabel)).To(BeTrue(), "label %q", resp.Msg.VersionLabel)
			},
			Entry("a catalog_version is the label", "5.0.0", func(l string) bool { return l == "5.0.0" }),
			Entry("a null catalog_version gets the date and hash label", nil, func(l string) bool {
				return regexp.MustCompile(`^\d{4}-\d{2}-\d{2} · [0-9a-f]{6}$`).MatchString(l)
			}),
		)

		DescribeTable("labels a document version from a real release's catalog_version",
			func(fixture, mapping, wantLabel string) {
				data, _ := readIngestionFixture(fixture)
				Expect(stg.Put(context.Background(), docID, bytes.NewReader(data))).To(Succeed())

				resp, err := newService().ParseCatalog(context.Background(),
					connect.NewRequest(&crosscodexv1.ParseCatalogRequest{
						TenantContext:    &crosscodexv1.TenantContext{TenantId: tenantID},
						DocumentId:       docID,
						DocumentSlug:     "release-fixture",
						IngestionMapping: mapping,
					}))
				Expect(err).NotTo(HaveOccurred())

				Expect(resp.Msg.VersionLabel).To(Equal(wantLabel))
			},
			Entry("ASVS 5.0.0 release", "owasp-asvs-5.0.0-excerpt.json", "owasp-asvs-5.0.0-json", "5.0.0"),
			Entry("SP 800-53 Rev. 5 release: a label with a space is valid", "nist-sp800-53r5-excerpt.json", "nist-sp800-53r5-catalog-xlsx", "Revision 5"),
		)

		It("counts the source-ids tier and records it on the span", func() {
			tp, err := telemetrytest.NewTestProvider()
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { Expect(tp.Shutdown(context.Background())).To(Succeed()) })

			parseNamed(newService(catalog.WithTracer(tp.TracerProvider().Tracer("catalog")),
				catalog.WithMeter(tp.MeterProvider().Meter("test"))), asvsDoc(), "")

			Expect(structuredOutcomes(tp)).To(Equal(map[outcome]int64{{"source-ids", "structured"}: 1}))
			span := telemetrytest.FindSpan(tp.GetSpans(), "catalog.ParseCatalog")
			Expect(span).NotTo(BeNil())
			tier, ok := telemetrytest.SpanAttribute(span, "structure.tier")
			Expect(ok).To(BeTrue())
			Expect(tier.AsString()).To(Equal("source-ids"))
		})

		It("imports the ingestion 1.6 contract example by its source IDs", func() {
			tp, err := telemetrytest.NewTestProvider()
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { Expect(tp.Shutdown(context.Background())).To(Succeed()) })
			data, _ := readIngestionFixture("contract-1.6-heading.json")

			resp, err := parseWith(newService(catalog.WithTracer(tp.TracerProvider().Tracer("catalog")),
				catalog.WithMeter(tp.MeterProvider().Meter("test"))), data, "")

			Expect(err).NotTo(HaveOccurred())
			Expect(resp.IngestionStructureMethod).To(Equal("heading"))
			Expect(structuredOutcomes(tp)).To(Equal(map[outcome]int64{{"ingestion_heading", "structured"}: 1}))
			classes, parents := map[string]string{}, map[string]string{}
			for _, c := range ms.controlRecords {
				classes[c.Identifier], parents[c.Identifier] = c.Class, c.ParentID
			}
			Expect(classes).To(Equal(map[string]string{
				"sec-1.a": oscal.ClassSection, "sec-1.a.1": oscal.ClassSection,
				"sec-1.a.1.i": oscal.ClassRequirement, "sec-1.a.1.ii": oscal.ClassRequirement,
				"sec-1.a.2": oscal.ClassRequirement, "sec-1.b": oscal.ClassRequirement,
			}))
			Expect(parents).To(Equal(map[string]string{
				"sec-1.a": "", "sec-1.a.1": "sec-1.a", "sec-1.a.1.i": "sec-1.a.1",
				"sec-1.a.1.ii": "sec-1.a.1", "sec-1.a.2": "sec-1.a", "sec-1.b": "",
			}))
			Expect(ms.containerRecords).To(BeEmpty())
			Expect(ms.catalogRecords[resp.CatalogId].ContentHash).To(Equal(
				"28b29a6536598cf93736255a3a6b932df05b3a1638122359c1764e30a430a26d"))
		})

		It("ignores 1.6 document-source metadata on output with roles", func() {
			tp, err := telemetrytest.NewTestProvider()
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { Expect(tp.Shutdown(context.Background())).To(Succeed()) })
			data := withMappingRecord(withStructureMethod(ingestionDoc("1.6",
				withRole(map[string]any{"element_id": "e-1", "content": "One."}, "c1", "control", nil, "One.", nil)),
				"mapping"))
			var doc map[string]any
			Expect(json.Unmarshal(data, &doc)).To(Succeed())
			meta := doc["metadata"].(map[string]any)
			source := meta["source"].(map[string]any)
			source["kind"], source["format"], source["node_count"] = "document", "pdf", 1
			meta["dropped"] = []any{map[string]any{"type": "section", "page": 3, "reason": "mapping path not read"}}
			data, err = json.Marshal(doc)
			Expect(err).NotTo(HaveOccurred())

			resp, err := parseWith(newService(catalog.WithTracer(tp.TracerProvider().Tracer("catalog")),
				catalog.WithMeter(tp.MeterProvider().Meter("test"))), data, "m")

			Expect(err).NotTo(HaveOccurred())
			Expect(resp.IngestionStructureMethod).To(Equal("mapping"))
			Expect(ms.controlRecords).To(HaveLen(1))
			Expect(ms.controlRecords).To(HaveKey(resp.CatalogId + "/c1"))
			Expect(structuredOutcomes(tp)).To(Equal(map[outcome]int64{{"ingestion_mapping", "structured"}: 1}))
		})

		It("fails closed without leaking detail when a group has no children, and stores nothing", func() {
			seed()
			cats, ctrls, conts := snapshot()
			data := ingestionDoc("1.3",
				withRole(heading("e-1", 1, nil, "Sensitive heading"), "SID-1", "group", "Sensitive title", nil, nil))
			tp, err := telemetrytest.NewTestProvider()
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { Expect(tp.Shutdown(context.Background())).To(Succeed()) })

			_, err = parse(newService(catalog.WithMeter(tp.MeterProvider().Meter("test"))),
				data, crosscodexv1.CatalogFormat_CATALOG_FORMAT_UNSPECIFIED)

			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInternal))
			Expect(err).To(MatchError(ContainSubstring("the server logged the cause")))
			Expect(err).NotTo(MatchError(ContainSubstring("SID-1")))
			Expect(structuredOutcomes(tp)).To(Equal(map[outcome]int64{{"none", "invalid_output"}: 1}))
			expectUnchanged(cats, ctrls, conts)
		})

		It("blames the converter when the items clash, and stores nothing", func() {
			seed()
			cats, ctrls, conts := snapshot()
			data := ingestionDoc("1.3",
				withRole(map[string]any{"element_id": "e-1", "content": "One."}, "dup", "control", nil, "One.", nil),
				withRole(map[string]any{"element_id": "e-2", "content": "Two."}, "dup", "control", nil, "Two.", nil))

			_, err := parse(newService(),
				data, crosscodexv1.CatalogFormat_CATALOG_FORMAT_UNSPECIFIED)

			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
			Expect(err).To(MatchError(And(
				ContainSubstring(`share the ID "dup"`),
				ContainSubstring("re-run the conversion"),
				ContainSubstring("Nothing was stored"),
			)))
			expectUnchanged(cats, ctrls, conts)
		})
	})

	Context("when the import names a mapping", func() {
		const (
			asvsMapping = "owasp-asvs-5.0.0-json"
			asvsSHA     = "de791a43657db03a3a728c4ec1bc14b31d400c0cfe70958fbe7d958847a0ec36"
		)
		parseMapped := func(svc *catalog.Service, documentID string, data []byte, mapping, slug string) (*crosscodexv1.ParseCatalogResponse, error) {
			GinkgoHelper()
			Expect(stg.Put(context.Background(), documentID, bytes.NewReader(data))).To(Succeed())
			resp, err := svc.ParseCatalog(context.Background(), connect.NewRequest(&crosscodexv1.ParseCatalogRequest{
				TenantContext:    &crosscodexv1.TenantContext{TenantId: tenantID},
				DocumentId:       documentID,
				IngestionMapping: mapping,
				DocumentSlug:     slug,
				CatalogName:      fixtureCatalogName,
			}))
			if err != nil {
				return nil, err
			}
			return resp.Msg, nil
		}
		// withProcessingTime returns doc with metadata.processing_time_ms replaced.
		withProcessingTime := func(doc []byte, ms float64) []byte {
			GinkgoHelper()
			var m map[string]any
			Expect(json.Unmarshal(doc, &m)).To(Succeed())
			m["metadata"].(map[string]any)["processing_time_ms"] = ms
			out, err := json.Marshal(m)
			Expect(err).NotTo(HaveOccurred())
			return out
		}

		It("keeps one catalog across conversions that differ only in timing", func() {
			data, _ := readIngestionFixture("owasp-asvs-5.0.0-excerpt.json")
			meta, err := catalog.AdaptIngestionOutput(data)
			Expect(err).NotTo(HaveOccurred())
			svc := newService()

			first, err := parseMapped(svc, "documents/d-1/structured.json", data, asvsMapping, "")
			Expect(err).NotTo(HaveOccurred())
			controls := len(ms.controlRecords)
			second, err := parseMapped(svc, "documents/d-2/structured.json", withProcessingTime(data, 1234.5), asvsMapping, "")
			Expect(err).NotTo(HaveOccurred())

			Expect(second.CatalogId).To(Equal(first.CatalogId))
			Expect(ms.catalogRecords).To(HaveLen(1))
			Expect(ms.catalogRecords[first.CatalogId].ContentHash).To(Equal(meta.ContentHash))
			Expect(ms.controlRecords).To(HaveLen(controls))
			Expect(ms.catalogRecords[first.CatalogId].ObjectPath).To(Equal("documents/d-2/structured.json"))
		})

		It("does not supersede or re-version a document re-imported after a timing-only change", func() {
			data, _ := readIngestionFixture("owasp-asvs-5.0.0-excerpt.json")
			svc := newService()

			first, err := parseMapped(svc, "documents/d-1/structured.json", data, asvsMapping, "asvs")
			Expect(err).NotTo(HaveOccurred())
			second, err := parseMapped(svc, "documents/d-2/structured.json", withProcessingTime(data, 1234.5), asvsMapping, "asvs")
			Expect(err).NotTo(HaveOccurred())

			Expect(second.SupersededCatalogId).To(BeEmpty())
			Expect(second.CatalogId).To(Equal(first.CatalogId))
			Expect(second.Version).To(Equal(first.Version))
		})

		It("returns the mapping sha256", func() {
			data, _ := readIngestionFixture("owasp-asvs-5.0.0-excerpt.json")

			resp, err := parseMapped(newService(), docID, data, asvsMapping, "")

			Expect(err).NotTo(HaveOccurred())
			Expect(resp.GetIngestionMappingSha256()).To(Equal(asvsSHA))
		})

		It("leaves the mapping sha256 empty when no mapping was requested", func() {
			data, _ := readIngestionFixture("nist-sp800-171r3-excerpt-1.4.json")

			resp, err := parseMapped(newService(), docID, data, "", "")

			Expect(err).NotTo(HaveOccurred())
			Expect(resp.GetIngestionMappingSha256()).To(BeEmpty())
		})

		DescribeTable("refuses a mapping the output did not use",
			func(fixture, requested, named string) {
				seed()
				cats, ctrls, conts := snapshot()
				data, _ := readIngestionFixture(fixture)

				_, err := parseMapped(newService(), docID, data, requested, "")

				Expect(connect.CodeOf(err)).To(Equal(connect.CodeFailedPrecondition))
				Expect(err).To(MatchError(And(
					ContainSubstring(fmt.Sprintf("mapping %q", requested)),
					ContainSubstring(fmt.Sprintf("%q", named)),
					ContainSubstring("re-run the conversion"),
					ContainSubstring("Nothing was stored"),
				)))
				expectUnchanged(cats, ctrls, conts)
				_, getErr := stg.Get(context.Background(), docID)
				Expect(getErr).NotTo(HaveOccurred())
			},
			Entry("a mapping requested but the output names none", "nist-sp800-171r3-excerpt-1.4.json", "owasp-asvs-5.0.0-json", ""),
			Entry("no mapping requested but the output names one", "owasp-asvs-5.0.0-excerpt.json", "", "owasp-asvs-5.0.0-json"),
			Entry("a different mapping requested", "owasp-asvs-5.0.0-excerpt.json", "other-mapping", "owasp-asvs-5.0.0-json"),
		)

		It("refuses a mapping with OSCAL content, and stores nothing", func() {
			seed()
			cats, ctrls, conts := snapshot()
			data, err := os.ReadFile(filepath.Join("..", "..", "pkg", "oscal", "testdata", "minimal_catalog.json"))
			Expect(err).NotTo(HaveOccurred())

			_, err = parseMapped(newService(), docID, data, "x", "")

			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
			Expect(err).To(MatchError(And(
				ContainSubstring("applies only to converted structured sources"),
				ContainSubstring("Nothing was stored"),
			)))
			expectUnchanged(cats, ctrls, conts)
		})
	})

	DescribeTable("fails closed without leaking detail, and counts it, when the converted document cannot be read",
		func(data []byte, hidden string) {
			seed()
			cats, ctrls, conts := snapshot()
			tp, err := telemetrytest.NewTestProvider()
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { Expect(tp.Shutdown(context.Background())).To(Succeed()) })

			_, err = parse(newService(catalog.WithMeter(tp.MeterProvider().Meter("test"))),
				data, crosscodexv1.CatalogFormat_CATALOG_FORMAT_UNSPECIFIED)

			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInternal))
			Expect(structuredOutcomes(tp)).To(Equal(map[outcome]int64{{"none", "invalid_output"}: 1}))
			Expect(err).To(MatchError(ContainSubstring("the server logged the cause")))
			Expect(err).NotTo(MatchError(ContainSubstring(hidden)))
			expectUnchanged(cats, ctrls, conts)
		},
		Entry("output breaking the schema", ingestionDoc("1.0", map[string]any{"content": "  "}), "elements[0]"),
	)

	Context("when the output is schema 1.4 and says how it was structured", func() {
		const (
			guessed1_4 = "eurlex-nis2-32022L2555-1.4.json"
			mapped1_4  = "owasp-asvs-5.0.0-excerpt-1.4.json"
		)
		DescribeTable("rejects source-declared controls that cannot form a tree, with advice that fits who structured them",
			func(version, method string, wantAdvice, forbidAdvice string) {
				seed()
				cats, ctrls, conts := snapshot()
				data := ingestionDoc(version,
					withRole(map[string]any{"element_id": "e-1", "content": "One."}, "c1", "control", nil, "One.", nil),
					withRole(map[string]any{"element_id": "e-2", "content": "Two."}, "c1", "control", nil, "Two.", nil))
				if method != "" {
					data = withStructureMethod(data, method)
				}

				_, err := parseWith(newService(), data, "")

				Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
				Expect(err).To(MatchError(ContainSubstring(`share the ID "c1"`)))
				Expect(err).To(MatchError(ContainSubstring(wantAdvice)))
				Expect(err).NotTo(MatchError(ContainSubstring(forbidAdvice)))
				Expect(err).To(MatchError(ContainSubstring("Nothing was stored")))
				expectUnchanged(cats, ctrls, conts)
			},
			Entry("a guessed heading structure", "1.4", "heading",
				"report it as an ingestion service bug", "fix the mapping"),
			Entry("a guessed table structure", "1.4", "table",
				"import it with a document mapping (--mapping <id>, API field ingestion_mapping) if the ingestion server has one for it", "re-run the conversion"),
			Entry("a guessed pattern structure", "1.4", "pattern",
				"does not form a catalog tree", "fix the mapping"),
			Entry("a 1.3 source-ID output keeps the mapping advice", "1.3", "",
				"re-run the conversion or fix the mapping", "ingestion service bug"),
		)

		DescribeTable("accepts a guessed structure",
			func(fixture, mapping, wantMethod string, wantControls int) {
				data, _ := readIngestionFixture(fixture)

				resp, err := parseWith(newService(), data, mapping)

				Expect(err).NotTo(HaveOccurred())
				Expect(resp.IngestionStructureMethod).To(Equal(wantMethod))
				Expect(ms.controlRecords).To(HaveLen(wantControls))
			},
			Entry("guessed1_4 with no mapping gives method heading and 36 controls", guessed1_4, "", "heading", 36),
			Entry("mapped1_4 with mapping owasp-asvs-5.0.0-json gives method mapping and 43 controls", mapped1_4, "owasp-asvs-5.0.0-json", "mapping", 43),
		)

		DescribeTable("labels the structuring tier on the metric and the span",
			func(data func() []byte, wantTier string) {
				tp, err := telemetrytest.NewTestProvider()
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(func() { Expect(tp.Shutdown(context.Background())).To(Succeed()) })

				_, err = parseWith(newService(
					catalog.WithTracer(tp.TracerProvider().Tracer("catalog")),
					catalog.WithMeter(tp.MeterProvider().Meter("test"))), data(), "")

				Expect(err).NotTo(HaveOccurred())
				Expect(structuredOutcomes(tp)).To(Equal(map[outcome]int64{{wantTier, "structured"}: 1}))
				span := telemetrytest.FindSpan(tp.GetSpans(), "catalog.ParseCatalog")
				Expect(span).NotTo(BeNil())
				tier, ok := telemetrytest.SpanAttribute(span, "structure.tier")
				Expect(ok).To(BeTrue())
				Expect(tier.AsString()).To(Equal(wantTier))
			},
			Entry("a 1.4 output that carries a method", func() []byte {
				data, _ := readIngestionFixture(guessed1_4)
				return data
			}, "ingestion_heading"),
			Entry("a 1.3 output with roles keeps source-ids", func() []byte {
				return ingestionDoc("1.3",
					withRole(map[string]any{"element_id": "e-1", "content": "One."}, "c1", "control", nil, "One.", nil))
			}, "source-ids"),
		)

		DescribeTable("reports the method in the response",
			func(fixture, mapping, want string) {
				data, _ := readIngestionFixture(fixture)

				resp, err := parseWith(newService(), data, mapping)

				Expect(err).NotTo(HaveOccurred())
				Expect(resp.IngestionStructureMethod).To(Equal(want))
			},
			Entry("a guessed 1.4 structure", guessed1_4, "", "heading"),
			Entry("a mapped 1.4 structure", mapped1_4, "owasp-asvs-5.0.0-json", "mapping"),
			Entry("a 1.3 output, which has no method", "owasp-asvs-5.0.0-excerpt.json", "owasp-asvs-5.0.0-json", ""),
		)

		DescribeTable("reports the HTML profile the conversion applied, and only that",
			func(fixture string, wantProfile bool) {
				data, _ := readIngestionFixture(fixture)

				resp, err := parseWith(newService(), data, "")

				Expect(err).NotTo(HaveOccurred())
				if wantProfile {
					// The expected pair is read from the fixture itself.
					var fixtureMeta struct {
						Metadata struct {
							HTMLProfile struct {
								ID     string `json:"id"`
								SHA256 string `json:"sha256"`
							} `json:"html_profile"`
						} `json:"metadata"`
					}
					Expect(json.Unmarshal(data, &fixtureMeta)).To(Succeed())
					Expect(fixtureMeta.Metadata.HTMLProfile.ID).NotTo(BeEmpty())
					Expect(resp.IngestionHtmlProfile).To(Equal(fixtureMeta.Metadata.HTMLProfile.ID))
					Expect(resp.IngestionHtmlProfileSha256).To(Equal(fixtureMeta.Metadata.HTMLProfile.SHA256))
				} else {
					Expect(resp.IngestionHtmlProfile).To(BeEmpty())
					Expect(resp.IngestionHtmlProfileSha256).To(BeEmpty())
				}
			},
			Entry("a 1.4 HTML conversion", guessed1_4, true),
			Entry("a PDF conversion, which applies no profile", "nist-sp800-171r3-excerpt-1.4.json", false),
		)

		DescribeTable("refuses an HTML profile id outside ingestion's rule, withholding the cause, and stores nothing",
			func(fixture, badID string) {
				seed()
				cats, ctrls, conts := snapshot()
				data, _ := readIngestionFixture(fixture)
				quoted, err := json.Marshal(badID)
				Expect(err).NotTo(HaveOccurred())
				data = bytes.Replace(data, []byte(`"id": "eur-lex-oj"`), append([]byte(`"id": `), quoted...), 1)

				_, err = parseWith(newService(), data, "")

				// ParseCatalog withholds the cause (CWE-209) and logs it; the
				// adapter spec asserts the actionable message itself.
				Expect(connect.CodeOf(err)).To(Equal(connect.CodeInternal))
				Expect(err).To(MatchError(ContainSubstring("the server logged the cause")))
				Expect(err).NotTo(MatchError(ContainSubstring("html_profile")))
				Expect(err.Error()).NotTo(ContainSubstring(badID))
				expectUnchanged(cats, ctrls, conts)
			},
			Entry("an uppercase id at schema 1.4", guessed1_4, "EUR-LEX"),
			Entry("an id with a space at schema 1.4", guessed1_4, "eur lex"),
			Entry("an id with a control character at schema 1.4", guessed1_4, "eur\u0007lex"),
			Entry("a leading hyphen at schema 1.4", guessed1_4, "-eur-lex"),
			Entry("129 bytes at schema 1.4", guessed1_4, strings.Repeat("a", 129)),
			Entry("an uppercase id below schema 1.4", "eurlex-nis2-32022L2555.json", "EUR-LEX"),
			Entry("129 bytes below schema 1.4", "eurlex-nis2-32022L2555.json", strings.Repeat("a", 129)),
		)

		It("accepts an HTML profile id of exactly 128 bytes", func() {
			data, _ := readIngestionFixture(guessed1_4)
			id := strings.Repeat("a", 128)
			data = bytes.Replace(data, []byte(`"id": "eur-lex-oj"`), []byte(`"id": "`+id+`"`), 1)

			resp, err := parseWith(newService(), data, "")

			Expect(err).NotTo(HaveOccurred())
			Expect(resp.IngestionHtmlProfile).To(Equal(id))
		})

		It("leaves the HTML profile empty for OSCAL", func() {
			data, err := os.ReadFile(filepath.Join("..", "..", "pkg", "oscal", "testdata", "minimal_catalog.json"))
			Expect(err).NotTo(HaveOccurred())

			resp, err := parseWith(newService(), data, "")

			Expect(err).NotTo(HaveOccurred())
			Expect(resp.IngestionHtmlProfile).To(BeEmpty())
			Expect(resp.IngestionHtmlProfileSha256).To(BeEmpty())
		})

		It("leaves the method empty for OSCAL", func() {
			data, err := os.ReadFile(filepath.Join("..", "..", "pkg", "oscal", "testdata", "minimal_catalog.json"))
			Expect(err).NotTo(HaveOccurred())

			resp, err := parseWith(newService(), data, "")

			Expect(err).NotTo(HaveOccurred())
			Expect(resp.IngestionStructureMethod).To(BeEmpty())
		})
	})

	It("treats ingestion-shaped JSON as any other unsupported document when ingestion import is off, and stores nothing", func() {
		seed()
		cats, ctrls, conts := snapshot()
		data, _ := readIngestionFixture("nist-sp800-171r3-excerpt-1.4.json")

		_, err := parse(newService(catalog.WithIngestionImport(false)), data, crosscodexv1.CatalogFormat_CATALOG_FORMAT_UNSPECIFIED)

		Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
		Expect(err).To(MatchError(connect.NewError(connect.CodeInvalidArgument,
			catalog.UnsupportedFormatError(crosscodexv1.CatalogFormat_CATALOG_FORMAT_UNSPECIFIED, data)).Error()))
		expectUnchanged(cats, ctrls, conts)
	})

	DescribeTable("keeps the unsupported-format error for other documents",
		func(data []byte, format crosscodexv1.CatalogFormat, advice string) {
			_, err := parse(newService(), data, format)

			Expect(connect.CodeOf(err)).To(Equal(connect.CodeInvalidArgument))
			Expect(err).To(MatchError(ContainSubstring(catalog.UnsupportedFormatError(format, data).Error())))
			Expect(err).To(MatchError(ContainSubstring(advice)))
			Expect(ms.catalogRecords).To(BeEmpty())
		},
		Entry("plain text", []byte("Some requirement text.\nAnother line."),
			crosscodexv1.CatalogFormat_CATALOG_FORMAT_UNSPECIFIED, "not valid JSON"),
		Entry("JSON with only one of the ingestion keys", []byte(`{"schema_version":"1.0"}`),
			crosscodexv1.CatalogFormat_CATALOG_FORMAT_UNSPECIFIED, `no top-level "catalog" object`),
		Entry("ingestion output declared Gemara", ingestionDoc("1.0", map[string]any{}),
			crosscodexv1.CatalogFormat_CATALOG_FORMAT_GEMARA, "Gemara catalogs cannot be imported yet"),
		Entry("ingestion output declared OSCAL", ingestionDoc("1.0", map[string]any{}),
			crosscodexv1.CatalogFormat_CATALOG_FORMAT_OSCAL, `no top-level "catalog" object`),
	)
})
