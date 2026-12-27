package catalog

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/complytime-labs/crosscodex/pkg/llmextract"
	"github.com/complytime-labs/crosscodex/pkg/oscal"
	"github.com/complytime-labs/crosscodex/pkg/storage"
)

// This file reads crosscodex-ingestion's structured output (the JSON document
// at a conversion's structured_json_uri) into the source items a catalog is
// built from. The contract is the ingestion repo's docs/usage/output-format.md
// and its JSON Schema structured-output-v1.json. The output comes from another
// service through object storage, so it is untrusted: AdaptIngestionOutput
// checks every rule it relies on before building anything. Only output whose
// elements carry roles names its controls. Output that ingestion hands back
// unstructured (schema 1.8, structure_method none) is returned as its ordered
// layout elements, for the import path to extract controls from with an LLM.

// Ingestion output schema rules this adapter is written against (schema v1).
const (
	// supportedIngestionMajor is the schema_version major this adapter reads.
	// Minors add optional fields that older readers ignore, except where a
	// minor tightens the contract: 1.4 makes metadata.structure_method
	// required and adds the role "section". Unknown enum values and roles are
	// refused (fail closed), so a later minor may be refused until this reader
	// learns it.
	supportedIngestionMajor = 1
	// maxIngestionHeadingLevel is the deepest heading level schema v1 allows.
	maxIngestionHeadingLevel = 100
	// structureMethodMinor is the first minor with metadata.structure_method
	// and the section role.
	structureMethodMinor = 4
	// droppedCauseMinor is the first minor whose metadata.dropped entries state
	// a cause. Every rule here that says "at 1.7" means a minor of at least
	// this, because the producer's schema applies its 1.7 rules to later minors.
	droppedCauseMinor = 7
	// unstructuredMinor is the first minor with structure_method none: a
	// document returned as its layout, with no roles, because ingestion found
	// no structure and the request allowed that (allow_unstructured).
	unstructuredMinor = 8
)

// Values of metadata.structure_method (schema 1.4; none since 1.8). A new
// value is a schema minor bump, so any other value is rejected.
const (
	ingestionMethodMapping = "mapping"
	ingestionMethodNone    = "none"
)

var ingestionStructureMethods = []string{ingestionMethodMapping, "heading", "table", "pattern", ingestionMethodNone}

// Element types defined by ingestion output schema v1. A new type is a major
// version change, so any other value is rejected.
const (
	ingestionTypeHeading   = "heading"
	ingestionTypeParagraph = "paragraph"
	ingestionTypeListItem  = "list_item"
	ingestionTypeTable     = "table"
)

var (
	// ErrUnsupportedSchema reports ingestion output whose schema_version is
	// missing, malformed, or of a major this server does not read.
	ErrUnsupportedSchema = errors.New("unsupported ingestion output schema")
	// ErrInvalidIngestionOutput reports ingestion output that breaks a rule of
	// the schema it declares.
	ErrInvalidIngestionOutput = errors.New("invalid ingestion output")
	// ErrRolelessIngestionOutput reports ingestion output below schema 1.4 whose
	// elements carry no role: it does not name its controls, and this server no
	// longer structures documents itself. The IngestionMeta returned with it is
	// the output's identity (schema version, content hash, mapping and HTML
	// profile); SourceItems is nil.
	ErrRolelessIngestionOutput = errors.New("ingestion output without roles")
	// ErrUnstructuredIngestionOutput reports schema 1.8 output whose
	// structure_method is none: ingestion found no headings, tables or
	// numbered lines and returned the document as its layout, so the output
	// names no controls. The IngestionMeta returned with it is the output's
	// identity (SchemaVersion, ContentHash, StructureMethod, HTMLProfileID,
	// HTMLProfileSHA256), CatalogTitle, Conversion and Elements; SourceItems
	// and CatalogVersion are unset.
	ErrUnstructuredIngestionOutput = errors.New("ingestion output without structure")
	// ErrInvalidConversionReport reports ingestion output whose metadata.dropped
	// or metadata.structure.warnings breaks a rule of this adapter. It does not
	// wrap ErrInvalidIngestionOutput. It is returned with the output's identity
	// (ContentHash and the rest of IngestionMeta apart from SourceItems,
	// CatalogTitle and CatalogVersion) already set.
	ErrInvalidConversionReport = errors.New("invalid conversion report")
	// ErrNoReproducibleContentHash reports a file whose import's content hash
	// cannot be computed from the file alone (ContentIdentity).
	ErrNoReproducibleContentHash = errors.New("the catalog's content hash cannot be computed from this file")
)

var (
	ingestionVersionPattern = regexp.MustCompile(`^(\d+)\.(\d+)$`)
	// ingestionPropertyName is the schema's rule for element property names.
	ingestionPropertyName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	// htmlProfileIDPattern, with maxHTMLProfileIDLen, is crosscodex-ingestion's
	// rule for an HTML profile id (schemas/html-profile-v1.schema.json). The id
	// reaches the signed ingest attestation, so it is bounded here; a mapping
	// id needs no such check because it is anchored to the gateway-validated
	// request.
	htmlProfileIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	// ingestionSHA256 is the form of a mapping or profile digest.
	ingestionSHA256 = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// droppedCodePattern is the rule for a dropped entry's type and, at schema
	// 1.7 and later, its cause.
	droppedCodePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	// warningCodePattern is the schema's rule for a structure warning code; the
	// length bound is maxWarningCodeLen.
	warningCodePattern = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
)

// ingestionContentPrefix versions the content hash. The hash covers the
// fields ingestionOutput decodes, so adding a field changes every hash:
// bump the prefix to v2 and add a README Upgrading note.
// maxHTMLProfileIDLen is the length half of htmlProfileIDPattern's rule.
const maxHTMLProfileIDLen = 128

// Bounds on the conversion report (metadata.dropped and
// metadata.structure.warnings). They bound a producer contract so the API
// response and the signed attestation stay small; they are not deployment
// tuning. A dropped entry's reason is shaped by an untrusted document, so it
// must never reach a prompt, a log or the attestation.
const (
	maxDroppedTypes        = 16        // distinct dropped-entry types
	maxDroppedCauses       = 16        // distinct dropped-entry causes (schema 1.7 and later)
	maxDroppedPerType      = 20        // entries carried per type; the count stays exact
	maxDroppedReasonLen    = 1024      // bytes, printable ASCII only; schema below 1.7
	maxDroppedReasonLen17  = 256       // the same rule from schema 1.7
	maxDroppedPage         = 1<<31 - 1 // the largest page that fits an int32
	maxDroppedBodyRows     = 1<<31 - 1 // the largest body_row_count that fits an int32
	maxDroppedPageDigits   = 10        // len("2147483647"): longer literals are refused unparsed
	maxWarningCodeLen      = 64        // bytes
	maxDistinctWarningCode = 32
)

const ingestionContentPrefix = "crosscodex.ingestion-content.v1\n"

