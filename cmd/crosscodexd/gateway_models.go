package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/complytime-labs/crosscodex/pkg/analyzer"
	"github.com/complytime-labs/crosscodex/pkg/config"
	"github.com/complytime-labs/crosscodex/pkg/llmclient"
)

// errGatewayModelMissing reports a model an enabled analyzer, or LLM
// extraction at catalog import, names that the LLM gateway's model list does
// not have.
var errGatewayModelMissing = errors.New("the LLM gateway does not serve a configured model")

// maxServedModelsShown bounds how many of the gateway's model names the
// refusal lists. The names come from the gateway, so the list is capped.
const maxServedModelsShown = 20

// checkGatewayModels refuses to start when the LLM gateway publishes a model
// list and that list lacks a model an enabled analyzer names. Without it the
// daemon starts healthy and every job stops at that analyzer's first call.
//
// The models are the ones the registered analyzers report (CacheModels), so a
// disabled analyzer is not checked; registry is nil for a role that runs no
// analyzers. An analyzer's empty alias resolves to llm.default_model or
// llm.embedding_model, as the worker resolves it; an alias that resolves to
// nothing is skipped, because the job reports that itself. Only the global llm
// settings are read: a tenant override that names another model or gateway is
// not checked here. extraction adds catalog.llm_extraction.model, global and
// per tenant, for every tenant extraction is enabled for; its users are named
// "catalog.llm_extraction".
//
// A gateway whose model list cannot be read (it publishes none, the key may
// not read it, or the read fails) does not stop startup: the check is a
// convenience, and the per-job model probe still catches a missing model. A
// gateway entry with a "*" is a wildcard route and covers any name it matches.
func checkGatewayModels(ctx context.Context, gateway llmclient.ModelCatalog, llm config.LLMConfig, registry *analyzer.Registry, extraction config.LLMExtractionConfig) error {
	users := map[string][]string{} // resolved model name -> analyzers naming it
	const extractionUser = "catalog.llm_extraction"
	addExtraction := func(tc config.LLMExtractionTenantConfig) {
		if tc.Enabled && tc.Model != "" && !slices.Contains(users[tc.Model], extractionUser) {
			users[tc.Model] = append(users[tc.Model], extractionUser)
		}
	}
	addExtraction(extraction.ForTenant(""))
	for tenantID := range extraction.TenantOverrides {
		addExtraction(extraction.ForTenant(tenantID))
	}
	var analyzers []analyzer.RegisteredAnalyzer
	if registry != nil {
		analyzers = registry.All()
	}
	for _, ra := range analyzers {
		c, ok := analyzer.AsCacheable(ra)
		if !ok {
			continue
		}
		for _, use := range c.CacheModels() {
			model := use.Alias
			if model == "" {
				model = llm.DefaultModel
				if use.Kind == analyzer.ModelEmbedding {
					model = llm.EmbeddingModel
				}
			}
			if model != "" && !slices.Contains(users[model], ra.Name()) {
				users[model] = append(users[model], ra.Name())
			}
		}
	}
	if len(users) == 0 {
		return nil
	}

	deployments, err := gateway.ModelCatalog(ctx)
	if err != nil {
		const msg = "could not check that the LLM gateway serves the configured models, so a model it lacks will stop a job at its first call instead of stopping startup"
		if errors.Is(err, llmclient.ErrModelCatalogUnsupported) {
			slog.InfoContext(ctx, msg, "reason", "the gateway publishes no model list")
		} else {
			slog.WarnContext(ctx, msg, "error", err)
		}
		return nil
	}

	served := make([]string, 0, len(deployments))
	for _, d := range deployments {
		if d.Alias != "" && !slices.Contains(served, d.Alias) {
			served = append(served, d.Alias)
		}
	}
	slices.Sort(served)

	var missing []string
	for model, analyzers := range users {
		if !gatewayServes(served, model) {
			slices.Sort(analyzers)
			missing = append(missing, fmt.Sprintf("%q (%s)", model, strings.Join(analyzers, ", ")))
		}
	}
	if len(missing) == 0 {
		return nil
	}
	slices.Sort(missing)

	shown := served[:min(len(served), maxServedModelsShown)]
	quoted := make([]string, len(shown))
	for i, s := range shown {
		quoted[i] = fmt.Sprintf("%q", s)
	}
	servedText := "no models"
	if len(quoted) > 0 {
		servedText = strings.Join(quoted, ", ")
		if more := len(served) - len(shown); more > 0 {
			servedText += fmt.Sprintf(" and %d more", more)
		}
	}

	// The configured URL may hold a password or a key in its query.
	shownURL := "(llm.gateway_url)"
	if u, err := url.Parse(llm.GatewayURL); err == nil {
		shownURL = redactURL(u)
	}
	return fmt.Errorf("%w: LLM gateway %s has no model named %s. crosscodexd refuses to start because every job or import would stop "+
		"where those models are used. The gateway serves: %s. Add the missing names to the gateway's model list, or name models it "+
		"serves in analysis.<analyzer>.models (llm.default_model and llm.embedding_model for an analyzer that names none) "+
		"and, for LLM extraction at catalog import, catalog.llm_extraction.model",
		errGatewayModelMissing, shownURL, strings.Join(missing, ", "), servedText)
}

// gatewayServes reports whether model is one of served or matches a wildcard
// route among them.
func gatewayServes(served []string, model string) bool {
	for _, s := range served {
		if s == model {
			return true
		}
		if strings.Contains(s, "*") {
			if ok, err := path.Match(s, model); err == nil && ok {
				return true
			}
		}
	}
	return false
}
