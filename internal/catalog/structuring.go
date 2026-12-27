package catalog

import (
	"context"
	"errors"
	"fmt"

	"connectrpc.com/connect"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"

	crosscodexv1 "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	"github.com/complytime-labs/crosscodex/pkg/oscal"
)

// IngestionExtractorName is the provenance extractor name of a catalog
// structured from crosscodex-ingestion output. Its extractor version is the
// output's schema_version: schema v1 output does not name the converter
// version.
const IngestionExtractorName = "crosscodex-ingestion"

// WithIngestionImport turns on the import of crosscodex-ingestion output.
// When it is off, ParseCatalog does not treat any document as converted
// output, so ingestion-shaped JSON gets UnsupportedFormatError like any other
// non-OSCAL document.
// Wiring contract: cmd/crosscodexd and the embedded CLI pass
// cfg.Ingestion.Address != "". It has no pkg/config field of its own because
// ingestion.address is the canonical source.
func WithIngestionImport(enabled bool) ServiceOption {
	return func(s *Service) {
		s.ingestionImport = enabled
	}
}

// Labels of the structure tier, the "tier" attribute of
// crosscodex.catalog.structured.total and the structure.tier span attribute.
// An output that carries a structure method (schema 1.4) is labelled
// "ingestion_<method>" instead of structureTierSourceIDs, and unstructured
// output (schema 1.8, method none), whose controls an LLM extracts,
// structureTierLLM.
const (
	// structureTierNone counts an outcome reached before any structure was
	// taken from the output.
	structureTierNone = "none"
	// structureTierSourceIDs labels output imported by its source IDs with no
	// structure method (schema 1.3).
	structureTierSourceIDs = "source-ids"
)

// structureIngestion turns stored crosscodex-ingestion output into a tree and
// records its provenance on prov. Only output whose elements name their own
// controls and groups is imported, as given (the source-ID path); the
// returned meta then carries the catalog's title and version. It fails
// closed, and nothing is stored on any refusal: role-less output below schema
// 1.4, and output of an unsupported schema (ErrUnsupportedSchema), are refused
// with FailedPrecondition, because a re-conversion by a compatible ingestion
// service fixes them (role-less: this server no longer structures documents
// itself); unstructured
// output (schema 1.8, structure_method none) is handed to extractControls,
// which returns the LLM extraction report with the tree; other output it
// cannot read is an internal error (the converter, not the caller, produced
// it). The output must name requestedMapping (an output naming none is ""),
// else the import is refused; prov.ContentHash becomes the output's stable
// content hash. An output that carries a structure method (schema 1.4) is
// counted and traced as "ingestion_<method>", any other as "source-ids";
// unstructured output as structureTierLLM.
func (s *Service) structureIngestion(ctx context.Context, prov *oscal.Provenance, tenantID string, req *crosscodexv1.ParseCatalogRequest, data []byte) (*oscal.Tree, IngestionMeta, *crosscodexv1.LlmExtractionReport, *connect.Error) {
	documentID, requestedMapping := req.GetDocumentId(), req.GetIngestionMapping()
	// Every outcome is counted by its tier label (structureTierNone before a
	// structure was taken) and its result; "structured" means a tree was
	// built, before ParseCatalog validates and stores it.
	count := func(tier, result string) {
		if s.structuredTotal != nil {
			s.structuredTotal.Add(ctx, 1, metric.WithAttributes(
				attribute.String("tier", tier), attribute.String("result", result)))
		}
	}
	meta, err := AdaptIngestionOutput(data)
	if errors.Is(err, ErrRolelessIngestionOutput) {
		count(structureTierNone, "roleless")
		return nil, meta, nil, connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("cannot import document %q: %w. Nothing was stored", documentID, err))
	}
	if errors.Is(err, ErrUnsupportedSchema) {
		count(structureTierNone, "unsupported_schema")
		return nil, meta, nil, connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("cannot import document %q: %w. Nothing was stored", documentID, err))
	}
	unstructured := errors.Is(err, ErrUnstructuredIngestionOutput)
	if err != nil && !unstructured {
		count(structureTierNone, "invalid_output")
		return nil, meta, nil, s.internalError(ctx, "ParseCatalog", fmt.Errorf("adapt ingestion output %q: %w", documentID, err))
	}
	if meta.MappingID != requestedMapping {
		count(structureTierNone, "mapping_mismatch")
		return nil, meta, nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf(
			"cannot import document %q: the import asked for mapping %.64q but the converted output names mapping %.64q. "+
				"Nothing was stored; re-run the conversion, and if it recurs report it as an ingestion service bug",
			documentID, requestedMapping, meta.MappingID))
	}
	if unstructured {
		trace.SpanFromContext(ctx).SetAttributes(attribute.String("structure.tier", structureTierLLM))
		tree, report, cerr := s.extractControls(ctx, prov, tenantID, req, meta, count)
		if cerr != nil {
			return nil, meta, nil, cerr
		}
		// Document text no control holds is lost from the catalog, as an
		// outside_structure entry is, so it decides the verdict the same way.
		if report.GetUnassignedElements() > 0 {
			meta.Conversion.ContentLoss = ContentLossReported
		}
		return tree, meta, report, nil
	}
	label := structureTierSourceIDs
	if meta.StructureMethod != "" {
		label = "ingestion_" + meta.StructureMethod
	}
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("structure.tier", label))
	items := meta.SourceItems
	groups := map[string]bool{}
	sections := 0
	for _, item := range items {
		if item.GroupID != "" {
			groups[item.GroupID] = true
		}
		if item.Class == oscal.ClassSection {
			sections++
		}
	}
	// Only counts and the verdicts are logged: a reason is shaped by the
	// untrusted document, and a cause, page or entry would be too.
	var droppedTotal int64
	for _, n := range meta.Conversion.Counts {
		droppedTotal += n
	}
	s.logger.InfoContext(ctx, "converted document imported by source IDs",
		"document_id", documentID, "controls", len(items)-sections, "sections", sections, "groups", len(groups),
		"dropped_total", droppedTotal, "mapping_content_dropped", meta.Conversion.MappingContentDropped,
		"content_loss", meta.Conversion.ContentLoss.String())

	tree, err := oscal.BuildTree(items)
	if err != nil {
		count(label, "invalid_items")
		if meta.StructureMethod != "" && meta.StructureMethod != ingestionMethodMapping {
			// A guessed structure has no mapping to fix, and a re-run gives the
			// same output.
			return nil, meta, nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(
				"cannot import document %q: the structure ingestion guessed (method %s) does not form a catalog tree: %v. "+
					"Nothing was stored; report it as an ingestion service bug. To import the document under its own structure, "+
					"import it with a document mapping (--mapping <id>, API field ingestion_mapping) if the ingestion server has one for it",
				documentID, meta.StructureMethod, err))
		}
		// The IDs and groups are the converter's, so only a re-conversion or a
		// fixed mapping can change them.
		return nil, meta, nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf(
			"cannot import document %q: its source-declared controls do not form a catalog tree: %v. "+
				"The converter or its mapping declared these IDs and groups; re-run the conversion or fix the mapping, then import again. Nothing was stored",
			documentID, err))
	}
	count(label, "structured")
	prov.Format = FormatIngestion
	prov.SourceURI = documentID
	prov.ContentHash = meta.ContentHash
	prov.SetExtractor(IngestionExtractorName, meta.SchemaVersion)
	return tree, meta, nil, nil
}
