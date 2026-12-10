package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"unicode"
	"unicode/utf8"

	connectrpc "connectrpc.com/connect"
	pb "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	intanalyzer "github.com/complytime-labs/crosscodex/internal/analyzer"
	"github.com/complytime-labs/crosscodex/internal/catalog"
	"github.com/complytime-labs/crosscodex/internal/gateway"
	"github.com/complytime-labs/crosscodex/pkg/catalogversion"
	"github.com/complytime-labs/crosscodex/pkg/oscal"
	"github.com/spf13/cobra"
)

// importMIMETypes is the content type catalog import declares for a file, by
// its lower-cased extension. The ingestion service identifies PDF, DOCX and
// most HTML from the bytes and uses the declared type for what the bytes do
// not settle: plain text, and XHTML that opens with an XML declaration.
var importMIMETypes = map[string]string{
	".pdf":   "application/pdf",
	".html":  "text/html",
	".htm":   "text/html",
	".xhtml": "application/xhtml+xml",
	".txt":   "text/plain",
	".docx":  "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".json":  "application/json",
	".csv":   "text/csv",
	".xlsx":  "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
}

func newCatalogCmd(state *cliState) *cobra.Command {
	catalogCmd := &cobra.Command{
		Use:   "catalog",
		Short: "Import, inspect, and validate compliance catalogs",
		RunE:  func(cmd *cobra.Command, args []string) error { return cmd.Help() },
	}

	catalogCmd.AddCommand(newCatalogImportCmd(state))
	catalogCmd.AddCommand(newCatalogListCmd(state))
	catalogCmd.AddCommand(newCatalogInspectCmd(state))
	catalogCmd.AddCommand(newCatalogControlsCmd(state))
	catalogCmd.AddCommand(newCatalogValidateCmd(state))
	catalogCmd.AddCommand(newCatalogContentHashCmd(state))
	catalogCmd.AddCommand(newCatalogRetireCmd(state))

	return catalogCmd
}

