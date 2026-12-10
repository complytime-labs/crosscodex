package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"gopkg.in/yaml.v3"

	pb "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	"github.com/complytime-labs/crosscodex/pkg/config"
)

func TestMainBDD(t *testing.T) {
	// Run as an ensurePKI worker for the multi-process spec in embedded_bdd_test.go.
	if dir := os.Getenv(ensurePKIHelperDirEnv); dir != "" {
		if err := ensurePKI(dir); err != nil {
			fmt.Fprintf(os.Stderr, "ensurePKI %s: %v\n", dir, err)
			os.Exit(1)
		}
		return
	}
	RegisterFailHandler(Fail)
	RunSpecs(t, "Root Command BDD Suite")
}

var _ = Describe("Root Command", func() {
	Describe("newRootCmd", func() {
		It("creates a command with the correct name", func() {
			cmd := newRootCmd()
			Expect(cmd.Use).To(Equal("crosscodex"))
		})

		It("has persistent flags for output control", func() {
			cmd := newRootCmd()
			Expect(cmd.PersistentFlags().Lookup("json")).NotTo(BeNil())
			Expect(cmd.PersistentFlags().Lookup("plain")).NotTo(BeNil())
			Expect(cmd.PersistentFlags().Lookup("no-color")).NotTo(BeNil())
			Expect(cmd.PersistentFlags().Lookup("endpoint")).NotTo(BeNil())
			Expect(cmd.PersistentFlags().Lookup("profile")).NotTo(BeNil())
			Expect(cmd.PersistentFlags().Lookup("verbose")).NotTo(BeNil())
			Expect(cmd.PersistentFlags().Lookup("debug")).NotTo(BeNil())
		})

		It("lowers the default log level when --debug is set", func() {
			prev := slog.Default()
			DeferCleanup(func() { slog.SetDefault(prev) })

			tmpHome := GinkgoT().TempDir()
			GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

			_, _, err := execute(newRootCmd(), "--debug", "config", "show")

			Expect(err).NotTo(HaveOccurred())
			Expect(slog.Default().Enabled(context.Background(), slog.LevelDebug)).To(BeTrue())
		})

		It("keeps the default log level at warn without verbosity flags", func() {
			prev := slog.Default()
			DeferCleanup(func() { slog.SetDefault(prev) })

			tmpHome := GinkgoT().TempDir()
			GinkgoT().Setenv("XDG_CONFIG_HOME", tmpHome)

			_, _, err := execute(newRootCmd(), "config", "show")

			Expect(err).NotTo(HaveOccurred())
			Expect(slog.Default().Enabled(context.Background(), slog.LevelDebug)).To(BeFalse())
			Expect(slog.Default().Enabled(context.Background(), slog.LevelWarn)).To(BeTrue())
			Expect(slog.Default().Enabled(context.Background(), slog.LevelInfo)).To(BeFalse())
		})

		It("has command groups defined", func() {
			cmd := newRootCmd()
			groups := cmd.Groups()
			Expect(groups).To(HaveLen(5))
			names := make([]string, len(groups))
			for i, g := range groups {
				names[i] = g.ID
			}
			Expect(names).To(ConsistOf("project", "analysis", "prompt", "connection", "additional"))
		})

		It("rejects --json and --plain together", func() {
			_, _, err := execute(newRootCmd(), "--json", "--plain", "version")
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("json"))
			Expect(err.Error()).To(ContainSubstring("plain"))
		})

		It("shows help with command groups when invoked bare", func() {
			stdout, _, err := execute(newRootCmd(), "--help")
			Expect(err).NotTo(HaveOccurred())
			Expect(stdout).To(ContainSubstring("Project Commands"))
			Expect(stdout).To(ContainSubstring("Analysis Commands"))
			Expect(stdout).To(ContainSubstring("Get started"))
		})

		It("describes run start in Get started with the command's own summary", func() {
			root := newRootCmd()
			start, _, err := root.Find([]string{"run", "start"})
			Expect(err).NotTo(HaveOccurred())
			stdout, _, err := execute(root, "--help")
			Expect(err).NotTo(HaveOccurred())
			Expect(stdout).To(MatchRegexp(`crosscodex run start +` + regexp.QuoteMeta(start.Short) + `\n`))
		})
	})

	Describe("Version Command", func() {
		It("outputs version information in human format", func() {
			stdout, _, err := execute(newRootCmd(), "version")
			Expect(err).NotTo(HaveOccurred())
			Expect(stdout).To(ContainSubstring("crosscodex"))
			Expect(stdout).To(ContainSubstring("go"))
		})

		It("outputs version information in JSON format", func() {
			stdout, _, err := execute(newRootCmd(), "version", "--json")
			Expect(err).NotTo(HaveOccurred())
			var result map[string]any
			Expect(json.Unmarshal([]byte(stdout), &result)).To(Succeed())
			Expect(result).To(HaveKey("version"))
			Expect(result).To(HaveKey("go_version"))
			Expect(result).To(HaveKey("os"))
			Expect(result).To(HaveKey("arch"))
		})

		It("is accessible via --version on root", func() {
			stdout, _, err := execute(newRootCmd(), "--version")
			Expect(err).NotTo(HaveOccurred())
			Expect(stdout).To(ContainSubstring("crosscodex"))
		})

		It("is accessible via alias 'ver'", func() {
			stdout, _, err := execute(newRootCmd(), "ver")
			Expect(err).NotTo(HaveOccurred())
			Expect(stdout).To(ContainSubstring("crosscodex"))
			Expect(stdout).To(ContainSubstring("go"))
		})

		Describe("Project Commands", func() {
			var tmpDir string

			BeforeEach(func() {
				var err error
				tmpDir, err = os.MkdirTemp("", "crosscodex-project-test-*")
				Expect(err).NotTo(HaveOccurred())
			})

			AfterEach(func() {
				os.RemoveAll(tmpDir)
			})

			Describe("project init", func() {
				It("creates .crosscodex directory structure", func() {
					_, _, err := execute(newRootCmd(), "project", "init", "--dir", tmpDir)
					Expect(err).NotTo(HaveOccurred())

					Expect(filepath.Join(tmpDir, ".crosscodex", "config.yaml")).To(BeAnExistingFile())
					Expect(filepath.Join(tmpDir, ".crosscodex", "prompts")).To(BeADirectory())
				})

				It("errors when .crosscodex already exists", func() {
					Expect(os.MkdirAll(filepath.Join(tmpDir, ".crosscodex"), 0o755)).To(Succeed())
					_, _, err := execute(newRootCmd(), "project", "init", "--dir", tmpDir)
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring("already exists"))
				})

				It("overwrites with --force", func() {
					Expect(os.MkdirAll(filepath.Join(tmpDir, ".crosscodex"), 0o755)).To(Succeed())
					_, _, err := execute(newRootCmd(), "project", "init", "--dir", tmpDir, "--force")
					Expect(err).NotTo(HaveOccurred())
					Expect(filepath.Join(tmpDir, ".crosscodex", "config.yaml")).To(BeAnExistingFile())
				})
			})

			Describe("project config", func() {
				It("outputs resolved config as JSON", func() {
					stdout, _, err := execute(newRootCmd(), "project", "config", "--json")
					Expect(err).NotTo(HaveOccurred())
					var result map[string]any
					Expect(json.Unmarshal([]byte(stdout), &result)).To(Succeed())
				})
			})

			Describe("project list", func() {
				// os.Chdir is process-wide — unsafe if specs run with in-process parallelism.
				It("lists current directory when no .crosscodex found", func() {
					tmp := GinkgoT().TempDir()
					origDir, err := os.Getwd()
					Expect(err).NotTo(HaveOccurred())
					Expect(os.Chdir(tmp)).To(Succeed())
					DeferCleanup(func() { Expect(os.Chdir(origDir)).To(Succeed()) })

					stdout, _, err := execute(newRootCmd(), "project", "list")
					Expect(err).NotTo(HaveOccurred())
					Expect(stdout).To(ContainSubstring("No CrossCodex projects"))
				})
			})

			Describe("project status", func() {
				It("reports daemon status", func() {
					stdout, _, err := execute(newRootCmd(), "project", "status")
					Expect(err).NotTo(HaveOccurred())
					Expect(stdout).To(ContainSubstring("Daemon:"))
				})
			})
		})

		Describe("Config Commands", func() {
			var tmpConfigDir string

			BeforeEach(func() {
				var err error
				tmpConfigDir, err = os.MkdirTemp("", "crosscodex-config-test-*")
				Expect(err).NotTo(HaveOccurred())
				os.Setenv("XDG_CONFIG_HOME", tmpConfigDir)
			})

			AfterEach(func() {
				os.Unsetenv("XDG_CONFIG_HOME")
				os.RemoveAll(tmpConfigDir)
			})

			Describe("config show", func() {
				It("outputs full resolved config in human format", func() {
					stdout, _, err := execute(newRootCmd(), "config", "show")
					Expect(err).NotTo(HaveOccurred())
					for _, section := range []string{
						"llm:", "storage:", "tls:", "tenants:", "database:",
						"nats:", "server:", "cli:", "logging:", "auth:",
						"observability:", "catalog:", "attestation:", "prompt:",
						"analysis:", "worker:", "pipeline:", "synthesis:",
					} {
						Expect(stdout).To(ContainSubstring(section), "missing section: "+section)
					}
				})

				It("outputs full resolved config in JSON format", func() {
					stdout, _, err := execute(newRootCmd(), "config", "show", "--json")
					Expect(err).NotTo(HaveOccurred())
					var result map[string]any
					Expect(json.Unmarshal([]byte(stdout), &result)).To(Succeed())
					Expect(result).To(HaveKey("llm"))
					Expect(result).To(HaveKey("database"))
					Expect(result).To(HaveKey("server"))
					Expect(result).To(HaveKey("cli"))
				})

				It("filters output with --section flag", func() {
					stdout, _, err := execute(newRootCmd(), "config", "show", "--section", "database")
					Expect(err).NotTo(HaveOccurred())
					Expect(stdout).To(ContainSubstring("dsn:"))
					Expect(stdout).NotTo(ContainSubstring("nats:"))
				})

				It("filters output with --section flag in JSON format", func() {
					stdout, _, err := execute(newRootCmd(), "config", "show", "--section", "database", "--json")
					Expect(err).NotTo(HaveOccurred())
					var result map[string]any
					Expect(json.Unmarshal([]byte(stdout), &result)).To(Succeed())
					Expect(result).To(HaveKey("dsn"))
					Expect(result).NotTo(HaveKey("llm"))
				})

				It("errors on unknown section", func() {
					_, _, err := execute(newRootCmd(), "config", "show", "--section", "nonexistent")
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring("unknown section"))
				})
			})

			Describe("config set", func() {
				It("writes a key-value pair to user config", func() {
					userConfigPath := filepath.Join(tmpConfigDir, "crosscodex", "config.yaml")

					_, _, err := execute(newRootCmd(), "config", "set", "cli.output", "plain")
					Expect(err).NotTo(HaveOccurred())

					Expect(userConfigPath).To(BeAnExistingFile())
					data, err := os.ReadFile(userConfigPath)
					Expect(err).NotTo(HaveOccurred())
					Expect(string(data)).To(ContainSubstring("output: plain"))
				})

				DescribeTable("errors when a required argument is missing",
					func(args []string, wantSubstr string) {
						_, _, err := execute(newRootCmd(), args...)
						Expect(err).To(HaveOccurred())
						Expect(err.Error()).To(ContainSubstring(wantSubstr))
					},
					Entry("key", []string{"config", "set"}, "key"),
					Entry("value", []string{"config", "set", "cli.output"}, "value"),
				)

				Context("with an existing user config", func() {
					const existing = "# operator notes\nlogging:\n  level: info # keep quiet\ncli:\n  output: json\nllm:\n  allowed_models: [granite]\n"
					var userConfigPath string

					BeforeEach(func() {
						userConfigPath = filepath.Join(tmpConfigDir, "crosscodex", "config.yaml")
						Expect(os.MkdirAll(filepath.Dir(userConfigPath), 0o755)).To(Succeed())
						Expect(os.WriteFile(userConfigPath, []byte(existing), 0o640)).To(Succeed())
						Expect(os.Chmod(userConfigPath, 0o640)).To(Succeed())
					})

					// expectUnchanged asserts the file still holds exactly what
					// BeforeEach wrote and no temporary file was left beside it.
					expectUnchanged := func() {
						data, err := os.ReadFile(userConfigPath)
						Expect(err).NotTo(HaveOccurred())
						Expect(string(data)).To(Equal(existing))
						entries, err := os.ReadDir(filepath.Dir(userConfigPath))
						Expect(err).NotTo(HaveOccurred())
						Expect(entries).To(HaveLen(1))
					}

					DescribeTable("refuses a change that would stop the configuration loading, leaving the file unchanged",
						func(key, value string, wantErr error, wantMsgs ...string) {
							_, _, err := execute(newRootCmd(), "config", "set", key, value)
							Expect(err).To(MatchError(wantErr))
							Expect(err).To(MatchError(ContainSubstring("not written")))
							for _, msg := range wantMsgs {
								Expect(err).To(MatchError(ContainSubstring(msg)))
							}
							expectUnchanged()
						},
						Entry("a misspelled key", "logging.levle", "debug", config.ErrUnknownKey,
							`did you mean "level"?`, userConfigPath),
						Entry("an unknown section", "loging.level", "debug", config.ErrUnknownKey, `did you mean "logging"?`),
						Entry("an invalid value", "logging.level", "loud", config.ErrInvalidConfig,
							"must be one of debug, info, warn, error"),
					)

					DescribeTable("refuses to replace a whole section with a value, leaving the file unchanged",
						func(key string) {
							_, _, err := execute(newRootCmd(), "config", "set", key, "debug")
							Expect(err).To(MatchError(ContainSubstring(key + " is a section or list, not a value")))
							Expect(err).To(MatchError(ContainSubstring(key + ".<key>")))
							Expect(err).To(MatchError(ContainSubstring("not written")))
							expectUnchanged()
						},
						Entry("a top-level section", "logging"),
						Entry("a nested list", "llm.allowed_models"),
					)

					It("writes a valid change, keeping comments, other keys and the file mode", func() {
						_, _, err := execute(newRootCmd(), "config", "set", "logging.level", "debug")
						Expect(err).NotTo(HaveOccurred())

						data, err := os.ReadFile(userConfigPath)
						Expect(err).NotTo(HaveOccurred())
						Expect(string(data)).To(ContainSubstring("# operator notes"))
						Expect(string(data)).To(ContainSubstring("level: debug # keep quiet"))
						Expect(string(data)).To(ContainSubstring("output: json"))
						info, err := os.Stat(userConfigPath)
						Expect(err).NotTo(HaveOccurred())
						Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o640)))
						entries, err := os.ReadDir(filepath.Dir(userConfigPath))
						Expect(err).NotTo(HaveOccurred())
						Expect(entries).To(HaveLen(1))
					})

					It("replaces a value whose YAML type differs from the new one", func() {
						Expect(os.WriteFile(userConfigPath, []byte("llm:\n  default_model: 123\n"), 0o640)).To(Succeed())
						_, _, err := execute(newRootCmd(), "config", "set", "llm.default_model", "granite")
						Expect(err).NotTo(HaveOccurred())
						stdout, _, err := execute(newRootCmd(), "config", "get", "llm.default_model")
						Expect(err).NotTo(HaveOccurred())
						Expect(stdout).To(Equal("granite\n"))
					})

					It("writes through a symlinked user config to its target", func() {
						target := filepath.Join(tmpConfigDir, "dotfiles", "crosscodex.yaml")
						Expect(os.MkdirAll(filepath.Dir(target), 0o755)).To(Succeed())
						Expect(os.Rename(userConfigPath, target)).To(Succeed())
						Expect(os.Symlink(target, userConfigPath)).To(Succeed())

						_, _, err := execute(newRootCmd(), "config", "set", "logging.level", "debug")
						Expect(err).NotTo(HaveOccurred())

						info, err := os.Lstat(userConfigPath)
						Expect(err).NotTo(HaveOccurred())
						Expect(info.Mode() & os.ModeSymlink).NotTo(BeZero())
						data, err := os.ReadFile(target)
						Expect(err).NotTo(HaveOccurred())
						Expect(string(data)).To(ContainSubstring("level: debug"))
					})
				})

				It("creates a new user config readable only by its owner", func() {
					_, _, err := execute(newRootCmd(), "config", "set", "logging.level", "debug")
					Expect(err).NotTo(HaveOccurred())
					info, err := os.Stat(filepath.Join(tmpConfigDir, "crosscodex", "config.yaml"))
					Expect(err).NotTo(HaveOccurred())
					Expect(info.Mode().Perm()).To(Equal(os.FileMode(0o600)))
				})

				Context("when the existing configuration does not load", func() {
					var userConfigPath string

					BeforeEach(func() {
						userConfigPath = filepath.Join(tmpConfigDir, "crosscodex", "config.yaml")
						Expect(os.MkdirAll(filepath.Dir(userConfigPath), 0o755)).To(Succeed())
						Expect(os.WriteFile(userConfigPath, []byte("logging:\n  level: loud\n"), 0o600)).To(Succeed())
					})

					It("still lets config set repair it, warning about the load error", func() {
						_, stderr, err := execute(newRootCmd(), "config", "set", "logging.level", "debug")
						Expect(err).NotTo(HaveOccurred())
						Expect(stderr).To(ContainSubstring("warning:"))
						Expect(stderr).To(ContainSubstring("must be one of debug, info, warn, error"))
						Expect(stderr).To(ContainSubstring("crosscodex config set"))

						_, _, err = execute(newRootCmd(), "version")
						Expect(err).NotTo(HaveOccurred())
					})

					DescribeTable("still refuses every command outside config",
						func(args ...string) {
							_, _, err := execute(newRootCmd(), args...)
							Expect(err).To(MatchError(config.ErrInvalidConfig))
							Expect(err).To(MatchError(ContainSubstring("load configuration")))
						},
						Entry("version", "version"),
						Entry("project list", "project", "list"),
						Entry("project config", "project", "config"),
					)

					DescribeTable("refuses the config commands that need the resolved configuration",
						func(args ...string) {
							_, stderr, err := execute(newRootCmd(), args...)
							Expect(err).To(MatchError(config.ErrInvalidConfig))
							Expect(err).To(MatchError(ContainSubstring("does not load")))
							Expect(err).To(MatchError(ContainSubstring("crosscodex config set")))
							Expect(stderr).NotTo(ContainSubstring("warning:"))
						},
						Entry("config show", "config", "show"),
						Entry("config get", "config", "get", "logging.level"),
					)

					It("still lists profiles", func() {
						stdout, _, err := execute(newRootCmd(), "config", "profiles")
						Expect(err).NotTo(HaveOccurred())
						Expect(stdout).To(ContainSubstring("No profiles"))
					})
				})
			})

			Describe("config profiles", func() {
				It("lists profile files", func() {
					profileDir := filepath.Join(tmpConfigDir, "crosscodex", "profiles")
					Expect(os.MkdirAll(profileDir, 0o755)).To(Succeed())
					Expect(os.WriteFile(filepath.Join(profileDir, "dev.yaml"), []byte("cli:\n  output: json\n"), 0o644)).To(Succeed())
					Expect(os.WriteFile(filepath.Join(profileDir, "prod.yaml"), []byte("cli:\n  output: plain\n"), 0o644)).To(Succeed())

					stdout, _, err := execute(newRootCmd(), "config", "profiles")
					Expect(err).NotTo(HaveOccurred())
					Expect(stdout).To(ContainSubstring("dev"))
					Expect(stdout).To(ContainSubstring("prod"))
				})

				It("reports when no profiles exist", func() {
					stdout, _, err := execute(newRootCmd(), "config", "profiles")
					Expect(err).NotTo(HaveOccurred())
					Expect(stdout).To(ContainSubstring("No profiles"))
				})
			})

			Describe("setYAMLPath", func() {
				It("creates a new key at the root", func() {
					node := &yaml.Node{Kind: yaml.MappingNode}
					err := setYAMLPath(node, []string{"key"}, "value")
					Expect(err).NotTo(HaveOccurred())
					Expect(node.Content).To(HaveLen(2))
					Expect(node.Content[0].Value).To(Equal("key"))
					Expect(node.Content[1].Value).To(Equal("value"))
				})

				It("updates an existing key", func() {
					node := &yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{
						{Kind: yaml.ScalarNode, Value: "key"},
						{Kind: yaml.ScalarNode, Value: "old"},
					}}
					err := setYAMLPath(node, []string{"key"}, "new")
					Expect(err).NotTo(HaveOccurred())
					Expect(node.Content[1].Value).To(Equal("new"))
				})

				It("creates nested keys", func() {
					node := &yaml.Node{Kind: yaml.MappingNode}
					err := setYAMLPath(node, []string{"a", "b"}, "deep")
					Expect(err).NotTo(HaveOccurred())
					Expect(node.Content).To(HaveLen(2))
					Expect(node.Content[0].Value).To(Equal("a"))
					Expect(node.Content[1].Kind).To(Equal(yaml.MappingNode))
				})

				It("returns error for empty path", func() {
					node := &yaml.Node{Kind: yaml.MappingNode}
					err := setYAMLPath(node, []string{}, "value")
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring("empty path"))
				})

				It("returns error for non-mapping node", func() {
					node := &yaml.Node{Kind: yaml.ScalarNode}
					err := setYAMLPath(node, []string{"key"}, "value")
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring("expected mapping"))
				})
			})
		})

		Describe("Run Commands", func() {
			Describe("aliases", func() {
				It("has no 'run submit' alias", func() {
					cmd := newRootCmd()
					found, _, err := cmd.Find([]string{"run", "submit"})
					Expect(err).NotTo(HaveOccurred())
					Expect(found.Name()).To(Equal("run"))
				})

				It("supports 'run stop' as alias for cancel", func() {
					cmd := newRootCmd()
					runCmd, _, err := cmd.Find([]string{"run", "stop"})
					Expect(err).NotTo(HaveOccurred())
					Expect(runCmd.Name()).To(Equal("cancel"))
				})
			})

			Describe("formatJobStatus", func() {
				DescribeTable("maps proto status to human string",
					func(status pb.JobStatus, expected string) {
						Expect(formatJobStatus(status)).To(Equal(expected))
					},
					Entry("pending", pb.JobStatus_JOB_STATUS_PENDING, "PENDING"),
					Entry("running", pb.JobStatus_JOB_STATUS_RUNNING, "RUNNING"),
					Entry("completed", pb.JobStatus_JOB_STATUS_COMPLETED, "COMPLETED"),
					Entry("failed", pb.JobStatus_JOB_STATUS_FAILED, "FAILED"),
					Entry("cancelled", pb.JobStatus_JOB_STATUS_CANCELLED, "CANCELLED"),
					Entry("unspecified falls through", pb.JobStatus_JOB_STATUS_UNSPECIFIED, pb.JobStatus_JOB_STATUS_UNSPECIFIED.String()),
				)
			})
		})
	})

	Describe("Catalog Commands", func() {
		Describe("catalog validate", func() {
			var tmpFile string

			BeforeEach(func() {
				f, err := os.CreateTemp("", "test-catalog-*.json")
				Expect(err).NotTo(HaveOccurred())
				tmpFile = f.Name()
				f.Close()
			})

			AfterEach(func() {
				if tmpFile != "" {
					os.Remove(tmpFile)
				}
			})

			It("rejects invalid JSON", func() {
				Expect(os.WriteFile(tmpFile, []byte("not json"), 0o644)).To(Succeed())
				_, _, err := execute(newRootCmd(), "catalog", "validate", tmpFile)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("JSON"))
			})

			It("rejects JSON without catalog key", func() {
				Expect(os.WriteFile(tmpFile, []byte(`{"foo": "bar"}`), 0o644)).To(Succeed())
				_, _, err := execute(newRootCmd(), "catalog", "validate", tmpFile)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring("catalog"))
			})

			It("accepts valid OSCAL catalog structure", func() {
				Expect(os.WriteFile(tmpFile, []byte(`{"catalog": {"uuid": "test", "metadata": {"title": "Test"}}}`), 0o644)).To(Succeed())
				stdout, _, err := execute(newRootCmd(), "catalog", "validate", tmpFile)
				Expect(err).NotTo(HaveOccurred())
				Expect(stdout).To(ContainSubstring("valid"))
			})

			DescribeTable("says validate checks only OSCAL JSON and that import checks other documents",
				func(content string) {
					Expect(os.WriteFile(tmpFile, []byte(content), 0o644)).To(Succeed())
					_, _, err := execute(newRootCmd(), "catalog", "validate", tmpFile)
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring("'catalog validate' checks only OSCAL JSON, locally"))
					Expect(err.Error()).To(ContainSubstring("PDF, DOCX, HTML and text documents are checked by the server on 'catalog import' when the deployment has ingestion"))
					Expect(err.Error()).NotTo(ContainSubstring("Only OSCAL JSON catalogs can be imported"))
				},
				Entry("a PDF", "%PDF-1.7\n1 0 obj"),
				Entry("JSON without the catalog key", `{"foo": "bar"}`),
			)

			DescribeTable("explains what the document is and how to fix it, as import does",
				func(content, advice string) {
					Expect(os.WriteFile(tmpFile, []byte(content), 0o644)).To(Succeed())
					_, _, err := execute(newRootCmd(), "catalog", "validate", tmpFile)
					Expect(err).To(HaveOccurred())
					Expect(err.Error()).To(ContainSubstring(advice))
				},
				Entry("an OSCAL profile", `{"profile": {"uuid": "x"}}`, "is an OSCAL profile, not a catalog"),
				Entry("an OSCAL XML catalog", `<?xml version="1.0"?><catalog/>`, "the document is XML"),
				Entry("an OSCAL YAML catalog", "catalog:\n  uuid: x\n", "the document is YAML"),
			)
		})

		Describe("catalog import", func() {
			It("errors when file does not exist or daemon unavailable", func() {
				_, _, err := execute(newRootCmd(), "catalog", "import", "/nonexistent/path.json")
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(Or(
					ContainSubstring("read file"),
					ContainSubstring("cannot reach"),
					ContainSubstring("failed"),
					ContainSubstring("database not configured"),
				))
			})
		})

		Describe("aliases", func() {
			It("supports 'catalog add' as alias for import", func() {
				cmd := newRootCmd()
				catalogCmd, _, err := cmd.Find([]string{"catalog", "add"})
				Expect(err).NotTo(HaveOccurred())
				Expect(catalogCmd.Name()).To(Equal("import"))
			})

			It("supports 'catalog ls' as alias for list", func() {
				cmd := newRootCmd()
				catalogCmd, _, err := cmd.Find([]string{"catalog", "ls"})
				Expect(err).NotTo(HaveOccurred())
				Expect(catalogCmd.Name()).To(Equal("list"))
			})

			It("supports 'catalog show' as alias for inspect", func() {
				cmd := newRootCmd()
				catalogCmd, _, err := cmd.Find([]string{"catalog", "show"})
				Expect(err).NotTo(HaveOccurred())
				Expect(catalogCmd.Name()).To(Equal("inspect"))
			})

			It("supports 'catalog describe' as alias for inspect", func() {
				cmd := newRootCmd()
				catalogCmd, _, err := cmd.Find([]string{"catalog", "describe"})
				Expect(err).NotTo(HaveOccurred())
				Expect(catalogCmd.Name()).To(Equal("inspect"))
			})
		})
	})

	DescribeTable("errors when the positional argument is missing",
		func(args []string, wantSubstr string) {
			_, _, err := execute(newRootCmd(), args...)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring(wantSubstr))
		},
		Entry("run start needs --source", []string{"run", "start"}, "--source"),
		Entry("run start needs --target", []string{"run", "start", "--source", "cat-1"}, "--target"),
		Entry("run status needs a job-id", []string{"run", "status"}, "job-id"),
		Entry("run cancel needs a job-id", []string{"run", "cancel"}, "job-id"),
		Entry("catalog validate needs a file", []string{"catalog", "validate"}, "file"),
		Entry("catalog import needs a file", []string{"catalog", "import"}, "file"),
		Entry("catalog inspect needs a catalog ID", []string{"catalog", "inspect"}, "ID"),
	)
})
