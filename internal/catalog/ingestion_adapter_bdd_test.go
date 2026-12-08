//go:build !integration

package catalog_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/complytime-labs/crosscodex/internal/catalog"
	"github.com/complytime-labs/crosscodex/pkg/oscal"
	"github.com/complytime-labs/crosscodex/pkg/storage"
)

// ingestionFixtureElement is the subset of a crosscodex-ingestion element the
// specs compare against; it is decoded independently of the adapter.
type ingestionFixtureElement struct {
	ElementID string  `json:"element_id"`
	Type      string  `json:"type"`
	Content   string  `json:"content"`
	Level     *int    `json:"level"`
	ParentID  *string `json:"parent_id"`
}

func readIngestionFixture(name string) ([]byte, []ingestionFixtureElement) {
	data, err := os.ReadFile(filepath.Join("testdata", "ingestion", name))
	Expect(err).NotTo(HaveOccurred())
	var out struct {
		Elements []ingestionFixtureElement `json:"elements"`
	}
	Expect(json.Unmarshal(data, &out)).To(Succeed())
	return data, out.Elements
}

// ingestionDoc builds a schema-v1 document from elements given as maps, so a
// spec states only the fields under test.
func ingestionDoc(version string, elements ...map[string]any) []byte {
	for i, e := range elements {
		defaults := map[string]any{
			"element_id": "e-" + string(rune('a'+i)),
			"type":       "paragraph",
			"content":    "text",
			"page":       nil,
			"level":      nil,
			"parent_id":  nil,
			"style":      map[string]any{},
		}
		for k, v := range e {
			defaults[k] = v
		}
		elements[i] = defaults
	}
	if elements == nil {
		elements = []map[string]any{}
	}
	data, err := json.Marshal(map[string]any{
		"schema_version": version,
		"elements":       elements,
		"metadata":       map[string]any{"element_count": len(elements), "dropped": []any{}},
	})
	Expect(err).NotTo(HaveOccurred())
	return data
}

func heading(id string, level int, parent any, content string) map[string]any {
	return map[string]any{"element_id": id, "type": "heading", "level": level, "parent_id": parent, "content": content}
}

// withRole makes el a schema 1.3 source node: it sets id, role, title and text
// (nil encodes null) and, when props is non-nil, properties.
func withRole(el map[string]any, id, role string, title, text any, props map[string]string) map[string]any {
	el["id"], el["role"], el["title"], el["text"] = id, role, title, text
	if props != nil {
		el["properties"] = props
	}
	return el
}

// withCatalogMeta sets metadata.title and metadata.source.catalog_version on
// a document built by ingestionDoc (nil encodes null).
func withCatalogMeta(data []byte, title, version any) []byte {
	var doc map[string]any
	Expect(json.Unmarshal(data, &doc)).To(Succeed())
	meta := doc["metadata"].(map[string]any)
	meta["title"] = title
	meta["source"] = map[string]any{"kind": "structured", "format": "json", "catalog_version": version}
	out, err := json.Marshal(doc)
	Expect(err).NotTo(HaveOccurred())
	return out
}

var _ = Describe("AdaptIngestionOutput", func() {
	DescribeTable("refuses real role-less converter output, returning its identity",
		func(fixture string) {
			data, _ := readIngestionFixture(fixture)

			meta, err := catalog.AdaptIngestionOutput(data)
			Expect(err).To(MatchError(catalog.ErrRolelessIngestionOutput))
			Expect(meta.SchemaVersion).To(Equal("1.2"))
			Expect(meta.ContentHash).To(MatchRegexp(`^[0-9a-f]{64}$`))
			Expect(meta.SourceItems).To(BeNil())
		},
		Entry("NIST SP 800-171r3 PDF excerpt", "nist-sp800-171r3-excerpt.json"),
		Entry("EUR-Lex NIS2 HTML excerpt", "eurlex-nis2-32022L2555.json"),
	)

	It("ignores fields it does not know, at the top level and on elements", func() {
		plain := ingestionDoc("1.2", heading("e-1", 1, nil, "Scope"), map[string]any{"parent_id": "e-1"})
		var withExtra map[string]any
		Expect(json.Unmarshal(plain, &withExtra)).To(Succeed())
		withExtra["future_field"] = map[string]any{"x": 1}
		withExtra["elements"].([]any)[0].(map[string]any)["future_element_field"] = []any{"y"}
		extra, err := json.Marshal(withExtra)
		Expect(err).NotTo(HaveOccurred())

		want, err := catalog.AdaptIngestionOutput(plain)
		Expect(err).To(MatchError(catalog.ErrRolelessIngestionOutput))
		got, err := catalog.AdaptIngestionOutput(extra)
		Expect(err).To(MatchError(catalog.ErrRolelessIngestionOutput))
		Expect(got).To(Equal(want))
	})

	It("accepts a later minor of the supported major and reports the version", func() {
		meta, err := catalog.AdaptIngestionOutput(withStructureMethod(ingestionDoc("1.9", sensitiveControl("e-1", "SID-1")), "heading"))
		Expect(err).NotTo(HaveOccurred())
		Expect(meta.SchemaVersion).To(Equal("1.9"))
	})

	// Schema keys are case-sensitive: a wrong-case key is not the schema key,
	// so it is an unknown field and is ignored, never folded onto the real one.
	It("ignores wrong-case element keys as unknown fields instead of folding them", func() {
		_, err := catalog.AdaptIngestionOutput(ingestionDoc("1.0",
			map[string]any{"element_id": "p", "Type": "figure", "Level": 2, "CONTENT": " ", "Parent_ID": "x"}))
		Expect(err).To(MatchError(catalog.ErrRolelessIngestionOutput))
	})

	DescribeTable("rejects output it cannot trust, with an actionable error",
		func(data []byte, sentinel error, wantMessage string) {
			var err error
			Expect(func() { _, err = catalog.AdaptIngestionOutput(data) }).NotTo(Panic())
			Expect(err).To(MatchError(sentinel))
			Expect(err).To(MatchError(ContainSubstring(wantMessage)))
		},
		Entry("an unsupported major names the supported one",
			ingestionDoc("2.0", heading("e-1", 1, nil, "Scope")),
			catalog.ErrUnsupportedSchema, `schema_version "2.0" has major 2, but this server reads major 1`),
		Entry("an unsupported major says to re-run conversion",
			ingestionDoc("2.0", heading("e-1", 1, nil, "Scope")),
			catalog.ErrUnsupportedSchema, "re-run conversion with a matching ingestion version"),
		Entry("a schema_version that is not MAJOR.MINOR",
			ingestionDoc("v1", heading("e-1", 1, nil, "Scope")),
			catalog.ErrUnsupportedSchema, "is not MAJOR.MINOR"),
		Entry("a missing schema_version",
			[]byte(`{"elements":[]}`),
			catalog.ErrUnsupportedSchema, "is not MAJOR.MINOR"),
		Entry("empty elements",
			ingestionDoc("1.2"),
			catalog.ErrInvalidIngestionOutput, "has no elements"),
		Entry("malformed JSON",
			[]byte(`{"schema_version":"1.0","elements":[`),
			catalog.ErrInvalidIngestionOutput, "is not valid JSON"),
		Entry("a JSON array instead of an object",
			[]byte(`[1,2]`),
			catalog.ErrInvalidIngestionOutput, "is not valid JSON"),
		Entry("trailing data after the document",
			append(ingestionDoc("1.0", heading("e-1", 1, nil, "Scope")), []byte(`{}`)...),
			catalog.ErrInvalidIngestionOutput, "is not valid JSON"),
		Entry("a fractional level",
			[]byte(`{"schema_version":"1.0","elements":[{"element_id":"e","type":"heading","content":"x","level":1.5}]}`),
			catalog.ErrInvalidIngestionOutput, "is not valid JSON"),
		Entry("an unknown element type",
			ingestionDoc("1.2", map[string]any{"type": "figure"}),
			catalog.ErrInvalidIngestionOutput, `elements[0] has type "figure"`),
		Entry("blank content",
			ingestionDoc("1.2", map[string]any{"content": " \n\t"}),
			catalog.ErrInvalidIngestionOutput, "elements[0] has blank content"),
		Entry("a missing element_id",
			ingestionDoc("1.2", map[string]any{"element_id": ""}),
			catalog.ErrInvalidIngestionOutput, "elements[0] has no element_id"),
		Entry("a duplicate element_id",
			ingestionDoc("1.2", map[string]any{"element_id": "x"}, map[string]any{"element_id": "x"}),
			catalog.ErrInvalidIngestionOutput, "elements[1] repeats the element_id of an earlier element"),
		Entry("a heading without a level",
			ingestionDoc("1.2", map[string]any{"type": "heading"}),
			catalog.ErrInvalidIngestionOutput, "elements[0] is a heading with level null"),
		Entry("a heading level below 1",
			ingestionDoc("1.2", heading("e-1", 0, nil, "Scope")),
			catalog.ErrInvalidIngestionOutput, "elements[0] is a heading with level 0, outside 1 to 100"),
		Entry("a heading level above 100",
			ingestionDoc("1.2", heading("e-1", 101, nil, "Scope")),
			catalog.ErrInvalidIngestionOutput, "elements[0] is a heading with level 101, outside 1 to 100"),
		Entry("a level on a non-heading",
			ingestionDoc("1.2", map[string]any{"level": 2}),
			catalog.ErrInvalidIngestionOutput, "elements[0] is a paragraph with level 2"),
		Entry("a parent_id that refers forward",
			ingestionDoc("1.2", map[string]any{"parent_id": "h"}, heading("h", 1, nil, "Scope")),
			catalog.ErrInvalidIngestionOutput, "elements[0] has a parent_id that is not an earlier heading"),
		Entry("a parent_id that refers to a non-heading",
			ingestionDoc("1.2", map[string]any{"element_id": "p"}, map[string]any{"element_id": "q", "parent_id": "p"}),
			catalog.ErrInvalidIngestionOutput, "elements[1] has a parent_id that is not an earlier heading"),
		Entry("a wrong-case SCHEMA_VERSION, which is unknown, so schema_version is missing",
			[]byte(`{"SCHEMA_VERSION":"1.0","elements":[{"element_id":"e","type":"paragraph","content":"x"}]}`),
			catalog.ErrUnsupportedSchema, "schema_version is not MAJOR.MINOR (it is missing)"),
		Entry("a wrong-case Elements, which is unknown, so elements is empty",
			[]byte(`{"schema_version":"1.0","Elements":[{"element_id":"e","type":"paragraph","content":"x"}]}`),
			catalog.ErrInvalidIngestionOutput, "has no elements"),
		Entry("a wrong-case Level on a heading, which leaves level null",
			[]byte(`{"schema_version":"1.0","elements":[{"element_id":"e","type":"heading","content":"x","Level":1}]}`),
			catalog.ErrInvalidIngestionOutput, "elements[0] is a heading with level null"),
		Entry("a wrong-case Element_ID, which leaves element_id missing",
			[]byte(`{"schema_version":"1.0","elements":[{"Element_ID":"e","type":"paragraph","content":"x"}]}`),
			catalog.ErrInvalidIngestionOutput, "elements[0] has no element_id"),
		Entry("an element field of the wrong JSON type",
			[]byte(`{"schema_version":"1.0","elements":[{"element_id":7,"type":"paragraph","content":"x"}]}`),
			catalog.ErrInvalidIngestionOutput, "elements[0].element_id is not valid JSON"),
		// Source-node and metadata keys are decoded on every path, so a
		// schema-invalid value fails output without roles too.
		Entry("a non-string id on output without roles",
			ingestionDoc("1.2", map[string]any{"id": 5}),
			catalog.ErrInvalidIngestionOutput, "elements[0].id is not valid JSON"),
		Entry("metadata that is not an object, on output without roles",
			[]byte(`{"schema_version":"1.2","metadata":"x","elements":[{"element_id":"e","type":"paragraph","content":"x"}]}`),
			catalog.ErrInvalidIngestionOutput, "metadata is not valid JSON"),
	)

	DescribeTable("checks role-less output in order, so an earlier rule wins over the role test",
		func(data []byte, want error, wantText string) {
			_, err := catalog.AdaptIngestionOutput(data)
			Expect(err).To(MatchError(want))
			Expect(err).To(MatchError(ContainSubstring(wantText)))
			if want != catalog.ErrRolelessIngestionOutput {
				Expect(err).NotTo(MatchError(catalog.ErrRolelessIngestionOutput))
			}
		},
		Entry("schema 2.0 is an unsupported major", ingestionDoc("2.0", paragraphEl), catalog.ErrUnsupportedSchema, "2.0"),
		Entry("1.2 with a structure_method is invalid", withStructureMethod(ingestionDoc("1.2", paragraphEl), "heading"), catalog.ErrInvalidIngestionOutput, "structure_method"),
		Entry("1.2 with zero elements is invalid", ingestionDoc("1.2"), catalog.ErrInvalidIngestionOutput, "no elements"),
		Entry("1.2 with a duplicate element_id is invalid", dupElementIDs("1.2"), catalog.ErrInvalidIngestionOutput, "elements[1]"),
		Entry("valid 1.2 is refused as role-less", ingestionDoc("1.2", paragraphEl), catalog.ErrRolelessIngestionOutput, "schema 1.2 output has no element with a role"),
		Entry("1.2 with a malformed dropped is still refused as role-less", withMetadataKey(ingestionDoc("1.2", paragraphEl), "dropped", "none"), catalog.ErrRolelessIngestionOutput, "schema 1.2 output has no element with a role"),
		Entry("valid 1.4 without roles is invalid", withStructureMethod(ingestionDoc("1.4", paragraphEl), "heading"), catalog.ErrInvalidIngestionOutput, "every 1.4 conversion names its controls"),
	)

	It("reports a malformed role-less element by index, without echoing content or title", func() {
		_, err := catalog.AdaptIngestionOutput(dupElementIDs("1.2"))
		Expect(err).To(MatchError(catalog.ErrInvalidIngestionOutput))
		Expect(err).NotTo(MatchError(catalog.ErrRolelessIngestionOutput))
		Expect(err).To(MatchError(ContainSubstring("elements[1]")))
		Expect(err).NotTo(MatchError(Or(ContainSubstring("CANARY-CONTENT"), ContainSubstring("CANARY-TITLE"))))
	})

	It("refuses role-less 1.2 output with an error that says how to convert it again", func() {
		_, err := catalog.AdaptIngestionOutput(ingestionDoc("1.2", paragraphEl))
		Expect(err).To(MatchError("ingestion output without roles: schema 1.2 output has no element with a role, so it does not name its controls, " +
			"and this server no longer structures documents itself. Convert the document again with crosscodex-ingestion output schema 1.4 or later " +
			"(upgrade, or ask an operator to upgrade, the ingestion service), naming a mapping (--mapping, API field ingestion_mapping) " +
			"if the ingestion server has one for this source"))
	})
})

