package kglib

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNewEmbedder(t *testing.T) {
	tests := []struct {
		name      string
		apiKey    string
		model     string
		wantErr   bool
		wantModel string
	}{
		{
			// An empty model is refused rather than defaulting to OpenAI.
			// It defaulted once, and that default was a silent instruction to
			// upload the caller's text whenever OPENAI_API_KEY happened to be
			// set — see NewEmbedder's doc comment.
			name:    "empty model is an error, not a default",
			apiKey:  "test-key",
			model:   "",
			wantErr: true,
		},
		{
			name:    "blank model is an error too",
			apiKey:  "test-key",
			model:   "   ",
			wantErr: true,
		},
		{
			name:      "explicit OpenAI model",
			apiKey:    "test-key",
			model:     "text-embedding-3-large",
			wantErr:   false,
			wantModel: "text-embedding-3-large",
		},
		{
			name:      "OpenAI with prefix",
			apiKey:    "test-key",
			model:     "openai:text-embedding-3-small",
			wantErr:   false,
			wantModel: "text-embedding-3-small",
		},
		{
			name:    "OpenAI missing API key",
			apiKey:  "",
			model:   "text-embedding-3-small",
			wantErr: true,
		},
		{
			name:      "Ollama with model name",
			apiKey:    "",
			model:     "ollama:nomic-embed-text",
			wantErr:   false,
			wantModel: "nomic-embed-text",
		},
		{
			name:      "Ollama direct model name",
			apiKey:    "",
			model:     "nomic-embed-text",
			wantErr:   false,
			wantModel: "nomic-embed-text",
		},
		{
			name:      "unsupported model defaults to Ollama",
			apiKey:    "",
			model:     "custom-model",
			wantErr:   false,
			wantModel: "custom-model",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			embedder, err := NewEmbedder(tt.apiKey, tt.model)
			if (err != nil) != tt.wantErr {
				t.Errorf("NewEmbedder() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if err == nil && embedder.Model() != tt.wantModel {
				t.Errorf("NewEmbedder() model = %v, want %v", embedder.Model(), tt.wantModel)
			}
		})
	}
}

func TestOpenAIEmbedder(t *testing.T) {
	// Mock OpenAI API server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			http.NotFound(w, r)
			return
		}

		var req struct {
			Input []string `json:"input"`
			Model string   `json:"model"`
		}

		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		// Generate mock embeddings
		data := make([]map[string]interface{}, len(req.Input))
		for i := range req.Input {
			// Create a simple mock embedding (1536 dimensions for text-embedding-3-small)
			embedding := make([]float64, 1536)
			for j := range embedding {
				embedding[j] = 0.1
			}

			data[i] = map[string]interface{}{
				"object":    "embedding",
				"index":     i,
				"embedding": embedding,
			}
		}

		response := map[string]interface{}{
			"object": "list",
			"data":   data,
			"model":  req.Model,
			"usage": map[string]int{
				"prompt_tokens": 10,
				"total_tokens":  10,
			},
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(response)
	}))
	defer server.Close()

	// Note: We can't easily mock the OpenAI SDK without modifying the implementation
	// These tests verify the interface but won't make real API calls
	t.Run("basic properties", func(t *testing.T) {
		embedder, err := NewOpenAIEmbedder("test-key", "text-embedding-3-small")
		if err != nil {
			t.Fatalf("NewOpenAIEmbedder() error = %v", err)
		}

		if embedder.Model() != "text-embedding-3-small" {
			t.Errorf("Model() = %v, want text-embedding-3-small", embedder.Model())
		}

		if embedder.Dimensions() != 1536 {
			t.Errorf("Dimensions() = %v, want 1536", embedder.Dimensions())
		}
	})

	// These tests won't actually call the API without a real key
	t.Run("embed single text", func(t *testing.T) {
		embedder, _ := NewOpenAIEmbedder("test-key", "text-embedding-3-small")
		_, err := embedder.Embed(context.Background(), []string{"test"})
		// We expect an error since we don't have a real API key
		if err == nil {
			t.Log("Note: Embedding succeeded (using real API key)")
		}
	})

	t.Run("embed multiple texts", func(t *testing.T) {
		embedder, _ := NewOpenAIEmbedder("test-key", "text-embedding-3-small")
		_, err := embedder.Embed(context.Background(), []string{"test1", "test2"})
		// We expect an error since we don't have a real API key
		if err == nil {
			t.Log("Note: Embedding succeeded (using real API key)")
		}
	})

	t.Run("embed empty list", func(t *testing.T) {
		embedder, _ := NewOpenAIEmbedder("test-key", "text-embedding-3-small")
		result, err := embedder.Embed(context.Background(), []string{})
		if err != nil {
			t.Fatalf("Embed() error = %v", err)
		}
		if len(result) != 0 {
			t.Errorf("Embed() returned %d embeddings, want 0", len(result))
		}
	})
}

