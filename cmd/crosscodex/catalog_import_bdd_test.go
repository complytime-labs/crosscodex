package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	connectrpc "connectrpc.com/connect"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	"github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1/crosscodexv1connect"
)

// importGateway answers StreamDocument with a fixed response; every other
// RPC is unimplemented.
type importGateway struct {
	crosscodexv1connect.UnimplementedGatewayServiceHandler
	resp *pb.SubmitDocumentResponse
	// metadata records the first message of the last stream.
	metadata *pb.StreamDocumentMetadata
	// content records the chunks of the last stream, concatenated.
	content []byte
	// catalogs answers ListCatalogs.
	catalogs []*pb.Catalog
}

func (g *importGateway) GetCatalog(context.Context, *connectrpc.Request[pb.GetCatalogRequest]) (*connectrpc.Response[pb.GetCatalogResponse], error) {
	return connectrpc.NewResponse(&pb.GetCatalogResponse{Catalog: g.catalogs[0]}), nil
}

func (g *importGateway) ListCatalogs(context.Context, *connectrpc.Request[pb.ListCatalogsRequest]) (*connectrpc.Response[pb.ListCatalogsResponse], error) {
	return connectrpc.NewResponse(&pb.ListCatalogsResponse{Catalogs: g.catalogs}), nil
}

func (g *importGateway) StreamDocument(_ context.Context, stream *connectrpc.ClientStream[pb.StreamDocumentChunk]) (*connectrpc.Response[pb.SubmitDocumentResponse], error) {
	for stream.Receive() {
		if m := stream.Msg().GetMetadata(); m != nil {
			g.metadata = m
		}
		g.content = append(g.content, stream.Msg().GetChunk()...)
	}
	if err := stream.Err(); err != nil {
		return nil, err
	}
	return connectrpc.NewResponse(g.resp), nil
}

func textlessControls(n int, partNames ...string) []*pb.TextlessControl {
	out := make([]*pb.TextlessControl, n)
	for i := range out {
		out[i] = &pb.TextlessControl{Identifier: fmt.Sprintf("C-%d", i+1), PartNames: partNames}
	}
	return out
}

