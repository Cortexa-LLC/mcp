package kglib

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// The padding claim the whole local-model story rests on: widening both vectors
// with zeros leaves cosine similarity bit-identical.
//
// Asserted as exact equality rather than near-equality. If it were only
// approximate, padding would be a quiet accuracy change applied to every vector
// in the graph, which is not something to discover later.
func TestPaddingPreservesCosineSimilarityExactly(t *testing.T) {
	native := 768
	a := make([]float32, native)
	b := make([]float32, native)
	for i := range a {
		a[i] = float32(i%17) * 0.031
		b[i] = float32((i*7)%23) * 0.017
	}

	before := cosineSimilarity32(a, b)

	paddedA, err := fitEmbedding(a)
	if err != nil {
		t.Fatalf("fitEmbedding(a): %v", err)
	}
	paddedB, err := fitEmbedding(b)
	if err != nil {
		t.Fatalf("fitEmbedding(b): %v", err)
	}
	if len(paddedA) != EmbeddingDims || len(paddedB) != EmbeddingDims {
		t.Fatalf("padded to %d and %d, want %d", len(paddedA), len(paddedB), EmbeddingDims)
	}

	after := cosineSimilarity32(paddedA, paddedB)
	if before != after {
		t.Errorf("cosine similarity changed from %v to %v under zero-padding; the "+
			"padding is supposed to be exact, not approximate", before, after)
	}
}

func TestFitEmbeddingPadsNarrowVectorsAndKeepsTheirValues(t *testing.T) {
	// 768 and 1024 are the widths of every locally-runnable model worth using.
	for _, dims := range []int{384, 768, 1024} {
		vec := make([]float32, dims)
		for i := range vec {
			vec[i] = float32(i + 1)
		}

		got, err := fitEmbedding(vec)
		if err != nil {
			t.Fatalf("fitEmbedding(%d dims): %v", dims, err)
		}
		if len(got) != EmbeddingDims {
			t.Errorf("fitEmbedding(%d) returned %d dims, want %d", dims, len(got), EmbeddingDims)
		}
		for i := 0; i < dims; i++ {
			if got[i] != vec[i] {
				t.Fatalf("value at %d changed from %v to %v; padding must append, not alter",
					i, vec[i], got[i])
			}
		}
		for i := dims; i < EmbeddingDims; i++ {
			if got[i] != 0 {
				t.Fatalf("padding at %d is %v, want 0", i, got[i])
			}
		}
	}
}

// A wider vector is refused, not truncated. Truncating a non-Matryoshka
// embedding discards dimensions that carry meaning and leaves something that
// still looks like a usable vector.
func TestFitEmbeddingRefusesToTruncate(t *testing.T) {
	_, err := fitEmbedding(make([]float32, EmbeddingDims+1))
	if err == nil {
		t.Fatal("expected an error for an over-wide vector")
	}
	if !strings.Contains(err.Error(), "truncating") {
		t.Errorf("error %q should say why it refuses rather than just that it failed", err)
	}
}

func TestFitEmbeddingRejectsAnEmptyVector(t *testing.T) {
	if _, err := fitEmbedding(nil); err == nil {
		t.Error("expected an error for an empty vector")
	}
}

// Exactly the column width passes through untouched, not copied, so the common
// case allocates nothing.
func TestFitEmbeddingPassesExactWidthThrough(t *testing.T) {
	vec := make([]float32, EmbeddingDims)
	vec[0] = 0.5

	got, err := fitEmbedding(vec)
	if err != nil {
		t.Fatalf("fitEmbedding: %v", err)
	}
	if &got[0] != &vec[0] {
		t.Error("a vector of exactly the column width should be returned as-is")
	}
}

// fakeEmbedder reports a width and returns vectors of a possibly different one,
// which is how a real embedder misbehaves.
type fakeEmbedder struct {
	name       string
	reported   int
	actual     int
	calls      int
	batchSizes []int
}

func (f *fakeEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	f.calls++
	f.batchSizes = append(f.batchSizes, len(texts))
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = make([]float32, f.actual)
		for j := range out[i] {
			out[i][j] = 0.01
		}
	}
	return out, nil
}
func (f *fakeEmbedder) Dimensions() int { return f.reported }
func (f *fakeEmbedder) Model() string   { return f.name }

// An embedder too wide for the column is rejected before anything is sent.
//
// Where the failure happens is the point: without this it surfaces inside
// Kuzu's cast, after the whole corpus has been embedded and paid for, in an
// error that names a LIST and an ARRAY rather than the model.
func TestBatchEmbedRejectsAnOverWideModelBeforeSendingAnything(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()
	addTopic(t, store, "alpha", "some prose", "p")

	wide := &fakeEmbedder{name: "too-wide", reported: EmbeddingDims * 2, actual: EmbeddingDims * 2}
	err := store.BatchEmbed(context.Background(), "p", wide)
	if err == nil {
		t.Fatal("expected a refusal for a model wider than the column")
	}
	if wide.calls != 0 {
		t.Errorf("the embedder was called %d times; the check must run before any "+
			"text is sent", wide.calls)
	}
	if !strings.Contains(err.Error(), "too-wide") {
		t.Errorf("error %q should name the model responsible", err)
	}
}

