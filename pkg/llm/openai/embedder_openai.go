package openai

import (
	"context"
	"fmt"

	"github.com/hung12ct/gopheragent/pkg/tools"
	"github.com/sashabaranov/go-openai"
	"golang.org/x/sync/errgroup"
)

// Embedder implements tools.Embedder using OpenAI's embeddings API.
//
// text-embedding-3-small is the default — 1536 dimensions, ~$0.02/1M tokens,
// and more than enough lexical/semantic signal for tool-description ranking.
// Pass model = "" to use the default, or a specific model id (e.g.
// openai.LargeEmbedding3 for higher fidelity at ~6x the cost).
type Embedder struct {
	client *openai.Client
	model  openai.EmbeddingModel
}

// NewEmbedder constructs an embedder. apiKey falls back to
// OPENAI_API_KEY, unless WithBaseURL names another endpoint. model defaults to text-embedding-3-small.
// Pass WithBaseURL to embed against an OpenAI-compatible endpoint
// (Ollama, vLLM, Together, a gateway) instead of api.openai.com.
func NewEmbedder(apiKey string, model string, opts ...ClientOption) (*Embedder, error) {
	client, err := newClientFor(apiKey, "NewEmbedder", opts)
	if err != nil {
		return nil, err
	}
	m := openai.SmallEmbedding3
	if model != "" {
		m = openai.EmbeddingModel(model)
	}
	return &Embedder{client: client, model: m}, nil
}

// The API's limits for one embeddings request. The token limit is applied to
// bytes: a token is at least one byte, so a batch within it always fits, and
// no tokenizer is needed.
const (
	maxEmbedInputs = 2048
	maxEmbedTokens = 300_000
	// embedParallel bounds the requests one Embed call has in flight.
	embedParallel = 4
)

// Embed returns one vector per input in the same order. Empty input returns
// (nil, nil). Input over the API's limits for one request is sent as several,
// a few at a time; the first failure cancels the rest and fails the call.
func (e *Embedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	out := make([][]float32, len(texts))
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(embedParallel)
	for start := 0; start < len(texts); {
		end := start + embedBatchLen(texts[start:])
		batch, dst := texts[start:end], out[start:end]
		g.Go(func() error { return e.embedBatch(ctx, batch, dst) })
		start = end
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return out, nil
}

// embedBatchLen returns how many of the leading texts fit in one request. It
// is at least 1: a text too long on its own is left for the API to refuse.
func embedBatchLen(texts []string) int {
	size := 0
	for i, t := range texts {
		size += len(t)
		if i == maxEmbedInputs || (i > 0 && size > maxEmbedTokens) {
			return i
		}
	}
	return len(texts)
}

// embedBatch embeds texts with one request, writing each vector to the same
// position in dst.
func (e *Embedder) embedBatch(ctx context.Context, texts []string, dst [][]float32) error {
	resp, err := e.client.CreateEmbeddings(ctx, openai.EmbeddingRequest{
		Input: texts,
		Model: e.model,
	})
	if err != nil {
		return fmt.Errorf("openai: Embedder: create embeddings: %w", classifyErr(err))
	}
	if len(resp.Data) != len(texts) {
		return fmt.Errorf("openai: Embedder: got %d embeddings for %d inputs", len(resp.Data), len(texts))
	}
	for _, d := range resp.Data {
		if d.Index < 0 || d.Index >= len(texts) {
			return fmt.Errorf("openai: Embedder: embedding index %d out of range", d.Index)
		}
		dst[d.Index] = d.Embedding
	}
	return nil
}

var _ tools.Embedder = (*Embedder)(nil)
