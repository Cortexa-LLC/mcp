package kglib

import (
	"context"
	"fmt"
	"strings"
)

// Embedder generates vector embeddings for text
type Embedder interface {
	// Embed generates embeddings for a batch of texts
	Embed(ctx context.Context, texts []string) ([][]float32, error)

	// Dimensions returns the size of the embedding vectors
	Dimensions() int

	// Model returns the name of the embedding model
	Model() string
}

// EmbedProvider is the service a model name resolves to.
type EmbedProvider string

const (
	// ProviderOpenAI uploads every text it is given to OpenAI's API.
	ProviderOpenAI EmbedProvider = "openai"
	// ProviderOllama sends them to an Ollama host, by default on localhost.
	ProviderOllama EmbedProvider = "ollama"
)

// Hosted reports whether this provider sends text off the machine.
func (p EmbedProvider) Hosted() bool { return p == ProviderOpenAI }

// ProviderFor reports which service a model name resolves to, and the bare
// model name to send it.
//
// Exported because the dispatch rule is user-visible, not an implementation
// detail: a tool that records a model has to be able to tell the user whether
// the name they typed means "upload my text to OpenAI" or "keep it local", and
// the difference is carried entirely by these prefixes. A second copy of the
// rules written for that purpose would drift from this one, and the direction
// of the drift — a name the UI calls local being dispatched as hosted — is the
// one that cannot be taken back.
//
// Note the default arm: anything unprefixed is Ollama. So "bge-m3" is local,
// while only an explicit "openai:" or a "text-embedding-" name is hosted,
// which keeps a typo from becoming an upload.
func ProviderFor(model string) (EmbedProvider, string) {
	switch {
	case strings.HasPrefix(model, "openai:"):
		return ProviderOpenAI, strings.TrimPrefix(model, "openai:")
	case strings.HasPrefix(model, "ollama:"):
		return ProviderOllama, strings.TrimPrefix(model, "ollama:")
	case strings.HasPrefix(model, "text-embedding-"):
		return ProviderOpenAI, model
	default:
		return ProviderOllama, model
	}
}

// NewEmbedder creates an embedder for an explicit model name.
// Supports:
//   - OpenAI models: "text-embedding-3-small", "text-embedding-3-large", "openai:model-name"
//   - Ollama models: "ollama:nomic-embed-text", "nomic-embed-text", etc.
//
// An empty model is an ERROR, not a default. It used to mean
// "text-embedding-3-small", which made an unset KNOWLEDGE_EMBED_MODEL into a
// silent instruction to upload the caller's text to OpenAI whenever an API key
// happened to be in the environment — observed in the field: a knowledge graph
// whose vectors had been built locally was rebuilt through the hosted API by a
// `kg embed --reset` that named no model, and nothing in the output said the
// provider had changed until the model stamp was read back afterwards.
// Choosing a provider is the caller's to make explicitly; see
// knowledge.ResolveEmbedModelForWrite for the precedence that makes it.
func NewEmbedder(apiKey, model string) (Embedder, error) {
	if strings.TrimSpace(model) == "" {
		return nil, fmt.Errorf("no embedding model named: " +
			"pass one explicitly (an empty model is not a default, because the " +
			"choice decides whether the text stays on this machine)")
	}
	provider, name := ProviderFor(model)
	if provider == ProviderOpenAI {
		return NewOpenAIEmbedder(apiKey, name)
	}
	return NewOllamaEmbedder(name), nil
}