// paragraphEl is one valid role-less paragraph.
var paragraphEl = map[string]any{"element_id": "p", "content": "text"}

// dupElementIDs builds role-less output at schema version v whose second
// element repeats the first's element_id. Its content and metadata.title are
// canaries a spec asserts never reach the error.
func dupElementIDs(v string) []byte {
	return withCatalogMeta(ingestionDoc(v,
		map[string]any{"element_id": "dup", "content": "text"},
		map[string]any{"element_id": "dup", "content": "CANARY-CONTENT"}), "CANARY-TITLE", nil)
}

// sensitiveControl is a top-level role control paragraph whose id, title and
// text carry markers a contract-break spec asserts never reach the error.
func sensitiveControl(elementID, id string) map[string]any {
	return withRole(map[string]any{"element_id": elementID, "content": "Sensitive body."},
		id, "control", "Sensitive title", "Sensitive body.", nil)
}

func without(el map[string]any, key string) map[string]any {
	delete(el, key)
	return el
}

var _ = Describe("AdaptIngestionOutput with element roles", func() {
	It("maps an ASVS-shaped output to source items, skipping id-less text", func() {
		data := withCatalogMeta(ingestionDoc("1.3",
			withRole(heading("e-1", 1, nil, "Encoding and Sanitization"), "V1", "group", "Encoding and Sanitization", "Chapter intro.", nil),
			map[string]any{"element_id": "e-2", "content": "Chapter intro.", "parent_id": "e-1"},
			withRole(heading("e-3", 2, "e-1", "Architecture"), "V1.1", "group", "Architecture", nil, nil),
			withRole(map[string]any{"element_id": "e-4", "content": "Verify one.", "parent_id": "e-3"},
				"V1.1.1", "control", nil, "Verify one.", map[string]string{"level": "1"}),
			withRole(map[string]any{"element_id": "e-5", "content": "Verify two.", "parent_id": "e-3"},
				"V1.1.2", "control", nil, "Verify two.", map[string]string{"level": "2"}),
		), "Test Verification Standard", "5.0.0")

		meta, err := catalog.AdaptIngestionOutput(data)
		Expect(err).NotTo(HaveOccurred())
		Expect(meta.SchemaVersion).To(Equal("1.3"))
		Expect(meta.CatalogTitle).To(Equal("Test Verification Standard"))
		Expect(meta.CatalogVersion).To(Equal("5.0.0"))
		Expect(meta.SourceItems).To(Equal([]oscal.ControlItem{
			{ID: "V1", Title: "Encoding and Sanitization", Text: "Chapter intro."},
			{ID: "V1.1", Title: "Architecture", GroupID: "V1"},
			{ID: "V1.1.1", Text: "Verify one.", GroupID: "V1.1", Class: oscal.ClassRequirement, Props: map[string]string{"level": "1"}},
			{ID: "V1.1.2", Text: "Verify two.", GroupID: "V1.1", Class: oscal.ClassRequirement, Props: map[string]string{"level": "2"}},
		}))
	})

	It("links a control under a control by ParentID, outside any group", func() {
		data := withCatalogMeta(ingestionDoc("1.3",
			withRole(heading("e-1", 1, nil, "Account Management"), "AC-2", "control", "Account Management", "Manage accounts.", nil),
			map[string]any{"element_id": "e-2", "content": "Manage accounts.", "parent_id": "e-1", "id": nil},
			withRole(map[string]any{"element_id": "e-3", "content": "Automate it.", "parent_id": "e-1"},
				"AC-2(1)", "control", "Automated Account Management", "Automate it.", nil),
		), "Test Control Catalog", nil)

		meta, err := catalog.AdaptIngestionOutput(data)
		Expect(err).NotTo(HaveOccurred())
		Expect(meta.CatalogTitle).To(Equal("Test Control Catalog"))
		Expect(meta.CatalogVersion).To(BeEmpty())
		Expect(meta.SourceItems).To(Equal([]oscal.ControlItem{
			{ID: "AC-2", Title: "Account Management", Text: "Manage accounts.", Class: oscal.ClassRequirement},
			{ID: "AC-2(1)", Title: "Automated Account Management", Text: "Automate it.", ParentID: "AC-2", Class: oscal.ClassRequirement},
		}))
	})

	It("decodes null title, text and catalog title to empty strings", func() {
		data := withCatalogMeta(ingestionDoc("1.3",
			withRole(map[string]any{"element_id": "e-1", "content": "Body."}, "C-1", "control", nil, nil, nil),
		), nil, nil)

		meta, err := catalog.AdaptIngestionOutput(data)
		Expect(err).NotTo(HaveOccurred())
		Expect(meta.CatalogTitle).To(BeEmpty())
		Expect(meta.SourceItems).To(Equal([]oscal.ControlItem{{ID: "C-1", Class: oscal.ClassRequirement}}))
	})

	DescribeTable("rejects output breaking the role contract",
		func(data []byte, wantIndex string) {
			before := append([]byte(nil), data...)
			var (
				meta catalog.IngestionMeta
				err  error
			)
			Expect(func() { meta, err = catalog.AdaptIngestionOutput(data) }).NotTo(Panic())
			Expect(err).To(MatchError(catalog.ErrInvalidIngestionOutput))
			Expect(err).To(MatchError(ContainSubstring(wantIndex)))
			Expect(err).To(MatchError(ContainSubstring("Re-run the conversion")))
			Expect(err.Error()).NotTo(ContainSubstring("Sensitive"))
			Expect(err.Error()).NotTo(ContainSubstring("SID-"))
			Expect(meta).To(BeZero())
			Expect(data).To(Equal(before))
		},
		Entry("an id without a role",
			ingestionDoc("1.3", sensitiveControl("e-1", "SID-1"), without(sensitiveControl("e-2", "SID-2"), "role")),
			"elements[1]"),
		Entry("a role without an id",
			ingestionDoc("1.3", sensitiveControl("e-1", "SID-1"), without(sensitiveControl("e-2", "SID-2"), "id")),
			"elements[1]"),
		Entry("a role with a null id",
			ingestionDoc("1.3", sensitiveControl("e-1", "SID-1"),
				map[string]any{"element_id": "e-2", "content": "Sensitive body.", "id": nil, "role": "control", "title": nil, "text": nil}),
			"elements[1]"),
		Entry("a blank id",
			ingestionDoc("1.3", sensitiveControl("e-1", "SID-1"), sensitiveControl("e-2", " ")),
			"elements[1]"),
		Entry("a role outside group and control",
			ingestionDoc("1.3", sensitiveControl("e-1", "SID-1"),
				withRole(map[string]any{"element_id": "e-2", "content": "Sensitive body."}, "SID-2", "part", nil, nil, nil)),
			"elements[1]"),
		Entry("an id and role without the title key",
			ingestionDoc("1.3", sensitiveControl("e-1", "SID-1"), without(sensitiveControl("e-2", "SID-2"), "title")),
			"elements[1]"),
		Entry("an id and role without the text key",
			ingestionDoc("1.3", sensitiveControl("e-1", "SID-1"), without(sensitiveControl("e-2", "SID-2"), "text")),
			"elements[1]"),
		Entry("a group whose parent is a control",
			ingestionDoc("1.3",
				withRole(heading("e-1", 1, nil, "Sensitive heading"), "SID-1", "control", "Sensitive title", nil, nil),
				withRole(heading("e-2", 2, "e-1", "Sensitive heading"), "SID-2", "group", "Sensitive title", nil, nil),
				withRole(map[string]any{"element_id": "e-3", "content": "Sensitive body.", "parent_id": "e-2"}, "SID-3", "control", nil, "Sensitive body.", nil)),
			"elements[1]"),
		Entry("a group without children",
			ingestionDoc("1.3",
				sensitiveControl("e-1", "SID-1"),
				withRole(heading("e-2", 1, nil, "Sensitive heading"), "SID-2", "group", "Sensitive title", nil, nil)),
			"elements[1]"),
		Entry("a group with a null title",
			ingestionDoc("1.3",
				withRole(heading("e-1", 1, nil, "Sensitive heading"), "SID-1", "group", nil, nil, nil),
				withRole(map[string]any{"element_id": "e-2", "content": "Sensitive body.", "parent_id": "e-1"}, "SID-2", "control", nil, "Sensitive body.", nil)),
			"elements[0]"),
		Entry("text without an id",
			ingestionDoc("1.3", sensitiveControl("e-1", "SID-1"),
				map[string]any{"element_id": "e-2", "content": "Sensitive body.", "id": nil, "text": "Sensitive body."}),
			"elements[1]"),
		Entry("a null role",
			ingestionDoc("1.3", sensitiveControl("e-1", "SID-1"),
				map[string]any{"element_id": "e-2", "content": "Sensitive body.", "id": "SID-2", "role": nil, "title": nil, "text": nil}),
			"elements[1]"),
		Entry("a blank title",
			ingestionDoc("1.3", sensitiveControl("e-1", "SID-1"),
				withRole(map[string]any{"element_id": "e-2", "content": "Sensitive body."}, "SID-2", "control", " ", "Sensitive body.", nil)),
			"elements[1] has a blank title"),
		Entry("a blank text",
			ingestionDoc("1.3", sensitiveControl("e-1", "SID-1"),
				withRole(map[string]any{"element_id": "e-2", "content": "Sensitive body."}, "SID-2", "control", "Sensitive title", "\t", nil)),
			"elements[1] has a blank text"),
		Entry("a blank metadata.title",
			withCatalogMeta(ingestionDoc("1.3", sensitiveControl("e-1", "SID-1")), " ", nil),
			"metadata.title is blank"),
		Entry("a blank metadata.source.catalog_version",
			withCatalogMeta(ingestionDoc("1.3", sensitiveControl("e-1", "SID-1")), "Sensitive catalog", "\n"),
			"metadata.source.catalog_version is blank"),
		Entry("a property name that is not a lowercase identifier",
			ingestionDoc("1.3", sensitiveControl("e-1", "SID-1"),
				withRole(map[string]any{"element_id": "e-2", "content": "Sensitive body."}, "SID-2", "control", nil, "Sensitive body.",
					map[string]string{"Sensitive_name": "Sensitive value"})),
			"elements[1] has a property"),
		Entry("a blank property value",
			ingestionDoc("1.3", sensitiveControl("e-1", "SID-1"),
				withRole(map[string]any{"element_id": "e-2", "content": "Sensitive body."}, "SID-2", "control", nil, "Sensitive body.",
					map[string]string{"level": " "})),
			"elements[1] has a property"),
		Entry("a role element whose parent has no id",
			ingestionDoc("1.3",
				heading("e-1", 1, nil, "Sensitive heading"),
				withRole(map[string]any{"element_id": "e-2", "content": "Sensitive body.", "parent_id": "e-1"}, "SID-2", "control", nil, "Sensitive body.", nil)),
			"elements[1]"),
	)

	DescribeTable("refuses output without roles below 1.4, returning no source items",
		func(data []byte) {
			meta, err := catalog.AdaptIngestionOutput(data)
			Expect(err).To(MatchError(catalog.ErrRolelessIngestionOutput))
			Expect(meta.SourceItems).To(BeNil())
			Expect(meta.CatalogTitle).To(BeEmpty())
			Expect(meta.CatalogVersion).To(BeEmpty())
		},
		Entry("1.2 output with source ids", withCatalogMeta(ingestionDoc("1.2",
			map[string]any{"element_id": "e-1", "type": "heading", "level": 1, "content": "V1", "id": "V1", "title": "Chapter"},
			map[string]any{"element_id": "e-2", "content": "Verify.", "parent_id": "e-1", "id": "V1.1", "properties": map[string]string{"level": "1"}},
		), "Test Catalog", "5.0.0")),
		Entry("1.3 output with no roles", ingestionDoc("1.3",
			heading("e-1", 1, nil, "Scope"), map[string]any{"element_id": "e-2", "content": "Body.", "parent_id": "e-1"})),
		Entry("Docling PDF output", mustReadFile("testdata/ingestion/nist-sp800-171r3-excerpt.json")),
		Entry("Docling HTML output", mustReadFile("testdata/ingestion/eurlex-nis2-32022L2555.json")),
	)
})

// roleFixtureElement is the id and role of a schema-1.3 element, decoded
// independently of the adapter.
type roleFixtureElement struct {
	ID   *string `json:"id"`
	Role string  `json:"role"`
}

