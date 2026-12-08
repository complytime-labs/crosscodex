package catalog_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/complytime-labs/crosscodex/internal/catalog"
	"github.com/complytime-labs/crosscodex/pkg/llmextract"
	"github.com/complytime-labs/crosscodex/pkg/oscal"
)

func FuzzGenerateCatalogID(f *testing.F) {
	f.Add("hash1", "tenant-1")
	f.Add("", "")
	f.Add("abc", "xyz")
	f.Add("sha256:abcdef1234567890", "org-production")

	f.Fuzz(func(t *testing.T, contentHash, tenantID string) {
		result := catalog.ExportGenerateCatalogID(contentHash, tenantID)
		if len(result) != 16 {
			t.Fatalf("expected 16 chars, got %d: %q", len(result), result)
		}
		// Must be valid hex.
		for _, c := range result {
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				t.Fatalf("non-hex char %c in result %q", c, result)
			}
		}
		// Determinism.
		result2 := catalog.ExportGenerateCatalogID(contentHash, tenantID)
		if result != result2 {
			t.Fatalf("non-deterministic: %q != %q", result, result2)
		}
	})
}

func FuzzValidateTree(f *testing.F) {
	f.Add(`{"Items":[{"ID":"ac-1"},{"ID":"ac-2"}]}`)
	f.Add(`{"Items":[{"ID":"ac-1"},{"ID":"ac-1"}]}`)
	f.Add(`{"Items":[{"ID":"x","ParentID":"x"}]}`)
	f.Add(`{"Containers":[{"Key":"g1"},{"Key":"g1.1","ParentKey":"g1"}],"Items":[{"ID":"a","ContainerKey":"g1.1"}]}`)
	f.Add(`{"Containers":[{"Key":"g1","ParentKey":"g1"}],"Items":[{"ID":"a","ContainerKey":"g9"}]}`)
	f.Add(`{}`)
	f.Add(`{"Items":[{"ID":""}]}`)

	f.Fuzz(func(t *testing.T, data string) {
		var tree oscal.Tree
		if err := json.Unmarshal([]byte(data), &tree); err != nil {
			return // skip invalid JSON
		}
		// Must never panic.
		_ = catalog.ExportValidateTree(&tree)
	})
}

// propertyName mirrors the adapter's property-name pattern.
var propertyName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

var contentHashPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// causePattern mirrors the adapter's rule for a dropped entry's cause.
var causePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

