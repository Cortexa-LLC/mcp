package kglib

import "fmt"

// EmbeddingDims is the width of the embedding columns.
//
// It is 1536 because that is what OpenAI's text-embedding-3-small produces, and
// schema.go declares `embedding FLOAT[1536]` on both Entity and Observation.
// Kuzu's ARRAY is fixed width and rejects anything else outright — verified:
//
//	Unsupported casting LIST with incorrect list entry to ARRAY.
//	Expected: 1536, Actual: 768.
//
// That error is why fitEmbedding exists. Every locally-runnable embedding model
// is narrower than this: nomic-embed-text is 768, mxbai-embed-large and bge-m3
// are 1024. Without padding, the schema silently restricts the project to one
// commercial provider.
const EmbeddingDims = 1536

// fitEmbedding widens a vector to the column width by appending zeros.
//
// This is exact, not an approximation, which is the only reason it is
// acceptable. Cosine similarity is dot(a,b)/(|a||b|); appending zeros to both
// vectors adds only 0*0 terms to the dot product and only 0² terms under each
// norm, so every pairwise similarity is bit-identical to the same computation
// at the model's native width. Padding is applied on the write path AND the
// query path for that reason — padding one side only would compare vectors of
// different widths, which is not a similarity at all.
//
// A vector WIDER than the column is refused rather than truncated. Truncating
// a non-Matryoshka embedding discards dimensions that carry meaning and leaves
// a vector that still looks usable, which would be ranked and displayed exactly
// like signal. Models with Matryoshka representation learning can be asked for
// a narrower vector at the API instead, which is a real reduction rather than a
// guess.
func fitEmbedding(vec []float32) ([]float32, error) {
	switch {
	case len(vec) == EmbeddingDims:
		return vec, nil
	case len(vec) > EmbeddingDims:
		return nil, fmt.Errorf(
			"embedding has %d dimensions but the column holds %d: truncating would "+
				"discard meaning, so configure the model to emit %d or fewer "+
				"(models supporting Matryoshka dimensions can be asked for a shorter vector)",
			len(vec), EmbeddingDims, EmbeddingDims)
	case len(vec) == 0:
		return nil, fmt.Errorf("embedding is empty: nothing to store")
	default:
		padded := make([]float32, EmbeddingDims)
		copy(padded, vec)
		return padded, nil
	}
}

// checkEmbedderDimensions rejects an embedder whose vectors cannot be stored,
// before it is asked to produce any.
//
// The point is where the failure happens. Without this the first mismatched
// vector fails inside Kuzu's cast, after the whole corpus has been sent to a
// provider and paid for, with an error that names a LIST and an ARRAY and not
// the model that caused it.
func checkEmbedderDimensions(embedder Embedder) error {
	dims := embedder.Dimensions()
	if dims <= 0 {
		// Not fatal on its own: an embedder that does not know its own width
		// still gets checked per vector by fitEmbedding.
		return nil
	}
	if dims > EmbeddingDims {
		return fmt.Errorf(
			"model %s produces %d-dimensional embeddings but this graph stores %d: "+
				"pick a model with %d dimensions or fewer (narrower vectors are "+
				"zero-padded, which preserves cosine similarity exactly)",
			embedder.Model(), dims, EmbeddingDims, EmbeddingDims)
	}
	return nil
}