var _ = Describe("AdaptIngestionOutput with real schema 1.3 output", func() {
	DescribeTable("names the source's own controls and groups",
		func(fixture, wantTitle, wantVersion string, wantContainers, wantControls int, wantSample string, wantProps bool) {
			data, _ := readIngestionFixture(fixture)
			var out struct {
				Elements []roleFixtureElement `json:"elements"`
			}
			Expect(json.Unmarshal(data, &out)).To(Succeed())
			var groupIDs, controlIDs []string
			for _, e := range out.Elements {
				switch {
				case e.ID == nil:
				case e.Role == "group":
					groupIDs = append(groupIDs, *e.ID)
				case e.Role == "control":
					controlIDs = append(controlIDs, *e.ID)
				}
			}
			Expect(groupIDs).To(HaveLen(wantContainers))
			Expect(controlIDs).To(HaveLen(wantControls))

			meta, err := catalog.AdaptIngestionOutput(data)
			Expect(err).NotTo(HaveOccurred())
			Expect(meta.SchemaVersion).To(Equal("1.3"))
			Expect(meta.CatalogTitle).To(Equal(wantTitle))
			Expect(meta.CatalogVersion).To(Equal(wantVersion))

			tree, err := oscal.BuildTree(meta.SourceItems)
			Expect(err).NotTo(HaveOccurred())
			var gotContainers, gotControls []string
			for _, c := range tree.Containers {
				gotContainers = append(gotContainers, c.Identifier)
			}
			for _, it := range tree.Items {
				gotControls = append(gotControls, it.ID)
				Expect(it.Class).To(Equal(oscal.ClassRequirement))
				if wantProps {
					Expect(it.Props).To(HaveKey("level"), it.ID)
				}
			}
			Expect(gotContainers).To(ConsistOf(groupIDs))
			Expect(gotControls).To(Equal(controlIDs))
			Expect(gotControls).To(ContainElement(wantSample))
		},
		Entry("ASVS 5.0.0: chapters and sections are containers, requirements carry a level",
			"owasp-asvs-5.0.0-excerpt.json", "OWASP Application Security Verification Standard 5.0.0", "5.0.0", 11, 43, "V1.1.1", true),
		Entry("SP 800-53 Rev. 5: no containers",
			"nist-sp800-53r5-excerpt.json", "NIST SP 800-53 Revision 5 control catalog", "Revision 5", 0, 31, "AC-2(1)", false),
	)

	It("keeps ASVS V-prefixed requirements under their section and chapter", func() {
		data, _ := readIngestionFixture("owasp-asvs-5.0.0-excerpt.json")
		meta, err := catalog.AdaptIngestionOutput(data)
		Expect(err).NotTo(HaveOccurred())
		tree, err := oscal.BuildTree(meta.SourceItems)
		Expect(err).NotTo(HaveOccurred())

		identifiers := map[string]string{}
		for _, c := range tree.Containers {
			identifiers[c.Key] = c.Identifier
		}
		Expect(identifiers).To(ContainElements("V1", "V5", "V1.1", "V5.1"))
		for _, it := range tree.Items {
			Expect(it.ID).To(HavePrefix("V"))
			Expect(it.ContainerKey).NotTo(BeEmpty(), it.ID)
			Expect(it.ID).To(HavePrefix(identifiers[it.ContainerKey]+"."), it.ID)
		}
	})

	It("links SP 800-53 enhancements to their base control", func() {
		data, _ := readIngestionFixture("nist-sp800-53r5-excerpt.json")
		meta, err := catalog.AdaptIngestionOutput(data)
		Expect(err).NotTo(HaveOccurred())

		parents := map[string]string{}
		for _, it := range meta.SourceItems {
			parents[it.ID] = it.ParentID
		}
		Expect(parents).To(HaveKeyWithValue("AC-2", ""))
		Expect(parents).To(HaveKeyWithValue("AC-2(1)", "AC-2"))
		Expect(parents).To(HaveKeyWithValue("AC-3(2)", "AC-3"))
	})
})

// withStructureMethod sets metadata.structure_method on a document built by
// ingestionDoc (nil encodes null).
func withStructureMethod(data []byte, method any) []byte {
	var doc map[string]any
	Expect(json.Unmarshal(data, &doc)).To(Succeed())
	doc["metadata"].(map[string]any)["structure_method"] = method
	out, err := json.Marshal(doc)
	Expect(err).NotTo(HaveOccurred())
	return out
}

// withMetadataKey sets one metadata key on a document built by ingestionDoc.
func withMetadataKey(data []byte, key string, value any) []byte {
	var doc map[string]any
	Expect(json.Unmarshal(data, &doc)).To(Succeed())
	doc["metadata"].(map[string]any)[key] = value
	out, err := json.Marshal(doc)
	Expect(err).NotTo(HaveOccurred())
	return out
}

// withMappingRecord adds metadata.source.mapping to a document built by
// ingestionDoc.
func withMappingRecord(data []byte) []byte {
	var doc map[string]any
	Expect(json.Unmarshal(data, &doc)).To(Succeed())
	doc["metadata"].(map[string]any)["source"] = map[string]any{
		"kind": "structured", "format": "json",
		"mapping": map[string]any{"id": "m", "sha256": hashMappingSHA, "mapping_version": 1},
	}
	out, err := json.Marshal(doc)
	Expect(err).NotTo(HaveOccurred())
	return out
}

// sensitiveSection is an element that fails the rules only if its children or
// parent are wrong; its text and ids are canaries for the no-quoting check.
func sensitiveSection(elementID, id string, parent any) map[string]any {
	return withRole(map[string]any{"element_id": elementID, "type": "heading", "level": 1, "content": "Sensitive lead-in:", "parent_id": parent},
		id, "section", "Sensitive title", "Sensitive lead-in:", nil)
}

// childOf makes a control element with the given parent.
func childOf(elementID, id, parent string) map[string]any {
	return withRole(map[string]any{"element_id": elementID, "content": "Sensitive body.", "parent_id": parent},
		id, "control", nil, "Sensitive body.", nil)
}

// structureFixtureElement is the id, role and parent of a schema-1.4 element,
// decoded independently of the adapter.
type structureFixtureElement struct {
	ElementID string  `json:"element_id"`
	ParentID  *string `json:"parent_id"`
	ID        *string `json:"id"`
	Role      string  `json:"role"`
}

var _ = Describe("AdaptIngestionOutput with schema 1.4 structure", func() {
	validSection := func() []byte {
		return withStructureMethod(ingestionDoc("1.4",
			sensitiveSection("e-1", "SID-1", nil),
			map[string]any{"element_id": "e-2", "content": "Sensitive lead-in:", "parent_id": "e-1"},
			childOf("e-3", "SID-1.a", "e-1")), "heading")
	}

	It("maps a section to a ClassSection item that parents its children", func() {
		meta, err := catalog.AdaptIngestionOutput(validSection())
		Expect(err).NotTo(HaveOccurred())
		Expect(meta.SchemaVersion).To(Equal("1.4"))
		Expect(meta.StructureMethod).To(Equal("heading"))
		Expect(meta.SourceItems).To(Equal([]oscal.ControlItem{
			{ID: "SID-1", Title: "Sensitive title", Text: "Sensitive lead-in:", Class: oscal.ClassSection},
			{ID: "SID-1.a", Text: "Sensitive body.", ParentID: "SID-1", Class: oscal.ClassRequirement},
		}))
		Expect(meta.SourceItems[0].Props).NotTo(HaveKey("node-kind"))
	})

	It("puts a section under a group by GroupID and under a section by ParentID", func() {
		data := withStructureMethod(withMappingRecord(ingestionDoc("1.4",
			withRole(heading("e-1", 1, nil, "Group"), "G1", "group", "Group", nil, nil),
			withRole(heading("e-2", 2, "e-1", "Outer"), "G1.s", "section", "Outer", nil, nil),
			withRole(heading("e-3", 3, "e-2", "Inner"), "G1.s.t", "section", "Inner", nil, nil),
			childOf("e-4", "G1.s.t.a", "e-3"))), "mapping")

		meta, err := catalog.AdaptIngestionOutput(data)
		Expect(err).NotTo(HaveOccurred())
		Expect(meta.StructureMethod).To(Equal("mapping"))
		parents := map[string][2]string{}
		for _, it := range meta.SourceItems {
			parents[it.ID] = [2]string{it.GroupID, it.ParentID}
		}
		Expect(parents).To(Equal(map[string][2]string{
			"G1": {"", ""}, "G1.s": {"G1", ""}, "G1.s.t": {"", "G1.s"}, "G1.s.t.a": {"", "G1.s.t"},
		}))
		_, err = oscal.BuildTree(meta.SourceItems)
		Expect(err).NotTo(HaveOccurred())
	})

	It("leaves StructureMethod empty for pre-1.4 output", func() {
		data, _ := readIngestionFixture("owasp-asvs-5.0.0-excerpt.json")
		meta, err := catalog.AdaptIngestionOutput(data)
		Expect(err).NotTo(HaveOccurred())
		Expect(meta.StructureMethod).To(BeEmpty())
	})

	DescribeTable("rejects output breaking the structure_method or section rules",
		func(data []byte, wantProblem string) {
			before := append([]byte(nil), data...)
			var (
				meta catalog.IngestionMeta
				err  error
			)
			Expect(func() { meta, err = catalog.AdaptIngestionOutput(data) }).NotTo(Panic())
			Expect(err).To(MatchError(catalog.ErrInvalidIngestionOutput))
			Expect(err).To(MatchError(ContainSubstring(wantProblem)))
			Expect(err).To(MatchError(ContainSubstring("Re-run the conversion")))
			Expect(err.Error()).NotTo(ContainSubstring("Sensitive"))
			Expect(err.Error()).NotTo(ContainSubstring("SID-"))
			Expect(meta).To(BeZero())
			Expect(data).To(Equal(before))
		},
		Entry("1.4 with no method",
			ingestionDoc("1.4", sensitiveControl("e-1", "SID-1")),
			"metadata.structure_method is missing"),
		Entry("1.4 with a null method",
			withStructureMethod(ingestionDoc("1.4", sensitiveControl("e-1", "SID-1")), nil),
			"metadata.structure_method is missing"),
		Entry("an unknown method",
			withStructureMethod(ingestionDoc("1.4", sensitiveControl("e-1", "SID-1")), "Sensitive method"),
			"metadata.structure_method is not one of mapping, heading, table, pattern"),
		Entry("a method that is not a string",
			withStructureMethod(ingestionDoc("1.4", sensitiveControl("e-1", "SID-1")), 7),
			"metadata.structure_method is not valid JSON"),
		Entry("a method at 1.3",
			withStructureMethod(ingestionDoc("1.3", sensitiveControl("e-1", "SID-1")), "heading"),
			"metadata.structure_method is not allowed below schema 1.4"),
		Entry("a null method at 1.3",
			withStructureMethod(ingestionDoc("1.3", sensitiveControl("e-1", "SID-1")), nil),
			"metadata.structure_method is not allowed below schema 1.4"),
		Entry("mapping without source.mapping",
			withStructureMethod(ingestionDoc("1.4", sensitiveControl("e-1", "SID-1")), "mapping"),
			"is mapping but metadata.source.mapping is absent"),
		Entry("heading with source.mapping",
			withStructureMethod(withMappingRecord(ingestionDoc("1.4", sensitiveControl("e-1", "SID-1"))), "heading"),
			"metadata.source.mapping is present"),
		Entry("a section with no children",
			withStructureMethod(ingestionDoc("1.4", sensitiveControl("e-1", "SID-1"), sensitiveSection("e-2", "SID-2", nil)), "heading"),
			"elements[1] is a section with no child"),
		Entry("a section whose only child has no id",
			withStructureMethod(ingestionDoc("1.4", sensitiveSection("e-1", "SID-1", nil),
				map[string]any{"element_id": "e-2", "content": "Sensitive lead-in:", "parent_id": "e-1"}), "heading"),
			"elements[0] is a section with no child"),
		Entry("a section under a control",
			withStructureMethod(ingestionDoc("1.4",
				withRole(heading("e-1", 1, nil, "Sensitive heading"), "SID-1", "control", "Sensitive title", nil, nil),
				sensitiveSection("e-2", "SID-2", "e-1"),
				childOf("e-3", "SID-3", "e-2")), "heading"),
			"elements[1] is a section whose parent elements[0] is a control"),
		Entry("a group under a section",
			withStructureMethod(withMappingRecord(ingestionDoc("1.4",
				sensitiveSection("e-1", "SID-1", nil),
				withRole(heading("e-2", 2, "e-1", "Sensitive heading"), "SID-2", "group", "Sensitive title", nil, nil),
				childOf("e-3", "SID-3", "e-2"))), "mapping"),
			"elements[1] is a group whose parent elements[0] is a section"),
		Entry("1.4 output with no roles and method heading",
			withStructureMethod(ingestionDoc("1.4", heading("e-1", 1, nil, "Sensitive heading"),
				map[string]any{"element_id": "e-2", "content": "Sensitive body.", "parent_id": "e-1"}), "heading"),
			"schema 1.4 output has no element with a role"),
		Entry("1.4 output with no roles and method mapping",
			withStructureMethod(withMappingRecord(ingestionDoc("1.4", heading("e-1", 1, nil, "Sensitive heading"))), "mapping"),
			"schema 1.4 output has no element with a role"),
		Entry("a section at 1.3",
			ingestionDoc("1.3", sensitiveSection("e-1", "SID-1", nil), childOf("e-2", "SID-2", "e-1")),
			"elements[0] has the role section, which schema 1.4 introduced"),
	)

	DescribeTable("adapts the real schema 1.4 fixtures",
		func(fixture, wantTitleSubstring string, wantSections int) {
			data, _ := readIngestionFixture(fixture)
			var out struct {
				Elements []structureFixtureElement `json:"elements"`
			}
			Expect(json.Unmarshal(data, &out)).To(Succeed())
			idOf := map[string]string{}
			roleOf := map[string]string{}
			for _, e := range out.Elements {
				if e.ID != nil {
					idOf[e.ElementID], roleOf[e.ElementID] = *e.ID, e.Role
				}
			}
			var wantIDs []string
			wantParent := map[string]string{}
			sections := 0
			for _, e := range out.Elements {
				if e.ID == nil {
					continue
				}
				wantIDs = append(wantIDs, *e.ID)
				if e.ParentID != nil {
					wantParent[*e.ID] = idOf[*e.ParentID]
					Expect(roleOf[*e.ParentID]).To(Equal("section"), "only sections have children in %s", fixture)
				}
				if e.Role == "section" {
					sections++
				}
			}
			Expect(sections).To(Equal(wantSections))

			meta, err := catalog.AdaptIngestionOutput(data)
			Expect(err).NotTo(HaveOccurred())
			Expect(meta.SchemaVersion).To(Equal("1.4"))
			Expect(meta.StructureMethod).To(Equal("heading"))
			Expect(meta.MappingID).To(BeEmpty())
			Expect(meta.CatalogTitle).To(ContainSubstring(wantTitleSubstring))

			var gotIDs []string
			gotParent := map[string]string{}
			gotSections := 0
			for _, it := range meta.SourceItems {
				gotIDs = append(gotIDs, it.ID)
				Expect(it.GroupID).To(BeEmpty(), it.ID)
				if it.ParentID != "" {
					gotParent[it.ID] = it.ParentID
				}
				if it.Class == oscal.ClassSection {
					gotSections++
				} else {
					Expect(it.Class).To(Equal(oscal.ClassRequirement), it.ID)
				}
			}
			Expect(gotIDs).To(Equal(wantIDs))
			Expect(gotParent).To(Equal(wantParent))
			Expect(gotSections).To(Equal(wantSections))
			_, err = oscal.BuildTree(meta.SourceItems)
			Expect(err).NotTo(HaveOccurred())
		},
		Entry("SP 800-171r3 PDF: flat controls, no section", "nist-sp800-171r3-excerpt-1.4.json", "", 0),
		Entry("NIS2 HTML: lead-in clauses are sections", "eurlex-nis2-32022L2555-1.4.json", "DIRECTIVE (EU) 2022/2555", 2),
	)

	It("hashes structure_method, so only the method changing changes the hash", func() {
		hashFor := func(method string) string {
			doc := ingestionDoc("1.4", sensitiveControl("e-1", "SID-1"))
			meta, err := catalog.AdaptIngestionOutput(withStructureMethod(doc, method))
			Expect(err).NotTo(HaveOccurred())
			return meta.ContentHash
		}
		Expect(hashFor("heading")).To(Equal(hashFor("heading")))
		Expect(hashFor("heading")).NotTo(Equal(hashFor("table")))
	})
})

