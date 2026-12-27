package config_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/complytime-labs/crosscodex/pkg/config"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
)

var _ = Describe("analysis.engine.retry_on_timeout", func() {
	It("defaults to false", func() {
		_, cfg, err := loadConfigFile("pipeline:\n  max_concurrent_jobs: 10\n")
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Analysis.Engine.RetryOnTimeout).To(BeFalse())
		Expect(cfg.Analysis.Engine.ForTenant("acme-corp")).To(Equal(config.EngineTenantConfig{RetryOnTimeout: false}))
	})

	It("lets a tenant override of true win over a global false", func() {
		_, cfg, err := loadConfigFile("analysis:\n  engine:\n    tenant_overrides:\n      acme-corp:\n        retry_on_timeout: true\n")
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Analysis.Engine.ForTenant("acme-corp")).To(Equal(config.EngineTenantConfig{RetryOnTimeout: true}))
	})

	It("lets a tenant override of false win over a global true", func() {
		yes, no := true, false
		e := config.EngineConfig{RetryOnTimeout: yes,
			TenantOverrides: map[string]config.EngineOverride{"acme-corp": {RetryOnTimeout: &no}}}
		Expect(e.ForTenant("acme-corp")).To(Equal(config.EngineTenantConfig{RetryOnTimeout: false}))
	})

	It("uses the global value for a tenant with no override", func() {
		yes := true
		e := config.EngineConfig{RetryOnTimeout: true,
			TenantOverrides: map[string]config.EngineOverride{"acme-corp": {}, "other": {RetryOnTimeout: &yes}}}
		Expect(e.ForTenant("acme-corp")).To(Equal(config.EngineTenantConfig{RetryOnTimeout: true}))
		Expect(e.ForTenant("unlisted")).To(Equal(config.EngineTenantConfig{RetryOnTimeout: true}))
	})

	DescribeTable("rejects an invalid override under its path, saying what is allowed",
		func(key, path string) {
			cfg := validConfig()
			cfg.Analysis.Engine.TenantOverrides = map[string]config.EngineOverride{key: {}}
			err := config.ExportValidateConfig(cfg)
			Expect(err).To(MatchError(config.ErrInvalidConfig))
			Expect(err).To(MatchError(ContainSubstring(tenant.IDRule)))
			expectOnlyFieldError(err, path)
		},
		Entry("a tenant key that is not a valid tenant ID", "Bad Tenant!", "analysis.engine.tenant_overrides.Bad Tenant!"),
	)

	It("rejects an unknown key under an engine override", func() {
		_, _, err := loadConfigFile("analysis:\n  engine:\n    tenant_overrides:\n      acme-corp:\n        retry_on_timout: true\n")
		Expect(err).To(MatchError(config.ErrInvalidConfig))
		Expect(err.Error()).To(ContainSubstring(`"analysis.engine.tenant_overrides.acme-corp.retry_on_timout"`))
	})

	It("rejects a global-only engine key under an engine override, naming it as not overridable", func() {
		_, _, err := loadConfigFile("analysis:\n  engine:\n    tenant_overrides:\n      acme-corp:\n        max_retries: 5\n")
		Expect(err).To(MatchError(config.ErrInvalidConfig))
		Expect(err.Error()).To(ContainSubstring(`"analysis.engine.tenant_overrides.acme-corp.max_retries"`))
	})
})

var _ = Describe("analysis.engine.max_truncated_rate", func() {
	It("defaults to 0.05", func() {
		_, cfg, err := loadConfigFile("pipeline:\n  max_concurrent_jobs: 10\n")
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Analysis.Engine.MaxTruncatedRate).To(Equal(0.05))
	})

	DescribeTable("loads a value in [0.0, 1.0]",
		func(value string, want float64) {
			_, cfg, err := loadConfigFile("analysis:\n  engine:\n    max_truncated_rate: " + value + "\n")
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Analysis.Engine.MaxTruncatedRate).To(Equal(want))
		},
		Entry("zero, which stops a stage on any truncated answer", "0", 0.0),
		Entry("a fraction", "0.2", 0.2),
		Entry("one", "1.0", 1.0),
	)

	DescribeTable("rejects a value outside [0.0, 1.0] under its path, saying what to set",
		func(rate float64, shown string) {
			cfg := validConfig()
			cfg.Analysis.Engine.MaxTruncatedRate = rate
			err := config.ExportValidateConfig(cfg)
			Expect(err).To(MatchError(config.ErrInvalidConfig))
			Expect(err).To(MatchError(ContainSubstring("analysis.engine.max_truncated_rate " + shown + " must be in range [0.0, 1.0]")))
			Expect(err).To(MatchError(ContainSubstring("such as 0.05, or 0 to stop the stage on any truncated answer")))
			expectOnlyFieldError(err, "analysis.engine.max_truncated_rate")
		},
		Entry("a negative rate", -0.1, "-0.1"),
		Entry("a rate above one", 1.5, "1.5"),
	)

	It("rejects it under an engine override, naming it as not overridable", func() {
		_, _, err := loadConfigFile("analysis:\n  engine:\n    tenant_overrides:\n      acme-corp:\n        max_truncated_rate: 0.5\n")
		Expect(err).To(MatchError(config.ErrInvalidConfig))
		Expect(err.Error()).To(ContainSubstring(`"analysis.engine.tenant_overrides.acme-corp.max_truncated_rate"`))
	})
})

var _ = Describe("analysis.engine.sequential_stages", func() {
	It("defaults to true", func() {
		_, cfg, err := loadConfigFile("pipeline:\n  max_concurrent_jobs: 10\n")
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Analysis.Engine.SequentialStages).To(BeTrue())
	})

	It("loads false, which runs a level's stages concurrently", func() {
		_, cfg, err := loadConfigFile("analysis:\n  engine:\n    sequential_stages: false\n")
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Analysis.Engine.SequentialStages).To(BeFalse())
	})

	It("rejects a value that is not a boolean, naming the setting", func() {
		_, _, err := loadConfigFile("analysis:\n  engine:\n    sequential_stages: sometimes\n")
		Expect(err).To(MatchError(config.ErrInvalidConfig))
		Expect(err.Error()).To(ContainSubstring("analysis.engine.sequential_stages"))
	})

	It("rejects it under an engine override, naming it as not overridable", func() {
		_, _, err := loadConfigFile("analysis:\n  engine:\n    tenant_overrides:\n      acme-corp:\n        sequential_stages: false\n")
		Expect(err).To(MatchError(config.ErrInvalidConfig))
		Expect(err.Error()).To(ContainSubstring(`"analysis.engine.tenant_overrides.acme-corp.sequential_stages"`))
	})
})
