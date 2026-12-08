package catalog

import (
	"encoding/json"

	"github.com/complytime-labs/crosscodex/pkg/llmextract"
)

// Export unexported functions for property and fuzz testing.

var (
	ExportValidateTree          = validateTree
	ExportGenerateCatalogID     = generateCatalogID
	ExportMergeResults          = mergeResults
	ExportCatalogRecordToProto  = catalogRecordToProto
	ExportControlRecordToProto  = controlRecordToProto
	ExportConversionReportProto = conversionReportProto
)

// Type aliases for test accessibility.
type ExportControlRecord = ControlRecord
type ExportCatalogRecord = CatalogRecord

// ExportServiceHasParser reports whether the Service has a parser set.
func ExportServiceHasParser(s *Service) bool { return s.parser != nil }

// ExportServiceHasStore reports whether the Service has a store set.
func ExportServiceHasStore(s *Service) bool { return s.store != nil }

// ExportServiceHasStorage reports whether the Service has a storage provider set.
func ExportServiceHasStorage(s *Service) bool { return s.storage != nil }

// JobsUsingCatalogsFromJobs exposes jobsUsingCatalogs so the specs' store
// fake resolves job references exactly as PGStore does.
var JobsUsingCatalogsFromJobs = jobsUsingCatalogs

// ExportDecodeExtractionRecord exposes decodeExtractionRecord for the fuzz
// target and the specs. It expects recipe and, for the other fields the
// recipe hash covers, whatever data itself states, so it checks everything
// but that equality, which the ParseCatalog specs cover.
var ExportDecodeExtractionRecord = func(data []byte, recipe string, elements []llmextract.Element) error {
	var want extractionRecord
	_ = json.Unmarshal(data, &want)
	want.RecipeHash = recipe
	_, err := decodeExtractionRecord(data, want, elements)
	return err
}

// ExportSealExtractionRecord recomputes the items digest of a stored
// extraction record, so a spec can tamper with an item and keep the digest
// right, which leaves only the grounding check to catch it.
func ExportSealExtractionRecord(data []byte) ([]byte, error) {
	var rec extractionRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		return nil, err
	}
	digest, _, err := itemsDigest(rec.Items)
	if err != nil {
		return nil, err
	}
	rec.ItemsSHA256 = digest
	return json.Marshal(rec)
}