func newCatalogImportCmd(state *cliState) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "import <file>",
		Aliases: []string{"add"},
		Short:   "Import a compliance catalog from a local file",
		Long: `Import a compliance catalog from a local file.

Supported formats:
  - OSCAL JSON catalogs (.json)
  - PDF, DOCX, HTML and other documents, when the server has ingestion
    configured (ingestion.address): crosscodex-ingestion converts them and
    the server splits the result into controls. Without it they are
    rejected as an unsupported catalog format.
  - Structured JSON, CSV or XLSX sources, with --mapping naming a mapping
    registered on the ingestion server (e.g. owasp-asvs-5.0.0-json):
    crosscodex-ingestion reads the file through it, keeping the source's
    own control IDs and groups. Needs ingestion configured, as above.

A file that is OSCAL JSON is sent as OSCAL; any other file lets the server
detect the format. With --raw or --mapping the server detects the format of
every file, OSCAL JSON included.

The file's extension is sent as its content type (.pdf, .docx, .html, .htm,
.xhtml, .txt, .json, .csv, .xlsx). The server reads PDF, DOCX and most HTML
from the bytes, but recognises plain text, and XHTML that opens with an XML
declaration, only by that type: name such a file .txt, .html or .xhtml.

--name sets the catalog's name. It is needed when the source has no title (a
PDF, DOCX or text document imported without a mapping that sets one): the
import is then refused and nothing is stored. When the source has a title,
--name overrides it.

With --document the catalog is stored as a version of that document. Import
the next edition of the same document under the same slug and it becomes the
current version; the output counts the controls added, removed and changed
against the version it superseded (--json lists their identifiers). --version-label names the version (for
example "Rev 5"); without it the label is the OSCAL metadata version, else the
import date and a short content hash. Content already stored under another
document cannot be moved to this one.

A document in which ingestion finds no headings, tables or numbered lines
is handed to an LLM when the server enables it (catalog.llm_extraction):
the model picks which paragraphs form each control, and each control's
text is the document's own paragraphs, never model-written. It costs one
LLM call per chunk of the document's text (catalog.llm_extraction.chunk_chars),
and a document needing more than catalog.llm_extraction.max_chunks calls is
refused before any call. The result is best effort: the "Structure:" line
says so, counts the controls, chunks and calls, and names the paragraphs
no control holds; review the controls before analysis. A re-import of the
same converted document with the same prompt, model and settings reuses
the stored extraction and makes no call. --no-llm-extraction refuses such
a document instead; --re-extract asks the model again and replaces the
stored extraction (a different answer gives a different catalog). The
content hash of such a catalog covers the extraction, so 'catalog
content-hash' cannot compute it from the converted output.

A converted document also prints what the conversion left out: a
"Left out during conversion:" list with each type's count and up to 3 of its
entries, and a "Conversion warnings:" line. The entries are parts of the
converted document (lines, rows, tables), not controls; their number does not
say how many controls are missing. An entry carries the cause the converter
gave, and a table dropped whole also its body rows, as in
"page 2 (unreadable, 14 body rows)".

One line after the "Structure:" line gives the verdict on lost content:
  - "Warning: the converter lost content it could not read or export" when the
    converter reported losing content. It applies under any structure method
    and is decided from each dropped entry's cause; the parenthesis lists the
    causes that lost content, with their counts.
  - "Note: this import has no per-entry causes" when the converter output or
    the server predates per-entry causes (ingestion schema 1.7). Content the
    converter lost is then detected only for --mapping imports, where a
    "Warning: the converter reported content the mapping could not read" line
    appears instead of the note.
  - Neither line when the converter reported no lost content.
"Rows in tables dropped whole" counts rows of the document, not controls. No
"Warning:" line does not prove that nothing was lost: older converters report
an unreadable row only as a "row" entry. --json carries the same data as
ingestion_conversion_report (at most 20 entries per type, exact counts,
content_loss as "reported", "not_reported" or "undetermined",
dropped_cause_counts, unreadable_table_body_rows and mapping_content_dropped
for scripts to check); the exit code stays 0.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			filePath := args[0]
			raw, _ := cmd.Flags().GetBool("raw")
			documentSlug, _ := cmd.Flags().GetString("document")
			versionLabel, _ := cmd.Flags().GetString("version-label")
			mapping, _ := cmd.Flags().GetString("mapping")
			catalogName, _ := cmd.Flags().GetString("name")
			noExtraction, _ := cmd.Flags().GetBool("no-llm-extraction")
			reExtract, _ := cmd.Flags().GetBool("re-extract")
			extractionMode := pb.LlmExtractionMode_LLM_EXTRACTION_MODE_UNSPECIFIED
			switch {
			case noExtraction:
				extractionMode = pb.LlmExtractionMode_LLM_EXTRACTION_MODE_REFUSE
			case reExtract:
				extractionMode = pb.LlmExtractionMode_LLM_EXTRACTION_MODE_REEXTRACT
			}

			// The server validates again; checking here fails before the upload.
			if err := catalog.ValidateCatalogName(catalogName); err != nil {
				return fmt.Errorf("--name: %w", err)
			}
			if documentSlug != "" {
				if err := catalog.ValidateDocumentSlug(documentSlug); err != nil {
					return fmt.Errorf("--document: %w", err)
				}
			}
			if err := gateway.ValidateIngestionMapping(mapping); err != nil {
				return fmt.Errorf("--mapping: %w", err)
			}
			if versionLabel != "" {
				if documentSlug == "" {
					return fmt.Errorf("--version-label requires --document: a label names a version of a document. Add --document <slug>, or drop --version-label")
				}
				if err := catalog.ValidateVersionLabel(versionLabel); err != nil {
					return fmt.Errorf("--version-label: %w", err)
				}
			}

			chunkSize := 1048576 // 1MB default
			if state.cfg != nil && state.cfg.UploadChunkSize > 0 {
				chunkSize = state.cfg.UploadChunkSize
			}

			file, err := os.Open(filePath)
			if err != nil {
				return fmt.Errorf("failed to open file: %w", err)
			}
			defer file.Close()

			// OSCAL JSON (of any model, so the server can explain a
			// non-catalog one) is sent as OSCAL; anything else, and every
			// file under --raw, lets the server detect the format, which is
			// what routes a PDF or other document to conversion. A mapped
			// file is ingestion's to read, whatever it looks like.
			var content io.Reader = file
			catalogFormat := pb.CatalogFormat_CATALOG_FORMAT_UNSPECIFIED
			if !raw && mapping == "" {
				data, err := io.ReadAll(file)
				if err != nil {
					return fmt.Errorf("failed to read file: %w", err)
				}
				if oscal.IsModelJSON(data) {
					catalogFormat = pb.CatalogFormat_CATALOG_FORMAT_OSCAL
				}
				content = bytes.NewReader(data)
			}

			stream := state.client.StreamDocument(cmd.Context())

			if err := stream.Send(&pb.StreamDocumentChunk{
				Payload: &pb.StreamDocumentChunk_Metadata{
					Metadata: &pb.StreamDocumentMetadata{
						CatalogFormat:     catalogFormat,
						ContentMetadata:   &pb.ContentMetadata{MimeType: importMIMETypes[strings.ToLower(filepath.Ext(filePath))]},
						DocumentSlug:      documentSlug,
						VersionLabel:      versionLabel,
						IngestionMapping:  mapping,
						CatalogName:       catalogName,
						LlmExtractionMode: extractionMode,
					},
				},
			}); err != nil {
				return fmt.Errorf("failed to send metadata: %w", err)
			}

			buf := make([]byte, chunkSize)
			for {
				n, readErr := content.Read(buf)
				if n > 0 {
					if err := stream.Send(&pb.StreamDocumentChunk{
						Payload: &pb.StreamDocumentChunk_Chunk{
							Chunk: buf[:n],
						},
					}); err != nil {
						return fmt.Errorf("failed to send chunk: %w", err)
					}
				}
				if readErr == io.EOF {
					break
				}
				if readErr != nil {
					return fmt.Errorf("failed to read file: %w", readErr)
				}
			}

			resp, err := stream.CloseAndReceive()
			if err != nil {
				return fmt.Errorf("failed to import catalog: %w", err)
			}

			catalogID := resp.Msg.GetCatalogId()
			textless := textlessResults(resp.Msg.GetTextlessControls())
			version := terminalSafe(resp.Msg.GetVersion())
			superseded := resp.Msg.GetSupersededCatalogId()
			changes := toChangeReportResult(resp.Msg.GetChangeReport())
			structureMethod := terminalSafe(resp.Msg.GetIngestionStructureMethod())
			conversionReport := resp.Msg.GetIngestionConversionReport()
			extraction := resp.Msg.GetLlmExtraction()
			return emit(cmd,
				func(w io.Writer, color bool) {
					fmt.Fprintf(w, "Catalog imported\n")
					fmt.Fprintf(w, "Catalog ID: %s\n", catalogID)
					fmt.Fprintf(w, "Document ID: %s\n", resp.Msg.GetDocumentId())
					printVersionOutcome(w, version, superseded, changes)
					printStructureMethod(w, structureMethod, mapping, extraction, catalogID)
					printConversionReport(w, conversionReport, extraction.GetUnassignedElements())
					printTextlessControls(w, textless)
					fmt.Fprintf(w, "Next: crosscodex run start --source %s --target <catalog-id>\n", catalogID)
				},
				catalogImportResult{
					CatalogID:           catalogID,
					DocumentID:          resp.Msg.GetDocumentId(),
					TextlessControls:    textless,
					VersionDisplay:      resp.Msg.GetVersion(),
					SupersededCatalogID: superseded,
					ChangeReport:        changes,
					StructureMethod:     resp.Msg.GetIngestionStructureMethod(),
					ConversionReport:    toConversionReportResult(conversionReport),
					LLMExtraction:       toLLMExtractionResult(extraction),
				},
			)
		},
	}

	guidedArgs(cmd, cobra.ExactArgs(1), argGuide{
		noun:  "a file path",
		find:  "crosscodex catalog import <file>",
		usage: "crosscodex catalog import <file>",
		examples: []string{
			"crosscodex catalog import nist-800-53.json",
			"crosscodex catalog import --raw nist-800-53.json",
			"crosscodex catalog import --document nist-800-53 --version-label \"Rev 5\" nist-800-53.json",
			"crosscodex catalog import --document asvs --mapping owasp-asvs-5.0.0-json asvs.json",
		},
	})

	cmd.Flags().Bool("raw", false, "Let the server detect the format even of OSCAL JSON, instead of sending it as OSCAL")
	cmd.Flags().String("name", "", "Name the catalog (at most 200 bytes). Needed when the source has no title (a PDF, DOCX or text document imported without a mapping that sets one); otherwise it overrides the source's own title")
	cmd.Flags().String("document", "", "Store the catalog as a version of this document (slug: a-z, 0-9 and '-', e.g. nist-800-53); re-import under the same slug to supersede the current version")
	cmd.Flags().String("mapping", "", "Read a structured JSON, CSV or XLSX source, or a document, through this mapping, the ID of a mapping registered on the ingestion server (e.g. owasp-asvs-5.0.0-json)")
	cmd.Flags().String("version-label", "", "Name this version, e.g. \"Rev 5\" (needs --document; default: the OSCAL metadata version, else import date and content hash)")
	cmd.Flags().Bool("no-llm-extraction", false, "Refuse a document with no headings, tables or numbered lines instead of having an LLM extract its controls (one LLM call per chunk of text, best effort)")
	cmd.Flags().Bool("re-extract", false, "Have the LLM extract a structureless document's controls again, one call per chunk of text, even when an earlier import's extraction could be reused; the best-effort answer may differ and then makes a new catalog")
	cmd.MarkFlagsMutuallyExclusive("no-llm-extraction", "re-extract")

	return cmd
}

// catalogImportResult is the --json output of catalog import.
type catalogImportResult struct {
	CatalogID  string `json:"catalog_id"`
	DocumentID string `json:"document_id"`
	// TextlessControls lists every control imported without requirement text;
	// an empty array, never null, when there are none.
	TextlessControls []textlessResult `json:"textless_controls"`
	// VersionDisplay is the "slug @ label (date · hash)" form, the same key
	// catalog list and inspect use; empty, and omitted, when the catalog was
	// imported without --document. (Not "version": there it is the OSCAL
	// metadata version.)
	VersionDisplay string `json:"version_display,omitempty"`
	// SupersededCatalogID is the catalog this version replaced as the
	// document's current version; omitted for a document's first version.
	SupersededCatalogID string `json:"superseded_catalog_id,omitempty"`
	// ChangeReport lists control identifiers that differ from the superseded
	// version; omitted when nothing was superseded.
	ChangeReport *changeReportResult `json:"change_report,omitempty"`
	// StructureMethod is how ingestion structured a converted document:
	// "mapping", or a guess ("heading", "table", "pattern"). Omitted for OSCAL
	// and Gemara imports and for converted output below ingestion schema 1.4.
	StructureMethod string `json:"ingestion_structure_method,omitempty"`
	// ConversionReport is what the conversion left out. Present for every
	// converted document, omitted for OSCAL and Gemara imports.
	ConversionReport *conversionReportResult `json:"ingestion_conversion_report,omitempty"`
	// LLMExtraction says how an LLM found the controls of a document with no
	// structure (ingestion_structure_method "none"); omitted otherwise.
	LLMExtraction *llmExtractionResult `json:"llm_extraction,omitempty"`
}

// llmExtractionResult mirrors pb.LlmExtractionReport. The lists and the
// rejected map are never null.
type llmExtractionResult struct {
	Model                 string           `json:"model"`
	ModelRevision         string           `json:"model_revision"`
	PromptName            string           `json:"prompt_name"`
	PromptVersion         string           `json:"prompt_version"`
	PromptTemplateSHA256  string           `json:"prompt_template_sha256"`
	RecipeHash            string           `json:"recipe_hash"`
	IngestionContentHash  string           `json:"ingestion_content_hash"`
	Chunks                int32            `json:"chunks"`
	Calls                 int32            `json:"calls"`
	TimeoutRetries        int32            `json:"timeout_retries"`
	Controls              int32            `json:"controls"`
	UnassignedElements    int32            `json:"unassigned_elements"`
	ChunksWithoutControls int32            `json:"chunks_without_controls"`
	Rejected              map[string]int32 `json:"rejected"`
	Reused                bool             `json:"reused"`
	ObservedModels        []string         `json:"observed_models"`
	ObservedDeployments   []string         `json:"observed_deployments"`
}

func toLLMExtractionResult(r *pb.LlmExtractionReport) *llmExtractionResult {
	if r == nil {
		return nil
	}
	out := &llmExtractionResult{
		Model: r.GetModel(), ModelRevision: r.GetModelRevision(), PromptName: r.GetPromptName(), PromptVersion: r.GetPromptVersion(),
		PromptTemplateSHA256: r.GetPromptTemplateSha256(), RecipeHash: r.GetRecipeHash(), IngestionContentHash: r.GetIngestionContentHash(),
		Chunks: r.GetChunks(), Calls: r.GetCalls(), TimeoutRetries: r.GetTimeoutRetries(), Controls: r.GetControls(), UnassignedElements: r.GetUnassignedElements(),
		ChunksWithoutControls: r.GetChunksWithoutControls(), Rejected: map[string]int32{}, Reused: r.GetReused(),
		ObservedModels: append([]string{}, r.GetObservedModels()...), ObservedDeployments: append([]string{}, r.GetObservedDeployments()...),
	}
	maps.Copy(out.Rejected, r.GetRejected())
	return out
}

// conversionReportResult mirrors pb.IngestionConversionReport. The lists are
// never null.
type conversionReportResult struct {
	DroppedCounts           []droppedCountResult `json:"dropped_counts"`
	DroppedEntries          []droppedEntryResult `json:"dropped_entries"`
	DroppedEntriesTruncated bool                 `json:"dropped_entries_truncated"`
	StructureWarnings       []string             `json:"structure_warnings"`
	MappingContentDropped   bool                 `json:"mapping_content_dropped"`
	// ContentLoss is the verdict: "reported", "not_reported", or "undetermined"
	// (output below ingestion schema 1.7, or a value this CLI does not know).
	ContentLoss string `json:"content_loss"`
	// DroppedCauseCounts is never null.
	DroppedCauseCounts []droppedCauseCountResult `json:"dropped_cause_counts"`
	// UnreadableTableBodyRows counts rows of the document, not controls.
	UnreadableTableBodyRows int64 `json:"unreadable_table_body_rows"`
}

type droppedCauseCountResult struct {
	Cause string `json:"cause"`
	Count int64  `json:"count"`
	// Loss is true when the cause means content was lost.
	Loss bool `json:"loss"`
}

type droppedCountResult struct {
	Type  string `json:"type"`
	Count int64  `json:"count"`
}

type droppedEntryResult struct {
	Type string `json:"type"`
	// Page is omitted when the converter gave none.
	Page   int32  `json:"page,omitempty"`
	Reason string `json:"reason"`
	// Cause is omitted for output below ingestion schema 1.7.
	Cause string `json:"cause,omitempty"`
	// BodyRowCount is omitted when unset; 0 is a header-only table.
	BodyRowCount *int32 `json:"body_row_count,omitempty"`
}

// contentLossName is the JSON name of the verdict. UNSPECIFIED and values this
// CLI does not know are "undetermined": no verdict was reached.
func contentLossName(v pb.IngestionContentLoss) string {
	switch v {
	case pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_REPORTED:
		return "reported"
	case pb.IngestionContentLoss_INGESTION_CONTENT_LOSS_NOT_REPORTED:
		return "not_reported"
	default:
		return "undetermined"
	}
}

func toConversionReportResult(r *pb.IngestionConversionReport) *conversionReportResult {
	if r == nil {
		return nil
	}
	out := &conversionReportResult{
		DroppedCounts:           make([]droppedCountResult, 0, len(r.GetDroppedCounts())),
		DroppedEntries:          make([]droppedEntryResult, 0, len(r.GetDroppedEntries())),
		DroppedEntriesTruncated: r.GetDroppedEntriesTruncated(),
		StructureWarnings:       append([]string{}, r.GetStructureWarnings()...),
		MappingContentDropped:   r.GetMappingContentDropped(),
		ContentLoss:             contentLossName(r.GetContentLoss()),
		DroppedCauseCounts:      make([]droppedCauseCountResult, 0, len(r.GetDroppedCauseCounts())),
		UnreadableTableBodyRows: r.GetUnreadableTableBodyRows(),
	}
	for _, c := range r.GetDroppedCauseCounts() {
		out.DroppedCauseCounts = append(out.DroppedCauseCounts, droppedCauseCountResult{Cause: c.GetCause(), Count: c.GetCount(), Loss: c.GetLoss()})
	}
	for _, c := range r.GetDroppedCounts() {
		out.DroppedCounts = append(out.DroppedCounts, droppedCountResult{Type: c.GetType(), Count: c.GetCount()})
	}
	for _, e := range r.GetDroppedEntries() {
		out.DroppedEntries = append(out.DroppedEntries, droppedEntryResult{Type: e.GetType(), Page: e.GetPage(), Reason: e.GetReason(), Cause: e.GetCause(), BodyRowCount: e.BodyRowCount})
	}
	return out
}

// changeReportResult mirrors pb.ChangeReport. The lists are never null.
type changeReportResult struct {
	Added   []string `json:"added"`
	Removed []string `json:"removed"`
	Changed []string `json:"changed"`
	// IDsUnstable is true when the versions share too few identifiers for the
	// lists to read as an edit history.
	IDsUnstable bool `json:"ids_unstable"`
}

func toChangeReportResult(r *pb.ChangeReport) *changeReportResult {
	if r == nil {
		return nil
	}
	return &changeReportResult{
		Added:       append([]string{}, r.GetAdded()...),
		Removed:     append([]string{}, r.GetRemoved()...),
		Changed:     append([]string{}, r.GetChanged()...),
		IDsUnstable: r.GetIdsUnstable(),
	}
}

// printStructureMethod tells the user whether the controls came from a mapping
// they named, from ingestion's guess at the document's layout, or from an LLM
// (method "none" with an extraction report), so neither a guess nor an
// extraction is mistaken for the document's own IDs. It prints nothing for
// OSCAL and Gemara imports, which report no method. method must already be
// terminalSafe; the report's strings come from the server and are escaped
// here.
func printStructureMethod(w io.Writer, method, mapping string, extraction *pb.LlmExtractionReport, catalogID string) {
	switch {
	case method == "":
		return
	case method == "mapping":
		fmt.Fprintf(w, "Structure: from mapping %s\n", terminalSafe(mapping))
	case method == "none" && extraction != nil:
		callsNote := ""
		if n := extraction.GetTimeoutRetries(); n > 0 {
			callsNote = fmt.Sprintf(" (%d re-sent after a timeout)", n)
		}
		if extraction.GetReused() {
			callsNote = ", reused from an earlier import"
		}
		fmt.Fprintf(w, "Structure: extracted by LLM (model %s, prompt %s@%s), best effort: controls %d, chunks %d, LLM calls %d%s; "+
			"paragraphs in no control %d. Review the controls before analysis (crosscodex catalog controls %s); "+
			"for the document's own IDs import it with --mapping <id>\n",
			terminalSafe(extraction.GetModel()), terminalSafe(extraction.GetPromptName()), terminalSafe(extraction.GetPromptVersion()),
			extraction.GetControls(), extraction.GetChunks(), extraction.GetCalls(), callsNote,
			extraction.GetUnassignedElements(), terminalSafe(catalogID))
		if rejected := extraction.GetRejected(); len(rejected) > 0 {
			parts := make([]string, 0, len(rejected))
			for _, reason := range slices.Sorted(maps.Keys(rejected)) {
				parts = append(parts, fmt.Sprintf("%s %d", terminalSafe(reason), rejected[reason]))
			}
			fmt.Fprintf(w, "Model answers dropped or repaired: %s\n", strings.Join(parts, ", "))
		}
	default:
		fmt.Fprintf(w, "Structure: guessed by ingestion (%s); for the document's own IDs, import it with --mapping <id>, a document mapping registered on the ingestion server\n", method)
	}
}

// maxPrintedDroppedEntries bounds the entries printed per dropped type; the
// count line is always exact and --json carries every entry the server sent.
const maxPrintedDroppedEntries = 3

// printConversionReport lists what ingestion left out of a converted document,
// by type with exact counts, plus the converter's warning codes. Entries are
// parts of the converted document, not controls, so no line states how many
// controls are missing. It prints nothing for a nil report; an empty one
// still prints the verdict Note an older server's report calls for. Type,
// reason and warning codes come from the converter and are escaped.
// unassigned is the number of paragraphs an LLM extraction put in no
// control: it makes the verdict "reported" on its own, so it gets its own
// warning, and the converter's warning is printed only when the converter
// itself lost content.
func printConversionReport(w io.Writer, r *pb.IngestionConversionReport, unassigned int32) {
	if r == nil {
		return
	}
	switch contentLossName(r.GetContentLoss()) {
	case "reported":
		if unassigned > 0 {
			fmt.Fprintf(w, "Warning: document text is in no extracted control (paragraphs: %d). That text was not imported; compare the catalog with the document before relying on it.\n", unassigned)
		}
		var lossCauses []*pb.IngestionDroppedCauseCount
		for _, c := range r.GetDroppedCauseCounts() {
			if c.GetLoss() {
				lossCauses = append(lossCauses, c)
			}
		}
		// Sorted by cause, as the gateway orders them, not by the formatted line.
		slices.SortFunc(lossCauses, func(a, b *pb.IngestionDroppedCauseCount) int {
			return strings.Compare(a.GetCause(), b.GetCause())
		})
		detail := ""
		if len(lossCauses) > 0 {
			lost := make([]string, len(lossCauses))
			for i, c := range lossCauses {
				lost[i] = fmt.Sprintf("%s: %d", terminalSafe(c.GetCause()), c.GetCount())
			}
			detail = " (" + strings.Join(lost, ", ") + ")"
		}
		if len(lossCauses) > 0 || unassigned == 0 {
			fmt.Fprintf(w, "Warning: the converter lost content it could not read or export%s. That content was not imported; compare the catalog with the document before relying on it.\n", detail)
		}
	case "undetermined":
		if r.GetMappingContentDropped() {
			fmt.Fprintln(w, "Warning: the converter reported content the mapping could not read. That content was not imported; compare the catalog with the document before relying on it.")
		} else {
			fmt.Fprintln(w, "Note: this import has no per-entry causes (the converter output or the server predates ingestion schema 1.7), so content the converter lost is only detected for --mapping imports. Upgrade the ingestion service.")
		}
	}
	if rows := r.GetUnreadableTableBodyRows(); rows > 0 {
		fmt.Fprintf(w, "Rows in tables dropped whole: %d (rows of the document, not controls)\n", rows)
	}
	if len(r.GetDroppedCounts()) > 0 {
		fmt.Fprintln(w, "Left out during conversion:")
	}
	for _, c := range r.GetDroppedCounts() {
		fmt.Fprintf(w, "  %s: %d\n", terminalSafe(c.GetType()), c.GetCount())
		printed := 0
		for _, e := range r.GetDroppedEntries() {
			if e.GetType() != c.GetType() || printed == maxPrintedDroppedEntries {
				continue
			}
			where := "no page"
			if e.GetPage() != 0 {
				where = fmt.Sprintf("page %d", e.GetPage())
			}
			if e.GetCause() != "" {
				detail := terminalSafe(e.GetCause())
				if e.BodyRowCount != nil {
					noun := "body rows"
					if e.GetBodyRowCount() == 1 {
						noun = "body row"
					}
					detail = fmt.Sprintf("%s, %d %s", detail, e.GetBodyRowCount(), noun)
				}
				where = fmt.Sprintf("%s (%s)", where, detail)
			}
			fmt.Fprintf(w, "    %s: %s\n", where, terminalSafe(e.GetReason()))
			printed++
		}
		if more := c.GetCount() - int64(printed); printed > 0 && more > 0 {
			fmt.Fprintf(w, "    ... and %d more\n", more)
		}
	}
	if warnings := r.GetStructureWarnings(); len(warnings) > 0 {
		safe := make([]string, len(warnings))
		for i, code := range warnings {
			safe[i] = terminalSafe(code)
		}
		fmt.Fprintf(w, "Conversion warnings: %s\n", strings.Join(safe, ", "))
	}
}

// printVersionOutcome prints the version, the catalog it superseded and the
// change counts. It prints nothing for an import without --document.
func printVersionOutcome(w io.Writer, version, superseded string, changes *changeReportResult) {
	if version == "" {
		return
	}
	fmt.Fprintf(w, "Version: %s\n", version)
	if superseded == "" {
		return
	}
	fmt.Fprintf(w, "Supersedes: %s\n", terminalSafe(superseded))
	if changes == nil {
		return
	}
	fmt.Fprintf(w, "Changes: %d added, %d removed, %d changed\n", len(changes.Added), len(changes.Removed), len(changes.Changed))
	if changes.IDsUnstable {
		fmt.Fprintln(w, "Warning: the two versions share too few identifiers for these lists to be an edit history (the publisher may have renumbered). Use --json for the full lists and compare by title.")
	}
}

type textlessResult struct {
	Identifier string   `json:"identifier"`
	PartNames  []string `json:"part_names"`
}

func textlessResults(controls []*pb.TextlessControl) []textlessResult {
	out := make([]textlessResult, len(controls))
	for i, c := range controls {
		out[i] = textlessResult{Identifier: c.GetIdentifier(), PartNames: append([]string{}, c.GetPartNames()...)}
	}
	return out
}

// maxTextlessListed bounds the identifiers the human output names; --json
// carries the full list.
const maxTextlessListed = 10

// terminalSafe escapes every non-printable rune of a catalog-derived string
// (ESC, newline, C1 controls, bidi overrides such as U+202E, zero-width and
// line-separator runes) as \x1b, \n, \u202e and the like, so a hostile catalog
// cannot spoof or hide terminal output. Printable text, including non-ASCII
// letters, is unchanged.
func terminalSafe(s string) string {
	var b strings.Builder
	for _, r := range s {
		if !unicode.IsPrint(r) {
			q := strconv.QuoteRune(r)
			b.WriteString(q[1 : len(q)-1])
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// printTextlessControls tells the user which imported controls will not be
// analysed and how to fix it. It prints nothing when there are none.
func printTextlessControls(w io.Writer, controls []textlessResult) {
	if len(controls) == 0 {
		return
	}
	listed := make([]string, 0, maxTextlessListed)
	parts := map[string]struct{}{}
	for i, c := range controls {
		if i < maxTextlessListed {
			listed = append(listed, terminalSafe(c.Identifier))
		}
		for _, name := range c.PartNames {
			parts[terminalSafe(name)] = struct{}{}
		}
	}

	subject := fmt.Sprintf("%d controls have", len(controls))
	if len(controls) == 1 {
		subject = "1 control has"
	}
	more := "."
	if rest := len(controls) - len(listed); rest > 0 {
		more = fmt.Sprintf(", and %d more.", rest)
	}
	fmt.Fprintf(w, "%s no requirement text and will not be analysed: %s%s\n", subject, strings.Join(listed, ", "), more)

	if len(parts) > 0 {
		names := make([]string, 0, len(parts))
		for name := range parts {
			names = append(names, name)
		}
		sort.Strings(names)
		fmt.Fprintf(w, "Their parts are named: %s. If one of these holds the requirement, add it to catalog.requirement_part_names and re-import.\n", strings.Join(names, ", "))
	}
}

func newCatalogListCmd(state *cliState) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List all catalogs",
		Long: `List all compliance catalogs in the system.