// IngestionMeta describes an ingestion output: its identity and, for output
// that carries element roles, the source items a catalog is built from.
type IngestionMeta struct {
	// SchemaVersion is the output's schema_version, MAJOR.MINOR.
	SchemaVersion string
	// SourceItems is non-nil exactly when the output is accepted, which needs
	// element roles (schema 1.3 and later): one item per element with an id,
	// in element order, holding the source's own ID, title, text and
	// properties. It is nil with ErrRolelessIngestionOutput. A role "control"
	// item has Class ClassRequirement; a role "group" item has no Class and
	// becomes a Container through oscal.BuildTree, because the items under it
	// name it as their GroupID. An item under a control names it as ParentID.
	SourceItems []oscal.ControlItem
	// CatalogTitle is metadata.title, the catalog's name as the conversion's
	// mapping gives it, or the title the converter found in an unstructured
	// document; "" when null or absent. Set only with SourceItems or
	// Elements.
	CatalogTitle string
	// CatalogVersion is metadata.source.catalog_version; "" when null or
	// absent. Set only with SourceItems.
	CatalogVersion string
	// ContentHash identifies the conversion's content: hex SHA-256 of
	// ingestionContentPrefix and the JSON encoding of the fields the adapter
	// decodes. Unlike a hash of the raw bytes it ignores metadata such as
	// processing_time_ms, so re-converting the same source with the same
	// mapping gives the same value.
	ContentHash string
	// MappingID and MappingSHA256 are metadata.source.mapping's id and sha256;
	// "" when the conversion applied no mapping.
	MappingID     string
	MappingSHA256 string
	// StructureMethod is metadata.structure_method (schema 1.4 and later): how
	// the output's structure was found, one of mapping, heading, table,
	// pattern or (from 1.8) none. "mapping" is a reviewed mapping; heading,
	// table and pattern are ingestion's guess; none means it found no
	// structure. "" for pre-1.4 output.
	StructureMethod string
	// HTMLProfileID and HTMLProfileSHA256 are metadata.html_profile's id and
	// sha256; "" when the conversion applied no HTML profile.
	HTMLProfileID     string
	HTMLProfileSHA256 string
	// Conversion is what the conversion left out. It is set only with
	// SourceItems or Elements and is outside the content hash.
	Conversion ConversionReport
	// Elements are the layout elements of unstructured output, in document
	// order: Ref is the element_id, Content the element's content (a table's
	// is its Markdown). Set only with ErrUnstructuredIngestionOutput; both
	// are untrusted.
	Elements []llmextract.Element
}

// ContentLoss is the verdict on whether a conversion left out content, decided
// from the causes its dropped entries state.
type ContentLoss int

const (
	// ContentLossUnspecified is the zero value: there is no conversion report.
	ContentLossUnspecified ContentLoss = iota
	// ContentLossUndetermined means the output is below schema 1.7: its entries
	// state no cause, so no cause-based verdict exists.
	ContentLossUndetermined
	// ContentLossNotReported means that, at schema 1.7 or later, every dropped
	// entry has a routine cause and the conversion did not warn that a mapping
	// dropped rows. It is not proof that nothing needed was removed.
	ContentLossNotReported
	// ContentLossReported means that, at schema 1.7 or later, some dropped entry
	// has a cause that is not routine, or the conversion warned that a mapping
	// dropped rows.
	ContentLossReported
)

// String returns "" for no report, otherwise undetermined, not_reported or
// reported: the words the attestation, the CLI and the logs use.
func (l ContentLoss) String() string {
	switch l {
	case ContentLossUndetermined:
		return "undetermined"
	case ContentLossNotReported:
		return "not_reported"
	case ContentLossReported:
		return "reported"
	}
	return ""
}

// DroppedCauseCount is how many dropped entries state one cause.
type DroppedCauseCount struct {
	Cause string
	// Count is every entry with the cause, not only the carried ones.
	Count int64
	// Loss is true when the cause is not routine (see routineDroppedCauses).
	Loss bool
}

// DroppedEntry is one metadata.dropped entry: content the conversion left out.
type DroppedEntry struct {
	// Type is the kind of content left out. The producer's known values are
	// heading, table, row, furniture, paragraph and section; any other value
	// that passes the type rule is carried as it is.
	Type string
	// Page is the 1-based page, 0 when the entry has none (JSON null).
	Page int32
	// Reason is the producer's explanation: 1 to 256 bytes of printable ASCII
	// from schema 1.7, 1 to 1024 below. It is shaped by an untrusted document;
	// never log it, put it in a prompt or sign it.
	Reason string
	// Cause is why the content was left out (schema 1.7 and later), matching
	// ^[a-z][a-z0-9_]{0,31}$; "" below 1.7. A cause outside the producer's
	// documented set is carried as it is and counts as a loss.
	Cause string
	// BodyRowCount is the number of body rows of a table that was dropped whole.
	// It is non-nil exactly on a table entry whose cause is unreadable.
	BodyRowCount *int32
}

// ConversionReport is what metadata.dropped and metadata.structure.warnings
// say the conversion left out.
type ConversionReport struct {
	// Counts is the exact number of entries per type, for every entry. Non-nil,
	// possibly empty.
	Counts map[string]int64
	// Entries holds at most 20 entries per type, sorted by type. Within a type
	// the entries whose cause is a loss come first, then the others, each in
	// producer order. Below schema 1.7 every entry is in the second group.
	Entries []DroppedEntry
	// EntriesTruncated is true when some entry is in Counts but not in Entries.
	EntriesTruncated bool
	// Warnings are the distinct metadata.structure.warnings codes, sorted.
	Warnings []string
	// MappingContentDropped means the converter reported content that a mapping
	// could not read. It is true only under the mapping structure method. From
	// schema 1.7 it is ContentLoss == ContentLossReported; below, a heuristic
	// whose false is not proof that nothing was lost: see mappingContentDropped.
	MappingContentDropped bool
	// ContentLoss is the verdict decided from the causes, for every structure
	// method. See ContentLoss.
	ContentLoss ContentLoss
	// CauseCounts is the number of entries per cause, for every entry, sorted by
	// cause. Empty below schema 1.7.
	CauseCounts []DroppedCauseCount
	// UnreadableTableBodyRows is the sum of body_row_count over every entry: the
	// rows of the document, not controls, that tables dropped whole held.
	UnreadableTableBodyRows int64
}

// ingestionOutput and ingestionElement hold the schema v1 fields the adapter
// reads. The json tags define the content-hash encoding only (see
// ingestionContentPrefix). Decoding stays by exact key in
// decodeIngestionOutput and never json.Unmarshals into these structs, because
// tag matching is case-insensitive.
type ingestionOutput struct {
	SchemaVersion  *string               `json:"schema_version"`
	Elements       []ingestionElement    `json:"elements"`
	CatalogTitle   *string               `json:"title"`           // metadata.title
	CatalogVersion *string               `json:"catalog_version"` // metadata.source.catalog_version (since 1.3)
	Mapping        *ingestionMapping     `json:"mapping"`         // metadata.source.mapping
	HTMLProfile    *ingestionHTMLProfile `json:"html_profile"`    // metadata.html_profile
	// StructureMethod is metadata.structure_method (since 1.4). omitempty keeps
	// the hash of output below 1.4, which never carries it, unchanged.
	StructureMethod *string `json:"structure_method,omitempty"`
	// HasStructureMethod records that the key was present, even as null, so the
	// pre-1.4 rule can refuse it. It is not part of the content hash.
	HasStructureMethod bool `json:"-"`
}

// ingestionMapping is metadata.source.mapping: the named mapping the
// conversion applied.
type ingestionMapping struct {
	ID             string `json:"id"`
	SHA256         string `json:"sha256"`
	MappingVersion int    `json:"mapping_version"`
}

// ingestionHTMLProfile is metadata.html_profile: the HTML profile the
// conversion applied.
type ingestionHTMLProfile struct {
	ID     string `json:"id"`
	SHA256 string `json:"sha256"`
}