var _ = Describe("IsIngestionOutput", func() {
	DescribeTable("detects crosscodex-ingestion output",
		func(data []byte, want bool) {
			Expect(catalog.IsIngestionOutput(data)).To(Equal(want))
		},
		Entry("the PDF fixture", mustReadFile("testdata/ingestion/nist-sp800-171r3-excerpt.json"), true),
		Entry("the HTML fixture", mustReadFile("testdata/ingestion/eurlex-nis2-32022L2555.json"), true),
		Entry("output of an unsupported major", ingestionDoc("2.0"), true),
		Entry("an OSCAL catalog", mustReadFile("../../pkg/oscal/testdata/minimal_catalog.json"), false),
		Entry("an object without elements", []byte(`{"schema_version":"1.0"}`), false),
		Entry("an object without schema_version", []byte(`{"elements":[]}`), false),
		Entry("a JSON array", []byte(`[{"schema_version":"1.0","elements":[]}]`), false),
		Entry("plain text", []byte("schema_version elements"), false),
		Entry("PDF bytes", []byte("%PDF-1.7\n%\xe2\xe3\xcf\xd3\n1 0 obj\n<< /Type /Catalog >>\nendobj\n"), false),
		Entry("wrong-case keys", []byte(`{"SCHEMA_VERSION":"1.0","Elements":[]}`), false),
		Entry("empty input", []byte{}, false),
	)
})

// contentHashDoc is the base document of the content-hash specs, assembled
// from named pieces so a spec can reorder or rewrite one of them.
const (
	hashMappingSHA = "de791a43657db03a3a728c4ec1bc14b31d400c0cfe70958fbe7d958847a0ec36"
	hashOtherSHA   = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	hashMapping    = `{"id":"m","sha256":"` + hashMappingSHA + `","mapping_version":1}`
	hashElements   = `[{"element_id":"e-1","type":"heading","content":"G","level":1,"parent_id":null,"id":"G1","role":"group","title":"G","text":null,"properties":{"k":"v"}},` +
		`{"element_id":"e-2","type":"paragraph","content":"C","level":null,"parent_id":"e-1","id":"G1.1","role":"control","title":null,"text":"C","properties":{"level":"1"}}]`
	hashMetadata = `{"title":"Cat","source":{"kind":"structured","node_count":2,"unmapped_fields":[],"catalog_version":"1.0","mapping":` + hashMapping + `},"dropped":[],"processing_time_ms":9.4}`
	hashBase     = `{"schema_version":"1.3","elements":` + hashElements + `,"metadata":` + hashMetadata + `}`
)

// hashSwap returns a transform replacing the one occurrence of old in a
// document, failing the spec if old is absent so a typo cannot pass as "same".
func hashSwap(old, replacement string) func(string) string {
	return func(doc string) string {
		Expect(strings.Count(doc, old)).To(Equal(1), "%q must occur once in the base document", old)
		return strings.Replace(doc, old, replacement, 1)
	}
}

// contentHashOf is the content hash an import records for doc, which holds
// for role-less output that an import refuses too.
func contentHashOf(doc string) string {
	kind, hash, err := catalog.ContentIdentity([]byte(doc))
	Expect(err).NotTo(HaveOccurred())
	Expect(kind).To(Equal(catalog.ContentKindIngestion))
	return hash
}

var _ = Describe("content hash", func() {
	profile := func(sha string) string { return `{"id":"p","sha256":"` + sha + `"}` }
	withProfile := func(sha string) func(string) string {
		return hashSwap(`"processing_time_ms":9.4}`, `"processing_time_ms":9.4,"html_profile":`+profile(sha)+`}`)
	}

	DescribeTable("gives the same hash",
		func(transform func(string) string) {
			Expect(contentHashOf(transform(hashBase))).To(Equal(contentHashOf(hashBase)))
		},
		Entry("when processing_time_ms changes", hashSwap(`"processing_time_ms":9.4`, `"processing_time_ms":123.5`)),
		Entry("when top-level keys are reordered", func(string) string {
			return `{"metadata":` + hashMetadata + `,"elements":` + hashElements + `,"schema_version":"1.3"}`
		}),
		Entry("when whitespace is added", func(doc string) string {
			var out bytes.Buffer
			Expect(json.Indent(&out, []byte(doc), "", "    ")).To(Succeed())
			return out.String()
		}),
		Entry("when an unknown top-level key is added", hashSwap(`{"schema_version"`, `{"future":1,"schema_version"`)),
		Entry("when the mapping has unknown keys", hashSwap(`"mapping_version":1}`, `"mapping_version":1,"note":"x"}`)),
		Entry("when an element gains page and style", hashSwap(`"element_id":"e-1",`, `"element_id":"e-1","page":3,"style":{"b":true},`)),
		Entry("when source.node_count and unmapped_fields change", hashSwap(`"node_count":2,"unmapped_fields":[]`, `"node_count":9,"unmapped_fields":["x"]`)),
		Entry("when a duplicate title key ends on the same value", hashSwap(`"title":"Cat"`, `"title":"Other","title":"Cat"`)),
	)

	DescribeTable("gives a different hash",
		func(transform func(string) string) {
			Expect(contentHashOf(transform(hashBase))).NotTo(Equal(contentHashOf(hashBase)))
		},
		Entry("when element content changes", hashSwap(`"content":"C"`, `"content":"C2"`)),
		Entry("when an element role changes", hashSwap(`"role":"group"`, `"role":"control"`)),
		Entry("when an element title changes", hashSwap(`"title":"G"`, `"title":"H"`)),
		Entry("when a property value changes", hashSwap(`"k":"v"`, `"k":"w"`)),
		Entry("when catalog_version changes", hashSwap(`"catalog_version":"1.0"`, `"catalog_version":"2.0"`)),
		Entry("when metadata.title changes", hashSwap(`"title":"Cat"`, `"title":"Dog"`)),
		Entry("when the mapping sha256 changes", hashSwap(hashMappingSHA, hashOtherSHA)),
		Entry("when the mapping id changes", hashSwap(`"id":"m"`, `"id":"n"`)),
		Entry("when mapping_version changes", hashSwap(`"mapping_version":1`, `"mapping_version":2`)),
		Entry("when an html_profile is added", withProfile(hashMappingSHA)),
	)

	It("hashes the html_profile sha256", func() {
		Expect(contentHashOf(withProfile(hashMappingSHA)(hashBase))).NotTo(Equal(contentHashOf(withProfile(hashOtherSHA)(hashBase))))
	})

	It("reports the html_profile in the metadata, and none when absent", func() {
		with, err := catalog.AdaptIngestionOutput([]byte(withProfile(hashMappingSHA)(hashBase)))
		Expect(err).NotTo(HaveOccurred())
		Expect(with.HTMLProfileID).To(Equal("p"))
		Expect(with.HTMLProfileSHA256).To(Equal(hashMappingSHA))

		without, err := catalog.AdaptIngestionOutput([]byte(hashBase))
		Expect(err).NotTo(HaveOccurred())
		Expect(without.HTMLProfileID).To(BeEmpty())
		Expect(without.HTMLProfileSHA256).To(BeEmpty())
	})

	It("tells an absent element title from a null one", func() {
		absent := `{"schema_version":"1.3","elements":[{"element_id":"e-1","type":"paragraph","content":"x"}]}`
		null := `{"schema_version":"1.3","elements":[{"element_id":"e-1","type":"paragraph","content":"x","title":null}]}`
		Expect(contentHashOf(absent)).NotTo(Equal(contentHashOf(null)))
	})

	DescribeTable("hashes role-less output",
		func(fixture string) {
			data, _ := readIngestionFixture(fixture)
			meta, err := catalog.AdaptIngestionOutput(data)
			Expect(err).To(MatchError(catalog.ErrRolelessIngestionOutput))
			Expect(meta.ContentHash).To(MatchRegexp(`^[0-9a-f]{64}$`))

			retimed := regexp.MustCompile(`"processing_time_ms":\s*[0-9.eE+-]+`).ReplaceAll(data, []byte(`"processing_time_ms": 123456.789`))
			Expect(retimed).NotTo(Equal(data), "the fixture must carry processing_time_ms for this spec to mean anything")
			again, err := catalog.AdaptIngestionOutput(retimed)
			Expect(err).To(MatchError(catalog.ErrRolelessIngestionOutput))
			Expect(again.ContentHash).To(Equal(meta.ContentHash))
		},
		Entry("the NIS2 HTML fixture", "eurlex-nis2-32022L2555.json"),
		Entry("the SP 800-171r3 PDF fixture", "nist-sp800-171r3-excerpt.json"),
	)

	DescribeTable("ContentIdentity hashes the bytes of anything that is not ingestion output",
		func(content string) {
			kind, hash, err := catalog.ContentIdentity([]byte(content))
			Expect(err).NotTo(HaveOccurred())
			Expect(kind).To(Equal(catalog.ContentKindBytes))
			Expect(hash).To(Equal(storage.ContentHash([]byte(content))))
		},
		Entry("plain text", "not json at all"),
		Entry("JSON without elements", `{"schema_version":"1.3"}`),
		Entry("an OSCAL catalog", `{"catalog":{"uuid":"u","metadata":{"title":"t"}}}`),
		Entry("an OSCAL catalog that also looks like ingestion output",
			`{"catalog":{"uuid":"u","metadata":{"title":"t"}},"schema_version":"1","elements":[]}`),
	)

	It("ContentIdentity returns the adapter's hash for role-less output and the adapter's error for malformed output", func() {
		data, _ := readIngestionFixture("nist-sp800-171r3-excerpt.json")
		meta, err := catalog.AdaptIngestionOutput(data)
		Expect(err).To(MatchError(catalog.ErrRolelessIngestionOutput))
		Expect(meta.ContentHash).To(MatchRegexp(`^[0-9a-f]{64}$`))
		kind, hash, err := catalog.ContentIdentity(data)
		Expect(err).NotTo(HaveOccurred())
		Expect(kind).To(Equal(catalog.ContentKindIngestion))
		Expect(hash).To(Equal(meta.ContentHash))

		kind, hash, err = catalog.ContentIdentity([]byte(`{"schema_version":"1.3","elements":[]}`))
		Expect(err).To(MatchError(catalog.ErrInvalidIngestionOutput))
		Expect(kind).To(BeEmpty())
		Expect(hash).To(BeEmpty())
	})

	DescribeTable("exposes the mapping",
		func(fixture string, wantErr error, wantID, wantSHA string) {
			data, _ := readIngestionFixture(fixture)
			meta, err := catalog.AdaptIngestionOutput(data)
			if wantErr == nil {
				Expect(err).NotTo(HaveOccurred())
			} else {
				Expect(err).To(MatchError(wantErr))
			}
			Expect(meta.MappingID).To(Equal(wantID))
			Expect(meta.MappingSHA256).To(Equal(wantSHA))
		},
		Entry("an ASVS fixture with a mapping", "owasp-asvs-5.0.0-excerpt.json", nil, "owasp-asvs-5.0.0-json", "de791a43657db03a3a728c4ec1bc14b31d400c0cfe70958fbe7d958847a0ec36"),
		Entry("a role-less SP 800-171r3 fixture without one, returned with the role-less error", "nist-sp800-171r3-excerpt.json", catalog.ErrRolelessIngestionOutput, "", ""),
	)

	DescribeTable("returns the mapping and HTML profile with the role-less error",
		func(data []byte, wantMappingID, wantMappingSHA, wantProfileID, wantProfileSHA string) {
			meta, err := catalog.AdaptIngestionOutput(data)
			Expect(err).To(MatchError(catalog.ErrRolelessIngestionOutput))
			Expect(meta.MappingID).To(Equal(wantMappingID))
			Expect(meta.MappingSHA256).To(Equal(wantMappingSHA))
			Expect(meta.HTMLProfileID).To(Equal(wantProfileID))
			Expect(meta.HTMLProfileSHA256).To(Equal(wantProfileSHA))
		},
		Entry("the NIS2 1.2 HTML fixture names its HTML profile", mustReadFile("testdata/ingestion/eurlex-nis2-32022L2555.json"),
			"", "", "eur-lex-oj", "3d4cd14dd34981b997869bba2f784a8970d3b6803f2240f574c1cfa9f95d96d3"),
		Entry("an inline 1.2 output names its mapping", withMappingRecord(ingestionDoc("1.2", paragraphEl)),
			"m", hashMappingSHA, "", ""),
	)

	DescribeTable("rejects a malformed mapping or profile",
		func(transform func(string) string, path string) {
			_, err := catalog.AdaptIngestionOutput([]byte(transform(hashBase)))
			Expect(err).To(MatchError(catalog.ErrInvalidIngestionOutput))
			Expect(err.Error()).To(ContainSubstring(path))
			Expect(err.Error()).To(ContainSubstring("Re-run the conversion"))
		},
		Entry("a null mapping", hashSwap(hashMapping, `null`), "metadata.source.mapping"),
		Entry("a string mapping", hashSwap(hashMapping, `"m"`), "metadata.source.mapping"),
		Entry("a mapping without id", hashSwap(`"id":"m",`, ``), "metadata.source.mapping.id"),
		Entry("a mapping without sha256", hashSwap(`"sha256":"`+hashMappingSHA+`",`, ``), "metadata.source.mapping.sha256"),
		Entry("a mapping without mapping_version", hashSwap(`,"mapping_version":1`, ``), "metadata.source.mapping.mapping_version"),
		Entry("a blank mapping id", hashSwap(`"id":"m"`, `"id":"  "`), "metadata.source.mapping.id"),
		Entry("an uppercase mapping sha256", hashSwap(hashMappingSHA, strings.ToUpper(hashMappingSHA)), "metadata.source.mapping.sha256"),
		Entry("a 63-character mapping sha256", hashSwap(hashMappingSHA, hashMappingSHA[:63]), "metadata.source.mapping.sha256"),
		Entry("mapping_version 0", hashSwap(`"mapping_version":1`, `"mapping_version":0`), "metadata.source.mapping.mapping_version"),
		Entry("a fractional mapping_version", hashSwap(`"mapping_version":1`, `"mapping_version":1.5`), "metadata.source.mapping.mapping_version"),
		Entry("a null html_profile", hashSwap(`"processing_time_ms":9.4}`, `"processing_time_ms":9.4,"html_profile":null}`), "metadata.html_profile"),
		Entry("an html_profile without id", hashSwap(`"processing_time_ms":9.4}`, `"processing_time_ms":9.4,"html_profile":{"sha256":"`+hashMappingSHA+`"}}`), "metadata.html_profile.id"),
		Entry("a malformed html_profile sha256", hashSwap(`"processing_time_ms":9.4}`, `"processing_time_ms":9.4,"html_profile":`+profile("abc")+`}`), "metadata.html_profile.sha256"),
	)

	DescribeTable("refuses an html_profile id outside ingestion's profile-id rule, without echoing it",
		func(id string, schema string) {
			quoted, err := json.Marshal(id)
			Expect(err).NotTo(HaveOccurred())
			doc := strings.Replace(hashBase, `"schema_version":"1.3"`, `"schema_version":"`+schema+`"`, 1)
			doc = hashSwap(`"processing_time_ms":9.4}`,
				`"processing_time_ms":9.4,"html_profile":{"id":`+string(quoted)+`,"sha256":"`+hashMappingSHA+`"}}`)(doc)

			_, err = catalog.AdaptIngestionOutput([]byte(doc))

			Expect(err).To(MatchError(catalog.ErrInvalidIngestionOutput))
			Expect(err).To(MatchError(ContainSubstring("metadata.html_profile.id")))
			Expect(err).To(MatchError(ContainSubstring("Re-run the conversion")))
			Expect(err.Error()).NotTo(ContainSubstring(id))
		},
		Entry("an uppercase id", "EUR-LEX", "1.3"),
		Entry("an id with a space", "eur lex", "1.3"),
		Entry("an id with a control character", "eur\u0007lex", "1.3"),
		Entry("a leading hyphen", "-eur-lex", "1.3"),
		Entry("129 bytes", strings.Repeat("a", 129), "1.3"),
		Entry("an uppercase id at schema 1.2", "EUR-LEX", "1.2"),
	)

	It("accepts an html_profile id of exactly 128 bytes", func() {
		id := strings.Repeat("a", 128)
		doc := hashSwap(`"processing_time_ms":9.4}`,
			`"processing_time_ms":9.4,"html_profile":{"id":"`+id+`","sha256":"`+hashMappingSHA+`"}}`)(hashBase)

		meta, err := catalog.AdaptIngestionOutput([]byte(doc))

		Expect(err).NotTo(HaveOccurred())
		Expect(meta.HTMLProfileID).To(Equal(id))
	})

	DescribeTable("pins the v1 hash of each fixture",
		func(fixture, want string) {
			data, _ := readIngestionFixture(fixture)
			Expect(contentHashOf(string(data))).To(Equal(want))
		},
		Entry("the NIS2 HTML fixture", "eurlex-nis2-32022L2555.json",
			"08129ed7d8dde5fbe766064bc8816aaf690dc585917fcd4ce1d397504892099a"),
		Entry("the SP 800-171r3 PDF fixture", "nist-sp800-171r3-excerpt.json",
			"4972a9e2932b12f9a072daed8cb733ad51f0cc70da2194bd8e242cdd73cff3cf"),
		Entry("the SP 800-53r5 fixture", "nist-sp800-53r5-excerpt.json",
			"b55783a79ae22fd5e5a67a643eac65046d2f2342ba95413de0cd214684bf50a3"),
		Entry("the ASVS fixture", "owasp-asvs-5.0.0-excerpt.json",
			"a19a64cad1ad2bf35b634af7579baa3b8e23106760dc02ffca858626ec977231"),
	)
})