// A narrow local model embeds successfully, end to end, and its vectors are
// searchable afterwards.
func TestBatchEmbedAcceptsANarrowLocalModel(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()
	addTopic(t, store, "alpha", "some prose about marmalade", "p")

	// 768 is nomic-embed-text, the default local model.
	narrow := &fakeEmbedder{name: "nomic-embed-text", reported: 768, actual: 768}
	if err := store.BatchEmbed(context.Background(), "p", narrow); err != nil {
		t.Fatalf("BatchEmbed with a 768-dimensional model: %v", err)
	}

	has, err := store.HasEmbeddings("p")
	if err != nil {
		t.Fatalf("HasEmbeddings: %v", err)
	}
	if !has {
		t.Fatal("no embeddings were written")
	}

	// The query vector is narrow too, and must be padded on the way in.
	query := make([]float32, 768)
	for i := range query {
		query[i] = 0.01
	}
	results, err := store.VectorSearch("p", query, 5)
	if err != nil {
		t.Fatalf("VectorSearch with a 768-dimensional query: %v", err)
	}
	if len(results) == 0 {
		t.Error("a narrow query vector found nothing; the query path is not being padded")
	}
}

// Texts are sent in chunks, because one call with the whole corpus is a hard
// failure above the provider's array limit — the bug that made `kg embed`
// unusable on this very repository.
func TestBatchEmbedChunksLargeCorpora(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	const count = maxEmbedBatch + 7
	for i := 0; i < count; i++ {
		if _, err := store.CreateEntity(fmt.Sprintf("entity %d", i), "topic", "p"); err != nil {
			t.Fatalf("CreateEntity %d: %v", i, err)
		}
	}

	embedder := &fakeEmbedder{name: "chunky", reported: 768, actual: 768}
	if err := store.BatchEmbed(context.Background(), "p", embedder); err != nil {
		t.Fatalf("BatchEmbed: %v", err)
	}

	if embedder.calls < 2 {
		t.Fatalf("the embedder was called %d time(s) for %d entities; a corpus larger "+
			"than one batch must be split", embedder.calls, count)
	}
	for i, size := range embedder.batchSizes {
		if size > maxEmbedBatch {
			t.Errorf("batch %d held %d texts, above the %d ceiling", i, size, maxEmbedBatch)
		}
	}
}

// Every vector must reach the entity whose text produced it, which chunking is
// the easiest thing to get wrong: the callback is handed a position in the
// original slice, not in the chunk.
func TestBatchEmbedKeepsVectorsAlignedAcrossChunks(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	const count = maxEmbedBatch + 3
	for i := 0; i < count; i++ {
		if _, err := store.CreateEntity(fmt.Sprintf("entity %d", i), "topic", "p"); err != nil {
			t.Fatalf("CreateEntity %d: %v", i, err)
		}
	}

	embedder := &fakeEmbedder{name: "chunky", reported: 768, actual: 768}
	if err := store.BatchEmbed(context.Background(), "p", embedder); err != nil {
		t.Fatalf("BatchEmbed: %v", err)
	}

	// Nothing may be left un-embedded: a misaligned write would store some
	// vector twice and leave another entity with none.
	left, err := store.GetUnembeddedEntities("p")
	if err != nil {
		t.Fatalf("GetUnembeddedEntities: %v", err)
	}
	if len(left) != 0 {
		t.Errorf("%d of %d entities have no embedding after a chunked run; vectors are "+
			"not being matched to the right positions across chunk boundaries",
			len(left), count)
	}
}

// Mixing models is refused, because cosine similarity between vectors from two
// models is not a weak signal but no signal at all.
func TestBatchEmbedRefusesToMixModels(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()
	addTopic(t, store, "alpha", "some prose", "p")

	first := &fakeEmbedder{name: "nomic-embed-text", reported: 768, actual: 768}
	if err := store.BatchEmbed(context.Background(), "p", first); err != nil {
		t.Fatalf("first BatchEmbed: %v", err)
	}

	// A second model, against a graph that now holds the first one's vectors.
	addTopic(t, store, "beta", "more prose", "p")
	second := &fakeEmbedder{name: "mxbai-embed-large", reported: 1024, actual: 1024}
	err := store.BatchEmbed(context.Background(), "p", second)
	if err == nil {
		t.Fatal("expected a refusal when embedding with a second model")
	}
	if second.calls != 0 {
		t.Errorf("the second embedder was called %d times; the refusal must come first",
			second.calls)
	}
	for _, want := range []string{"nomic-embed-text", "mxbai-embed-large", "--reset"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q should mention %q", err, want)
		}
	}
}

