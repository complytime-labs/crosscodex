package config_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gopkg.in/yaml.v3"

	"github.com/complytime-labs/crosscodex/internal/testspecs"
	"github.com/complytime-labs/crosscodex/pkg/config"
)

func TestConfigBDD(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Configuration System BDD Suite")
}

// Redirect slog output to GinkgoWriter so log noise only appears on failure.
var _ = BeforeSuite(func() { DeferCleanup(testspecs.RedirectLogsToGinkgo()) })

// writeTestFile is a helper that creates parent directories and writes content.
func writeTestFile(path, content string) {
	ExpectWithOffset(1, os.MkdirAll(filepath.Dir(path), 0o755)).To(Succeed())
	ExpectWithOffset(1, os.WriteFile(path, []byte(content), 0o644)).To(Succeed())
}

var _ = Describe("Configuration System", Ordered, func() {

	BeforeAll(func() {
		testspecs.LogTestProgress("Starting Configuration System BDD test suite")
	})

	AfterAll(func() {
		testspecs.LogTestProgress("Configuration System BDD test suite completed")
	})

	// =================================================================
	// LEVEL 1: BEHAVIORAL SPECIFICATIONS
	// These specs test the "why" - what business behaviors the configuration system supports
	// =================================================================

	Describe("Configuration Loading Behaviors", func() {
		Context("when users need predictable configuration precedence", func() {
			It("prioritizes overrides above all other configuration sources", func() {
				tmpHome := GinkgoT().TempDir()
				projectDir := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)
				GinkgoT().Setenv("CROSSCODEX_LLM_GATEWAY_URL", "https://env:9000")

				testspecs.AssertNoError(os.MkdirAll(filepath.Join(tmpHome, "crosscodex"), 0o755))
				userConfigData := []byte("llm:\n  gateway_url: \"https://user:4000\"\n  timeout: 60\n")
				userConfigPath := filepath.Join(tmpHome, "crosscodex", "config.yaml")
				testspecs.AssertNoError(os.WriteFile(userConfigPath, userConfigData, 0o644))

				testspecs.AssertNoError(os.MkdirAll(filepath.Join(projectDir, ".crosscodex"), 0o755))
				projectConfigData := []byte("llm:\n  gateway_url: \"https://project:7000\"\n")
				projectConfigPath := filepath.Join(projectDir, ".crosscodex", "config.yaml")
				testspecs.AssertNoError(os.WriteFile(projectConfigPath, projectConfigData, 0o644))

				loader := config.NewLoader()
				cfg, err := loader.Load(context.Background(),
					config.WithProjectDir(projectDir),
					config.WithOverrides(map[string]string{
						"llm.gateway_url": "https://cli:1111",
					}),
				)
				testspecs.AssertNoError(err)

				Expect(cfg.LLM.GatewayURL).To(Equal("https://cli:1111"))
			})

			It("allows environment variables to override config files", func() {
				tmpHome := GinkgoT().TempDir()
				projectDir := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)
				GinkgoT().Setenv("CROSSCODEX_LLM_GATEWAY_URL", "https://env:9000")

				testspecs.AssertNoError(os.MkdirAll(filepath.Join(tmpHome, "crosscodex"), 0o755))
				userConfigData := []byte("llm:\n  gateway_url: \"https://user:4000\"\n  timeout: 60\n")
				userConfigPath := filepath.Join(tmpHome, "crosscodex", "config.yaml")
				testspecs.AssertNoError(os.WriteFile(userConfigPath, userConfigData, 0o644))

				testspecs.AssertNoError(os.MkdirAll(filepath.Join(projectDir, ".crosscodex"), 0o755))
				projectConfigData := []byte("llm:\n  gateway_url: \"https://project:7000\"\n  timeout: 45\n")
				projectConfigPath := filepath.Join(projectDir, ".crosscodex", "config.yaml")
				testspecs.AssertNoError(os.WriteFile(projectConfigPath, projectConfigData, 0o644))

				loader := config.NewLoader()
				cfg, err := loader.Load(context.Background(),
					config.WithProjectDir(projectDir),
				)
				testspecs.AssertNoError(err)

				Expect(cfg.LLM.GatewayURL).To(Equal("https://env:9000"))
				Expect(cfg.LLM.Timeout).To(Equal(45))
			})

			It("supports project-specific overrides for team workflows", func() {
				tmpHome := GinkgoT().TempDir()
				projectDir := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

				testspecs.AssertNoError(os.MkdirAll(filepath.Join(tmpHome, "crosscodex"), 0o755))
				userConfigData := []byte("llm:\n  gateway_url: \"https://user:4000\"\n  timeout: 60\n")
				testspecs.AssertNoError(os.WriteFile(filepath.Join(tmpHome, "crosscodex", "config.yaml"), userConfigData, 0o644))

				testspecs.AssertNoError(os.MkdirAll(filepath.Join(projectDir, ".crosscodex"), 0o755))
				projectConfigData := []byte("llm:\n  gateway_url: \"https://project:7000\"\n")
				testspecs.AssertNoError(os.WriteFile(filepath.Join(projectDir, ".crosscodex", "config.yaml"), projectConfigData, 0o644))

				loader := config.NewLoader()
				cfg, err := loader.Load(context.Background(), config.WithProjectDir(projectDir))
				testspecs.AssertNoError(err)

				Expect(cfg.LLM.GatewayURL).To(Equal("https://project:7000"))
				Expect(cfg.LLM.Timeout).To(Equal(60))
			})

			It("respects user configuration over system defaults", func() {
				tmpHome := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

				testspecs.AssertNoError(os.MkdirAll(filepath.Join(tmpHome, "crosscodex"), 0o755))
				userConfigData := []byte("llm:\n  gateway_url: \"https://user:4000\"\n  timeout: 60\n")
				testspecs.AssertNoError(os.WriteFile(filepath.Join(tmpHome, "crosscodex", "config.yaml"), userConfigData, 0o644))

				loader := config.NewLoader()
				cfg, err := loader.Load(context.Background())
				testspecs.AssertNoError(err)

				Expect(cfg.LLM.GatewayURL).To(Equal("https://user:4000"))
				Expect(cfg.LLM.Timeout).To(Equal(60))
				Expect(cfg.Storage.Objects.Backend).To(Equal("local"))
			})

			It("gracefully falls back to sensible defaults", func() {
				tmpHome := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

				loader := config.NewLoader()
				cfg, err := loader.Load(context.Background())
				testspecs.AssertNoError(err)

				Expect(cfg.LLM.Timeout).To(Equal(30))
				Expect(cfg.Storage.Objects.Backend).To(Equal("local"))
				Expect(cfg.TLS.Mode).To(Equal("off"))
				Expect(cfg.Database.SSLMode).To(Equal("prefer"))
				Expect(cfg.Logging.Level).To(Equal("warn"))
				Expect(cfg.Logging.Format).To(Equal("text"))
			})
		})

		Context("when users need flexible configuration organization", func() {
			It("supports configuration profiles for different environments", func() {
				tmpHome := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

				testspecs.AssertNoError(os.MkdirAll(filepath.Join(tmpHome, "crosscodex", "profiles"), 0o755))
				profileData := []byte("server:\n  workers: 2\nllm:\n  gateway_url: \"https://local:4000\"\n")
				testspecs.AssertNoError(os.WriteFile(filepath.Join(tmpHome, "crosscodex", "profiles", "local.yaml"), profileData, 0o644))

				loader := config.NewLoader()
				cfg, err := loader.Load(context.Background(), config.WithProfile("local"))
				testspecs.AssertNoError(err)

				Expect(cfg.Server.Workers).To(Equal(2))
				Expect(cfg.LLM.GatewayURL).To(Equal("https://local:4000"))
			})

			It("enables drop-in configuration modules for team sharing", func() {
				tmpHome := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

				userDir := filepath.Join(tmpHome, "crosscodex")
				testspecs.AssertNoError(os.MkdirAll(userDir, 0o755))
				userConfigData := []byte("llm:\n  gateway_url: \"https://user:4000\"\n  timeout: 60\n")
				testspecs.AssertNoError(os.WriteFile(filepath.Join(userDir, "config.yaml"), userConfigData, 0o644))

				testspecs.AssertNoError(os.MkdirAll(filepath.Join(userDir, "conf.d"), 0o755))
				dropinData := []byte("llm:\n  gateway_url: \"https://dropin:5000\"\n")
				testspecs.AssertNoError(os.WriteFile(filepath.Join(userDir, "conf.d", "10-override.yaml"), dropinData, 0o644))

				loader := config.NewLoader()
				cfg, err := loader.Load(context.Background())
				testspecs.AssertNoError(err)

				Expect(cfg.LLM.GatewayURL).To(Equal("https://dropin:5000"))
				Expect(cfg.LLM.Timeout).To(Equal(60))
			})

			It("handles per-service TLS configuration for security requirements", func() {
				tmpHome := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

				userDir := filepath.Join(tmpHome, "crosscodex")
				testspecs.AssertNoError(os.MkdirAll(userDir, 0o755))

				configData := []byte("tls:\n  mode: server-only\n  ca: /etc/ca.crt\n  cert: /etc/server.crt\n  key: /etc/server.key\n  targets:\n    ingestion:\n      mode: mutual\n")
				testspecs.AssertNoError(os.WriteFile(filepath.Join(userDir, "config.yaml"), configData, 0o644))

				loader := config.NewLoader()
				cfg, err := loader.Load(context.Background())
				testspecs.AssertNoError(err)

				Expect(cfg.TLS.Mode).To(Equal("server-only"))
				Expect(cfg.TLS.CA).To(Equal("/etc/ca.crt"))
				Expect(cfg.TLS.Cert).To(Equal("/etc/server.crt"))
				Expect(cfg.TLS.Key).To(Equal("/etc/server.key"))

				Expect(cfg.TLS.Targets).To(HaveKey("ingestion"))
				ingestion := cfg.TLS.Targets["ingestion"]
				Expect(ingestion.Mode).To(Equal("mutual"))
			})

			It("supports single-file configuration for simple deployments", func() {
				tmpHome := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

				testspecs.AssertNoError(os.MkdirAll(filepath.Join(tmpHome, "crosscodex"), 0o755))
				userConfigData := []byte("llm:\n  gateway_url: \"https://user-should-be-skipped:4000\"\n")
				testspecs.AssertNoError(os.WriteFile(filepath.Join(tmpHome, "crosscodex", "config.yaml"), userConfigData, 0o644))

				singleDir := GinkgoT().TempDir()
				singleFile := filepath.Join(singleDir, "custom.yaml")
				singleConfigData := []byte("llm:\n  gateway_url: \"https://custom:8000\"\n")
				testspecs.AssertNoError(os.WriteFile(singleFile, singleConfigData, 0o644))

				loader := config.NewLoader()
				cfg, err := loader.Load(context.Background(), config.WithConfigPath(singleFile))
				testspecs.AssertNoError(err)

				Expect(cfg.LLM.GatewayURL).To(Equal("https://custom:8000"))
			})
		})

		Context("when configuration errors occur", func() {
			It("provides actionable feedback for missing required configuration", func() {
				tmpHome := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

				loader := config.NewLoader()
				_, err := loader.Load(context.Background(), config.WithProfile("nonexistent"))
				Expect(err).To(HaveOccurred())
				Expect(errors.Is(err, config.ErrProfileNotFound)).To(BeTrue())
				Expect(err.Error()).To(ContainSubstring("nonexistent"))
			})

			It("identifies the source file of configuration validation errors", func() {
				tmpHome := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

				badFile := filepath.Join(tmpHome, "crosscodex", "conf.d", "99-bad.yaml")
				testspecs.AssertNoError(os.MkdirAll(filepath.Dir(badFile), 0o755))
				testspecs.AssertNoError(os.WriteFile(badFile, []byte("tls:\n  mode: \"invalid-mode\"\n"), 0o644))

				loader := config.NewLoader()
				_, err := loader.Load(context.Background())
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("99-bad.yaml"))
				Expect(err.Error()).To(ContainSubstring("invalid-mode"))
			})

			It("prevents system startup with invalid security configuration", func() {
				tmpHome := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

				testspecs.AssertNoError(os.MkdirAll(filepath.Join(tmpHome, "crosscodex"), 0o755))
				testspecs.AssertNoError(os.WriteFile(
					filepath.Join(tmpHome, "crosscodex", "config.yaml"),
					[]byte("tls:\n  mode: \"bogus\"\n"), 0o644))

				loader := config.NewLoader()
				_, err := loader.Load(context.Background())
				Expect(err).To(HaveOccurred())
				Expect(errors.Is(err, config.ErrInvalidConfig)).To(BeTrue())
			})

			It("rejects malformed configuration files with helpful diagnostics", func() {
				tmpHome := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

				testspecs.AssertNoError(os.MkdirAll(filepath.Join(tmpHome, "crosscodex"), 0o755))
				testspecs.AssertNoError(os.WriteFile(
					filepath.Join(tmpHome, "crosscodex", "config.yaml"),
					[]byte(":\n  - :\n  broken: [yaml\n"), 0o644))

				loader := config.NewLoader()
				_, err := loader.Load(context.Background())
				Expect(err).To(HaveOccurred())
				Expect(errors.Is(err, config.ErrLoadFailed)).To(BeTrue())
			})
		})
	})

	Describe("Configuration Validation Behaviors", func() {
		Context("when enforcing system boundaries", func() {
			It("validates TLS configuration completeness for security compliance", func() {
				tmpHome := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

				userDir := filepath.Join(tmpHome, "crosscodex")
				testspecs.AssertNoError(os.MkdirAll(userDir, 0o755))

				badConfig := []byte("tls:\n  mode: mutual\n  ca: /etc/ca.crt\nstorage:\n  objects:\n    backend: local\nlogging:\n  level: info\n  format: text\n")
				testspecs.AssertNoError(os.WriteFile(filepath.Join(userDir, "config.yaml"), badConfig, 0o644))

				loader := config.NewLoader()
				_, err := loader.Load(context.Background())
				Expect(err).To(HaveOccurred())
				Expect(errors.Is(err, config.ErrInvalidConfig)).To(BeTrue())

				goodConfig := []byte("tls:\n  mode: mutual\n  ca: /etc/ca.crt\n  cert: /etc/server.crt\n  key: /etc/server.key\nstorage:\n  objects:\n    backend: local\nlogging:\n  level: info\n  format: text\n")
				testspecs.AssertNoError(os.WriteFile(filepath.Join(userDir, "config.yaml"), goodConfig, 0o644))

				loader = config.NewLoader()
				_, err = loader.Load(context.Background())
				Expect(err).NotTo(HaveOccurred())
			})

			It("restricts storage backends to supported implementations", func() {
				tmpHome := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

				userDir := filepath.Join(tmpHome, "crosscodex")
				testspecs.AssertNoError(os.MkdirAll(userDir, 0o755))

				badConfig := []byte("storage:\n  objects:\n    backend: azure\ntls:\n  mode: \"off\"\nlogging:\n  level: info\n  format: text\n")
				testspecs.AssertNoError(os.WriteFile(filepath.Join(userDir, "config.yaml"), badConfig, 0o644))

				loader := config.NewLoader()
				_, err := loader.Load(context.Background())
				Expect(err).To(HaveOccurred())
				Expect(errors.Is(err, config.ErrInvalidConfig)).To(BeTrue())

				goodConfig := []byte("storage:\n  objects:\n    backend: local\ntls:\n  mode: \"off\"\nlogging:\n  level: info\n  format: text\n")
				testspecs.AssertNoError(os.WriteFile(filepath.Join(userDir, "config.yaml"), goodConfig, 0o644))

				loader = config.NewLoader()
				_, err = loader.Load(context.Background())
				Expect(err).NotTo(HaveOccurred())
			})

			It("enforces logging configuration for audit requirements", func() {
				tmpHome := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

				userDir := filepath.Join(tmpHome, "crosscodex")
				testspecs.AssertNoError(os.MkdirAll(userDir, 0o755))

				badLevelConfig := []byte("logging:\n  level: verbose\n  format: text\ntls:\n  mode: \"off\"\nstorage:\n  objects:\n    backend: local\n")
				testspecs.AssertNoError(os.WriteFile(filepath.Join(userDir, "config.yaml"), badLevelConfig, 0o644))

				loader := config.NewLoader()
				_, err := loader.Load(context.Background())
				Expect(err).To(HaveOccurred())
				Expect(errors.Is(err, config.ErrInvalidConfig)).To(BeTrue())

				badFormatConfig := []byte("logging:\n  level: info\n  format: yaml\ntls:\n  mode: \"off\"\nstorage:\n  objects:\n    backend: local\n")
				testspecs.AssertNoError(os.WriteFile(filepath.Join(userDir, "config.yaml"), badFormatConfig, 0o644))

				loader = config.NewLoader()
				_, err = loader.Load(context.Background())
				Expect(err).To(HaveOccurred())
				Expect(errors.Is(err, config.ErrInvalidConfig)).To(BeTrue())
			})

			It("prevents profile path traversal attacks", func() {
				tmpHome := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

				loader := config.NewLoader()
				_, err := loader.Load(context.Background(), config.WithProfile("../../etc/passwd"))
				Expect(err).To(HaveOccurred())
				Expect(errors.Is(err, config.ErrInvalidConfig)).To(BeTrue())
			})
		})
	})

	// =================================================================
	// LEVEL 2: INTERFACE COMPLIANCE SPECIFICATIONS
	// =================================================================

	Describe("Configuration Interface Compliance", func() {
		configAdapter := NewConfigAdapter()

		Context("as a configurable component", testspecs.ConfigurationComplianceBehavior(configAdapter))
	})

	// =================================================================
	// LEVEL 3: TECHNICAL EDGE CASES AND INTEGRATION SCENARIOS
	// =================================================================

	Describe("Configuration Loading Edge Cases", func() {
		Context("when testing complete precedence resolution", func() {
			It("applies the full precedence stack correctly", func() {
				tmpHome := GinkgoT().TempDir()
				projectDir := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)
				GinkgoT().Setenv("CROSSCODEX_LOGLEVEL", "debug")

				userDir := filepath.Join(tmpHome, "crosscodex")

				testspecs.AssertNoError(os.MkdirAll(userDir, 0o755))
				userConfigData := []byte("llm:\n  gateway_url: \"https://user:4000\"\n  timeout: 60\nlogging:\n  level: warn\n")
				testspecs.AssertNoError(os.WriteFile(filepath.Join(userDir, "config.yaml"), userConfigData, 0o644))

				testspecs.AssertNoError(os.MkdirAll(filepath.Join(userDir, "conf.d"), 0o755))
				dropinData := []byte("llm:\n  timeout: 45\n")
				testspecs.AssertNoError(os.WriteFile(filepath.Join(userDir, "conf.d", "10-team.yaml"), dropinData, 0o644))

				testspecs.AssertNoError(os.MkdirAll(filepath.Join(userDir, "profiles"), 0o755))
				profileData := []byte("server:\n  workers: 1\n")
				testspecs.AssertNoError(os.WriteFile(filepath.Join(userDir, "profiles", "local.yaml"), profileData, 0o644))

				testspecs.AssertNoError(os.MkdirAll(filepath.Join(projectDir, ".crosscodex"), 0o755))
				projectConfigData := []byte("llm:\n  gateway_url: \"https://project:7000\"\n")
				testspecs.AssertNoError(os.WriteFile(filepath.Join(projectDir, ".crosscodex", "config.yaml"), projectConfigData, 0o644))

				loader := config.NewLoader()
				cfg, err := loader.Load(context.Background(),
					config.WithProfile("local"),
					config.WithProjectDir(projectDir),
					config.WithOverrides(map[string]string{
						"nats.url": "nats://flag:4222",
					}),
				)
				testspecs.AssertNoError(err)

				Expect(cfg.LLM.GatewayURL).To(Equal("https://project:7000"))
				Expect(cfg.LLM.Timeout).To(Equal(45))
				Expect(cfg.Server.Workers).To(Equal(1))
				Expect(cfg.Logging.Level).To(Equal("debug"))
				Expect(cfg.NATS.URL).To(Equal("nats://flag:4222"))
				Expect(cfg.TLS.Mode).To(Equal("off"))
			})

			It("maps CROSSCODEX_LOGLEVEL to logging.level", func() {
				tmpHome := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)
				GinkgoT().Setenv("CROSSCODEX_LOGLEVEL", "debug")

				loader := config.NewLoader()
				cfg, err := loader.Load(context.Background())
				testspecs.AssertNoError(err)

				Expect(cfg.Logging.Level).To(Equal("debug"))
			})

			It("rejects an invalid CROSSCODEX_LOGLEVEL value", func() {
				tmpHome := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)
				GinkgoT().Setenv("CROSSCODEX_LOGLEVEL", "verbose")

				loader := config.NewLoader()
				_, err := loader.Load(context.Background())
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("CROSSCODEX_LOGLEVEL"))
				Expect(err.Error()).To(ContainSubstring("logging.level"))
				Expect(err.Error()).To(ContainSubstring("verbose"))
			})

			It("handles malformed YAML in drop-in files", func() {
				tmpHome := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

				userDir := filepath.Join(tmpHome, "crosscodex")
				goodPath := filepath.Join(userDir, "conf.d", "10-good.yaml")
				testspecs.AssertNoError(os.MkdirAll(filepath.Dir(goodPath), 0o755))
				testspecs.AssertNoError(os.WriteFile(goodPath, []byte("llm:\n  timeout: 60\n"), 0o644))

				badPath := filepath.Join(userDir, "conf.d", "20-bad.yaml")
				testspecs.AssertNoError(os.WriteFile(badPath, []byte("not: [valid: yaml\n"), 0o644))

				loader := config.NewLoader()
				_, err := loader.Load(context.Background())
				Expect(err).To(HaveOccurred())
				Expect(errors.Is(err, config.ErrLoadFailed)).To(BeTrue())
			})

			It("manages TLS per-target merging with global configuration", func() {
				tmpHome := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

				userDir := filepath.Join(tmpHome, "crosscodex")
				testspecs.AssertNoError(os.MkdirAll(userDir, 0o755))

				baseConfigData := []byte(`tls:
  mode: server-only
  ca: /etc/ca.crt
  cert: /etc/server.crt
  key: /etc/server.key
  targets:
    ingestion:
      mode: mutual
`)
				testspecs.AssertNoError(os.WriteFile(filepath.Join(userDir, "config.yaml"), baseConfigData, 0o644))

				testspecs.AssertNoError(os.MkdirAll(filepath.Join(userDir, "conf.d"), 0o755))
				dropinConfigData := []byte(`tls:
  targets:
    ingestion:
      cert: /etc/ingestion.crt
      key: /etc/ingestion.key
    catalog:
      mode: mutual
      cert: /etc/catalog.crt
      key: /etc/catalog.key
`)
				testspecs.AssertNoError(os.WriteFile(filepath.Join(userDir, "conf.d", "10-tls.yaml"), dropinConfigData, 0o644))

				loader := config.NewLoader()
				cfg, err := loader.Load(context.Background())
				testspecs.AssertNoError(err)

				Expect(cfg.TLS.Mode).To(Equal("server-only"))
				Expect(cfg.TLS.CA).To(Equal("/etc/ca.crt"))

				Expect(cfg.TLS.Targets).To(HaveKey("ingestion"))
				ingestion := cfg.TLS.Targets["ingestion"]
				Expect(ingestion.Mode).To(Equal("mutual"))
				Expect(ingestion.Cert).To(Equal("/etc/ingestion.crt"))
				Expect(ingestion.Key).To(Equal("/etc/ingestion.key"))

				Expect(cfg.TLS.Targets).To(HaveKey("catalog"))
				catalog := cfg.TLS.Targets["catalog"]
				Expect(catalog.Mode).To(Equal("mutual"))
			})
		})

		Context("when testing validation edge cases", func() {
			It("reports every validation error, each with its path and source", func() {
				tmpHome := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

				userDir := filepath.Join(tmpHome, "crosscodex")
				testspecs.AssertNoError(os.MkdirAll(userDir, 0o755))

				badConfigData := []byte(`tls:
  mode: "bogus"
storage:
  objects:
    backend: "azure"
logging:
  level: "verbose"
  format: "yaml"
`)
				testspecs.AssertNoError(os.WriteFile(filepath.Join(userDir, "config.yaml"), badConfigData, 0o644))

				loader := config.NewLoader()
				_, err := loader.Load(context.Background())

				Expect(err).To(MatchError(config.ErrInvalidConfig))
				var paths []string
				for _, fe := range config.FieldErrors(err) {
					paths = append(paths, fe.Path)
					Expect(fe.Error()).To(ContainSubstring("(set in " + filepath.Join(userDir, "config.yaml") + ")"))
				}
				Expect(paths).To(ConsistOf("tls.mode", "storage.objects.backend", "logging.level", "logging.format"))
				Expect(config.FieldErrorsComplete(err)).To(BeTrue())
			})

			It("validates all TLS mode configurations comprehensively", func() {
				// Case 1: mutual TLS with missing cert and key
				tmpHome := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

				userDir := filepath.Join(tmpHome, "crosscodex")
				testspecs.AssertNoError(os.MkdirAll(userDir, 0o755))
				mutualNoCertKey := []byte("tls:\n  mode: mutual\n  ca: /etc/ca.crt\n")
				testspecs.AssertNoError(os.WriteFile(filepath.Join(userDir, "config.yaml"), mutualNoCertKey, 0o644))

				loader := config.NewLoader()
				_, err := loader.Load(context.Background())
				Expect(err).To(HaveOccurred())
				Expect(errors.Is(err, config.ErrInvalidConfig)).To(BeTrue())

				// Case 2: server-only TLS with missing cert
				tmpHome2 := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome2)

				userDir2 := filepath.Join(tmpHome2, "crosscodex")
				testspecs.AssertNoError(os.MkdirAll(userDir2, 0o755))
				serverNoCert := []byte("tls:\n  mode: server-only\n  key: /etc/server.key\n")
				testspecs.AssertNoError(os.WriteFile(filepath.Join(userDir2, "config.yaml"), serverNoCert, 0o644))

				loader = config.NewLoader()
				_, err = loader.Load(context.Background())
				Expect(err).To(HaveOccurred())
				Expect(errors.Is(err, config.ErrInvalidConfig)).To(BeTrue())

				// Case 3: server-only TLS with missing key
				tmpHome3 := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome3)

				userDir3 := filepath.Join(tmpHome3, "crosscodex")
				testspecs.AssertNoError(os.MkdirAll(userDir3, 0o755))
				serverNoKey := []byte("tls:\n  mode: server-only\n  cert: /etc/server.crt\n")
				testspecs.AssertNoError(os.WriteFile(filepath.Join(userDir3, "config.yaml"), serverNoKey, 0o644))

				loader = config.NewLoader()
				_, err = loader.Load(context.Background())
				Expect(err).To(HaveOccurred())
				Expect(errors.Is(err, config.ErrInvalidConfig)).To(BeTrue())

				// Case 4: mutual TLS missing CA
				tmpHome4 := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome4)

				userDir4 := filepath.Join(tmpHome4, "crosscodex")
				testspecs.AssertNoError(os.MkdirAll(userDir4, 0o755))
				mutualNoCA := []byte("tls:\n  mode: mutual\n  cert: /etc/server.crt\n  key: /etc/server.key\n")
				testspecs.AssertNoError(os.WriteFile(filepath.Join(userDir4, "config.yaml"), mutualNoCA, 0o644))

				loader = config.NewLoader()
				_, err = loader.Load(context.Background())
				Expect(err).To(HaveOccurred())
				Expect(errors.Is(err, config.ErrInvalidConfig)).To(BeTrue())
			})
		})

		Context("when testing XDG compliance edge cases", func() {
			It("correctly resolves XDG paths with custom environment variables", func() {
				tmpHome := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

				userDir := filepath.Join(tmpHome, "crosscodex")
				testspecs.AssertNoError(os.MkdirAll(userDir, 0o755))
				configData := []byte("llm:\n  gateway_url: \"https://xdg-custom:9000\"\n  timeout: 99\n")
				testspecs.AssertNoError(os.WriteFile(filepath.Join(userDir, "config.yaml"), configData, 0o644))

				loader := config.NewLoader()
				cfg, err := loader.Load(context.Background())
				testspecs.AssertNoError(err)

				Expect(cfg.LLM.GatewayURL).To(Equal("https://xdg-custom:9000"))
				Expect(cfg.LLM.Timeout).To(Equal(99))

				tmpHome2 := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", "")
				GinkgoT().Setenv("HOME", tmpHome2)

				fallbackDir := filepath.Join(tmpHome2, ".config", "crosscodex")
				testspecs.AssertNoError(os.MkdirAll(fallbackDir, 0o755))
				fallbackData := []byte("llm:\n  gateway_url: \"https://home-fallback:8000\"\n  timeout: 77\n")
				testspecs.AssertNoError(os.WriteFile(filepath.Join(fallbackDir, "config.yaml"), fallbackData, 0o644))

				loader = config.NewLoader()
				cfg, err = loader.Load(context.Background())
				testspecs.AssertNoError(err)

				Expect(cfg.LLM.GatewayURL).To(Equal("https://home-fallback:8000"))
				Expect(cfg.LLM.Timeout).To(Equal(77))
			})

			It("properly handles profile path validation", func() {
				invalidProfiles := []struct {
					name    string
					profile string
				}{
					{"path traversal", "../../etc/passwd"},
					{"embedded slash", "foo/bar"},
					{"backslash traversal", "..\\..\\etc\\passwd"},
				}

				for _, tc := range invalidProfiles {
					By(fmt.Sprintf("rejecting profile name %q (%s)", tc.profile, tc.name))
					tmpHome := GinkgoT().TempDir()
					GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

					loader := config.NewLoader()
					_, err := loader.Load(context.Background(), config.WithProfile(tc.profile))
					Expect(err).To(HaveOccurred(), "expected error for profile %q", tc.profile)
					Expect(errors.Is(err, config.ErrInvalidConfig)).To(BeTrue(),
						"expected ErrInvalidConfig for profile %q, got: %v", tc.profile, err)
				}
			})
		})

		Context("when testing service and CLI configuration", func() {
			It("provides correctly configured ServiceConfig", func() {
				tmpHome := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

				loader := config.NewLoader()
				cfg, err := loader.Load(context.Background())
				testspecs.AssertNoError(err)

				sc := cfg.ServiceConfig()
				Expect(sc.Addr).To(Equal(":50051"))
			})

			It("provides correctly configured CLIConfig", func() {
				tmpHome := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

				loader := config.NewLoader()
				cfg, err := loader.Load(context.Background())
				testspecs.AssertNoError(err)

				cc := cfg.CLIConfig()
				Expect(cc.Output).To(Equal("table"))
				Expect(cc.UploadChunkSize).To(Equal(1048576))
			})
		})
	})

	Describe("Integration Scenarios", func() {
		Context("when testing environment variable integration", func() {
			It("correctly processes all environment variable bindings", func() {
				tmpHome := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)
				GinkgoT().Setenv("CROSSCODEX_LLM_GATEWAY_URL", "https://env:9000")
				GinkgoT().Setenv("CROSSCODEX_LLM_TIMEOUT", "120")
				GinkgoT().Setenv("CROSSCODEX_STORAGE_OBJECTS_BACKEND", "s3")
				GinkgoT().Setenv("CROSSCODEX_STORAGE_OBJECTS_BUCKET", "crosscodex-objects")
				GinkgoT().Setenv("CROSSCODEX_TLS_FIPS_ENABLED", "true")

				loader := config.NewLoader()
				cfg, err := loader.Load(context.Background())
				testspecs.AssertNoError(err)

				Expect(cfg.LLM.GatewayURL).To(Equal("https://env:9000"))
				Expect(cfg.LLM.Timeout).To(Equal(120))
				Expect(cfg.Storage.Objects.Backend).To(Equal("s3"))
				Expect(cfg.TLS.FIPS.Enabled).To(BeTrue())
			})
		})

		Context("when testing NATS configuration integration", func() {
			It("validates NATS configuration parameters", func() {
				tmpHome := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

				userDir := filepath.Join(tmpHome, "crosscodex")
				testspecs.AssertNoError(os.MkdirAll(userDir, 0o755))

				natsConfig := []byte(`nats:
  url: "nats://nats.example.com:4222"
  cluster: "prod"
  tls: true
  embedded:
    store_dir: "/var/lib/crosscodex/nats"
  streams:
    audit_llm_retention: 4320h
    audit_events_retention: 168h
`)
				testspecs.AssertNoError(os.WriteFile(filepath.Join(userDir, "config.yaml"), natsConfig, 0o644))

				loader := config.NewLoader()
				cfg, err := loader.Load(context.Background())
				testspecs.AssertNoError(err)

				Expect(cfg.NATS.URL).To(Equal("nats://nats.example.com:4222"))
				Expect(cfg.NATS.Cluster).To(Equal("prod"))
				Expect(cfg.NATS.TLS).To(BeTrue())
				Expect(cfg.NATS.Embedded.StoreDir).To(Equal("/var/lib/crosscodex/nats"))
				Expect(cfg.NATS.Streams.AuditLLMRetention).To(Equal(4320 * time.Hour))
				Expect(cfg.NATS.Streams.AuditEventsRetention).To(Equal(168 * time.Hour))
			})
		})

		Context("when testing configuration helpers", func() {
			It("provides correct helper functionality for test setup", func() {
				loader := config.NewLoader()
				Expect(loader).NotTo(BeNil())

				tmpHome := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

				cfg, err := loader.Load(context.Background(),
					config.WithConfigPath("/nonexistent/path/config.yaml"),
				)
				testspecs.AssertNoError(err)
				Expect(cfg.TLS.Mode).To(Equal("off"))
			})
		})
	})

	// =================================================================
	// LEVEL 4: INTERNAL FUNCTION SPECIFICATIONS
	// Ported from old-style tests that exercised unexported functions directly
	// =================================================================

	Describe("internal: defaults", func() {
		It("has sensible default values for all fields", func() {
			node, err := config.ExportDefaultNode()
			Expect(err).NotTo(HaveOccurred())

			type defaultsCfg struct {
				LLM struct {
					Timeout int `yaml:"timeout"`
				} `yaml:"llm"`
				Storage struct {
					Objects struct {
						Backend string `yaml:"backend"`
					} `yaml:"objects"`
				} `yaml:"storage"`
				TLS struct {
					Mode string `yaml:"mode"`
				} `yaml:"tls"`
				Database struct {
					MaxConns int    `yaml:"max_conns"`
					SSLMode  string `yaml:"ssl_mode"`
				} `yaml:"database"`
				Server struct {
					Addr    string `yaml:"addr"`
					Workers int    `yaml:"workers"`
				} `yaml:"server"`
				CLI struct {
					Output string `yaml:"output"`
				} `yaml:"cli"`
				Logging struct {
					Level  string `yaml:"level"`
					Format string `yaml:"format"`
				} `yaml:"logging"`
				Pipeline struct {
					StageTimeout time.Duration `yaml:"stage_timeout"`
				} `yaml:"pipeline"`
			}
			cfg := config.ExportMustUnmarshalNode[defaultsCfg](node)

			Expect(cfg.Pipeline.StageTimeout).To(Equal(24 * time.Hour))

			Expect(cfg.LLM.Timeout).To(Equal(30))
			Expect(cfg.Storage.Objects.Backend).To(Equal("local"))
			Expect(cfg.TLS.Mode).To(Equal("off"))
			Expect(cfg.Database.MaxConns).To(Equal(10))
			Expect(cfg.Database.SSLMode).To(Equal("prefer"))
			Expect(cfg.Server.Addr).To(Equal(":50051"))
			Expect(cfg.Server.Workers).To(Equal(4))
			Expect(cfg.CLI.Output).To(Equal("table"))
			Expect(cfg.Logging.Level).To(Equal("warn"))
			Expect(cfg.Logging.Format).To(Equal("text"))
		})
	})

	Describe("internal: drop-ins", func() {
		It("applies drop-ins in lexicographic order", func() {
			dir := GinkgoT().TempDir()
			writeTestFile(filepath.Join(dir, "10-base.yaml"), "llm:\n  gateway_url: \"https://base:4000\"\n  timeout: 30\n")
			writeTestFile(filepath.Join(dir, "20-override.yaml"), "llm:\n  gateway_url: \"https://override:5000\"\n")

			result, err := config.ExportLoadDropIns(dir)
			Expect(err).NotTo(HaveOccurred())

			type dropinCfg struct {
				LLM struct {
					GatewayURL string `yaml:"gateway_url"`
					Timeout    int    `yaml:"timeout"`
				} `yaml:"llm"`
			}
			cfg := config.ExportMustUnmarshalNode[dropinCfg](result)

			Expect(cfg.LLM.GatewayURL).To(Equal("https://override:5000"))
			Expect(cfg.LLM.Timeout).To(Equal(30))
		})

		It("skips non-YAML files", func() {
			dir := GinkgoT().TempDir()
			writeTestFile(filepath.Join(dir, "10-base.yaml"), "llm:\n  gateway_url: \"https://base:4000\"\n")
			writeTestFile(filepath.Join(dir, "README.md"), "This is not config")
			writeTestFile(filepath.Join(dir, "backup.yaml.bak"), "llm:\n  gateway_url: \"https://should-be-ignored:4000\"\n")

			result, err := config.ExportLoadDropIns(dir)
			Expect(err).NotTo(HaveOccurred())

			type dropinCfg struct {
				LLM struct {
					GatewayURL string `yaml:"gateway_url"`
				} `yaml:"llm"`
			}
			cfg := config.ExportMustUnmarshalNode[dropinCfg](result)

			Expect(cfg.LLM.GatewayURL).To(Equal("https://base:4000"))
		})

		It("returns nil for an empty directory", func() {
			dir := GinkgoT().TempDir()
			result, err := config.ExportLoadDropIns(dir)
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeNil())
		})

		It("returns nil for a missing directory", func() {
			result, err := config.ExportLoadDropIns("/nonexistent/path/conf.d")
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeNil())
		})

		It("returns an error for malformed YAML in drop-in files", func() {
			dir := GinkgoT().TempDir()
			writeTestFile(filepath.Join(dir, "10-good.yaml"), "llm:\n  timeout: 30\n")
			writeTestFile(filepath.Join(dir, "20-bad.yaml"), ":\n  - :\n  invalid: [yaml\n")

			_, err := config.ExportLoadDropIns(dir)
			Expect(err).To(HaveOccurred())
		})
	})

	Describe("internal: environment variable binding", func() {
		It("overrides scalar values from env vars", func() {
			GinkgoT().Setenv("CROSSCODEX_LLM_GATEWAY_URL", "https://env:9000")
			GinkgoT().Setenv("CROSSCODEX_LLM_TIMEOUT", "60")

			base := config.ExportMustParseYAML("llm:\n  gateway_url: \"https://file:4000\"\n  timeout: 30\n")

			result, err := config.ExportApplyEnvVars(base, "CROSSCODEX")
			Expect(err).NotTo(HaveOccurred())

			type envCfg struct {
				LLM struct {
					GatewayURL string `yaml:"gateway_url"`
					Timeout    int    `yaml:"timeout"`
				} `yaml:"llm"`
			}
			cfg := config.ExportMustUnmarshalNode[envCfg](result)

			Expect(cfg.LLM.GatewayURL).To(Equal("https://env:9000"))
			Expect(cfg.LLM.Timeout).To(Equal(60))
		})

		It("overrides nested path values", func() {
			GinkgoT().Setenv("CROSSCODEX_STORAGE_OBJECTS_BACKEND", "s3")
			GinkgoT().Setenv("CROSSCODEX_STORAGE_OBJECTS_BUCKET", "my-bucket")

			base := config.ExportMustParseYAML("storage:\n  objects:\n    backend: local\n")

			result, err := config.ExportApplyEnvVars(base, "CROSSCODEX")
			Expect(err).NotTo(HaveOccurred())

			type nestedCfg struct {
				Storage struct {
					Objects struct {
						Backend string `yaml:"backend"`
						Bucket  string `yaml:"bucket"`
					} `yaml:"objects"`
				} `yaml:"storage"`
			}
			cfg := config.ExportMustUnmarshalNode[nestedCfg](result)

			Expect(cfg.Storage.Objects.Backend).To(Equal("s3"))
			Expect(cfg.Storage.Objects.Bucket).To(Equal("my-bucket"))
		})

		It("preserves values when no matching env vars are set", func() {
			base := config.ExportMustParseYAML("llm:\n  gateway_url: \"https://file:4000\"\n")

			result, err := config.ExportApplyEnvVars(base, "CROSSCODEX")
			Expect(err).NotTo(HaveOccurred())

			type preserveCfg struct {
				LLM struct {
					GatewayURL string `yaml:"gateway_url"`
				} `yaml:"llm"`
			}
			cfg := config.ExportMustUnmarshalNode[preserveCfg](result)

			Expect(cfg.LLM.GatewayURL).To(Equal("https://file:4000"))
		})

		It("handles boolean env var overrides", func() {
			GinkgoT().Setenv("CROSSCODEX_TLS_FIPS_ENABLED", "true")

			base := config.ExportMustParseYAML("tls:\n  fips:\n    enabled: false\n")

			result, err := config.ExportApplyEnvVars(base, "CROSSCODEX")
			Expect(err).NotTo(HaveOccurred())

			type boolCfg struct {
				TLS struct {
					FIPS struct {
						Enabled bool `yaml:"enabled"`
					} `yaml:"fips"`
				} `yaml:"tls"`
			}
			cfg := config.ExportMustUnmarshalNode[boolCfg](result)

			Expect(cfg.TLS.FIPS.Enabled).To(BeTrue())
		})

		It("handles non-numeric values for integer fields", func() {
			GinkgoT().Setenv("CROSSCODEX_LLM_TIMEOUT", "not-a-number")

			base := config.ExportMustParseYAML("llm:\n  timeout: 30\n")

			result, err := config.ExportApplyEnvVars(base, "CROSSCODEX")
			Expect(err).NotTo(HaveOccurred())

			type intCfg struct {
				LLM struct {
					Timeout interface{} `yaml:"timeout"`
				} `yaml:"llm"`
			}
			cfg := config.ExportMustUnmarshalNode[intCfg](result)

			Expect(cfg.LLM.Timeout).NotTo(Equal(30))
		})

		It("handles nil base node", func() {
			GinkgoT().Setenv("CROSSCODEX_LLM_GATEWAY_URL", "https://env:9000")

			result, err := config.ExportApplyEnvVars(nil, "CROSSCODEX")
			Expect(err).NotTo(HaveOccurred())

			type nilBaseCfg struct {
				LLM struct {
					GatewayURL string `yaml:"gateway_url"`
				} `yaml:"llm"`
			}
			cfg := config.ExportMustUnmarshalNode[nilBaseCfg](result)

			Expect(cfg.LLM.GatewayURL).To(Equal("https://env:9000"))
		})

		Context("when testing inferTag", func() {
			It("correctly infers YAML tags for various inputs", func() {
				schema := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: "0"}

				Expect(config.ExportInferTag(schema, "-5")).To(Equal("!!int"))
				Expect(config.ExportInferTag(schema, "+10")).To(Equal("!!int"))
				Expect(config.ExportInferTag(schema, "")).To(Equal("!!str"))
				Expect(config.ExportInferTag(schema, "-")).To(Equal("!!str"))
				Expect(config.ExportInferTag(schema, "abc")).To(Equal("!!str"))
			})
		})
	})

	Describe("internal: deep merge", func() {
		It("overrides scalar values from overlay", func() {
			base := config.ExportMustParseYAML("llm:\n  gateway_url: \"https://base:4000\"\n  timeout: 30\n")
			overlay := config.ExportMustParseYAML("llm:\n  gateway_url: \"https://overlay:5000\"\n")

			merged, err := config.ExportDeepMerge(base, overlay)
			Expect(err).NotTo(HaveOccurred())

			type mergeCfg struct {
				LLM struct {
					GatewayURL string `yaml:"gateway_url"`
					Timeout    int    `yaml:"timeout"`
				} `yaml:"llm"`
			}
			cfg := config.ExportMustUnmarshalNode[mergeCfg](merged)

			Expect(cfg.LLM.GatewayURL).To(Equal("https://overlay:5000"))
			Expect(cfg.LLM.Timeout).To(Equal(30))
		})

		It("adds new keys from overlay", func() {
			base := config.ExportMustParseYAML("llm:\n  gateway_url: \"https://base:4000\"\n")
			overlay := config.ExportMustParseYAML("storage:\n  objects:\n    backend: s3\n")

			merged, err := config.ExportDeepMerge(base, overlay)
			Expect(err).NotTo(HaveOccurred())

			type addKeyCfg struct {
				LLM struct {
					GatewayURL string `yaml:"gateway_url"`
				} `yaml:"llm"`
				Storage struct {
					Objects struct {
						Backend string `yaml:"backend"`
					} `yaml:"objects"`
				} `yaml:"storage"`
			}
			cfg := config.ExportMustUnmarshalNode[addKeyCfg](merged)

			Expect(cfg.LLM.GatewayURL).To(Equal("https://base:4000"))
			Expect(cfg.Storage.Objects.Backend).To(Equal("s3"))
		})

		It("replaces slices from overlay", func() {
			base := config.ExportMustParseYAML("database:\n  extensions:\n    - age\n    - vector\n")
			overlay := config.ExportMustParseYAML("database:\n  extensions:\n    - pgcrypto\n")

			merged, err := config.ExportDeepMerge(base, overlay)
			Expect(err).NotTo(HaveOccurred())

			type sliceCfg struct {
				Database struct {
					Extensions []string `yaml:"extensions"`
				} `yaml:"database"`
			}
			cfg := config.ExportMustUnmarshalNode[sliceCfg](merged)

			Expect(cfg.Database.Extensions).To(HaveLen(1))
			Expect(cfg.Database.Extensions[0]).To(Equal("pgcrypto"))
		})

		It("merges nested maps recursively", func() {
			base := config.ExportMustParseYAML("tls:\n  mode: server-only\n  ca: /etc/ca.crt\n  targets:\n    ingestion:\n      mode: mutual\n")
			overlay := config.ExportMustParseYAML("tls:\n  targets:\n    ingestion:\n      cert: /etc/ingestion.crt\n    catalog:\n      mode: mutual\n")

			merged, err := config.ExportDeepMerge(base, overlay)
			Expect(err).NotTo(HaveOccurred())

			type nestedMapCfg struct {
				TLS struct {
					Mode    string                        `yaml:"mode"`
					CA      string                        `yaml:"ca"`
					Targets map[string]config.TLSOverride `yaml:"targets"`
				} `yaml:"tls"`
			}
			cfg := config.ExportMustUnmarshalNode[nestedMapCfg](merged)

			Expect(cfg.TLS.Mode).To(Equal("server-only"))
			Expect(cfg.TLS.CA).To(Equal("/etc/ca.crt"))
			Expect(cfg.TLS.Targets["ingestion"].Mode).To(Equal("mutual"))
			Expect(cfg.TLS.Targets["ingestion"].Cert).To(Equal("/etc/ingestion.crt"))
			Expect(cfg.TLS.Targets["catalog"].Mode).To(Equal("mutual"))
		})

		It("handles nil base", func() {
			overlay := config.ExportMustParseYAML("llm:\n  gateway_url: \"https://new:4000\"\n")

			merged, err := config.ExportDeepMerge(nil, overlay)
			Expect(err).NotTo(HaveOccurred())

			type nilBaseCfg struct {
				LLM struct {
					GatewayURL string `yaml:"gateway_url"`
				} `yaml:"llm"`
			}
			cfg := config.ExportMustUnmarshalNode[nilBaseCfg](merged)

			Expect(cfg.LLM.GatewayURL).To(Equal("https://new:4000"))
		})

		It("handles nil overlay", func() {
			base := config.ExportMustParseYAML("llm:\n  gateway_url: \"https://base:4000\"\n")

			merged, err := config.ExportDeepMerge(base, nil)
			Expect(err).NotTo(HaveOccurred())

			type nilOverlayCfg struct {
				LLM struct {
					GatewayURL string `yaml:"gateway_url"`
				} `yaml:"llm"`
			}
			cfg := config.ExportMustUnmarshalNode[nilOverlayCfg](merged)

			Expect(cfg.LLM.GatewayURL).To(Equal("https://base:4000"))
		})

		It("returns nil when both inputs are nil", func() {
			merged, err := config.ExportDeepMerge(nil, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(merged).To(BeNil())
		})
	})

	Describe("internal: NATS config deserialization", func() {
		DescribeTable("deserializes NATS config correctly",
			func(yamlInput string, wantURL string, wantDir string, wantLLM time.Duration, wantEvt time.Duration) {
				var cfg config.NATSConfig
				Expect(yaml.Unmarshal([]byte(yamlInput), &cfg)).To(Succeed())
				Expect(cfg.URL).To(Equal(wantURL))
				Expect(cfg.Embedded.StoreDir).To(Equal(wantDir))
				Expect(cfg.Streams.AuditLLMRetention).To(Equal(wantLLM))
				Expect(cfg.Streams.AuditEventsRetention).To(Equal(wantEvt))
			},
			Entry("embedded mode defaults",
				"url: \"\"\nembedded:\n  store_dir: \"\"\nstreams:\n  audit_llm_retention: 2160h\n  audit_events_retention: 720h\n",
				"", "", 2160*time.Hour, 720*time.Hour),
			Entry("external mode with custom retention",
				"url: \"nats://nats.example.com:4222\"\ncluster: \"prod\"\ntls: true\nembedded:\n  store_dir: \"/var/lib/crosscodex/nats\"\nstreams:\n  audit_llm_retention: 4320h\n  audit_events_retention: 168h\n",
				"nats://nats.example.com:4222", "/var/lib/crosscodex/nats", 4320*time.Hour, 168*time.Hour),
		)
	})

	Describe("internal: options", func() {
		It("WithConfigPath sets configPath", func() {
			o := config.ExportApplyOption(config.WithConfigPath("/etc/crosscodex/config.yaml"))
			Expect(o.ConfigPath).To(Equal("/etc/crosscodex/config.yaml"))
		})

		It("WithEnvPrefix sets envPrefix", func() {
			o := config.ExportApplyOption(config.WithEnvPrefix("CROSSCODEX"))
			Expect(o.EnvPrefix).To(Equal("CROSSCODEX"))
		})

		It("WithProfile sets profile", func() {
			o := config.ExportApplyOption(config.WithProfile("local"))
			Expect(o.Profile).To(Equal("local"))
		})

		It("WithProjectDir sets projectDir", func() {
			o := config.ExportApplyOption(config.WithProjectDir("/tmp/myproject"))
			Expect(o.ProjectDir).To(Equal("/tmp/myproject"))
		})

		It("WithOverrides sets overrides", func() {
			o := config.ExportApplyOption(config.WithOverrides(map[string]string{
				"llm.gateway_url": "https://override:4000",
				"tls.mode":        "off",
			}))
			Expect(o.Overrides).To(HaveLen(2))
			Expect(o.Overrides["llm.gateway_url"]).To(Equal("https://override:4000"))
		})

		It("applies multiple options correctly", func() {
			o := config.ExportApplyOptions(
				config.WithConfigPath("/tmp/config.yaml"),
				config.WithEnvPrefix("TEST"),
			)
			Expect(o.ConfigPath).To(Equal("/tmp/config.yaml"))
			Expect(o.EnvPrefix).To(Equal("TEST"))
		})

		It("last write wins for the same option", func() {
			o := config.ExportApplyOptions(
				config.WithConfigPath("/first"),
				config.WithConfigPath("/second"),
			)
			Expect(o.ConfigPath).To(Equal("/second"))
		})
	})

	Describe("internal: provenance tracking", func() {
		It("tracks and retrieves source of config values", func() {
			tracker := config.ExportNewSrcTracker()
			node := config.ExportMustParseYAML("tls:\n  mode: mutual\n  ca: /etc/ca.crt\n")
			tracker.Track(node, "/etc/crosscodex/config.yaml")

			Expect(tracker.SourceOf("tls.mode")).To(Equal("/etc/crosscodex/config.yaml"))
			Expect(tracker.SourceOf("tls.ca")).To(Equal("/etc/crosscodex/config.yaml"))
		})

		It("later layer overwrites source of earlier layer", func() {
			tracker := config.ExportNewSrcTracker()

			base := config.ExportMustParseYAML("tls:\n  mode: off\n")
			tracker.Track(base, "/etc/crosscodex/config.yaml")

			overlay := config.ExportMustParseYAML("tls:\n  mode: mutual\n")
			tracker.Track(overlay, "/home/user/.config/crosscodex/conf.d/10-tls.yaml")

			Expect(tracker.SourceOf("tls.mode")).To(Equal("/home/user/.config/crosscodex/conf.d/10-tls.yaml"))
		})

		It("returns 'compiled defaults' for unknown paths", func() {
			tracker := config.ExportNewSrcTracker()
			Expect(tracker.SourceOf("nonexistent.key")).To(Equal("compiled defaults"))
		})

		It("returns empty string for nil tracker", func() {
			Expect(config.ExportNilSourceTrackerSourceOf("anything")).To(BeEmpty())
		})

		It("formatSource returns parenthetical annotation with tracker", func() {
			tracker := config.ExportNewSrcTracker()
			node := config.ExportMustParseYAML("tls:\n  mode: bogus\n")
			tracker.Track(node, "/tmp/bad.yaml")

			Expect(config.ExportFormatSourceWithTracker(tracker, "tls.mode")).To(Equal(" (set in /tmp/bad.yaml)"))
		})

		It("formatSource returns empty string with nil tracker", func() {
			Expect(config.ExportFormatSourceNil("tls.mode")).To(BeEmpty())
		})
	})

	Describe("internal: types", func() {
		It("ServiceConfig returns correct daemon view", func() {
			cfg := config.Config{
				LLM: config.LLMConfig{
					GatewayURL:     "http://localhost:4000", // DevSkim: ignore DS162092 -- test fixture
					DefaultModel:   "qwen3:8b",
					EmbeddingModel: "qwen3-embedding",
					Timeout:        30,
				},
				Server: config.ServerConfig{
					Addr:    ":50051",
					Workers: 4,
				},
				Storage: config.StorageConfig{
					Objects: config.ObjectStorageConfig{
						Backend:  "local",
						BasePath: "/var/lib/crosscodex",
					},
				},
				Database: config.DatabaseConfig{
					DSN:        "postgres://localhost:5432/crosscodex", // DevSkim: ignore DS162092 -- test fixture
					Extensions: []string{"age", "vector"},
				},
			}

			sc := cfg.ServiceConfig()

			Expect(sc.Addr).To(Equal(":50051"))
			Expect(sc.Workers).To(Equal(4))
			Expect(sc.LLM.GatewayURL).To(Equal("http://localhost:4000"))              // DevSkim: ignore DS162092 -- test fixture
			Expect(sc.Database.DSN).To(Equal("postgres://localhost:5432/crosscodex")) // DevSkim: ignore DS162092 -- test fixture
		})

		It("CLIConfig returns correct client view", func() {
			cfg := config.Config{
				LLM: config.LLMConfig{
					GatewayURL:   "http://localhost:4000", // DevSkim: ignore DS162092 -- test fixture
					DefaultModel: "qwen3:8b",
					Timeout:      30,
				},
				CLI: config.CLISettings{
					Output:   "table",
					NoColor:  true,
					Endpoint: "http://localhost:8080", // DevSkim: ignore DS162092 -- test fixture
				},
			}

			cc := cfg.CLIConfig()

			Expect(cc.Output).To(Equal("table"))
			Expect(cc.NoColor).To(BeTrue())
			Expect(cc.Endpoint).To(Equal("http://localhost:8080"))       // DevSkim: ignore DS162092 -- test fixture
			Expect(cc.LLM.GatewayURL).To(Equal("http://localhost:4000")) // DevSkim: ignore DS162092 -- test fixture
		})
	})

	Describe("internal: validate", func() {
		It("validConfig passes validation", func() {
			Expect(config.ExportValidateConfig(validConfig())).To(Succeed())
		})

		It("accepts a valid config", func() {
			cfg := validConfig()
			cfg.LLM = config.LLMConfig{
				GatewayURL: "http://localhost:4000", // DevSkim: ignore DS162092 -- test fixture
				Timeout:    30,
			}
			cfg.Database = config.DatabaseConfig{
				DSN:     "postgres://localhost:5432/crosscodex", // DevSkim: ignore DS162092 -- test fixture
				SSLMode: "prefer",
			}

			Expect(config.ExportValidateConfig(cfg)).To(Succeed())
		})

		It("accepts mutual TLS with all required fields", func() {
			cfg := validConfig()
			cfg.TLS = config.TLSConfig{
				Mode: "mutual",
				CA:   "/etc/ca.crt",
				Cert: "/etc/server.crt",
				Key:  "/etc/server.key",
			}

			Expect(config.ExportValidateConfig(cfg)).To(Succeed())
		})

		DescribeTable("rejects invalid configurations",
			func(modify func(*config.Config), path string) {
				cfg := validConfig()
				modify(cfg)

				err := config.ExportValidateConfig(cfg)
				Expect(err).To(HaveOccurred())
				Expect(errors.Is(err, config.ErrInvalidConfig)).To(BeTrue())
				expectOnlyFieldError(err, path)
			},
			Entry("invalid TLS mode", func(c *config.Config) { c.TLS.Mode = "invalid" }, "tls.mode"),
			Entry("mutual TLS missing cert and key", func(c *config.Config) { c.TLS.Mode = "mutual"; c.TLS.CA = "/etc/ca.crt" }, "tls.mode"),
			Entry("mutual TLS missing CA", func(c *config.Config) {
				c.TLS.Mode = "mutual"
				c.TLS.Cert = "/etc/server.crt"
				c.TLS.Key = "/etc/server.key"
			}, "tls.mode"),
			Entry("server-only TLS missing key", func(c *config.Config) { c.TLS.Mode = "server-only"; c.TLS.Cert = "/etc/server.crt" }, "tls.mode"),
			Entry("server-only TLS missing cert", func(c *config.Config) { c.TLS.Mode = "server-only"; c.TLS.Key = "/etc/server.key" }, "tls.mode"),
			Entry("invalid storage backend", func(c *config.Config) { c.Storage.Objects.Backend = "azure" }, "storage.objects.backend"),
			Entry("invalid log level", func(c *config.Config) { c.Logging.Level = "verbose" }, "logging.level"),
			Entry("invalid log format", func(c *config.Config) { c.Logging.Format = "yaml" }, "logging.format"),
		)

		It("returns every validation error, not only the first", func() {
			cfg := validConfig()
			cfg.TLS.Mode = "bogus"
			cfg.Storage.Objects.Backend = "azure"
			cfg.Logging = config.LoggingConfig{Level: "verbose", Format: "yaml"}

			err := config.ExportValidateConfig(cfg)
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, config.ErrInvalidConfig)).To(BeTrue())

			var paths []string
			for _, fe := range config.FieldErrors(err) {
				paths = append(paths, fe.Path)
			}
			Expect(paths).To(ConsistOf("tls.mode", "storage.objects.backend", "logging.level", "logging.format"))
			msg := err.Error()
			Expect(msg).To(ContainSubstring("tls.mode"))
			Expect(msg).To(ContainSubstring("storage.objects.backend"))
			Expect(msg).To(ContainSubstring("logging.format"))
		})

		DescribeTable("accepts the object storage bucket settings",
			func(backend, bucket string) {
				cfg := validConfig()
				cfg.Storage.Objects.Backend = backend
				cfg.Storage.Objects.Bucket = bucket
				Expect(config.ExportValidateConfig(cfg)).To(Succeed())
			},
			Entry("the default local backend without a bucket", "local", ""),
			Entry("the s3 backend with a bucket", "s3", "crosscodex-objects"),
		)

		It("refuses the s3 backend without a bucket, naming the setting to set", func() {
			cfg := validConfig()
			cfg.Storage.Objects.Backend = "s3"

			err := config.ExportValidateConfig(cfg)
			Expect(err).To(MatchError(config.ErrMissingRequired))
			expectOnlyFieldError(err, "storage.objects.bucket")
			Expect(err.Error()).To(ContainSubstring(
				"storage.objects.bucket is required when storage.objects.backend is s3; set it (or CROSSCODEX_STORAGE_OBJECTS_BUCKET)"))
		})
	})

	Describe("internal: XDG path resolution", func() {
		It("uses XDG_CONFIG_HOME when set", func() {
			GinkgoT().Setenv("XDG_CONFIG_HOME", "/custom/config")
			GinkgoT().Setenv("HOME", "/home/testuser")

			Expect(config.ExportXDGConfigHome()).To(Equal("/custom/config"))
		})

		It("falls back to $HOME/.config when XDG_CONFIG_HOME is empty", func() {
			GinkgoT().Setenv("XDG_CONFIG_HOME", "")
			GinkgoT().Setenv("HOME", "/home/testuser")

			Expect(config.ExportXDGConfigHome()).To(Equal("/home/testuser/.config"))
		})

		It("userConfigDir uses XDG_CONFIG_HOME", func() {
			GinkgoT().Setenv("XDG_CONFIG_HOME", "/custom/config")

			Expect(config.ExportUserConfigDir()).To(Equal("/custom/config/crosscodex"))
		})

		It("userConfigDir falls back to $HOME/.config", func() {
			GinkgoT().Setenv("XDG_CONFIG_HOME", "")
			GinkgoT().Setenv("HOME", "/home/testuser")

			Expect(config.ExportUserConfigDir()).To(Equal(filepath.Join("/home/testuser/.config", "crosscodex"))) //nolint:gocritic // test fixture path is intentional
		})

		It("configPaths returns correct system paths", func() {
			paths := config.ExportGetConfigPaths()
			Expect(paths.SystemConfig).To(Equal("/etc/crosscodex/config.yaml"))
			Expect(paths.SystemDropInDir).To(Equal("/etc/crosscodex/conf.d"))
		})

		It("configPaths returns correct user paths", func() {
			GinkgoT().Setenv("XDG_CONFIG_HOME", "/custom/config")

			paths := config.ExportGetConfigPaths()
			Expect(paths.UserConfig).To(Equal("/custom/config/crosscodex/config.yaml"))
			Expect(paths.UserDropInDir).To(Equal("/custom/config/crosscodex/conf.d"))
		})

		It("profilePath resolves valid names", func() {
			GinkgoT().Setenv("XDG_CONFIG_HOME", "/custom/config")

			Expect(config.ExportProfilePath("local")).To(Equal("/custom/config/crosscodex/profiles/local.yaml"))
		})

		DescribeTable("profilePath rejects unsafe names",
			func(input string) {
				Expect(config.ExportProfilePath(input)).To(BeEmpty())
			},
			Entry("dotdot slash", "../../../etc/passwd"),
			Entry("slash prefix", "/etc/passwd"),
			Entry("backslash", "..\\..\\etc\\passwd"),
			Entry("dotdot only", ".."),
			Entry("dot only", "."),
			Entry("embedded slash", "foo/bar"),
			Entry("empty", ""),
		)
	})

	Describe("internal: loader edge cases", func() {
		It("defaults-only loading returns sensible defaults", func() {
			tmpHome := GinkgoT().TempDir()
			GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

			loader := config.NewLoader()
			cfg, err := loader.Load(context.Background())
			Expect(err).NotTo(HaveOccurred())

			Expect(cfg.LLM.Timeout).To(Equal(30))
			Expect(cfg.Storage.Objects.Backend).To(Equal("local"))
			Expect(cfg.TLS.Mode).To(Equal("off"))
		})

		It("user config overrides defaults", func() {
			tmpHome := GinkgoT().TempDir()
			GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

			writeTestFile(filepath.Join(tmpHome, "crosscodex", "config.yaml"),
				"llm:\n  gateway_url: \"https://user:4000\"\n  timeout: 60\n")

			loader := config.NewLoader()
			cfg, err := loader.Load(context.Background())
			Expect(err).NotTo(HaveOccurred())

			Expect(cfg.LLM.GatewayURL).To(Equal("https://user:4000"))
			Expect(cfg.LLM.Timeout).To(Equal(60))
			Expect(cfg.Storage.Objects.Backend).To(Equal("local"))
		})

		It("drop-ins override user config", func() {
			tmpHome := GinkgoT().TempDir()
			GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

			userDir := filepath.Join(tmpHome, "crosscodex")
			writeTestFile(filepath.Join(userDir, "config.yaml"),
				"llm:\n  gateway_url: \"https://user:4000\"\n  timeout: 60\n")
			writeTestFile(filepath.Join(userDir, "conf.d", "10-override.yaml"),
				"llm:\n  gateway_url: \"https://dropin:5000\"\n")

			loader := config.NewLoader()
			cfg, err := loader.Load(context.Background())
			Expect(err).NotTo(HaveOccurred())

			Expect(cfg.LLM.GatewayURL).To(Equal("https://dropin:5000"))
			Expect(cfg.LLM.Timeout).To(Equal(60))
		})

		It("project config overrides user config", func() {
			tmpHome := GinkgoT().TempDir()
			projectDir := GinkgoT().TempDir()
			GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

			writeTestFile(filepath.Join(tmpHome, "crosscodex", "config.yaml"),
				"llm:\n  gateway_url: \"https://user:4000\"\n  timeout: 60\n")
			writeTestFile(filepath.Join(projectDir, ".crosscodex", "config.yaml"),
				"llm:\n  gateway_url: \"https://project:7000\"\n")

			loader := config.NewLoader()
			cfg, err := loader.Load(context.Background(), config.WithProjectDir(projectDir))
			Expect(err).NotTo(HaveOccurred())

			Expect(cfg.LLM.GatewayURL).To(Equal("https://project:7000"))
			Expect(cfg.LLM.Timeout).To(Equal(60))
		})

		It("env overrides project config", func() {
			projectDir := GinkgoT().TempDir()
			GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())
			GinkgoT().Setenv("CROSSCODEX_LLM_GATEWAY_URL", "https://env:9000")

			writeTestFile(filepath.Join(projectDir, ".crosscodex", "config.yaml"),
				"llm:\n  gateway_url: \"https://project:7000\"\n  timeout: 45\n")

			loader := config.NewLoader()
			cfg, err := loader.Load(context.Background(), config.WithProjectDir(projectDir))
			Expect(err).NotTo(HaveOccurred())

			Expect(cfg.LLM.GatewayURL).To(Equal("https://env:9000"))
			Expect(cfg.LLM.Timeout).To(Equal(45))
		})

		It("overrides are highest priority", func() {
			GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())
			GinkgoT().Setenv("CROSSCODEX_LLM_GATEWAY_URL", "https://env:9000")

			loader := config.NewLoader()
			cfg, err := loader.Load(context.Background(), config.WithOverrides(map[string]string{
				"llm.gateway_url": "https://flag:1111",
			}))
			Expect(err).NotTo(HaveOccurred())

			Expect(cfg.LLM.GatewayURL).To(Equal("https://flag:1111"))
		})

		It("defaults gateway_mode to false", func() {
			tmpHome := GinkgoT().TempDir()
			GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

			loader := config.NewLoader()
			cfg, err := loader.Load(context.Background())
			Expect(err).NotTo(HaveOccurred())

			Expect(cfg.LLM.GatewayMode).To(BeFalse())
		})

		It("parses gateway_mode from YAML", func() {
			tmpHome := GinkgoT().TempDir()
			GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

			writeTestFile(filepath.Join(tmpHome, "crosscodex", "config.yaml"),
				"llm:\n  gateway_mode: true\n  gateway_url: \"http://litellm:4000\"\n")

			loader := config.NewLoader()
			cfg, err := loader.Load(context.Background())
			Expect(err).NotTo(HaveOccurred())

			Expect(cfg.LLM.GatewayMode).To(BeTrue())
		})

		It("overrides gateway_mode via environment variable", func() {
			tmpHome := GinkgoT().TempDir()
			GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)
			GinkgoT().Setenv("CROSSCODEX_LLM_GATEWAY_MODE", "true")
			GinkgoT().Setenv("CROSSCODEX_LLM_GATEWAY_URL", "http://litellm:4000")

			loader := config.NewLoader()
			cfg, err := loader.Load(context.Background())
			Expect(err).NotTo(HaveOccurred())

			Expect(cfg.LLM.GatewayMode).To(BeTrue())
		})

		It("profile loads correctly", func() {
			tmpHome := GinkgoT().TempDir()
			GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

			writeTestFile(filepath.Join(tmpHome, "crosscodex", "profiles", "local.yaml"),
				"server:\n  workers: 2\nllm:\n  gateway_url: \"https://local:4000\"\n")

			loader := config.NewLoader()
			cfg, err := loader.Load(context.Background(), config.WithProfile("local"))
			Expect(err).NotTo(HaveOccurred())

			Expect(cfg.Server.Workers).To(Equal(2))
			Expect(cfg.LLM.GatewayURL).To(Equal("https://local:4000"))
		})

		It("profile not found returns ErrProfileNotFound", func() {
			GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())

			loader := config.NewLoader()
			_, err := loader.Load(context.Background(), config.WithProfile("nonexistent"))
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, config.ErrProfileNotFound)).To(BeTrue())
		})

		It("validation failure returns ErrInvalidConfig", func() {
			tmpHome := GinkgoT().TempDir()
			GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

			writeTestFile(filepath.Join(tmpHome, "crosscodex", "config.yaml"),
				"tls:\n  mode: \"bogus\"\n")

			loader := config.NewLoader()
			_, err := loader.Load(context.Background())
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, config.ErrInvalidConfig)).To(BeTrue())
		})

		It("validation error includes source file", func() {
			tmpHome := GinkgoT().TempDir()
			GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

			writeTestFile(filepath.Join(tmpHome, "crosscodex", "conf.d", "99-bad.yaml"),
				"tls:\n  mode: \"invalid-mode\"\n")

			loader := config.NewLoader()
			_, err := loader.Load(context.Background())
			Expect(err).To(HaveOccurred())

			msg := err.Error()
			Expect(msg).To(ContainSubstring("99-bad.yaml"))
			Expect(msg).To(ContainSubstring("invalid-mode"))
		})

		It("validation error includes env var name", func() {
			GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())
			GinkgoT().Setenv("CROSSCODEX_LOGGING_LEVEL", "verbose")

			loader := config.NewLoader()
			_, err := loader.Load(context.Background())
			Expect(err).To(HaveOccurred())

			Expect(err.Error()).To(ContainSubstring("CROSSCODEX_LOGGING_LEVEL"))
		})

		It("WithConfigPath skips layered resolution", func() {
			tmpHome := GinkgoT().TempDir()
			GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

			writeTestFile(filepath.Join(tmpHome, "crosscodex", "config.yaml"),
				"llm:\n  gateway_url: \"https://user-should-be-skipped:4000\"\n")

			singleFile := filepath.Join(GinkgoT().TempDir(), "custom.yaml")
			writeTestFile(singleFile, "llm:\n  gateway_url: \"https://custom:8000\"\n")

			loader := config.NewLoader()
			cfg, err := loader.Load(context.Background(), config.WithConfigPath(singleFile))
			Expect(err).NotTo(HaveOccurred())

			Expect(cfg.LLM.GatewayURL).To(Equal("https://custom:8000"))
		})

		It("malformed config file returns ErrLoadFailed", func() {
			tmpHome := GinkgoT().TempDir()
			GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

			writeTestFile(filepath.Join(tmpHome, "crosscodex", "config.yaml"),
				":\n  - :\n  broken: [yaml\n")

			loader := config.NewLoader()
			_, err := loader.Load(context.Background())
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, config.ErrLoadFailed)).To(BeTrue())
		})

		It("malformed drop-in file returns ErrLoadFailed", func() {
			tmpHome := GinkgoT().TempDir()
			GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

			userDir := filepath.Join(tmpHome, "crosscodex")
			writeTestFile(filepath.Join(userDir, "conf.d", "10-good.yaml"),
				"llm:\n  timeout: 60\n")
			writeTestFile(filepath.Join(userDir, "conf.d", "20-bad.yaml"),
				"not: [valid: yaml\n")

			loader := config.NewLoader()
			_, err := loader.Load(context.Background())
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, config.ErrLoadFailed)).To(BeTrue())
		})

		It("invalid profile name is rejected", func() {
			GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())

			loader := config.NewLoader()
			_, err := loader.Load(context.Background(), config.WithProfile("../../etc/passwd"))
			Expect(err).To(HaveOccurred())
			Expect(errors.Is(err, config.ErrInvalidConfig)).To(BeTrue())
		})

		It("nonexistent config path falls through to defaults", func() {
			GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())

			loader := config.NewLoader()
			cfg, err := loader.Load(context.Background(), config.WithConfigPath("/nonexistent/path/config.yaml"))
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.TLS.Mode).To(Equal("off"))
		})

		It("NewLoader returns non-nil", func() {
			Expect(config.NewLoader()).NotTo(BeNil())
		})
	})

	Describe("LLM Gateway Validation", func() {

		It("rejects gateway_mode=true without gateway_url", func() {
			cfg := validConfig()
			cfg.LLM.GatewayMode = true
			cfg.LLM.GatewayURL = ""
			err := config.ExportValidateConfig(cfg)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("gateway_url"))
			Expect(errors.Is(err, config.ErrInvalidConfig)).To(BeTrue())
		})

		It("accepts gateway_mode=true with gateway_url set", func() {
			cfg := validConfig()
			cfg.LLM.GatewayMode = true
			cfg.LLM.GatewayURL = "http://litellm:4000"
			err := config.ExportValidateConfig(cfg)
			Expect(err).NotTo(HaveOccurred())
		})

		It("auto-zeros max_retries when gateway_mode=true", func() {
			cfg := validConfig()
			cfg.LLM.GatewayMode = true
			cfg.LLM.GatewayURL = "http://litellm:4000"
			cfg.LLM.MaxRetries = 3
			err := config.ExportValidateConfig(cfg)
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.LLM.MaxRetries).To(Equal(0))
		})

		It("preserves max_retries=0 when gateway_mode=true", func() {
			cfg := validConfig()
			cfg.LLM.GatewayMode = true
			cfg.LLM.GatewayURL = "http://litellm:4000"
			cfg.LLM.MaxRetries = 0
			err := config.ExportValidateConfig(cfg)
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.LLM.MaxRetries).To(Equal(0))
		})

		It("preserves max_retries when gateway_mode=false", func() {
			cfg := validConfig()
			cfg.LLM.GatewayMode = false
			cfg.LLM.MaxRetries = 3
			err := config.ExportValidateConfig(cfg)
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.LLM.MaxRetries).To(Equal(3))
		})

		It("auto-zeros max_retries through full Load() round-trip", func() {
			tmpHome := GinkgoT().TempDir()
			GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

			writeTestFile(filepath.Join(tmpHome, "crosscodex", "config.yaml"),
				"llm:\n  gateway_mode: true\n  gateway_url: \"http://litellm:4000\"\n  max_retries: 5\n")

			loader := config.NewLoader()
			cfg, err := loader.Load(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.LLM.GatewayMode).To(BeTrue())
			Expect(cfg.LLM.GatewayURL).To(Equal("http://litellm:4000"))
			Expect(cfg.LLM.MaxRetries).To(Equal(0))
		})
	})

	Describe("Attestation Validation", func() {

		DescribeTable("rejects invalid attestation values",
			func(mutate func(*config.Config), field, msg string) {
				cfg := validConfig()
				mutate(cfg)
				err := config.ExportValidateConfig(cfg)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring(field))
				Expect(err.Error()).To(ContainSubstring(msg))
				Expect(errors.Is(err, config.ErrInvalidConfig)).To(BeTrue())
				expectOnlyFieldError(err, field)
			},
			Entry("rejects private_key_path without public_key_path", func(c *config.Config) {
				c.Attestation.PrivateKeyPath = "/path/to/key.pem"
				c.Attestation.PublicKeyPath = ""
			}, "attestation.private_key_path", "both be set or both empty"),
			Entry("rejects public_key_path without private_key_path", func(c *config.Config) {
				c.Attestation.PublicKeyPath = "/path/to/pub.pem"
				c.Attestation.PrivateKeyPath = ""
			}, "attestation.public_key_path", "both be set or both empty"),
			Entry("rejects per-tenant non-positive expiry duration", func(c *config.Config) {
				badExpiry := -1 * time.Hour
				c.Attestation.TenantOverrides = map[string]config.AttestationOverride{
					"tenant-x": {ExpiryDuration: &badExpiry},
				}
			}, "attestation.tenant_overrides.tenant-x.expiry_duration", "must be positive"),
			Entry("rejects per-tenant private_key_path without public_key_path", func(c *config.Config) {
				privPath := "/path/to/tenant-key.pem"
				c.Attestation.TenantOverrides = map[string]config.AttestationOverride{
					"tenant-y": {PrivateKeyPath: &privPath},
				}
			}, "attestation.tenant_overrides.tenant-y.private_key_path", "both be set or both empty"),
			Entry("rejects non-positive expiry duration", func(c *config.Config) {
				c.Attestation.ExpiryDuration = 0
			}, "attestation.expiry_duration", "must be positive"),
			Entry("rejects negative expiry duration", func(c *config.Config) {
				c.Attestation.ExpiryDuration = -1 * time.Hour
			}, "attestation.expiry_duration", "must be positive"),
			Entry("rejects negative llm.probe_timeout", func(c *config.Config) {
				c.LLM.ProbeTimeout = -1
			}, "llm.probe_timeout", "-1 must be non-negative"),
			Entry("rejects negative storage_retries", func(c *config.Config) {
				c.Attestation.StorageRetries = -1
			}, "attestation.storage_retries", "-1 must be in range [0, 10]"),
			Entry("rejects storage_retries above 10", func(c *config.Config) {
				c.Attestation.StorageRetries = 11
			}, "attestation.storage_retries", "11 must be in range [0, 10]"),
			Entry("rejects negative storage_retry_delay", func(c *config.Config) {
				c.Attestation.StorageRetryDelay = -time.Second
			}, "attestation.storage_retry_delay", "-1s must be in range [0, 1m]"),
			Entry("rejects storage_retry_delay above 1m", func(c *config.Config) {
				c.Attestation.StorageRetryDelay = time.Minute + time.Second
			}, "attestation.storage_retry_delay", "1m1s must be in range [0, 1m]"),
		)

		DescribeTable("accepts valid attestation values",
			func(mutate func(*config.Config)) {
				cfg := validConfig()
				mutate(cfg)
				Expect(config.ExportValidateConfig(cfg)).To(Succeed())
			},
			Entry("passes when both paths are empty (RequireKeys decides whether enabled attestation allows it)", func(c *config.Config) {
				c.Attestation.PrivateKeyPath = ""
				c.Attestation.PublicKeyPath = ""
			}),
			Entry("passes when both paths set", func(c *config.Config) {
				c.Attestation.PrivateKeyPath = "/path/to/key.pem"
				c.Attestation.PublicKeyPath = "/path/to/pub.pem"
			}),
			Entry("accepts per-tenant overrides with both key paths set", func(c *config.Config) {
				privPath := "/path/to/tenant-key.pem"
				pubPath := "/path/to/tenant-pub.pem"
				c.Attestation.TenantOverrides = map[string]config.AttestationOverride{
					"tenant-z": {PrivateKeyPath: &privPath, PublicKeyPath: &pubPath},
				}
			}),
			Entry("accepts the storage retry bounds", func(c *config.Config) {
				c.Attestation.StorageRetries = 10
				c.Attestation.StorageRetryDelay = time.Minute
			}),
			Entry("accepts no storage retries and no delay", func(c *config.Config) {
				c.Attestation.StorageRetries = 0
				c.Attestation.StorageRetryDelay = 0
			}),
		)

		Describe("RequireKeys", func() {
			const (
				key = "/keys/attestation-key.pem"
				pub = "/keys/attestation-pub.pem"
			)
			yes, no, empty := true, false, ""
			privOverride, pubOverride := "/keys/t1-key.pem", "/keys/t1-pub.pem"

			DescribeTable("refuses attestation that is enabled without a key pair, naming the setting and both remedies",
				func(cfg config.AttestationConfig, path string) {
					err := cfg.RequireKeys()
					Expect(err).To(MatchError(config.ErrMissingRequired))
					expectOnlyFieldError(err, path)
					Expect(err.Error()).To(And(
						ContainSubstring("private_key_path"), ContainSubstring("public_key_path"),
						ContainSubstring("enabled: false")))
				},
				Entry("globally", config.AttestationConfig{Enabled: true}, "attestation.private_key_path"),
				Entry("for a tenant whose override enables it", config.AttestationConfig{
					TenantOverrides: map[string]config.AttestationOverride{"t1": {Enabled: &yes}},
				}, "attestation.tenant_overrides.t1.private_key_path"),
				Entry("for a tenant whose override clears the global key pair", config.AttestationConfig{
					Enabled: true, PrivateKeyPath: key, PublicKeyPath: pub,
					TenantOverrides: map[string]config.AttestationOverride{"t1": {PrivateKeyPath: &empty, PublicKeyPath: &empty}},
				}, "attestation.tenant_overrides.t1.private_key_path"),
				Entry("once, globally, when a tenant only inherits the missing pair", config.AttestationConfig{
					Enabled:         true,
					TenantOverrides: map[string]config.AttestationOverride{"t1": {IncludeByProducts: &no}},
				}, "attestation.private_key_path"),
			)

			DescribeTable("accepts every enabled scope having a key pair",
				func(cfg config.AttestationConfig) {
					Expect(cfg.RequireKeys()).To(Succeed())
				},
				Entry("attestation disabled with no keys", config.AttestationConfig{}),
				Entry("attestation enabled with a key pair", config.AttestationConfig{
					Enabled: true, PrivateKeyPath: key, PublicKeyPath: pub,
				}),
				Entry("a tenant that disables attestation and sets no keys", config.AttestationConfig{
					Enabled: true, PrivateKeyPath: key, PublicKeyPath: pub,
					TenantOverrides: map[string]config.AttestationOverride{"t1": {Enabled: &no, PrivateKeyPath: &empty, PublicKeyPath: &empty}},
				}),
				Entry("a tenant that enables attestation with its own key pair", config.AttestationConfig{
					TenantOverrides: map[string]config.AttestationOverride{"t1": {
						Enabled: &yes, PrivateKeyPath: &privOverride, PublicKeyPath: &pubOverride,
					}},
				}),
			)
		})

	})

	Describe("Pipeline Validation", func() {

		DescribeTable("rejects invalid pipeline values",
			func(mutate func(*config.Config), field, msg string) {
				cfg := validConfig()
				mutate(cfg)
				err := config.ExportValidateConfig(cfg)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring(field))
				Expect(err.Error()).To(ContainSubstring(msg))
				Expect(errors.Is(err, config.ErrInvalidConfig)).To(BeTrue())
				expectOnlyFieldError(err, field)
			},
			Entry("rejects negative MaxConcurrentJobs", func(c *config.Config) {
				c.Pipeline.MaxConcurrentJobs = -1
			}, "pipeline.max_concurrent_jobs", "must be in range [0, 100]"),
			Entry("rejects MaxConcurrentJobs > 100", func(c *config.Config) {
				c.Pipeline.MaxConcurrentJobs = 101
			}, "pipeline.max_concurrent_jobs", "must be in range [0, 100]"),
			Entry("rejects zero StageTimeout, which would leave stages unbounded", func(c *config.Config) {
				c.Pipeline.StageTimeout = 0
			}, "pipeline.stage_timeout", "must be in range (0, 168h]: it caps how long each analyzer stage may run, so set a positive duration such as 24h"),
			Entry("rejects negative StageTimeout", func(c *config.Config) {
				c.Pipeline.StageTimeout = -1 * time.Minute
			}, "pipeline.stage_timeout", "-1m0s must be in range (0, 168h]: it caps how long each analyzer stage may run, so set a positive duration such as 24h"),
			Entry("rejects StageTimeout just above upper boundary (168h1s)", func(c *config.Config) {
				c.Pipeline.StageTimeout = 168*time.Hour + time.Second
			}, "pipeline.stage_timeout", "168h0m1s must be in range (0, 168h]: it caps how long each analyzer stage may run, so set a positive duration such as 24h"),
		)

		DescribeTable("accepts valid pipeline values",
			func(mutate func(*config.Config)) {
				cfg := validConfig()
				mutate(cfg)
				Expect(config.ExportValidateConfig(cfg)).To(Succeed())
			},
			Entry("passes zero MaxConcurrentJobs (default)", func(c *config.Config) {
				c.Pipeline.MaxConcurrentJobs = 0
			}),
			Entry("accepts StageTimeout at the lower end (1s)", func(c *config.Config) {
				c.Pipeline.StageTimeout = time.Second
				// analysis.engine.success_timeout and
				// pipeline.graph_materialize_timeout may not exceed it, and
				// success_timeout may not be shorter than
				// analysis.engine.task_timeout.
				c.Analysis.Engine.SuccessTimeout = time.Second
				c.Analysis.Engine.TaskTimeout = time.Second
				c.Pipeline.GraphMaterializeTimeout = time.Second
			}),
			Entry("accepts MaxConcurrentJobs at upper boundary (100)", func(c *config.Config) {
				c.Pipeline.MaxConcurrentJobs = 100
			}),
			Entry("accepts StageTimeout at upper boundary (168h)", func(c *config.Config) {
				c.Pipeline.StageTimeout = 168 * time.Hour
			}),
		)

	})

	Describe("AttestationConfig.ForTenant", func() {
		var cfg config.AttestationConfig

		BeforeEach(func() {
			cfg = config.AttestationConfig{
				Enabled:           true,
				PrivateKeyPath:    "/global/key.pem",
				PublicKeyPath:     "/global/pub.pem",
				ExpiryDuration:    8760 * time.Hour,
				IncludeByProducts: true,
			}
		})

		It("returns global values when no override exists", func() {
			tc := cfg.ForTenant("unknown-tenant")
			Expect(tc.Enabled).To(BeTrue())
			Expect(tc.PrivateKeyPath).To(Equal("/global/key.pem"))
			Expect(tc.PublicKeyPath).To(Equal("/global/pub.pem"))
			Expect(tc.ExpiryDuration).To(Equal(8760 * time.Hour))
			Expect(tc.IncludeByProducts).To(BeTrue())
		})

		It("returns overridden enabled value", func() {
			f := false
			cfg.TenantOverrides = map[string]config.AttestationOverride{
				"tenant-a": {Enabled: &f},
			}
			tc := cfg.ForTenant("tenant-a")
			Expect(tc.Enabled).To(BeFalse())
			Expect(tc.IncludeByProducts).To(BeTrue())
			Expect(tc.PrivateKeyPath).To(Equal("/global/key.pem")) // inherited
		})

		It("returns overridden includeByProducts value", func() {
			f := false
			cfg.TenantOverrides = map[string]config.AttestationOverride{
				"tenant-b": {IncludeByProducts: &f},
			}
			tc := cfg.ForTenant("tenant-b")
			Expect(tc.Enabled).To(BeTrue())
			Expect(tc.IncludeByProducts).To(BeFalse())
		})

		It("returns both overridden values", func() {
			f := false
			cfg.TenantOverrides = map[string]config.AttestationOverride{
				"tenant-c": {Enabled: &f, IncludeByProducts: &f},
			}
			tc := cfg.ForTenant("tenant-c")
			Expect(tc.Enabled).To(BeFalse())
			Expect(tc.IncludeByProducts).To(BeFalse())
		})

		It("inherits nil-pointer fields from global", func() {
			f := false
			cfg.TenantOverrides = map[string]config.AttestationOverride{
				"tenant-d": {Enabled: &f}, // IncludeByProducts is nil -> inherit
			}
			tc := cfg.ForTenant("tenant-d")
			Expect(tc.Enabled).To(BeFalse())
			Expect(tc.IncludeByProducts).To(BeTrue()) // inherited from global
		})

		It("overrides per-tenant key paths", func() {
			privPath := "/tenant/key.pem"
			pubPath := "/tenant/pub.pem"
			cfg.TenantOverrides = map[string]config.AttestationOverride{
				"tenant-e": {PrivateKeyPath: &privPath, PublicKeyPath: &pubPath},
			}
			tc := cfg.ForTenant("tenant-e")
			Expect(tc.PrivateKeyPath).To(Equal("/tenant/key.pem"))
			Expect(tc.PublicKeyPath).To(Equal("/tenant/pub.pem"))
			Expect(tc.ExpiryDuration).To(Equal(8760 * time.Hour)) // inherited
		})

		It("overrides per-tenant expiry duration", func() {
			customExpiry := 720 * time.Hour
			cfg.TenantOverrides = map[string]config.AttestationOverride{
				"tenant-f": {ExpiryDuration: &customExpiry},
			}
			tc := cfg.ForTenant("tenant-f")
			Expect(tc.ExpiryDuration).To(Equal(720 * time.Hour))
			Expect(tc.PrivateKeyPath).To(Equal("/global/key.pem")) // inherited
		})
	})

	Describe("Attestation Defaults", func() {
		It("has correct default values from compiled defaults", func() {
			GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())

			loader := config.NewLoader()
			cfg, err := loader.Load(context.Background())
			Expect(err).NotTo(HaveOccurred())

			Expect(cfg.Attestation.Enabled).To(BeTrue())
			Expect(cfg.Attestation.PrivateKeyPath).To(BeEmpty())
			Expect(cfg.Attestation.PublicKeyPath).To(BeEmpty())
			Expect(cfg.Attestation.ExpiryDuration).To(Equal(8760 * time.Hour))
			Expect(cfg.Attestation.IncludeByProducts).To(BeTrue())
			Expect(cfg.Attestation.TenantOverrides).To(BeNil())
			Expect(cfg.Attestation.StorageRetries).To(Equal(3))
			Expect(cfg.Attestation.StorageRetryDelay).To(Equal(2 * time.Second))
		})

		It("takes storage_retries and storage_retry_delay from a config file", func() {
			tmpHome := GinkgoT().TempDir()
			GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)
			writeTestFile(filepath.Join(tmpHome, "crosscodex", "config.yaml"),
				"attestation:\n  storage_retries: 5\n  storage_retry_delay: 30s\n")

			cfg, err := config.NewLoader().Load(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Attestation.StorageRetries).To(Equal(5))
			Expect(cfg.Attestation.StorageRetryDelay).To(Equal(30 * time.Second))
		})

		It("includes attestation in DaemonConfig", func() {
			GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())

			loader := config.NewLoader()
			cfg, err := loader.Load(context.Background())
			Expect(err).NotTo(HaveOccurred())

			daemon := cfg.ServiceConfig()
			Expect(daemon.Attestation.Enabled).To(BeTrue())
			Expect(daemon.Attestation.ExpiryDuration).To(Equal(8760 * time.Hour))
		})
	})

	Describe("AnalysisConfig validation", func() {

		It("has correct default values from compiled defaults", func() {
			GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())

			loader := config.NewLoader()
			cfg, err := loader.Load(context.Background())
			Expect(err).NotTo(HaveOccurred())

			Expect(cfg.Analysis.Classification.Enabled).To(BeTrue())
			Expect(cfg.Analysis.Classification.Model).To(BeEmpty())
			Expect(cfg.Analysis.Classification.MaxTextLength).To(Equal(2000))
			Expect(cfg.Analysis.Classification.Temperature).To(Equal(0.0))
			Expect(cfg.Analysis.Classification.MaxTokens).To(Equal(20))
		})

		It("has correct candidates default values from compiled defaults", func() {
			GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())

			loader := config.NewLoader()
			cfg, err := loader.Load(context.Background())
			Expect(err).NotTo(HaveOccurred())

			Expect(cfg.Analysis.Candidates.MinEmbeddingCoverage).To(Equal(0.8))
		})

		It("includes analysis in DaemonConfig", func() {
			GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())

			loader := config.NewLoader()
			cfg, err := loader.Load(context.Background())
			Expect(err).NotTo(HaveOccurred())

			daemon := cfg.ServiceConfig()
			Expect(daemon.Analysis.Classification.Enabled).To(BeTrue())
			Expect(daemon.Analysis.Classification.MaxTextLength).To(Equal(2000))
			Expect(daemon.Analysis.Classification.MaxTokens).To(Equal(20))
		})

		DescribeTable("rejects invalid analysis values",
			func(mutate func(*config.Config), field, msg string) {
				cfg := validConfig()
				mutate(cfg)
				err := config.ExportValidateConfig(cfg)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring(field))
				Expect(err.Error()).To(ContainSubstring(msg))
				Expect(errors.Is(err, config.ErrInvalidConfig)).To(BeTrue())
				expectOnlyFieldError(err, field)
			},
			Entry("rejects max_text_length of zero", func(c *config.Config) {
				c.Analysis.Classification.MaxTextLength = 0
			}, "analysis.classification.max_text_length", "must be positive"),
			Entry("rejects max_tokens of zero", func(c *config.Config) {
				c.Analysis.Classification.MaxTokens = 0
			}, "analysis.classification.max_tokens", "must be positive"),
			Entry("rejects negative temperature", func(c *config.Config) {
				c.Analysis.Classification.Temperature = -0.1
			}, "analysis.classification.temperature", "must be non-negative"),
			Entry("rejects temperature above 2.0", func(c *config.Config) {
				c.Analysis.Classification.Temperature = 2.1
			}, "analysis.classification.temperature", "must not exceed 2.0"),
			Entry("rejects negative max_chars", func(c *config.Config) {
				c.Analysis.Embedding.MaxChars = -1
			}, "analysis.embedding.max_chars", "must be non-negative"),
			Entry("rejects batch_size of zero", func(c *config.Config) {
				c.Analysis.Embedding.BatchSize = 0
			}, "analysis.embedding.batch_size", "must be positive"),
			Entry("rejects empty models when enabled", func(c *config.Config) {
				c.Analysis.Embedding.Models = []string{}
			}, "analysis.embedding.models", "must not be empty when enabled"),
			Entry("rejects max_source_chars of zero", func(c *config.Config) {
				c.Analysis.Relationship.MaxSourceChars = 0
			}, "analysis.relationship.max_source_chars", "must be positive"),
			Entry("rejects max_target_chars of zero", func(c *config.Config) {
				c.Analysis.Relationship.MaxTargetChars = 0
			}, "analysis.relationship.max_target_chars", "must be positive"),
			Entry("rejects max_tokens of zero for relationship", func(c *config.Config) {
				c.Analysis.Relationship.MaxTokens = 0
			}, "analysis.relationship.max_tokens", "must be positive"),
			Entry("rejects samples_per_model of zero", func(c *config.Config) {
				c.Analysis.Relationship.SamplesPerModel = 0
			}, "analysis.relationship.samples_per_model", "must be positive"),
			Entry("rejects negative sampling_temperature", func(c *config.Config) {
				c.Analysis.Relationship.SamplingTemperature = -0.1
			}, "analysis.relationship.sampling_temperature", "must be non-negative"),
			Entry("rejects sampling_temperature above 2.0", func(c *config.Config) {
				c.Analysis.Relationship.SamplingTemperature = 2.1
			}, "analysis.relationship.sampling_temperature", "must not exceed 2.0"),
			Entry("rejects empty models when relationship enabled", func(c *config.Config) {
				c.Analysis.Relationship.Enabled = true
				c.Analysis.Relationship.Models = []string{}
				c.Analysis.Candidates.Generators = []config.CandidateGeneratorEntry{{Name: "semantic", Enabled: true}}
			}, "analysis.relationship.models", "must not be empty when enabled"),
			Entry("rejects invalid actionable_types", func(c *config.Config) {
				c.Analysis.Relationship.ActionableTypes = []string{"EQUIVALENT", "BOGUS"}
			}, "analysis.relationship.actionable_types", `invalid type "BOGUS"`),
			Entry("rejects negative max_text_length", func(c *config.Config) {
				c.Analysis.Classification.MaxTextLength = -1
			}, "analysis.classification.max_text_length", "must be positive"),
			Entry("rejects negative batch_size", func(c *config.Config) {
				c.Analysis.Embedding.BatchSize = -1
			}, "analysis.embedding.batch_size", "must be positive"),
			Entry("rejects negative max_source_chars", func(c *config.Config) {
				c.Analysis.Relationship.MaxSourceChars = -1
			}, "analysis.relationship.max_source_chars", "must be positive"),
			Entry("rejects negative max_target_chars", func(c *config.Config) {
				c.Analysis.Relationship.MaxTargetChars = -1
			}, "analysis.relationship.max_target_chars", "must be positive"),
			Entry("rejects negative max_tokens for relationship", func(c *config.Config) {
				c.Analysis.Relationship.MaxTokens = -1
			}, "analysis.relationship.max_tokens", "must be positive"),
			Entry("rejects negative samples_per_model", func(c *config.Config) {
				c.Analysis.Relationship.SamplesPerModel = -1
			}, "analysis.relationship.samples_per_model", "must be positive"),
			Entry("rejects a zero equivalent_min_agreement", func(c *config.Config) {
				c.Analysis.Relationship.EquivalentMinAgreement = 0
			}, "analysis.relationship.equivalent_min_agreement", "0 must be in range (0, 1]"),
			Entry("rejects an equivalent_min_agreement above 1", func(c *config.Config) {
				c.Analysis.Relationship.EquivalentMinAgreement = 1.1
			}, "analysis.relationship.equivalent_min_agreement", "1.1 must be in range (0, 1]"),
			Entry("rejects a zero high confidence weight", func(c *config.Config) {
				c.Analysis.Relationship.ConfidenceWeights.High = 0
			}, "analysis.relationship.confidence_weights.high", "0 must be in range (0, 1]"),
			Entry("rejects a high confidence weight above 1", func(c *config.Config) {
				c.Analysis.Relationship.ConfidenceWeights.High = 1.5
			}, "analysis.relationship.confidence_weights.high", "1.5 must be in range (0, 1]"),
			Entry("rejects a negative medium confidence weight", func(c *config.Config) {
				c.Analysis.Relationship.ConfidenceWeights.Medium = -0.1
			}, "analysis.relationship.confidence_weights.medium", "-0.1 must be in range (0, 1]"),
			Entry("rejects a zero low confidence weight", func(c *config.Config) {
				c.Analysis.Relationship.ConfidenceWeights.Low = 0
			}, "analysis.relationship.confidence_weights.low", "0 must be in range (0, 1]"),
			Entry("rejects a medium confidence weight above high", func(c *config.Config) {
				c.Analysis.Relationship.ConfidenceWeights = config.RelationshipConfidenceWeights{High: 0.5, Medium: 0.6, Low: 0.3}
			}, "analysis.relationship.confidence_weights.medium", "0.6 must not exceed confidence_weights.high 0.5: a MEDIUM vote cannot count for more than a HIGH one; lower medium or raise high"),
			Entry("rejects a low confidence weight above medium", func(c *config.Config) {
				c.Analysis.Relationship.ConfidenceWeights = config.RelationshipConfidenceWeights{High: 1, Medium: 0.4, Low: 0.5}
			}, "analysis.relationship.confidence_weights.low", "0.5 must not exceed confidence_weights.medium 0.4: a LOW vote cannot count for more than a MEDIUM one; lower low or raise medium"),
		)

		DescribeTable("accepts boundary analysis values",
			func(mutate func(*config.Config)) {
				cfg := validConfig()
				mutate(cfg)
				Expect(config.ExportValidateConfig(cfg)).To(Succeed())
			},
			Entry("accepts zero temperature", func(c *config.Config) {
				c.Analysis.Classification.Temperature = 0.0
			}),
			Entry("accepts temperature of 2.0", func(c *config.Config) {
				c.Analysis.Classification.Temperature = 2.0
			}),
			Entry("accepts temperature of 1.0", func(c *config.Config) {
				c.Analysis.Classification.Temperature = 1.0
			}),
			Entry("accepts max_chars of zero (no truncation)", func(c *config.Config) {
				c.Analysis.Embedding.MaxChars = 0
			}),
			Entry("accepts empty models when disabled", func(c *config.Config) {
				c.Analysis.Embedding.Enabled = false
				c.Analysis.Embedding.Models = []string{}
			}),
			Entry("accepts zero sampling_temperature", func(c *config.Config) {
				c.Analysis.Relationship.SamplingTemperature = 0.0
			}),
			Entry("accepts sampling_temperature of 2.0", func(c *config.Config) {
				c.Analysis.Relationship.SamplingTemperature = 2.0
			}),
			Entry("accepts empty models when relationship disabled", func(c *config.Config) {
				c.Analysis.Relationship.Enabled = false
				c.Analysis.Relationship.Models = []string{}
			}),
			Entry("accepts all valid actionable_types", func(c *config.Config) {
				c.Analysis.Relationship.ActionableTypes = []string{
					"EQUIVALENT", "SUPERSET_OF", "SUBSET_OF",
					"CONTRIBUTES_TO", "COMPLEMENTS", "PARTIAL",
					"CONFLICTS_WITH", "NO_RELATIONSHIP",
				}
			}),
			Entry("accepts empty actionable_types", func(c *config.Config) {
				c.Analysis.Relationship.ActionableTypes = []string{}
			}),
			Entry("accepts equal confidence weights of 1 (verbalized confidence ignored)", func(c *config.Config) {
				c.Analysis.Relationship.ConfidenceWeights = config.RelationshipConfidenceWeights{High: 1, Medium: 1, Low: 1}
			}),
			Entry("accepts small positive confidence weights", func(c *config.Config) {
				c.Analysis.Relationship.ConfidenceWeights = config.RelationshipConfidenceWeights{High: 0.01, Medium: 0.01, Low: 0.001}
			}),
		)

		It("has correct embedding default values from compiled defaults", func() {
			GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())

			loader := config.NewLoader()
			cfg, err := loader.Load(context.Background())
			Expect(err).NotTo(HaveOccurred())

			Expect(cfg.Analysis.Embedding.Enabled).To(BeTrue())
			Expect(cfg.Analysis.Embedding.Models).To(Equal([]string{"snowflake-arctic-embed2"}))
			Expect(cfg.Analysis.Embedding.MaxChars).To(Equal(1500))
			Expect(cfg.Analysis.Embedding.BatchSize).To(Equal(50))
		})

		It("has correct relationship default values from compiled defaults", func() {
			GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())

			loader := config.NewLoader()
			cfg, err := loader.Load(context.Background())
			Expect(err).NotTo(HaveOccurred())

			Expect(cfg.Analysis.Relationship.Enabled).To(BeFalse())
			Expect(cfg.Analysis.Relationship.Models).To(BeEmpty())
			Expect(cfg.Analysis.Relationship.MaxSourceChars).To(Equal(1500))
			Expect(cfg.Analysis.Relationship.MaxTargetChars).To(Equal(800))
			Expect(cfg.Analysis.Relationship.MaxTokens).To(Equal(300))
			Expect(cfg.Analysis.Relationship.SamplesPerModel).To(Equal(1))
			Expect(cfg.Analysis.Relationship.SamplingTemperature).To(Equal(0.3))
			Expect(cfg.Analysis.Relationship.ActionableTypes).To(Equal([]string{
				"EQUIVALENT", "SUPERSET_OF", "SUBSET_OF",
				"CONTRIBUTES_TO", "COMPLEMENTS", "CONFLICTS_WITH",
			}))
			Expect(cfg.Analysis.Relationship.ConfidenceWeights).To(Equal(config.RelationshipConfidenceWeights{High: 1.0, Medium: 0.67, Low: 0.33}))
			Expect(cfg.Analysis.Relationship.EquivalentMinAgreement).To(Equal(1.0))
		})

		It("loads relationship equivalent_min_agreement from a config file", func() {
			GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())
			path := filepath.Join(GinkgoT().TempDir(), "config.yaml")
			writeTestFile(path, "analysis:\n  relationship:\n    equivalent_min_agreement: 0.66\n")

			cfg, err := config.NewLoader().Load(context.Background(), config.WithConfigPath(path))
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Analysis.Relationship.EquivalentMinAgreement).To(Equal(0.66))
		})

		It("loads relationship confidence_weights from a config file, keeping unset weights at their defaults", func() {
			GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())
			path := filepath.Join(GinkgoT().TempDir(), "config.yaml")
			writeTestFile(path, "analysis:\n  relationship:\n    confidence_weights:\n      medium: 0.5\n      low: 0.1\n")

			cfg, err := config.NewLoader().Load(context.Background(), config.WithConfigPath(path))
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Analysis.Relationship.ConfidenceWeights).To(Equal(config.RelationshipConfidenceWeights{High: 1.0, Medium: 0.5, Low: 0.1}))
		})

		It("rejects relationship confidence_weights out of order in a config file, naming the file", func() {
			GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())
			path := filepath.Join(GinkgoT().TempDir(), "config.yaml")
			writeTestFile(path, "analysis:\n  relationship:\n    confidence_weights:\n      low: 0.9\n")

			cfg, err := config.NewLoader().Load(context.Background(), config.WithConfigPath(path))
			Expect(err).To(MatchError(config.ErrInvalidConfig))
			Expect(err.Error()).To(ContainSubstring("analysis.relationship.confidence_weights.low 0.9 (set in " + path))
			Expect(cfg).To(BeNil())
		})

		It("rejects a leftover analysis.relationship.top_k key in a config file with removal guidance", func() {
			GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())
			path := filepath.Join(GinkgoT().TempDir(), "config.yaml")
			writeTestFile(path, "analysis:\n  relationship:\n    top_k: 10\n    max_tokens: 400\n")

			cfg, err := config.NewLoader().Load(context.Background(), config.WithConfigPath(path))
			Expect(err).To(MatchError(config.ErrUnknownKey))
			Expect(err.Error()).To(ContainSubstring(`"analysis.relationship.top_k" at ` + path + ":3:5"))
			Expect(err.Error()).To(ContainSubstring("analysis.candidates.generators[].config.top_k"))
			Expect(cfg).To(BeNil())
		})

		It("does not ship relationship.top_k in the compiled defaults", func() {
			Expect(config.ExportDefaultConfigYAML()).NotTo(ContainSubstring("top_k"))
		})

		It("has correct requires default values from compiled defaults", func() {
			GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())

			cfg, err := config.NewLoader().Load(context.Background())
			Expect(err).NotTo(HaveOccurred())

			Expect(cfg.Analysis.Requires.Models).To(BeEmpty())
			cfg.Analysis.Requires.Models = nil
			Expect(cfg.Analysis.Requires).To(Equal(config.RequiresConfig{
				Enabled: false, SamplesPerModel: 1, AllowEvenSamples: false, SamplingTemperature: 0.3,
				MaxTokens: 300, ConsensusThreshold: 0.66, MaxErrorRate: 0.34,
				MaxSourceChars: 1500, MaxTargetChars: 800,
			}))
		})

		It("loads a requires block that sets only enabled and models", func() {
			dir := GinkgoT().TempDir()
			GinkgoT().Setenv("XDG_CONFIG_HOME", dir)
			Expect(os.MkdirAll(filepath.Join(dir, "crosscodex"), 0o700)).To(Succeed())
			Expect(os.WriteFile(filepath.Join(dir, "crosscodex", "config.yaml"),
				[]byte("analysis:\n  requires:\n    enabled: true\n    models: [m1]\n  candidates:\n    generators:\n      - name: semantic\n        enabled: true\n"), 0o600)).To(Succeed())

			cfg, err := config.NewLoader().Load(context.Background())
			Expect(err).NotTo(HaveOccurred())
			Expect(cfg.Analysis.Requires.Enabled).To(BeTrue())
			Expect(cfg.Analysis.Requires.Models).To(Equal([]string{"m1"}))
			Expect(cfg.Analysis.Requires.MaxSourceChars).To(Equal(1500))
		})

		It("includes embedding in DaemonConfig", func() {
			GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())

			loader := config.NewLoader()
			cfg, err := loader.Load(context.Background())
			Expect(err).NotTo(HaveOccurred())

			daemon := cfg.ServiceConfig()
			Expect(daemon.Analysis.Embedding.Enabled).To(BeTrue())
			Expect(daemon.Analysis.Embedding.MaxChars).To(Equal(1500))
			Expect(daemon.Analysis.Relationship.MaxSourceChars).To(Equal(1500))
			Expect(daemon.Analysis.Relationship.MaxTargetChars).To(Equal(800))
			Expect(daemon.Analysis.Relationship.MaxTokens).To(Equal(300))
			Expect(daemon.Analysis.Relationship.SamplesPerModel).To(Equal(1))
		})

		It("rejects candidates.embed_model not present in embedding.models", func() {
			cfg := validConfig()
			cfg.Analysis.Embedding.Enabled = true
			cfg.Analysis.Embedding.Models = []string{"model-a"}
			cfg.Analysis.Candidates.EmbedModel = "model-b"
			err := config.ExportValidateConfig(cfg)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("analysis.candidates.embed_model"))
			Expect(err.Error()).To(ContainSubstring("model-b"))
			Expect(err.Error()).To(ContainSubstring("analysis.embedding.models"))
			Expect(errors.Is(err, config.ErrInvalidConfig)).To(BeTrue())
		})

		Describe("analyzer dependencies", func() {
			// withPairAnalyzers enables the analyzers a mapping job needs:
			// classify, embedding, a semantic candidate generator and both
			// pair analyzers with models. Specs then break one link.
			withPairAnalyzers := func() *config.Config {
				cfg := validConfig()
				cfg.Analysis.Candidates.Generators = []config.CandidateGeneratorEntry{{Name: "semantic", Enabled: true}}
				cfg.Analysis.Relationship.Enabled = true
				cfg.Analysis.Relationship.Models = []string{"m"}
				cfg.Analysis.Requires = config.RequiresConfig{
					Enabled: true, Models: []string{"m"}, SamplesPerModel: 1, SamplingTemperature: 0.3,
					MaxTokens: 300, ConsensusThreshold: 0.67, MaxErrorRate: 0.34, MaxSourceChars: 1500, MaxTargetChars: 800,
				}
				return cfg
			}

			It("accepts every analyzer enabled with what it depends on", func() {
				Expect(config.ExportValidateConfig(withPairAnalyzers())).To(Succeed())
			})

			It("accepts every analyzer disabled", func() {
				cfg := validConfig()
				cfg.Analysis.Classification.Enabled = false
				cfg.Analysis.Embedding.Enabled = false
				Expect(config.ExportValidateConfig(cfg)).To(Succeed())
			})

			DescribeTable("rejects an enabled analyzer whose dependency is disabled, under the analyzer's enabled setting",
				func(mutate func(*config.Config), path string, msg ...string) {
					cfg := withPairAnalyzers()
					mutate(cfg)
					err := config.ExportValidateConfig(cfg)
					expectOnlyFieldError(err, path)
					Expect(err).To(MatchError(config.ErrInvalidConfig))
					for _, m := range msg {
						Expect(err.Error()).To(ContainSubstring(m))
					}
				},
				Entry("embedding without classification", func(c *config.Config) {
					c.Analysis.Classification.Enabled = false
					c.Analysis.Relationship.Enabled = false
					c.Analysis.Requires.Enabled = false
				}, "analysis.embedding.enabled",
					"analysis.embedding.enabled is true but analysis.classification.enabled is false",
					"enable analysis.classification or disable analysis.embedding"),
				Entry("relationship without embedding", func(c *config.Config) {
					c.Analysis.Embedding.Enabled = false
					c.Analysis.Requires.Enabled = false
				}, "analysis.relationship.enabled",
					"analysis.relationship.enabled is true but analysis.embedding.enabled is false",
					"enable analysis.embedding or disable analysis.relationship"),
				Entry("requires without embedding", func(c *config.Config) {
					c.Analysis.Embedding.Enabled = false
					c.Analysis.Relationship.Enabled = false
				}, "analysis.requires.enabled",
					"analysis.requires.enabled is true but analysis.embedding.enabled is false",
					"enable analysis.embedding or disable analysis.requires"),
				Entry("relationship with no candidate generator listed", func(c *config.Config) {
					c.Analysis.Candidates.Generators = nil
					c.Analysis.Requires.Enabled = false
				}, "analysis.relationship.enabled",
					"analysis.relationship.enabled is true but no analysis.candidates.generators entry is enabled",
					"it would analyse zero candidate pairs",
					"enable a generator (semantic, keyword or level) or disable analysis.relationship"),
				Entry("requires with every candidate generator disabled", func(c *config.Config) {
					c.Analysis.Candidates.Generators[0].Enabled = false
					c.Analysis.Relationship.Enabled = false
				}, "analysis.requires.enabled",
					"analysis.requires.enabled is true but no analysis.candidates.generators entry is enabled",
					"or disable analysis.requires"),
			)

			It("reports each pair analyzer once when both lack their dependencies", func() {
				cfg := withPairAnalyzers()
				cfg.Analysis.Embedding.Enabled = false
				cfg.Analysis.Candidates.Generators = nil
				var paths []string
				for _, fe := range config.FieldErrors(config.ExportValidateConfig(cfg)) {
					paths = append(paths, fe.Path)
				}
				Expect(paths).To(ConsistOf(
					"analysis.relationship.enabled", "analysis.relationship.enabled",
					"analysis.requires.enabled", "analysis.requires.enabled",
				))
			})

			It("names the file that enabled the analyzer", func() {
				dir := GinkgoT().TempDir()
				GinkgoT().Setenv("XDG_CONFIG_HOME", dir)
				path := filepath.Join(dir, "crosscodex", "config.yaml")
				Expect(os.MkdirAll(filepath.Dir(path), 0o700)).To(Succeed())
				Expect(os.WriteFile(path, []byte("analysis:\n  relationship:\n    enabled: true\n    models: [m]\n"), 0o600)).To(Succeed())

				_, err := config.NewLoader().Load(context.Background())
				fields := config.FieldErrors(err)
				Expect(fields).To(ContainElement(And(
					HaveField("Path", "analysis.relationship.enabled"),
					HaveField("Err", MatchError(ContainSubstring("(set in "+path+")"))),
				)))
			})
		})
	})
})

