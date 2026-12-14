package knowledge

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/cortexa-llc/mcp/kglib"
)

// stubEmbedSource stands in for a Store so the gate can be tested without a
// Kuzu database.
//
// The ordering the gate depends on — presence before stamp — is no longer
// expressible here, because the two reads are one call. That is deliberate:
// asserted against this stub it only ever proved that SearchEmbedding called
// two methods in an order, which is not the property. It is now asserted
// against a real database in kglib (TestStoredVectorModelIgnoresAStampOver
// NoVectors), where the stamp and the vectors can actually disagree.
type stubEmbedSource struct {
	model  string
	has    bool
	probes int
}

func (s *stubEmbedSource) VectorProvenance(string) kglib.VectorProvenance {
	s.probes++
	return kglib.VectorProvenance{Model: s.model, HasVectors: s.has}
}

// fakeEmbedder records what it was asked to embed and returns a fixed vector,
// so the tests below observe the decision rather than a network outcome.
type fakeEmbedder struct {
	model  string
	calls  [][]string
	err    error
	vector []float32
}

func (f *fakeEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	f.calls = append(f.calls, texts)
	vector := f.vector
	if vector == nil {
		vector = []float32{0.1, 0.2, 0.3}
	}
	// A vector alongside the error is deliberate for the failure cases: with
	// an empty result the error check and the length check below it are
	// indistinguishable, and a test cannot tell which one is doing the work.
	return [][]float32{vector}, f.err
}

func (f *fakeEmbedder) Dimensions() int { return 3 }
func (f *fakeEmbedder) Model() string   { return f.model }

// withFakeEmbedder substitutes the provider for the duration of a test and
// returns the recorder, along with the model names it was constructed for.
func withFakeEmbedder(t *testing.T, fake *fakeEmbedder, ctorErr error) *[]string {
	t.Helper()
	var models []string
	original := newEmbedderForModel
	newEmbedderForModel = func(model string) (Embedder, error) {
		models = append(models, model)
		if ctorErr != nil {
			return nil, ctorErr
		}
		fake.model = model
		return fake, nil
	}
	t.Cleanup(func() { newEmbedderForModel = original })
	return &models
}

// TestSearchEmbedding_SkipsUnembeddedGraph is the cost gate: a graph with no
// vectors can only produce an empty vector search, so the query must never
// reach a paid embedding API.
func TestSearchEmbedding_SkipsUnembeddedGraph(t *testing.T) {
	fake := &fakeEmbedder{}
	models := withFakeEmbedder(t, fake, nil)

	src := &stubEmbedSource{has: false}
	if got := SearchEmbedding(src, "p", "why kuzu"); got.Vector != nil {
		t.Errorf("embedded a query against a graph with no vectors (got %d dims)", len(got.Vector))
	}
	if len(*models) != 0 {
		t.Errorf("constructed a provider for an unembedded graph: %v", *models)
	}
	if len(fake.calls) != 0 {
		t.Errorf("sent %d embedding request(s) for an unembedded graph", len(fake.calls))
	}
	if src.probes != 1 {
		t.Errorf("expected exactly 1 embedding-presence probe, got %d", src.probes)
	}
}

// TestSearchEmbedding_EmbedsWhenTheGraphHasVectors is the positive case: the
// query is embedded once, with the graph's own model, and the vector is
// returned for VectorSearch to use.
func TestSearchEmbedding_EmbedsWhenTheGraphHasVectors(t *testing.T) {
	fake := &fakeEmbedder{vector: []float32{0.4, 0.5, 0.6}}
	models := withFakeEmbedder(t, fake, nil)

	src := &stubEmbedSource{has: true, model: "text-embedding-3-small"}
	got := SearchEmbedding(src, "p", "why kuzu")
	if len(got.Vector) != 3 || got.Vector[0] != 0.4 {
		t.Fatalf("expected the provider's vector, got %v", got)
	}
	if len(fake.calls) != 1 || len(fake.calls[0]) != 1 || fake.calls[0][0] != "why kuzu" {
		t.Errorf("expected one request carrying the query, got %v", fake.calls)
	}
	if len(*models) != 1 || (*models)[0] != "text-embedding-3-small" {
		t.Errorf("provider built for %v; want the model the graph was built with", *models)
	}
}