func TestOllamaEmbedder(t *testing.T) {
	// Mock Ollama API server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/api/embeddings") {
			http.NotFound(w, r)
			return
		}

		var req struct {
			Model  string `json:"model"`
			Prompt string `json:"prompt"`
		}

		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		// Generate mock embedding (768 dimensions for nomic-embed-text)
		embedding := make([]float64, 768)
		for i := range embedding {
			embedding[i] = 0.1
		}

		response := map[string]interface{}{
			"embedding": embedding,
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(response)
	}))
	defer server.Close()

	t.Run("basic properties", func(t *testing.T) {
		embedder := NewOllamaEmbedder("nomic-embed-text")

		if embedder.Model() != "nomic-embed-text" {
			t.Errorf("Model() = %v, want nomic-embed-text", embedder.Model())
		}

		if embedder.Dimensions() != 768 {
			t.Errorf("Dimensions() = %v, want 768", embedder.Dimensions())
		}
	})

	t.Run("embed single text", func(t *testing.T) {
		embedder := NewOllamaEmbedder("nomic-embed-text")
		embedder.baseURL = server.URL

		result, err := embedder.Embed(context.Background(), []string{"test"})
		if err != nil {
			t.Fatalf("Embed() error = %v", err)
		}

		if len(result) != 1 {
			t.Fatalf("Embed() returned %d embeddings, want 1", len(result))
		}

		if len(result[0]) != 768 {
			t.Errorf("Embedding has %d dimensions, want 768", len(result[0]))
		}
	})

	t.Run("embed multiple texts", func(t *testing.T) {
		embedder := NewOllamaEmbedder("nomic-embed-text")
		embedder.baseURL = server.URL

		result, err := embedder.Embed(context.Background(), []string{"test1", "test2"})
		if err != nil {
			t.Fatalf("Embed() error = %v", err)
		}

		if len(result) != 2 {
			t.Fatalf("Embed() returned %d embeddings, want 2", len(result))
		}
	})

	t.Run("embed empty list", func(t *testing.T) {
		embedder := NewOllamaEmbedder("nomic-embed-text")
		result, err := embedder.Embed(context.Background(), []string{})
		if err != nil {
			t.Fatalf("Embed() error = %v", err)
		}
		if len(result) != 0 {
			t.Errorf("Embed() returned %d embeddings, want 0", len(result))
		}
	})
}

func TestProviderFor(t *testing.T) {
	// The direction that matters is hosted-vs-local. A name the UI calls local
	// being dispatched as hosted is an upload that cannot be taken back, so
	// each case asserts the provider, not just the trimmed name.
	tests := []struct {
		model        string
		wantProvider EmbedProvider
		wantName     string
	}{
		{"text-embedding-3-small", ProviderOpenAI, "text-embedding-3-small"},
		{"text-embedding-3-large", ProviderOpenAI, "text-embedding-3-large"},
		{"openai:anything", ProviderOpenAI, "anything"},
		{"ollama:nomic-embed-text", ProviderOllama, "nomic-embed-text"},
		{"nomic-embed-text", ProviderOllama, "nomic-embed-text"},
		{"bge-m3", ProviderOllama, "bge-m3"},
		{"qwen3-embedding:0.6b", ProviderOllama, "qwen3-embedding:0.6b"},
		// A typo must not become an upload: anything unrecognised is local.
		{"text-embeddings-3-small", ProviderOllama, "text-embeddings-3-small"},
		{"custom-model", ProviderOllama, "custom-model"},
	}
	for _, tt := range tests {
		t.Run(tt.model, func(t *testing.T) {
			provider, name := ProviderFor(tt.model)
			if provider != tt.wantProvider {
				t.Errorf("ProviderFor(%q) provider = %q, want %q", tt.model, provider, tt.wantProvider)
			}
			if name != tt.wantName {
				t.Errorf("ProviderFor(%q) name = %q, want %q", tt.model, name, tt.wantName)
			}
			if got := provider.Hosted(); got != (tt.wantProvider == ProviderOpenAI) {
				t.Errorf("ProviderFor(%q).Hosted() = %v", tt.model, got)
			}
		})
	}
}

// TestProviderForAgreesWithNewEmbedder pins the two together. ProviderFor is
// exported so a CLI can TELL the user where their text will go; if it ever
// disagreed with the dispatch NewEmbedder actually performs, the CLI would be
// confidently wrong about exactly the thing that cannot be undone.
func TestProviderForAgreesWithNewEmbedder(t *testing.T) {
	for _, model := range []string{
		"text-embedding-3-small", "openai:x", "ollama:y", "bge-m3", "custom-model",
	} {
		provider, _ := ProviderFor(model)
		// An OpenAI dispatch is observable without a network call: it is the
		// only one that requires an API key.
		_, err := NewEmbedder("", model)
		gotHosted := err != nil
		if gotHosted != provider.Hosted() {
			t.Errorf("model %q: ProviderFor says hosted=%v, but NewEmbedder with no key err=%v",
				model, provider.Hosted(), err)
		}
	}
}
