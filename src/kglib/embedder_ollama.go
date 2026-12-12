package kglib

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

// OllamaEmbedder implements the Embedder interface using Ollama's local API
type OllamaEmbedder struct {
	client  *http.Client
	baseURL string
	model   string
	dims    int
}

// ollamaModelDims is the native width of the embedding models Ollama serves.
//
// Needed because Ollama does not report a model's dimensions until it has
// embedded something, and Dimensions() is consulted before that. Every entry
// is narrower than EmbeddingDims and so is zero-padded on write.
//
// The table is advisory, not authoritative: fitEmbedding measures the vector
// that actually arrives, so an unlisted or mis-listed model still stores
// correctly. Its only job is to let checkEmbedderDimensions reject a model
// that cannot fit before the corpus is sent to it.
var ollamaModelDims = map[string]int{
	"nomic-embed-text":        768,
	"mxbai-embed-large":       1024,
	"bge-m3":                  1024,
	"bge-large":               1024,
	"snowflake-arctic-embed":  1024,
	"snowflake-arctic-embed2": 1024,
	"all-minilm":              384,
	"qwen3-embedding":         1024,
}

// ollamaBaseURL resolves the Ollama endpoint, honouring OLLAMA_HOST.
//
// This used to be hardcoded to localhost while `kg embed --help` told the user
// to set OLLAMA_HOST, so following the documentation had no effect whatsoever.
// Ollama's own convention allows a bare host:port as well as a full URL, so
// both are accepted.
func ollamaBaseURL() string {
	host := strings.TrimSpace(os.Getenv("OLLAMA_HOST"))
	if host == "" {
		return "http://localhost:11434"
	}
	if !strings.Contains(host, "://") {
		host = "http://" + host
	}
	return strings.TrimRight(host, "/")
}

// NewOllamaEmbedder creates an Ollama embedder
func NewOllamaEmbedder(model string) *OllamaEmbedder {
	if model == "" {
		model = "nomic-embed-text"
	}

	// Strip any tag ("bge-m3:latest") before looking the width up. Zero means
	// unknown, which checkEmbedderDimensions treats as "cannot pre-check"
	// rather than as an error.
	dims := ollamaModelDims[strings.SplitN(model, ":", 2)[0]]

	return &OllamaEmbedder{
		// A deadline, because this embedder makes one request per text: a
		// backfill is thousands of sequential calls, and with no timeout a
		// single hung request stalls the whole run with nothing to show for it.
		client:  &http.Client{Timeout: 60 * time.Second},
		baseURL: ollamaBaseURL(),
		model:   model,
		dims:    dims,
	}
}

// Embed generates embeddings using Ollama's API
func (e *OllamaEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return [][]float32{}, nil
	}

	result := make([][]float32, len(texts))

	for i, text := range texts {
		embedding, err := e.embedSingle(ctx, text)
		if err != nil {
			return nil, fmt.Errorf("embed text %d: %w", i, err)
		}
		result[i] = embedding
	}

	return result, nil
}

// embedSingle embeds a single text
func (e *OllamaEmbedder) embedSingle(ctx context.Context, text string) ([]float32, error) {
	reqBody := map[string]interface{}{
		"model":  e.model,
		"prompt": text,
	}

	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", e.baseURL+"/api/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := e.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("http request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ollama API returned status %d", resp.StatusCode)
	}

	var result struct {
		Embedding []float64 `json:"embedding"`
	}

	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}

	// Convert float64 to float32
	embedding := make([]float32, len(result.Embedding))
	for i, val := range result.Embedding {
		embedding[i] = float32(val)
	}

	return embedding, nil
}

// Dimensions returns the embedding vector size
func (e *OllamaEmbedder) Dimensions() int {
	return e.dims
}

// Model returns the model name
func (e *OllamaEmbedder) Model() string {
	return e.model
}