// ClearEmbeddings is the way out of that refusal, so the two have to work
// together: after clearing, a different model is accepted.
func TestClearEmbeddingsAllowsADifferentModel(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()
	addTopic(t, store, "alpha", "some prose", "p")

	first := &fakeEmbedder{name: "nomic-embed-text", reported: 768, actual: 768}
	if err := store.BatchEmbed(context.Background(), "p", first); err != nil {
		t.Fatalf("first BatchEmbed: %v", err)
	}

	if err := store.ClearEmbeddings("p"); err != nil {
		t.Fatalf("ClearEmbeddings: %v", err)
	}
	if has, err := store.HasEmbeddings("p"); err != nil || has {
		t.Fatalf("HasEmbeddings after clearing = %v, %v; want false", has, err)
	}

	second := &fakeEmbedder{name: "mxbai-embed-large", reported: 1024, actual: 1024}
	if err := store.BatchEmbed(context.Background(), "p", second); err != nil {
		t.Fatalf("BatchEmbed after clearing: %v", err)
	}

	meta, err := store.GetMeta("p")
	if err != nil || meta == nil {
		t.Fatalf("GetMeta: %v, %v", meta, err)
	}
	if meta.EmbedModel != "mxbai-embed-large" {
		t.Errorf("recorded model is %q, want the model that actually wrote the vectors",
			meta.EmbedModel)
	}
}

// The recorded model describes the vectors, not the environment.
//
// The stamp written at index time comes from KNOWLEDGE_EMBED_MODEL, which is
// set before anything is embedded; search resolves the query model from this
// field, so a stamp that disagrees with the stored vectors silently builds
// query vectors with the wrong model.
func TestBatchEmbedRecordsTheModelThatProducedTheVectors(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()
	addTopic(t, store, "alpha", "some prose", "p")

	// An index-time stamp naming a model that never ran, as the environment
	// variable produces.
	if err := store.SetMeta(KGMeta{ProjectID: "p", EmbedModel: "text-embedding-3-small"}); err != nil {
		t.Fatalf("SetMeta: %v", err)
	}

	actual := &fakeEmbedder{name: "nomic-embed-text", reported: 768, actual: 768}
	if err := store.BatchEmbed(context.Background(), "p", actual); err != nil {
		t.Fatalf("BatchEmbed: %v — a stamp describing no vectors must not block the "+
			"first run", err)
	}

	meta, err := store.GetMeta("p")
	if err != nil || meta == nil {
		t.Fatalf("GetMeta: %v, %v", meta, err)
	}
	if meta.EmbedModel != "nomic-embed-text" {
		t.Errorf("recorded model is %q, want nomic-embed-text — the stamp must name "+
			"what wrote the vectors, not what the environment asked for", meta.EmbedModel)
	}
}

// OLLAMA_HOST is honoured. `kg embed --help` told users to set it while the
// endpoint was hardcoded to localhost, so following the documentation did
// nothing at all.
func TestOllamaBaseURLHonoursTheEnvironment(t *testing.T) {
	for _, tc := range []struct{ env, want string }{
		{"", "http://localhost:11434"},
		// Ollama's own convention is a bare host:port, so a scheme is added.
		{"192.168.1.50:11434", "http://192.168.1.50:11434"},
		{"http://ollama.internal:11434", "http://ollama.internal:11434"},
		{"https://ollama.example.com", "https://ollama.example.com"},
		// A trailing slash would produce "...//api/embeddings".
		{"http://ollama.internal:11434/", "http://ollama.internal:11434"},
		{"  127.0.0.1:1234  ", "http://127.0.0.1:1234"},
	} {
		t.Setenv("OLLAMA_HOST", tc.env)
		if got := ollamaBaseURL(); got != tc.want {
			t.Errorf("OLLAMA_HOST=%q gave %q, want %q", tc.env, got, tc.want)
		}
	}
}

// A model's width is looked up with its tag stripped, since "bge-m3" and
// "bge-m3:latest" are the same model and Ollama names it either way.
func TestOllamaEmbedderResolvesModelWidth(t *testing.T) {
	for _, tc := range []struct {
		model string
		want  int
	}{
		{"nomic-embed-text", 768},
		{"bge-m3", 1024},
		{"bge-m3:latest", 1024},
		{"mxbai-embed-large:335m", 1024},
		// Unknown models report 0, which means "cannot pre-check" rather than
		// "zero-dimensional" — fitEmbedding still measures what arrives.
		{"something-nobody-listed", 0},
	} {
		if got := NewOllamaEmbedder(tc.model).Dimensions(); got != tc.want {
			t.Errorf("Dimensions() for %q = %d, want %d", tc.model, got, tc.want)
		}
	}
}

// An unknown width must not be mistaken for a refusal: a model this table does
// not list is still usable, because the vector that arrives is measured.
func TestCheckEmbedderDimensionsAllowsAnUnknownWidth(t *testing.T) {
	if err := checkEmbedderDimensions(&fakeEmbedder{name: "unlisted", reported: 0, actual: 768}); err != nil {
		t.Errorf("an embedder reporting no width should be allowed through, got %v", err)
	}
}