A name longer than 60 characters is cut with "…" in the table so the other
columns stay on screen. IDs are never cut. The full name is in --json and in
"crosscodex catalog inspect <id>".`,
		RunE: func(cmd *cobra.Command, args []string) error {
			tenant, _ := cmd.Flags().GetString("tenant")

			req := &pb.ListCatalogsRequest{}
			if tenant != "" {
				req.TenantContext = &pb.TenantContext{
					TenantId: tenant,
				}
			}

			resp, err := state.client.ListCatalogs(cmd.Context(), connectrpc.NewRequest(req))
			if err != nil {
				return fmt.Errorf("failed to list catalogs: %w", err)
			}

			catalogs := resp.Msg.GetCatalogs()
			if len(catalogs) == 0 {
				return emit(cmd,
					func(w io.Writer, color bool) {
						fmt.Fprintln(w, "No catalogs found")
					},
					[]any{},
				)
			}

			// The VERSION column appears only when some catalog is under a
			// document, so a list of plain catalogs renders unchanged.
			versioned := false
			for _, cat := range catalogs {
				versioned = versioned || cat.GetDocumentSlug() != ""
			}

			return emit(cmd,
				func(w io.Writer, color bool) {
					tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
					header := "ID\tNAME\tCONTROLS\tFORMAT"
					if versioned {
						header += "\tVERSION"
					}
					fmt.Fprintln(tw, header)
					for _, cat := range catalogs {
						row := fmt.Sprintf("%s\t%s\t%d\t%s",
							cat.GetCatalogId(),
							cutCell(cat.GetName(), catalogNameMaxRunes),
							cat.GetControlCount(),
							catalogFormatLabel(cat.GetFormat()),
						)
						if versioned {
							version := terminalSafe(catalogversion.OfCatalog(cat))
							if cat.GetCurrent() {
								version += " (current)"
							}
							row += "\t" + version
						}
						fmt.Fprintln(tw, row)
					}
					if err := tw.Flush(); err != nil {
						fmt.Fprintf(w, "Error flushing output: %v\n", err)
					}
				},
				catalogsToJSON(catalogs),
			)
		},
	}

	cmd.Flags().String("tenant", "", "Tenant to act on; must be the tenant your client certificate authenticates (default: that tenant)")

	return cmd
}

// catalogNameMaxRunes is the widest catalog name `catalog list` prints in its
// table; OSCAL catalog names of 140 characters or more would push the other
// columns off screen.
const catalogNameMaxRunes = 60

// cutCell shortens s to at most limit characters for a table cell, ending a cut
// value with "…". It counts runes, so a multibyte character is never split.
func cutCell(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit-1]) + "…"
}

// catalogFormatLabel names a catalog's format for people. The server records
// no format for a catalog converted from a PDF, DOCX, HTML or text document
// (or extracted by an LLM), which arrives as UNSPECIFIED. JSON output keeps
// the enum name.
func catalogFormatLabel(f pb.CatalogFormat) string {
	switch f {
	case pb.CatalogFormat_CATALOG_FORMAT_OSCAL:
		return "OSCAL"
	case pb.CatalogFormat_CATALOG_FORMAT_GEMARA:
		return "GEMARA"
	case pb.CatalogFormat_CATALOG_FORMAT_UNSPECIFIED:
		return "converted document"
	default:
		return f.String()
	}
}

func newCatalogInspectCmd(state *cliState) *cobra.Command {
	cmd := &cobra.Command{
		Use:     "inspect <id>",
		Aliases: []string{"show", "describe"},
		Short:   "Inspect a catalog by ID",
		Long:    `Display detailed information about a specific catalog.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			catalogID := args[0]
			tenant, _ := cmd.Flags().GetString("tenant")

			req := &pb.GetCatalogRequest{
				CatalogId: catalogID,
			}
			if tenant != "" {
				req.TenantContext = &pb.TenantContext{
					TenantId: tenant,
				}
			}

			resp, err := state.client.GetCatalog(cmd.Context(), connectrpc.NewRequest(req))
			if err != nil {
				return fmt.Errorf("failed to get catalog: %w", err)
			}

			cat := resp.Msg.GetCatalog()

			return emit(cmd,
				func(w io.Writer, color bool) {
					fmt.Fprintf(w, "Catalog: %s\n", cat.GetName())
					fmt.Fprintf(w, "ID: %s\n", cat.GetCatalogId())
					fmt.Fprintf(w, "Format: %s\n", catalogFormatLabel(cat.GetFormat()))
					recorded := terminalSafe(cat.GetVersion())
					if recorded == "" {
						recorded = "not recorded"
					}
					fmt.Fprintf(w, "Version: %s\n", recorded)
					fmt.Fprintf(w, "Controls: %d\n", cat.GetControlCount())
					if hash := cat.GetProvenance().GetLineageMetadata()["content_hash"]; hash != "" {
						fmt.Fprintf(w, "Content SHA-256: %s\n", terminalSafe(hash))
					}
					if lineage := cat.GetProvenance().GetLineageMetadata(); lineage["extractor_name"] == catalog.LLMExtractorName {
						fmt.Fprintf(w, "Structure: extracted by LLM (prompt version %s), best effort; the import's llm_extraction report and ingest attestation name the model and recipe hash\n",
							terminalSafe(lineage["extractor_version"]))
					}
					if version := catalogversion.OfCatalog(cat); version != "" {
						fmt.Fprintf(w, "Document version: %s\n", terminalSafe(version))
						fmt.Fprintf(w, "Current: %t\n", cat.GetCurrent())
						if id := cat.GetSupersedesCatalogId(); id != "" {
							fmt.Fprintf(w, "Supersedes: %s\n", terminalSafe(id))
						}
					}
					if len(cat.GetProperties()) > 0 {
						fmt.Fprintln(w, "\nProperties:")
						for k, v := range cat.GetProperties() {
							fmt.Fprintf(w, "  %s: %s\n", k, v)
						}
					}
				},
				catalogToJSON(cat),
			)
		},
	}

	guidedArgs(cmd, cobra.ExactArgs(1), argGuide{
		noun:  "a catalog ID",
		find:  "crosscodex catalog list",
		usage: "crosscodex catalog inspect <id>",
		examples: []string{
			"crosscodex catalog inspect cat_01234567890",
			"crosscodex catalog show cat_01234567890",
			"crosscodex catalog describe cat_01234567890 --tenant acme",
		},
	})

	cmd.Flags().String("tenant", "", "Tenant to act on; must be the tenant your client certificate authenticates (default: that tenant)")

	return cmd
}

