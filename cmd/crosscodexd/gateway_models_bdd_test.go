//go:build !integration

package main

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	pb "github.com/complytime-labs/crosscodex/api/gen/go/crosscodex/v1"
	"github.com/complytime-labs/crosscodex/pkg/analyzer"
	"github.com/complytime-labs/crosscodex/pkg/analyzer/analyzertest"
	"github.com/complytime-labs/crosscodex/pkg/config"
	"github.com/complytime-labs/crosscodex/pkg/llmclient"
	"github.com/complytime-labs/crosscodex/pkg/llmclient/llmclienttest"
	"github.com/complytime-labs/crosscodex/pkg/natsbus/natsbustest"
	"github.com/complytime-labs/crosscodex/pkg/vectordb/vectordbtest"
)

var _ = Describe("Startup check of the gateway's models", func() {
	const gatewayURL = "https://user:s3cret@llm-gateway:4000/base?key=s3cret"

	// registryOf registers one stub analyzer per name, naming those models.
	registryOf := func(models map[string][]analyzer.ModelUse) *analyzer.Registry {
		reg := analyzer.NewRegistry()
		for name, uses := range models {
			stub := &analyzertest.CacheableStub[*pb.Control]{
				Stub:   analyzertest.Stub[*pb.Control]{AnalyzerName: name, Schema: &pb.Control{}},
				Models: uses,
			}
			Expect(analyzer.Register[*pb.Control](reg, stub)).To(Succeed())
		}
		return reg
	}
	completion := func(aliases ...string) []analyzer.ModelUse {
		uses := make([]analyzer.ModelUse, len(aliases))
		for i, a := range aliases {
			uses[i] = analyzer.ModelUse{Alias: a, Kind: analyzer.ModelCompletion}
		}
		return uses
	}
	serving := func(aliases ...string) *llmclienttest.Fake {
		return &llmclienttest.Fake{ModelCatalogFunc: func(context.Context) ([]llmclient.ModelDeployment, error) {
			out := make([]llmclient.ModelDeployment, len(aliases))
			for i, a := range aliases {
				out[i] = llmclient.ModelDeployment{Alias: a}
			}
			return out, nil
		}}
	}
	llm := config.LLMConfig{GatewayURL: gatewayURL, DefaultModel: "default", EmbeddingModel: "embed"}

	It("starts when the gateway serves every model the analyzers name", func() {
		reg := registryOf(map[string][]analyzer.ModelUse{
			"artifacts": completion("panel-1", "panel-2"),
			"critique":  completion("panel-1"),
		})
		Expect(checkGatewayModels(context.Background(), serving("panel-1", "panel-2", "other"), llm, reg, config.LLMExtractionConfig{})).To(Succeed())
	})

	It("resolves an analyzer's empty alias to the configured default and embedding models", func() {
		reg := registryOf(map[string][]analyzer.ModelUse{
			"classify":  completion(""),
			"embedding": {{Alias: "", Kind: analyzer.ModelEmbedding}},
		})
		Expect(checkGatewayModels(context.Background(), serving("default", "embed"), llm, reg, config.LLMExtractionConfig{})).To(Succeed())

		err := checkGatewayModels(context.Background(), serving("default"), llm, reg, config.LLMExtractionConfig{})
		Expect(err).To(MatchError(errGatewayModelMissing))
		Expect(err.Error()).To(ContainSubstring(`"embed" (embedding)`))
		Expect(err.Error()).NotTo(ContainSubstring(`"default" (`))
	})

	It("refuses to start, naming each missing model, the analyzers that use it and what to do", func() {
		reg := registryOf(map[string][]analyzer.ModelUse{
			"artifacts": completion("panel-1", "panel-2"),
			"critique":  completion("panel-2", "panel-3"),
		})
		err := checkGatewayModels(context.Background(), serving("panel-1", "small"), llm, reg, config.LLMExtractionConfig{})
		Expect(err).To(MatchError(errGatewayModelMissing))
		Expect(err.Error()).To(ContainSubstring(`"panel-2" (artifacts, critique), "panel-3" (critique)`))
		Expect(err.Error()).To(ContainSubstring("crosscodexd refuses to start"))
		Expect(err.Error()).To(ContainSubstring(`The gateway serves: "panel-1", "small"`))
		Expect(err.Error()).To(ContainSubstring("analysis.<analyzer>.models"))
	})

	It("keeps the gateway URL's password and query out of the error", func() {
		reg := registryOf(map[string][]analyzer.ModelUse{"artifacts": completion("panel-1")})
		err := checkGatewayModels(context.Background(), serving("small"), llm, reg, config.LLMExtractionConfig{})
		Expect(err).To(MatchError(errGatewayModelMissing))
		Expect(err.Error()).To(ContainSubstring("llm-gateway:4000/base"))
		Expect(err.Error()).NotTo(ContainSubstring("s3cret"))
	})

	It("lists at most 20 of the models the gateway serves", func() {
		served := make([]string, 25)
		for i := range served {
			served[i] = fmt.Sprintf("model-%02d", i)
		}
		reg := registryOf(map[string][]analyzer.ModelUse{"artifacts": completion("panel-1")})
		err := checkGatewayModels(context.Background(), serving(served...), llm, reg, config.LLMExtractionConfig{})
		Expect(err).To(MatchError(errGatewayModelMissing))
		Expect(err.Error()).To(ContainSubstring(`"model-19" and 5 more`))
		Expect(err.Error()).NotTo(ContainSubstring("model-20"))
	})

	It("accepts a model that a wildcard route of the gateway covers", func() {
		reg := registryOf(map[string][]analyzer.ModelUse{"artifacts": completion("openai/gpt-x", "panel-1")})
		err := checkGatewayModels(context.Background(), serving("openai/*"), llm, reg, config.LLMExtractionConfig{})
		Expect(err).To(MatchError(errGatewayModelMissing))
		Expect(err.Error()).To(ContainSubstring(`"panel-1" (artifacts)`))
		Expect(err.Error()).NotTo(ContainSubstring(`"openai/gpt-x" (`))
	})

	DescribeTable("starts when the gateway's model list cannot be read",
		func(catalogErr error) {
			gateway := &llmclienttest.Fake{ModelCatalogFunc: func(context.Context) ([]llmclient.ModelDeployment, error) {
				return nil, catalogErr
			}}
			reg := registryOf(map[string][]analyzer.ModelUse{"artifacts": completion("panel-1")})
			Expect(checkGatewayModels(context.Background(), gateway, llm, reg, config.LLMExtractionConfig{})).To(Succeed())
		},
		Entry("the gateway publishes none", llmclient.ErrModelCatalogUnsupported),
		Entry("the key may not read it", llmclient.ErrAuthentication),
		Entry("the gateway is unavailable", llmclient.ErrGatewayUnavailable),
		Entry("the reply is not a model list", llmclient.ErrInvalidModelCatalog),
	)

	It("does not read the model list when no analyzer names a model", func() {
		gateway := serving()
		Expect(checkGatewayModels(context.Background(), gateway, llm, registryOf(nil), config.LLMExtractionConfig{})).To(Succeed())
		Expect(gateway.ModelCatalogCalls()).To(BeZero())
	})

	It("refuses to start when the gateway lacks the LLM extraction model of the global settings or of a tenant it is enabled for", func() {
		on := true
		extraction := config.LLMExtractionConfig{Enabled: true, Model: "extract", TenantOverrides: map[string]config.LLMExtractionOverride{
			"tenant-a": {Model: func() *string { m := "extract-a"; return &m }()},
			"tenant-b": {Model: func() *string { m := "extract-b"; return &m }(), Enabled: new(bool)},
			"tenant-c": {Enabled: &on},
		}}
		Expect(checkGatewayModels(context.Background(), serving("extract", "extract-a"), llm, nil, extraction)).To(Succeed())

		err := checkGatewayModels(context.Background(), serving("extract"), llm, nil, extraction)

		Expect(err).To(MatchError(errGatewayModelMissing))
		Expect(err.Error()).To(ContainSubstring(`"extract-a" (catalog.llm_extraction)`))
		Expect(err.Error()).NotTo(ContainSubstring(`"extract-b"`))
		Expect(err.Error()).To(ContainSubstring("catalog.llm_extraction.model"))
	})

	It("does not read the model list for a role with no analyzers when LLM extraction is disabled", func() {
		gateway := serving()
		Expect(checkGatewayModels(context.Background(), gateway, llm, nil, config.LLMExtractionConfig{Model: "extract"})).To(Succeed())
		Expect(gateway.ModelCatalogCalls()).To(BeZero())
	})

	It("skips a model whose default is not configured", func() {
		reg := registryOf(map[string][]analyzer.ModelUse{"classify": completion("")})
		gateway := serving("small")
		Expect(checkGatewayModels(context.Background(), gateway, config.LLMConfig{GatewayURL: gatewayURL}, reg, config.LLMExtractionConfig{})).To(Succeed())
		Expect(gateway.ModelCatalogCalls()).To(BeZero())
	})
})