func mustReadFile(path string) []byte {
	data, err := os.ReadFile(path)
	if err != nil {
		panic(err)
	}
	return data
}

// reportOption changes how reportDoc builds its document.
type reportOption func(*reportSettings)

type reportSettings struct{ schema string }

// atSchema sets the document's schema_version; reportDoc defaults to 1.4.
func atSchema(version string) reportOption {
	return func(s *reportSettings) { s.schema = version }
}

// reportDoc builds a document, schema 1.4 unless atSchema says otherwise, with
// one control and the given structure method. metadata holds element_count
// plus the keys of report, a JSON object whose values are copied as they are
// (a spec can pass a literal such as 1e2 that a Go value would normalise). A
// "mapping" method gets a mapping record, as the schema requires.
func reportDoc(method, report string, opts ...reportOption) []byte {
	settings := reportSettings{schema: "1.4"}
	for _, opt := range opts {
		opt(&settings)
	}
	var keys map[string]json.RawMessage
	Expect(json.Unmarshal([]byte(report), &keys)).To(Succeed())
	metadata := map[string]any{"structure_method": method}
	for k, v := range keys {
		metadata[k] = v
	}
	doc := ingestionDoc(settings.schema, withRole(map[string]any{"element_id": "c"}, "C1", "control", nil, "text", nil))
	var parsed map[string]any
	Expect(json.Unmarshal(doc, &parsed)).To(Succeed())
	parsed["metadata"] = metadata
	if method == "mapping" {
		metadata["source"] = map[string]any{"kind": "structured", "format": "json",
			"mapping": map[string]any{"id": "m", "sha256": hashMappingSHA, "mapping_version": 1}}
	}
	out, err := json.Marshal(parsed)
	Expect(err).NotTo(HaveOccurred())
	return out
}

// entryOption adds a key to a dropped entry built by droppedEntry.
type entryOption func(fields *[]string)

// withEntryField adds key with rawJSON copied as it is, so a spec can pass
// null, 7 or 1e1 as well as a string.
func withEntryField(key, rawJSON string) entryOption {
	return func(fields *[]string) { *fields = append(*fields, `"`+key+`":`+rawJSON) }
}

// withCause adds the schema 1.7 cause, a string.
func withCause(cause string) entryOption { return withEntryField("cause", `"`+cause+`"`) }

// withBodyRowCount adds the schema 1.7 body_row_count, written as literal.
func withBodyRowCount(literal string) entryOption { return withEntryField("body_row_count", literal) }

// droppedEntry is the JSON of one metadata.dropped entry.
func droppedEntry(typ, page, reason string, opts ...entryOption) string {
	fields := []string{`"type":"` + typ + `"`, `"page":` + page, `"reason":"` + reason + `"`}
	for _, opt := range opts {
		opt(&fields)
	}
	return "{" + strings.Join(fields, ",") + "}"
}

// droppedReport is a report with the given dropped entries and no structure.
func droppedReport(entries ...string) string {
	return `{"dropped":[` + strings.Join(entries, ",") + `]}`
}

// warningsReport is a report with no dropped entries and the given warnings
// JSON (an array literal, or any other value for a refusal).
func warningsReport(warnings string) string {
	return `{"dropped":[],"structure":{"warnings":` + warnings + `}}`
}

// expectRefusedReport asserts the conversion-report refusal contract: the
// sentinel but not ErrInvalidIngestionOutput, the JSON path, a bounded
// message, no echo of the offending value and the identity already set. The
// expected schema version is the document's own.
func expectRefusedReport(data []byte, path, secret string) {
	var header struct {
		SchemaVersion string `json:"schema_version"`
	}
	Expect(json.Unmarshal(data, &header)).To(Succeed())
	meta, err := catalog.AdaptIngestionOutput(data)
	Expect(err).To(MatchError(catalog.ErrInvalidConversionReport))
	Expect(err).NotTo(MatchError(catalog.ErrInvalidIngestionOutput))
	Expect(err).To(MatchError(ContainSubstring(path)))
	Expect(len(err.Error())).To(BeNumerically("<", 512))
	if secret != "" {
		Expect(err.Error()).NotTo(ContainSubstring(secret))
	}
	Expect(meta.ContentHash).To(MatchRegexp(`^[0-9a-f]{64}$`))
	Expect(meta.SchemaVersion).To(Equal(header.SchemaVersion))
	Expect(meta.SourceItems).To(BeNil())
}