// newCatalogControlsCmd lists a catalog's controls as analysis receives
// them, so a reviewer sees the exact Title and Statement each analyzer is
// given.
func newCatalogControlsCmd(state *cliState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "controls <catalog-id>",
		Short: "List a catalog's controls as analysis receives them",
		Long: `List every control of an imported catalog with the title and statement
analysis gives each analyzer: a statement part's statement carries its
parents' lead-ins, a title that only repeats the control's label is dropped,
and a title-only control's title becomes its statement.

The text comes from the catalog and is untrusted. The text output shows each
field on one line, with control characters and invisible format characters
removed; --json gives the text unchanged, JSON-escaped. Do not render either
as markup (HTML, Markdown).

The whole catalog is read in one response; it is not paginated.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			catalogID := args[0]
			tenant, _ := cmd.Flags().GetString("tenant")

			req := &pb.ListCatalogControlsRequest{
				CatalogId: catalogID,
			}
			if tenant != "" {
				req.TenantContext = &pb.TenantContext{
					TenantId: tenant,
				}
			}

			resp, err := state.client.ListCatalogControls(cmd.Context(), connectrpc.NewRequest(req))
			if err != nil {
				return fmt.Errorf("failed to list catalog controls: %w", err)
			}

			controls := resp.Msg.GetControls()
			jsonControls := make([]map[string]any, len(controls))
			for i, c := range controls {
				jsonControls[i] = map[string]any{
					"control_id": c.GetControlId(),
					"title":      c.GetTitle(),
					"statement":  c.GetStatement(),
				}
			}

			return emit(cmd,
				func(w io.Writer, _ bool) {
					// Untrusted text is shown whole: cutting a statement
					// would misstate what analysis receives.
					for i, c := range controls {
						if i > 0 {
							fmt.Fprintln(w)
						}
						title := intanalyzer.CleanDisplay(c.GetTitle(), math.MaxInt)
						if title == "" {
							title = "(none)"
						}
						fmt.Fprintf(w, "Control: %s\n", intanalyzer.CleanDisplay(c.GetControlId(), math.MaxInt))
						fmt.Fprintf(w, "Title: %s\n", title)
						fmt.Fprintf(w, "Statement: %s\n", intanalyzer.CleanDisplay(c.GetStatement(), math.MaxInt))
					}
				},
				map[string]any{
					"catalog_id": catalogID,
					"controls":   jsonControls,
				},
			)
		},
	}

	guidedArgs(cmd, cobra.ExactArgs(1), argGuide{
		noun:  "a catalog ID",
		find:  "crosscodex catalog list",
		usage: "crosscodex catalog controls <catalog-id>",
		examples: []string{
			"crosscodex catalog controls cat_01234567890",
			"crosscodex catalog controls cat_01234567890 --json",
			"crosscodex catalog controls cat_01234567890 --tenant acme",
		},
	})

	cmd.Flags().String("tenant", "", "Tenant to act on; must be the tenant your client certificate authenticates (default: that tenant)")

	return cmd
}

func newCatalogRetireCmd(state *cliState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "retire <slug>@<label>...",
		Short: "Retire old versions of a catalog document (admin only)",
		Long: `Retire versions of a catalog document: each version is archived, then
deleted with its controls, embeddings and cached results. The version that
superseded a retired one is linked to the retired version's predecessor, so
the document's history stays one chain. Graph nodes are left in place.

Name each version as <slug>@<label>, as "catalog list" shows them (split at
the first @). Several versions of one document are retired together: if any
of them is protected, none is retired and the error names every blocker. A
version is protected while it is the document's current version, a legal
hold covers it, a job under legal hold uses it, or a job that uses it has
attestations.

Retiring cannot be undone from the CLI: the archive copy is the only copy
left, and crosscodex has no command to restore it. Pass --yes to confirm;
without it the command refuses and names the versions it would retire.

Retiring needs the admin role, and a crosscodexd server running role all with
database.purge_dsn and retention.archive configured.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			slug, labels, err := parseRetireArgs(args)
			if err != nil {
				return err
			}
			if yes, _ := cmd.Flags().GetBool("yes"); !yes {
				versions := make([]string, len(labels))
				for i, label := range labels {
					versions[i] = fmt.Sprintf("%s@%q", slug, label)
				}
				return fmt.Errorf("refusing to retire %s without confirmation: retiring deletes each version with its controls, embeddings and cached results, and crosscodex has no command to restore it from the archive; pass --yes to confirm, or run \"crosscodex catalog list\" to review the versions first", strings.Join(versions, ", "))
			}
			resp, err := state.client.RetireCatalogVersion(cmd.Context(), connectrpc.NewRequest(&pb.RetireCatalogVersionRequest{
				DocumentSlug: slug,
				VersionLabel: labels,
			}))
			if err != nil {
				return fmt.Errorf("failed to retire catalog versions: %w", err)
			}
			ids := resp.Msg.GetRetiredCatalogIds()
			if len(ids) != len(labels) {
				return fmt.Errorf("the server retired %d versions for %d labels; run \"crosscodex catalog list\" to see which versions of %s remain", len(ids), len(labels), slug)
			}
			retired := make([]map[string]any, len(ids))
			for i, id := range ids {
				retired[i] = map[string]any{"version_label": labels[i], "catalog_id": id}
			}
			return emit(cmd,
				func(w io.Writer, color bool) {
					for i, id := range ids {
						fmt.Fprintf(w, "Retired %s @ %s (catalog %s)\n", slug, terminalSafe(labels[i]), terminalSafe(id))
					}
				},
				map[string]any{"document_slug": slug, "retired": retired},
			)
		},
	}

	guidedArgs(cmd, cobra.MinimumNArgs(1), argGuide{
		noun:  "one or more document versions as <slug>@<label>",
		find:  "crosscodex catalog list",
		usage: "crosscodex catalog retire <slug>@<label>...",
		examples: []string{
			`crosscodex catalog retire --yes "nist-800-53@Rev 4"`,
			`crosscodex catalog retire --yes "nist-800-53@Rev 3" "nist-800-53@Rev 4"`,
		},
	})

	cmd.Flags().BoolP("yes", "y", false, "Confirm that the named versions are deleted (required)")

	return cmd
}

