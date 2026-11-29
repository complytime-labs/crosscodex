package catalog

import (
	"context"

	"github.com/complytime-labs/crosscodex/pkg/llmclient"
)

// LLMEmbedder adapts pkg/llmclient.Client to oscal.Embedder.
type LLMEmbedder struct {
	client   llmclient.Client
	model    string
	tenantID string
}

func NewLLMEmbedder(client llmclient.Client, model, tenantID string) *LLMEmbedder {
	return &LLMEmbedder{client: client, model: model, tenantID: tenantID}
}

func (a *LLMEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	resp, err := a.client.Embed(ctx, &llmclient.EmbeddingRequest{
		Model:    a.model,
		Input:    texts,
		TenantID: a.tenantID,
	})
	if err != nil {
		return nil, err
	}
	vectors := make([][]float32, len(resp.Data))
	for _, d := range resp.Data {
		if d.Index < len(vectors) {
			vectors[d.Index] = d.Embedding
		}
	}
	return vectors, nil
}