// The source-node fields (since 1.1 and 1.3) are read only on the source-ID
// path. The schema distinguishes an absent role, title or text key from a
// null value, so their presence is recorded apart from the value.
type ingestionElement struct {
	ElementID  string            `json:"element_id"`
	Type       string            `json:"type"`
	Content    string            `json:"content"`
	Level      *int              `json:"level"`
	ParentID   *string           `json:"parent_id"`
	ID         *string           `json:"id"`
	Role       *string           `json:"role"`
	Title      *string           `json:"title"`
	Text       *string           `json:"text"`
	Properties map[string]string `json:"properties"`
	HasRole    bool              `json:"has_role"`
	HasTitle   bool              `json:"has_title"`
	HasText    bool              `json:"has_text"`
}

// decodeIngestionOutput decodes data into the fields the adapter reads,
// matching schema keys exactly. A key that differs only in case (Level,
// SCHEMA_VERSION) is not the schema key, so like every unknown key it is
// ignored rather than folded onto the real one.
func decodeIngestionOutput(data []byte) (ingestionOutput, error) {
	var out ingestionOutput
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return out, invalidIngestionJSON("the document", err)
	}
	if err := decodeIngestionField(top, "schema_version", &out.SchemaVersion); err != nil {
		return out, invalidIngestionJSON("schema_version", err)
	}
	var metadata, source map[string]json.RawMessage
	if err := decodeIngestionField(top, "metadata", &metadata); err != nil {
		return out, invalidIngestionJSON("metadata", err)
	}
	if err := decodeIngestionField(metadata, "title", &out.CatalogTitle); err != nil {
		return out, invalidIngestionJSON("metadata.title", err)
	}
	if err := decodeIngestionField(metadata, "structure_method", &out.StructureMethod); err != nil {
		return out, invalidIngestionJSON("metadata.structure_method", err)
	}
	_, out.HasStructureMethod = metadata["structure_method"]
	if err := decodeIngestionField(metadata, "source", &source); err != nil {
		return out, invalidIngestionJSON("metadata.source", err)
	}
	if err := decodeIngestionField(source, "catalog_version", &out.CatalogVersion); err != nil {
		return out, invalidIngestionJSON("metadata.source.catalog_version", err)
	}
	if raw, ok := source["mapping"]; ok {
		var err error
		if out.Mapping, err = decodeIngestionMapping(raw); err != nil {
			return out, err
		}
	}
	if raw, ok := metadata["html_profile"]; ok {
		var err error
		if out.HTMLProfile, err = decodeIngestionHTMLProfile(raw); err != nil {
			return out, err
		}
	}
	var elements []map[string]json.RawMessage
	if err := decodeIngestionField(top, "elements", &elements); err != nil {
		return out, invalidIngestionJSON("elements", err)
	}
	out.Elements = make([]ingestionElement, len(elements))
	for i, raw := range elements {
		e := &out.Elements[i]
		fields := []struct {
			key string
			dst any
		}{
			{"element_id", &e.ElementID},
			{"type", &e.Type},
			{"content", &e.Content},
			{"level", &e.Level},
			{"parent_id", &e.ParentID},
			{"id", &e.ID},
			{"role", &e.Role},
			{"title", &e.Title},
			{"text", &e.Text},
			{"properties", &e.Properties},
		}
		for _, f := range fields {
			if err := decodeIngestionField(raw, f.key, f.dst); err != nil {
				return out, invalidIngestionJSON(fmt.Sprintf("elements[%d].%s", i, f.key), err)
			}
		}
		_, e.HasRole = raw["role"]
		_, e.HasTitle = raw["title"]
		_, e.HasText = raw["text"]
	}
	return out, nil
}

// decodeIngestionMapping decodes and validates metadata.source.mapping. The
// key is optional, but a present value must be an object with all three
// fields, so a null or partial mapping cannot pass as "no mapping".
func decodeIngestionMapping(raw json.RawMessage) (*ingestionMapping, error) {
	const path = "metadata.source.mapping"
	obj, err := decodeIngestionRefObject(raw, path)
	if err != nil {
		return nil, err
	}
	var m ingestionMapping
	if err := decodeIngestionRefFields(obj, path, []ingestionRefField{
		{"id", &m.ID}, {"sha256", &m.SHA256}, {"mapping_version", &m.MappingVersion},
	}); err != nil {
		return nil, err
	}
	if err := checkIngestionRef(path, m.ID, m.SHA256); err != nil {
		return nil, err
	}
	if m.MappingVersion < 1 {
		return nil, ingestionRefRule(path+".mapping_version", "is not an integer of 1 or more")
	}
	return &m, nil
}

// decodeIngestionHTMLProfile decodes and validates metadata.html_profile with
// the same rules as the mapping, minus the version.
func decodeIngestionHTMLProfile(raw json.RawMessage) (*ingestionHTMLProfile, error) {
	const path = "metadata.html_profile"
	obj, err := decodeIngestionRefObject(raw, path)
	if err != nil {
		return nil, err
	}
	var p ingestionHTMLProfile
	if err := decodeIngestionRefFields(obj, path, []ingestionRefField{
		{"id", &p.ID}, {"sha256", &p.SHA256},
	}); err != nil {
		return nil, err
	}
	if err := checkIngestionRef(path, p.ID, p.SHA256); err != nil {
		return nil, err
	}
	if len(p.ID) > maxHTMLProfileIDLen || !htmlProfileIDPattern.MatchString(p.ID) {
		return nil, ingestionRefRule(path+".id", fmt.Sprintf(
			"is not a valid profile id (lowercase letters, digits and hyphens, starting with a letter or digit, at most %d bytes)",
			maxHTMLProfileIDLen))
	}
	return &p, nil
}

type ingestionRefField struct {
	key string
	dst any
}

// decodeIngestionRefObject requires raw to be a JSON object; null is not one.
func decodeIngestionRefObject(raw json.RawMessage, path string) (map[string]json.RawMessage, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, invalidIngestionJSON(path, err)
	}
	if obj == nil {
		return nil, ingestionRefRule(path, "is null; when the conversion applied none the key is omitted")
	}
	return obj, nil
}

// decodeIngestionRefFields decodes each field of obj by exact key; every key
// is required.
func decodeIngestionRefFields(obj map[string]json.RawMessage, path string, fields []ingestionRefField) error {
	for _, f := range fields {
		raw, ok := obj[f.key]
		if !ok {
			return ingestionRefRule(path+"."+f.key, "is missing")
		}
		if err := json.Unmarshal(raw, f.dst); err != nil {
			return invalidIngestionJSON(path+"."+f.key, err)
		}
	}
	return nil
}

// checkIngestionRef applies the id and sha256 rules shared by the mapping and
// the HTML profile.
func checkIngestionRef(path, id, sha string) error {
	if strings.TrimSpace(id) == "" {
		return ingestionRefRule(path+".id", "is blank")
	}
	if !ingestionSHA256.MatchString(sha) {
		return ingestionRefRule(path+".sha256", "is not 64 lowercase hex digits")
	}
	return nil
}

func ingestionRefRule(where, problem string) error {
	return fmt.Errorf("%w: %s %s. Re-run the conversion; if it fails again, report it as an ingestion service bug",
		ErrInvalidIngestionOutput, where, problem)
}

// decodeIngestionField decodes obj[key] into dst; an absent key leaves dst
// unchanged.
func decodeIngestionField(obj map[string]json.RawMessage, key string, dst any) error {
	raw, ok := obj[key]
	if !ok {
		return nil
	}
	return json.Unmarshal(raw, dst)
}

func invalidIngestionJSON(where string, err error) error {
	return fmt.Errorf(
		"%w: %s is not valid JSON of the ingestion output shape (%v). Re-run the conversion; if it fails again, report it as an ingestion service bug",
		ErrInvalidIngestionOutput, where, err)
}