// TestSearchEmbedding_NoProviderIsNotAnError covers the default state of most
// checkouts: no API key. Search must fall back to keyword silently rather than
// failing or reporting on every query.
func TestSearchEmbedding_NoProviderIsNotAnError(t *testing.T) {
	withFakeEmbedder(t, &fakeEmbedder{}, errors.New("no API key"))

	src := &stubEmbedSource{has: true, model: "text-embedding-3-small"}
	if got := SearchEmbedding(src, "p", "why kuzu"); got.Vector != nil {
		t.Errorf("returned a vector with no provider configured (got %d dims)", len(got.Vector))
	}
}

// TestSearchEmbedding_ProviderFailureFallsBack covers a configured provider
// that does not answer — an unreachable Ollama host, a rate-limited API. The
// search degrades to keyword rather than failing.
func TestSearchEmbedding_ProviderFailureFallsBack(t *testing.T) {
	fake := &fakeEmbedder{err: errors.New("connection refused")}
	withFakeEmbedder(t, fake, nil)

	src := &stubEmbedSource{has: true}
	if got := SearchEmbedding(src, "p", "why kuzu"); got.Vector != nil {
		t.Error("a failing provider should degrade to keyword search, not produce a vector")
	}
}

// TestSearchEmbedding_EmptyQuery guards against spending a provider call on
// nothing.
func TestSearchEmbedding_EmptyQuery(t *testing.T) {
	fake := &fakeEmbedder{}
	withFakeEmbedder(t, fake, nil)

	src := &stubEmbedSource{has: true}
	if got := SearchEmbedding(src, "p", ""); got.Vector != nil {
		t.Error("embedded an empty query")
	}
	if src.probes != 0 {
		t.Errorf("probed the graph for an empty query (%d probes)", src.probes)
	}
	if len(fake.calls) != 0 {
		t.Errorf("sent %d embedding request(s) for an empty query", len(fake.calls))
	}
}

// A broken or legacy database stays searchable: a failed probe degrades to
// keyword search rather than failing the query.
//
// The failure is no longer expressible from here, because VectorProvenance
// reports no error — a failed probe and an un-embedded graph are the same
// answer to the only question this caller asks, and a caller that cannot tell
// them apart cannot act differently on them either. The property moves to
// kglib, where a real database can actually be broken
// (TestVectorProvenanceDegradesWhenTheProbeFails).
//
// A model named over a graph with no vectors buys nothing, and must not be
// allowed to buy a provider call either.
//
// This is the surviving half of what used to be an ordering assertion (read the
// presence probe before the stamp). The ordering now lives inside
// StoredVectorModel, where a real database can make the stamp and the vectors
// disagree; what remains to assert HERE is that a source answering "a model,
// but nothing embedded" still degrades to keyword. `kg index` produces exactly
// that state on every project it stamps from the environment before anything
// has been embedded, so it is the common case, not a corner.
func TestSearchEmbedding_AModelOverNoVectorsBuysNothing(t *testing.T) {
	fake := &fakeEmbedder{}
	models := withFakeEmbedder(t, fake, nil)

	src := &stubEmbedSource{has: false, model: "text-embedding-3-small"}
	if got := SearchEmbedding(src, "p", "why kuzu"); got.Vector != nil {
		t.Errorf("embedded a query against a graph with no vectors (got %d dims)", len(got.Vector))
	}
	if len(*models) != 0 {
		t.Errorf("constructed a provider for a stamp describing no vectors: %v", *models)
	}
	if len(fake.calls) != 0 {
		t.Errorf("sent %d embedding request(s) for a stamp describing no vectors", len(fake.calls))
	}
}

// TestSearchEmbedding_NilStoreUsesTheEnvironment covers a surface with no
// handle on the primary database: no probe is attempted and the environment
// names the model.
func TestSearchEmbedding_NilStoreUsesTheEnvironment(t *testing.T) {
	t.Setenv("KNOWLEDGE_EMBED_MODEL", "ollama:nomic-embed-text")
	fake := &fakeEmbedder{}
	models := withFakeEmbedder(t, fake, nil)

	if got := SearchEmbedding(nil, "p", "retention"); got.Vector == nil {
		t.Fatal("expected a vector: a nil store means the probe is skipped, not that search degrades")
	}
	if len(*models) != 1 || (*models)[0] != "ollama:nomic-embed-text" {
		t.Errorf("provider built for %v; want the environment's model", *models)
	}
}