// parseRetireArgs splits each <slug>@<label> argument at its first '@' and
// returns the one slug they share and their labels, repeats dropped.
func parseRetireArgs(args []string) (string, []string, error) {
	var slug string
	var labels []string
	seen := map[string]bool{}
	for _, arg := range args {
		s, label, ok := strings.Cut(arg, "@")
		if !ok {
			return "", nil, fmt.Errorf("%q is not <slug>@<label>; name the version as the document slug, '@' and the version label, for example \"nist-800-53@Rev 4\"", arg)
		}
		if err := catalog.ValidateDocumentSlug(s); err != nil {
			return "", nil, fmt.Errorf("%q: %w", arg, err)
		}
		if err := catalog.ValidateVersionLabel(label); err != nil {
			return "", nil, fmt.Errorf("%q: %w", arg, err)
		}
		if slug != "" && s != slug {
			return "", nil, fmt.Errorf("%q and %q name different documents; retire versions of one document per command, so that each command retires all of its versions or none", slug+"@"+labels[0], arg)
		}
		slug = s
		if !seen[label] {
			seen[label] = true
			labels = append(labels, label)
		}
	}
	return slug, labels, nil
}

// validateRejection is the import's classification of a rejected file plus
// the limit of validate itself: it never converts documents, so a PDF that
// import would accept on an ingestion deployment is rejected here too.
func validateRejection(content []byte) error {
	return fmt.Errorf("%w. 'catalog validate' checks only OSCAL JSON, locally. "+
		"PDF, DOCX, HTML and text documents are checked by the server on 'catalog import' when the deployment has ingestion; "+
		"JSON, CSV and XLSX sources need 'catalog import --mapping <id>'",
		catalog.UnsupportedFormatError(pb.CatalogFormat_CATALOG_FORMAT_UNSPECIFIED, content))
}