var _ = Describe("buildPipelineService gateway models", func() {
	build := func(served ...string) error {
		GinkgoT().Setenv("XDG_CONFIG_HOME", GinkgoT().TempDir())
		cfg, err := config.NewLoader().Load(context.Background())
		Expect(err).NotTo(HaveOccurred())
		cfg.Attestation.Enabled = false
		cfg.Tenants.DefaultTenant = "crosscodexd-test"
		cfg.Storage.Objects = config.ObjectStorageConfig{Backend: "s3", Bucket: "crosscodex-objects", Endpoint: "http://127.0.0.1:1"}
		// The compiled defaults enable the embedding analyzer on this model.
		Expect(cfg.Analysis.Embedding.Models).To(ConsistOf("snowflake-arctic-embed2"))

		llm := &llmclienttest.Fake{ModelCatalogFunc: func(context.Context) ([]llmclient.ModelDeployment, error) {
			out := make([]llmclient.ModelDeployment, len(served))
			for i, a := range served {
				out[i] = llmclient.ModelDeployment{Alias: a}
			}
			return out, nil
		}}
		shared := &sharedResources{llmClient: llm, probeClient: llm, vectorDB: &vectordbtest.Fake{}, natsClient: &natsbustest.Fake{}}
		_, err = buildPipelineService(context.Background(), cfg, shared)
		return err
	}

	It("refuses to build when the gateway lacks a model an enabled analyzer names", func() {
		err := build("some-other-model")
		Expect(err).To(MatchError(errGatewayModelMissing))
		Expect(err.Error()).To(ContainSubstring(`"snowflake-arctic-embed2" (embedding)`))
	})

	It("builds when the gateway serves a wildcard route covering every model", func() {
		Expect(build("*")).To(Succeed())
	})
})
