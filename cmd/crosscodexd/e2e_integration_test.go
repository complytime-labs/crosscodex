//go:build integration

package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"connectrpc.com/connect"
	natsserver "github.com/nats-io/nats-server/v2/server"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	pb "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	"github.com/complytime-labs/crosscodex/internal/testspecs"
	"github.com/complytime-labs/crosscodex/pkg/config"
	"github.com/complytime-labs/crosscodex/pkg/db"
	"github.com/complytime-labs/crosscodex/pkg/tenant"
	"github.com/google/uuid"
)

// e2eModel is the single embedding/completion model name used throughout
// this suite, mirroring internal/pipeline/pipeline_e2e_integration_test.go's
// e2eModel constant.
const e2eModel = "e2e-test-model"

// e2eEmbeddingDim is the embedding width this suite generates. The
// embeddings.vector column is dimensionless (see
// migrations/001_initial_schema.up.sql), so any consistent width works; this
// mirrors internal/pipeline/pipeline_e2e_integration_test.go's constant,
// reproduced here rather than imported since it's a test-local value in that
// package, not an exported production value.
const e2eEmbeddingDim = 2000

// startSharedTestNATS starts a real, standalone NATS server (JetStream
// enabled) on a random localhost port, mirroring pkg/natsbus's own embedded
// startup options exactly. Unlike letting each bootstrap() call start its
// own embedded server (config.NATSConfig{URL: ""}), which would give the
// gateway and worker runtimes two disconnected buses on two different random
// ports, this starts exactly one server up front and both runtimes are
// configured to dial it as an external client (config.NATSConfig{URL: url}).
// That is what makes this test "two processes talking over one real NATS
// server" rather than two processes each humming to themselves.
// startGraphRole bootstraps and starts a graph role against the database at
// dsn and the shared NATS server at natsURL, stopped when the spec ends. A
// job's graph stage completes only once a graph role confirms the job's graph
// is written. A catalog seeded by SQL has no projected Control nodes, so its
// edges are retried and then skipped; delivery is tuned so that finishes well
// within a spec's wait. Each configure func edits the config before
// bootstrap.
func startGraphRole(ctx context.Context, dsn, natsURL string, configure ...func(*config.Config)) *runtime {
	cfg := testConfig(dsn)
	cfg.NATS = config.NATSConfig{URL: natsURL, PublishAckTimeout: 10 * time.Second,
		Materialize: config.NATSMaterializeConfig{
			MaxDeliver: 2, AckWait: time.Minute, RedeliverDelay: 500 * time.Millisecond, BarrierPollInterval: 200 * time.Millisecond,
		}}
	cfg.Health.Addr = "127.0.0.1:0"
	for _, fn := range configure {
		fn(cfg)
	}

	rt, err := bootstrap(ctx, cfg)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "bootstrap graph role")
	DeferCleanup(rt.close)
	ExpectWithOffset(1, rt.start(ctx)).To(Succeed(), "start graph role")
	DeferCleanup(func() { _ = rt.stop(context.Background()) })
	return rt
}

func startSharedTestNATS(t GinkgoTInterface) string {
	t.Helper()

	opts := &natsserver.Options{
		Host:               "127.0.0.1",
		Port:               -1, // random available port
		NoLog:              true,
		NoSigs:             true,
		JetStream:          true,
		StoreDir:           t.TempDir(),
		JetStreamMaxMemory: -1,
		JetStreamMaxStore:  -1,
	}
	ns, err := natsserver.NewServer(opts)
	Expect(err).NotTo(HaveOccurred(), "create shared test NATS server")

	ns.Start()
	Expect(ns.ReadyForConnections(10*time.Second)).To(BeTrue(), "shared test NATS server did not become ready")

	DeferCleanup(func() {
		ns.Shutdown()
		ns.WaitForShutdown()
	})

	return ns.ClientURL()
}