// TestResolveEmbedModel_PrefersTheStoredModel pins model precedence. A query
// vector built with a different model than the stored vectors is noise that
// ranks like signal, so the graph's own record must beat the environment.
func TestResolveEmbedModel_PrefersTheStoredModel(t *testing.T) {
	t.Setenv("KNOWLEDGE_EMBED_MODEL", "ollama:nomic-embed-text")

	if got := resolveEmbedModel("text-embedding-3-small"); got != "text-embedding-3-small" {
		t.Errorf("resolved %q; want the model the graph was built with", got)
	}
}

// TestResolveEmbedModel_FallsBackToEnv covers databases that predate the meta
// stamp, and stores that never recorded a model.
func TestResolveEmbedModel_FallsBackToEnv(t *testing.T) {
	t.Setenv("KNOWLEDGE_EMBED_MODEL", "ollama:nomic-embed-text")

	// Every way a source can name no model reaches the same fallback: a graph
	// with no meta row, a meta row with an empty model, an unreadable stamp,
	// and a surface with no store to ask at all. StoredVectorModel collapses
	// all four to the empty string, which is the point of collapsing them.
	if got := resolveEmbedModel(""); got != "ollama:nomic-embed-text" {
		t.Errorf("resolved %q; want the environment's model", got)
	}
}

// TestResolveEmbedModelFallsBackToTheUserConfig covers the query side of the
// "assume nothing" rule. Below the stamp, the query path consults the same
// user-level setting the write path does — so a graph whose stamp predates the
// model being recorded still resolves to something the user actually chose,
// rather than to whatever a hosted default would have been.
func TestResolveEmbedModelFallsBackToTheUserConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("KG_HOME", home)
	t.Setenv("KNOWLEDGE_EMBED_MODEL", "")
	if err := os.WriteFile(filepath.Join(home, "config.json"),
		[]byte(`{"embedModel": "ollama:from-user-config"}`), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	if got := resolveEmbedModel(""); got != "ollama:from-user-config" {
		t.Errorf("resolved %q; want the user's configured model", got)
	}

	// The stamp still outranks it: only the stored model can produce a query
	// vector in the coordinate space the stored vectors occupy.
	if got := resolveEmbedModel("qwen3-embedding:0.6b"); got != "qwen3-embedding:0.6b" {
		t.Errorf("resolved %q; the user config overrode the graph's own stamp", got)
	}
}

// TestSearchEmbeddingNeverInventsAProvider pins that an unresolvable model
// degrades to keyword instead of reaching for a default.
//
// It asserts the provider is never CONSTRUCTED, not merely that nil came back:
// nil is also what a failed network call returns, so a test asserting only the
// nil would pass while the query text was being uploaded to a provider nobody
// configured.
func TestSearchEmbeddingNeverInventsAProvider(t *testing.T) {
	t.Setenv("KG_HOME", t.TempDir())
	t.Setenv("KNOWLEDGE_EMBED_MODEL", "")
	t.Setenv("OPENAI_API_KEY", "sk-test-key")

	original := newEmbedderForModel
	newEmbedderForModel = func(model string) (Embedder, error) {
		t.Errorf("built an embedder for %q with no model configured", model)
		return nil, os.ErrInvalid
	}
	t.Cleanup(func() { newEmbedderForModel = original })

	// A graph that HAS vectors but no recorded model: the probe passes, so the
	// only thing standing between this and a provider call is the empty model.
	if got := SearchEmbedding(&stubEmbedSource{has: true}, "p", "a query"); got.Vector != nil {
		t.Errorf("SearchEmbedding() = %v, want nil (keyword only)", got.Vector)
	}
}