var _ = Describe("catalog import reporting", func() {
	run := func(resp *pb.SubmitDocumentResponse, extra ...string) string {
		path, handler := crosscodexv1connect.NewGatewayServiceHandler(&importGateway{resp: resp})
		mux := http.NewServeMux()
		mux.Handle(path, handler)
		srv := httptest.NewServer(mux)
		DeferCleanup(srv.Close)

		file := filepath.Join(GinkgoT().TempDir(), "cat.json")
		Expect(os.WriteFile(file, []byte(`{}`), 0o600)).To(Succeed())

		root := &cobra.Command{Use: "crosscodex"}
		root.PersistentFlags().Bool("json", false, "")
		root.PersistentFlags().Bool("plain", false, "")
		root.PersistentFlags().Bool("no-color", false, "")
		root.AddCommand(newCatalogCmd(&cliState{client: crosscodexv1connect.NewGatewayServiceClient(srv.Client(), srv.URL)}))
		stdout, _, err := execute(root, append([]string{"catalog", "import", file}, extra...)...)
		Expect(err).NotTo(HaveOccurred())
		return stdout
	}

	It("names the first ten textless controls, the rest as a count, and the fix", func() {
		out := run(&pb.SubmitDocumentResponse{
			DocumentId: "doc-1", CatalogId: "cat-1",
			TextlessControls: textlessControls(12, "overview", "guidance"),
		}, "--plain")
		Expect(out).To(ContainSubstring("12 controls have no requirement text and will not be analysed: " +
			"C-1, C-2, C-3, C-4, C-5, C-6, C-7, C-8, C-9, C-10, and 2 more.\n"))
		Expect(out).To(ContainSubstring("Their parts are named: guidance, overview. " +
			"If one of these holds the requirement, add it to catalog.requirement_part_names and re-import.\n"))
	})

	It("lists every identifier without a remainder when there are ten or fewer", func() {
		out := run(&pb.SubmitDocumentResponse{
			DocumentId: "doc-1", CatalogId: "cat-1",
			TextlessControls: textlessControls(2, "overview"),
		}, "--plain")
		Expect(out).To(ContainSubstring("2 controls have no requirement text and will not be analysed: C-1, C-2.\n"))
		Expect(out).NotTo(ContainSubstring("more"))
	})

	It("says nothing about parts when no textless control has any", func() {
		out := run(&pb.SubmitDocumentResponse{
			DocumentId: "doc-1", CatalogId: "cat-1",
			TextlessControls: textlessControls(1),
		}, "--plain")
		Expect(out).To(ContainSubstring("1 control has no requirement text and will not be analysed: C-1.\n"))
		Expect(out).NotTo(ContainSubstring("Their parts are named"))
	})

	It("escapes control characters in catalog-derived identifiers and part names", func() {
		out := run(&pb.SubmitDocumentResponse{
			DocumentId: "doc-1", CatalogId: "cat-1",
			TextlessControls: []*pb.TextlessControl{{Identifier: "AC-1\x1b[31m", PartNames: []string{"over\nview"}}},
		}, "--plain")
		Expect(out).NotTo(ContainSubstring("\x1b"))
		Expect(out).To(ContainSubstring(`AC-1\x1b[31m.`))
		Expect(out).To(ContainSubstring(`Their parts are named: over\nview. If one`))
		Expect(strings.Split(strings.TrimSuffix(out, "\n"), "\n")).To(HaveLen(6), "no injected line break")
	})

	DescribeTable("escapes non-printable runes that unicode.IsControl misses and keeps printable text",
		func(identifier, want string) {
			out := run(&pb.SubmitDocumentResponse{
				DocumentId: "doc-1", CatalogId: "cat-1",
				TextlessControls: []*pb.TextlessControl{{Identifier: identifier}},
			}, "--plain")
			Expect(out).To(ContainSubstring("analysed: " + want + ".\n"))
		},
		Entry("a bidi override is escaped", "AC\u202e-1", `AC\u202e-1`),
		Entry("a zero-width space is escaped", "AC\u200b-1", `AC\u200b-1`),
		Entry("a C1 control is escaped", "AC\u0085-1", `AC\u0085-1`),
		Entry("a line separator is escaped", "AC\u2028-1", `AC\u2028-1`),
		Entry("a non-ASCII printable name is unchanged", "Übersicht 1", "Übersicht 1"),
	)

	It("prints no warning when every control has text", func() {
		out := run(&pb.SubmitDocumentResponse{DocumentId: "doc-1", CatalogId: "cat-1"}, "--plain")
		Expect(out).To(ContainSubstring("Catalog ID: cat-1"))
		Expect(out).NotTo(ContainSubstring("no requirement text"))
		Expect(out).NotTo(ContainSubstring("Their parts"))
	})

	It("emits the full list in JSON", func() {
		out := run(&pb.SubmitDocumentResponse{
			DocumentId: "doc-1", CatalogId: "cat-1",
			TextlessControls: textlessControls(12, "overview"),
		}, "--json")
		var got struct {
			CatalogID        string `json:"catalog_id"`
			DocumentID       string `json:"document_id"`
			TextlessControls []struct {
				Identifier string   `json:"identifier"`
				PartNames  []string `json:"part_names"`
			} `json:"textless_controls"`
		}
		Expect(json.Unmarshal([]byte(out), &got)).To(Succeed())
		Expect(got.CatalogID).To(Equal("cat-1"))
		Expect(got.DocumentID).To(Equal("doc-1"))
		Expect(got.TextlessControls).To(HaveLen(12))
		Expect(got.TextlessControls[11].Identifier).To(Equal("C-12"))
		Expect(got.TextlessControls[0].PartNames).To(Equal([]string{"overview"}))
	})

	DescribeTable("reports how ingestion structured the document, without internal IDs to decode",
		func(method string, args []string, want ...string) {
			out := run(&pb.SubmitDocumentResponse{DocumentId: "doc-1", CatalogId: "cat-1", IngestionStructureMethod: method},
				append([]string{"--plain"}, args...)...)
			for _, line := range want {
				Expect(out).To(ContainSubstring(line))
			}
		},
		Entry("a guessed heading structure names the method and the document-mapping route", "heading", nil,
			"Structure: guessed by ingestion (heading); for the document's own IDs, import it with --mapping <id>, a document mapping registered on the ingestion server\n"),
		Entry("a guessed table structure names its method", "table", nil, "Structure: guessed by ingestion (table);"),
		Entry("a mapped import names the mapping the user passed", "mapping", []string{"--mapping", "owasp-asvs-5.0.0-json"},
			"Structure: from mapping owasp-asvs-5.0.0-json\n"),
		Entry("an escape sequence in the method cannot reach the terminal", "head\x1b[31ming", nil, `(head\x1b[31ming)`),
	)

	DescribeTable("prints no structure line for an OSCAL or Gemara import, or one that sent no method",
		func(args ...string) {
			out := run(&pb.SubmitDocumentResponse{DocumentId: "doc-1", CatalogId: "cat-1"}, append([]string{"--plain"}, args...)...)
			Expect(out).NotTo(ContainSubstring("Structure:"))
		},
		Entry("no mapping"),
		Entry("a mapping that produced no method", "--mapping", "owasp-asvs-5.0.0-json"),
	)

	It("carries the structure method in JSON, and omits it when there is none", func() {
		out := run(&pb.SubmitDocumentResponse{DocumentId: "doc-1", CatalogId: "cat-1", IngestionStructureMethod: "pattern"}, "--json")
		Expect(out).To(ContainSubstring(`"ingestion_structure_method": "pattern"`))
		out = run(&pb.SubmitDocumentResponse{DocumentId: "doc-1", CatalogId: "cat-1"}, "--json")
		Expect(out).NotTo(ContainSubstring("ingestion_structure_method"))
	})

	Describe("what the conversion left out", func() {
		lossReport := func() *pb.IngestionConversionReport {
			return &pb.IngestionConversionReport{
				DroppedCounts: []*pb.IngestionDroppedCount{{Type: "row", Count: 1}, {Type: "table", Count: 1}},
				DroppedEntries: []*pb.IngestionDroppedEntry{
					{Type: "row", Page: 1, Reason: "row 1 of table 1 does not match the ID pattern of document.tables[0]; not read"},
					{Type: "table", Page: 2, Reason: "table matches the headers of document.tables[0] but has 5 columns, not 6; its rows were not read"},
				},
				StructureWarnings:     []string{"mapping_rows_dropped"},
				MappingContentDropped: true,
			}
		}
		runReport := func(report *pb.IngestionConversionReport, args ...string) string {
			return run(&pb.SubmitDocumentResponse{
				DocumentId: "doc-1", CatalogId: "cat-1", IngestionStructureMethod: "mapping",
				IngestionConversionReport: report,
			}, append([]string{"--plain", "--mapping", "m-1"}, args...)...)
		}

		It("lists each type with its count, warns when the verdict is set, and names the warning codes", func() {
			out := runReport(lossReport())
			Expect(out).To(ContainSubstring("Structure: from mapping m-1\n" +
				"Warning: the converter reported content the mapping could not read. That content was not imported; compare the catalog with the document before relying on it.\n" +
				"Left out during conversion:\n" +
				"  row: 1\n" +
				"    page 1: row 1 of table 1 does not match the ID pattern of document.tables[0]; not read\n" +
				"  table: 1\n" +
				"    page 2: table matches the headers of document.tables[0] but has 5 columns, not 6; its rows were not read\n" +
				"Conversion warnings: mapping_rows_dropped\n"))
		})

		It("prints routine entries without a Warning line", func() {
			report := &pb.IngestionConversionReport{
				DroppedCounts:  []*pb.IngestionDroppedCount{{Type: "furniture", Count: 1}},
				DroppedEntries: []*pb.IngestionDroppedEntry{{Type: "furniture", Page: 3, Reason: "running footer"}},
			}
			out := runReport(report)
			Expect(out).To(ContainSubstring("Left out during conversion:\n  furniture: 1\n    page 3: running footer\n"))
			Expect(out).NotTo(ContainSubstring("Warning:"))
			Expect(out).NotTo(ContainSubstring("Conversion warnings:"))
		})

		It("prints three entries of a type, then how many more its count holds", func() {
			report := &pb.IngestionConversionReport{
				DroppedCounts:           []*pb.IngestionDroppedCount{{Type: "row", Count: 45}},
				DroppedEntriesTruncated: true,
			}
			for i := 1; i <= 20; i++ {
				report.DroppedEntries = append(report.DroppedEntries, &pb.IngestionDroppedEntry{Type: "row", Page: int32(i), Reason: fmt.Sprintf("reason %d", i)})
			}
			out := runReport(report)
			Expect(out).To(ContainSubstring("  row: 45\n    page 1: reason 1\n    page 2: reason 2\n    page 3: reason 3\n    ... and 42 more\n"))
			Expect(out).NotTo(ContainSubstring("reason 4"))
		})

		It("prints every type, so a noisy one cannot hide a rare one", func() {
			report := &pb.IngestionConversionReport{
				DroppedCounts: []*pb.IngestionDroppedCount{{Type: "furniture", Count: 30}, {Type: "table", Count: 1}},
			}
			for i := 1; i <= 20; i++ {
				report.DroppedEntries = append(report.DroppedEntries, &pb.IngestionDroppedEntry{Type: "furniture", Page: int32(i), Reason: "footer"})
			}
			report.DroppedEntries = append(report.DroppedEntries, &pb.IngestionDroppedEntry{Type: "table", Page: 9, Reason: "unreadable table"})
			out := runReport(report)
			Expect(out).To(ContainSubstring("  furniture: 30\n"))
			Expect(out).To(ContainSubstring("  table: 1\n    page 9: unreadable table\n"))
		})

		It("prints an entry with no page as no page", func() {
			report := &pb.IngestionConversionReport{
				DroppedCounts:  []*pb.IngestionDroppedCount{{Type: "paragraph", Count: 1}},
				DroppedEntries: []*pb.IngestionDroppedEntry{{Type: "paragraph", Reason: "too short"}},
			}
			Expect(runReport(report)).To(ContainSubstring("  paragraph: 1\n    no page: too short\n"))
		})

		It("prints only the count line of a type that carries no entry", func() {
			report := &pb.IngestionConversionReport{DroppedCounts: []*pb.IngestionDroppedCount{{Type: "row", Count: 4}}}
			out := runReport(report)
			Expect(out).To(ContainSubstring("  row: 4\n"))
			Expect(out).NotTo(ContainSubstring("more"))
		})

		It("prints warnings with no entry as the Conversion warnings line alone", func() {
			out := runReport(&pb.IngestionConversionReport{StructureWarnings: []string{"w_a", "w_b"}})
			Expect(out).To(ContainSubstring("Conversion warnings: w_a, w_b\n"))
			Expect(out).NotTo(ContainSubstring("Left out during conversion:"))
		})

		DescribeTable("prints no conversion lines",
			func(report *pb.IngestionConversionReport) {
				out := runReport(report)
				Expect(out).NotTo(ContainSubstring("Left out during conversion:"))
				Expect(out).NotTo(ContainSubstring("Conversion warnings:"))
				Expect(out).NotTo(ContainSubstring("Warning:"))
			},
			Entry("an empty report", &pb.IngestionConversionReport{}),
			Entry("no report", nil),
		)

		It("escapes control sequences in a type, a reason and a warning code", func() {
			report := &pb.IngestionConversionReport{
				DroppedCounts:     []*pb.IngestionDroppedCount{{Type: "ro\x1b[31mw", Count: 1}},
				DroppedEntries:    []*pb.IngestionDroppedEntry{{Type: "ro\x1b[31mw", Page: 1, Reason: "re\x1b[31mason"}},
				StructureWarnings: []string{"wa\x1b[31mrn"},
			}
			out := runReport(report)
			Expect(out).NotTo(ContainSubstring("\x1b"))
			Expect(out).To(ContainSubstring(`ro\x1b[31mw: 1`))
			Expect(out).To(ContainSubstring(`re\x1b[31mason`))
			Expect(out).To(ContainSubstring(`wa\x1b[31mrn`))
		})

		It("carries the report in JSON, with the page omitted when 0", func() {
			report := lossReport()
			report.DroppedEntries = append(report.DroppedEntries, &pb.IngestionDroppedEntry{Type: "table", Reason: "no page here"})
			out := runReport(report, "--json")
			var got struct {
				Report map[string]any `json:"ingestion_conversion_report"`
			}
			Expect(json.Unmarshal([]byte(out), &got)).To(Succeed())
			Expect(got.Report).To(HaveKeyWithValue("dropped_counts", ConsistOf(
				map[string]any{"type": "row", "count": float64(1)},
				map[string]any{"type": "table", "count": float64(1)})))
			Expect(got.Report).To(HaveKeyWithValue("dropped_entries", ConsistOf(
				map[string]any{"type": "row", "page": float64(1), "reason": "row 1 of table 1 does not match the ID pattern of document.tables[0]; not read"},
				map[string]any{"type": "table", "page": float64(2), "reason": "table matches the headers of document.tables[0] but has 5 columns, not 6; its rows were not read"},
				map[string]any{"type": "table", "reason": "no page here"})))
			Expect(got.Report).To(HaveKeyWithValue("dropped_entries_truncated", false))
			Expect(got.Report).To(HaveKeyWithValue("structure_warnings", ConsistOf("mapping_rows_dropped")))
			Expect(got.Report).To(HaveKeyWithValue("mapping_content_dropped", true))
		})

		It("emits an empty report as an object with empty arrays, never null", func() {
			out := runReport(&pb.IngestionConversionReport{}, "--json")
			var got struct {
				Report map[string]any `json:"ingestion_conversion_report"`
			}
			Expect(json.Unmarshal([]byte(out), &got)).To(Succeed())
			Expect(got.Report).To(HaveKeyWithValue("dropped_counts", BeEmpty()))
			Expect(got.Report).To(HaveKeyWithValue("dropped_entries", BeEmpty()))
			Expect(got.Report).To(HaveKeyWithValue("structure_warnings", BeEmpty()))
			Expect(got.Report).To(HaveKeyWithValue("dropped_entries_truncated", false))
			Expect(got.Report).To(HaveKeyWithValue("mapping_content_dropped", false))
			Expect(out).NotTo(ContainSubstring("null"))
		})

		It("omits the report from JSON when the server sent none", func() {
			Expect(runReport(nil, "--json")).NotTo(ContainSubstring("ingestion_conversion_report"))
		})

		Describe("the content-loss verdict and per-entry causes", func() {
			const (
				causeWarning = "Warning: the converter lost content it could not read or export (export_failed: 1, unreadable: 2). That content was not imported; compare the catalog with the document before relying on it.\n"
				bareWarning  = "Warning: the converter lost content it could not read or export. That content was not imported; compare the catalog with the document before relying on it.\n"
				oldWarning   = "Warning: the converter reported content the mapping could not read. That content was not imported; compare the catalog with the document before relying on it.\n"
				note         = "Note: this import has no per-entry causes (the converter output or the server predates ingestion schema 1.7), so content the converter lost is only detected for --mapping imports. Upgrade the ingestion service.\n"
			)
			causeCounts := func() []*pb.IngestionDroppedCauseCount {
				return []*pb.IngestionDroppedCauseCount{
					{Cause: "unreadable", Count: 2, Loss: true},
					{Cause: "rejoin_header", Count: 5, Loss: false},
					{Cause: "export_failed", Count: 1, Loss: true},
				}
			}
			verdictLines := func(out string) []string {
				var lines []string
				for _, l := range strings.Split(out, "\n") {
					if strings.HasPrefix(l, "Warning:") || strings.HasPrefix(l, "Note:") {
						lines = append(lines, l+"\n")
					}
				}
				return lines
			}

			DescribeTable("prints exactly the verdict line the content_loss value selects",
				func(loss pb.IngestionContentLoss, mappingDropped bool, counts []*pb.IngestionDroppedCauseCount, want ...string) {
					out := runReport(&pb.IngestionConversionReport{
						ContentLoss: loss, MappingContentDropped: mappingDropped, DroppedCauseCounts: counts,
					})
					if len(want) == 0 {
						Expect(verdictLines(out)).To(BeEmpty())
						return
					}
					Expect(verdictLines(out)).To(Equal(want))
				},
				Entry("reported lists the loss causes sorted, ignoring the others",
					pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_REPORTED, false, causeCounts(), causeWarning),
				Entry("reported sorts loss causes by cause, not by the formatted line",
					pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_REPORTED, false,
					[]*pb.IngestionDroppedCauseCount{{Cause: "a0", Count: 2, Loss: true}, {Cause: "a", Count: 1, Loss: true}},
					"Warning: the converter lost content it could not read or export (a: 1, a0: 2). That content was not imported; compare the catalog with the document before relying on it.\n"),
				Entry("reported with the legacy flag set still prints only the new warning",
					pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_REPORTED, true, causeCounts(), causeWarning),
				Entry("reported with no loss cause omits the parenthetical",
					pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_REPORTED, true, []*pb.IngestionDroppedCauseCount{{Cause: "rejoin_header", Count: 5}}, bareWarning),
				Entry("not reported prints no verdict line",
					pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_NOT_REPORTED, false, causeCounts()[1:2]),
				Entry("not reported hides the legacy flag too",
					pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_NOT_REPORTED, true, nil),
				Entry("undetermined with the legacy flag prints today's warning",
					pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_UNDETERMINED, true, nil, oldWarning),
				Entry("unspecified with the legacy flag prints today's warning",
					pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_UNSPECIFIED, true, nil, oldWarning),
				Entry("an unknown enum value with the legacy flag prints today's warning",
					pb.IngestionContentLoss(99), true, nil, oldWarning),
				Entry("undetermined without the flag prints the note",
					pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_UNDETERMINED, false, nil, note),
				Entry("unspecified without the flag prints the note",
					pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_UNSPECIFIED, false, nil, note),
				Entry("an unknown enum value without the flag prints the note",
					pb.IngestionContentLoss(99), false, nil, note),
			)

			It("puts the dropped-whole rows line directly after the verdict line", func() {
				out := runReport(&pb.IngestionConversionReport{
					ContentLoss:             pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_REPORTED,
					DroppedCauseCounts:      causeCounts(),
					UnreadableTableBodyRows: 14,
					DroppedCounts:           []*pb.IngestionDroppedCount{{Type: "table", Count: 1}},
				})
				Expect(out).To(ContainSubstring(causeWarning +
					"Rows in tables dropped whole: 14 (rows of the document, not controls)\n" +
					"Left out during conversion:\n"))
			})

			It("puts the rows line where the verdict line would be when there is none", func() {
				out := runReport(&pb.IngestionConversionReport{
					ContentLoss:             pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_NOT_REPORTED,
					UnreadableTableBodyRows: 14,
					DroppedCounts:           []*pb.IngestionDroppedCount{{Type: "table", Count: 1}},
				})
				Expect(out).To(ContainSubstring("Structure: from mapping m-1\n" +
					"Rows in tables dropped whole: 14 (rows of the document, not controls)\n" +
					"Left out during conversion:\n"))
			})

			It("prints no rows line when the total is 0", func() {
				out := runReport(&pb.IngestionConversionReport{ContentLoss: pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_REPORTED, DroppedCauseCounts: causeCounts()})
				Expect(out).NotTo(ContainSubstring("Rows in tables dropped whole"))
			})

			It("prints a cause, and body rows when counted, on the entry line", func() {
				one, zero, many := int32(1), int32(0), int32(14)
				out := runReport(&pb.IngestionConversionReport{
					ContentLoss:        pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_REPORTED,
					DroppedCauseCounts: causeCounts(),
					DroppedCounts:      []*pb.IngestionDroppedCount{{Type: "table", Count: 3}, {Type: "row", Count: 1}, {Type: "paragraph", Count: 1}},
					DroppedEntries: []*pb.IngestionDroppedEntry{
						{Type: "table", Page: 2, Reason: "r2", Cause: "unreadable", BodyRowCount: &many},
						{Type: "table", Page: 3, Reason: "r3", Cause: "unreadable", BodyRowCount: &one},
						{Type: "table", Page: 4, Reason: "r4", Cause: "unreadable", BodyRowCount: &zero},
						{Type: "row", Page: 5, Reason: "r5", Cause: "rejoin_header"},
						{Type: "paragraph", Reason: "r6", Cause: "unreadable"},
					},
				})
				Expect(out).To(ContainSubstring("    page 2 (unreadable, 14 body rows): r2\n"))
				Expect(out).To(ContainSubstring("    page 3 (unreadable, 1 body row): r3\n"))
				Expect(out).To(ContainSubstring("    page 4 (unreadable, 0 body rows): r4\n"))
				Expect(out).To(ContainSubstring("    page 5 (rejoin_header): r5\n"))
				Expect(out).To(ContainSubstring("    no page (unreadable): r6\n"))
			})

			It("escapes control sequences in a cause, in the summary and on the entry line", func() {
				out := runReport(&pb.IngestionConversionReport{
					ContentLoss:        pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_REPORTED,
					DroppedCauseCounts: []*pb.IngestionDroppedCauseCount{{Cause: "un\x1b[31mreadable", Count: 1, Loss: true}},
					DroppedCounts:      []*pb.IngestionDroppedCount{{Type: "table", Count: 1}},
					DroppedEntries:     []*pb.IngestionDroppedEntry{{Type: "table", Page: 1, Reason: "r", Cause: "un\x1b[31mreadable"}},
				})
				Expect(out).NotTo(ContainSubstring("\x1b"))
				Expect(out).To(ContainSubstring(`(un\x1b[31mreadable: 1)`))
				Expect(out).To(ContainSubstring(`page 1 (un\x1b[31mreadable): r`))
			})

			It("prints no verdict or rows line for an import with no conversion report", func() {
				out := runReport(nil)
				Expect(out).NotTo(ContainSubstring("Warning:"))
				Expect(out).NotTo(ContainSubstring("Note:"))
				Expect(out).NotTo(ContainSubstring("Rows in tables dropped whole"))
			})

			DescribeTable("names the verdict in JSON",
				func(loss pb.IngestionContentLoss, want string) {
					out := runReport(&pb.IngestionConversionReport{ContentLoss: loss}, "--json")
					var got struct {
						Report map[string]any `json:"ingestion_conversion_report"`
					}
					Expect(json.Unmarshal([]byte(out), &got)).To(Succeed())
					Expect(got.Report).To(HaveKeyWithValue("content_loss", want))
				},
				Entry("reported", pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_REPORTED, "reported"),
				Entry("not reported", pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_NOT_REPORTED, "not_reported"),
				Entry("undetermined", pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_UNDETERMINED, "undetermined"),
				Entry("unspecified as undetermined", pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_UNSPECIFIED, "undetermined"),
				Entry("an unknown enum value as undetermined", pb.IngestionContentLoss(99), "undetermined"),
			)

			It("carries cause counts, the rows total and entry causes in JSON", func() {
				zero := int32(0)
				out := runReport(&pb.IngestionConversionReport{
					ContentLoss:             pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_REPORTED,
					DroppedCauseCounts:      causeCounts()[:2],
					UnreadableTableBodyRows: 14,
					DroppedEntries: []*pb.IngestionDroppedEntry{
						{Type: "table", Page: 2, Reason: "a", Cause: "unreadable", BodyRowCount: &zero},
						{Type: "row", Page: 3, Reason: "b"},
					},
				}, "--json")
				var got struct {
					Report map[string]any `json:"ingestion_conversion_report"`
				}
				Expect(json.Unmarshal([]byte(out), &got)).To(Succeed())
				Expect(got.Report).To(HaveKeyWithValue("dropped_cause_counts", ConsistOf(
					map[string]any{"cause": "unreadable", "count": float64(2), "loss": true},
					map[string]any{"cause": "rejoin_header", "count": float64(5), "loss": false})))
				Expect(got.Report).To(HaveKeyWithValue("unreadable_table_body_rows", float64(14)))
				Expect(got.Report).To(HaveKeyWithValue("dropped_entries", ConsistOf(
					map[string]any{"type": "table", "page": float64(2), "reason": "a", "cause": "unreadable", "body_row_count": float64(0)},
					map[string]any{"type": "row", "page": float64(3), "reason": "b"})))
			})

			It("emits an empty cause list and a zero rows total, never null, for a report without causes", func() {
				out := runReport(&pb.IngestionConversionReport{}, "--json")
				var got struct {
					Report map[string]any `json:"ingestion_conversion_report"`
				}
				Expect(json.Unmarshal([]byte(out), &got)).To(Succeed())
				Expect(got.Report).To(HaveKeyWithValue("dropped_cause_counts", BeEmpty()))
				Expect(got.Report).To(HaveKeyWithValue("unreadable_table_body_rows", float64(0)))
				Expect(out).NotTo(ContainSubstring("null"))
			})
		})
	})

	It("emits an empty array, not null, when nothing is textless", func() {
		out := run(&pb.SubmitDocumentResponse{DocumentId: "doc-1", CatalogId: "cat-1"}, "--json")
		Expect(out).To(ContainSubstring(`"textless_controls": []`))
	})
})

