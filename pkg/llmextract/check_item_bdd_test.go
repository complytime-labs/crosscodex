//go:build !integration

package llmextract_test

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/complytime-labs/crosscodex/pkg/llmextract"
)

var _ = Describe("CheckItem", func() {
	const first = "AC-2 Account management"

	DescribeTable("accepts an item Extract could have returned",
		func(item llmextract.Item, position int) {
			Expect(llmextract.CheckItem(item, position, first)).To(Succeed())
		},
		Entry("an ID printed in the first element, with a title", llmextract.Item{ID: "AC-2", Title: "Account management"}, 3),
		Entry("the generated ID of its position, with no title", llmextract.Item{ID: "llm-3"}, 3),
	)

	DescribeTable("refuses an item Extract could not have returned, naming the rule and never quoting it",
		func(item llmextract.Item, position int, want string) {
			err := llmextract.CheckItem(item, position, first)
			Expect(err).To(MatchError(llmextract.ErrInvalidItem))
			Expect(err).To(MatchError(ContainSubstring(want)))
			Expect(err.Error()).NotTo(ContainSubstring("INJECT"))
		},
		Entry("an ID the first element does not print", llmextract.Item{ID: "INJECT-1"}, 3, "not printed in its first element"),
		Entry("an ID outside the identifier rule", llmextract.Item{ID: "AC 2"}, 3, "identifier rule"),
		Entry("a generated ID of another position", llmextract.Item{ID: "llm-2"}, 3, "generated form"),
		Entry("an empty ID", llmextract.Item{}, 3, "identifier rule"),
		Entry("a title with a control character", llmextract.Item{ID: "AC-2", Title: "INJECT\x1b[31m"}, 3, "not a cleaned title"),
		Entry("a title over 200 bytes", llmextract.Item{ID: "AC-2", Title: strings.Repeat("INJECT", 40)}, 3, "not a cleaned title"),
	)
})
