package config_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/complytime-labs/crosscodex/pkg/config"
)

var _ = Describe("cli.health_timeout", func() {
	It("defaults to 5s, in the config and in its CLI view", func() {
		_, cfg, err := loadConfigFile("")
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.CLI.HealthTimeout).To(Equal(5 * time.Second))
		Expect(cfg.CLI.HealthTimeout).To(Equal(config.DefaultCLIHealthTimeout))
		Expect(cfg.CLIConfig().HealthTimeout).To(Equal(5 * time.Second))
	})

	It("accepts an override", func() {
		_, cfg, err := loadConfigFile("cli:\n  health_timeout: 20s\n")
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.CLI.HealthTimeout).To(Equal(20 * time.Second))
		Expect(cfg.CLIConfig().HealthTimeout).To(Equal(20 * time.Second))
	})

	DescribeTable("rejects a non-positive value, saying what to set",
		func(timeout time.Duration) {
			cfg := validConfig()
			cfg.CLI.HealthTimeout = timeout
			err := config.ExportValidateConfig(cfg)
			Expect(err).To(MatchError(config.ErrInvalidConfig))
			Expect(err).To(MatchError(ContainSubstring("positive duration such as 5s")))
			expectOnlyFieldError(err, "cli.health_timeout")
		},
		Entry("zero", time.Duration(0)),
		Entry("negative", -time.Second),
	)

	It("rejects 0s from a config file under its path", func() {
		_, _, err := loadConfigFile("cli:\n  health_timeout: 0s\n")
		Expect(err).To(MatchError(config.ErrInvalidConfig))
		Expect(err.Error()).To(ContainSubstring("cli.health_timeout"))
	})
})