// serveCatalogCmd starts gw and returns a runner for `catalog` CLI args
// against it; an import is given a file holding content as its argument.
func serveCatalogCmd(gw *importGateway, content []byte) func(args ...string) (string, error) {
	return serveCatalogCmdFile(gw, "cat.json", content)
}

// serveCatalogCmdFile is serveCatalogCmd with the imported file's name chosen
// by the spec.
func serveCatalogCmdFile(gw *importGateway, name string, content []byte) func(args ...string) (string, error) {
	path, handler := crosscodexv1connect.NewGatewayServiceHandler(gw)
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	srv := httptest.NewServer(mux)
	DeferCleanup(srv.Close)

	file := filepath.Join(GinkgoT().TempDir(), name)
	Expect(os.WriteFile(file, content, 0o600)).To(Succeed())

	return func(args ...string) (string, error) {
		root := &cobra.Command{Use: "crosscodex"}
		root.PersistentFlags().Bool("json", false, "")
		root.PersistentFlags().Bool("plain", false, "")
		root.PersistentFlags().Bool("no-color", false, "")
		root.AddCommand(newCatalogCmd(&cliState{client: crosscodexv1connect.NewGatewayServiceClient(srv.Client(), srv.URL)}))
		full := append([]string{"catalog"}, args...)
		if full[1] == "import" {
			full = append(full[:2], append([]string{file}, full[2:]...)...)
		}
		stdout, _, err := execute(root, full...)
		return stdout, err
	}
}