var _ = Describe("conversion report", func() {
	distinctWarnings := func(n int) string {
		codes := make([]string, n)
		for i := range codes {
			codes[i] = fmt.Sprintf(`"c%02d"`, i)
		}
		return warningsReport("[" + strings.Join(codes, ",") + "]")
	}

	DescribeTable("refuses a report that breaks a rule, naming the path and not the value",
		func(report, path string) {
			expectRefusedReport(reportDoc("heading", report), path, "")
		},
		Entry("dropped absent", `{}`, "metadata.dropped"),
		Entry("dropped null", `{"dropped":null}`, "metadata.dropped"),
		Entry("dropped an object", `{"dropped":{"a":1}}`, "metadata.dropped"),
		Entry("dropped a string", `{"dropped":"none"}`, "metadata.dropped"),
		Entry("an entry that is a string", `{"dropped":["row"]}`, "metadata.dropped[0]"),
		Entry("an entry that is null", `{"dropped":[null]}`, "metadata.dropped[0]"),
		Entry("an entry without type", `{"dropped":[{"page":1,"reason":"r"}]}`, "metadata.dropped[0].type"),
		Entry("an entry without page", `{"dropped":[`+droppedEntry("row", "1", "r")+`,{"type":"row","reason":"r"}]}`, "metadata.dropped[1].page"),
		Entry("an entry without reason", `{"dropped":[{"type":"row","page":1}]}`, "metadata.dropped[0].reason"),
		Entry("17 distinct types", distinctTypesReport(17), "metadata.dropped[16].type"),
		Entry("page 0", droppedReport(droppedEntry("row", "0", "r")), "metadata.dropped[0].page"),
		Entry("an empty reason", droppedReport(droppedEntry("row", "null", "")), "metadata.dropped[0].reason"),
		Entry("structure that is a string", `{"dropped":[],"structure":"x"}`, "metadata.structure"),
		Entry("warnings null", warningsReport(`null`), "metadata.structure.warnings"),
		Entry("33 distinct warning codes", distinctWarnings(33), "metadata.structure.warnings[32]"),
	)

	DescribeTable("refuses a bad value without echoing it",
		func(report, path, secret string) {
			expectRefusedReport(reportDoc("heading", report), path, secret)
		},
		Entry("page 1.0", droppedReport(`{"type":"row","page":1.0,"reason":"r"}`), "metadata.dropped[0].page", "1.0"),
		Entry("page 1e2", droppedReport(`{"type":"row","page":1e2,"reason":"r"}`), "metadata.dropped[0].page", "1e2"),
		Entry("page -1", droppedReport(`{"type":"row","page":-1,"reason":"r"}`), "metadata.dropped[0].page", "-1"),
		Entry("page a string", droppedReport(`{"type":"row","page":"SECRETPAGE","reason":"r"}`), "metadata.dropped[0].page", "SECRETPAGE"),
		Entry("page above int32", droppedReport(`{"type":"row","page":2147483648,"reason":"r"}`), "metadata.dropped[0].page", "2147483648"),
		Entry("page of 4096 digits", droppedReport(`{"type":"row","page":`+strings.Repeat("9", 4096)+`,"reason":"r"}`), "metadata.dropped[0].page", "9999999999999999"),
		Entry("reason a number", droppedReport(`{"type":"row","page":1,"reason":12345}`), "metadata.dropped[0].reason", "12345"),
		Entry("type a number", droppedReport(`{"type":98765,"page":1,"reason":"r"}`), "metadata.dropped[0].type", "98765"),
		Entry("type with an uppercase letter", droppedReport(droppedEntry("SECRETTYPE", "1", "r")), "metadata.dropped[0].type", "SECRETTYPE"),
		Entry("type of 33 characters", droppedReport(droppedEntry("a"+strings.Repeat("b", 32), "1", "r")), "metadata.dropped[0].type", strings.Repeat("b", 32)),
		Entry("a reason of 1025 bytes", droppedReport(droppedEntry("row", "1", strings.Repeat("a", 1025))), "metadata.dropped[0].reason", strings.Repeat("a", 64)),
		Entry("a reason with U+00E9", droppedReport(droppedEntry("row", "1", `SECRETcafé`)), "metadata.dropped[0].reason", "SECRET"),
		Entry("a reason with a tab", droppedReport(droppedEntry("row", "1", `SECRET\tx`)), "metadata.dropped[0].reason", "SECRET"),
		Entry("a reason of only spaces", droppedReport(droppedEntry("row", "1", "     ")), "metadata.dropped[0].reason", "     "),
		Entry("warnings a string", warningsReport(`"SECRETWARN"`), "metadata.structure.warnings", "SECRETWARN"),
		Entry("a warning code that is a number", warningsReport(`[24680]`), "metadata.structure.warnings[0]", "24680"),
		Entry("a warning code with an uppercase letter", warningsReport(`["ok_code","SECRET_CODE"]`), "metadata.structure.warnings[1]", "SECRET_CODE"),
		Entry("a warning code of 65 bytes", warningsReport(`["a`+strings.Repeat("b", 64)+`"]`), "metadata.structure.warnings[0]", strings.Repeat("b", 64)),
	)

	DescribeTable("accepts a report that follows the rules",
		func(report string, check func(catalog.ConversionReport)) {
			meta, err := catalog.AdaptIngestionOutput(reportDoc("heading", report))
			Expect(err).NotTo(HaveOccurred())
			check(meta.Conversion)
		},
		Entry("an empty list, with non-nil counts", droppedReport(), func(r catalog.ConversionReport) {
			Expect(r.Counts).NotTo(BeNil())
			Expect(r.Counts).To(BeEmpty())
			Expect(r.Entries).To(BeEmpty())
			Expect(r.EntriesTruncated).To(BeFalse())
		}),
		Entry("an unknown key in an entry", droppedReport(`{"type":"row","page":3,"reason":"r","extra":{"x":1}}`), func(r catalog.ConversionReport) {
			Expect(r.Entries).To(Equal([]catalog.DroppedEntry{{Type: "row", Page: 3, Reason: "r"}}))
		}),
		Entry("an unknown type h2", droppedReport(droppedEntry("h2", "1", "r")), func(r catalog.ConversionReport) {
			Expect(r.Counts).To(Equal(map[string]int64{"h2": 1}))
			Expect(r.Entries).To(HaveLen(1))
		}),
		Entry("page null as page 0", droppedReport(droppedEntry("row", "null", "r")), func(r catalog.ConversionReport) {
			Expect(r.Entries[0].Page).To(BeZero())
		}),
		Entry("the largest page", droppedReport(droppedEntry("row", "2147483647", "r")), func(r catalog.ConversionReport) {
			Expect(r.Entries[0].Page).To(Equal(int32(2147483647)))
		}),
		Entry("a reason of 1024 bytes", droppedReport(droppedEntry("row", "1", strings.Repeat("a", 1024))), func(r catalog.ConversionReport) {
			Expect(r.Entries[0].Reason).To(HaveLen(1024))
		}),
		Entry("16 distinct types", distinctTypesReport(16), func(r catalog.ConversionReport) {
			Expect(r.Counts).To(HaveLen(16))
		}),
		Entry("an unknown warning code", warningsReport(`["future_code"]`), func(r catalog.ConversionReport) {
			Expect(r.Warnings).To(Equal([]string{"future_code"}))
		}),
		Entry("duplicate warnings collapsed and sorted", warningsReport(`["f_code","e_code","d_code","c_code","b_code","a_code","f_code"]`), func(r catalog.ConversionReport) {
			Expect(r.Warnings).To(Equal([]string{"a_code", "b_code", "c_code", "d_code", "e_code", "f_code"}))
		}),
		Entry("structure with no warnings key", `{"dropped":[],"structure":{}}`, func(r catalog.ConversionReport) {
			Expect(r.Warnings).To(BeEmpty())
		}),
		Entry("structure absent", droppedReport(), func(r catalog.ConversionReport) {
			Expect(r.Warnings).To(BeEmpty())
		}),
	)

	It("counts every entry exactly and carries at most 20 per type, sorted by type", func() {
		// Six types in reverse sorted order, the 45 furniture entries last, so
		// a lost sort can never match by chance.
		entries := []string{
			droppedEntry("table", "2", "the table"), droppedEntry("section", "1", "front matter"),
			droppedEntry("row", "3", "a row"), droppedEntry("paragraph", "4", "short"),
			droppedEntry("heading", "5", "a heading")}
		for i := range 45 {
			entries = append(entries, droppedEntry("furniture", "null", fmt.Sprintf("line %02d", i)))
		}

		meta, err := catalog.AdaptIngestionOutput(reportDoc("heading", droppedReport(entries...)))

		Expect(err).NotTo(HaveOccurred())
		r := meta.Conversion
		Expect(r.Counts).To(Equal(map[string]int64{"furniture": 45, "heading": 1, "paragraph": 1, "row": 1, "section": 1, "table": 1}))
		Expect(r.EntriesTruncated).To(BeTrue())
		Expect(r.Entries).To(HaveLen(25))
		for i := range 20 {
			Expect(r.Entries[i]).To(Equal(catalog.DroppedEntry{Type: "furniture", Reason: fmt.Sprintf("line %02d", i)}))
		}
		Expect(r.Entries[20:]).To(Equal([]catalog.DroppedEntry{
			{Type: "heading", Page: 5, Reason: "a heading"},
			{Type: "paragraph", Page: 4, Reason: "short"},
			{Type: "row", Page: 3, Reason: "a row"},
			{Type: "section", Page: 1, Reason: "front matter"},
			{Type: "table", Page: 2, Reason: "the table"},
		}))
	})

	It("does not mark a report truncated at exactly 20 entries of a type", func() {
		entries := make([]string, 20)
		for i := range entries {
			entries[i] = droppedEntry("row", "null", "r")
		}

		meta, err := catalog.AdaptIngestionOutput(reportDoc("heading", droppedReport(entries...)))

		Expect(err).NotTo(HaveOccurred())
		Expect(meta.Conversion.EntriesTruncated).To(BeFalse())
		Expect(meta.Conversion.Entries).To(HaveLen(20))
	})

	DescribeTable("derives MappingContentDropped from the method, the entry types and the warnings",
		func(method, report string, want bool) {
			meta, err := catalog.AdaptIngestionOutput(reportDoc(method, report))
			Expect(err).NotTo(HaveOccurred())
			Expect(meta.Conversion.MappingContentDropped).To(Equal(want))
		},
		Entry("true: mapping with mapping_rows_dropped", "mapping", warningsReport(`["mapping_rows_dropped"]`), true),
		Entry("true: mapping with a table entry", "mapping", droppedReport(droppedEntry("table", "1", "r")), true),
		Entry("true: mapping with an unknown type", "mapping", droppedReport(droppedEntry("h2", "1", "r")), true),
		Entry("true: mapping with a table entry from a structured source (reportDoc's mapping source)", "mapping",
			droppedReport(droppedEntry("table", "1", "r")), true),
		Entry("false: heading with mapping_rows_dropped", "heading", warningsReport(`["mapping_rows_dropped"]`), false),
		Entry("false: heading with a table entry", "heading", droppedReport(droppedEntry("table", "1", "r")), false),
		Entry("false: heading with an unknown type", "heading", droppedReport(droppedEntry("h2", "1", "r")), false),
		Entry("false: pattern with a table entry", "pattern", droppedReport(droppedEntry("table", "1", "r")), false),
		Entry("false: mapping with only a section entry", "mapping", droppedReport(droppedEntry("section", "1", "r")), false),
		Entry("false: mapping with only furniture entries", "mapping", droppedReport(droppedEntry("furniture", "1", "r")), false),
		Entry("false: mapping with only a row entry and no warning", "mapping", droppedReport(droppedEntry("row", "1", "r")), false),
		Entry("false: mapping with nothing dropped", "mapping", droppedReport(), false),
	)

	It("gives output differing only in dropped and warnings the same content hash", func() {
		plain, err := catalog.AdaptIngestionOutput(reportDoc("heading", droppedReport()))
		Expect(err).NotTo(HaveOccurred())

		reported, err := catalog.AdaptIngestionOutput(reportDoc("heading",
			`{"dropped":[`+droppedEntry("row", "1", "r")+`],"structure":{"warnings":["w_code"]}}`))

		Expect(err).NotTo(HaveOccurred())
		Expect(reported.ContentHash).To(Equal(plain.ContentHash))
	})

	It("returns the hash and the ingestion kind from ContentIdentity for a refused report", func() {
		valid, err := catalog.AdaptIngestionOutput(reportDoc("heading", droppedReport()))
		Expect(err).NotTo(HaveOccurred())

		kind, hash, err := catalog.ContentIdentity(reportDoc("heading", `{"dropped":"none"}`))

		Expect(err).NotTo(HaveOccurred())
		Expect(kind).To(Equal(catalog.ContentKindIngestion))
		Expect(hash).To(Equal(valid.ContentHash))
	})
})

// distinctTypesReport is a report with one entry for each of n distinct types.
func distinctTypesReport(n int) string {
	entries := make([]string, n)
	for i := range entries {
		entries[i] = droppedEntry(fmt.Sprintf("t%02d", i), "null", "r")
	}
	return droppedReport(entries...)
}

var _ = Describe("AdaptIngestionOutput with real schema 1.6 document-mapping output", func() {
	DescribeTable("reads what the conversion left out",
		func(fixture string, wantCounts map[string]int64, wantWarnings []string, wantDropped bool) {
			data, _ := readIngestionFixture(fixture)
			meta, err := catalog.AdaptIngestionOutput(data)
			Expect(err).NotTo(HaveOccurred())
			Expect(meta.Conversion.Counts).To(Equal(wantCounts))
			Expect(meta.Conversion.Warnings).To(Equal(wantWarnings))
			Expect(meta.Conversion.EntriesTruncated).To(BeFalse())
			Expect(meta.Conversion.MappingContentDropped).To(Equal(wantDropped))
			Expect(meta.Conversion.ContentLoss).To(Equal(catalog.ContentLossUndetermined))
			Expect(meta.Conversion.CauseCounts).To(BeEmpty())
			Expect(meta.Conversion.UnreadableTableBodyRows).To(BeZero())
		},
		Entry("SP 800-53B, whose mapping did not read a table",
			"nist-sp800-53b-mapping-excerpt-1.6.json",
			map[string]int64{"furniture": 3, "row": 1, "table": 1}, []string{"mapping_rows_dropped"}, true),
		Entry("ASVS, which lost only rejoined header rows",
			"owasp-asvs-5.0.0-mapping-excerpt-1.6.json",
			map[string]int64{"row": 3}, []string{"table_rejoined"}, false),
	)
})

var _ = Describe("AdaptIngestionOutput with real schema 1.7 document-mapping output", func() {
	DescribeTable("decides content loss from the causes the conversion states",
		func(fixture string, wantCounts map[string]int64, wantCauses []catalog.DroppedCauseCount, wantWarnings []string,
			wantLoss catalog.ContentLoss, wantDropped bool, wantBodyRows int64) {
			data, _ := readIngestionFixture(fixture)
			meta, err := catalog.AdaptIngestionOutput(data)
			Expect(err).NotTo(HaveOccurred())
			Expect(meta.SchemaVersion).To(Equal("1.7"))
			Expect(meta.Conversion.Counts).To(Equal(wantCounts))
			Expect(meta.Conversion.CauseCounts).To(Equal(wantCauses))
			Expect(meta.Conversion.Warnings).To(Equal(wantWarnings))
			Expect(meta.Conversion.EntriesTruncated).To(BeFalse())
			Expect(meta.Conversion.ContentLoss).To(Equal(wantLoss))
			Expect(meta.Conversion.MappingContentDropped).To(Equal(wantDropped))
			Expect(meta.Conversion.UnreadableTableBodyRows).To(Equal(wantBodyRows))
		},
		Entry("SP 800-53B, whose mapping did not read a table of 31 rows",
			"nist-sp800-53b-mapping-excerpt-1.7.json",
			map[string]int64{"furniture": 3, "row": 1, "table": 1},
			[]catalog.DroppedCauseCount{{Cause: "page_furniture", Count: 3, Loss: false}, {Cause: "unreadable", Count: 2, Loss: true}},
			[]string{"mapping_rows_dropped"}, catalog.ContentLossReported, true, int64(31)),
		Entry("ASVS, which lost only rejoined header rows",
			"owasp-asvs-5.0.0-mapping-excerpt-1.7.json",
			map[string]int64{"row": 3},
			[]catalog.DroppedCauseCount{{Cause: "rejoin_header", Count: 3, Loss: false}},
			[]string{"table_rejoined"}, catalog.ContentLossNotReported, false, int64(0)),
	)

	It("carries the table entry's cause and body-row count", func() {
		data, _ := readIngestionFixture("nist-sp800-53b-mapping-excerpt-1.7.json")

		meta, err := catalog.AdaptIngestionOutput(data)

		Expect(err).NotTo(HaveOccurred())
		rows := int32(31)
		last := meta.Conversion.Entries[len(meta.Conversion.Entries)-1]
		Expect(last.Type).To(Equal("table"))
		Expect(last.Cause).To(Equal("unreadable"))
		Expect(last.BodyRowCount).To(Equal(&rows))
	})
})