// IsIngestionOutput reports whether data is a JSON object with the
// schema_version and elements keys of crosscodex-ingestion output. It does not
// validate the document; AdaptIngestionOutput does.
func IsIngestionOutput(data []byte) bool {
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(data, &probe); err != nil {
		return false
	}
	_, hasVersion := probe["schema_version"]
	_, hasElements := probe["elements"]
	return hasVersion && hasElements
}

// AdaptIngestionOutput decodes crosscodex-ingestion structured output.
//
// When any element has a role key (schema 1.3 and later), the output is a
// structured source whose structure is taken as given (the source-ID path):
// IngestionMeta carries SourceItems, CatalogTitle and CatalogVersion. Each
// element with an id becomes one item with that id, title, text and
// properties; id-less elements (text kept for older readers) are skipped. An
// item whose parent element is a control names it as ParentID; one whose
// parent is a group names it as GroupID. Output that
// breaks the role contract (an id without role, title or text key, a role
// without an id, a role other than group or control, a parent without an id,
// a group under a control, a group without children, a blank id, title, text,
// metadata.title or catalog_version, a property name that is not a lowercase
// identifier or a blank property value) returns ErrInvalidIngestionOutput.
//
// Output with no role names no controls. At schema 1.4 and later that breaks
// the schema and returns ErrInvalidIngestionOutput. Below 1.4 the output is
// valid but cannot be imported: once every element passes the schema v1
// element rules, it returns ErrRolelessIngestionOutput together with the
// output's identity (SchemaVersion, ContentHash, MappingID, MappingSHA256,
// HTMLProfileID and HTMLProfileSHA256; SourceItems, CatalogTitle and
// CatalogVersion unset). Checks run in order: decode, schema_version,
// structure_method, at least one element, content hash, role test, conversion
// report, so a malformed role-less output reports its defect, not the
// sentinel.
//
// Output whose structure_method is none (schema 1.8 and later) has no roles
// by contract: an element with a role key is ErrInvalidIngestionOutput. Once
// every element passes the schema v1 element rules, metadata.title is null
// or non-blank and the conversion report is readable, it returns
// ErrUnstructuredIngestionOutput with the output's identity, CatalogTitle,
// Conversion and Elements.
//
// The conversion report (metadata.dropped and
// metadata.structure.warnings) is checked last, for output with roles: a
// report that breaks a rule returns ErrInvalidConversionReport together with
// the output's identity (as for ErrRolelessIngestionOutput) and no SourceItems.
//
// Fields the adapter does not know are ignored, as the schema requires of
// readers; keys match exactly, so a wrong-case key is an unknown field. A
// schema_version with another major returns ErrUnsupportedSchema;
// output that breaks a schema rule the adapter relies on returns
// ErrInvalidIngestionOutput. Error messages name elements by index and never
// quote document text.
func AdaptIngestionOutput(data []byte) (IngestionMeta, error) {
	out, err := decodeIngestionOutput(data)
	if err != nil {
		return IngestionMeta{}, err
	}
	version, minor, err := checkIngestionVersion(out.SchemaVersion)
	if err != nil {
		return IngestionMeta{}, err
	}
	if err := checkStructureMethod(out, minor); err != nil {
		return IngestionMeta{}, err
	}
	if len(out.Elements) == 0 {
		return IngestionMeta{}, fmt.Errorf(
			"%w: the output has no elements, so there is no content to structure into a catalog. Check that the source document has text (a scanned image without OCR text converts to nothing) and convert it again",
			ErrInvalidIngestionOutput)
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return IngestionMeta{}, fmt.Errorf("encoding the ingestion output for its content hash: %w", err)
	}
	digest := sha256.Sum256(append([]byte(ingestionContentPrefix), encoded...))
	identity := IngestionMeta{SchemaVersion: version, ContentHash: hex.EncodeToString(digest[:])}
	if out.StructureMethod != nil {
		identity.StructureMethod = *out.StructureMethod
	}
	if out.Mapping != nil {
		identity.MappingID, identity.MappingSHA256 = out.Mapping.ID, out.Mapping.SHA256
	}
	if out.HTMLProfile != nil {
		identity.HTMLProfileID, identity.HTMLProfileSHA256 = out.HTMLProfile.ID, out.HTMLProfile.SHA256
	}
	hasRoles := slices.ContainsFunc(out.Elements, func(e ingestionElement) bool { return e.HasRole })
	if identity.StructureMethod == ingestionMethodNone {
		return adaptUnstructured(data, out, identity, minor)
	}
	if !hasRoles && minor >= structureMethodMinor {
		return IngestionMeta{}, fmt.Errorf(
			"%w: schema 1.%d output has no element with a role; every 1.%d conversion names its controls. Re-run the conversion; if it recurs, report it as an ingestion service bug",
			ErrInvalidIngestionOutput, minor, structureMethodMinor)
	}
	if hasRoles {
		items, err := sourceItems(out.Elements, minor)
		if err != nil {
			return IngestionMeta{}, err
		}
		meta := identity
		meta.SourceItems = items
		for _, f := range []struct {
			key   string
			value *string
			dst   *string
		}{
			{"metadata.title", out.CatalogTitle, &meta.CatalogTitle},
			{"metadata.source.catalog_version", out.CatalogVersion, &meta.CatalogVersion},
		} {
			if f.value == nil {
				continue
			}
			if strings.TrimSpace(*f.value) == "" {
				return IngestionMeta{}, fmt.Errorf("%w: %s is blank; in output with roles it is a non-blank string or null. Re-run the conversion",
					ErrInvalidIngestionOutput, f.key)
			}
			*f.dst = *f.value
		}
		if meta.Conversion, err = decodeConversionReport(data, identity.StructureMethod, minor); err != nil {
			return identity, err
		}
		return meta, nil
	}

	sectionOf := make(map[string]int, len(out.Elements)) // heading element_ids, for parent_id checks
	seen := make(map[string]bool, len(out.Elements))
	for i, e := range out.Elements {
		if err := checkIngestionElement(i, e, seen, sectionOf); err != nil {
			return IngestionMeta{}, err
		}
		seen[e.ElementID] = true
		if e.Type == ingestionTypeHeading {
			sectionOf[e.ElementID] = len(sectionOf)
		}
	}
	return identity, fmt.Errorf("%w: schema 1.%d output has no element with a role, so it does not name its controls, and this server no longer structures documents itself. Convert the document again with crosscodex-ingestion output schema 1.4 or later (upgrade, or ask an operator to upgrade, the ingestion service), naming a mapping (--mapping, API field ingestion_mapping) if the ingestion server has one for this source",
		ErrRolelessIngestionOutput, minor)
}

