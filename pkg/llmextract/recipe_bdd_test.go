//go:build !integration

package llmextract_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/complytime-labs/crosscodex/pkg/llmextract"
)

var _ = Describe("RecipeHash", func() {
	p := llmextract.Prompt{Name: "structured-extract", Version: "2.0.0", TemplateSHA256: "abc"}
	base := func() string { return llmextract.RecipeHash("input-1", p, "rev-1", testOptions()) }

	It("is a hex SHA-256 and the same for the same inputs", func() {
		Expect(base()).To(MatchRegexp(`^[0-9a-f]{64}$`))
		Expect(base()).To(Equal(base()))
	})

	DescribeTable("changes when one field changes",
		func(hash func() string) {
			Expect(hash()).NotTo(Equal(base()))
		},
		Entry("the input hash", func() string { return llmextract.RecipeHash("input-2", p, "rev-1", testOptions()) }),
		Entry("the prompt name", func() string {
			return llmextract.RecipeHash("input-1", llmextract.Prompt{Name: "x", Version: "2.0.0", TemplateSHA256: "abc"}, "rev-1", testOptions())
		}),
		Entry("the prompt version", func() string {
			return llmextract.RecipeHash("input-1", llmextract.Prompt{Name: "structured-extract", Version: "2.0.1", TemplateSHA256: "abc"}, "rev-1", testOptions())
		}),
		Entry("the template hash", func() string {
			return llmextract.RecipeHash("input-1", llmextract.Prompt{Name: "structured-extract", Version: "2.0.0", TemplateSHA256: "abd"}, "rev-1", testOptions())
		}),
		Entry("the model revision", func() string { return llmextract.RecipeHash("input-1", p, "rev-2", testOptions()) }),
		Entry("the model", func() string {
			o := testOptions()
			o.Model = "other"
			return llmextract.RecipeHash("input-1", p, "rev-1", o)
		}),
		Entry("the temperature", func() string {
			o := testOptions()
			o.Temperature = 0.5
			return llmextract.RecipeHash("input-1", p, "rev-1", o)
		}),
		Entry("the token limit", func() string {
			o := testOptions()
			o.MaxTokens++
			return llmextract.RecipeHash("input-1", p, "rev-1", o)
		}),
		Entry("the chunk size", func() string {
			o := testOptions()
			o.ChunkChars++
			return llmextract.RecipeHash("input-1", p, "rev-1", o)
		}),
		Entry("the control limit", func() string {
			o := testOptions()
			o.MaxControlsPerChunk++
			return llmextract.RecipeHash("input-1", p, "rev-1", o)
		}),
		Entry("a value moved between neighbouring fields", func() string {
			return llmextract.RecipeHash("input-", llmextract.Prompt{Name: "1structured-extract", Version: "2.0.0", TemplateSHA256: "abc"}, "rev-1", testOptions())
		}),
	)

	It("ignores the settings that do not change the result", func() {
		o := testOptions()
		o.Concurrency, o.MaxChunks, o.Timeout, o.TimeoutRetries = 1, 99, time.Hour, 3
		Expect(llmextract.RecipeHash("input-1", p, "rev-1", o)).To(Equal(base()))
	})
})
