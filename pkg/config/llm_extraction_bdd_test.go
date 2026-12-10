package config_test

import (
	"math"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/complytime-labs/crosscodex/pkg/config"
)

var _ = Describe("catalog.llm_extraction", func() {
	defaults := config.LLMExtractionTenantConfig{
		Enabled: true, Model: "default", ChunkChars: 4000, MaxChunks: 48, MaxControlsPerChunk: 200,
		MaxTokens: 4096, Temperature: 0, MaxStored: 256, TimeoutRetries: 0, Concurrency: 1, Timeout: 10 * time.Minute,
	}

	It("defaults every field and gives an unknown tenant the global values", func() {
		_, cfg, err := loadConfigFile("pipeline:\n  max_concurrent_jobs: 10\n")
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Catalog.LLMExtraction.ForTenant("acme-corp")).To(Equal(defaults))
		Expect(cfg.Catalog.LLMExtraction.TenantOverrides).To(BeEmpty())
	})

	DescribeTable("loads a valid global value",
		func(yaml string, check func(config.LLMExtractionConfig)) {
			_, cfg, err := loadConfigFile("catalog:\n  llm_extraction:\n" + yaml)
			Expect(err).NotTo(HaveOccurred())
			check(cfg.Catalog.LLMExtraction)
		},
		Entry("enabled false", "    enabled: false\n", func(c config.LLMExtractionConfig) { Expect(c.Enabled).To(BeFalse()) }),
		Entry("a model alias", "    model: extractor\n", func(c config.LLMExtractionConfig) { Expect(c.Model).To(Equal("extractor")) }),
		Entry("chunk_chars at its minimum", "    chunk_chars: 1000\n", func(c config.LLMExtractionConfig) { Expect(c.ChunkChars).To(Equal(1000)) }),
		Entry("chunk_chars at its maximum", "    chunk_chars: 100000\n", func(c config.LLMExtractionConfig) { Expect(c.ChunkChars).To(Equal(100000)) }),
		Entry("max_chunks at its minimum", "    max_chunks: 1\n", func(c config.LLMExtractionConfig) { Expect(c.MaxChunks).To(Equal(1)) }),
		Entry("max_chunks at its maximum", "    max_chunks: 200\n", func(c config.LLMExtractionConfig) { Expect(c.MaxChunks).To(Equal(200)) }),
		Entry("max_controls_per_chunk at its minimum", "    max_controls_per_chunk: 1\n", func(c config.LLMExtractionConfig) { Expect(c.MaxControlsPerChunk).To(Equal(1)) }),
		Entry("max_controls_per_chunk at its maximum", "    max_controls_per_chunk: 1000\n", func(c config.LLMExtractionConfig) { Expect(c.MaxControlsPerChunk).To(Equal(1000)) }),
		Entry("max_tokens at its minimum", "    max_tokens: 256\n", func(c config.LLMExtractionConfig) { Expect(c.MaxTokens).To(Equal(256)) }),
		Entry("max_tokens at its maximum", "    max_tokens: 65536\n", func(c config.LLMExtractionConfig) { Expect(c.MaxTokens).To(Equal(65536)) }),
		Entry("max_stored at its minimum", "    max_stored: 1\n", func(c config.LLMExtractionConfig) { Expect(c.MaxStored).To(Equal(1)) }),
		Entry("max_stored at its maximum", "    max_stored: 100000\n", func(c config.LLMExtractionConfig) { Expect(c.MaxStored).To(Equal(100000)) }),
		Entry("temperature at its maximum", "    temperature: 2\n", func(c config.LLMExtractionConfig) { Expect(c.Temperature).To(Equal(2.0)) }),
		Entry("concurrency at its minimum", "    concurrency: 1\n", func(c config.LLMExtractionConfig) { Expect(c.Concurrency).To(Equal(1)) }),
		Entry("concurrency at its maximum", "    concurrency: 16\n", func(c config.LLMExtractionConfig) { Expect(c.Concurrency).To(Equal(16)) }),
		Entry("timeout at its minimum", "    timeout: 10s\n", func(c config.LLMExtractionConfig) { Expect(c.Timeout).To(Equal(10 * time.Second)) }),
		Entry("timeout at its maximum", "    timeout: 2h\n", func(c config.LLMExtractionConfig) { Expect(c.Timeout).To(Equal(2 * time.Hour)) }),
		Entry("timeout_retries at its maximum", "    timeout_retries: 3\n", func(c config.LLMExtractionConfig) { Expect(c.TimeoutRetries).To(Equal(3)) }),
	)

	Describe("tenant overrides", func() {
		It("loads an override of every overridable field, and another tenant inherits the global values", func() {
			_, cfg, err := loadConfigFile("catalog:\n  llm_extraction:\n    max_chunks: 8\n    tenant_overrides:\n      acme-corp:\n" +
				"        enabled: false\n        model: extractor\n        chunk_chars: 5000\n        max_chunks: 32\n" +
				"        max_controls_per_chunk: 50\n        max_tokens: 2048\n        temperature: 0.5\n        max_stored: 10\n        timeout_retries: 2\n")
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Catalog.LLMExtraction.ForTenant("acme-corp")).To(Equal(config.LLMExtractionTenantConfig{
				Enabled: false, Model: "extractor", ChunkChars: 5000, MaxChunks: 32, MaxControlsPerChunk: 50,
				MaxTokens: 2048, Temperature: 0.5, MaxStored: 10, TimeoutRetries: 2, Concurrency: 1, Timeout: 10 * time.Minute,
			}))
			other := defaults
			other.MaxChunks = 8
			Expect(cfg.Catalog.LLMExtraction.ForTenant("other-tenant")).To(Equal(other))
		})

		It("lets an override of enabled: true win over a global false", func() {
			yes := true
			x := config.LLMExtractionConfig{Enabled: false,
				TenantOverrides: map[string]config.LLMExtractionOverride{"acme-corp": {Enabled: &yes}}}
			Expect(x.ForTenant("acme-corp").Enabled).To(BeTrue())
			Expect(x.ForTenant("other-tenant").Enabled).To(BeFalse())
		})

		It("inherits the global value of every field the override leaves nil", func() {
			n := 7
			x := config.LLMExtractionConfig{Enabled: true, Model: "m", ChunkChars: 2000, MaxChunks: 3,
				TenantOverrides: map[string]config.LLMExtractionOverride{"acme-corp": {MaxChunks: &n}}}
			got := x.ForTenant("acme-corp")
			Expect(got.MaxChunks).To(Equal(7))
			Expect(got.ChunkChars).To(Equal(2000))
			Expect(got.Model).To(Equal("m"))
		})

		DescribeTable("rejects a global-only field as an unknown key naming the global setting",
			func(key, value string) {
				_, _, err := loadConfigFile("catalog:\n  llm_extraction:\n    tenant_overrides:\n      acme-corp:\n        " + key + ": " + value + "\n")
				Expect(err).To(MatchError(config.ErrUnknownKey))
				Expect(err).To(MatchError(ContainSubstring("catalog.llm_extraction.tenant_overrides.acme-corp." + key)))
			},
			Entry("concurrency", "concurrency", "2"),
			Entry("timeout", "timeout", "5m"),
		)

		It("EnabledForAny is true when enabled globally", func() {
			Expect((&config.LLMExtractionConfig{Enabled: true}).EnabledForAny()).To(BeTrue())
		})

		It("EnabledForAny is true when disabled globally but enabled for one tenant", func() {
			yes, no := true, false
			x := config.LLMExtractionConfig{TenantOverrides: map[string]config.LLMExtractionOverride{
				"a-corp": {Enabled: &no}, "b-corp": {Enabled: &yes}, "c-corp": {},
			}}
			Expect(x.EnabledForAny()).To(BeTrue())
		})

		It("EnabledForAny is false when disabled globally and no override enables it", func() {
			no := false
			x := config.LLMExtractionConfig{TenantOverrides: map[string]config.LLMExtractionOverride{"a-corp": {Enabled: &no}, "b-corp": {}}}
			Expect(x.EnabledForAny()).To(BeFalse())
		})
	})

	Describe("validation", func() {
		set := func(mutate func(*config.LLMExtractionConfig)) error {
			cfg := validConfig()
			mutate(&cfg.Catalog.LLMExtraction)
			return config.ExportValidateConfig(cfg)
		}
		override := func(o config.LLMExtractionOverride) func(*config.LLMExtractionConfig) {
			return func(c *config.LLMExtractionConfig) {
				c.TenantOverrides = map[string]config.LLMExtractionOverride{"acme-corp": o}
			}
		}
		intp := func(n int) *int { return &n }
		fltp := func(f float64) *float64 { return &f }
		strp := func(s string) *string { return &s }
		const g = "catalog.llm_extraction."
		const o = "catalog.llm_extraction.tenant_overrides.acme-corp."

		DescribeTable("rejects an invalid value under its path, naming the key, the value and the allowed range",
			func(mutate func(*config.LLMExtractionConfig), path string, wants ...string) {
				err := set(mutate)
				Expect(err).To(MatchError(config.ErrInvalidConfig))
				for _, want := range wants {
					Expect(err).To(MatchError(ContainSubstring(want)))
				}
				expectOnlyFieldError(err, path)
			},
			Entry("chunk_chars below 1000", func(c *config.LLMExtractionConfig) { c.ChunkChars = 999 }, g+"chunk_chars", g+"chunk_chars 999", "between 1000 and 100000"),
			Entry("chunk_chars above 100000", func(c *config.LLMExtractionConfig) { c.ChunkChars = 100001 }, g+"chunk_chars", g+"chunk_chars 100001", "between 1000 and 100000"),
			Entry("max_chunks of zero", func(c *config.LLMExtractionConfig) { c.MaxChunks = 0 }, g+"max_chunks", g+"max_chunks 0", "between 1 and 200"),
			Entry("max_chunks above 200", func(c *config.LLMExtractionConfig) { c.MaxChunks = 201 }, g+"max_chunks", g+"max_chunks 201", "between 1 and 200"),
			Entry("max_controls_per_chunk of zero", func(c *config.LLMExtractionConfig) { c.MaxControlsPerChunk = 0 }, g+"max_controls_per_chunk", g+"max_controls_per_chunk 0", "between 1 and 1000"),
			Entry("max_controls_per_chunk above 1000", func(c *config.LLMExtractionConfig) { c.MaxControlsPerChunk = 1001 }, g+"max_controls_per_chunk", g+"max_controls_per_chunk 1001", "between 1 and 1000"),
			Entry("max_tokens below 256", func(c *config.LLMExtractionConfig) { c.MaxTokens = 255 }, g+"max_tokens", g+"max_tokens 255", "between 256 and 65536"),
			Entry("max_tokens above 65536", func(c *config.LLMExtractionConfig) { c.MaxTokens = 65537 }, g+"max_tokens", g+"max_tokens 65537", "between 256 and 65536"),
			Entry("max_stored of zero", func(c *config.LLMExtractionConfig) { c.MaxStored = 0 }, g+"max_stored", g+"max_stored 0", "between 1 and 100000"),
			Entry("max_stored above 100000", func(c *config.LLMExtractionConfig) { c.MaxStored = 100001 }, g+"max_stored", g+"max_stored 100001", "between 1 and 100000"),
			Entry("a negative temperature", func(c *config.LLMExtractionConfig) { c.Temperature = -0.1 }, g+"temperature", g+"temperature -0.1", "between 0 and 2"),
			Entry("a temperature above 2", func(c *config.LLMExtractionConfig) { c.Temperature = 2.1 }, g+"temperature", g+"temperature 2.1", "between 0 and 2"),
			Entry("a NaN temperature", func(c *config.LLMExtractionConfig) { c.Temperature = math.NaN() }, g+"temperature", g+"temperature NaN", "between 0 and 2"),
			Entry("concurrency of zero", func(c *config.LLMExtractionConfig) { c.Concurrency = 0 }, g+"concurrency", g+"concurrency 0", "between 1 and 16"),
			Entry("concurrency above 16", func(c *config.LLMExtractionConfig) { c.Concurrency = 17 }, g+"concurrency", g+"concurrency 17", "between 1 and 16"),
			Entry("a timeout below 10s", func(c *config.LLMExtractionConfig) { c.Timeout = 9 * time.Second }, g+"timeout", g+"timeout 9s", "between 10s and 2h0m0s"),
			Entry("a timeout above 2h", func(c *config.LLMExtractionConfig) { c.Timeout = 2*time.Hour + time.Second }, g+"timeout", g+"timeout 2h0m1s", "between 10s and 2h0m0s"),
			Entry("a negative timeout_retries", func(c *config.LLMExtractionConfig) { c.TimeoutRetries = -1 }, g+"timeout_retries", g+"timeout_retries -1", "between 0 and 3", "may bill it again"),
			Entry("timeout_retries above 3", func(c *config.LLMExtractionConfig) { c.TimeoutRetries = 4 }, g+"timeout_retries", g+"timeout_retries 4", "between 0 and 3"),
			Entry("an empty model", func(c *config.LLMExtractionConfig) { c.Model = "" }, g+"model", g+"model \"\"", "must not be empty"),
			Entry("an override chunk_chars below 1000", override(config.LLMExtractionOverride{ChunkChars: intp(999)}), o+"chunk_chars", o+"chunk_chars 999", "between 1000 and 100000"),
			Entry("an override chunk_chars above 100000", override(config.LLMExtractionOverride{ChunkChars: intp(100001)}), o+"chunk_chars", o+"chunk_chars 100001", "between 1000 and 100000"),
			Entry("an override max_chunks of zero", override(config.LLMExtractionOverride{MaxChunks: intp(0)}), o+"max_chunks", o+"max_chunks 0", "between 1 and 200"),
			Entry("an override max_chunks above 200", override(config.LLMExtractionOverride{MaxChunks: intp(201)}), o+"max_chunks", o+"max_chunks 201", "between 1 and 200"),
			Entry("an override max_controls_per_chunk of zero", override(config.LLMExtractionOverride{MaxControlsPerChunk: intp(0)}), o+"max_controls_per_chunk", o+"max_controls_per_chunk 0", "between 1 and 1000"),
			Entry("an override max_controls_per_chunk above 1000", override(config.LLMExtractionOverride{MaxControlsPerChunk: intp(1001)}), o+"max_controls_per_chunk", o+"max_controls_per_chunk 1001", "between 1 and 1000"),
			Entry("an override max_tokens below 256", override(config.LLMExtractionOverride{MaxTokens: intp(255)}), o+"max_tokens", o+"max_tokens 255", "between 256 and 65536"),
			Entry("an override max_tokens above 65536", override(config.LLMExtractionOverride{MaxTokens: intp(65537)}), o+"max_tokens", o+"max_tokens 65537", "between 256 and 65536"),
			Entry("an override max_stored of zero", override(config.LLMExtractionOverride{MaxStored: intp(0)}), o+"max_stored", o+"max_stored 0", "between 1 and 100000"),
			Entry("an override max_stored above 100000", override(config.LLMExtractionOverride{MaxStored: intp(100001)}), o+"max_stored", o+"max_stored 100001", "between 1 and 100000"),
			Entry("an override temperature above 2", override(config.LLMExtractionOverride{Temperature: fltp(2.5)}), o+"temperature", o+"temperature 2.5", "between 0 and 2"),
			Entry("an override NaN temperature", override(config.LLMExtractionOverride{Temperature: fltp(math.NaN())}), o+"temperature", o+"temperature NaN", "between 0 and 2"),
			Entry("an override timeout_retries above 3", override(config.LLMExtractionOverride{TimeoutRetries: intp(4)}), o+"timeout_retries", o+"timeout_retries 4", "between 0 and 3"),
			Entry("an override empty model", override(config.LLMExtractionOverride{Model: strp("")}), o+"model", o+"model \"\"", "must not be empty"),
			Entry("an invalid tenant ID key", func(c *config.LLMExtractionConfig) {
				c.TenantOverrides = map[string]config.LLMExtractionOverride{"INVALID": {}}
			}, g+"tenant_overrides.INVALID", "is not a valid tenant ID"),
		)

		It("reports a bad global value once, not again for every tenant that inherits it", func() {
			err := set(func(c *config.LLMExtractionConfig) {
				c.ChunkChars = 5
				c.TenantOverrides = map[string]config.LLMExtractionOverride{"a-corp": {}, "b-corp": {MaxChunks: intp(2)}}
			})
			expectOnlyFieldError(err, g+"chunk_chars")
		})

		It("accepts an in-range override", func() {
			Expect(set(override(config.LLMExtractionOverride{ChunkChars: intp(1000), MaxChunks: intp(200), Temperature: fltp(2)}))).To(Succeed())
		})
	})
})