// adaptUnstructured checks output whose structure_method is none and returns
// its layout elements with ErrUnstructuredIngestionOutput (see
// AdaptIngestionOutput). identity is the output's identity, already set.
func adaptUnstructured(data []byte, out ingestionOutput, identity IngestionMeta, minor int) (IngestionMeta, error) {
	sectionOf := make(map[string]int, len(out.Elements))
	seen := make(map[string]bool, len(out.Elements))
	elements := make([]llmextract.Element, len(out.Elements))
	for i, e := range out.Elements {
		if e.HasRole {
			return IngestionMeta{}, fmt.Errorf("%w: elements[%d] has a role, but structure_method none means no element has one. Re-run the conversion; if it recurs, report it as an ingestion service bug",
				ErrInvalidIngestionOutput, i)
		}
		if err := checkIngestionElement(i, e, seen, sectionOf); err != nil {
			return IngestionMeta{}, err
		}
		seen[e.ElementID] = true
		if e.Type == ingestionTypeHeading {
			sectionOf[e.ElementID] = len(sectionOf)
		}
		elements[i] = llmextract.Element{Ref: e.ElementID, Content: e.Content}
	}
	meta := identity
	if out.CatalogTitle != nil {
		if strings.TrimSpace(*out.CatalogTitle) == "" {
			return IngestionMeta{}, fmt.Errorf("%w: metadata.title is blank; it is a non-blank string or null. Re-run the conversion",
				ErrInvalidIngestionOutput)
		}
		meta.CatalogTitle = *out.CatalogTitle
	}
	var err error
	if meta.Conversion, err = decodeConversionReport(data, identity.StructureMethod, minor); err != nil {
		return identity, err
	}
	meta.Elements = elements
	return meta, fmt.Errorf("%w: ingestion found no headings, tables or numbered lines in the document and returned it as %d layout elements, so it names no controls",
		ErrUnstructuredIngestionOutput, len(elements))
}

// Content identity kinds returned by ContentIdentity.
const (
	// ContentKindIngestion: the hash is IngestionMeta.ContentHash.
	ContentKindIngestion = "ingestion"
	// ContentKindBytes: the hash is the SHA-256 of the raw bytes.
	ContentKindBytes = "bytes"
)

// ContentIdentity returns the content_hash ParseCatalog records for data
// and which rule produced it. Ingestion output that is not an OSCAL catalog
// takes the adapter's stable hash; anything else takes the SHA-256 of its
// bytes. It assumes a daemon with ingestion configured and no format hint, so
// it reports what an import would record, not whether the import would be
// accepted. It reports the hash even for output an import would refuse:
// role-less output below schema 1.4 (ErrRolelessIngestionOutput) gets its
// adapter hash, which is the hash an earlier server imported it under, and
// so does output whose conversion report is refused
// (ErrInvalidConversionReport). Unstructured output (structure_method none)
// returns ErrNoReproducibleContentHash: the catalog imported from it is
// LLM-extracted, and its hash covers the extraction, which the file alone
// cannot reproduce. Malformed ingestion output returns the adapter's error.
func ContentIdentity(data []byte) (kind, hash string, err error) {
	if !oscal.DetectCatalogJSON(data).IsCatalog && IsIngestionOutput(data) {
		meta, err := AdaptIngestionOutput(data)
		if errors.Is(err, ErrUnstructuredIngestionOutput) {
			return "", "", fmt.Errorf("%w: this is converted output with no structure (structure_method none), whose catalog's controls an LLM extracted, "+
				"so the catalog's content_hash covers the extraction (its recipe hash and the extracted controls), not only this file. "+
				"Read the catalog's content_hash with 'crosscodex catalog inspect <catalog-id>'; this file's own content hash, %s, is the "+
				"import's llm_extraction ingestion_content_hash", ErrNoReproducibleContentHash, meta.ContentHash)
		}
		if errors.Is(err, ErrRolelessIngestionOutput) || errors.Is(err, ErrInvalidConversionReport) {
			return ContentKindIngestion, meta.ContentHash, nil
		}
		if err != nil {
			return "", "", err
		}
		return ContentKindIngestion, meta.ContentHash, nil
	}
	return ContentKindBytes, storage.ContentHash(data), nil
}

// ingestionSchemaAdvice tells the caller which ingestion output this server
// accepts and what to do about output it does not. It is derived from the
// constants the adapter enforces: output below structureMethodMinor is refused
// as role-less (ErrRolelessIngestionOutput).
func ingestionSchemaAdvice() string {
	return fmt.Sprintf("This server reads crosscodex-ingestion output schema %d.%d or later within major %d. "+
		"Upgrade or downgrade the ingestion service (or ask an operator to) to a version that writes such output, then convert the document again",
		supportedIngestionMajor, structureMethodMinor, supportedIngestionMajor)
}

// checkIngestionVersion returns the schema_version and its minor. The
// version comes from an untrusted service response, so an error echoes at
// most 32 characters of it, quoted.
func checkIngestionVersion(v *string) (string, int, error) {
	if v == nil {
		return "", 0, fmt.Errorf("%w: schema_version is not MAJOR.MINOR (it is missing). %s",
			ErrUnsupportedSchema, ingestionSchemaAdvice())
	}
	m := ingestionVersionPattern.FindStringSubmatch(*v)
	if m == nil {
		return "", 0, fmt.Errorf("%w: schema_version %.32q is not MAJOR.MINOR. %s",
			ErrUnsupportedSchema, *v, ingestionSchemaAdvice())
	}
	major, err := strconv.Atoi(m[1])
	if err != nil || major != supportedIngestionMajor {
		return "", 0, fmt.Errorf("%w: schema_version %.32q has major %.16s, but this server reads major %d. %s",
			ErrUnsupportedSchema, *v, m[1], supportedIngestionMajor, ingestionSchemaAdvice())
	}
	minor, err := strconv.Atoi(m[2])
	if err != nil {
		return "", 0, fmt.Errorf("%w: schema_version %.32q has a minor that is not a small integer. %s",
			ErrUnsupportedSchema, *v, ingestionSchemaAdvice())
	}
	return *v, minor, nil
}

// checkStructureMethod enforces the schema 1.4 rules for
// metadata.structure_method: required from 1.4, forbidden below it, one of the
// closed enum (none only from 1.8), and "mapping" exactly when
// metadata.source.mapping is present.
// Messages never echo the value.
func checkStructureMethod(out ingestionOutput, minor int) error {
	if minor < structureMethodMinor {
		if out.HasStructureMethod {
			return ingestionRefRule("metadata.structure_method", fmt.Sprintf("is not allowed below schema 1.%d", structureMethodMinor))
		}
		return nil
	}
	if out.StructureMethod == nil {
		return ingestionRefRule("metadata.structure_method", "is missing or null; schema 1.4 output always names how its structure was found")
	}
	method := *out.StructureMethod
	if !slices.Contains(ingestionStructureMethods, method) {
		return ingestionRefRule("metadata.structure_method", "is not one of "+strings.Join(ingestionStructureMethods, ", "))
	}
	if method == ingestionMethodNone && minor < unstructuredMinor {
		return ingestionRefRule("metadata.structure_method", fmt.Sprintf("is none, which schema 1.%d introduced, but the output declares schema 1.%d", unstructuredMinor, minor))
	}
	switch {
	case method == ingestionMethodMapping && out.Mapping == nil:
		return ingestionRefRule("metadata.structure_method", "is mapping but metadata.source.mapping is absent")
	case method != ingestionMethodMapping && out.Mapping != nil:
		return ingestionRefRule("metadata.structure_method", "names a guessed structure but metadata.source.mapping is present")
	}
	return nil
}