func FuzzAdaptIngestionOutput(f *testing.F) {
	f.Add([]byte(`{"schema_version":"1.2","elements":[{"element_id":"e-1","type":"heading","content":"A","level":1,"parent_id":null},{"element_id":"e-2","type":"table","content":"| a |\n|---|\n| 1 |","level":null,"parent_id":"e-1"}]}`))
	f.Add([]byte(`{"schema_version":"2.0","elements":[]}`))
	f.Add([]byte(`{"schema_version":"1.0","elements":[{"element_id":"e-1","type":"heading","content":"A","level":100}]}`))
	f.Add([]byte(`{"schema_version":"1.0","elements":[{"element_id":"e-1","type":"table","content":"| a \\| |\n|---|\n|\\|"}]}`))
	f.Add([]byte(`{"schema_version":"1.0","elements":[{"element_id":"e-1","type":"paragraph","content":"x","parent_id":"e-1"}]}`))
	f.Add([]byte(`{"schema_version":"99999999999999999999.0","elements":[[[[[[]]]]]]}`))
	f.Add([]byte(`{"schema_version":"1.3","metadata":{"dropped":[],"title":"T","source":{"catalog_version":"1.0"}},"elements":[{"element_id":"e-1","type":"heading","content":"G","level":1,"parent_id":null,"id":"G1","role":"group","title":"G","text":null},{"element_id":"e-2","type":"paragraph","content":"C","level":null,"parent_id":"e-1","id":"G1.1","role":"control","title":null,"text":"C","properties":{"level":"1"}}]}`))
	f.Add([]byte(`{"schema_version":"1.3","metadata":{"dropped":[]},"elements":[{"element_id":"e-1","type":"paragraph","content":"C","role":"control","title":null,"text":"C"}]}`))
	f.Add([]byte(`{"schema_version":"1.3","metadata":{"dropped":[]},"elements":[{"element_id":"e-1","type":"heading","content":"C","level":1,"id":"C1","role":"control","title":null,"text":"C"},{"element_id":"e-2","type":"heading","content":"G","level":2,"parent_id":"e-1","id":"G1","role":"group","title":"G","text":null},{"element_id":"e-3","type":"paragraph","content":"C","parent_id":"e-2","id":"C2","role":"control","title":null,"text":"C"}]}`))
	f.Add([]byte(`{"schema_version":"1.3","metadata":{"dropped":[],"title":"T","source":{"catalog_version":"1.0","mapping":{"id":"m","sha256":"de791a43657db03a3a728c4ec1bc14b31d400c0cfe70958fbe7d958847a0ec36","mapping_version":1}},"html_profile":{"id":"p","sha256":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"}},"elements":[{"element_id":"e-1","type":"paragraph","content":"C","id":"C1","role":"control","title":null,"text":"C"}]}`))
	f.Add([]byte(`{"schema_version":"1.4","metadata":{"dropped":[],"structure_method":"heading"},"elements":[{"element_id":"e-1","type":"heading","content":"S","level":1,"id":"sec-1","role":"section","title":"S","text":"Lead-in:"},{"element_id":"e-2","type":"paragraph","content":"Lead-in:","parent_id":"e-1"},{"element_id":"e-3","type":"paragraph","content":"A","parent_id":"e-1","id":"sec-1.a","role":"control","title":null,"text":"A"}]}`))
	f.Add([]byte(`{"schema_version":"1.4","metadata":{"dropped":[]},"elements":[{"element_id":"e-1","type":"paragraph","content":"C","id":"C1","role":"control","title":null,"text":"C"}]}`))
	f.Add([]byte(`{"schema_version":"1.4","metadata":{"dropped":[],"structure_method":"table"},"elements":[{"element_id":"e-1","type":"heading","content":"C","level":1,"id":"C1","role":"control","title":null,"text":"C"},{"element_id":"e-2","type":"heading","content":"S","level":2,"parent_id":"e-1","id":"S1","role":"section","title":"S","text":null},{"element_id":"e-3","type":"paragraph","content":"A","parent_id":"e-2","id":"S1.a","role":"control","title":null,"text":"A"}]}`))
	f.Add([]byte(`{"schema_version":"1.3","metadata":{"dropped":[],"structure_method":"heading"},"elements":[{"element_id":"e-1","type":"paragraph","content":"C","id":"C1","role":"control","title":null,"text":"C"}]}`))
	f.Add(conversionReportSeed("1.4", `{"dropped":[{"type":"row","page":3,"reason":"repeated header removed"},{"type":"table","page":null,"reason":"table 2 dropped"}],"structure":{"warnings":["mapping_rows_dropped"]}}`))
	f.Add(conversionReportSeed("1.4", `{"dropped":[{"type":"row","page":1,"reason":"`+strings.Repeat("a", 2000)+`"}]}`))
	f.Add(conversionReportSeed("1.4", `{"dropped":[{"type":"row","page":1,"reason":"caf\u00e9"}]}`))
	f.Add(conversionReportSeed("1.4", `{"dropped":{"type":"row"}}`))
	f.Add(conversionReportSeed("1.7", `{"dropped":[{"type":"table","page":2,"reason":"table 1 dropped","cause":"unreadable","body_row_count":31}],"structure":{"warnings":["mapping_rows_dropped"]}}`))
	f.Add(conversionReportSeed("1.7", `{"dropped":[{"type":"row","page":3,"reason":"repeated header removed"}]}`))
	f.Add(conversionReportSeed("1.7", `{"dropped":[{"type":"row","page":3,"reason":"r","cause":"brand_new_cause"}]}`))
	f.Add(conversionReportSeed("1.7", `{"dropped":[{"type":"row","page":3,"reason":"r","cause":"unreadable","body_row_count":4}]}`))
	f.Add(conversionReportSeed("1.7", `{"dropped":[{"type":"table","page":3,"reason":"r","cause":"unreadable","body_row_count":1e2}]}`))
	f.Add(conversionReportSeed("1.7", `{"dropped":[{"type":"table","page":3,"reason":"r","cause":"unreadable","body_row_count":2147483648}]}`))
	f.Add(conversionReportSeed("1.6", `{"dropped":[{"type":"row","page":3,"reason":"r","cause":"rejoin_header"}]}`))
	f.Add(conversionReportSeed("01.7", `{"dropped":[{"type":"table","page":3,"reason":"r","cause":"unreadable","body_row_count":2}]}`))
	f.Add(conversionReportSeed("1.07", `{"dropped":[{"type":"row","page":3,"reason":"r","cause":"rejoin_header"}]}`))
	f.Add(conversionReportSeed("1.7", `{"dropped":[{"type":"row","page":1,"reason":"`+strings.Repeat("a", 257)+`","cause":"rejoin_header"}]}`))
	f.Add(deepControlChain(50))
	f.Add([]byte(`{"schema_version":"1.8","metadata":{"dropped":[],"title":null,"structure_method":"none","structure":{"warnings":["no_structure_found"]}},"elements":[{"element_id":"e-1","type":"heading","content":"Policy","level":1,"parent_id":null},{"element_id":"e-2","type":"table","content":"| a |\n|---|\n| 1 |","level":null,"parent_id":"e-1"}]}`))
	f.Add([]byte(`{"schema_version":"1.7","metadata":{"dropped":[],"structure_method":"none"},"elements":[{"element_id":"e-1","type":"paragraph","content":"x"}]}`))
	f.Add([]byte(`{"schema_version":"1.8","metadata":{"dropped":[],"structure_method":"none"},"elements":[{"element_id":"e-1","type":"paragraph","content":"C","id":"C1","role":"control","title":null,"text":"C"}]}`))

	f.Fuzz(func(t *testing.T, data []byte) {
		meta, err := catalog.AdaptIngestionOutput(data)
		if errors.Is(err, catalog.ErrUnstructuredIngestionOutput) {
			checkUnstructured(t, data, meta)
			return
		}
		if err != nil {
			return
		}
		if !catalog.IsIngestionOutput(data) {
			t.Fatalf("accepted output is not detected as ingestion output")
		}
		if meta.SchemaVersion == "" {
			t.Fatalf("accepted output has no schema version")
		}
		if !contentHashPattern.MatchString(meta.ContentHash) {
			t.Fatalf("accepted output has content hash %q, want 64 lowercase hex", meta.ContentHash)
		}
		if again, err := catalog.AdaptIngestionOutput(data); err != nil || again.ContentHash != meta.ContentHash {
			t.Fatalf("content hash is not stable across decodes: %q then %q (err %v)", meta.ContentHash, again.ContentHash, err)
		}
		if len(meta.SourceItems) == 0 {
			t.Fatalf("accepted output has no source items")
		}
		checkConversionReport(t, meta)
		seenIDs := make(map[string]bool, len(meta.SourceItems))
		repeatedID := false
		for _, item := range meta.SourceItems {
			if seenIDs[item.ID] {
				repeatedID = true
				break
			}
			seenIDs[item.ID] = true
		}
		// Repeated source IDs are BuildTree's to refuse; the adapter does not check them.
		if !repeatedID {
			if _, err := oscal.BuildTree(meta.SourceItems); err != nil {
				t.Fatalf("accepted source items do not build a tree: %v", err)
			}
		}
		for i, item := range meta.SourceItems {
			if item.ID == "" {
				t.Fatalf("source item %d has no ID", i)
			}
			if item.Class == "" && strings.TrimSpace(item.Title) == "" {
				t.Fatalf("group item %d has a blank title", i)
			}
			if item.Title != "" && strings.TrimSpace(item.Title) == "" {
				t.Fatalf("source item %d has a whitespace-only title", i)
			}
			if item.Text != "" && strings.TrimSpace(item.Text) == "" {
				t.Fatalf("source item %d has whitespace-only text", i)
			}
			for name, value := range item.Props {
				if !propertyName.MatchString(name) || strings.TrimSpace(value) == "" {
					t.Fatalf("source item %d has property %q with a bad name or blank value", i, name)
				}
			}
		}
	})
}

