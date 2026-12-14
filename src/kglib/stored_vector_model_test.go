package kglib

import (
	"testing"
)

// stampedVectorLayer is a layer whose stored-vector provenance is dictated by
// the test, and which records every query embedding it is handed.
//
// Recording the embedding is the point: whether a layer was allowed to search
// its vectors is otherwise invisible from the outside, because a layer that
// ranks garbage and a layer that ranks nothing both just return results.
type stampedVectorLayer struct {
	name string
	// model and has are what this layer reports as its provenance.
	model string
	has   bool
	// unprobeable makes the layer report nothing at all, standing in for a
	// locked or broken database whose probe failed.
	unprobeable bool
	probes      int
	embeddings  [][]float32
	results     []*SearchResult
}

func (l *stampedVectorLayer) VectorProvenance(string) VectorProvenance {
	l.probes++
	if l.unprobeable {
		return VectorProvenance{}
	}
	return VectorProvenance{Model: l.model, HasVectors: l.has}
}

func (l *stampedVectorLayer) HybridSearch(_, _ string, queryEmbedding []float32, _ SearchConfig) ([]*SearchResult, error) {
	l.embeddings = append(l.embeddings, queryEmbedding)
	return l.results, nil
}

func (l *stampedVectorLayer) Close() error { return nil }

// searchedByVector reports whether this layer was handed a query vector.
func (l *stampedVectorLayer) searchedByVector() bool {
	for _, e := range l.embeddings {
		if len(e) > 0 {
			return true
		}
	}
	return false
}

func resultFor(name string) *SearchResult {
	return &SearchResult{Entity: &Entity{ID: "id:" + name, Name: name}, Score: 1}
}