var _ = Describe("catalog import format hint", func() {
	resp := &pb.SubmitDocumentResponse{DocumentId: "d", CatalogId: "c"}
	catalogJSON := []byte(`{"catalog":{"uuid":"u","metadata":{"title":"T"}}}`)

	DescribeTable("sends OSCAL only for OSCAL model JSON unless --raw, and the file unchanged",
		func(content []byte, want pb.CatalogFormat, args ...string) {
			gw := &importGateway{resp: resp}
			_, err := serveCatalogCmd(gw, content)(append([]string{"import", "--plain"}, args...)...)
			Expect(err).NotTo(HaveOccurred())
			Expect(gw.metadata.GetCatalogFormat()).To(Equal(want))
			Expect(gw.content).To(Equal(content))
		},
		Entry("OSCAL catalog JSON: OSCAL", catalogJSON, pb.CatalogFormat_CATALOG_FORMAT_OSCAL),
		Entry("OSCAL profile JSON: OSCAL, so the server explains it is not a catalog",
			[]byte(`{"profile":{"uuid":"u"}}`), pb.CatalogFormat_CATALOG_FORMAT_OSCAL),
		Entry("PDF bytes: unspecified, so the server detects and converts",
			[]byte("%PDF-1.7\n%\xe2\xe3\xcf\xd3\n1 0 obj\n"), pb.CatalogFormat_CATALOG_FORMAT_UNSPECIFIED),
		Entry("non-OSCAL JSON: unspecified", []byte(`{"elements":[]}`), pb.CatalogFormat_CATALOG_FORMAT_UNSPECIFIED),
		Entry("--raw on OSCAL catalog JSON: unspecified", catalogJSON, pb.CatalogFormat_CATALOG_FORMAT_UNSPECIFIED, "--raw"),
	)

	It("says in --help that documents need ingestion configured on the server", func() {
		out, err := serveCatalogCmd(&importGateway{resp: resp}, catalogJSON)("import", "--help")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("PDF, DOCX, HTML"))
		Expect(out).To(ContainSubstring("ingestion.address"))
		Expect(out).NotTo(ContainSubstring("Only OSCAL JSON is accepted"))
	})
})

