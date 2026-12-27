package config_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/complytime-labs/crosscodex/pkg/config"
)

var _ = Describe("Candidate Configuration", func() {
	It("has empty generators by default", func() {
		cfg := config.CandidateConfig{}
		Expect(cfg.Generators).To(BeEmpty())
	})

	Describe("CandidateGeneratorEntry", func() {
		It("stores all fields correctly", func() {
			entry := config.CandidateGeneratorEntry{
				Name:    "semantic",
				Enabled: true,
				Weight:  0.5,
				Config: map[string]interface{}{
					"top_k": 10,
				},
			}

			Expect(entry.Name).To(Equal("semantic"))
			Expect(entry.Enabled).To(BeTrue())
			Expect(entry.Weight).To(Equal(0.5))
			Expect(entry.Config["top_k"]).To(Equal(10))
		})
	})

	Describe("validation", func() {
		DescribeTable("min_embedding_coverage validation",
			func(coverage float64, shouldErr bool) {
				cfg := config.CandidateConfig{MinEmbeddingCoverage: coverage, EmbedModel: "m", MaxPerSource: 1}

				err := cfg.Validate()
				if shouldErr {
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring("min_embedding_coverage"))
				} else {
					Expect(err).NotTo(HaveOccurred())
				}
			},
			Entry("below range", -0.1, true),
			Entry("min valid", 0.0, false),
			Entry("mid valid", 0.8, false),
			Entry("max valid", 1.0, false),
			Entry("above range", 1.5, true),
		)

		It("requires a non-empty embed_model", func() {
			cfg := config.CandidateConfig{MinEmbeddingCoverage: 0.5, EmbedModel: "", MaxPerSource: 1}
			err := cfg.Validate()
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("embed_model"))
			Expect(errors.Is(err, config.ErrInvalidConfig)).To(BeTrue())
		})
	})
})

var _ = Describe("Requires Configuration", func() {
	Describe("structure", func() {
		It("stores all fields correctly", func() {
			cfg := config.RequiresConfig{
				Enabled:             true,
				Models:              []string{"model-a", "model-b"},
				SamplesPerModel:     3,
				AllowEvenSamples:    false,
				SamplingTemperature: 0.7,
				MaxTokens:           500,
				ConsensusThreshold:  0.6,
				MaxErrorRate:        0.2,
				MaxSourceChars:      2000,
				MaxTargetChars:      2000,
			}

			Expect(cfg.Enabled).To(BeTrue())
			Expect(cfg.SamplesPerModel).To(Equal(3))
			Expect(cfg.ConsensusThreshold).To(Equal(0.6))
		})
	})

	Describe("validation", func() {
		// validRequires returns a RequiresConfig that passes validation,
		// so individual tests can mutate only the field under test.
		validRequires := func() config.RequiresConfig {
			return config.RequiresConfig{
				Enabled:             true,
				Models:              []string{"model-a"},
				SamplesPerModel:     3,
				AllowEvenSamples:    false,
				ConsensusThreshold:  0.6,
				MaxErrorRate:        0.2,
				MaxSourceChars:      1000,
				MaxTargetChars:      1000,
				SamplingTemperature: 0.7,
				MaxTokens:           500,
			}
		}

		Context("sample count parity", func() {
			It("rejects even samples when AllowEvenSamples is false", func() {
				cfg := validRequires()
				cfg.SamplesPerModel = 4
				cfg.AllowEvenSamples = false

				err := cfg.Validate()
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("must be odd"))
			})

			It("accepts even samples when AllowEvenSamples is true", func() {
				cfg := validRequires()
				cfg.SamplesPerModel = 4
				cfg.AllowEvenSamples = true

				err := cfg.Validate()
				Expect(err).NotTo(HaveOccurred())
			})
		})

		DescribeTable("rejects numeric values outside their range",
			func(mutate func(*config.RequiresConfig), field, msg string) {
				cfg := validRequires()
				mutate(&cfg)

				err := cfg.Validate()
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring(field))
				Expect(err.Error()).To(ContainSubstring(msg))
				expectOnlyFieldError(err, field)
			},
			Entry("consensus threshold below range", func(c *config.RequiresConfig) { c.ConsensusThreshold = 0.4 }, "analysis.requires.consensus_threshold", "must be in range [0.5, 1.0]"),
			Entry("consensus threshold above range", func(c *config.RequiresConfig) { c.ConsensusThreshold = 1.1 }, "analysis.requires.consensus_threshold", "must be in range [0.5, 1.0]"),
			Entry("max error rate below range", func(c *config.RequiresConfig) { c.MaxErrorRate = -0.1 }, "analysis.requires.max_error_rate", "must be in range [0.0, 1.0]"),
			Entry("max error rate above range", func(c *config.RequiresConfig) { c.MaxErrorRate = 1.1 }, "analysis.requires.max_error_rate", "must be in range [0.0, 1.0]"),
			Entry("sampling temperature below range", func(c *config.RequiresConfig) { c.SamplingTemperature = -0.1 }, "analysis.requires.sampling_temperature", "must be in range [0.0, 2.0]"),
			Entry("sampling temperature above range", func(c *config.RequiresConfig) { c.SamplingTemperature = 2.1 }, "analysis.requires.sampling_temperature", "must be in range [0.0, 2.0]"),
		)

		DescribeTable("accepts numeric values at and inside range bounds",
			func(mutate func(*config.RequiresConfig)) {
				cfg := validRequires()
				mutate(&cfg)

				Expect(cfg.Validate()).To(Succeed())
			},
			Entry("consensus threshold min valid", func(c *config.RequiresConfig) { c.ConsensusThreshold = 0.5 }),
			Entry("consensus threshold mid valid", func(c *config.RequiresConfig) { c.ConsensusThreshold = 0.7 }),
			Entry("consensus threshold max valid", func(c *config.RequiresConfig) { c.ConsensusThreshold = 1.0 }),
			Entry("max error rate min valid", func(c *config.RequiresConfig) { c.MaxErrorRate = 0.0 }),
			Entry("max error rate mid valid", func(c *config.RequiresConfig) { c.MaxErrorRate = 0.5 }),
			Entry("max error rate max valid", func(c *config.RequiresConfig) { c.MaxErrorRate = 1.0 }),
			Entry("sampling temperature min valid", func(c *config.RequiresConfig) { c.SamplingTemperature = 0.0 }),
			Entry("sampling temperature mid valid", func(c *config.RequiresConfig) { c.SamplingTemperature = 1.0 }),
			Entry("sampling temperature max valid", func(c *config.RequiresConfig) { c.SamplingTemperature = 2.0 }),
		)

		DescribeTable("required fields when enabled",
			func(mutate func(*config.RequiresConfig), field, msg string) {
				cfg := validRequires()
				mutate(&cfg)

				err := cfg.Validate()
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring(field))
				Expect(err.Error()).To(ContainSubstring(msg))
			},
			Entry("empty models", func(c *config.RequiresConfig) { c.Models = []string{} }, "analysis.requires.models", "must not be empty"),
			Entry("zero samples per model", func(c *config.RequiresConfig) { c.SamplesPerModel = 0 }, "analysis.requires.samples_per_model", "must be positive"),
			Entry("zero max tokens", func(c *config.RequiresConfig) { c.MaxTokens = 0 }, "analysis.requires.max_tokens", "must be positive"),
			Entry("zero max source chars", func(c *config.RequiresConfig) { c.MaxSourceChars = 0 }, "analysis.requires.max_source_chars", "must be positive"),
			Entry("zero max target chars", func(c *config.RequiresConfig) { c.MaxTargetChars = 0 }, "analysis.requires.max_target_chars", "must be positive"),
		)

		It("skips validation when disabled", func() {
			cfg := config.RequiresConfig{
				Enabled:            false,
				Models:             []string{},
				SamplesPerModel:    0,
				ConsensusThreshold: 2.0,
				MaxErrorRate:       -1.0,
			}

			err := cfg.Validate()
			Expect(err).NotTo(HaveOccurred())
		})
	})
})