// checkIngestionElement enforces the schema v1 rules the adapter relies on for
// elements[i]. seen holds the element_ids before it; sectionOf the headings
// among them.
func checkIngestionElement(i int, e ingestionElement, seen map[string]bool, sectionOf map[string]int) error {
	switch e.Type {
	case ingestionTypeHeading, ingestionTypeParagraph, ingestionTypeListItem, ingestionTypeTable:
	default:
		return fmt.Errorf(
			"%w: elements[%d] has type %.32q; schema v1 defines only heading, paragraph, list_item and table. Re-run conversion with a matching ingestion version",
			ErrInvalidIngestionOutput, i, e.Type)
	}
	if e.ElementID == "" {
		return fmt.Errorf("%w: elements[%d] has no element_id; every element needs a unique one. Re-run the conversion",
			ErrInvalidIngestionOutput, i)
	}
	if seen[e.ElementID] {
		return fmt.Errorf("%w: elements[%d] repeats the element_id of an earlier element; element_ids must be unique. Re-run the conversion",
			ErrInvalidIngestionOutput, i)
	}
	if strings.TrimSpace(e.Content) == "" {
		return fmt.Errorf("%w: elements[%d] has blank content; schema v1 never emits blank elements. Re-run the conversion",
			ErrInvalidIngestionOutput, i)
	}
	switch {
	case e.Type == ingestionTypeHeading && e.Level == nil:
		return fmt.Errorf("%w: elements[%d] is a heading with level null; a heading needs a level from 1 to %d. Re-run the conversion",
			ErrInvalidIngestionOutput, i, maxIngestionHeadingLevel)
	case e.Type == ingestionTypeHeading && (*e.Level < 1 || *e.Level > maxIngestionHeadingLevel):
		return fmt.Errorf("%w: elements[%d] is a heading with level %d, outside 1 to %d. Re-run the conversion",
			ErrInvalidIngestionOutput, i, *e.Level, maxIngestionHeadingLevel)
	case e.Type != ingestionTypeHeading && e.Level != nil:
		return fmt.Errorf("%w: elements[%d] is a %s with level %d; only headings have a level. Re-run the conversion",
			ErrInvalidIngestionOutput, i, e.Type, *e.Level)
	}
	if e.ParentID != nil {
		if _, ok := sectionOf[*e.ParentID]; !ok {
			return fmt.Errorf("%w: elements[%d] has a parent_id that is not an earlier heading; parent_id must name the heading the element sits under. Re-run the conversion",
				ErrInvalidIngestionOutput, i)
		}
	}
	return nil
}

// Element roles: group and control since schema 1.3, section since 1.4.
const (
	ingestionRoleGroup   = "group"
	ingestionRoleControl = "control"
	ingestionRoleSection = "section"
)

// sourceItems maps the elements of output that carries roles to one
// ControlItem per element with an id, in element order, after checking the
// schema v1 rules (checkIngestionElement) and the 1.3 role contract. Ingestion
// emits parents before children, and checkIngestionElement guarantees a
// parent_id names an earlier element.
func sourceItems(elements []ingestionElement, minor int) ([]oscal.ControlItem, error) {
	seen := make(map[string]bool, len(elements))
	sectionOf := make(map[string]int)
	itemOf := make(map[string]int, len(elements)) // element_id -> index in items
	items := make([]oscal.ControlItem, 0, len(elements))
	roles := make([]string, 0, len(elements))  // item index -> role
	elementOf := make([]int, 0, len(elements)) // item index -> element index
	children := make([]int, 0, len(elements))
	for i, e := range elements {
		if err := checkIngestionElement(i, e, seen, sectionOf); err != nil {
			return nil, err
		}
		seen[e.ElementID] = true
		if e.Type == ingestionTypeHeading {
			sectionOf[e.ElementID] = len(sectionOf)
		}

		if e.ID == nil {
			if e.HasRole || e.HasText {
				return nil, fmt.Errorf("%w: elements[%d] has a role or text but no id; schema 1.3 allows them only on an element with a source id. Re-run the conversion",
					ErrInvalidIngestionOutput, i)
			}
			continue
		}
		if strings.TrimSpace(*e.ID) == "" {
			return nil, fmt.Errorf("%w: elements[%d] has a blank id; a source id is a non-blank string or null. Re-run the conversion",
				ErrInvalidIngestionOutput, i)
		}
		if !e.HasRole || !e.HasTitle || !e.HasText {
			return nil, fmt.Errorf("%w: elements[%d] has an id but lacks the role, title or text key; in output with roles every element with an id carries all three (title and text may be null). Re-run the conversion with a matching ingestion version",
				ErrInvalidIngestionOutput, i)
		}
		if e.Role == nil || !slices.Contains([]string{ingestionRoleGroup, ingestionRoleControl, ingestionRoleSection}, *e.Role) {
			return nil, fmt.Errorf("%w: elements[%d] has a role other than group, control or section, the only roles schema 1.4 defines. Re-run the conversion with a matching ingestion version",
				ErrInvalidIngestionOutput, i)
		}
		if *e.Role == ingestionRoleSection && minor < structureMethodMinor {
			return nil, fmt.Errorf("%w: elements[%d] has the role section, which schema 1.%d introduced, but the output declares an older schema. Re-run the conversion with a matching ingestion version",
				ErrInvalidIngestionOutput, i, structureMethodMinor)
		}
		role := *e.Role
		group := role == ingestionRoleGroup
		if group && e.Title == nil {
			return nil, fmt.Errorf("%w: elements[%d] is a group with a null title; a group needs a title. Re-run the conversion or fix the mapping",
				ErrInvalidIngestionOutput, i)
		}

		item := oscal.ControlItem{ID: *e.ID, Props: e.Properties}
		for _, f := range []struct {
			key   string
			value *string
			dst   *string
		}{{"title", e.Title, &item.Title}, {"text", e.Text, &item.Text}} {
			if f.value == nil {
				continue
			}
			if strings.TrimSpace(*f.value) == "" {
				return nil, fmt.Errorf("%w: elements[%d] has a blank %s; schema 1.3 makes it a non-blank string or null. Re-run the conversion",
					ErrInvalidIngestionOutput, i, f.key)
			}
			*f.dst = *f.value
		}
		for name, value := range e.Properties {
			if !ingestionPropertyName.MatchString(name) || strings.TrimSpace(value) == "" {
				return nil, fmt.Errorf("%w: elements[%d] has a property whose name is not a lowercase identifier (a-z, 0-9, _; at most 64 characters) or whose value is blank. Re-run the conversion",
					ErrInvalidIngestionOutput, i)
			}
		}
		switch role {
		case ingestionRoleControl:
			item.Class = oscal.ClassRequirement
		case ingestionRoleSection:
			item.Class = oscal.ClassSection
		}
		if e.ParentID != nil {
			p, ok := itemOf[*e.ParentID]
			switch {
			case !ok:
				return nil, fmt.Errorf("%w: elements[%d] has a role, but its parent element has no id; in output with roles a source node's parent is a source node. Re-run the conversion",
					ErrInvalidIngestionOutput, i)
			case roles[p] == ingestionRoleGroup:
				item.GroupID = items[p].ID
			case group:
				return nil, fmt.Errorf("%w: elements[%d] is a group whose parent elements[%d] is a %s; groups nest only in groups. Re-run the conversion",
					ErrInvalidIngestionOutput, i, elementOf[p], roles[p])
			case role == ingestionRoleSection && roles[p] == ingestionRoleControl:
				return nil, fmt.Errorf("%w: elements[%d] is a section whose parent elements[%d] is a control; a section sits at the top level, under a group or under a section. Re-run the conversion",
					ErrInvalidIngestionOutput, i, elementOf[p])
			default:
				item.ParentID = items[p].ID
			}
			children[p]++
		}
		itemOf[e.ElementID] = len(items)
		items = append(items, item)
		roles = append(roles, role)
		elementOf = append(elementOf, i)
		children = append(children, 0)
	}
	for k := range items {
		if children[k] > 0 {
			continue
		}
		switch roles[k] {
		case ingestionRoleGroup:
			return nil, fmt.Errorf("%w: elements[%d] is a group with no child; an empty group would import as a control. Re-run the conversion",
				ErrInvalidIngestionOutput, elementOf[k])
		case ingestionRoleSection:
			return nil, fmt.Errorf("%w: elements[%d] is a section with no child element that has an id; a section introduces its children. Re-run the conversion",
				ErrInvalidIngestionOutput, elementOf[k])
		}
	}
	return items, nil
}

