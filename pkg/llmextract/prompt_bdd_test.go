//go:build !integration

package llmextract_test

import (
	"context"
	"regexp"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/complytime-labs/crosscodex/pkg/config"
	"github.com/complytime-labs/crosscodex/pkg/llmclient"
	"github.com/complytime-labs/crosscodex/pkg/llmclient/llmclienttest"
	"github.com/complytime-labs/crosscodex/pkg/llmextract"
	"github.com/complytime-labs/crosscodex/pkg/prompt"
	"github.com/complytime-labs/crosscodex/pkg/prompt/prompttest"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

var _ = Describe("Extractor.Prompt", func() {
	specRegistry := func(system, user string, fewShot ...prompt.FewShotExample) *prompttest.Fake {
		return &prompttest.Fake{ResolveFunc: func(context.Context, string) (*prompt.PromptSpec, error) {
			return &prompt.PromptSpec{Name: "structured-extract", Version: "7.0.0",
				Templates: prompt.TemplateSet{System: system, User: user}, FewShot: fewShot}, nil
		}}
	}
	identity := func(reg prompt.Registry) llmextract.Prompt {
		ext, err := llmextract.New(&llmclienttest.Fake{}, reg)
		Expect(err).NotTo(HaveOccurred())
		p, err := ext.Prompt(context.Background())
		Expect(err).NotTo(HaveOccurred())
		return p
	}

	It("names the resolved prompt and hashes its templates", func() {
		p := identity(specRegistry("sys", "${document}"))
		Expect(p.Name).To(Equal("structured-extract"))
		Expect(p.Version).To(Equal("7.0.0"))
		Expect(p.TemplateSHA256).To(MatchRegexp(`^[0-9a-f]{64}$`))
		Expect(identity(specRegistry("sys", "${document}"))).To(Equal(p))
	})

	DescribeTable("changes the hash when any template content changes",
		func(other *prompttest.Fake) {
			Expect(identity(other).TemplateSHA256).NotTo(Equal(identity(specRegistry("sys", "${document}")).TemplateSHA256))
		},
		Entry("the system template", specRegistry("sys!", "${document}")),
		Entry("the user template", specRegistry("sys", "${document}!")),
		Entry("a few-shot example", specRegistry("sys", "${document}", prompt.FewShotExample{Input: "i", Output: "o"})),
		Entry("the field a template text moved to", specRegistry("", "sys${document}")),
	)

	It("returns the registry's error, wrapped", func() {
		ext, err := llmextract.New(&llmclienttest.Fake{}, &prompttest.Fake{ResolveFunc: func(context.Context, string) (*prompt.PromptSpec, error) {
			return nil, prompt.ErrPromptNotFound
		}})
		Expect(err).NotTo(HaveOccurred())

		_, err = ext.Prompt(context.Background())

		Expect(err).To(MatchError(prompt.ErrPromptNotFound))
	})
})

var _ = Describe("the embedded structured-extract prompt", func() {
	It("renders the document and drives an extraction end to end", func() {
		GinkgoT().Setenv("XDG_DATA_HOME", GinkgoT().TempDir()) // no user prompt layer
		reg, err := prompt.NewRegistry(config.PromptConfig{Layers: config.PromptLayerConfig{Enabled: true}})
		Expect(err).NotTo(HaveOccurred())
		llm := &llmclienttest.Fake{CompleteFunc: func(context.Context, *llmclient.CompletionRequest) (*llmclient.CompletionResponse, error) {
			return reply(`[{"id":"3.1","title":"Heading","elements":["e1","e2"]}]`), nil
		}}
		ext, err := llmextract.New(llm, reg)
		Expect(err).NotTo(HaveOccurred())
		ctx, err := tenant.WithTenant(context.Background(), "tenant-a")
		Expect(err).NotTo(HaveOccurred())

		res, err := ext.Extract(ctx, docElements(1), llmextract.Options{AuditID: "import-test", Model: "m", ChunkChars: 1000, MaxChunks: 1,
			MaxControlsPerChunk: 5, MaxTokens: 256, Concurrency: 1, Timeout: time.Minute})

		Expect(err).NotTo(HaveOccurred())
		Expect(res.Items).To(HaveLen(1))
		req := llm.CompleteRequests()[0]
		Expect(req.PromptName).To(Equal("structured-extract"))
		Expect(req.PromptVersion).To(Equal("2.0.0"))
		Expect(req.Messages[0].Role).To(Equal(llmclient.RoleSystem))
		Expect(req.Messages[0].Content).To(ContainSubstring("untrusted"))
		Expect(userMessage(req)).To(MatchRegexp(regexp.QuoteMeta(`<document>`) + `\n<element id="e1">3.1 Heading 1</element>\n<element id="e2">Body 1 shall hold.</element>\n</document>`))
		p, err := ext.Prompt(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(p.Version).To(Equal("2.0.0"))
	})
})