var _ = Describe("conversion report causes", func() {
	// doc17 builds a schema 1.7 document under method whose dropped list holds entries.
	doc17 := func(method string, entries ...string) []byte {
		return reportDoc(method, droppedReport(entries...), atSchema("1.7"))
	}
	// numbered is n entries of typ and cause whose reasons are prefix 00, 01, ...
	numbered := func(typ, cause, prefix string, n int) []string {
		entries := make([]string, n)
		for i := range entries {
			entries[i] = droppedEntry(typ, "null", fmt.Sprintf("%s %02d", prefix, i), withCause(cause))
		}
		return entries
	}
	reasonsOf := func(entries []catalog.DroppedEntry) []string {
		reasons := make([]string, len(entries))
		for i, e := range entries {
			reasons[i] = e.Reason
		}
		return reasons
	}
	sequence := func(prefix string, from, to int) []string {
		var out []string
		for i := from; i < to; i++ {
			out = append(out, fmt.Sprintf("%s %02d", prefix, i))
		}
		return out
	}

	DescribeTable("prints the verdict words and nothing for no report",
		func(loss catalog.ContentLoss, want string) {
			Expect(loss.String()).To(Equal(want))
		},
		Entry("the zero value, meaning no report", catalog.ContentLossUnspecified, ""),
		Entry("output below schema 1.7", catalog.ContentLossUndetermined, "undetermined"),
		Entry("only routine causes", catalog.ContentLossNotReported, "not_reported"),
		Entry("a cause that is a loss", catalog.ContentLossReported, "reported"),
	)

	DescribeTable("decides the verdict from the causes, whatever the structure method",
		func(method, schema, report string, wantLoss catalog.ContentLoss, wantMapping bool, wantCauses []catalog.DroppedCauseCount) {
			meta, err := catalog.AdaptIngestionOutput(reportDoc(method, report, atSchema(schema)))
			Expect(err).NotTo(HaveOccurred())
			r := meta.Conversion
			Expect(r.ContentLoss).To(Equal(wantLoss))
			Expect(r.MappingContentDropped).To(Equal(wantMapping))
			if len(wantCauses) == 0 {
				Expect(r.CauseCounts).To(BeEmpty())
				return
			}
			Expect(r.CauseCounts).To(Equal(wantCauses))
			var causes, types int64
			for _, c := range r.CauseCounts {
				causes += c.Count
			}
			for _, n := range r.Counts {
				types += n
			}
			Expect(causes).To(Equal(types))
		},
		Entry("reported: export_failed table under heading", "heading", "1.7",
			droppedReport(droppedEntry("table", "1", "r", withCause("export_failed"))),
			catalog.ContentLossReported, false, []catalog.DroppedCauseCount{{Cause: "export_failed", Count: 1, Loss: true}}),
		Entry("reported: unreadable table under mapping", "mapping", "1.7",
			droppedReport(droppedEntry("table", "1", "r", withCause("unreadable"), withBodyRowCount("4"))),
			catalog.ContentLossReported, true, []catalog.DroppedCauseCount{{Cause: "unreadable", Count: 1, Loss: true}}),
		Entry("reported: emptied row under mapping", "mapping", "1.7",
			droppedReport(rowWithCause("emptied")),
			catalog.ContentLossReported, true, []catalog.DroppedCauseCount{{Cause: "emptied", Count: 1, Loss: true}}),
		Entry("reported: a cause no list names, marked as a loss", "heading", "1.7",
			droppedReport(rowWithCause("brand_new_cause")),
			catalog.ContentLossReported, false, []catalog.DroppedCauseCount{{Cause: "brand_new_cause", Count: 1, Loss: true}}),
		Entry("reported: a later minor applies the 1.7 rules", "heading", "1.8",
			droppedReport(rowWithCause("export_failed")),
			catalog.ContentLossReported, false, []catalog.DroppedCauseCount{{Cause: "export_failed", Count: 1, Loss: true}}),
		Entry("not reported: only routine causes under mapping, counts sorted by cause", "mapping", "1.7",
			droppedReport(rowWithCause("rejoin_header"), droppedEntry("furniture", "1", "r", withCause("page_furniture")),
				droppedEntry("section", "1", "r", withCause("declared_drop")), rowWithCause("empty"), rowWithCause("too_short")),
			catalog.ContentLossNotReported, false, []catalog.DroppedCauseCount{
				{Cause: "declared_drop", Count: 1}, {Cause: "empty", Count: 1}, {Cause: "page_furniture", Count: 1},
				{Cause: "rejoin_header", Count: 1}, {Cause: "too_short", Count: 1}}),
		Entry("not reported: nothing dropped at 1.7", "mapping", "1.7", droppedReport(), catalog.ContentLossNotReported, false, nil),
		Entry("reported: mapping_rows_dropped alone, with no cause marked a loss", "mapping", "1.7",
			`{"dropped":[`+rowWithCause("rejoin_header")+`],"structure":{"warnings":["mapping_rows_dropped"]}}`,
			catalog.ContentLossReported, true, []catalog.DroppedCauseCount{{Cause: "rejoin_header", Count: 1, Loss: false}}),
		Entry("reported: mapping_rows_dropped with nothing dropped, under heading", "heading", "1.7",
			warningsReport(`["mapping_rows_dropped"]`), catalog.ContentLossReported, false, nil),
		Entry("undetermined: schema 1.6 with a table under mapping keeps today's verdict", "mapping", "1.6",
			droppedReport(droppedEntry("table", "1", "r")), catalog.ContentLossUndetermined, true, nil),
		Entry("undetermined: schema 1.6 with a row under heading", "heading", "1.6",
			droppedReport(droppedEntry("row", "1", "r")), catalog.ContentLossUndetermined, false, nil),
		Entry("undetermined: schema 1.4", "mapping", "1.4", droppedReport(), catalog.ContentLossUndetermined, false, nil),
	)

	DescribeTable("carries losses before routine entries, up to 20 per type, counting every entry",
		func(entries []string, wantReasons []string, wantCount int64, wantCauses []catalog.DroppedCauseCount) {
			meta, err := catalog.AdaptIngestionOutput(doc17("heading", entries...))
			Expect(err).NotTo(HaveOccurred())
			r := meta.Conversion
			Expect(reasonsOf(r.Entries)).To(Equal(wantReasons))
			Expect(r.Counts).To(Equal(map[string]int64{"row": wantCount}))
			Expect(r.EntriesTruncated).To(BeTrue())
			Expect(r.CauseCounts).To(Equal(wantCauses))
			Expect(r.ContentLoss).To(Equal(catalog.ContentLossReported))
		},
		Entry("15 losses after 30 routine entries carry 15 losses then the first 5 routine",
			append(numbered("row", "rejoin_header", "routine", 30), numbered("row", "export_failed", "loss", 15)...),
			append(sequence("loss", 0, 15), sequence("routine", 0, 5)...), int64(45),
			[]catalog.DroppedCauseCount{{Cause: "export_failed", Count: 15, Loss: true}, {Cause: "rejoin_header", Count: 30}}),
		Entry("25 losses carry the first 20 and no routine entry",
			append(numbered("row", "rejoin_header", "routine", 3), numbered("row", "export_failed", "loss", 25)...),
			sequence("loss", 0, 20), int64(28),
			[]catalog.DroppedCauseCount{{Cause: "export_failed", Count: 25, Loss: true}, {Cause: "rejoin_header", Count: 3}}),
		Entry("one loss after 20 routine entries is carried first",
			append(numbered("row", "rejoin_header", "routine", 20), numbered("row", "export_failed", "loss", 1)...),
			append(sequence("loss", 0, 1), sequence("routine", 0, 19)...), int64(21),
			[]catalog.DroppedCauseCount{{Cause: "export_failed", Count: 1, Loss: true}, {Cause: "rejoin_header", Count: 20}}),
	)

	It("sums body rows over every unreadable table, not only the carried ones", func() {
		meta, err := catalog.AdaptIngestionOutput(doc17("mapping",
			tablesWithBodyRows("2", 25)...))

		Expect(err).NotTo(HaveOccurred())
		Expect(meta.Conversion.UnreadableTableBodyRows).To(Equal(int64(50)))
		Expect(meta.Conversion.Entries).To(HaveLen(20))
		Expect(meta.Conversion.Counts).To(Equal(map[string]int64{"table": 25}))
		two := int32(2)
		Expect(meta.Conversion.Entries[0].BodyRowCount).To(Equal(&two))
	})

	It("adds body rows in 64 bits", func() {
		entry := droppedEntry("table", "1", "r", withCause("unreadable"), withBodyRowCount("2147483647"))

		meta, err := catalog.AdaptIngestionOutput(doc17("mapping", entry, entry))

		Expect(err).NotTo(HaveOccurred())
		Expect(meta.Conversion.UnreadableTableBodyRows).To(Equal(int64(4294967294)))
	})

	DescribeTable("refuses an entry that breaks a cause rule, naming the path and the rule and never the value",
		func(schema, report, pathAndRule, secret string) {
			expectRefusedReport(reportDoc("heading", report, atSchema(schema)), pathAndRule, secret)
		},
		Entry("cause missing", "1.7", droppedReport(droppedEntry("row", "1", "r")),
			"metadata.dropped[0].cause is missing; schema 1.7 and later require it", ""),
		Entry("cause missing at a later minor", "1.8", droppedReport(droppedEntry("row", "1", "r")),
			"metadata.dropped[0].cause is missing; schema 1.7 and later require it", ""),
		Entry("cause null", "1.7", droppedReport(droppedEntry("row", "1", "r", withEntryField("cause", "null"))),
			"metadata.dropped[0].cause is not a string", ""),
		Entry("cause a number", "1.7", droppedReport(droppedEntry("row", "1", "r", withEntryField("cause", "7"))),
			"metadata.dropped[0].cause is not a string", ""),
		Entry("cause with an uppercase letter", "1.7", droppedReport(rowWithCause("SECRETCAUSE")),
			"metadata.dropped[0].cause does not match ^[a-z][a-z0-9_]{0,31}$", "SECRETCAUSE"),
		Entry("cause with a space", "1.7", droppedReport(rowWithCause("un readable")),
			"metadata.dropped[0].cause does not match ^[a-z][a-z0-9_]{0,31}$", "un readable"),
		Entry("cause of 33 characters", "1.7", droppedReport(rowWithCause("a"+strings.Repeat("b", 32))),
			"metadata.dropped[0].cause does not match ^[a-z][a-z0-9_]{0,31}$", strings.Repeat("b", 32)),
		Entry("a 17th distinct cause", "1.7", distinctCausesReport(17),
			"metadata.dropped[16].cause would be a distinct cause beyond the limit; at most 16 distinct causes are allowed", "c16"),
		Entry("body_row_count missing on an unreadable table", "1.7",
			droppedReport(droppedEntry("table", "1", "r", withCause("unreadable"))),
			"metadata.dropped[0].body_row_count is missing; schema 1.7 requires it on a table entry whose cause is unreadable", ""),
		Entry("body_row_count null", "1.7", unreadableTable(`null`),
			"metadata.dropped[0].body_row_count is not an integer from 0 to 2147483647 written as digits only", ""),
		Entry("body_row_count -1", "1.7", unreadableTable(`-1`),
			"metadata.dropped[0].body_row_count is not an integer from 0 to 2147483647 written as digits only", "-1"),
		Entry("body_row_count 1e1", "1.7", unreadableTable(`1e1`),
			"metadata.dropped[0].body_row_count is not an integer from 0 to 2147483647 written as digits only", "1e1"),
		Entry("body_row_count a string", "1.7", unreadableTable(`"3"`),
			"metadata.dropped[0].body_row_count is not an integer from 0 to 2147483647 written as digits only", `"3"`),
		Entry("body_row_count above int32", "1.7", unreadableTable(`2147483648`),
			"metadata.dropped[0].body_row_count is not an integer from 0 to 2147483647 written as digits only", "2147483648"),
		Entry("body_row_count of 11 digits", "1.7", unreadableTable(`12345678901`),
			"metadata.dropped[0].body_row_count is not an integer from 0 to 2147483647 written as digits only", "12345678901"),
		Entry("body_row_count on an unreadable row", "1.7",
			droppedReport(droppedEntry("row", "1", "r", withCause("unreadable"), withBodyRowCount("8421"))),
			"metadata.dropped[0].body_row_count is only allowed on a table entry whose cause is unreadable", "8421"),
		Entry("body_row_count on an export_failed table", "1.7",
			droppedReport(droppedEntry("table", "1", "r", withCause("export_failed"), withBodyRowCount("8421"))),
			"metadata.dropped[0].body_row_count is only allowed on a table entry whose cause is unreadable", "8421"),
		Entry("body_row_count on a table with an unknown cause", "1.7",
			droppedReport(droppedEntry("table", "1", "r", withCause("brand_new_cause"), withBodyRowCount("8421"))),
			"metadata.dropped[0].body_row_count is only allowed on a table entry whose cause is unreadable", "8421"),
		Entry("cause at schema 1.6", "1.6", droppedReport(rowWithCause("rejoin_header")),
			"metadata.dropped[0].cause is not allowed below schema 1.7", "rejoin_header"),
		Entry("cause null at schema 1.6", "1.6", droppedReport(droppedEntry("row", "1", "r", withEntryField("cause", "null"))),
			"metadata.dropped[0].cause is not allowed below schema 1.7", ""),
		Entry("body_row_count at schema 1.6", "1.6", droppedReport(droppedEntry("table", "1", "r", withBodyRowCount("8421"))),
			"metadata.dropped[0].body_row_count is not allowed below schema 1.7", "8421"),
		Entry("a reason of 257 bytes at schema 1.7", "1.7",
			droppedReport(droppedEntry("row", "1", strings.Repeat("a", 257), withCause("rejoin_header"))),
			"metadata.dropped[0].reason is not 1 to 256 bytes", strings.Repeat("a", 64)),
		Entry("a reason of 1025 bytes at schema 1.6", "1.6",
			droppedReport(droppedEntry("row", "1", strings.Repeat("a", 1025))),
			"metadata.dropped[0].reason is not 1 to 1024 bytes", strings.Repeat("a", 64)),
	)

	DescribeTable("accepts an entry at the edge of a cause rule",
		func(schema, entry string, check func(catalog.ConversionReport)) {
			meta, err := catalog.AdaptIngestionOutput(reportDoc("mapping", droppedReport(entry), atSchema(schema)))
			Expect(err).NotTo(HaveOccurred())
			check(meta.Conversion)
		},
		Entry("body_row_count 0, carried as a non-nil pointer", "1.7",
			droppedEntry("table", "1", "r", withCause("unreadable"), withBodyRowCount("0")), func(r catalog.ConversionReport) {
				Expect(r.Entries[0].BodyRowCount).NotTo(BeNil())
				Expect(*r.Entries[0].BodyRowCount).To(BeZero())
				Expect(r.UnreadableTableBodyRows).To(BeZero())
			}),
		Entry("the largest body_row_count", "1.7",
			droppedEntry("table", "1", "r", withCause("unreadable"), withBodyRowCount("2147483647")), func(r catalog.ConversionReport) {
				Expect(*r.Entries[0].BodyRowCount).To(Equal(int32(2147483647)))
				Expect(r.UnreadableTableBodyRows).To(Equal(int64(2147483647)))
			}),
		Entry("an entry with no body_row_count carries a nil pointer", "1.7", rowWithCause("rejoin_header"), func(r catalog.ConversionReport) {
			Expect(r.Entries[0].BodyRowCount).To(BeNil())
			Expect(r.Entries[0].Cause).To(Equal("rejoin_header"))
		}),
		Entry("a reason of 256 bytes at schema 1.7", "1.7",
			droppedEntry("row", "1", strings.Repeat("a", 256), withCause("rejoin_header")), func(r catalog.ConversionReport) {
				Expect(r.Entries[0].Reason).To(HaveLen(256))
			}),
		Entry("a reason of 1024 bytes at schema 1.6", "1.6",
			droppedEntry("row", "1", strings.Repeat("a", 1024)), func(r catalog.ConversionReport) {
				Expect(r.Entries[0].Reason).To(HaveLen(1024))
				Expect(r.Entries[0].Cause).To(BeEmpty())
			}),
		Entry("an unknown key beside the cause at schema 1.7", "1.7",
			droppedEntry("row", "3", "r", withCause("rejoin_header"), withEntryField("extra", `{"x":1}`)), func(r catalog.ConversionReport) {
				Expect(r.Entries).To(Equal([]catalog.DroppedEntry{{Type: "row", Page: 3, Reason: "r", Cause: "rejoin_header"}}))
			}),
		Entry("an unknown key at schema 1.6", "1.6",
			droppedEntry("row", "3", "r", withEntryField("extra", `{"x":1}`)), func(r catalog.ConversionReport) {
				Expect(r.Entries).To(Equal([]catalog.DroppedEntry{{Type: "row", Page: 3, Reason: "r"}}))
			}),
	)

	It("accepts 16 distinct causes", func() {
		meta, err := catalog.AdaptIngestionOutput(reportDoc("heading", distinctCausesReport(16), atSchema("1.7")))

		Expect(err).NotTo(HaveOccurred())
		Expect(meta.Conversion.CauseCounts).To(HaveLen(16))
	})

	DescribeTable("uses the last value of a duplicated cause key for the verdict, the tally and the carried entry",
		func(first, last string, wantLoss catalog.ContentLoss, wantCauseLoss bool) {
			entry := `{"type":"row","page":1,"reason":"r","cause":"` + first + `","cause":"` + last + `"}`

			meta, err := catalog.AdaptIngestionOutput(doc17("heading", entry))

			Expect(err).NotTo(HaveOccurred())
			r := meta.Conversion
			Expect(r.ContentLoss).To(Equal(wantLoss))
			Expect(r.CauseCounts).To(Equal([]catalog.DroppedCauseCount{{Cause: last, Count: 1, Loss: wantCauseLoss}}))
			Expect(r.Entries[0].Cause).To(Equal(last))
		},
		Entry("a routine cause then a loss", "rejoin_header", "export_failed", catalog.ContentLossReported, true),
		Entry("a loss then a routine cause", "export_failed", "rejoin_header", catalog.ContentLossNotReported, false),
	)

	It("gives two schema 1.7 documents whose table entries differ only in cause and body_row_count the same content hash", func() {
		first := doc17("mapping", droppedEntry("table", "1", "r", withCause("unreadable"), withBodyRowCount("3")))
		second := doc17("mapping", droppedEntry("table", "1", "r", withCause("empty")))
		a, err := catalog.AdaptIngestionOutput(first)
		Expect(err).NotTo(HaveOccurred())
		b, err := catalog.AdaptIngestionOutput(second)
		Expect(err).NotTo(HaveOccurred())

		_, hash, err := catalog.ContentIdentity(second)

		Expect(err).NotTo(HaveOccurred())
		Expect(a.ContentHash).To(Equal(b.ContentHash))
		Expect(hash).To(Equal(a.ContentHash))
		Expect(a.Conversion.ContentLoss).NotTo(Equal(b.Conversion.ContentLoss))
	})
})

