package kglib

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// embeddingDim matches the FLOAT[1536] schema column used by the knowledge store.
const embeddingDim = 1536

// mockEmbedder is a simple Embedder implementation for tests that returns
// deterministic fixed-length vectors.
type mockEmbedder struct {
	dim int
}

func (m *mockEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range texts {
		vec := make([]float32, m.dim)
		// Produce a simple non-zero vector so HNSW accepts the node.
		for j := range vec {
			vec[j] = float32(i+1) * 0.01
		}
		out[i] = vec
	}
	return out, nil
}

func (m *mockEmbedder) Dimensions() int { return m.dim }
func (m *mockEmbedder) Model() string   { return "mock" }

// TestBatchEmbed_HNSWInvalidation verifies that after BatchEmbed writes entity
// embeddings the HNSW vector index cache for that project is cleared, so the
// next VectorSearch builds a fresh index rather than serving stale results.
func TestBatchEmbed_HNSWInvalidation(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	projectID := "proj-invalidation-test"
	ctx := context.Background()
	embedder := &mockEmbedder{dim: embeddingDim}

	// Create two entities (no embeddings yet).
	e1, err := store.CreateEntity("auth.go", "file", projectID)
	if err != nil {
		t.Fatalf("CreateEntity e1: %v", err)
	}
	e2, err := store.CreateEntity("handler.go", "file", projectID)
	if err != nil {
		t.Fatalf("CreateEntity e2: %v", err)
	}

	// Warm up the HNSW cache (with empty index – no embeddings exist yet).
	// After this, an entry exists in hnswIdx.indices for projectID.
	store.hnswIdx.get(projectID, func(exact bool) (*projectIndex, error) {
		return store.buildIndex(projectID, exact)
	})

	// Sanity-check: cache entry exists before BatchEmbed.
	store.hnswIdx.mu.Lock()
	_, existsBefore := store.hnswIdx.indices[projectID]
	store.hnswIdx.mu.Unlock()
	if !existsBefore {
		t.Fatal("expected HNSW cache entry to exist before BatchEmbed")
	}

	// Run BatchEmbed – this should persist embeddings for e1 and e2 and then
	// call hnswIdx.invalidate(projectID) exactly once.
	if err := store.BatchEmbed(ctx, projectID, embedder); err != nil {
		t.Fatalf("BatchEmbed: %v", err)
	}

	// After BatchEmbed the cache entry must have been removed (invalidated).
	store.hnswIdx.mu.Lock()
	_, existsAfter := store.hnswIdx.indices[projectID]
	store.hnswIdx.mu.Unlock()
	if existsAfter {
		t.Error("expected HNSW cache to be invalidated after BatchEmbed, but entry still present")
	}

	// Verify both entities now have embeddings persisted.
	e1Updated, err := store.GetEntity(e1.ID, projectID)
	if err != nil {
		t.Fatalf("GetEntity e1: %v", err)
	}
	if e1Updated == nil {
		t.Fatal("entity e1 not found after BatchEmbed")
	}

	e2Updated, err := store.GetEntity(e2.ID, projectID)
	if err != nil {
		t.Fatalf("GetEntity e2: %v", err)
	}
	if e2Updated == nil {
		t.Fatal("entity e2 not found after BatchEmbed")
	}
}

// TestBatchEmbed_NoInvalidationWhenNoEntities verifies that when BatchEmbed
// finds no un-embedded entities the HNSW cache is NOT touched, since entity
// embeddings did not change.
func TestBatchEmbed_NoInvalidationWhenNoEntities(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	projectID := "proj-no-entity-test"
	ctx := context.Background()
	embedder := &mockEmbedder{dim: embeddingDim}

	// Warm up the HNSW cache with an empty index.
	store.hnswIdx.get(projectID, func(exact bool) (*projectIndex, error) {
		return store.buildIndex(projectID, exact)
	})

	// Sanity-check: cache entry exists.
	store.hnswIdx.mu.Lock()
	_, existsBefore := store.hnswIdx.indices[projectID]
	store.hnswIdx.mu.Unlock()
	if !existsBefore {
		t.Fatal("expected HNSW cache entry before BatchEmbed")
	}

	// BatchEmbed on a project with no entities should be a no-op for the cache.
	if err := store.BatchEmbed(ctx, projectID, embedder); err != nil {
		t.Fatalf("BatchEmbed: %v", err)
	}

	// Cache entry should still be present – no entity embeddings were changed.
	store.hnswIdx.mu.Lock()
	_, existsAfter := store.hnswIdx.indices[projectID]
	store.hnswIdx.mu.Unlock()
	if !existsAfter {
		t.Error("HNSW cache should NOT be invalidated when no entity embeddings were written")
	}
}