// A stamp over a graph with no vectors describes nothing, and must not decide
// which model a query vector is built in.
//
// This is the state `kg index` leaves on every project it stamps from the
// environment before anything is embedded, and the state a cleared graph keeps
// afterwards. Reading the stamp first would make either of them authoritative —
// and in a federation would exclude the layer that actually holds the vectors,
// in favour of a model describing none.
func TestStoredVectorModelIgnoresAStampOverNoVectors(t *testing.T) {
	const pid = "proj-stamp-no-vectors"
	store := setupTestStore(t)
	defer store.Close()

	entity, err := store.CreateEntity("thing", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	if err := store.SetMeta(KGMeta{ProjectID: pid, EmbedModel: "text-embedding-3-small"}); err != nil {
		t.Fatalf("SetMeta: %v", err)
	}

	prov := store.VectorProvenance(pid)
	if prov.HasVectors || prov.Model != "" {
		t.Errorf("%+v; a stamp over a graph with no vectors must report neither", prov)
	}

	// The same stamp, once it describes something, is the answer.
	if err := store.SetEmbedding(entity.ID, pid, make([]float32, embeddingDim)); err != nil {
		t.Fatalf("SetEmbedding: %v", err)
	}
	prov = store.VectorProvenance(pid)
	if !prov.HasVectors || prov.Model != "text-embedding-3-small" {
		t.Errorf("%+v; want the stamp now that vectors exist", prov)
	}
}

// Vectors with no stamp are "unknown", not "none": the vectors are the fact,
// and an unreadable model only means callers must resolve one themselves.
func TestStoredVectorModelReportsVectorsWithNoStamp(t *testing.T) {
	const pid = "proj-no-stamp"
	store := setupTestStore(t)
	defer store.Close()

	entity, err := store.CreateEntity("thing", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	if err := store.SetEmbedding(entity.ID, pid, make([]float32, embeddingDim)); err != nil {
		t.Fatalf("SetEmbedding: %v", err)
	}

	prov := store.VectorProvenance(pid)
	if !prov.HasVectors {
		t.Error("a graph with vectors and no meta row reported no vectors")
	}
	if prov.Model != "" {
		t.Errorf("Model = %q, want empty: unknown is not a model", prov.Model)
	}
}

// A federation reports the union of its layers, not its primary layer alone.
//
// Measured before the fix: a project indexed but never embedded reported "no
// vectors" for the whole federation, so SearchEmbedding never built a query
// vector and the personal store's — or a shared scope's — fully embedded
// vectors were never searched. Nothing said so; the search simply came back
// keyword-only, and on a query matching no keyword, empty.
func TestFederatedStoredVectorModelUnionsTheLayers(t *testing.T) {
	bare := &stampedVectorLayer{name: "primary-unembedded"}
	embedded := &stampedVectorLayer{name: "personal", model: "ollama:qwen3-embedding", has: true}

	fs := NewFederatedStore([]LayerConfig{
		{Name: embedded.name, Store: embedded, Priority: 0},
		{Name: bare.name, Store: bare, Priority: 10},
	})

	prov := fs.VectorProvenance("p")
	if !prov.HasVectors {
		t.Error("federation reported no vectors while a layer holds them")
	}
	if prov.Model != "ollama:qwen3-embedding" {
		t.Errorf("Model = %q; want the embedded layer's, since the primary names none", prov.Model)
	}
}

// With several stamped layers, the highest-priority one decides — the same
// layer whose copy of a duplicate entity already survives the merge.
func TestFederatedStoredVectorModelPrefersTheHighestPriorityStamp(t *testing.T) {
	low := &stampedVectorLayer{name: "personal", model: "ollama:qwen3-embedding", has: true}
	high := &stampedVectorLayer{name: "primary", model: "text-embedding-3-small", has: true}

	fs := NewFederatedStore([]LayerConfig{
		{Name: low.name, Store: low, Priority: 0},
		{Name: high.name, Store: high, Priority: 10},
	})

	if prov := fs.VectorProvenance("p"); prov.Model != "text-embedding-3-small" {
		t.Errorf("Model = %q; want the highest-priority layer's stamp", prov.Model)
	}
}

// The fix for the hazard the audit found: a layer stamped with a different
// model than the query vector must not search its vectors with it.
//
// Measured before the fix, with a real Kuzu store on each side: a query that
// matched the layer's entity by no keyword at all still returned it, ranked,
// because the layer ran VectorSearch with a query vector from another model's
// coordinate space. fitEmbedding pads both sides to the column width, so even a
// difference in dimensions did not surface it.
func TestFederatedSearchWithholdsTheVectorFromADisagreeingLayer(t *testing.T) {
	agree := &stampedVectorLayer{
		name: "primary", model: "text-embedding-3-small", has: true,
		results: []*SearchResult{resultFor("PrimaryThing")},
	}
	disagree := &stampedVectorLayer{
		name: "personal", model: "ollama:qwen3-embedding", has: true,
		results: []*SearchResult{resultFor("PersonalThing")},
	}

	fs := NewFederatedStore([]LayerConfig{
		{Name: disagree.name, Store: disagree, Priority: 0},
		{Name: agree.name, Store: agree, Priority: 10},
	})

	results, err := fs.HybridSearch("p", "retention", []float32{1, 0, 0}, SearchConfig{Limit: 10})
	if err != nil {
		t.Fatalf("HybridSearch: %v", err)
	}

	if !agree.searchedByVector() {
		t.Error("the layer whose stamp matches the query vector was denied it")
	}
	if disagree.searchedByVector() {
		t.Error("a layer stamped with a different model was searched with this query " +
			"vector: similarity across two coordinate spaces is noise, and rank fusion " +
			"gives a noise leg the same weight as a real one")
	}

	// Withheld from the VECTOR leg, not dropped from the search: keyword
	// matches are in no coordinate space and cannot be wrong about one.
	if len(disagree.embeddings) != 1 {
		t.Fatalf("the disagreeing layer was queried %d times, want exactly 1 (keyword-only)",
			len(disagree.embeddings))
	}
	if !contains(resultNames(results), "PersonalThing") {
		t.Errorf("the disagreeing layer contributed nothing at all; its keyword results "+
			"must still be fused. got %v", resultNames(results))
	}
}

// Unknown is not disagreement. A layer that holds vectors but names no model
// keeps its vector leg — the same rule checkEmbedModel applies when writing,
// where a missing stamp is "nothing to contradict" rather than a conflict.
//
// Vectors written before the stamp existed are the common case here, and
// excluding them would turn this guard into a silent downgrade of every graph
// that predates it.
func TestFederatedSearchKeepsAnUnstampedLayersVector(t *testing.T) {
	unstamped := &stampedVectorLayer{name: "legacy", has: true}
	primary := &stampedVectorLayer{name: "primary", model: "text-embedding-3-small", has: true}

	fs := NewFederatedStore([]LayerConfig{
		{Name: unstamped.name, Store: unstamped, Priority: 0},
		{Name: primary.name, Store: primary, Priority: 10},
	})

	if _, err := fs.HybridSearch("p", "retention", []float32{1, 0, 0}, SearchConfig{Limit: 10}); err != nil {
		t.Fatalf("HybridSearch: %v", err)
	}
	if !unstamped.searchedByVector() {
		t.Error("a layer with vectors and no recorded model lost its vector leg: an " +
			"unknown model is not a conflicting one")
	}
}

// A keyword-only search must not pay for a provenance probe per layer. This is
// every search in a checkout with no embedding provider configured, and the
// whole of KeywordSearchFiltered.
func TestFederatedKeywordSearchProbesNoLayerProvenance(t *testing.T) {
	a := &stampedVectorLayer{name: "a", model: "text-embedding-3-small", has: true}
	b := &stampedVectorLayer{name: "b", model: "ollama:qwen3-embedding", has: true}

	fs := NewFederatedStore([]LayerConfig{
		{Name: a.name, Store: a, Priority: 0},
		{Name: b.name, Store: b, Priority: 10},
	})

	if _, err := fs.KeywordSearch("p", "retention", 10); err != nil {
		t.Fatalf("KeywordSearch: %v", err)
	}
	if a.probes != 0 || b.probes != 0 {
		t.Errorf("keyword-only search probed layer provenance (%d, %d probes): there is no "+
			"query vector to place, so there is nothing to decide", a.probes, b.probes)
	}
}

// A layer that cannot report its provenance is not a layer that disagrees. A
// remote hub does not implement the probe at all — it discards the query
// embedding and builds its own from its own graph's stamp — and a local layer
// whose probe errors is no more informative.
func TestFederatedSearchToleratesALayerThatCannotReportProvenance(t *testing.T) {
	broken := &stampedVectorLayer{name: "broken", unprobeable: true}
	primary := &stampedVectorLayer{name: "primary", model: "text-embedding-3-small", has: true}

	fs := NewFederatedStore([]LayerConfig{
		{Name: broken.name, Store: broken, Priority: 0},
		{Name: primary.name, Store: primary, Priority: 10},
	})

	if _, err := fs.HybridSearch("p", "retention", []float32{1, 0, 0}, SearchConfig{Limit: 10}); err != nil {
		t.Fatalf("a failed provenance probe must not fail the search: %v", err)
	}
	if !primary.searchedByVector() {
		t.Error("one layer's failed probe cost another layer its vector leg")
	}
}

// Each layer is probed with its OWN project ID. The personal store files
// everything under "personal" regardless of which project is being searched,
// so probing it under the caller's project ID would report no vectors for a
// store that is fully embedded — reintroducing, per layer, the bug the union
// fixed.
func TestFederatedProvenanceProbesHonourTheLayerProjectID(t *testing.T) {
	personal := &projectIDRecordingLayer{stampedVectorLayer: stampedVectorLayer{
		name: "personal", model: "ollama:qwen3-embedding", has: true,
	}}
	primary := &stampedVectorLayer{name: "primary", model: "ollama:qwen3-embedding", has: true}

	fs := NewFederatedStore([]LayerConfig{
		{Name: personal.name, Store: personal, Priority: 0, ProjectID: "personal"},
		{Name: primary.name, Store: primary, Priority: 10},
	})

	if _, err := fs.HybridSearch("proj-abc", "retention", []float32{1, 0, 0}, SearchConfig{Limit: 10}); err != nil {
		t.Fatalf("HybridSearch: %v", err)
	}
	if personal.probedProjectID != "personal" {
		t.Errorf("probed the personal layer under %q; want its own project ID",
			personal.probedProjectID)
	}
}

type projectIDRecordingLayer struct {
	stampedVectorLayer
	probedProjectID string
}

func (l *projectIDRecordingLayer) VectorProvenance(projectID string) VectorProvenance {
	l.probedProjectID = projectID
	return l.stampedVectorLayer.VectorProvenance(projectID)
}

// Model names are compared as resolved identities, so the read side and the
// write side agree about what counts as the same model. A stamp seeded from
// KNOWLEDGE_EMBED_MODEL carries a provider prefix; an embedder's own Model()
// does not.
func TestSameEmbedModel(t *testing.T) {
	cases := []struct {
		a, b string
		want bool
	}{
		{"nomic-embed-text", "ollama:nomic-embed-text", true},
		{"text-embedding-3-small", "openai:text-embedding-3-small", true},
		{"ollama:qwen3-embedding", "ollama:qwen3-embedding", true},
		{"text-embedding-3-small", "text-embedding-3-large", false},
		{"ollama:nomic-embed-text", "text-embedding-3-small", false},
		// An unknown model matches nothing, including another unknown.
		// ProviderFor maps "" to its default provider with an empty name, so
		// without the guard two unknowns compare EQUAL — and "unknown" is
		// precisely the case every caller treats as "nothing to contradict",
		// the opposite of a match. Measured: without the guard this row is the
		// only thing that fails.
		{"", "", false},
		{"", "text-embedding-3-small", false},
		{"text-embedding-3-small", "", false},
		// Same bare name, different provider: distinct models that happen to
		// share a name must not be fused into one coordinate space.
		{"openai:shared-name", "ollama:shared-name", false},
	}
	for _, c := range cases {
		if got := sameEmbedModel(c.a, c.b); got != c.want {
			t.Errorf("sameEmbedModel(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

// The provenance is computed ONCE per search, not once per place that needs it.
//
// Two things need the same answer — the caller, to pick the model to build the
// query vector in, and HybridSearch, to pick which layers may be searched with
// it. Recomputing it in the second place probed every layer twice per search,
// on the agent-driven preflight path, while the diff claimed it was read once.
//
// The second cost is the one that matters more: two independent readings can
// disagree if a write lands between them, and HybridSearch would then withhold
// the vector from the very layer it was built for. Passing the reading forward
// makes that impossible rather than unlikely.
func TestFederatedSearchReusesTheCallersProvenancePass(t *testing.T) {
	primary := &stampedVectorLayer{name: "primary", model: "text-embedding-3-small", has: true}
	personal := &stampedVectorLayer{name: "personal", model: "ollama:qwen3-embedding", has: true}

	fs := NewFederatedStore([]LayerConfig{
		{Name: personal.name, Store: personal, Priority: 0},
		{Name: primary.name, Store: primary, Priority: 10},
	})

	// What a caller does: one pass to decide the model, then the search.
	prov := fs.VectorProvenance("p")
	if primary.probes != 1 || personal.probes != 1 {
		t.Fatalf("the caller's own pass probed (%d, %d) times, want (1, 1)",
			primary.probes, personal.probes)
	}

	config := SearchConfig{Limit: 10, Provenance: &prov}
	if _, err := fs.HybridSearch("p", "retention", []float32{1, 0, 0}, config); err != nil {
		t.Fatalf("HybridSearch: %v", err)
	}

	if primary.probes != 1 || personal.probes != 1 {
		t.Errorf("layers probed (%d, %d) times across the whole search, want (1, 1): the "+
			"search re-probed for an answer the caller had already paid for",
			primary.probes, personal.probes)
	}
	// And the carried answer is actually acted on, not merely accepted.
	if personal.searchedByVector() {
		t.Error("the disagreeing layer kept its vector leg, so the carried provenance was " +
			"stored but never consulted")
	}
}

// A provenance that does not describe THIS federation is not trusted.
//
// A SearchConfig travels by value through code that does not know which store
// will answer it, so a provenance computed for a plain store — or for a
// different federation — can reach a federated search. Its per-layer detail is
// positional, so reading it against the wrong layers would exclude whichever
// ones happened to line up. A mismatch must cost a fresh pass, not a wrong
// answer.
func TestFederatedSearchIgnoresAProvenanceForADifferentStore(t *testing.T) {
	primary := &stampedVectorLayer{name: "primary", model: "text-embedding-3-small", has: true}
	personal := &stampedVectorLayer{name: "personal", model: "ollama:qwen3-embedding", has: true}

	fs := NewFederatedStore([]LayerConfig{
		{Name: personal.name, Store: personal, Priority: 0},
		{Name: primary.name, Store: primary, Priority: 10},
	})

	// A plain store's provenance: a real reading, but of one database, so it
	// carries no layer detail at all.
	foreign := VectorProvenance{Model: "text-embedding-3-small", HasVectors: true}
	config := SearchConfig{Limit: 10, Provenance: &foreign}
	if _, err := fs.HybridSearch("p", "retention", []float32{1, 0, 0}, config); err != nil {
		t.Fatalf("HybridSearch: %v", err)
	}

	if primary.probes != 1 || personal.probes != 1 {
		t.Errorf("layers probed (%d, %d) times, want (1, 1): a provenance that cannot "+
			"describe this federation must be replaced by a fresh pass",
			primary.probes, personal.probes)
	}
	if personal.searchedByVector() {
		t.Error("the disagreeing layer kept its vector leg: the foreign provenance was " +
			"trusted instead of being replaced")
	}
}

// A probe that fails degrades to "nothing known" rather than failing the
// search, and does so against a real broken database rather than a stub.
//
// This is the half of the old stub-level probe-failure test that could survive
// VectorProvenance dropping its error: a failed probe and an un-embedded graph
// are the same answer to the only question the caller asks, so the difference
// is no longer expressible from outside — but it still has to be handled here.
func TestVectorProvenanceDegradesWhenTheProbeFails(t *testing.T) {
	const pid = "proj-broken-probe"
	store := setupTestStore(t)
	defer store.Close()

	entity, err := store.CreateEntity("thing", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	if err := store.SetEmbedding(entity.ID, pid, make([]float32, embeddingDim)); err != nil {
		t.Fatalf("SetEmbedding: %v", err)
	}
	if err := store.SetMeta(KGMeta{ProjectID: pid, EmbedModel: "text-embedding-3-small"}); err != nil {
		t.Fatalf("SetMeta: %v", err)
	}
	// Reads as embedded right up until the column it probes is gone.
	if prov := store.VectorProvenance(pid); !prov.HasVectors {
		t.Fatal("fixture invalid: the graph does not read as embedded before the break")
	}

	result, err := store.Query("ALTER TABLE Entity DROP embedding")
	if err != nil {
		t.Fatalf("drop embedding column: %v", err)
	}
	result.Close()

	prov := store.VectorProvenance(pid)
	if prov.HasVectors || prov.Model != "" {
		t.Errorf("%+v; a database whose probe cannot run knows nothing — reporting the "+
			"stamp anyway would build a query vector for vectors it cannot reach", prov)
	}
}