var _ = Describe("catalog import content type", func() {
	resp := &pb.SubmitDocumentResponse{DocumentId: "d", CatalogId: "c"}

	// The ingestion service recognises PDF, DOCX and most HTML from the bytes,
	// but plain text and XHTML only from the declared type.
	DescribeTable("declares the type the file's extension names",
		func(name, want string) {
			gw := &importGateway{resp: resp}
			_, err := serveCatalogCmdFile(gw, name, []byte("1.1 The system shall log sign-ins.\n"))("import", "--plain")
			Expect(err).NotTo(HaveOccurred())
			Expect(gw.metadata.GetContentMetadata().GetMimeType()).To(Equal(want))
		},
		Entry("plain text", "policy.txt", "text/plain"),
		Entry("HTML", "policy.html", "text/html"),
		Entry("HTML, short extension", "policy.htm", "text/html"),
		Entry("XHTML", "policy.xhtml", "application/xhtml+xml"),
		Entry("PDF", "policy.pdf", "application/pdf"),
		Entry("DOCX", "policy.docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document"),
		Entry("JSON", "source.json", "application/json"),
		Entry("CSV", "source.csv", "text/csv"),
		Entry("XLSX", "source.xlsx", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"),
		Entry("an upper-case extension", "POLICY.TXT", "text/plain"),
		Entry("only the last extension counts", "policy.html.txt", "text/plain"),
	)

	DescribeTable("declares no type for a file whose extension names none",
		func(name string) {
			gw := &importGateway{resp: resp}
			_, err := serveCatalogCmdFile(gw, name, []byte("1.1 The system shall log sign-ins.\n"))("import", "--plain")
			Expect(err).NotTo(HaveOccurred())
			Expect(gw.metadata.GetContentMetadata().GetMimeType()).To(BeEmpty())
		},
		Entry("no extension", "policy"),
		Entry("an unknown extension", "policy.bin"),
	)
})

var _ = Describe("catalog import of a structured source", func() {
	resp := &pb.SubmitDocumentResponse{DocumentId: "d", CatalogId: "c"}

	DescribeTable("sends --mapping to the server and lets it detect the format",
		func(content []byte, args ...string) {
			gw := &importGateway{resp: resp}
			_, err := serveCatalogCmd(gw, content)(append([]string{"import", "--plain", "--mapping", "owasp-asvs-5.0.0-json"}, args...)...)
			Expect(err).NotTo(HaveOccurred())
			Expect(gw.metadata.GetIngestionMapping()).To(Equal("owasp-asvs-5.0.0-json"))
			Expect(gw.metadata.GetCatalogFormat()).To(Equal(pb.CatalogFormat_CATALOG_FORMAT_UNSPECIFIED))
			Expect(gw.content).To(Equal(content))
		},
		Entry("structured JSON", []byte(`{"chapters":[]}`)),
		Entry("JSON that looks like OSCAL is still read through the mapping",
			[]byte(`{"catalog":{"uuid":"u","metadata":{"title":"T"}}}`)),
		Entry("with --document", []byte(`{"chapters":[]}`), "--document", "asvs"),
	)

	It("sends no mapping without --mapping", func() {
		gw := &importGateway{resp: resp}
		_, err := serveCatalogCmd(gw, []byte(`{}`))("import", "--plain")
		Expect(err).NotTo(HaveOccurred())
		Expect(gw.metadata.GetIngestionMapping()).To(BeEmpty())
	})

	DescribeTable("rejects a malformed --mapping before uploading, saying how to fix it",
		func(mapping string) {
			gw := &importGateway{resp: resp}
			_, err := serveCatalogCmd(gw, []byte(`{}`))("import", "--plain", "--mapping", mapping)
			Expect(err).To(MatchError(ContainSubstring("--mapping: invalid mapping")))
			Expect(err).To(MatchError(ContainSubstring("lowercase letters and digits")))
			Expect(gw.metadata).To(BeNil(), "nothing was sent")
		},
		Entry("uppercase", "OWASP-ASVS"),
		Entry("a file name with a slash", "maps/asvs"),
		Entry("too long", strings.Repeat("a", 129)),
	)

	It("explains --mapping in --help", func() {
		out, err := serveCatalogCmd(&importGateway{resp: resp}, []byte(`{}`))("import", "--help")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("--mapping"))
		Expect(out).To(ContainSubstring("JSON, CSV or XLSX"))
		Expect(out).To(ContainSubstring("registered on the ingestion server"))
		Expect(out).To(ContainSubstring("owasp-asvs-5.0.0-json"))
	})
})

