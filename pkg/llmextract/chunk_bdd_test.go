//go:build !integration

package llmextract_test

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/complytime-labs/crosscodex/pkg/llmextract"
)

// refs lists the Refs of every element in every chunk, chunk by chunk.
func refs(chunks [][]llmextract.Element) [][]string {
	out := make([][]string, len(chunks))
	for i, c := range chunks {
		for _, e := range c {
			out[i] = append(out[i], e.Ref)
		}
	}
	return out
}

var _ = Describe("Chunk", func() {
	el := func(ref string, n int) llmextract.Element {
		return llmextract.Element{Ref: ref, Content: strings.Repeat("x", n)}
	}

	DescribeTable("splits on element boundaries, greedily and in order",
		func(elements []llmextract.Element, chunkChars int, want [][]string) {
			Expect(refs(llmextract.Chunk(elements, chunkChars))).To(Equal(want))
		},
		Entry("elements that fit together share a chunk",
			[]llmextract.Element{el("a", 4), el("b", 6)}, 10, [][]string{{"a", "b"}}),
		Entry("an element that would overflow starts the next chunk",
			[]llmextract.Element{el("a", 4), el("b", 7), el("c", 2)}, 10, [][]string{{"a"}, {"b", "c"}}),
		Entry("an element longer than the bound is a chunk by itself",
			[]llmextract.Element{el("a", 2), el("big", 50), el("c", 2)}, 10, [][]string{{"a"}, {"big"}, {"c"}}),
		Entry("blank and whitespace-only elements are skipped",
			[]llmextract.Element{el("a", 3), {Ref: "sp", Content: " \n\t"}, {Ref: "empty"}, el("b", 3)}, 10, [][]string{{"a", "b"}}),
		Entry("no elements make no chunks", nil, 10, [][]string{}),
		Entry("only blank elements make no chunks",
			[]llmextract.Element{{Ref: "a", Content: "  "}}, 10, [][]string{}),
	)

	It("is deterministic", func() {
		elements := []llmextract.Element{el("a", 4), el("b", 7), el("c", 2), el("d", 30)}
		Expect(llmextract.Chunk(elements, 10)).To(Equal(llmextract.Chunk(elements, 10)))
	})
})