var _ = Describe("deploy/config.yaml pair analyzers", func() {
	// Agreement is meaningful when the samples come from different models, so
	// the shipped config asks each of the three panel aliases once for the
	// relationship and requires panels. The critique is a second pass by one
	// critic whose rejection drops the verdict.
	It("asks the three panel aliases once each for relationship and requires, and the critic once for critique", func() {
		GinkgoT().Setenv("CROSSCODEX_LLM_DEFAULT_MODEL", "default")
		GinkgoT().Setenv("CROSSCODEX_LLM_EMBEDDING_MODEL", "embed")

		cfg, err := config.NewLoader().Load(context.Background(),
			config.WithConfigPath(filepath.Join(repoRoot, "deploy", "config.yaml")))
		Expect(err).NotTo(HaveOccurred())
		panel := []string{"panel-1", "panel-2", "panel-3"}
		Expect(cfg.Analysis.Relationship.Models).To(Equal(panel))
		Expect(cfg.Analysis.Requires.Models).To(Equal(panel))
		Expect(cfg.Analysis.Critique.Models).To(Equal([]string{"critic"}))
		Expect(cfg.Analysis.Relationship.SamplesPerModel).To(Equal(1))
		Expect(cfg.Analysis.Requires.SamplesPerModel).To(Equal(1))
		Expect(cfg.Analysis.Critique.SamplesPerModel).To(Equal(1))
		Expect(cfg.Analysis.Critique.Enabled).To(BeTrue())
		Expect(cfg.Analysis.Critique.AllowSharedPanelModels).To(BeTrue())
		Expect(cfg.Analysis.Critique.Veto).To(BeTrue())
		Expect(cfg.Analysis.Relationship.AllowSharedPanelModels).To(BeFalse())
		Expect(cfg.Analysis.Requires.AllowSharedPanelModels).To(BeFalse())
	})

	// Reasoning models (gpt-oss at reasoning_effort low) spend completion
	// tokens before answering; the compiled 300 truncated a third of them,
	// and one requires call in the #260 crosswalk eval used all of 1024. A
	// model whose reasoning cannot be turned off used all of 2048 on one.
	// The critic reasons before its verdict, so the critique gets twice that.
	It("gives the relationship and requires panels a 4096-token answer budget and the critique critic 8192", func() {
		GinkgoT().Setenv("CROSSCODEX_LLM_DEFAULT_MODEL", "default")
		GinkgoT().Setenv("CROSSCODEX_LLM_EMBEDDING_MODEL", "embed")

		cfg, err := config.NewLoader().Load(context.Background(),
			config.WithConfigPath(filepath.Join(repoRoot, "deploy", "config.yaml")))
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Analysis.Relationship.MaxTokens).To(Equal(4096))
		Expect(cfg.Analysis.Requires.MaxTokens).To(Equal(4096))
		Expect(cfg.Analysis.Critique.MaxTokens).To(Equal(8192))
	})

	// gateway_mode turns the client's retries off, so a call that outlasts
	// llm.timeout fails its task: the timeout has to cover a reasoning model
	// using the whole critique budget, and the probe timeout a cold model
	// load. A call must also end within analysis.engine.task_timeout, or the
	// stage re-sends every pending task as lost.
	It("gives one LLM call 600 seconds within the engine's idle and success timeouts, and the model probe 180", func() {
		GinkgoT().Setenv("CROSSCODEX_LLM_DEFAULT_MODEL", "default")
		GinkgoT().Setenv("CROSSCODEX_LLM_EMBEDDING_MODEL", "embed")

		cfg, err := config.NewLoader().Load(context.Background(),
			config.WithConfigPath(filepath.Join(repoRoot, "deploy", "config.yaml")))
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.LLM.Timeout).To(Equal(600))
		Expect(cfg.LLM.ProbeTimeout).To(Equal(180))
		Expect(cfg.Analysis.Engine.TaskTimeout).To(BeNumerically(">", time.Duration(cfg.LLM.Timeout)*time.Second))
		Expect(cfg.Analysis.Engine.SuccessTimeout).To(BeNumerically(">", cfg.Analysis.Engine.TaskTimeout))
	})
})