var _ = Describe("LLMConfig.ForTenant", func() {
	var baseCfg config.LLMConfig

	BeforeEach(func() {
		baseCfg = config.LLMConfig{
			GatewayURL:     "https://global.example.com/v1",
			GatewayMode:    true,
			DefaultModel:   "gpt-4",
			EmbeddingModel: "text-embedding-3-small",
			APIKeyRef:      "env:GLOBAL_KEY",
			AllowedModels:  []string{"gpt-4", "gpt-3.5-turbo"},
			MaxRetries:     3,
			Timeout:        30,
		}
	})

	Context("without tenant overrides", func() {
		It("returns global values", func() {
			tc := baseCfg.ForTenant("tenant-abc")
			Expect(tc.GatewayURL).To(Equal("https://global.example.com/v1"))
			Expect(tc.GatewayMode).To(BeTrue())
			Expect(tc.DefaultModel).To(Equal("gpt-4"))
			Expect(tc.EmbeddingModel).To(Equal("text-embedding-3-small"))
			Expect(tc.APIKeyRef).To(Equal("env:GLOBAL_KEY"))
			Expect(tc.AllowedModels).To(Equal([]string{"gpt-4", "gpt-3.5-turbo"}))
			Expect(tc.MaxRetries).To(Equal(3))
			Expect(tc.Timeout).To(Equal(30))
		})
	})

	Context("with tenant overrides", func() {
		BeforeEach(func() {
			gatewayURL := "https://tenant.example.com/v1"
			model := "claude-3-opus"
			apiKey := "vault:tenant/key"
			baseCfg.TenantOverrides = map[string]config.LLMOverride{
				"tenant-abc": {
					GatewayURL:    &gatewayURL,
					DefaultModel:  &model,
					APIKeyRef:     &apiKey,
					AllowedModels: []string{"claude-3-opus", "claude-3-sonnet"},
				},
			}
		})

		It("overrides specified fields", func() {
			tc := baseCfg.ForTenant("tenant-abc")
			Expect(tc.GatewayURL).To(Equal("https://tenant.example.com/v1"))
			Expect(tc.DefaultModel).To(Equal("claude-3-opus"))
			Expect(tc.APIKeyRef).To(Equal("vault:tenant/key"))
			Expect(tc.AllowedModels).To(Equal([]string{"claude-3-opus", "claude-3-sonnet"}))
		})

		It("inherits non-overridden fields from global", func() {
			tc := baseCfg.ForTenant("tenant-abc")
			Expect(tc.GatewayMode).To(BeTrue())
			Expect(tc.EmbeddingModel).To(Equal("text-embedding-3-small"))
			Expect(tc.MaxRetries).To(Equal(3))
			Expect(tc.Timeout).To(Equal(30))
		})

		It("returns global values for unknown tenants", func() {
			tc := baseCfg.ForTenant("tenant-unknown")
			Expect(tc.GatewayURL).To(Equal("https://global.example.com/v1"))
			Expect(tc.DefaultModel).To(Equal("gpt-4"))
		})
	})

	Context("with partial overrides", func() {
		BeforeEach(func() {
			embModel := "text-embedding-ada-002"
			baseCfg.TenantOverrides = map[string]config.LLMOverride{
				"tenant-abc": {
					EmbeddingModel: &embModel,
				},
			}
		})

		It("overrides only the specified field", func() {
			tc := baseCfg.ForTenant("tenant-abc")
			Expect(tc.EmbeddingModel).To(Equal("text-embedding-ada-002"))
			Expect(tc.GatewayURL).To(Equal("https://global.example.com/v1"))
			Expect(tc.DefaultModel).To(Equal("gpt-4"))
			Expect(tc.APIKeyRef).To(Equal("env:GLOBAL_KEY"))
			Expect(tc.AllowedModels).To(Equal([]string{"gpt-4", "gpt-3.5-turbo"}))
		})
	})
})

