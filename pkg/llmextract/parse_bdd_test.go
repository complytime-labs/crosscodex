//go:build !integration

package llmextract_test

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/complytime-labs/crosscodex/pkg/llmextract"
)

// parseChunk is the chunk the parse specs cite: e1..e5.
var parseChunk = []llmextract.Element{
	{Ref: "r1", Content: "3.1 Access Control"},
	{Ref: "r2", Content: "The system shall enforce MFA."},
	{Ref: "r3", Content: "3.2 Logging"},
	{Ref: "r4", Content: "The system shall log events."},
	{Ref: "r5", Content: "Background text."},
}

var _ = Describe("ParseExtraction", func() {
	parse := func(resp string, maxControls int) ([]llmextract.ChunkItem, map[string]int, error) {
		return llmextract.ParseExtraction(resp, parseChunk, maxControls)
	}

	Describe("an accepted response", func() {
		It("returns the entries as element index ranges", func() {
			items, rejected, err := parse(`[
				{"id":"3.1","title":"Access control","elements":["e1","e2"]},
				{"id":"3.2","title":"Logging","elements":["e3","e4"]}]`, 10)
			Expect(err).NotTo(HaveOccurred())
			Expect(rejected).To(BeEmpty())
			Expect(items).To(Equal([]llmextract.ChunkItem{
				{ID: "3.1", Title: "Access control", Start: 0, End: 2},
				{ID: "3.2", Title: "Logging", Start: 2, End: 4},
			}))
		})

		It("accepts an empty array", func() {
			items, rejected, err := parse(" \n[]\n ", 10)
			Expect(err).NotTo(HaveOccurred())
			Expect(items).To(BeEmpty())
			Expect(rejected).To(BeEmpty())
		})

		DescribeTable("accepts the shapes models produce",
			func(resp string) {
				items, _, err := parse(resp, 10)
				Expect(err).NotTo(HaveOccurred())
				Expect(items).To(HaveLen(1))
			},
			Entry("a json code fence around the whole response", "```json\n[{\"elements\":[\"e2\"]}]\n```"),
			Entry("a bare code fence around the whole response", "```\n[{\"elements\":[\"e2\"]}]\n```"),
			Entry("omitted id and title", `[{"elements":["e2"]}]`),
			Entry("empty id and title", `[{"id":"","title":"","elements":["e2"]}]`),
			Entry("a single element", `[{"id":"3.1","title":"t","elements":["e1"]}]`),
		)

		It("keeps an id only when it is printed in the first element", func() {
			items, rejected, err := parse(`[{"id":"3.1","elements":["e1","e2"]}]`, 10)
			Expect(err).NotTo(HaveOccurred())
			Expect(items[0].ID).To(Equal("3.1"))
			Expect(rejected).To(BeEmpty())
		})

		It("cleans a title and never invents one", func() {
			items, _, err := parse(`[{"title":"  Access\n\u202econtrol <b>x</b>\u0000  ","elements":["e2"]},{"title":"\u200b \t","elements":["e4"]}]`, 10)
			Expect(err).NotTo(HaveOccurred())
			Expect(items[0].Title).To(Equal("Access control <b>x</b>"))
			Expect(items[1].Title).To(BeEmpty())
		})

		It("bounds a title to 200 bytes", func() {
			items, _, err := parse(`[{"title":"`+strings.Repeat("é", 300)+`","elements":["e2"]}]`, 10)
			Expect(err).NotTo(HaveOccurred())
			Expect(len(items[0].Title)).To(BeNumerically("<=", 200))
		})
	})

	DescribeTable("drops or repairs one entry and counts the reason",
		func(resp string, wantReason string, wantItems []llmextract.ChunkItem) {
			items, rejected, err := parse(resp, 10)
			Expect(err).NotTo(HaveOccurred())
			Expect(rejected).To(Equal(map[string]int{wantReason: 1}))
			Expect(items).To(Equal(wantItems))
		},
		Entry("no elements", `[{"id":"","elements":[]}]`, llmextract.RejectUnknownElement, []llmextract.ChunkItem(nil)),
		Entry("a ref outside the chunk", `[{"elements":["e999"]}]`, llmextract.RejectUnknownElement, []llmextract.ChunkItem(nil)),
		Entry("a ref that is not e<k>", `[{"elements":["r1"]}]`, llmextract.RejectUnknownElement, []llmextract.ChunkItem(nil)),
		Entry("a ref with a leading zero", `[{"elements":["e01"]}]`, llmextract.RejectUnknownElement, []llmextract.ChunkItem(nil)),
		Entry("e0", `[{"elements":["e0"]}]`, llmextract.RejectUnknownElement, []llmextract.ChunkItem(nil)),
		Entry("a ref too long to be a number", `[{"elements":["e99999999999999999999"]}]`, llmextract.RejectUnknownElement, []llmextract.ChunkItem(nil)),
		Entry("refs with a gap", `[{"elements":["e1","e3"]}]`, llmextract.RejectNonContiguous, []llmextract.ChunkItem(nil)),
		Entry("refs out of order", `[{"elements":["e2","e1"]}]`, llmextract.RejectNonContiguous, []llmextract.ChunkItem(nil)),
		Entry("a repeated ref", `[{"elements":["e2","e2"]}]`, llmextract.RejectNonContiguous, []llmextract.ChunkItem(nil)),
		Entry("an element an earlier entry claimed",
			`[{"elements":["e1","e2"]},{"elements":["e2","e3"]}]`, llmextract.RejectOverlap,
			[]llmextract.ChunkItem{{Start: 0, End: 2}}),
		Entry("an id the first element does not print",
			`[{"id":"9.9","elements":["e1"]}]`, llmextract.RejectInvalidID, []llmextract.ChunkItem{{Start: 0, End: 1}}),
		Entry("an id printed only in a later element",
			`[{"id":"MFA.","elements":["e1","e2"]}]`, llmextract.RejectInvalidID, []llmextract.ChunkItem{{Start: 0, End: 2}}),
		Entry("an id with a forbidden character",
			`[{"id":"3.1 Access","elements":["e1"]}]`, llmextract.RejectInvalidID, []llmextract.ChunkItem{{Start: 0, End: 1}}),
		Entry("an id that does not start alphanumeric",
			`[{"id":".1","elements":["e1"]}]`, llmextract.RejectInvalidID, []llmextract.ChunkItem{{Start: 0, End: 1}}),
	)

	It("rejects an id longer than 64 characters even when the source prints it", func() {
		long := strings.Repeat("A", 65)
		items, rejected, err := llmextract.ParseExtraction(`[{"id":"`+long+`","elements":["e1"]}]`,
			[]llmextract.Element{{Ref: "r1", Content: long}}, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(items).To(Equal([]llmextract.ChunkItem{{Start: 0, End: 1}}))
		Expect(rejected).To(Equal(map[string]int{llmextract.RejectInvalidID: 1}))
	})

	DescribeTable("fails the whole response as malformed and returns nothing",
		func(resp string, maxControls int) {
			items, rejected, err := parse(resp, maxControls)
			Expect(err).To(MatchError(llmextract.ErrMalformedResponse))
			Expect(err.Error()).To(ContainSubstring("malformed"))
			Expect(items).To(BeNil())
			Expect(rejected).To(BeNil())
		},
		Entry("an empty response", "", 10),
		Entry("prose", "Here are the requirements: none.", 10),
		Entry("an object, not an array", `{"elements":["e1"]}`, 10),
		Entry("an array of strings", `["e1"]`, 10),
		Entry("an entry that is not an object", `[{"elements":["e1"]}, 3]`, 10),
		Entry("trailing data", `[] []`, 10),
		Entry("trailing prose", `[{"elements":["e1"]}] That is all.`, 10),
		Entry("leading prose", `Sure: [{"elements":["e1"]}]`, 10),
		Entry("a truncated array", `[{"elements":["e1"]},`, 10),
		Entry("an unknown key", `[{"elements":["e1"],"text":"rewritten"}]`, 10),
		Entry("a duplicate key", `[{"elements":["e1"],"elements":["e2"]}]`, 10),
		Entry("a duplicate id key", `[{"id":"a","id":"b","elements":["e1"]}]`, 10),
		Entry("a numeric id", `[{"id":3,"elements":["e1"]}]`, 10),
		Entry("a null title", `[{"title":null,"elements":["e1"]}]`, 10),
		Entry("elements that is not an array", `[{"elements":"e1"}]`, 10),
		Entry("a non-string ref", `[{"elements":[1]}]`, 10),
		Entry("a null elements", `[{"elements":null}]`, 10),
		Entry("more entries than maxControls", `[{"elements":["e1"]},{"elements":["e2"]},{"elements":["e3"]}]`, 2),
		Entry("a fence that does not wrap the whole response", "```json\n[]\n``` and more", 10),
		Entry("a fence with a foreign language label", "```python\n[]\n```", 10),
		Entry("nested fences", "```\n```\n[]\n```\n```", 10),
		Entry("more than the byte cap", `[`+strings.Repeat(`{"elements":["e1"]},`, 250000)+`{"elements":["e1"]}]`, 1000000),
	)
})