var _ = Describe("compiled consensus thresholds", func() {
	// The consensus check is votes/total >= threshold, and 2/3 is 0.666...,
	// so a threshold of 0.67 would make a three-sample panel unanimous-only.
	It("let a two-of-three majority decide a requires or adjudication panel", func() {
		GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())

		cfg, err := config.NewLoader().Load(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(2.0 / 3).To(BeNumerically(">=", cfg.Analysis.Requires.ConsensusThreshold))
		Expect(2.0 / 3).To(BeNumerically(">=", cfg.Analysis.ArtifactAdjudication.ConsensusThreshold))
	})
})

var _ = Describe("deploy/ daemon drop-ins", func() {
	// loadDeploy loads deploy/config.yaml as the user config with the named
	// deploy/ files as conf.d drop-ins, as the compose overlays mount them.
	loadDeploy := func(dropIns ...string) *config.Config {
		GinkgoT().Setenv("CROSSCODEX_LLM_DEFAULT_MODEL", "default")
		GinkgoT().Setenv("CROSSCODEX_LLM_EMBEDDING_MODEL", "embed")
		home := GinkgoT().TempDir()
		GinkgoT().Setenv("XDG_CONFIG_HOME", home)
		confD := filepath.Join(home, "crosscodex", "conf.d")
		Expect(os.MkdirAll(confD, 0o755)).To(Succeed())
		base, err := os.ReadFile(filepath.Join(repoRoot, "deploy", "config.yaml"))
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(home, "crosscodex", "config.yaml"), base, 0o644)).To(Succeed())
		for _, name := range dropIns {
			data, err := os.ReadFile(filepath.Join(repoRoot, "deploy", name))
			Expect(err).NotTo(HaveOccurred())
			Expect(os.WriteFile(filepath.Join(confD, name), data, 0o644)).To(Succeed())
		}
		cfg, err := config.NewLoader().Load(context.Background())
		Expect(err).NotTo(HaveOccurred())
		return cfg
	}

	It("local.config.yaml keeps config.yaml's admin mapping first and adds only the reviewer OU mapping", func() {
		base := loadDeploy()
		Expect(base.Auth.X509Mappings).To(HaveLen(1))

		local := loadDeploy("local.config.yaml")

		Expect(local.Auth.X509Mappings).To(Equal([]config.X509MappingConfig{
			base.Auth.X509Mappings[0],
			{Match: config.X509MatchConfig{Organization: "CrossCodex", OrgUnit: "reviewer"}, Roles: []string{"reviewer"}},
		}))
	})

	It("retention.config.yaml enables only the local archive the overlay mounts", func() {
		base := loadDeploy()

		cfg := loadDeploy("retention.config.yaml")

		Expect(cfg.Retention.Archive.Backend).To(Equal("local"))
		Expect(cfg.Retention.Archive.Local.Path).To(Equal("/var/lib/crosscodex/archive"))
		Expect(cfg.Retention.Defaults).To(Equal(base.Retention.Defaults))
		Expect(cfg.Retention.ScanSchedule).To(BeEmpty())
	})
})