// knownDroppedTypes are the dropped-entry types the producer documents. Any
// other type that passes droppedCodePattern is carried and treated as a loss
// by mappingContentDropped (when unsure, warn).
var knownDroppedTypes = []string{"heading", "table", "row", "furniture", "paragraph", "section"}

// routineDroppedCauses are the producer's routine causes (output-format.md,
// "What was dropped"); every other cause is a loss, so a cause a later minor
// adds warns until this list learns it. Do not enumerate the losses. It is a
// code constant, not configuration: it is the meaning of a producer protocol
// enum, and a setting could only make a loss look routine.
var routineDroppedCauses = []string{"rejoin_header", "page_furniture", "declared_drop", "empty", "too_short"}

// droppedCauseUnreadable is the cause of a table the mapping could not read,
// the only entry that carries body_row_count.
const droppedCauseUnreadable = "unreadable"

// warningMappingRowsDropped is the structure warning code ingestion sets when
// a mapping could not read a row, line or group.
const warningMappingRowsDropped = "mapping_rows_dropped"

// conversionReportRule builds an ErrInvalidConversionReport that names the
// JSON path and the rule, never the offending value.
func conversionReportRule(where, problem string) error {
	return fmt.Errorf("%w: %s %s. Re-run the conversion; if it fails again, report it as an ingestion service bug",
		ErrInvalidConversionReport, where, problem)
}

// decodeConversionReport reads metadata.dropped and
// metadata.structure.warnings from data, which AdaptIngestionOutput has
// already decoded as a JSON object. Values are checked by rule; no
// encoding/json error is wrapped because it would quote the offending value.
func decodeConversionReport(data []byte, method string, minor int) (ConversionReport, error) {
	var top, metadata map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return ConversionReport{}, conversionReportRule("the document", "is not a JSON object")
	}
	if raw, ok := top["metadata"]; ok {
		if err := json.Unmarshal(raw, &metadata); err != nil {
			return ConversionReport{}, conversionReportRule("metadata", "is not a JSON object")
		}
	}
	report, err := decodeDropped(metadata["dropped"], minor)
	if err != nil {
		return ConversionReport{}, err
	}
	if report.Warnings, err = decodeStructureWarnings(metadata["structure"]); err != nil {
		return ConversionReport{}, err
	}
	if minor < droppedCauseMinor {
		report.ContentLoss = ContentLossUndetermined
		report.MappingContentDropped = mappingContentDropped(method, report)
		return report, nil
	}
	report.ContentLoss = ContentLossNotReported
	if slices.Contains(report.Warnings, warningMappingRowsDropped) || slices.ContainsFunc(report.CauseCounts, func(c DroppedCauseCount) bool { return c.Loss }) {
		report.ContentLoss = ContentLossReported
	}
	report.MappingContentDropped = method == ingestionMethodMapping && report.ContentLoss == ContentLossReported
	return report, nil
}

// decodeDropped reads metadata.dropped in one pass: it counts every entry,
// tallies every cause and body row, and keeps at most maxDroppedPerType
// entries per type for each of losses and routine entries (so at most twice
// that per type), over at most maxDroppedTypes types, so the memory held for
// entries is bounded. The carried entries are the kept losses, then kept
// routine entries up to maxDroppedPerType in all. raw, the array itself, is
// held once and is bounded by the upload size limit. raw is nil when the key
// is absent. Below droppedCauseMinor no entry states a cause, so every entry
// counts as routine here.
func decodeDropped(raw json.RawMessage, minor int) (ConversionReport, error) {
	const path = "metadata.dropped"
	report := ConversionReport{Counts: map[string]int64{}}
	if len(raw) == 0 {
		return report, conversionReportRule(path, "is missing; the producer always writes it, as [] when nothing was left out")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('[') {
		return report, conversionReportRule(path, "is not an array")
	}
	type keptEntries struct{ losses, routine []DroppedEntry }
	kept := map[string]*keptEntries{}
	causeCounts := map[string]int64{}
	for i := 0; dec.More(); i++ {
		var elem json.RawMessage
		if err := dec.Decode(&elem); err != nil {
			return report, conversionReportRule(path, "is not valid JSON")
		}
		where := fmt.Sprintf("%s[%d]", path, i)
		entry, err := decodeDroppedEntry(where, elem, minor)
		if err != nil {
			return report, err
		}
		if _, seen := report.Counts[entry.Type]; !seen && len(report.Counts) == maxDroppedTypes {
			return report, conversionReportRule(where+".type",
				fmt.Sprintf("would be a distinct type beyond the limit; at most %d distinct types are allowed", maxDroppedTypes))
		}
		if minor >= droppedCauseMinor {
			if _, seen := causeCounts[entry.Cause]; !seen && len(causeCounts) == maxDroppedCauses {
				return report, conversionReportRule(where+".cause",
					fmt.Sprintf("would be a distinct cause beyond the limit; at most %d distinct causes are allowed", maxDroppedCauses))
			}
			causeCounts[entry.Cause]++
		}
		report.Counts[entry.Type]++
		if entry.BodyRowCount != nil {
			// Each value is at most 2^31-1 and the entry count is bounded by the
			// upload size, so the int64 sum cannot overflow.
			report.UnreadableTableBodyRows += int64(*entry.BodyRowCount)
		}
		k := kept[entry.Type]
		if k == nil {
			k = &keptEntries{}
			kept[entry.Type] = k
		}
		group := &k.routine
		if minor >= droppedCauseMinor && !slices.Contains(routineDroppedCauses, entry.Cause) {
			group = &k.losses
		}
		if len(*group) < maxDroppedPerType {
			*group = append(*group, entry)
		}
	}
	types := make([]string, 0, len(kept))
	for t := range kept {
		types = append(types, t)
	}
	sort.Strings(types)
	for _, t := range types {
		k := kept[t]
		carried := append(slices.Clone(k.losses), k.routine[:min(len(k.routine), maxDroppedPerType-len(k.losses))]...)
		report.Entries = append(report.Entries, carried...)
		if report.Counts[t] > int64(len(carried)) {
			report.EntriesTruncated = true
		}
	}
	for cause, n := range causeCounts {
		report.CauseCounts = append(report.CauseCounts, DroppedCauseCount{
			Cause: cause, Count: n, Loss: !slices.Contains(routineDroppedCauses, cause)})
	}
	sort.Slice(report.CauseCounts, func(a, b int) bool { return report.CauseCounts[a].Cause < report.CauseCounts[b].Cause })
	return report, nil
}

// decodeDroppedEntry checks one metadata.dropped element against the producer
// contract for the schema minor. At droppedCauseMinor and later it requires a
// cause and, on a table whose cause is unreadable, a body_row_count; below
// that it refuses either key, which no genuine older output carries. Other
// keys are ignored.
func decodeDroppedEntry(path string, raw json.RawMessage, minor int) (DroppedEntry, error) {
	var entry DroppedEntry
	var obj map[string]json.RawMessage
	if len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, &obj) != nil {
		return entry, conversionReportRule(path, "is not an object")
	}
	for _, key := range []string{"type", "page", "reason"} {
		if _, ok := obj[key]; !ok {
			return entry, conversionReportRule(path+"."+key, "is missing")
		}
	}
	typ, ok := jsonString(obj["type"])
	if !ok {
		return entry, conversionReportRule(path+".type", "is not a string")
	}
	if !droppedCodePattern.MatchString(typ) {
		return entry, conversionReportRule(path+".type", "does not match ^[a-z][a-z0-9_]{0,31}$")
	}
	entry.Type = typ
	page, err := decodeDroppedPage(path+".page", obj["page"])
	if err != nil {
		return entry, err
	}
	entry.Page = page
	reason, ok := jsonString(obj["reason"])
	if !ok {
		return entry, conversionReportRule(path+".reason", "is not a string")
	}
	if err := checkDroppedReason(path+".reason", reason, minor); err != nil {
		return entry, err
	}
	entry.Reason = reason
	if minor < droppedCauseMinor {
		for _, key := range []string{"cause", "body_row_count"} {
			if _, present := obj[key]; present {
				return entry, conversionReportRule(path+"."+key, fmt.Sprintf("is not allowed below schema 1.%d", droppedCauseMinor))
			}
		}
		return entry, nil
	}
	rawCause, ok := obj["cause"]
	if !ok {
		return entry, conversionReportRule(path+".cause", fmt.Sprintf("is missing; schema 1.%d and later require it", droppedCauseMinor))
	}
	cause, ok := jsonString(rawCause)
	if !ok {
		return entry, conversionReportRule(path+".cause", "is not a string")
	}
	if !droppedCodePattern.MatchString(cause) {
		return entry, conversionReportRule(path+".cause", "does not match ^[a-z][a-z0-9_]{0,31}$")
	}
	entry.Cause = cause
	rawRows, hasRows := obj["body_row_count"]
	unreadableTable := entry.Type == "table" && entry.Cause == droppedCauseUnreadable
	switch {
	case unreadableTable && !hasRows:
		return entry, conversionReportRule(path+".body_row_count", fmt.Sprintf("is missing; schema 1.%d requires it on a table entry whose cause is unreadable", droppedCauseMinor))
	case !unreadableTable && hasRows:
		return entry, conversionReportRule(path+".body_row_count", "is only allowed on a table entry whose cause is unreadable")
	case hasRows:
		n, ok := parseDigitsLiteral(rawRows)
		if !ok || n > maxDroppedBodyRows {
			return entry, conversionReportRule(path+".body_row_count", "is not an integer from 0 to 2147483647 written as digits only")
		}
		rows := int32(n)
		entry.BodyRowCount = &rows
	}
	return entry, nil
}