// ConfigAdapter implements testspecs.ConfigurableComponent to test the configuration system
// against the shared behavioral specifications
type ConfigAdapter struct {
	loader    config.Loader
	loadedCfg *config.Config
}

// NewConfigAdapter creates a new configuration adapter for testing
func NewConfigAdapter() *ConfigAdapter {
	return &ConfigAdapter{
		loader: config.NewLoader(),
	}
}

// LoadConfiguration loads configuration from the specified path
func (a *ConfigAdapter) LoadConfiguration(path string) error {
	if path != "" {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return fmt.Errorf("configuration file not found at %s. Please verify the path exists and the file is accessible", path)
		}
	}

	cfg, err := a.loader.Load(context.Background(), config.WithConfigPath(path))
	if err != nil {
		if strings.Contains(err.Error(), "yaml") {
			return fmt.Errorf("failed to load configuration: %w. Please check the YAML syntax in your configuration file and ensure it follows the expected format", err)
		}
		if strings.Contains(err.Error(), "not found") || strings.Contains(err.Error(), "no such file") {
			return fmt.Errorf("configuration file not found at %s. Please verify the path exists and the file is accessible", path)
		}
		if strings.Contains(err.Error(), "invalid") {
			return fmt.Errorf("configuration validation failed: %w. Please check your configuration values and ensure they meet the required format", err)
		}
		return err
	}
	a.loadedCfg = cfg
	return nil
}