// e2eAnalysisConfig returns an AnalysisConfig with every analyzer enabled,
// mirroring internal/pipeline/pipeline_e2e_integration_test.go's
// analysisConfig. ActionableTypes is left empty: it's the configured NIST IR
// 8477 relationship-type set (see pkg/config/validate.go's
// validRelationshipTypes), which can never legally contain "requires" --
// requires-derived rows are counted as actionable unconditionally by
// synthesis.NewAssessor (see internal/synthesis.ConsensusRequires), not via
// this list. Every analyzer runs on the one e2eModel alias, so the relationship
// and requires panels are declared single-model (AllowSharedPanelModels):
// the daemon wires the panel diversity check, which refuses a one-alias panel.
func e2eAnalysisConfig() config.AnalysisConfig {
	return config.AnalysisConfig{
		Engine: config.EngineConfig{
			TaskTimeout:    2 * time.Minute,
			SuccessTimeout: 10 * time.Minute,
			MaxRetries:     2,
			RetryBackoff:   time.Second,
		},
		Classification: config.ClassificationConfig{
			Enabled: true, Model: e2eModel, MaxTextLength: 10000, Temperature: 0, MaxTokens: 512,
		},
		Embedding: config.EmbeddingConfig{
			Enabled: true, Models: []string{e2eModel}, MaxChars: 10000, BatchSize: 1,
		},
		Relationship: config.RelationshipConfig{
			Enabled: true, Models: []string{e2eModel},
			MaxSourceChars: 10000, MaxTargetChars: 10000, MaxTokens: 512,
			SamplesPerModel: 1, SamplingTemperature: 0,
			ConfidenceWeights:      config.RelationshipConfidenceWeights{High: 1.0, Medium: 0.67, Low: 0.33},
			EquivalentMinAgreement: 1,
			AllowSharedPanelModels: true,
		},
		Candidates: config.CandidateConfig{
			Generators:           []config.CandidateGeneratorEntry{{Name: "semantic", Enabled: true, Weight: 1.0}},
			MinEmbeddingCoverage: 0.8,
			MaxPerSource:         10,
			EmbedModel:           e2eModel,
		},
		Requires: config.RequiresConfig{
			Enabled: true, Models: []string{e2eModel}, SamplesPerModel: 1,
			ConsensusThreshold: 0.5, MaxErrorRate: 0.5,
			MaxSourceChars: 10000, MaxTargetChars: 10000, MaxTokens: 512, SamplingTemperature: 0,
			AllowSharedPanelModels: true,
		},
		Artifacts: config.ArtifactsConfig{
			Enabled: true, Models: []string{e2eModel}, SamplesPerModel: 1,
			MaxTokens: 512, MaxTextChars: 10000, FuzzyThreshold: 0.6, SamplingTemperature: 0,
		},
	}
}

