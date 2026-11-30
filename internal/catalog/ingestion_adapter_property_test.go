//go:build !integration

package catalog_test

import (
	"encoding/json"
	"errors"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	"pgregory.net/rapid"

	"github.com/complytime-labs/crosscodex/internal/catalog"
	"github.com/complytime-labs/crosscodex/pkg/oscal"
)

// validRolelessElements draws schema-valid elements without roles: unique
// element_ids, a type from the schema's set, non-blank content, a level of 1
// to 100 on headings only, and parent_ids naming an earlier heading.
func validRolelessElements(t *rapid.T) []map[string]any {
	n := rapid.IntRange(1, 30).Draw(t, "n")
	elements := make([]map[string]any, n)
	var headingIDs []string
	for i := range elements {
		id := fmt.Sprintf("e-%03d", i)
		var parent any
		if len(headingIDs) > 0 && rapid.Bool().Draw(t, "hasParent") {
			parent = rapid.SampledFrom(headingIDs).Draw(t, "parent")
		}
		e := map[string]any{"element_id": id, "parent_id": parent, "level": nil, "page": nil, "style": map[string]any{},
			"content": rapid.StringMatching(`[A-Za-z0-9|][A-Za-z0-9 .()|-]{0,20}`).Draw(t, "content"),
			"type":    rapid.SampledFrom([]string{"heading", "paragraph", "list_item", "table"}).Draw(t, "type")}
		if e["type"] == "heading" {
			e["level"] = rapid.IntRange(1, 100).Draw(t, "level")
			headingIDs = append(headingIDs, id)
		}
		elements[i] = e
	}
	return elements
}