// A federated store is its own embed source.
//
// It used to hand back the federation's PRIMARY layer, which asked one
// database a question whose answer was then applied to all of them: the
// primary's stamp decided the query vector's model for layers stamped with a
// different one, and the primary's emptiness reported "no vectors" for a
// federation whose other layers were fully embedded. Both failures are
// invisible from here — the search still returns results — so the wiring is
// pinned directly.
func TestEmbedSourceForFederatedStoreIsTheFederation(t *testing.T) {
	bare, err := OpenStore(filepath.Join(t.TempDir(), "primary.db"))
	if err != nil {
		t.Fatalf("OpenStore primary: %v", err)
	}
	defer bare.Close()
	if _, err := bare.CreateEntity("PrimaryThing", "function", "p"); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}

	embedded, err := OpenStore(filepath.Join(t.TempDir(), "layer.db"))
	if err != nil {
		t.Fatalf("OpenStore layer: %v", err)
	}
	defer embedded.Close()
	entity, err := embedded.CreateEntity("LayerThing", "function", "p")
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	if err := embedded.SetEmbedding(entity.ID, "p", make([]float32, 1536)); err != nil {
		t.Fatalf("SetEmbedding: %v", err)
	}
	if err := embedded.SetMeta(kglib.KGMeta{ProjectID: "p", EmbedModel: "ollama:qwen3-embedding"}); err != nil {
		t.Fatalf("SetMeta: %v", err)
	}

	fs := kglib.NewFederatedStore([]kglib.LayerConfig{
		{Name: "layer", Store: embedded, Priority: 0},
		{Name: "primary", Store: bare, Priority: 10},
	})

	source := EmbedSourceFor(fs)
	if source == nil {
		t.Fatal("a federated store has no embed source")
	}
	provenance := source.VectorProvenance("p")
	model, has := provenance.Model, provenance.HasVectors
	if !has {
		t.Error("reported no vectors: the un-embedded primary was asked on behalf of a " +
			"federation whose layer is fully embedded, which switches semantic search off")
	}
	if model != "ollama:qwen3-embedding" {
		t.Errorf("model = %q; want the embedded layer's, since the primary names none", model)
	}

	// And a provider is actually built for it — the whole point of reporting
	// the vectors is that a query vector gets made.
	fake := &fakeEmbedder{vector: []float32{0.1, 0.2, 0.3}}
	models := withFakeEmbedder(t, fake, nil)
	if got := SearchEmbedding(source, "p", "retention"); got.Vector == nil {
		t.Error("no query vector built for a federation that holds vectors")
	}
	if len(*models) != 1 || (*models)[0] != "ollama:qwen3-embedding" {
		t.Errorf("provider built for %v; want the layer's model", *models)
	}
}

// End to end, over two real databases: a layer embedded with a different model
// than the query vector contributes no semantic match.
//
// The stubbed tests in kglib pin the decision; this pins the wiring that
// carries it, which is where the bug actually lived. Reproduced before the fix
// exactly as written here — "qqqq zzzz nothing matches this" matches
// LayerThing by no keyword at all, and it came back ranked, because the layer
// ran VectorSearch with a query vector from another model's coordinate space.
// fitEmbedding pads both sides to the column width, so the differing
// dimensions below did not surface it either.
func TestFederatedSearchDoesNotMatchAcrossEmbedModels(t *testing.T) {
	const pid = "proj-cross-model"
	const noKeywordMatch = "qqqq zzzz nothing matches this"

	primary, err := OpenStore(filepath.Join(t.TempDir(), "primary.db"))
	if err != nil {
		t.Fatalf("OpenStore primary: %v", err)
	}
	defer primary.Close()
	pe, err := primary.CreateEntity("PrimaryThing", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity primary: %v", err)
	}
	if err := primary.SetEmbedding(pe.ID, pid, []float32{1, 0, 0}); err != nil {
		t.Fatalf("SetEmbedding primary: %v", err)
	}
	if err := primary.SetMeta(kglib.KGMeta{ProjectID: pid, EmbedModel: "text-embedding-3-small"}); err != nil {
		t.Fatalf("SetMeta primary: %v", err)
	}

	layer, err := OpenStore(filepath.Join(t.TempDir(), "layer.db"))
	if err != nil {
		t.Fatalf("OpenStore layer: %v", err)
	}
	defer layer.Close()
	le, err := layer.CreateEntity("LayerThing", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity layer: %v", err)
	}
	// A different width as well as a different model, the way a 1024-dim local
	// model beside a 1536-dim hosted one would be.
	if err := layer.SetEmbedding(le.ID, pid, []float32{0.9, 0.1, 0.05, 0.2, 0.3}); err != nil {
		t.Fatalf("SetEmbedding layer: %v", err)
	}
	if err := layer.SetMeta(kglib.KGMeta{ProjectID: pid, EmbedModel: "ollama:qwen3-embedding"}); err != nil {
		t.Fatalf("SetMeta layer: %v", err)
	}

	fs := kglib.NewFederatedStore([]kglib.LayerConfig{
		{Name: "layer", Store: layer, Priority: 0},
		{Name: "primary", Store: primary, Priority: 10},
	})

	fake := &fakeEmbedder{vector: []float32{1, 0, 0}}
	models := withFakeEmbedder(t, fake, nil)

	source := EmbedSourceFor(fs)
	qv := SearchEmbedding(source, pid, noKeywordMatch)
	vector := qv.Vector
	if vector == nil {
		t.Fatal("no query vector built: the primary holds vectors and names a model")
	}
	if len(*models) != 1 || (*models)[0] != "text-embedding-3-small" {
		t.Fatalf("query vector built for %v; want the primary's model", *models)
	}

	results, err := fs.HybridSearch(pid, noKeywordMatch, vector, kglib.SearchConfig{Limit: 10})
	if err != nil {
		t.Fatalf("HybridSearch: %v", err)
	}
	for _, r := range results {
		if r.Entity != nil && r.Entity.Name == "LayerThing" {
			t.Errorf("an entity from a layer embedded with %q was matched by a query vector "+
				"in %q; similarity between two models' vectors is noise, and rank fusion "+
				"weights a noise leg like a real one",
				"ollama:qwen3-embedding", "text-embedding-3-small")
		}
	}

	// The primary, whose model the vector IS in, still matches semantically —
	// otherwise this test would pass with vector search switched off entirely.
	found := false
	for _, r := range results {
		if r.Entity != nil && r.Entity.Name == "PrimaryThing" {
			found = true
		}
	}
	if !found {
		t.Error("the matching layer lost its semantic match too: the guard excluded " +
			"everything rather than the disagreeing layer")
	}
}