// deepControlChain renders schema 1.3 output with n controls, each the parent
// of the next.
func deepControlChain(n int) []byte {
	elements := make([]map[string]any, n)
	for i := range elements {
		e := map[string]any{"element_id": fmt.Sprintf("e-%d", i), "type": "heading", "content": "C",
			"level": i + 1, "parent_id": nil, "id": fmt.Sprintf("C%d", i), "role": "control", "title": nil, "text": "C"}
		if i > 0 {
			e["parent_id"] = fmt.Sprintf("e-%d", i-1)
		}
		if i == n-1 {
			e["type"], e["level"] = "paragraph", nil
		}
		elements[i] = e
	}
	data, err := json.Marshal(map[string]any{"schema_version": "1.3", "elements": elements,
		"metadata": map[string]any{"dropped": []any{}}})
	if err != nil {
		panic(err)
	}
	return data
}

// conversionReportSeed renders output of the given schema version (1.4 or
// later) with one control whose metadata carries the keys of report, a JSON
// object.
func conversionReportSeed(version, report string) []byte {
	return []byte(`{"schema_version":"` + version + `","metadata":{"structure_method":"heading",` + report[1:len(report)-1] + `},` +
		`"elements":[{"element_id":"e-1","type":"paragraph","content":"C","id":"C1","role":"control","title":null,"text":"C"}]}`)
}