// jsonString returns the string a JSON string literal holds; ok is false for
// any other kind of value.
func jsonString(raw json.RawMessage) (s string, ok bool) {
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	return s, json.Unmarshal(raw, &s) == nil
}

// decodeDroppedPage accepts null (page 0) or a JSON integer literal of digits
// only, from 1 to maxDroppedPage. The literal is checked before it is parsed,
// so a multi-kilobyte number costs nothing.
func decodeDroppedPage(path string, raw json.RawMessage) (int32, error) {
	if string(raw) == "null" {
		return 0, nil
	}
	n, ok := parseDigitsLiteral(raw)
	if !ok || n < 1 || n > maxDroppedPage {
		return 0, conversionReportRule(path, "is not null or an integer from 1 to 2147483647 written as digits only")
	}
	return int32(n), nil
}

// parseDigitsLiteral returns the value of a JSON number literal that is at most
// maxDroppedPageDigits bytes of digits and nothing else. The literal is checked
// before it is parsed, so a multi-kilobyte number costs nothing; the caller
// checks the range.
func parseDigitsLiteral(raw json.RawMessage) (int64, bool) {
	if len(raw) == 0 || len(raw) > maxDroppedPageDigits {
		return 0, false
	}
	for _, b := range raw {
		if b < '0' || b > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(string(raw), 10, 64)
	return n, err == nil
}

// checkDroppedReason requires 1 to maxDroppedReasonLen17 bytes from schema 1.7
// (maxDroppedReasonLen below), each U+0020 to U+007E, with at least one that is
// not a space. Printable ASCII only, because
// unicode.IsPrint passes invisible and stacking runes. A reason is never
// truncated: that would rewrite the producer's evidence.
func checkDroppedReason(path, reason string, minor int) error {
	limit := maxDroppedReasonLen
	if minor >= droppedCauseMinor {
		limit = maxDroppedReasonLen17
	}
	if reason == "" || len(reason) > limit {
		return conversionReportRule(path, fmt.Sprintf("is not 1 to %d bytes", limit))
	}
	for i := 0; i < len(reason); i++ {
		if reason[i] < 0x20 || reason[i] > 0x7e {
			return conversionReportRule(path, "has a byte outside printable ASCII (U+0020 to U+007E)")
		}
	}
	if strings.TrimSpace(reason) == "" {
		return conversionReportRule(path, "is only spaces")
	}
	return nil
}

// decodeStructureWarnings reads metadata.structure.warnings. raw is
// metadata.structure; nil, or an object without warnings, means no warnings.
// It returns the distinct codes, sorted.
func decodeStructureWarnings(raw json.RawMessage) ([]string, error) {
	const path = "metadata.structure"
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var structure map[string]json.RawMessage
	if raw[0] != '{' || json.Unmarshal(raw, &structure) != nil {
		return nil, conversionReportRule(path, "is not an object")
	}
	rawWarnings, ok := structure["warnings"]
	if !ok {
		return nil, nil
	}
	var elems []json.RawMessage
	if len(rawWarnings) == 0 || rawWarnings[0] != '[' || json.Unmarshal(rawWarnings, &elems) != nil {
		return nil, conversionReportRule(path+".warnings", "is not an array of strings")
	}
	distinct := map[string]struct{}{}
	for i, elem := range elems {
		where := fmt.Sprintf("%s.warnings[%d]", path, i)
		code, ok := jsonString(elem)
		if !ok {
			return nil, conversionReportRule(where, "is not a string")
		}
		if len(code) > maxWarningCodeLen || !warningCodePattern.MatchString(code) {
			return nil, conversionReportRule(where, fmt.Sprintf("is not a code matching ^[a-z][a-z0-9_]*$ of at most %d bytes", maxWarningCodeLen))
		}
		distinct[code] = struct{}{}
		if len(distinct) > maxDistinctWarningCode {
			return nil, conversionReportRule(where, fmt.Sprintf("would be a distinct code beyond the limit; at most %d distinct codes are allowed", maxDistinctWarningCode))
		}
	}
	codes := make([]string, 0, len(distinct))
	for c := range distinct {
		codes = append(codes, c)
	}
	sort.Strings(codes)
	return codes, nil
}

// mappingContentDropped derives ConversionReport.MappingContentDropped: the
// converter reported content that a mapping could not read. It applies only
// below schema 1.7, whose entries state no cause; from 1.7 the verdict comes
// from the causes (see decodeConversionReport). It is true when
// the structure method is mapping and the warnings contain
// mapping_rows_dropped, or there is a table entry, or there is an entry whose
// type is not one of the six known ones. It is false for every other method.
// It uses only machine-readable signals and never matches reason text; a
// mapping's intended drops (section, furniture) do not set it. False is not
// proof that nothing was lost: output from a converter older than the
// mapping_rows_dropped code reports an unreadable row only as a row entry,
// which is also what a harmless rejoin of a split table looks like.
func mappingContentDropped(method string, r ConversionReport) bool {
	if method != ingestionMethodMapping {
		return false
	}
	if slices.Contains(r.Warnings, warningMappingRowsDropped) {
		return true
	}
	for t := range r.Counts {
		if t == "table" || !slices.Contains(knownDroppedTypes, t) {
			return true
		}
	}
	return false
}