var _ = Describe("catalog import --name", func() {
	serve := func(gw *importGateway) func(args ...string) (string, error) {
		return serveCatalogCmd(gw, []byte(`{}`))
	}
	resp := &pb.SubmitDocumentResponse{DocumentId: "d", CatalogId: "c"}

	It("sends the name as catalog_name", func() {
		gw := &importGateway{resp: resp}

		_, err := serve(gw)("import", "--plain", "--name", "Acme Secure Development Policy")

		Expect(err).NotTo(HaveOccurred())
		Expect(gw.metadata.GetCatalogName()).To(Equal("Acme Secure Development Policy"))
	})

	It("sends no catalog_name when --name is not given", func() {
		gw := &importGateway{resp: resp}

		_, err := serve(gw)("import", "--plain")

		Expect(err).NotTo(HaveOccurred())
		Expect(gw.metadata.GetCatalogName()).To(BeEmpty())
	})

	DescribeTable("rejects an unusable name before uploading, saying how to fix it",
		func(wantInErr, name string) {
			gw := &importGateway{resp: resp}

			_, err := serve(gw)("import", "--plain", "--name", name)

			Expect(err).To(MatchError(And(ContainSubstring("--name"), ContainSubstring(wantInErr))))
			Expect(gw.metadata).To(BeNil(), "nothing was sent")
		},
		Entry("a name with a newline", "control character", "a\nb"),
		Entry("a name with markup", "markup character", "<b>x</b>"),
		Entry("a name of only spaces", "blank", "   "),
		Entry("a name over 200 bytes", "at most 200 bytes", strings.Repeat("a", 201)),
	)

	It("explains in --help when the name is needed and that it overrides the title", func() {
		out, err := serve(&importGateway{resp: resp})("import", "--help")

		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("--name"))
		Expect(out).To(ContainSubstring("no title"))
		Expect(out).To(ContainSubstring("overrides"))
	})
})