func newCatalogValidateCmd(_ *cliState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "validate <file>",
		Short: "Validate a catalog file locally",
		Long: `Validate a catalog file against OSCAL structure locally.

This command performs basic JSON validation and checks for required OSCAL
structure. It does not require a running daemon. It checks only OSCAL JSON:
other documents (PDF, DOCX, HTML, text) are checked by the server when you
run 'catalog import', on a deployment with ingestion.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			filePath := args[0]
			content, err := os.ReadFile(filePath)
			if err != nil {
				return fmt.Errorf("failed to read file: %w", err)
			}

			// Classify a rejected file as import does, so validate gives the
			// same advice (profile, XML, YAML, broken JSON) before an upload.
			var data map[string]any
			if err := json.Unmarshal(content, &data); err != nil {
				return validateRejection(content)
			}
			if _, ok := data[catalog.OSCALRootKey]; !ok {
				return validateRejection(content)
			}

			return emit(cmd,
				func(w io.Writer, color bool) {
					fmt.Fprintf(w, "✓ File is valid OSCAL catalog JSON\n")
					fmt.Fprintf(w, "  Path: %s\n", filePath)
				},
				map[string]string{
					"valid": "true",
					"path":  filePath,
				},
			)
		},
	}

	guidedArgs(cmd, cobra.ExactArgs(1), argGuide{
		noun:  "a file path",
		find:  "crosscodex catalog validate <file>",
		usage: "crosscodex catalog validate <file>",
		examples: []string{
			"crosscodex catalog validate nist-800-53.json",
			"crosscodex catalog validate oscal-catalog.json",
		},
	})

	return cmd
}

func catalogToJSON(cat *pb.Catalog) map[string]any {
	out := map[string]any{
		"catalog_id":    cat.GetCatalogId(),
		"name":          cat.GetName(),
		"format":        cat.GetFormat().String(),
		"version":       cat.GetVersion(),
		"control_count": cat.GetControlCount(),
		"properties":    cat.GetProperties(),
		// The catalog's content identity: the hex SHA-256 of the imported bytes
		// for OSCAL, the ingestion content hash for a converted document
		// (recompute with `crosscodex catalog content-hash`); "" when none was
		// recorded.
		"content_hash": cat.GetProvenance().GetLineageMetadata()["content_hash"],
		// Who structured the catalog: crosscodex-ingestion (at its output's
		// schema version), crosscodex-llm-extract (at its prompt version) for
		// controls an LLM extracted, or "" when none was recorded.
		"extractor_name":    cat.GetProvenance().GetLineageMetadata()["extractor_name"],
		"extractor_version": cat.GetProvenance().GetLineageMetadata()["extractor_version"],
	}
	// Document fields appear only for a catalog under a document, so
	// unversioned catalogs keep their previous JSON shape.
	if cat.GetDocumentSlug() != "" {
		out["document_slug"] = cat.GetDocumentSlug()
		out["version_label"] = cat.GetVersionLabel()
		out["version_display"] = catalogversion.OfCatalog(cat)
		out["supersedes_catalog_id"] = cat.GetSupersedesCatalogId()
		out["link_method"] = cat.GetLinkMethod()
		out["current"] = cat.GetCurrent()
	}
	return out
}

func catalogsToJSON(catalogs []*pb.Catalog) []map[string]any {
	result := make([]map[string]any, len(catalogs))
	for i, cat := range catalogs {
		result[i] = catalogToJSON(cat)
	}
	return result
}

func newCatalogContentHashCmd(_ *cliState) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "content-hash <file>",
		Short: "Print the content hash an import of a file records",
		Long: `Print the content hash that importing a file records for its catalog.

The result is the content_hash that 'catalog inspect' shows for the catalog
imported from this file. For crosscodex-ingestion output it is the hash a
daemon with ingestion configured records; it ignores timing and other fields
crosscodex does not read. For anything else it is the file's SHA-256.

Run it on the converted output (structured.json), not on an uploaded PDF,
DOCX or HTML source: a source file reports kind "bytes", which never equals
the catalog's content_hash, and the text output says so. (An OSCAL JSON
catalog also reports "bytes", but there the byte hash is the catalog's.) The source file's SHA-256 is the ingest link's
content_hash byproduct instead.

With --json the keys are path, kind ("ingestion" or "bytes") and
content_hash. Malformed ingestion output exits with the adapter's error;
re-run the conversion.

Converted output with no structure (structure_method none), whose
catalog's controls an LLM extracted, exits with an error instead of a
hash: that catalog's content_hash covers the extraction (its recipe hash
and the extracted controls), which the file alone cannot reproduce. Read it
with 'catalog inspect'; the error names the file's own content hash, which
the import reported as llm_extraction.ingestion_content_hash.

