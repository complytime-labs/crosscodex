package config_test

import (
	"context"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/complytime-labs/crosscodex/pkg/config"
)

var _ = Describe("ArtifactsConfig", func() {
	valid := func() config.ArtifactsConfig {
		return config.ArtifactsConfig{
			Enabled: true, Models: []string{"m1"}, SamplesPerModel: 1, SamplingTemperature: 0.3,
			MaxTokens: 1000, MaxTextChars: 1500, FuzzyThreshold: 0.6,
		}
	}

	It("accepts a complete enabled block", func() {
		c := valid()
		Expect(c.Validate()).To(Succeed())
	})

	It("skips every field when disabled", func() {
		Expect((&config.ArtifactsConfig{}).Validate()).To(Succeed())
	})

	DescribeTable("rejects an invalid field, naming it",
		func(mutate func(*config.ArtifactsConfig), field string) {
			c := valid()
			mutate(&c)
			err := c.Validate()
			Expect(err).To(MatchError(config.ErrInvalidConfig))
			Expect(err.Error()).To(ContainSubstring("analysis.artifacts." + field))
			Expect(err.Error()).To(MatchRegexp("must (be|not)"))
			expectOnlyFieldError(err, "analysis.artifacts."+field)
		},
		Entry("no models", func(c *config.ArtifactsConfig) { c.Models = nil }, "models"),
		Entry("zero samples", func(c *config.ArtifactsConfig) { c.SamplesPerModel = 0 }, "samples_per_model"),
		Entry("negative temperature", func(c *config.ArtifactsConfig) { c.SamplingTemperature = -0.1 }, "sampling_temperature"),
		Entry("temperature above 2", func(c *config.ArtifactsConfig) { c.SamplingTemperature = 2.1 }, "sampling_temperature"),
		Entry("zero max_tokens", func(c *config.ArtifactsConfig) { c.MaxTokens = 0 }, "max_tokens"),
		Entry("zero max_text_chars", func(c *config.ArtifactsConfig) { c.MaxTextChars = 0 }, "max_text_chars"),
		Entry("zero fuzzy_threshold", func(c *config.ArtifactsConfig) { c.FuzzyThreshold = 0 }, "fuzzy_threshold"),
		Entry("fuzzy_threshold above 1", func(c *config.ArtifactsConfig) { c.FuzzyThreshold = 1.01 }, "fuzzy_threshold"),
	)

	Describe("loading", func() {
		writeUserConfig := func(body string) {
			dir := GinkgoT().TempDir()
			GinkgoT().Setenv("XDG_CONFIG_HOME", dir)
			Expect(os.MkdirAll(filepath.Join(dir, "crosscodex"), 0o700)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(dir, "crosscodex", "config.yaml"), []byte(body), 0o600)).To(Succeed())
		}

		It("is disabled when not configured", func() {
			GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())
			cfg, err := config.NewLoader().Load(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Analysis.Artifacts.Enabled).To(BeFalse())
		})

		It("fills every other field from valid defaults once enabled", func() {
			writeUserConfig("analysis:\n  artifacts:\n    enabled: true\n")
			cfg, err := config.NewLoader().Load(context.Background())
			Expect(err).NotTo(HaveOccurred())
			want := valid()
			want.Models = []string{"panel-1", "panel-2", "panel-3"}
			Expect(cfg.Analysis.Artifacts).To(Equal(want))
		})

		It("loads overrides of the tuning fields", func() {
			writeUserConfig("analysis:\n  artifacts:\n    enabled: true\n    models: [m1, m2]\n" +
				"    samples_per_model: 3\n    sampling_temperature: 0.7\n    max_tokens: 2000\n" +
				"    max_text_chars: 4000\n    fuzzy_threshold: 0.8\n")
			cfg, err := config.NewLoader().Load(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Analysis.Artifacts).To(Equal(config.ArtifactsConfig{
				Enabled: true, Models: []string{"m1", "m2"}, SamplesPerModel: 3, SamplingTemperature: 0.7,
				MaxTokens: 2000, MaxTextChars: 4000, FuzzyThreshold: 0.8,
			}))
		})

		It("fails to load an enabled block whose models are emptied, naming only that field", func() {
			writeUserConfig("analysis:\n  artifacts:\n    enabled: true\n    models: []\n")
			_, err := config.NewLoader().Load(context.Background())
			Expect(err).To(MatchError(config.ErrInvalidConfig))
			Expect(err.Error()).To(ContainSubstring("analysis.artifacts.models"))
			Expect(err.Error()).NotTo(ContainSubstring("analysis.artifacts.max_tokens"))
		})

		It("fails to load an out-of-range override, naming it", func() {
			writeUserConfig("analysis:\n  artifacts:\n    enabled: true\n    models: [m1]\n    fuzzy_threshold: 1.5\n")
			_, err := config.NewLoader().Load(context.Background())
			Expect(err).To(MatchError(config.ErrInvalidConfig))
			Expect(err.Error()).To(ContainSubstring("analysis.artifacts.fuzzy_threshold"))
		})
	})
})