// checkConversionReport asserts what every accepted conversion report holds.
// At most 20 entries per type, each reason printable ASCII with a non-space
// byte and at most 256 bytes from schema 1.7 (1024 below), and counts that
// cover at least the carried entries. From 1.7 every carried cause matches the
// cause pattern, body_row_count is present exactly on (table, unreadable),
// the verdict is decided and the cause counts sum to the type counts. Below
// 1.7 no entry has a cause and the verdict is undetermined.
// checkUnstructured asserts what AdaptIngestionOutput guarantees with
// ErrUnstructuredIngestionOutput: the method none, a stable content hash, no
// source items, and at least one element, each with a unique ref and
// non-blank content.
func checkUnstructured(t *testing.T, data []byte, meta catalog.IngestionMeta) {
	t.Helper()
	if meta.StructureMethod != "none" || meta.SourceItems != nil {
		t.Fatalf("unstructured output has method %q and %d source items, want none and nil", meta.StructureMethod, len(meta.SourceItems))
	}
	if !contentHashPattern.MatchString(meta.ContentHash) {
		t.Fatalf("unstructured output has content hash %q, want 64 lowercase hex", meta.ContentHash)
	}
	if again, err := catalog.AdaptIngestionOutput(data); !errors.Is(err, catalog.ErrUnstructuredIngestionOutput) || again.ContentHash != meta.ContentHash {
		t.Fatalf("unstructured content hash is not stable across decodes: %q then %q (err %v)", meta.ContentHash, again.ContentHash, err)
	}
	if len(meta.Elements) == 0 {
		t.Fatalf("unstructured output has no elements")
	}
	refs := make(map[string]bool, len(meta.Elements))
	for i, e := range meta.Elements {
		if refs[e.Ref] || e.Ref == "" || strings.TrimSpace(e.Content) == "" {
			t.Fatalf("element %d has a blank or repeated ref or blank content", i)
		}
		refs[e.Ref] = true
	}
	checkConversionReport(t, meta)
}

func checkConversionReport(t *testing.T, meta catalog.IngestionMeta) {
	t.Helper()
	r := meta.Conversion
	// The adapter reads both parts with Atoi, so "01.7" is accepted as 1.7.
	_, minorText, _ := strings.Cut(meta.SchemaVersion, ".")
	minor, err := strconv.Atoi(minorText)
	if err != nil {
		t.Fatalf("accepted schema version %q has no integer minor", meta.SchemaVersion)
	}
	withCauses := minor >= 7
	reasonLimit := 1024
	if withCauses {
		reasonLimit = 256
	}
	carried := map[string]int64{}
	for _, e := range r.Entries {
		carried[e.Type]++
		if len(e.Reason) < 1 || len(e.Reason) > reasonLimit || strings.TrimSpace(e.Reason) == "" {
			t.Fatalf("accepted a reason of %d bytes at schema %s", len(e.Reason), meta.SchemaVersion)
		}
		for i := 0; i < len(e.Reason); i++ {
			if e.Reason[i] < 0x20 || e.Reason[i] > 0x7e {
				t.Fatalf("accepted a reason with byte %#x at %d", e.Reason[i], i)
			}
		}
		if e.Page < 0 {
			t.Fatalf("accepted a negative page %d", e.Page)
		}
		if !withCauses {
			if e.Cause != "" || e.BodyRowCount != nil {
				t.Fatalf("schema %s entry carries cause %q or a body_row_count", meta.SchemaVersion, e.Cause)
			}
			continue
		}
		if !causePattern.MatchString(e.Cause) {
			t.Fatalf("accepted cause %q", e.Cause)
		}
		if unreadableTable := e.Type == "table" && e.Cause == "unreadable"; unreadableTable != (e.BodyRowCount != nil) {
			t.Fatalf("entry (%s, %s) has body_row_count %v", e.Type, e.Cause, e.BodyRowCount)
		}
		if e.BodyRowCount != nil && *e.BodyRowCount < 0 {
			t.Fatalf("accepted a negative body_row_count %d", *e.BodyRowCount)
		}
	}
	var total, kept int64
	for typ, n := range carried {
		if n > 20 {
			t.Fatalf("carried %d entries of type %q, want at most 20", n, typ)
		}
		if r.Counts[typ] < n {
			t.Fatalf("type %q: count %d is below the %d carried entries", typ, r.Counts[typ], n)
		}
		kept += n
	}
	for _, n := range r.Counts {
		total += n
	}
	if total < kept {
		t.Fatalf("counts sum to %d, below the %d carried entries", total, kept)
	}
	if !withCauses {
		if r.ContentLoss != catalog.ContentLossUndetermined || len(r.CauseCounts) != 0 {
			t.Fatalf("schema %s report has verdict %s and %d cause counts", meta.SchemaVersion, r.ContentLoss, len(r.CauseCounts))
		}
		return
	}
	if r.ContentLoss != catalog.ContentLossReported && r.ContentLoss != catalog.ContentLossNotReported {
		t.Fatalf("schema %s report has verdict %s", meta.SchemaVersion, r.ContentLoss)
	}
	var causeTotal int64
	for _, c := range r.CauseCounts {
		causeTotal += c.Count
	}
	if causeTotal != total {
		t.Fatalf("cause counts sum to %d, type counts to %d", causeTotal, total)
	}
	if want := meta.StructureMethod == "mapping" && r.ContentLoss == catalog.ContentLossReported; r.MappingContentDropped != want {
		t.Fatalf("MappingContentDropped = %v with method %q and verdict %s", r.MappingContentDropped, meta.StructureMethod, r.ContentLoss)
	}
}