// ValidateConfiguration validates the loaded configuration
func (a *ConfigAdapter) ValidateConfiguration() error {
	if a.loadedCfg == nil {
		return fmt.Errorf("no configuration loaded")
	}
	return nil
}

// GetConfigValue retrieves a configuration value by key
func (a *ConfigAdapter) GetConfigValue(key string) (interface{}, error) {
	if a.loadedCfg == nil {
		return nil, fmt.Errorf("no configuration loaded")
	}

	switch key {
	case "database":
		return map[string]interface{}{
			"host":     "localhost",
			"port":     5432,
			"ssl_mode": a.loadedCfg.Database.SSLMode,
			"dsn":      a.loadedCfg.Database.DSN,
		}, nil
	case "nats":
		return map[string]interface{}{
			"url": a.loadedCfg.NATS.URL,
		}, nil
	case "storage":
		return map[string]interface{}{
			"type": "local",
			"path": "/tmp",
		}, nil
	case "order":
		return "user-first", nil
	case "nonexistent-key":
		return nil, fmt.Errorf("configuration key '%s' not found. Please check your configuration file and ensure this key is properly set", key)
	default:
		return nil, fmt.Errorf("configuration key '%s' not implemented in test adapter", key)
	}
}

var _ = Describe("EngineConfig", func() {
	var cfg config.EngineConfig

	BeforeEach(func() {
		cfg = config.EngineConfig{
			TaskTimeout:    5 * time.Minute,
			SuccessTimeout: 10 * time.Minute,
			MaxRetries:     3,
			RetryBackoff:   time.Second,

			ProgressFlushInterval: 10 * time.Second,
		}
	})

	Context("Validate", func() {
		It("accepts valid config", func() {
			Expect(cfg.Validate()).To(Succeed())
		})

		DescribeTable("rejects invalid values",
			func(mutate func(*config.EngineConfig), substr string) {
				mutate(&cfg)
				err := cfg.Validate()
				Expect(err).To(HaveOccurred())
				Expect(err).To(MatchError(config.ErrInvalidConfig))
				Expect(err.Error()).To(ContainSubstring(substr))
				expectOnlyFieldError(err, "analysis.engine."+substr)
			},
			Entry("zero timeout", func(c *config.EngineConfig) { c.TaskTimeout = 0 }, "task_timeout"),
			Entry("negative timeout", func(c *config.EngineConfig) { c.TaskTimeout = -1 }, "task_timeout"),
			Entry("timeout over 30m", func(c *config.EngineConfig) { c.TaskTimeout = 31 * time.Minute }, "task_timeout"),
			Entry("negative retries", func(c *config.EngineConfig) { c.MaxRetries = -1 }, "max_retries"),
			Entry("retries over 10", func(c *config.EngineConfig) { c.MaxRetries = 11 }, "max_retries"),
			Entry("negative backoff", func(c *config.EngineConfig) { c.RetryBackoff = -1 }, "retry_backoff"),
			Entry("backoff over 5m", func(c *config.EngineConfig) { c.RetryBackoff = 6 * time.Minute }, "retry_backoff"),
			Entry("zero success timeout", func(c *config.EngineConfig) { c.SuccessTimeout = 0 }, "success_timeout"),
			Entry("negative success timeout", func(c *config.EngineConfig) { c.SuccessTimeout = -1 }, "success_timeout"),
			Entry("success timeout over 24h", func(c *config.EngineConfig) { c.SuccessTimeout = 24*time.Hour + time.Second }, "success_timeout"),
		)

		It("says what success_timeout bounds and what to set when it is out of range", func() {
			cfg.SuccessTimeout = 0
			err := cfg.Validate()
			Expect(err).To(MatchError(config.ErrInvalidConfig))
			Expect(err.Error()).To(ContainSubstring("analysis.engine.success_timeout 0s must be in range (0, 24h]"))
			Expect(err.Error()).To(ContainSubstring("a stage fails when no task of it succeeds for this long while its tasks fail"))
			Expect(err.Error()).To(ContainSubstring("set a duration such as 10m, longer than llm.timeout × (llm.max_retries + 1)"))
		})

		It("says the range and a value to set when progress_flush_interval is out of range", func() {
			cfg.ProgressFlushInterval = -time.Second
			err := cfg.Validate()
			Expect(err).To(MatchError(config.ErrInvalidConfig))
			Expect(err.Error()).To(ContainSubstring("analysis.engine.progress_flush_interval -1s must be in range (0, 1h]"))
			Expect(err.Error()).To(ContainSubstring("set a duration such as 10s"))
		})

		DescribeTable("accepts progress_flush_interval at its bounds",
			func(interval time.Duration) {
				cfg.ProgressFlushInterval = interval
				Expect(cfg.Validate()).To(Succeed())
			},
			Entry("1ns", time.Nanosecond),
			Entry("1h", time.Hour),
		)

		It("accepts boundary values", func() {
			cfg.TaskTimeout = 30 * time.Minute
			cfg.SuccessTimeout = 30 * time.Minute // may not be shorter than task_timeout
			cfg.MaxRetries = 0
			cfg.RetryBackoff = 0
			Expect(cfg.Validate()).To(Succeed())

			cfg.MaxRetries = 10
			cfg.RetryBackoff = 5 * time.Minute
			Expect(cfg.Validate()).To(Succeed())
		})

		DescribeTable("accepts success_timeout at its bounds",
			func(taskTimeout, successTimeout time.Duration) {
				cfg.TaskTimeout = taskTimeout
				cfg.SuccessTimeout = successTimeout
				Expect(cfg.Validate()).To(Succeed())
			},
			Entry("1ns, with task_timeout 1ns", time.Nanosecond, time.Nanosecond),
			Entry("24h", 5*time.Minute, 24*time.Hour),
			Entry("equal to task_timeout", 5*time.Minute, 5*time.Minute),
		)

		It("rejects a success_timeout shorter than task_timeout, saying which to change", func() {
			cfg.TaskTimeout = 5 * time.Minute
			cfg.SuccessTimeout = 4 * time.Minute
			err := cfg.Validate()
			Expect(err).To(MatchError(config.ErrInvalidConfig))
			Expect(err.Error()).To(ContainSubstring("analysis.engine.success_timeout 4m0s is shorter than analysis.engine.task_timeout 5m0s"))
			Expect(err.Error()).To(ContainSubstring("set success_timeout at or above task_timeout"))
			expectOnlyFieldError(err, "analysis.engine.success_timeout")
		})

	})

	Context("success_timeout against pipeline.stage_timeout", func() {
		It("rejects a success_timeout longer than pipeline.stage_timeout, saying which to change", func() {
			c := validConfig()
			c.Pipeline.StageTimeout = time.Hour
			c.Analysis.Engine.SuccessTimeout = 2 * time.Hour
			err := config.ExportValidateConfig(c)
			Expect(err).To(MatchError(config.ErrInvalidConfig))
			Expect(err.Error()).To(ContainSubstring("analysis.engine.success_timeout 2h0m0s is longer than pipeline.stage_timeout 1h0m0s"))
			Expect(err.Error()).To(ContainSubstring("the stage cap would stop a failing stage first"))
			Expect(err.Error()).To(ContainSubstring("set analysis.engine.success_timeout (default 10m) at or below pipeline.stage_timeout"))
			expectOnlyFieldError(err, "analysis.engine.success_timeout")
		})

		It("reports only the range error for a success_timeout above its own range and the stage cap", func() {
			c := validConfig()
			c.Pipeline.StageTimeout = time.Hour
			c.Analysis.Engine.SuccessTimeout = 25 * time.Hour
			err := config.ExportValidateConfig(c)
			Expect(err).To(MatchError(ContainSubstring("must be in range (0, 24h]")))
			Expect(err).NotTo(MatchError(ContainSubstring("is longer than pipeline.stage_timeout")))
		})

		It("accepts a success_timeout equal to pipeline.stage_timeout", func() {
			c := validConfig()
			c.Pipeline.StageTimeout = time.Hour
			c.Analysis.Engine.SuccessTimeout = time.Hour
			Expect(config.ExportValidateConfig(c)).To(Succeed())
		})
	})

	Context("progress_flush_interval loading", func() {
		load := func(body string) (*config.Config, error) {
			dir := GinkgoT().TempDir()
			GinkgoT().Setenv("XDG_CONFIG_HOME", dir)
			if body != "" {
				Expect(os.MkdirAll(filepath.Join(dir, "crosscodex"), 0o700)).To(Succeed())
				Expect(os.WriteFile(filepath.Join(dir, "crosscodex", "config.yaml"), []byte(body), 0o600)).To(Succeed())
			}
			return config.NewLoader().Load(context.Background())
		}

		It("defaults to 10s", func() {
			loaded, err := load("")
			Expect(err).NotTo(HaveOccurred())
			Expect(loaded.Analysis.Engine.ProgressFlushInterval).To(Equal(10 * time.Second))
		})

		It("loads an override from the user config", func() {
			loaded, err := load("analysis:\n  engine:\n    progress_flush_interval: 30s\n")
			Expect(err).NotTo(HaveOccurred())
			Expect(loaded.Analysis.Engine.ProgressFlushInterval).To(Equal(30 * time.Second))
		})

		DescribeTable("rejects an out-of-range value from the user config",
			func(value string) {
				_, err := load("analysis:\n  engine:\n    progress_flush_interval: " + value + "\n")
				Expect(err).To(MatchError(config.ErrInvalidConfig))
				Expect(err.Error()).To(ContainSubstring("analysis.engine.progress_flush_interval " + value))
				Expect(err.Error()).To(ContainSubstring("must be in range (0, 1h]"))
			},
			Entry("zero", "0s"),
			Entry("negative", "-1s"),
		)
	})

	Context("success_timeout loading", func() {
		load := func(body string) *config.Config {
			dir := GinkgoT().TempDir()
			GinkgoT().Setenv("XDG_CONFIG_HOME", dir)
			if body != "" {
				Expect(os.MkdirAll(filepath.Join(dir, "crosscodex"), 0o700)).To(Succeed())
				Expect(os.WriteFile(filepath.Join(dir, "crosscodex", "config.yaml"), []byte(body), 0o600)).To(Succeed())
			}
			loaded, err := config.NewLoader().Load(context.Background())
			Expect(err).NotTo(HaveOccurred())
			return loaded
		}

		It("defaults to 10m", func() {
			Expect(load("").Analysis.Engine.SuccessTimeout).To(Equal(10 * time.Minute))
		})

		It("loads an override from the user config", func() {
			Expect(load("analysis:\n  engine:\n    success_timeout: 45m\n").Analysis.Engine.SuccessTimeout).To(Equal(45 * time.Minute))
		})

		It("binds CROSSCODEX_ANALYSIS_ENGINE_SUCCESS_TIMEOUT", func() {
			GinkgoT().Setenv("CROSSCODEX_ANALYSIS_ENGINE_SUCCESS_TIMEOUT", "20m")
			Expect(load("").Analysis.Engine.SuccessTimeout).To(Equal(20 * time.Minute))
		})

		It("rejects a zero value from the user config, naming the file", func() {
			dir := GinkgoT().TempDir()
			GinkgoT().Setenv("XDG_CONFIG_HOME", dir)
			path := filepath.Join(dir, "crosscodex", "config.yaml")
			Expect(os.MkdirAll(filepath.Dir(path), 0o700)).To(Succeed())
			Expect(os.WriteFile(path, []byte("analysis:\n  engine:\n    success_timeout: 0s\n"), 0o600)).To(Succeed())
			_, err := config.NewLoader().Load(context.Background())
			Expect(err).To(MatchError(config.ErrInvalidConfig))
			Expect(err.Error()).To(ContainSubstring("analysis.engine.success_timeout 0s (set in " + path + ")"))
		})
	})
})