// TestSetEmbedding_HNSWInvalidation verifies that the single-entity
// SetEmbedding path also invalidates the HNSW cache after persisting an
// embedding.
func TestSetEmbedding_HNSWInvalidation(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	projectID := "proj-set-embedding-test"

	// Create an entity.
	entity, err := store.CreateEntity("service.go", "file", projectID)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}

	// Warm up the HNSW cache.
	store.hnswIdx.get(projectID, func(exact bool) (*projectIndex, error) {
		return store.buildIndex(projectID, exact)
	})

	store.hnswIdx.mu.Lock()
	_, existsBefore := store.hnswIdx.indices[projectID]
	store.hnswIdx.mu.Unlock()
	if !existsBefore {
		t.Fatal("expected HNSW cache entry before SetEmbedding")
	}

	// Call SetEmbedding – it should invalidate the cache.
	embedding := make([]float32, embeddingDim)
	for i := range embedding {
		embedding[i] = float32(i) * 0.1
	}
	if err := store.SetEmbedding(entity.ID, projectID, embedding); err != nil {
		t.Fatalf("SetEmbedding: %v", err)
	}

	store.hnswIdx.mu.Lock()
	_, existsAfter := store.hnswIdx.indices[projectID]
	store.hnswIdx.mu.Unlock()
	if existsAfter {
		t.Error("expected HNSW cache to be invalidated after SetEmbedding")
	}
}

// SetObservationEmbedding must be project-scoped: a write addressed with the
// wrong project id must not reach an observation in another project. Proven via
// GetUnembeddedObservations, which lists only observations whose embedding is
// still NULL — a write that matched would drop the observation from the list.
func TestSetObservationEmbedding_ProjectScoped(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	const projectID = "obs-embed-scope"
	entity, err := store.CreateEntity("auth.go", "file", projectID)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	obs, err := store.CreateObservation(entity.ID, "token TTL is 15m", projectID)
	if err != nil {
		t.Fatalf("CreateObservation: %v", err)
	}

	embedding := make([]float32, embeddingDim)
	for i := range embedding {
		embedding[i] = 0.1
	}

	// Wrong project: the pk PK("other", obs.ID) exists nowhere, so the match is
	// empty and the observation stays un-embedded.
	if err := store.SetObservationEmbedding(obs.ID, "other-project", embedding); err != nil {
		t.Fatalf("SetObservationEmbedding (wrong project): %v", err)
	}
	unembedded, err := store.GetUnembeddedObservations(projectID)
	if err != nil {
		t.Fatalf("GetUnembeddedObservations: %v", err)
	}
	if len(unembedded) != 1 {
		t.Fatalf("a wrong-project write changed the embedding: got %d un-embedded, want 1", len(unembedded))
	}

	// Correct project: the write lands and the observation is no longer un-embedded.
	if err := store.SetObservationEmbedding(obs.ID, projectID, embedding); err != nil {
		t.Fatalf("SetObservationEmbedding (correct project): %v", err)
	}
	unembedded, err = store.GetUnembeddedObservations(projectID)
	if err != nil {
		t.Fatalf("GetUnembeddedObservations after correct write: %v", err)
	}
	if len(unembedded) != 0 {
		t.Errorf("correct-project write did not set the embedding: got %d un-embedded, want 0", len(unembedded))
	}
}

// failAfterFirstBatch embeds one batch successfully and then fails, which is
// what a network blip or a provider error looks like partway through a
// multi-batch run.
type failAfterFirstBatch struct {
	name  string
	dim   int
	calls int
}

func (f *failAfterFirstBatch) Embed(_ context.Context, texts []string) ([][]float32, error) {
	f.calls++
	if f.calls > 1 {
		return nil, errors.New("provider went away")
	}
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = make([]float32, f.dim)
		for j := range out[i] {
			out[i][j] = 0.01
		}
	}
	return out, nil
}

func (f *failAfterFirstBatch) Dimensions() int { return f.dim }
func (f *failAfterFirstBatch) Model() string   { return f.name }

