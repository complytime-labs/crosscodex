//go:build !integration

package catalog_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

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

		It("decides content loss from the drawn causes and carries losses first at schema 1.7 and later", func() {
			// The spec keeps its own list of routine causes, so a change to the
			// adapter's list fails here.
			routine := []string{"rejoin_header", "page_furniture", "declared_drop", "empty", "too_short"}
			pool := append(slices.Clone(routine), "unreadable", "emptied", "export_failed", "brand_new_cause",
				"loss_a", "loss_b", "loss_c", "loss_d", "loss_e", "loss_f", "loss_g")
			types := []string{"row", "furniture", "table", "heading"}
			methods := []string{"mapping", "heading", "table", "pattern"}
			rapid.Check(GinkgoT(), func(t *rapid.T) {
				causes := rapid.SliceOfNDistinct(rapid.SampledFrom(pool), 1, 16, func(c string) string { return c }).Draw(t, "causes")
				warned := rapid.Bool().Draw(t, "warned")
				method := rapid.SampledFrom(methods).Draw(t, "method")
				minor := rapid.IntRange(7, 12).Draw(t, "minor")
				n := rapid.IntRange(0, 70).Draw(t, "n")
				entries := make([]map[string]any, n)
				wantTypes := map[string]int64{}
				wantCauses := map[string]int64{}
				lossesOf := map[string]int{}
				var wantBodyRows int64
				anyLoss := warned
				for i := range entries {
					typ := rapid.SampledFrom(types).Draw(t, "type")
					cause := rapid.SampledFrom(causes).Draw(t, "cause")
					entry := map[string]any{"type": typ, "page": nil, "reason": fmt.Sprintf("entry %03d", i), "cause": cause}
					if typ == "table" && cause == "unreadable" {
						rows := rapid.IntRange(0, 100000).Draw(t, "bodyRows")
						entry["body_row_count"] = rows
						wantBodyRows += int64(rows)
					}
					entries[i] = entry
					wantTypes[typ]++
					wantCauses[cause]++
					if !slices.Contains(routine, cause) {
						anyLoss = true
						lossesOf[typ]++
					}
				}
				metadata := map[string]any{"structure_method": method, "dropped": entries}
				if warned {
					metadata["structure"] = map[string]any{"warnings": []string{"mapping_rows_dropped"}}
				}
				if method == "mapping" {
					metadata["source"] = map[string]any{"kind": "structured", "format": "json",
						"mapping": map[string]any{"id": "m", "sha256": hashMappingSHA, "mapping_version": 1}}
				}
				data, err := json.Marshal(map[string]any{
					"schema_version": fmt.Sprintf("1.%d", minor),
					"elements": []map[string]any{{"element_id": "e-1", "type": "paragraph", "content": "C", "id": "C1",
						"role": "control", "title": nil, "text": "C"}},
					"metadata": metadata,
				})
				if err != nil {
					t.Fatalf("marshal: %v", err)
				}

				meta, err := catalog.AdaptIngestionOutput(data)
				if err != nil {
					t.Fatalf("valid 1.%d report rejected: %v", minor, err)
				}
				r := meta.Conversion
				if !maps.Equal(r.Counts, wantTypes) {
					t.Fatalf("type counts %v, want %v", r.Counts, wantTypes)
				}
				var causeTotal int64
				for i, c := range r.CauseCounts {
					if c.Count != wantCauses[c.Cause] || c.Loss == slices.Contains(routine, c.Cause) {
						t.Fatalf("cause %+v, want count %d and loss %v", c, wantCauses[c.Cause], !slices.Contains(routine, c.Cause))
					}
					if i > 0 && r.CauseCounts[i-1].Cause >= c.Cause {
						t.Fatalf("cause counts are not sorted and distinct: %v", r.CauseCounts)
					}
					causeTotal += c.Count
				}
				if len(r.CauseCounts) != len(wantCauses) || causeTotal != int64(n) {
					t.Fatalf("cause counts %v, want %d causes totalling %d", r.CauseCounts, len(wantCauses), n)
				}
				wantLoss := catalog.ContentLossNotReported
				if anyLoss {
					wantLoss = catalog.ContentLossReported
				}
				if r.ContentLoss != wantLoss {
					t.Fatalf("content loss %s, want %s (warned %v)", r.ContentLoss, wantLoss, warned)
				}
				if r.MappingContentDropped != (method == "mapping" && r.ContentLoss == catalog.ContentLossReported) {
					t.Fatalf("MappingContentDropped = %v with method %s and content loss %s", r.MappingContentDropped, method, r.ContentLoss)
				}
				if r.UnreadableTableBodyRows != wantBodyRows {
					t.Fatalf("body rows %d, want %d", r.UnreadableTableBodyRows, wantBodyRows)
				}
				carried, carriedLosses, seenRoutine := map[string]int{}, map[string]int{}, map[string]bool{}
				for _, e := range r.Entries {
					carried[e.Type]++
					if slices.Contains(routine, e.Cause) {
						seenRoutine[e.Type] = true
						continue
					}
					if seenRoutine[e.Type] {
						t.Fatalf("type %s carries a loss entry after a routine entry", e.Type)
					}
					carriedLosses[e.Type]++
				}
				truncated := false
				for typ, count := range wantTypes {
					if want := min(count, 20); int64(carried[typ]) != want {
						t.Fatalf("type %s carries %d entries, want %d", typ, carried[typ], want)
					}
					if want := min(lossesOf[typ], 20); carriedLosses[typ] != want {
						t.Fatalf("type %s carries %d losses, want %d", typ, carriedLosses[typ], want)
					}
					truncated = truncated || count > 20
				}
				if r.EntriesTruncated != truncated {
					t.Fatalf("EntriesTruncated = %v, want %v", r.EntriesTruncated, truncated)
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

		It("returns every valid role-less output under none at 1.8 or later as unstructured, elements in order, with a stable hash", func() {
			rapid.Check(GinkgoT(), func(t *rapid.T) {
				minor := rapid.IntRange(8, 20).Draw(t, "minor")
				elements := validRolelessElements(t)
				data, err := json.Marshal(map[string]any{
					"schema_version": fmt.Sprintf("1.%d", minor),
					"elements":       elements,
					"metadata": map[string]any{"structure_method": "none", "dropped": []any{},
						"structure": map[string]any{"warnings": []any{"no_structure_found"}}},
				})
				if err != nil {
					t.Fatalf("marshal: %v", err)
				}
				meta, err := catalog.AdaptIngestionOutput(data)
				if !errors.Is(err, catalog.ErrUnstructuredIngestionOutput) || errors.Is(err, catalog.ErrInvalidIngestionOutput) {
					t.Fatalf("valid unstructured 1.%d output: got error %v, want ErrUnstructuredIngestionOutput only", minor, err)
				}
				if len(meta.Elements) != len(elements) {
					t.Fatalf("got %d elements, want %d", len(meta.Elements), len(elements))
				}
				for i, e := range elements {
					if meta.Elements[i].Ref != e["element_id"] || meta.Elements[i].Content != e["content"] {
						t.Fatalf("element %d is %+v, want ref %v content %q", i, meta.Elements[i], e["element_id"], e["content"])
					}
				}
				again, err := catalog.AdaptIngestionOutput(data)
				if !errors.Is(err, catalog.ErrUnstructuredIngestionOutput) || again.ContentHash != meta.ContentHash || !contentHashPattern.MatchString(meta.ContentHash) {
					t.Fatalf("second call: hash %q, error %v; want the 64-hex hash %q and ErrUnstructuredIngestionOutput", again.ContentHash, err, meta.ContentHash)
				}
			})
		})

		It("refuses structure_method none below 1.8 as invalid", func() {
			rapid.Check(GinkgoT(), func(t *rapid.T) {
				minor := rapid.IntRange(0, 7).Draw(t, "minor")
				data, err := json.Marshal(map[string]any{
					"schema_version": fmt.Sprintf("1.%d", minor),
					"elements":       validRolelessElements(t),
					"metadata":       map[string]any{"structure_method": "none", "dropped": []any{}},
				})
				if err != nil {
					t.Fatalf("marshal: %v", err)
				}
				_, err = catalog.AdaptIngestionOutput(data)
				if !errors.Is(err, catalog.ErrInvalidIngestionOutput) || errors.Is(err, catalog.ErrUnstructuredIngestionOutput) {
					t.Fatalf("none at 1.%d: got error %v, want ErrInvalidIngestionOutput only", minor, err)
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