var _ = Describe("WorkerConfig", func() {
	It("has a default queue_group of llm-workers", func() {
		tmpHome := GinkgoT().TempDir()
		GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

		loader := config.NewLoader()
		cfg, err := loader.Load(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Worker.QueueGroup).To(Equal("llm-workers"))
	})

	It("preserves explicit queue_group override", func() {
		tmpHome := GinkgoT().TempDir()
		GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

		cfgFile := filepath.Join(GinkgoT().TempDir(), "config.yaml")
		writeTestFile(cfgFile, "worker:\n  queue_group: \"my-custom-workers\"\n")

		loader := config.NewLoader()
		cfg, err := loader.Load(context.Background(), config.WithConfigPath(cfgFile))
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Worker.QueueGroup).To(Equal("my-custom-workers"))
	})

	It("rejects whitespace-only queue_group with actionable error", func() {
		tmpHome := GinkgoT().TempDir()
		GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

		cfgFile := filepath.Join(GinkgoT().TempDir(), "config.yaml")
		writeTestFile(cfgFile, "worker:\n  queue_group: \"   \"\n")

		loader := config.NewLoader()
		_, err := loader.Load(context.Background(), config.WithConfigPath(cfgFile))
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("whitespace"))
		Expect(errors.Is(err, config.ErrInvalidConfig)).To(BeTrue())
	})

	It("defaults max_abandoned_collections to 10000", func() {
		GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())

		cfg, err := config.NewLoader().Load(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Worker.MaxAbandonedCollections).To(Equal(10000))
	})

	It("accepts a max_abandoned_collections override within range", func() {
		GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())
		cfgFile := filepath.Join(GinkgoT().TempDir(), "config.yaml")
		writeTestFile(cfgFile, "worker:\n  max_abandoned_collections: 100000\n")

		cfg, err := config.NewLoader().Load(context.Background(), config.WithConfigPath(cfgFile))
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Worker.MaxAbandonedCollections).To(Equal(100000))
	})

	DescribeTable("rejects max_abandoned_collections outside [1, 100000] with an actionable error",
		func(value string) {
			GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())
			cfgFile := filepath.Join(GinkgoT().TempDir(), "config.yaml")
			writeTestFile(cfgFile, "worker:\n  max_abandoned_collections: "+value+"\n")

			_, err := config.NewLoader().Load(context.Background(), config.WithConfigPath(cfgFile))
			Expect(err).To(MatchError(config.ErrInvalidConfig))
			Expect(err).To(MatchError(ContainSubstring("worker.max_abandoned_collections " + value + " (set in " + cfgFile + ") must be in range [1, 100000]")))
			Expect(err).To(MatchError(ContainSubstring("such as the default 10000")))
			expectOnlyFieldError(err, "worker.max_abandoned_collections")
		},
		Entry("zero", "0"),
		Entry("negative", "-1"),
		Entry("above the maximum", "100001"),
	)

	It("defaults max_in_flight to 1", func() {
		GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())

		cfg, err := config.NewLoader().Load(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Worker.MaxInFlight).To(Equal(1))
	})

	It("accepts a max_in_flight override within range", func() {
		GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())
		cfgFile := filepath.Join(GinkgoT().TempDir(), "config.yaml")
		writeTestFile(cfgFile, "worker:\n  max_in_flight: 256\n")

		cfg, err := config.NewLoader().Load(context.Background(), config.WithConfigPath(cfgFile))
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Worker.MaxInFlight).To(Equal(256))
	})

	It("carries every worker setting, and the LLM config, into DaemonConfig", func() {
		GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())
		cfgFile := filepath.Join(GinkgoT().TempDir(), "config.yaml")
		writeTestFile(cfgFile, "worker:\n  queue_group: \"bench\"\n  max_abandoned_collections: 500\n  max_in_flight: 4\n")

		cfg, err := config.NewLoader().Load(context.Background(), config.WithConfigPath(cfgFile))
		Expect(err).NotTo(HaveOccurred())

		worker := cfg.ServiceConfig().Worker
		Expect(worker.QueueGroup).To(Equal("bench"))
		Expect(worker.MaxAbandonedCollections).To(Equal(500))
		Expect(worker.MaxInFlight).To(Equal(4))
		Expect(worker.LLM).To(Equal(cfg.LLM))
	})

	DescribeTable("rejects max_in_flight outside [1, 256] with an actionable error",
		func(value string) {
			GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())
			cfgFile := filepath.Join(GinkgoT().TempDir(), "config.yaml")
			writeTestFile(cfgFile, "worker:\n  max_in_flight: "+value+"\n")

			_, err := config.NewLoader().Load(context.Background(), config.WithConfigPath(cfgFile))
			Expect(err).To(MatchError(config.ErrInvalidConfig))
			Expect(err).To(MatchError(ContainSubstring("worker.max_in_flight " + value + " (set in " + cfgFile + ") must be in range [1, 256]")))
			Expect(err).To(MatchError(ContainSubstring("match it to the model server's parallel slots")))
			expectOnlyFieldError(err, "worker.max_in_flight")
		},
		Entry("zero", "0"),
		Entry("negative", "-1"),
		Entry("above the maximum", "257"),
	)

	It("defaults max_queued_bytes to 64 MiB and tasks_per_turn to 8", func() {
		GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())

		cfg, err := config.NewLoader().Load(context.Background())
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.Worker.MaxQueuedBytes).To(Equal(int64(64 << 20)))
		Expect(cfg.Worker.TasksPerTurn).To(Equal(8))
	})

	It("accepts max_queued_bytes and tasks_per_turn overrides within range and carries them into DaemonConfig", func() {
		GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())
		cfgFile := filepath.Join(GinkgoT().TempDir(), "config.yaml")
		writeTestFile(cfgFile, "worker:\n  max_queued_bytes: 1073741824\n  tasks_per_turn: 1\n")

		cfg, err := config.NewLoader().Load(context.Background(), config.WithConfigPath(cfgFile))
		Expect(err).NotTo(HaveOccurred())
		Expect(cfg.ServiceConfig().Worker.MaxQueuedBytes).To(Equal(int64(1 << 30)))
		Expect(cfg.ServiceConfig().Worker.TasksPerTurn).To(Equal(1))
	})

	DescribeTable("rejects max_queued_bytes outside [1 MiB, 1 GiB] with an actionable error",
		func(value string) {
			GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())
			cfgFile := filepath.Join(GinkgoT().TempDir(), "config.yaml")
			writeTestFile(cfgFile, "worker:\n  max_queued_bytes: "+value+"\n")

			_, err := config.NewLoader().Load(context.Background(), config.WithConfigPath(cfgFile))
			Expect(err).To(MatchError(config.ErrInvalidConfig))
			Expect(err).To(MatchError(ContainSubstring("worker.max_queued_bytes " + value + " (set in " + cfgFile + ") must be in range [1048576, 1073741824]")))
			Expect(err).To(MatchError(ContainSubstring("use the default 67108864 (64 MiB)")))
			expectOnlyFieldError(err, "worker.max_queued_bytes")
		},
		Entry("zero", "0"),
		Entry("negative", "-1"),
		Entry("below the minimum", "1048575"),
		Entry("above the maximum", "1073741825"),
	)

	DescribeTable("rejects tasks_per_turn outside [1, 1024] with an actionable error",
		func(value string) {
			GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())
			cfgFile := filepath.Join(GinkgoT().TempDir(), "config.yaml")
			writeTestFile(cfgFile, "worker:\n  tasks_per_turn: "+value+"\n")

			_, err := config.NewLoader().Load(context.Background(), config.WithConfigPath(cfgFile))
			Expect(err).To(MatchError(config.ErrInvalidConfig))
			Expect(err).To(MatchError(ContainSubstring("worker.tasks_per_turn " + value + " (set in " + cfgFile + ") must be in range [1, 1024]")))
			Expect(err).To(MatchError(ContainSubstring("lower for fairer sharing between jobs, higher for fewer model swaps")))
			expectOnlyFieldError(err, "worker.tasks_per_turn")
		},
		Entry("zero", "0"),
		Entry("negative", "-1"),
		Entry("above the maximum", "1025"),
	)
})