// A run that fails partway still leaves a stamp naming the model that wrote
// the vectors it did write — and that stamp is what stops a retry with a
// different model from mixing two coordinate spaces in one graph.
//
// The mechanics are the stamp's position relative to the first write; the
// property is the refusal, so that is what is asserted. Stamping only after
// the last batch leaves the partial vectors unstamped, and checkEmbedModel
// reads a missing stamp as "nothing to contradict", so the retry is waved
// through and the graph silently ends up holding both models' vectors.
func TestBatchEmbedStampsTheModelBeforeAPartialRunCanLeaveVectorsUnstamped(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	const projectID = "partial-embed-run"
	// More than maxEmbedBatch, so embedInBatches makes a second call that the
	// embedder fails — with the first batch already written to the graph.
	for i := 0; i < maxEmbedBatch+64; i++ {
		if _, err := store.CreateEntity(fmt.Sprintf("entity-%04d.go", i), "file", projectID); err != nil {
			t.Fatalf("CreateEntity %d: %v", i, err)
		}
	}

	first := &failAfterFirstBatch{name: "model-a", dim: 768}
	if err := store.BatchEmbed(context.Background(), projectID, first); err == nil {
		t.Fatal("BatchEmbed returned nil for a run whose second batch failed")
	}
	if first.calls < 2 {
		t.Fatalf("the embedder was called %d times; the test needs a multi-batch run "+
			"for the partial-failure window to exist at all", first.calls)
	}

	// The vectors from the first batch are in the graph, so the graph must say
	// which model produced them.
	hasVectors, err := store.HasEmbeddings(projectID)
	if err != nil {
		t.Fatalf("HasEmbeddings: %v", err)
	}
	if !hasVectors {
		t.Fatal("the failed run wrote no vectors at all; there is nothing for a stamp " +
			"to describe and this test proves nothing")
	}
	meta, err := store.GetMeta(projectID)
	if err != nil || meta == nil {
		t.Fatalf("GetMeta: %v, %v", meta, err)
	}
	if meta.EmbedModel != "model-a" {
		t.Errorf("recorded model is %q, want model-a — vectors are in the graph, so "+
			"the model that wrote them must be stamped even though the run failed",
			meta.EmbedModel)
	}

	// The property that stamp exists for: a retry with a different model is
	// refused rather than quietly embedding the remainder into the same graph.
	second := &failAfterFirstBatch{name: "model-b", dim: 1024}
	err = store.BatchEmbed(context.Background(), projectID, second)
	if err == nil {
		t.Fatal("a retry with a second model was allowed; the graph now mixes two " +
			"embedding spaces with no trace of it")
	}
	for _, want := range []string{"model-a", "model-b"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q should name %q, so the operator can see which two "+
				"models are involved", err, want)
		}
	}
}

// The mixing guard compares what two different hands spelled.
//
// `kg config set-embed-model ollama:qwen3-embedding:0.6b` is the string the
// user chose; "qwen3-embedding:0.6b" is what the embedder calls itself once
// ProviderFor has taken the prefix off, and the stamp usually holds the latter
// because BatchEmbed writes embedder.Model(). The stamp can also be seeded
// straight from KNOWLEDGE_EMBED_MODEL by an index run on a graph with no model
// recorded — which is the ordinary state of a graph whose vectors predate this
// check — and then it holds the prefixed spelling instead.
//
// Compared as strings, those two spellings disagree, and the guard refuses a
// graph embedded with the very model about to run: same provider, same model,
// one coordinate space. The refusal tells the user to `kg embed --reset`,
// which would discard vectors that were never at risk. A guard that refuses
// the safe case is a guard that gets switched off.
func TestCheckEmbedModelAcceptsTheSameModelSpelledWithAPrefix(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	const projectID = "prefix-spelling"
	for i := 0; i < 2; i++ {
		if _, err := store.CreateEntity(fmt.Sprintf("entity-%d.go", i), "file", projectID); err != nil {
			t.Fatalf("CreateEntity %d: %v", i, err)
		}
	}
	// One batch, so this embedder succeeds and leaves real vectors behind.
	embedder := &failAfterFirstBatch{name: "qwen3-embedding:0.6b", dim: embeddingDim}
	if err := store.BatchEmbed(context.Background(), projectID, embedder); err != nil {
		t.Fatalf("BatchEmbed: %v", err)
	}
	hasVectors, err := store.HasEmbeddings(projectID)
	if err != nil {
		t.Fatalf("HasEmbeddings: %v", err)
	}
	if !hasVectors {
		t.Fatal("no vectors were written, so checkEmbedModel's refusal path is " +
			"unreachable and this test proves nothing")
	}

	// As an index run would have seeded it from the environment.
	if err := store.SetMeta(KGMeta{
		ProjectID:  projectID,
		EmbedModel: "ollama:qwen3-embedding:0.6b",
	}); err != nil {
		t.Fatalf("SetMeta: %v", err)
	}

	for _, model := range []string{"qwen3-embedding:0.6b", "ollama:qwen3-embedding:0.6b"} {
		if err := store.checkEmbedModel(projectID, model); err != nil {
			t.Errorf("checkEmbedModel(%q) against a stamp of %q = %v, want accepted. "+
				"The prefix is how the provider is named, not a different model, so both "+
				"spellings resolve to the same Ollama model and the same coordinate "+
				"space -- refusing here sends the user to `kg embed --reset` to discard "+
				"vectors that are perfectly good",
				model, "ollama:qwen3-embedding:0.6b", err)
		}
	}

	// A real change of provider must still be refused, in the recorded and
	// requested spellings rather than the trimmed ones.
	if err := store.SetMeta(KGMeta{ProjectID: projectID, EmbedModel: "ollama:bge-m3"}); err != nil {
		t.Fatalf("SetMeta: %v", err)
	}
	err = store.checkEmbedModel(projectID, "text-embedding-3-small")
	if err == nil {
		t.Fatal("a graph embedded with ollama:bge-m3 accepted text-embedding-3-small; " +
			"normalizing the comparison must not stop it refusing a genuine switch")
	}
	for _, want := range []string{"ollama:bge-m3", "text-embedding-3-small"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q should name %q as the user knows it", err, want)
		}
	}
}