var _ = Describe("catalog import under a document", func() {
	// serve starts a gateway fake and returns a runner for CLI args against it.
	serve := func(gw *importGateway) func(args ...string) (string, error) {
		return serveCatalogCmd(gw, []byte(`{}`))
	}

	versioned := &pb.SubmitDocumentResponse{
		DocumentId: "doc-2", CatalogId: "cat-2",
		Version:             "acme-sdlc @ 2026 rev B (2026-11-21 · abc123)",
		SupersededCatalogId: "cat-1",
		ChangeReport: &pb.ChangeReport{
			Added: []string{"N-1", "N-2"}, Removed: []string{"O-1"}, Changed: []string{"C-1", "C-2", "C-3"},
		},
	}

	It("sends the document slug and version label to the server", func() {
		gw := &importGateway{resp: versioned}
		run := serve(gw)
		_, err := run("import", "--plain", "--document", "acme-sdlc", "--version-label", "2026 rev B")
		Expect(err).NotTo(HaveOccurred())
		Expect(gw.metadata.GetDocumentSlug()).To(Equal("acme-sdlc"))
		Expect(gw.metadata.GetVersionLabel()).To(Equal("2026 rev B"))
	})

	It("prints the version, what it superseded and the change counts", func() {
		out, err := serve(&importGateway{resp: versioned})("import", "--plain", "--document", "acme-sdlc")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("Version: acme-sdlc @ 2026 rev B (2026-11-21 · abc123)\n"))
		Expect(out).To(ContainSubstring("Supersedes: cat-1\n"))
		Expect(out).To(ContainSubstring("Changes: 2 added, 1 removed, 3 changed\n"))
	})

	It("warns that identifiers are unstable instead of presenting an edit history", func() {
		resp := &pb.SubmitDocumentResponse{
			DocumentId: "d", CatalogId: "c", Version: "s @ l (d · h)", SupersededCatalogId: "p",
			ChangeReport: &pb.ChangeReport{Added: []string{"A"}, Removed: []string{"B"}, IdsUnstable: true},
		}
		out, err := serve(&importGateway{resp: resp})("import", "--plain", "--document", "s")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("share too few identifiers"))
	})

	It("prints no version lines for an unversioned import", func() {
		out, err := serve(&importGateway{resp: &pb.SubmitDocumentResponse{DocumentId: "d", CatalogId: "c"}})("import", "--plain")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("Version:"))
		Expect(out).NotTo(ContainSubstring("Supersedes:"))
		Expect(out).NotTo(ContainSubstring("Changes:"))
	})

	It("prints no change line for the first version of a document", func() {
		resp := &pb.SubmitDocumentResponse{DocumentId: "d", CatalogId: "c", Version: "s @ l (d · h)"}
		out, err := serve(&importGateway{resp: resp})("import", "--plain", "--document", "s")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("Version: s @ l (d · h)\n"))
		Expect(out).NotTo(ContainSubstring("Changes:"))
	})

	It("emits version, superseded catalog and the change report in JSON", func() {
		out, err := serve(&importGateway{resp: versioned})("import", "--json", "--document", "acme-sdlc")
		Expect(err).NotTo(HaveOccurred())
		var got struct {
			VersionDisplay      string `json:"version_display"`
			SupersededCatalogID string `json:"superseded_catalog_id"`
			ChangeReport        *struct {
				Added       []string `json:"added"`
				Removed     []string `json:"removed"`
				Changed     []string `json:"changed"`
				IDsUnstable bool     `json:"ids_unstable"`
			} `json:"change_report"`
		}
		Expect(json.Unmarshal([]byte(out), &got)).To(Succeed())
		Expect(got.VersionDisplay).To(Equal("acme-sdlc @ 2026 rev B (2026-11-21 · abc123)"))
		Expect(out).NotTo(ContainSubstring(`"version":`), "version_display is the only version key")
		Expect(got.SupersededCatalogID).To(Equal("cat-1"))
		Expect(got.ChangeReport.Added).To(Equal([]string{"N-1", "N-2"}))
		Expect(got.ChangeReport.Removed).To(Equal([]string{"O-1"}))
		Expect(got.ChangeReport.Changed).To(Equal([]string{"C-1", "C-2", "C-3"}))
	})

	It("omits the change report from JSON when there is none", func() {
		out, err := serve(&importGateway{resp: &pb.SubmitDocumentResponse{DocumentId: "d", CatalogId: "c"}})("import", "--json")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).NotTo(ContainSubstring("change_report"))
	})

	DescribeTable("rejects bad input before uploading, saying how to fix it",
		func(wantInErr string, args ...string) {
			gw := &importGateway{resp: versioned}
			_, err := serve(gw)(append([]string{"import", "--plain"}, args...)...)
			Expect(err).To(MatchError(ContainSubstring(wantInErr)))
			Expect(gw.metadata).To(BeNil(), "nothing was sent")
		},
		Entry("an uppercase slug", "document slug", "--document", "Acme"),
		Entry("a slug with a space", "document slug", "--document", "acme sdlc"),
		Entry("a label with markup", "markup character", "--document", "acme", "--version-label", "<b>x</b>"),
		Entry("a label with a newline", "control character", "--document", "acme", "--version-label", "a\nb"),
		Entry("a label without a document", "--version-label requires --document", "--version-label", "x"),
	)

	It("documents both flags in --help", func() {
		out, err := serve(&importGateway{resp: versioned})("import", "--help")
		Expect(err).NotTo(HaveOccurred())
		Expect(out).To(ContainSubstring("--document"))
		Expect(out).To(ContainSubstring("--version-label"))
	})

	Describe("list and inspect", func() {
		created := &pb.AuditMetadata{CreatedAt: timestamppb.New(time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC))}
		provenance := &pb.ProvenanceMetadata{LineageMetadata: map[string]string{"content_hash": "abcdef0123456789"}}
		cats := []*pb.Catalog{
			{CatalogId: "cat-v", Name: "SDLC", Format: pb.CatalogFormat_CATALOG_FORMAT_OSCAL, ControlCount: 3,
				DocumentSlug: "acme-sdlc", VersionLabel: "2026 rev B", Current: true, Audit: created, Provenance: provenance},
			{CatalogId: "cat-u", Name: "Plain", Format: pb.CatalogFormat_CATALOG_FORMAT_OSCAL, ControlCount: 1},
		}

		It("lists a versioned catalog in the display form and an unversioned one as before", func() {
			out, err := serve(&importGateway{catalogs: cats})("list", "--plain")
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(ContainSubstring("acme-sdlc @ 2026 rev B (2026-11-21 · abcdef)"))
			Expect(out).To(MatchRegexp(`cat-u\s+Plain\s+1\s+OSCAL\s*\n`))
		})

		Describe("a long catalog name", func() {
			long := strings.Repeat("Security and Privacy Controls for Information Systems ", 4)
			longCat := func() *pb.Catalog {
				return &pb.Catalog{CatalogId: "cat-long", Name: long, Format: pb.CatalogFormat_CATALOG_FORMAT_OSCAL, ControlCount: 7}
			}

			It("is cut with an ellipsis in the text table, so CONTROLS and FORMAT stay on screen, and the ID is never cut", func() {
				out, err := serve(&importGateway{catalogs: []*pb.Catalog{longCat()}})("list", "--plain")
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(MatchRegexp(`cat-long\s+\S.{0,58}…\s+7\s+OSCAL\s*\n`))
				Expect(out).NotTo(ContainSubstring(long))
				for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
					Expect(utf8.RuneCountInString(line)).To(BeNumerically("<", 100), line)
				}
			})

			It("leaves a name at the limit and a short name unchanged", func() {
				exact := strings.Repeat("n", 60)
				out, err := serve(&importGateway{catalogs: []*pb.Catalog{{CatalogId: "a", Name: exact}, {CatalogId: "b", Name: "Plain"}}})("list", "--plain")
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(ContainSubstring(exact + " "))
				Expect(out).NotTo(ContainSubstring("…"))
			})

			It("cuts by characters, not bytes", func() {
				name := strings.Repeat("é", 80)
				out, err := serve(&importGateway{catalogs: []*pb.Catalog{{CatalogId: "a", Name: name}}})("list", "--plain")
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(ContainSubstring(strings.Repeat("é", 59) + "…"))
				Expect(utf8.ValidString(out)).To(BeTrue())
			})

			It("keeps the full name in --json and in catalog inspect", func() {
				out, err := serve(&importGateway{catalogs: []*pb.Catalog{longCat()}})("list", "--json")
				Expect(err).NotTo(HaveOccurred())
				var got []map[string]any
				Expect(json.Unmarshal([]byte(out), &got)).To(Succeed())
				Expect(got[0]).To(HaveKeyWithValue("name", long))

				out, err = serve(&importGateway{catalogs: []*pb.Catalog{longCat()}})("inspect", "--plain", "cat-long")
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(ContainSubstring("Catalog: " + long))
			})

			It("says in --help that the name is cut and where the full name is", func() {
				out, err := serve(&importGateway{})("list", "--help")
				Expect(err).NotTo(HaveOccurred())
				Expect(out).To(And(ContainSubstring("60 characters"), ContainSubstring("--json"), ContainSubstring("catalog inspect <id>")))
			})
		})

		It("marks the current version of a document", func() {
			out, err := serve(&importGateway{catalogs: cats})("list", "--plain")
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(MatchRegexp(`cat-v.*\(current\)`))
			Expect(out).NotTo(MatchRegexp(`cat-u.*current`))
		})

		It("escapes control characters in a slug or label from the server", func() {
			hostile := &pb.Catalog{CatalogId: "x", DocumentSlug: "a\x1b[31m", VersionLabel: "b\nc", Audit: created, Provenance: provenance}
			out, err := serve(&importGateway{catalogs: []*pb.Catalog{hostile}})("list", "--plain")
			Expect(err).NotTo(HaveOccurred())
			Expect(out).NotTo(ContainSubstring("\x1b"))
			Expect(strings.Count(out, "\n")).To(Equal(2), "header and one row only")
		})

		It("inspects a versioned catalog with its version, currency and predecessor", func() {
			withPrev := &pb.Catalog{CatalogId: "cat-v", DocumentSlug: "acme-sdlc", VersionLabel: "rev B", SupersedesCatalogId: "cat-prev",
				Current: true, Audit: created, Provenance: provenance}
			out, err := serve(&importGateway{catalogs: []*pb.Catalog{withPrev}})("inspect", "--plain", "cat-v")
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(ContainSubstring("Document version: acme-sdlc @ rev B (2026-11-21 · abcdef)\n"))
			Expect(out).To(ContainSubstring("Current: true\n"))
			Expect(out).To(ContainSubstring("Supersedes: cat-prev\n"))
		})

		It("inspects a versioned catalog in JSON with the same document keys as list", func() {
			full := &pb.Catalog{CatalogId: "cat-v", DocumentSlug: "acme-sdlc", VersionLabel: "rev B", SupersedesCatalogId: "cat-prev",
				LinkMethod: "declared", Current: true, Audit: created, Provenance: provenance}
			out, err := serve(&importGateway{catalogs: []*pb.Catalog{full}})("inspect", "--json", "cat-v")
			Expect(err).NotTo(HaveOccurred())
			var got map[string]any
			Expect(json.Unmarshal([]byte(out), &got)).To(Succeed())
			Expect(got).To(HaveKeyWithValue("version_display", "acme-sdlc @ rev B (2026-11-21 · abcdef)"))
			Expect(got).To(HaveKeyWithValue("supersedes_catalog_id", "cat-prev"))
			Expect(got).To(HaveKeyWithValue("link_method", "declared"))
		})

		It("inspects an unversioned catalog without document lines", func() {
			out, err := serve(&importGateway{catalogs: cats[1:]})("inspect", "--plain", "cat-u")
			Expect(err).NotTo(HaveOccurred())
			Expect(out).NotTo(ContainSubstring("Document version"))
			Expect(out).NotTo(ContainSubstring("Current:"))
		})

		It("lists and inspects a converted document without the raw enum name", func() {
			converted := []*pb.Catalog{{CatalogId: "cat-c", Name: "Policy", ControlCount: 2}}
			out, err := serve(&importGateway{catalogs: converted})("list", "--plain")
			Expect(err).NotTo(HaveOccurred())
			Expect(out).NotTo(ContainSubstring("CATALOG_FORMAT"))
			Expect(out).To(MatchRegexp(`cat-c\s+Policy\s+2\s+converted document\s*\n`))

			out, err = serve(&importGateway{catalogs: converted})("inspect", "--plain", "cat-c")
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(ContainSubstring("Format: converted document\n"))
			Expect(out).To(ContainSubstring("Version: not recorded\n"))
		})

		It("inspects a catalog with a recorded version as before", func() {
			out, err := serve(&importGateway{catalogs: []*pb.Catalog{{CatalogId: "cat-o", Format: pb.CatalogFormat_CATALOG_FORMAT_OSCAL, Version: "5.1.0"}}})("inspect", "--plain", "cat-o")
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(ContainSubstring("Format: OSCAL\n"))
			Expect(out).To(ContainSubstring("Version: 5.1.0\n"))
		})

		It("keeps the enum name in JSON for a converted document", func() {
			out, err := serve(&importGateway{catalogs: []*pb.Catalog{{CatalogId: "cat-c"}}})("inspect", "--json", "cat-c")
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(ContainSubstring("CATALOG_FORMAT_UNSPECIFIED"))
		})

		It("inspects a catalog with the SHA-256 of its imported bytes in JSON and text", func() {
			out, err := serve(&importGateway{catalogs: cats[:1]})("inspect", "--json", "cat-v")
			Expect(err).NotTo(HaveOccurred())
			var got map[string]any
			Expect(json.Unmarshal([]byte(out), &got)).To(Succeed())
			Expect(got).To(HaveKeyWithValue("content_hash", "abcdef0123456789"))

			out, err = serve(&importGateway{catalogs: cats[:1]})("inspect", "--plain", "cat-v")
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(ContainSubstring("Content SHA-256: abcdef0123456789\n"))
		})

		It("inspects a catalog without a recorded hash as an empty content_hash and no text line", func() {
			out, err := serve(&importGateway{catalogs: cats[1:]})("inspect", "--json", "cat-u")
			Expect(err).NotTo(HaveOccurred())
			var got map[string]any
			Expect(json.Unmarshal([]byte(out), &got)).To(Succeed())
			Expect(got).To(HaveKeyWithValue("content_hash", ""))

			out, err = serve(&importGateway{catalogs: cats[1:]})("inspect", "--plain", "cat-u")
			Expect(err).NotTo(HaveOccurred())
			Expect(out).NotTo(ContainSubstring("Content SHA-256"))
		})

		It("escapes control characters in a content hash from the server", func() {
			hostile := &pb.Catalog{CatalogId: "x", Provenance: &pb.ProvenanceMetadata{LineageMetadata: map[string]string{"content_hash": "ab\x1b[2Jcd"}}}
			out, err := serve(&importGateway{catalogs: []*pb.Catalog{hostile}})("inspect", "--plain", "x")
			Expect(err).NotTo(HaveOccurred())
			Expect(out).NotTo(ContainSubstring("\x1b"))
		})

		It("carries document fields into the JSON list", func() {
			out, err := serve(&importGateway{catalogs: cats})("list", "--json")
			Expect(err).NotTo(HaveOccurred())
			var got []map[string]any
			Expect(json.Unmarshal([]byte(out), &got)).To(Succeed())
			Expect(got[0]).To(HaveKeyWithValue("document_slug", "acme-sdlc"))
			Expect(got[0]).To(HaveKeyWithValue("version_label", "2026 rev B"))
			Expect(got[0]).To(HaveKeyWithValue("current", true))
			Expect(got[0]).To(HaveKeyWithValue("version_display", "acme-sdlc @ 2026 rev B (2026-11-21 · abcdef)"))
			Expect(got[0]).To(HaveKeyWithValue("supersedes_catalog_id", ""))
			Expect(got[0]).To(HaveKeyWithValue("link_method", ""))
			Expect(got[1]).NotTo(HaveKey("document_slug"))
		})
	})
})