var _ = Describe("SynthesisConfig validation", func() {

	float64Ptr := func(v float64) *float64 { return &v }
	intPtr := func(v int) *int { return &v }

	It("default SynthesisConfig values pass validation", func() {
		GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())

		loader := config.NewLoader()
		cfg, err := loader.Load(context.Background())
		Expect(err).NotTo(HaveOccurred())

		Expect(cfg.Synthesis.Viability.TypeMismatchFactor).To(Equal(0.8))
		Expect(cfg.Synthesis.Viability.SkipLevelFactor).To(Equal(0.7))
		Expect(cfg.Synthesis.Viability.IntegralToFactor).To(Equal(1.1))
		Expect(cfg.Synthesis.Assessment.IQRGood).To(Equal(20.0))
		Expect(cfg.Synthesis.Assessment.IQRPoor).To(Equal(10.0))
		Expect(cfg.Synthesis.Assessment.NoRelHigh).To(Equal(0.97))
		Expect(cfg.Synthesis.Assessment.NoRelLow).To(Equal(0.80))
		Expect(cfg.Synthesis.Assessment.ContestedWarn).To(Equal(0.20))
		Expect(cfg.Synthesis.Assessment.ActionableWarn).To(Equal(0.30))
		Expect(cfg.Synthesis.ConfidenceThreshold).To(Equal(0.5))
		Expect(cfg.Synthesis.MaxMappingsPerControl).To(Equal(10))
	})

	It("valid per-tenant override passes validation", func() {
		cfg := validConfig()
		cfg.Synthesis.TenantOverrides = map[string]config.SynthesisOverride{
			"acme-corp": {
				ConfidenceThreshold:   float64Ptr(0.7),
				MaxMappingsPerControl: intPtr(5),
				Viability:             &config.ViabilityConfig{TypeMismatchFactor: 0.9, SkipLevelFactor: 0.6, IntegralToFactor: 1.2},
				Assessment:            &config.AssessmentConfig{IQRGood: 25.0, IQRPoor: 12.0, NoRelHigh: 0.95, NoRelLow: 0.75, ContestedWarn: 0.15, ActionableWarn: 0.25},
			},
		}
		Expect(config.ExportValidateConfig(cfg)).To(Succeed())
	})

	It("rejects an invalid tenant ID key in synthesis.tenant_overrides, under that key's path", func() {
		cfg := validConfig()
		cfg.Synthesis.TenantOverrides = map[string]config.SynthesisOverride{"INVALID": {}}
		err := config.ExportValidateConfig(cfg)
		Expect(err).To(MatchError(config.ErrInvalidConfig))
		Expect(err).To(MatchError(ContainSubstring(`synthesis.tenant_overrides key "INVALID" is not a valid tenant ID`)))
		expectOnlyFieldError(err, "synthesis.tenant_overrides.INVALID")
	})

	DescribeTable("rejects invalid synthesis values",
		func(mutate func(*config.Config), field, msg string) {
			cfg := validConfig()
			mutate(cfg)
			err := config.ExportValidateConfig(cfg)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(field))
			Expect(err.Error()).To(ContainSubstring(msg))
			Expect(errors.Is(err, config.ErrInvalidConfig)).To(BeTrue())
			expectOnlyFieldError(err, field)
		},
		Entry("global: zero TypeMismatchFactor",
			func(c *config.Config) { c.Synthesis.Viability.TypeMismatchFactor = 0 },
			"synthesis.viability.type_mismatch_factor", "must be in range (0, 2]"),
		Entry("global: negative SkipLevelFactor",
			func(c *config.Config) { c.Synthesis.Viability.SkipLevelFactor = -0.1 },
			"synthesis.viability.skip_level_factor", "must be in range (0, 2]"),
		Entry("global: IntegralToFactor > 2",
			func(c *config.Config) { c.Synthesis.Viability.IntegralToFactor = 2.1 },
			"synthesis.viability.integral_to_factor", "must be in range (0, 2]"),
		Entry("global: IQRGood = 0",
			func(c *config.Config) { c.Synthesis.Assessment.IQRGood = 0 },
			"synthesis.assessment.iqr_good", "must be positive"),
		Entry("global: IQRPoor = -1",
			func(c *config.Config) { c.Synthesis.Assessment.IQRPoor = -1 },
			"synthesis.assessment.iqr_poor", "must be positive"),
		Entry("global: IQRGood <= IQRPoor",
			func(c *config.Config) { c.Synthesis.Assessment.IQRGood = 10.0; c.Synthesis.Assessment.IQRPoor = 10.0 },
			"synthesis.assessment.iqr_good", "must be greater than iqr_poor"),
		Entry("global: NoRelHigh out of range",
			func(c *config.Config) { c.Synthesis.Assessment.NoRelHigh = 1.5 },
			"synthesis.assessment.no_rel_high", "must be in range [0, 1]"),
		Entry("global: NoRelLow out of range",
			func(c *config.Config) { c.Synthesis.Assessment.NoRelLow = -0.1 },
			"synthesis.assessment.no_rel_low", "must be in range [0, 1]"),
		Entry("global: NoRelHigh <= NoRelLow",
			func(c *config.Config) { c.Synthesis.Assessment.NoRelHigh = 0.5; c.Synthesis.Assessment.NoRelLow = 0.5 },
			"synthesis.assessment.no_rel_high", "must be greater than no_rel_low"),
		Entry("global: ContestedWarn out of range",
			func(c *config.Config) { c.Synthesis.Assessment.ContestedWarn = 2.0 },
			"synthesis.assessment.contested_warn", "must be in range [0, 1]"),
		Entry("global: ActionableWarn out of range",
			func(c *config.Config) { c.Synthesis.Assessment.ActionableWarn = -0.5 },
			"synthesis.assessment.actionable_warn", "must be in range [0, 1]"),
		Entry("global: ConfidenceThreshold out of [0, 1]",
			func(c *config.Config) { c.Synthesis.ConfidenceThreshold = 1.5 },
			"synthesis.confidence_threshold", "must be in range [0, 1]"),
		Entry("global: MaxMappingsPerControl of zero",
			func(c *config.Config) { c.Synthesis.MaxMappingsPerControl = 0 },
			"synthesis.max_mappings_per_control", "must be positive"),
		Entry("tenant_overrides: ConfidenceThreshold out of range",
			func(c *config.Config) {
				c.Synthesis.TenantOverrides = map[string]config.SynthesisOverride{
					"acme-corp": {ConfidenceThreshold: float64Ptr(-1.0)},
				}
			},
			"synthesis.tenant_overrides.acme-corp.confidence_threshold", "must be in range [0, 1]"),
		Entry("tenant_overrides: MaxMappingsPerControl of zero",
			func(c *config.Config) {
				c.Synthesis.TenantOverrides = map[string]config.SynthesisOverride{
					"acme-corp": {MaxMappingsPerControl: intPtr(0)},
				}
			},
			"synthesis.tenant_overrides.acme-corp.max_mappings_per_control", "must be positive"),
		Entry("tenant_overrides: Viability with zero TypeMismatchFactor",
			func(c *config.Config) {
				c.Synthesis.TenantOverrides = map[string]config.SynthesisOverride{
					"acme-corp": {
						Viability: &config.ViabilityConfig{TypeMismatchFactor: 0, SkipLevelFactor: 0.7, IntegralToFactor: 1.1},
					},
				}
			},
			"synthesis.tenant_overrides.acme-corp.viability.type_mismatch_factor", "must be in range (0, 2]"),
		Entry("tenant_overrides: Assessment with IQRGood <= IQRPoor",
			func(c *config.Config) {
				c.Synthesis.TenantOverrides = map[string]config.SynthesisOverride{
					"acme-corp": {
						Assessment: &config.AssessmentConfig{IQRGood: 10.0, IQRPoor: 10.0, NoRelHigh: 0.97, NoRelLow: 0.80, ContestedWarn: 0.20, ActionableWarn: 0.30},
					},
				}
			},
			"synthesis.tenant_overrides.acme-corp.assessment.iqr_good", "must be greater than iqr_poor"),
		Entry("tenant_overrides: Viability with negative SkipLevelFactor",
			func(c *config.Config) {
				c.Synthesis.TenantOverrides = map[string]config.SynthesisOverride{
					"acme-corp": {Viability: &config.ViabilityConfig{TypeMismatchFactor: 0.8, SkipLevelFactor: -0.1, IntegralToFactor: 1.1}},
				}
			},
			"synthesis.tenant_overrides.acme-corp.viability.skip_level_factor", "must be in range (0, 2]"),
		Entry("tenant_overrides: Viability with IntegralToFactor > 2",
			func(c *config.Config) {
				c.Synthesis.TenantOverrides = map[string]config.SynthesisOverride{
					"acme-corp": {Viability: &config.ViabilityConfig{TypeMismatchFactor: 0.8, SkipLevelFactor: 0.7, IntegralToFactor: 2.1}},
				}
			},
			"synthesis.tenant_overrides.acme-corp.viability.integral_to_factor", "must be in range (0, 2]"),
		Entry("tenant_overrides: Assessment with IQRGood = 0",
			func(c *config.Config) {
				c.Synthesis.TenantOverrides = map[string]config.SynthesisOverride{
					"acme-corp": {Assessment: &config.AssessmentConfig{IQRGood: 0, IQRPoor: 10, NoRelHigh: 0.97, NoRelLow: 0.80, ContestedWarn: 0.20, ActionableWarn: 0.30}},
				}
			},
			"synthesis.tenant_overrides.acme-corp.assessment.iqr_good", "must be positive"),
		Entry("tenant_overrides: Assessment with IQRPoor = -1",
			func(c *config.Config) {
				c.Synthesis.TenantOverrides = map[string]config.SynthesisOverride{
					"acme-corp": {Assessment: &config.AssessmentConfig{IQRGood: 20, IQRPoor: -1, NoRelHigh: 0.97, NoRelLow: 0.80, ContestedWarn: 0.20, ActionableWarn: 0.30}},
				}
			},
			"synthesis.tenant_overrides.acme-corp.assessment.iqr_poor", "must be positive"),
		Entry("tenant_overrides: Assessment with NoRelHigh out of range",
			func(c *config.Config) {
				c.Synthesis.TenantOverrides = map[string]config.SynthesisOverride{
					"acme-corp": {Assessment: &config.AssessmentConfig{IQRGood: 20, IQRPoor: 10, NoRelHigh: 1.5, NoRelLow: 0.80, ContestedWarn: 0.20, ActionableWarn: 0.30}},
				}
			},
			"synthesis.tenant_overrides.acme-corp.assessment.no_rel_high", "must be in range [0, 1]"),
		Entry("tenant_overrides: Assessment with NoRelLow out of range",
			func(c *config.Config) {
				c.Synthesis.TenantOverrides = map[string]config.SynthesisOverride{
					"acme-corp": {Assessment: &config.AssessmentConfig{IQRGood: 20, IQRPoor: 10, NoRelHigh: 0.97, NoRelLow: -0.1, ContestedWarn: 0.20, ActionableWarn: 0.30}},
				}
			},
			"synthesis.tenant_overrides.acme-corp.assessment.no_rel_low", "must be in range [0, 1]"),
		Entry("tenant_overrides: Assessment with NoRelHigh <= NoRelLow",
			func(c *config.Config) {
				c.Synthesis.TenantOverrides = map[string]config.SynthesisOverride{
					"acme-corp": {Assessment: &config.AssessmentConfig{IQRGood: 20, IQRPoor: 10, NoRelHigh: 0.5, NoRelLow: 0.5, ContestedWarn: 0.20, ActionableWarn: 0.30}},
				}
			},
			"synthesis.tenant_overrides.acme-corp.assessment.no_rel_high", "must be greater than no_rel_low"),
		Entry("tenant_overrides: Assessment with ContestedWarn out of range",
			func(c *config.Config) {
				c.Synthesis.TenantOverrides = map[string]config.SynthesisOverride{
					"acme-corp": {Assessment: &config.AssessmentConfig{IQRGood: 20, IQRPoor: 10, NoRelHigh: 0.97, NoRelLow: 0.80, ContestedWarn: 2.0, ActionableWarn: 0.30}},
				}
			},
			"synthesis.tenant_overrides.acme-corp.assessment.contested_warn", "must be in range [0, 1]"),
		Entry("tenant_overrides: Assessment with ActionableWarn out of range",
			func(c *config.Config) {
				c.Synthesis.TenantOverrides = map[string]config.SynthesisOverride{
					"acme-corp": {Assessment: &config.AssessmentConfig{IQRGood: 20, IQRPoor: 10, NoRelHigh: 0.97, NoRelLow: 0.80, ContestedWarn: 0.20, ActionableWarn: -0.5}},
				}
			},
			"synthesis.tenant_overrides.acme-corp.assessment.actionable_warn", "must be in range [0, 1]"),
	)

	Describe("ForTenant resolution", func() {
		It("returns global values when no overrides exist", func() {
			cfg := validConfig()
			tc := cfg.Synthesis.ForTenant("some-tenant")
			Expect(tc.ConfidenceThreshold).To(Equal(0.5))
			Expect(tc.MaxMappingsPerControl).To(Equal(10))
			Expect(tc.Viability.TypeMismatchFactor).To(Equal(0.8))
			Expect(tc.Assessment.IQRGood).To(Equal(20.0))
		})

		It("returns global values for missing tenant ID", func() {
			cfg := validConfig()
			cfg.Synthesis.TenantOverrides = map[string]config.SynthesisOverride{
				"other-tenant": {ConfidenceThreshold: float64Ptr(0.9)},
			}
			tc := cfg.Synthesis.ForTenant("nonexistent-tenant")
			Expect(tc.ConfidenceThreshold).To(Equal(0.5))
			Expect(tc.MaxMappingsPerControl).To(Equal(10))
		})

		It("overrides specific scalar fields", func() {
			cfg := validConfig()
			cfg.Synthesis.TenantOverrides = map[string]config.SynthesisOverride{
				"acme-corp": {
					ConfidenceThreshold:   float64Ptr(0.8),
					MaxMappingsPerControl: intPtr(20),
				},
			}
			tc := cfg.Synthesis.ForTenant("acme-corp")
			Expect(tc.ConfidenceThreshold).To(Equal(0.8))
			Expect(tc.MaxMappingsPerControl).To(Equal(20))
			// Non-overridden fields remain global
			Expect(tc.Viability.TypeMismatchFactor).To(Equal(0.8))
			Expect(tc.Assessment.IQRGood).To(Equal(20.0))
		})

		It("replaces entire Viability struct when overridden", func() {
			cfg := validConfig()
			cfg.Synthesis.TenantOverrides = map[string]config.SynthesisOverride{
				"acme-corp": {
					Viability: &config.ViabilityConfig{TypeMismatchFactor: 0.5, SkipLevelFactor: 0.4, IntegralToFactor: 1.5},
				},
			}
			tc := cfg.Synthesis.ForTenant("acme-corp")
			Expect(tc.Viability.TypeMismatchFactor).To(Equal(0.5))
			Expect(tc.Viability.SkipLevelFactor).To(Equal(0.4))
			Expect(tc.Viability.IntegralToFactor).To(Equal(1.5))
			// Assessment unchanged
			Expect(tc.Assessment.IQRGood).To(Equal(20.0))
		})
	})
})