This command runs locally and does not require a running daemon.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			filePath := args[0]
			content, err := os.ReadFile(filePath)
			if err != nil {
				return fmt.Errorf("failed to read file: %w", err)
			}

			kind, hash, err := catalog.ContentIdentity(content)
			if err != nil {
				return err
			}

			return emit(cmd,
				func(w io.Writer, color bool) {
					fmt.Fprintf(w, "content_hash: %s (%s)\n", hash, kind)
					fmt.Fprintf(w, "  Path: %s\n", filePath)
					if kind == catalog.ContentKindBytes && !oscal.DetectCatalogJSON(content).IsCatalog {
						fmt.Fprintln(w, "  Note: this is the file's byte hash, not the content hash 'catalog inspect' shows if you imported "+
							"this file as a document. An imported conversion hashes the converted output (structured.json), "+
							"or the LLM extraction; run this command on the converted output instead.")
					}
				},
				map[string]string{
					"path":         filePath,
					"kind":         kind,
					"content_hash": hash,
				},
			)
		},
	}

	guidedArgs(cmd, cobra.ExactArgs(1), argGuide{
		noun:  "a file path",
		find:  "crosscodex catalog content-hash <file>",
		usage: "crosscodex catalog content-hash <file>",
		examples: []string{
			"crosscodex catalog content-hash structured.json",
			"crosscodex catalog content-hash oscal-catalog.json",
		},
	})

	return cmd
}