// This suite contributes to the shared Ginkgo run tree driven by
// TestCrosscodexdIntegrationBDD in bootstrap_integration_test.go. Ginkgo
// registers all Describe/It nodes package-wide regardless of which _test.go
// file declares them; RunSpecs may only be invoked once per test binary
// ("It looks like you are calling RunSpecs more than once" if a second
// `func TestXxx(t *testing.T) { RunSpecs(...) }` is added here), so this
// file deliberately has no testing.T entry point of its own.
var _ = Describe("crosscodexd pipeline -> worker -> analysis, role=pipeline + role=worker over real NATS and Postgres", func() {
	It("completes a job created through the pipeline role using a separately-bootstrapped worker role", func() {
		dsn := os.Getenv("TEST_DATABASE_DSN")
		if dsn == "" {
			Skip("TEST_DATABASE_DSN not set — run: task test:integration:db")
		}

		ctx := context.Background()
		natsURL := startSharedTestNATS(GinkgoT())
		tenantID := fmt.Sprintf("crosscodexd-e2e-%s", uuid.New().String())
		fakeLLM := testspecs.DeterministicLLM{EmbeddingDim: e2eEmbeddingDim}

		configureRole := func(role string) *config.Config {
			cfg := baseTestConfig(dsn)
			cfg.Role = role
			// External mode: both runtimes dial the one shared server started
			// above instead of each starting their own embedded instance.
			cfg.NATS = config.NATSConfig{URL: natsURL, PublishAckTimeout: 10 * time.Second}
			// The real client buildSharedResources constructs is replaced by
			// WithLLMClient(fakeLLM) below, but its startup probe still dials
			// GatewayURL, so it must answer.
			cfg.LLM = config.LLMConfig{GatewayURL: reachableLLMGatewayURL(), DefaultModel: e2eModel, EmbeddingModel: e2eModel}
			cfg.Analysis = e2eAnalysisConfig()
			// Embedded-only prompt layer: built-in defaults provide classify,
			// artifacts, requires, and relationship prompts. Restricting the
			// stack to "embedded" keeps the test hermetic (no user/project
			// XDG overlay).
			cfg.Prompt = config.PromptConfig{
				Layers: config.PromptLayerConfig{
					Enabled: true,
					Order:   []config.PromptLayerEntry{{ID: "embedded"}},
				},
			}
			cfg.Pipeline = config.PipelineConfig{MaxConcurrentJobs: 10, StageTimeout: time.Hour}
			cfg.Attestation = config.AttestationConfig{
				Enabled:        true,
				PrivateKeyPath: testAttestationPrivateKeyPath,
				PublicKeyPath:  testAttestationPublicKeyPath,
				ExpiryDuration: 168 * time.Hour,
			}
			cfg.Server.Addr = "127.0.0.1:0"
			cfg.Health.Addr = "127.0.0.1:0"
			cfg.Tenants.DefaultTenant = tenantID
			cfg.Storage.Objects.BasePath = GinkgoT().TempDir()
			return cfg
		}

		pipelineCfg := configureRole(config.RolePipeline)
		pipelineCfg.Pipeline.Addr = "127.0.0.1:0"
		// attachPipeline fails closed without mutual TLS. This test drives the
		// pipeline service in-process (no network dial), so only the server
		// side needs configuring; the worker role never goes through
		// attachPipeline.
		pipelineCfg.TLS = testServerTLS()
		workerCfg := configureRole(config.RoleWorker)
		startGraphRole(ctx, dsn, natsURL)
		// The pipeline role refuses a default tenant migrate has not provisioned.
		Expect(migrateDatabase(ctx, pipelineCfg, GinkgoWriter)).To(Succeed(), "provision the default tenant")

		pipelineRT, err := bootstrap(ctx, pipelineCfg, WithLLMClient(fakeLLM))
		Expect(err).NotTo(HaveOccurred(), "bootstrap pipeline role")
		defer pipelineRT.close()
		Expect(pipelineRT.start(ctx)).To(Succeed(), "start pipeline role")
		defer func() { _ = pipelineRT.stop(context.Background()) }()

		workerRT, err := bootstrap(ctx, workerCfg, WithLLMClient(fakeLLM))
		Expect(err).NotTo(HaveOccurred(), "bootstrap worker role")
		defer workerRT.close()
		Expect(workerRT.start(ctx)).To(Succeed(), "start worker role")
		defer func() { _ = workerRT.stop(context.Background()) }()

		suPool, err := db.NewPool(db.PoolConfig{DSN: dsn, MaxOpenConns: 5, Extensions: []string{"age", "vector"}})
		Expect(err).NotTo(HaveOccurred())
		defer suPool.Close()
		Expect(db.EnsureTenant(ctx, suPool, tenantID, "crosscodexd e2e")).To(Succeed())

		// Seed a catalog with a section and two leaf controls sharing
		// identical statement text, mirroring
		// internal/pipeline/pipeline_e2e_integration_test.go: identical text
		// yields identical prepared embeddings (cosine similarity 1.0), which
		// is what actually produces a candidate pair for the requires and
		// relationship analyzers to run against. A single-control catalog
		// would leave that path completely untested (0 candidates).
		catalogID := "cat-" + uuid.New().String()
		Expect(suPool.Exec(ctx, `
			INSERT INTO catalogs (catalog_id, tenant_id, name, version, source_type, object_path)
			VALUES ($1, $2, 'E2E Catalog', 'v1', 'test', 'unused')
		`, catalogID, tenantID)).To(Succeed())

		const identicalStatement = "The organization enforces multi-factor authentication for all privileged accounts."
		seedControls := []struct{ id, title, statement, class, parentID string }{
			{"section-1", "Access Control", "Access control family.", "compliance-section", ""},
			{"ctrl-1", "Control One", identicalStatement, "SC", "section-1"},
			{"ctrl-2", "Control Two", identicalStatement, "SC", "section-1"},
		}
		for _, c := range seedControls {
			Expect(suPool.Exec(ctx, `
				INSERT INTO controls (tenant_id, control_id, catalog_id, identifier, title, statement, class, parent_id)
				VALUES ($1, $2, $3, $2, $4, $5, $6, NULLIF($7, ''))
			`, tenantID, c.id, catalogID, c.title, c.statement, c.class, c.parentID)).To(Succeed())
		}

		ctxTenant, err := tenant.WithTenant(ctx, tenantID)
		Expect(err).NotTo(HaveOccurred())

		resp, err := pipelineRT.pipelineService.CreateJob(ctxTenant, connect.NewRequest(&pb.CreateJobRequest{
			Config: &pb.JobConfig{CatalogId: catalogID, TargetCatalogId: catalogID},
		}))
		Expect(err).NotTo(HaveOccurred())
		jobID := resp.Msg.JobId

		Eventually(func() pb.JobStatus {
			getResp, err := pipelineRT.pipelineService.GetJob(ctxTenant, connect.NewRequest(&pb.GetJobRequest{JobId: jobID}))
			if err != nil {
				return pb.JobStatus_JOB_STATUS_UNSPECIFIED
			}
			return getResp.Msg.GetJob().GetStatus()
		}, 60*time.Second, 500*time.Millisecond).Should(
			Or(Equal(pb.JobStatus_JOB_STATUS_COMPLETED), Equal(pb.JobStatus_JOB_STATUS_FAILED)),
		)

		getResp, err := pipelineRT.pipelineService.GetJob(ctxTenant, connect.NewRequest(&pb.GetJobRequest{JobId: jobID}))
		Expect(err).NotTo(HaveOccurred())
		Expect(getResp.Msg.GetJob().GetStatus()).To(Equal(pb.JobStatus_JOB_STATUS_COMPLETED),
			fmt.Sprintf("job should complete via the worker role dispatching analyzer work over NATS (error: %s)", getResp.Msg.GetJob().GetError().GetMessage()))
	})
})