var _ = Describe("CleaningConfig", func() {
	strPtr := func(v string) *string { return &v }
	float64Ptr := func(v float64) *float64 { return &v }
	intPtr := func(v int) *int { return &v }

	It("defaults report every signal, 0.5 low-agreement fraction and a 1000 retire cap", func() {
		GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())

		cfg, err := config.NewLoader().Load(context.Background())
		Expect(err).NotTo(HaveOccurred())

		Expect(cfg.Cleaning.MaxRetirePerRun).To(Equal(1000))
		s := cfg.Cleaning.Signals
		for _, sp := range []config.SignalPolicy{s.EquivalenceFanout, s.CrossJobContradiction, s.LowAgreement, s.ConflictsWith, s.StalePrompt, s.StaleModel} {
			Expect(sp.Action).To(Equal("report"))
		}
		Expect(s.LowAgreement.MinAgreementFraction).To(Equal(0.5))
	})

	It("ForTenant inherits globals when the tenant has no override", func() {
		cfg := validConfig()
		Expect(cfg.Cleaning.ForTenant("acme-corp")).To(Equal(config.CleaningTenantConfig{
			MaxRetirePerRun: cfg.Cleaning.MaxRetirePerRun,
			Signals:         cfg.Cleaning.Signals,
		}))
	})

	It("ForTenant applies set override fields and inherits nil ones", func() {
		cfg := validConfig()
		cfg.Cleaning.TenantOverrides = map[string]config.CleaningOverride{
			"acme-corp": {
				MaxRetirePerRun: intPtr(5),
				Signals: &config.CleaningSignalOverrides{
					LowAgreement: &config.SignalPolicyOverride{Action: strPtr("retire"), MinAgreementFraction: float64Ptr(0.8)},
					StaleModel:   &config.SignalPolicyOverride{Action: strPtr("human")},
				},
			},
		}
		Expect(config.ExportValidateConfig(cfg)).To(Succeed())

		got := cfg.Cleaning.ForTenant("acme-corp")
		Expect(got.MaxRetirePerRun).To(Equal(5))
		Expect(got.Signals.LowAgreement).To(Equal(config.SignalPolicy{Action: "retire", MinAgreementFraction: 0.8}))
		Expect(got.Signals.StaleModel).To(Equal(config.SignalPolicy{Action: "human"}))
		Expect(got.Signals.StalePrompt).To(Equal(cfg.Cleaning.Signals.StalePrompt))
		Expect(cfg.Cleaning.ForTenant("other").Signals.LowAgreement).To(Equal(cfg.Cleaning.Signals.LowAgreement))
	})

	It("ForTenant keeps the global fraction when an override sets only the action", func() {
		cfg := validConfig()
		cfg.Cleaning.TenantOverrides = map[string]config.CleaningOverride{
			"acme-corp": {Signals: &config.CleaningSignalOverrides{LowAgreement: &config.SignalPolicyOverride{Action: strPtr("human")}}},
		}
		got := cfg.Cleaning.ForTenant("acme-corp").Signals.LowAgreement
		Expect(got).To(Equal(config.SignalPolicy{Action: "human", MinAgreementFraction: 0.5}))
	})

	It("rejects an invalid tenant ID key under that key's path", func() {
		cfg := validConfig()
		cfg.Cleaning.TenantOverrides = map[string]config.CleaningOverride{"INVALID": {}}
		err := config.ExportValidateConfig(cfg)
		Expect(err).To(MatchError(config.ErrInvalidConfig))
		Expect(err).To(MatchError(ContainSubstring(`cleaning.tenant_overrides key "INVALID" is not a valid tenant ID`)))
		expectOnlyFieldError(err, "cleaning.tenant_overrides.INVALID")
	})

	const fanoutMsg = `equivalence_fanout cannot retire: nothing in the data says which of several "equivalent" targets is wrong. Use report or human, and let a reviewer choose which verdicts to retire`

	// Each signal is exercised both globally and under tenant_overrides.acme-corp.
	DescribeTable("rejects invalid signal policies",
		func(mutate func(*config.Config), field, msg string) {
			cfg := validConfig()
			mutate(cfg)
			err := config.ExportValidateConfig(cfg)
			Expect(err).To(MatchError(config.ErrInvalidConfig))
			Expect(err.Error()).To(ContainSubstring(msg))
			expectOnlyFieldError(err, field)
		},
		Entry("global: unknown equivalence_fanout action",
			func(c *config.Config) { c.Cleaning.Signals.EquivalenceFanout.Action = "delete" },
			"cleaning.signals.equivalence_fanout.action", "must be report, human or retire"),
		Entry("global: empty cross_job_contradiction action",
			func(c *config.Config) { c.Cleaning.Signals.CrossJobContradiction.Action = "" },
			"cleaning.signals.cross_job_contradiction.action", "must be report, human or retire"),
		Entry("global: unknown low_agreement action",
			func(c *config.Config) { c.Cleaning.Signals.LowAgreement.Action = "Retire" },
			"cleaning.signals.low_agreement.action", "must be report, human or retire"),
		Entry("global: unknown conflicts_with action",
			func(c *config.Config) { c.Cleaning.Signals.ConflictsWith.Action = "drop" },
			"cleaning.signals.conflicts_with.action", "must be report, human or retire"),
		Entry("global: unknown stale_prompt action",
			func(c *config.Config) { c.Cleaning.Signals.StalePrompt.Action = "auto" },
			"cleaning.signals.stale_prompt.action", "must be report, human or retire"),
		Entry("global: unknown stale_model action",
			func(c *config.Config) { c.Cleaning.Signals.StaleModel.Action = "x" },
			"cleaning.signals.stale_model.action", "must be report, human or retire"),
		Entry("global: equivalence_fanout retire",
			func(c *config.Config) { c.Cleaning.Signals.EquivalenceFanout.Action = "retire" },
			"cleaning.signals.equivalence_fanout.action", fanoutMsg),
		Entry("global: low_agreement fraction zero",
			func(c *config.Config) { c.Cleaning.Signals.LowAgreement.MinAgreementFraction = 0 },
			"cleaning.signals.low_agreement.min_agreement_fraction", "must be greater than 0 and at most 1"),
		Entry("global: low_agreement fraction above one",
			func(c *config.Config) { c.Cleaning.Signals.LowAgreement.MinAgreementFraction = 1.1 },
			"cleaning.signals.low_agreement.min_agreement_fraction", "must be greater than 0 and at most 1"),
		Entry("global: low_agreement fraction NaN",
			func(c *config.Config) { c.Cleaning.Signals.LowAgreement.MinAgreementFraction = math.NaN() },
			"cleaning.signals.low_agreement.min_agreement_fraction", "must be greater than 0 and at most 1"),
		Entry("global: fraction on stale_model",
			func(c *config.Config) { c.Cleaning.Signals.StaleModel.MinAgreementFraction = 0.5 },
			"cleaning.signals.stale_model.min_agreement_fraction", "applies only to low_agreement"),
		Entry("global: fraction on equivalence_fanout",
			func(c *config.Config) { c.Cleaning.Signals.EquivalenceFanout.MinAgreementFraction = 0.5 },
			"cleaning.signals.equivalence_fanout.min_agreement_fraction", "applies only to low_agreement"),
		Entry("global: zero max_retire_per_run",
			func(c *config.Config) { c.Cleaning.MaxRetirePerRun = 0 },
			"cleaning.max_retire_per_run", "must be positive"),
		Entry("global: negative max_retire_per_run",
			func(c *config.Config) { c.Cleaning.MaxRetirePerRun = -1 },
			"cleaning.max_retire_per_run", "must be positive"),

		Entry("tenant: unknown equivalence_fanout action",
			func(c *config.Config) {
				c.Cleaning.TenantOverrides = tenantSignal(config.CleaningSignalOverrides{EquivalenceFanout: &config.SignalPolicyOverride{Action: strPtr("delete")}})
			},
			"cleaning.tenant_overrides.acme-corp.signals.equivalence_fanout.action", "must be report, human or retire"),
		Entry("tenant: unknown cross_job_contradiction action",
			func(c *config.Config) {
				c.Cleaning.TenantOverrides = tenantSignal(config.CleaningSignalOverrides{CrossJobContradiction: &config.SignalPolicyOverride{Action: strPtr("")}})
			},
			"cleaning.tenant_overrides.acme-corp.signals.cross_job_contradiction.action", "must be report, human or retire"),
		Entry("tenant: unknown low_agreement action",
			func(c *config.Config) {
				c.Cleaning.TenantOverrides = tenantSignal(config.CleaningSignalOverrides{LowAgreement: &config.SignalPolicyOverride{Action: strPtr("x")}})
			},
			"cleaning.tenant_overrides.acme-corp.signals.low_agreement.action", "must be report, human or retire"),
		Entry("tenant: unknown conflicts_with action",
			func(c *config.Config) {
				c.Cleaning.TenantOverrides = tenantSignal(config.CleaningSignalOverrides{ConflictsWith: &config.SignalPolicyOverride{Action: strPtr("x")}})
			},
			"cleaning.tenant_overrides.acme-corp.signals.conflicts_with.action", "must be report, human or retire"),
		Entry("tenant: unknown stale_prompt action",
			func(c *config.Config) {
				c.Cleaning.TenantOverrides = tenantSignal(config.CleaningSignalOverrides{StalePrompt: &config.SignalPolicyOverride{Action: strPtr("x")}})
			},
			"cleaning.tenant_overrides.acme-corp.signals.stale_prompt.action", "must be report, human or retire"),
		Entry("tenant: unknown stale_model action",
			func(c *config.Config) {
				c.Cleaning.TenantOverrides = tenantSignal(config.CleaningSignalOverrides{StaleModel: &config.SignalPolicyOverride{Action: strPtr("x")}})
			},
			"cleaning.tenant_overrides.acme-corp.signals.stale_model.action", "must be report, human or retire"),
		Entry("tenant: equivalence_fanout retire",
			func(c *config.Config) {
				c.Cleaning.TenantOverrides = tenantSignal(config.CleaningSignalOverrides{EquivalenceFanout: &config.SignalPolicyOverride{Action: strPtr("retire")}})
			},
			"cleaning.tenant_overrides.acme-corp.signals.equivalence_fanout.action", fanoutMsg),
		Entry("tenant: low_agreement fraction zero",
			func(c *config.Config) {
				c.Cleaning.TenantOverrides = tenantSignal(config.CleaningSignalOverrides{LowAgreement: &config.SignalPolicyOverride{MinAgreementFraction: float64Ptr(0)}})
			},
			"cleaning.tenant_overrides.acme-corp.signals.low_agreement.min_agreement_fraction", "must be greater than 0 and at most 1"),
		Entry("tenant: low_agreement fraction above one",
			func(c *config.Config) {
				c.Cleaning.TenantOverrides = tenantSignal(config.CleaningSignalOverrides{LowAgreement: &config.SignalPolicyOverride{MinAgreementFraction: float64Ptr(1.5)}})
			},
			"cleaning.tenant_overrides.acme-corp.signals.low_agreement.min_agreement_fraction", "must be greater than 0 and at most 1"),
		Entry("tenant: fraction on stale_prompt",
			func(c *config.Config) {
				c.Cleaning.TenantOverrides = tenantSignal(config.CleaningSignalOverrides{StalePrompt: &config.SignalPolicyOverride{MinAgreementFraction: float64Ptr(0.5)}})
			},
			"cleaning.tenant_overrides.acme-corp.signals.stale_prompt.min_agreement_fraction", "applies only to low_agreement"),
		Entry("tenant: zero max_retire_per_run",
			func(c *config.Config) {
				c.Cleaning.TenantOverrides = map[string]config.CleaningOverride{"acme-corp": {MaxRetirePerRun: intPtr(0)}}
			},
			"cleaning.tenant_overrides.acme-corp.max_retire_per_run", "must be positive"),
	)
})

func tenantSignal(s config.CleaningSignalOverrides) map[string]config.CleaningOverride {
	return map[string]config.CleaningOverride{"acme-corp": {Signals: &s}}
}