// rowWithCause is a row entry on page 1 with the given cause.
func rowWithCause(cause string) string { return droppedEntry("row", "1", "r", withCause(cause)) }

// unreadableTable is a report with one table entry whose cause is unreadable
// and whose body_row_count is the JSON literal given.
func unreadableTable(bodyRowCount string) string {
	return droppedReport(droppedEntry("table", "1", "r", withCause("unreadable"), withBodyRowCount(bodyRowCount)))
}

// distinctCausesReport is a report with one row entry for each of n distinct
// causes c00, c01, ...
func distinctCausesReport(n int) string {
	entries := make([]string, n)
	for i := range entries {
		entries[i] = droppedEntry("row", "null", "r", withCause(fmt.Sprintf("c%02d", i)))
	}
	return droppedReport(entries...)
}

// tablesWithBodyRows is n unreadable table entries that each state bodyRows body rows.
func tablesWithBodyRows(bodyRows string, n int) []string {
	entries := make([]string, n)
	for i := range entries {
		entries[i] = droppedEntry("table", "null", "table dropped", withCause("unreadable"), withBodyRowCount(bodyRows))
	}
	return entries
}

// asUnstructured turns a role-less document (a real 1.2 layout fixture or one
// built by ingestionDoc) into what ingestion 1.8 returns for a document with
// no recognisable structure under allow_unstructured: schema_version v,
// structure_method none and the no_structure_found warning.
func asUnstructured(data []byte, v string) []byte {
	var doc map[string]any
	Expect(json.Unmarshal(data, &doc)).To(Succeed())
	doc["schema_version"] = v
	meta := doc["metadata"].(map[string]any)
	meta["structure_method"] = "none"
	meta["structure"] = map[string]any{"warnings": []any{"no_structure_found"}}
	out, err := json.Marshal(doc)
	Expect(err).NotTo(HaveOccurred())
	return out
}

var _ = Describe("AdaptIngestionOutput with schema 1.8 unstructured output", func() {
	DescribeTable("returns a real document's layout, in order, with its identity and the unstructured sentinel",
		func(fixture string, wantTitle string) {
			raw, want := readIngestionFixture(fixture)
			data := asUnstructured(raw, "1.8")

			meta, err := catalog.AdaptIngestionOutput(data)

			Expect(err).To(MatchError(catalog.ErrUnstructuredIngestionOutput))
			Expect(err).NotTo(MatchError(catalog.ErrInvalidIngestionOutput))
			Expect(meta.SchemaVersion).To(Equal("1.8"))
			Expect(meta.StructureMethod).To(Equal("none"))
			Expect(meta.ContentHash).To(MatchRegexp(`^[0-9a-f]{64}$`))
			Expect(meta.CatalogTitle).To(Equal(wantTitle))
			Expect(meta.SourceItems).To(BeNil())
			Expect(meta.Conversion.Warnings).To(ContainElement("no_structure_found"))
			Expect(meta.Conversion.ContentLoss).To(Equal(catalog.ContentLossNotReported))
			Expect(meta.Elements).To(HaveLen(len(want)))
			for i, e := range want {
				Expect(meta.Elements[i].Ref).To(Equal(e.ElementID))
				Expect(meta.Elements[i].Content).To(Equal(e.Content))
			}
		},
		Entry("a PDF conversion (SP 800-171r3) without a title", "nist-sp800-171r3-excerpt.json", ""),
		Entry("an HTML conversion (NIS2) with its title", "eurlex-nis2-32022L2555.json",
			"DIRECTIVE (EU) 2022/2555 OF THE EUROPEAN PARLIAMENT AND OF THE COUNCIL of 14 December 2022 on measures for a high common level of cybersecurity across the Union, amending Regulation (EU) No 910/2014 and Directive (EU) 2018/1972, and repealing Directive (EU) 2016/1148 (NIS 2 Directive) (Text with EEA relevance)"),
	)

	It("carries a table's Markdown and a heading's text as element content", func() {
		table := "| ID | Requirement |\n|---|---|\n| 1 | Encrypt data |"
		data := asUnstructured(ingestionDoc("1.8",
			heading("h", 1, nil, "Security policy"),
			map[string]any{"element_id": "t", "type": "table", "content": table, "parent_id": "h"}), "1.8")

		meta, err := catalog.AdaptIngestionOutput(data)

		Expect(err).To(MatchError(catalog.ErrUnstructuredIngestionOutput))
		Expect(meta.Elements).To(HaveLen(2))
		Expect(meta.Elements[0].Content).To(Equal("Security policy"))
		Expect(meta.Elements[1].Content).To(Equal(table))
	})

	It("gives the same content hash on every decode and a different one for other content", func() {
		a := asUnstructured(ingestionDoc("1.8", map[string]any{"element_id": "p", "content": "one"}), "1.8")
		b := asUnstructured(ingestionDoc("1.8", map[string]any{"element_id": "p", "content": "two"}), "1.8")

		first, err := catalog.AdaptIngestionOutput(a)
		Expect(err).To(MatchError(catalog.ErrUnstructuredIngestionOutput))
		again, err := catalog.AdaptIngestionOutput(a)
		Expect(err).To(MatchError(catalog.ErrUnstructuredIngestionOutput))
		other, err := catalog.AdaptIngestionOutput(b)
		Expect(err).To(MatchError(catalog.ErrUnstructuredIngestionOutput))

		Expect(again.ContentHash).To(Equal(first.ContentHash))
		Expect(other.ContentHash).NotTo(Equal(first.ContentHash))
	})

	It("reports outside_structure entries as lost content", func() {
		data := reportDoc("heading", droppedReport(droppedEntry("paragraph", "1", "text outside every control", withCause("outside_structure"))), atSchema("1.8"))

		meta, err := catalog.AdaptIngestionOutput(data)

		Expect(err).NotTo(HaveOccurred())
		Expect(meta.Conversion.ContentLoss).To(Equal(catalog.ContentLossReported))
		Expect(meta.Conversion.CauseCounts).To(Equal([]catalog.DroppedCauseCount{{Cause: "outside_structure", Count: 1, Loss: true}}))
	})

	It("returns an unreadable conversion report of unstructured output with its identity, not the unstructured sentinel", func() {
		data := asUnstructured(ingestionDoc("1.8", paragraphEl), "1.8")
		data = withMetadataKey(data, "dropped", map[string]any{"type": "row"})

		meta, err := catalog.AdaptIngestionOutput(data)

		Expect(err).To(MatchError(catalog.ErrInvalidConversionReport))
		Expect(err).NotTo(MatchError(catalog.ErrUnstructuredIngestionOutput))
		Expect(meta.ContentHash).To(MatchRegexp(`^[0-9a-f]{64}$`))
		Expect(meta.Elements).To(BeNil())
	})

	DescribeTable("refuses output that breaks the structure_method none rules without quoting it",
		func(data []byte, wantProblem string) {
			meta, err := catalog.AdaptIngestionOutput(data)

			Expect(err).To(MatchError(catalog.ErrInvalidIngestionOutput))
			Expect(err).NotTo(MatchError(catalog.ErrUnstructuredIngestionOutput))
			Expect(err).To(MatchError(ContainSubstring(wantProblem)))
			Expect(err).To(MatchError(ContainSubstring("Re-run the conversion")))
			Expect(err.Error()).NotTo(ContainSubstring("Sensitive"))
			Expect(meta.Elements).To(BeNil())
		},
		Entry("none at schema 1.7", asUnstructured(ingestionDoc("1.7", paragraphEl), "1.7"),
			"metadata.structure_method"),
		Entry("none at schema 1.4", asUnstructured(ingestionDoc("1.4", paragraphEl), "1.4"),
			"metadata.structure_method"),
		Entry("an element with a role under none", asUnstructured(ingestionDoc("1.8",
			withRole(map[string]any{"element_id": "c", "content": "Sensitive body."}, "C1", "control", nil, "Sensitive body.", nil)), "1.8"),
			"has a role"),
		Entry("an element with a null role under none", asUnstructured(ingestionDoc("1.8",
			map[string]any{"element_id": "c", "content": "Sensitive body.", "role": nil}), "1.8"),
			"has a role"),
		Entry("none with a mapping record", withMappingRecord(asUnstructured(ingestionDoc("1.8", paragraphEl), "1.8")),
			"metadata.structure_method"),
		Entry("a blank metadata.title under none", withMetadataKey(asUnstructured(ingestionDoc("1.8", paragraphEl), "1.8"), "title", " "),
			"metadata.title is blank"),
		Entry("a blank element under none", asUnstructured(ingestionDoc("1.8", map[string]any{"element_id": "p", "content": " "}), "1.8"),
			"blank content"),
		Entry("a repeated element_id under none", asUnstructured(ingestionDoc("1.8",
			map[string]any{"element_id": "p", "content": "Sensitive one"}, map[string]any{"element_id": "p", "content": "Sensitive two"}), "1.8"),
			"repeats the element_id"),
	)

	It("refuses to compute a content hash an LLM-extracted import's catalog could match, naming where to read it", func() {
		data := asUnstructured(ingestionDoc("1.8", paragraphEl), "1.8")
		meta, _ := catalog.AdaptIngestionOutput(data)

		_, hash, err := catalog.ContentIdentity(data)

		Expect(err).To(MatchError(catalog.ErrNoReproducibleContentHash))
		Expect(err).To(MatchError(And(ContainSubstring("crosscodex catalog inspect"), ContainSubstring(meta.ContentHash),
			ContainSubstring("ingestion_content_hash"))))
		Expect(hash).To(BeEmpty())
	})

	It("keeps refusing role-less 1.8 output under a guessed method as invalid", func() {
		_, err := catalog.AdaptIngestionOutput(withStructureMethod(ingestionDoc("1.8", paragraphEl), "heading"))

		Expect(err).To(MatchError(catalog.ErrInvalidIngestionOutput))
		Expect(err).NotTo(MatchError(catalog.ErrUnstructuredIngestionOutput))
	})
})