// FuzzDecodeExtractionRecord feeds arbitrary bytes to the check a stored LLM
// extraction must pass before an import reuses it. An accepted record must
// cite only the fuzz elements, in order, with text that is theirs.
func FuzzDecodeExtractionRecord(f *testing.F) {
	const recipe = "0000000000000000000000000000000000000000000000000000000000000000"
	elements := []llmextract.Element{{Ref: "p-1", Content: "AC-1 Policy"}, {Ref: "p-2", Content: "Shall hold."}, {Ref: "p-3", Content: "Note."}}
	valid := `{"format":"crosscodex.llm-extraction-record.v1","recipe_hash":"` + recipe + `","ingestion_content_hash":"h","prompt_name":"structured-extract","prompt_version":"2.0.0","prompt_template_sha256":"t","model":"m","model_revision":"","temperature":0,"max_tokens":1,"chunk_chars":1000,"max_controls_per_chunk":1,"observed":[],"items":[{"id":"AC-1","title":"Policy","text":"AC-1 Policy\nShall hold.","refs":["p-1","p-2"]}],"items_sha256":"","report":{"chunks":1,"calls":1,"controls":1,"unassigned_elements":1,"chunks_without_controls":0,"rejected":null}}`
	sealed, err := catalog.ExportSealExtractionRecord([]byte(valid))
	if err != nil {
		f.Fatalf("seal seed: %v", err)
	}
	f.Add(sealed)
	f.Add([]byte(valid))
	f.Add([]byte(`{}`))
	f.Add([]byte(`null`))
	f.Add(append(append([]byte{}, sealed...), []byte(` {}`)...))
	f.Add(bytes.Replace(sealed, []byte(`"refs":["p-1","p-2"]`), []byte(`"refs":["p-2","p-1"]`), 1))
	f.Add(bytes.Replace(sealed, []byte(`"refs":["p-1","p-2"]`), []byte(`"refs":["p-1","p-3"]`), 1))
	f.Add([]byte(`{"format":"crosscodex.llm-extraction-record.v1","items":[{"id":"x","refs":["../../etc/passwd"]}]}`))

	f.Fuzz(func(t *testing.T, data []byte) {
		if err := catalog.ExportDecodeExtractionRecord(data, recipe, elements); err != nil {
			return
		}
		var rec struct {
			Items []struct {
				Text string   `json:"text"`
				Refs []string `json:"refs"`
			} `json:"items"`
		}
		if err := json.Unmarshal(data, &rec); err != nil {
			t.Fatalf("accepted record does not decode: %v", err)
		}
		next := 0
		for i, item := range rec.Items {
			var texts []string
			for _, ref := range item.Refs {
				for k := next; k < len(elements); k++ {
					if elements[k].Ref == ref {
						texts = append(texts, elements[k].Content)
						next = k + 1
						break
					}
				}
			}
			if len(texts) != len(item.Refs) || item.Text != strings.Join(texts, "\n") {
				t.Fatalf("accepted item %d whose text is not its cited elements' in order", i)
			}
		}
	})
}