// The vector carries the provenance it was built from.
//
// Dropping it is invisible from the outside — a federated search that receives
// no provenance simply takes its own pass and reaches the same verdict — so
// the only thing a behavioural test can see is the duplicated probe. Asserting
// the carried value directly is what pins the wiring; kglib's
// TestFederatedSearchReusesTheCallersProvenancePass pins that a search handed
// one actually spends it.
func TestSearchEmbeddingCarriesTheProvenanceItWasBuiltFrom(t *testing.T) {
	withFakeEmbedder(t, &fakeEmbedder{vector: []float32{0.1, 0.2, 0.3}}, nil)

	src := &stubEmbedSource{has: true, model: "ollama:qwen3-embedding"}
	qv := SearchEmbedding(src, "p", "retention")
	if qv.Vector == nil {
		t.Fatal("no vector built")
	}
	if !qv.Provenance.HasVectors || qv.Provenance.Model != "ollama:qwen3-embedding" {
		t.Errorf("Provenance = %+v; want the reading the vector was built from — a federated "+
			"search needs the same answer and must not have to probe for it again",
			qv.Provenance)
	}
	if src.probes != 1 {
		t.Errorf("probed %d times building one query vector, want 1", src.probes)
	}
}

// Apply attaches a provenance only when there is a vector for it to describe.
//
// A zero QueryVector means keyword-only, and a zero provenance means "nothing
// was probed". Attaching the latter would hand a federated search a reading
// that was never taken — harmless today, because a nil vector stops the search
// consulting it at all, but the field's whole contract is "nil means not
// computed" and a config outlives the call it was built for.
func TestQueryVectorApplyOnlyAttachesARealReading(t *testing.T) {
	base := kglib.SearchConfig{Limit: 10}

	if got := (QueryVector{}).Apply(base); got.Provenance != nil {
		t.Errorf("Provenance = %+v, want nil: nothing was probed and nothing was built",
			got.Provenance)
	}

	built := QueryVector{
		Vector:     []float32{1, 0, 0},
		Provenance: kglib.VectorProvenance{Model: "ollama:qwen3-embedding", HasVectors: true},
	}
	got := built.Apply(base)
	if got.Provenance == nil {
		t.Fatal("Provenance = nil for a vector that was actually built")
	}
	if got.Provenance.Model != "ollama:qwen3-embedding" {
		t.Errorf("Provenance.Model = %q, want the model carried with the vector",
			got.Provenance.Model)
	}
	if base.Provenance != nil {
		t.Error("Apply mutated the config it was given instead of returning a copy")
	}
}