var _ = Describe("Property Specifications", Ordered, func() {
	Context("AdaptIngestionOutput", func() {
		It("never panics on arbitrary element lists", func() {
			anyValue := rapid.SampledFrom([]any{nil, "", " ", "e-1", "e-2", "heading", 0, 1, 101, -1, 1.5, true,
				[]any{}, map[string]any{}, "| a |\n|---|\n| 1 |", "| a | b |\n|---|"})
			keys := rapid.SampledFrom([]string{"element_id", "type", "content", "level", "parent_id", "page", "style", "extra"})
			types := rapid.SampledFrom([]any{"heading", "paragraph", "list_item", "table", "figure", nil, 3})
			rapid.Check(GinkgoT(), func(t *rapid.T) {
				n := rapid.IntRange(0, 12).Draw(t, "n")
				elements := make([]map[string]any, n)
				for i := range elements {
					e := map[string]any{"type": types.Draw(t, "type")}
					for range rapid.IntRange(0, 6).Draw(t, "fields") {
						e[keys.Draw(t, "key")] = anyValue.Draw(t, "value")
					}
					elements[i] = e
				}
				version := rapid.SampledFrom([]any{"1.0", "1.2", "2.0", "1", "", nil, 1.0}).Draw(t, "version")
				data, err := json.Marshal(map[string]any{"schema_version": version, "elements": elements})
				if err != nil {
					t.Fatalf("marshal: %v", err)
				}
				_, _ = catalog.AdaptIngestionOutput(data)
				_ = catalog.IsIngestionOutput(data)
			})
		})

		It("detects as ingestion output everything it accepts, whatever the key case", func() {
			versionKeys := rapid.SampledFrom([]string{"schema_version", "SCHEMA_VERSION", "Schema_Version"})
			elementsKeys := rapid.SampledFrom([]string{"elements", "Elements", "ELEMENTS"})
			elementKeys := rapid.SampledFrom([]string{"element_id", "Element_ID", "type", "Type",
				"content", "Content", "level", "Level", "parent_id", "Parent_Id"})
			values := rapid.SampledFrom([]any{nil, "e-1", "paragraph", "heading", "x", 1, 2})
			rapid.Check(GinkgoT(), func(t *rapid.T) {
				n := rapid.IntRange(0, 4).Draw(t, "n")
				// With roles the output can be accepted (schema 1.3: each element
				// a control, or under a leading group); without, it is at best
				// refused as role-less.
				roles := rapid.Bool().Draw(t, "roles")
				group := roles && n >= 2 && rapid.Bool().Draw(t, "group")
				version := "1.0"
				if roles {
					version = "1.3"
				}
				elements := make([]map[string]any, n)
				for i := range elements {
					e := map[string]any{"element_id": fmt.Sprintf("e-%d", i), "type": "paragraph", "content": "x"}
					if roles {
						e["id"], e["role"], e["title"], e["text"] = fmt.Sprintf("S-%d", i), "control", nil, "x"
					}
					switch {
					case group && i == 0:
						e["type"], e["level"], e["role"], e["title"] = "heading", 1, "group", "G"
					case group:
						e["parent_id"] = "e-0"
					}
					for range rapid.IntRange(0, 4).Draw(t, "fields") {
						e[elementKeys.Draw(t, "key")] = values.Draw(t, "value")
					}
					elements[i] = e
				}
				top := map[string]any{}
				for range rapid.IntRange(0, 3).Draw(t, "versionKeys") {
					top[versionKeys.Draw(t, "versionKey")] = version
				}
				for range rapid.IntRange(0, 3).Draw(t, "elementsKeys") {
					top[elementsKeys.Draw(t, "elementsKey")] = elements
				}
				data, err := json.Marshal(top)
				if err != nil {
					t.Fatalf("marshal: %v", err)
				}
				_, err = catalog.AdaptIngestionOutput(data)
				if (err == nil || errors.Is(err, catalog.ErrRolelessIngestionOutput)) && !catalog.IsIngestionOutput(data) {
					t.Fatalf("accepted or role-less output is not detected as ingestion output: %s", data)
				}
			})
		})

		It("never panics on arbitrary bytes", func() {
			rapid.Check(GinkgoT(), func(t *rapid.T) {
				data := rapid.SliceOf(rapid.Byte()).Draw(t, "data")
				_, _ = catalog.AdaptIngestionOutput(data)
				_ = catalog.IsIngestionOutput(data)
			})
		})

		It("refuses every valid role-less output below 1.4 with a stable content hash", func() {
			rapid.Check(GinkgoT(), func(t *rapid.T) {
				minor := rapid.IntRange(0, 3).Draw(t, "minor")
				data, err := json.Marshal(map[string]any{
					"schema_version": fmt.Sprintf("1.%d", minor),
					"elements":       validRolelessElements(t),
				})
				if err != nil {
					t.Fatalf("marshal: %v", err)
				}
				meta, err := catalog.AdaptIngestionOutput(data)
				if !errors.Is(err, catalog.ErrRolelessIngestionOutput) {
					t.Fatalf("valid role-less 1.%d output: got error %v, want ErrRolelessIngestionOutput", minor, err)
				}
				if !contentHashPattern.MatchString(meta.ContentHash) {
					t.Fatalf("content hash %q is not 64 lowercase hex digits", meta.ContentHash)
				}
				again, err := catalog.AdaptIngestionOutput(data)
				if !errors.Is(err, catalog.ErrRolelessIngestionOutput) || again.ContentHash != meta.ContentHash {
					t.Fatalf("second call: hash %q, error %v; want hash %q and ErrRolelessIngestionOutput", again.ContentHash, err, meta.ContentHash)
				}
			})
		})

		It("counts every dropped entry, carries at most 20 per type and flags truncation exactly", func() {
			rapid.Check(GinkgoT(), func(t *rapid.T) {
				types := []string{"heading", "table", "row", "furniture", "paragraph", "section", "h2"}
				dropped := rapid.SliceOfN(rapid.SampledFrom(types), 0, 60).Draw(t, "types")
				entries := make([]map[string]any, len(dropped))
				want := map[string]int64{}
				for i, typ := range dropped {
					entries[i] = map[string]any{"type": typ, "page": nil, "reason": fmt.Sprintf("entry %d", i)}
					want[typ]++
				}
				data, err := json.Marshal(map[string]any{
					"schema_version": "1.4",
					"elements": []map[string]any{{"element_id": "e-1", "type": "paragraph", "content": "C", "id": "C1",
						"role": "control", "title": nil, "text": "C"}},
					"metadata": map[string]any{"structure_method": "heading", "dropped": entries},
				})
				if err != nil {
					t.Fatalf("marshal: %v", err)
				}

				meta, err := catalog.AdaptIngestionOutput(data)
				if err != nil {
					t.Fatalf("valid report rejected: %v", err)
				}
				r := meta.Conversion
				var sum int64
				carried := map[string]int{}
				for _, e := range r.Entries {
					carried[e.Type]++
				}
				overCap := false
				for typ, n := range r.Counts {
					sum += n
					if n != want[typ] {
						t.Fatalf("type %s counted %d, want %d", typ, n, want[typ])
					}
					if carried[typ] > 20 {
						t.Fatalf("type %s carries %d entries, want at most 20", typ, carried[typ])
					}
					overCap = overCap || n > 20
				}
				if sum != int64(len(dropped)) {
					t.Fatalf("counts sum to %d, want %d", sum, len(dropped))
				}
				if r.EntriesTruncated != overCap {
					t.Fatalf("EntriesTruncated = %v, want %v", r.EntriesTruncated, overCap)
				}
			})
		})

		It("never returns the role-less sentinel at 1.4 or later", func() {
			rapid.Check(GinkgoT(), func(t *rapid.T) {
				minor := rapid.IntRange(4, 20).Draw(t, "minor")
				method := rapid.SampledFrom([]string{"mapping", "heading", "table", "pattern"}).Draw(t, "method")
				metadata := map[string]any{"structure_method": method, "dropped": []any{}}
				if method == "mapping" {
					metadata["source"] = map[string]any{"kind": "structured", "format": "json",
						"mapping": map[string]any{"id": "m", "sha256": hashMappingSHA, "mapping_version": 1}}
				}
				data, err := json.Marshal(map[string]any{
					"schema_version": fmt.Sprintf("1.%d", minor),
					"elements":       validRolelessElements(t),
					"metadata":       metadata,
				})
				if err != nil {
					t.Fatalf("marshal: %v", err)
				}
				_, err = catalog.AdaptIngestionOutput(data)
				if !errors.Is(err, catalog.ErrInvalidIngestionOutput) || errors.Is(err, catalog.ErrRolelessIngestionOutput) {
					t.Fatalf("role-less 1.%d output (method %s): got error %v, want ErrInvalidIngestionOutput only", minor, method, err)
				}
			})
		})

		It("maps every role element of a source tree to one item, in order, that BuildTree accepts", func() {
			const maxDepth = 4
			rapid.Check(GinkgoT(), func(t *rapid.T) {
				groupLevels := rapid.IntRange(0, 2).Draw(t, "groupLevels")
				var elements []map[string]any
				var wantIDs []string
				var wantGroup []bool
				groups := 0
				// node renders one source node at depth (0 = top) under the
				// element parent (nil at the top), then its subtree. Groups
				// (depth < groupLevels <= 2) always sit above the depth limit,
				// so each gets at least one child.
				var node func(depth int, parent any)
				node = func(depth int, parent any) {
					group := depth < groupLevels
					minChildren, maxChildren := 0, 2
					if group {
						minChildren, maxChildren = 1, 3
					}
					if depth == maxDepth-1 {
						maxChildren = 0
					}
					n := rapid.IntRange(minChildren, maxChildren).Draw(t, "children")
					elementID := fmt.Sprintf("e-%03d", len(elements))
					id := fmt.Sprintf("N-%03d", len(wantIDs))
					e := map[string]any{"element_id": elementID, "type": "paragraph", "content": "Body " + id,
						"level": nil, "parent_id": parent, "page": nil, "style": map[string]any{},
						"id": id, "role": "control", "title": nil, "text": "Body " + id}
					if n > 0 {
						e["type"], e["level"] = "heading", depth+1
					}
					if group {
						e["role"], e["title"], e["text"] = "group", "Group "+id, nil
						groups++
					}
					elements = append(elements, e)
					wantIDs = append(wantIDs, id)
					wantGroup = append(wantGroup, group)
					if n > 0 && rapid.Bool().Draw(t, "idlessText") {
						elements = append(elements, map[string]any{"element_id": fmt.Sprintf("e-%03d", len(elements)),
							"type": "paragraph", "content": "Kept for older readers.", "level": nil,
							"parent_id": elementID, "page": nil, "style": map[string]any{}, "id": nil})
					}
					for range n {
						node(depth+1, elementID)
					}
				}
				for range rapid.IntRange(1, 3).Draw(t, "roots") {
					node(0, nil)
				}
				data, err := json.Marshal(map[string]any{"schema_version": "1.3", "elements": elements,
					"metadata": map[string]any{"dropped": []any{}}})
				if err != nil {
					t.Fatalf("marshal: %v", err)
				}

				meta, err := catalog.AdaptIngestionOutput(data)
				if err != nil {
					t.Fatalf("valid output rejected: %v", err)
				}
				if len(meta.SourceItems) != len(wantIDs) {
					t.Fatalf("got %d items, want %d", len(meta.SourceItems), len(wantIDs))
				}
				for i, item := range meta.SourceItems {
					if item.ID != wantIDs[i] {
						t.Fatalf("item %d has ID %q, want %q", i, item.ID, wantIDs[i])
					}
					if wantGroup[i] != (item.Class == "") {
						t.Fatalf("item %d (%s) has class %q, want group=%v", i, item.ID, item.Class, wantGroup[i])
					}
				}
				tree, err := oscal.BuildTree(meta.SourceItems)
				if err != nil {
					t.Fatalf("BuildTree: %v", err)
				}
				if len(tree.Containers) != groups {
					t.Fatalf("got %d containers, want %d", len(tree.Containers), groups)
				}
			})
		})
	})
})
