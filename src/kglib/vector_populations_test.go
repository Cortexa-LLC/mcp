package kglib

import (
	"fmt"
	"strings"
	"testing"
)

// vectorOnly is a config for searching with no query text, so the vector legs
// are the only ones contributing and a result cannot arrive lexically.
//
// ShapeRouting is turned OFF explicitly, and that is the whole subject of the
// tests below rather than a detail of their setup. They pin the two-population
// fused design: entity-name and observation-prose vectors ranked separately,
// named separately, and rewarded for agreeing. Routing deliberately discards
// that by merging the two populations into one ranking -- see vectorMergedOrder
// -- so a routed config cannot express what these tests assert, and leaving
// them on the default would measure the wrong ranking and call the difference a
// regression. The fused path is still reachable, still correct, and still what
// a caller gets by asking for it; this says so in the one place that decides.
func vectorOnly(limit int) SearchConfig {
	cfg := DefaultSearchConfig()
	cfg.Limit = limit
	cfg.ShapeRouting = false
	return cfg
}

// The regression test for the defect the population split exists to remove.
//
// Entity-name vectors and observation-prose vectors used to live in one HNSW
// graph ranked by raw cosine. Those are different populations: a two-token
// name sits in a compressed region of the embedding space and scores higher
// against a short query than a long passage that actually answers it. So the
// passage lost to names that merely looked adjacent, and no similarity floor
// could separate them — measured on the real graph, the correct answer scored
// 0.5556 while three irrelevant names scored 0.72, 0.66 and 0.62.
//
// The fixture reproduces that shape exactly: every name vector out-scores the
// prose vector on cosine, and the prose entity is reachable only through its
// observation. Ranking each population separately and fusing by rank is what
// lets it through.
func TestFusedSearchRanksVectorPopulationsSeparately(t *testing.T) {
	store := bm25Store(t)
	const pid = "p"
	const limit = 3

	query := unitVec(0)

	// Five entity-name vectors, all closer to the query than the prose below.
	// Five against a limit of three, so the prose cannot simply be riding a
	// spare slot: on one merged cosine ranking the names fill the page twice
	// over.
	for i, theta := range []float64{0.1, 0.2, 0.3, 0.4, 0.5} {
		name, err := store.CreateEntity(fmt.Sprintf("name%d", i), "function", pid)
		if err != nil {
			t.Fatalf("CreateEntity name%d: %v", i, err)
		}
		if err := store.SetEmbedding(name.ID, pid, unitVec(theta)); err != nil {
			t.Fatalf("SetEmbedding name%d: %v", i, err)
		}
	}

	// Reachable only through prose: no entity vector of its own.
	doc, err := store.CreateEntity("docs/adr-0007.md", "file", pid)
	if err != nil {
		t.Fatalf("CreateEntity doc: %v", err)
	}
	obs, err := store.CreateObservation(doc.ID, "the passage that answers the query", pid)
	if err != nil {
		t.Fatalf("CreateObservation: %v", err)
	}
	if err := store.SetObservationEmbedding(obs.ID, pid, unitVec(1.0)); err != nil {
		t.Fatalf("SetObservationEmbedding: %v", err)
	}

	// The fixture is only meaningful if the prose really does lose on raw
	// cosine. VectorSearchFiltered still ranks that way by design, so it is the
	// oracle for the behaviour this test is asserting we no longer have: if the
	// prose shows up here, the fixture has stopped reproducing the defect and
	// the assertion below proves nothing.
	byCosine, err := store.VectorSearchFiltered(pid, query, limit, SearchFilter{})
	if err != nil {
		t.Fatalf("VectorSearchFiltered: %v", err)
	}
	for _, r := range byCosine {
		if r.Entity.ID == doc.ID {
			t.Fatalf("fixture invalid: the prose entity is already in the top %d by raw "+
				"cosine (%v), so every name vector does not out-score it and this test "+
				"cannot detect the populations being merged", limit, names(byCosine))
		}
	}

	got, err := store.HybridSearch(pid, "", query, vectorOnly(limit))
	if err != nil {
		t.Fatalf("HybridSearch: %v", err)
	}
	for _, r := range got {
		if r.Entity.ID == doc.ID {
			return
		}
	}
	t.Errorf("the prose entity is missing from %v. Every name vector out-scores it on "+
		"cosine, so it can only appear if the observation population is ranked on its "+
		"own and fused by rank", names(got))
}

// Each population contributes its own leg, and MatchType says so.
//
// MatchType is the only externally visible evidence of which legs produced a
// result, and it is what tells a reader of search output that a hit agreed
// across populations rather than scraping in on one.
func TestFusedSearchNamesBothVectorLegs(t *testing.T) {
	store := bm25Store(t)
	const pid = "p"

	query := unitVec(0)

	both, err := store.CreateEntity("agrees", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	// The observation is written BEFORE the entity is embedded, and the order
	// is load-bearing: CreateObservation clears the parent's vector, because
	// entityEmbedText reads the entity's observations and the stored vector no
	// longer describes it. Embedding first and writing the observation second
	// -- which is what this test used to do -- leaves the entity with no name
	// vector at all, so only the prose leg reports and the agreement this test
	// is about cannot be observed.
	obs, err := store.CreateObservation(both.ID, "prose that also matches", pid)
	if err != nil {
		t.Fatalf("CreateObservation: %v", err)
	}
	if err := store.SetEmbedding(both.ID, pid, unitVec(0.05)); err != nil {
		t.Fatalf("SetEmbedding: %v", err)
	}
	if err := store.SetObservationEmbedding(obs.ID, pid, unitVec(0.1)); err != nil {
		t.Fatalf("SetObservationEmbedding: %v", err)
	}

	got, err := store.HybridSearch(pid, "", query, vectorOnly(5))
	if err != nil {
		t.Fatalf("HybridSearch: %v", err)
	}
	if len(got) == 0 {
		t.Fatal("no results")
	}
	if !strings.Contains(got[0].MatchType, legVectorName) {
		t.Errorf("MatchType = %q, want it to name the %q leg", got[0].MatchType, legVectorName)
	}
	if !strings.Contains(got[0].MatchType, legVectorProse) {
		t.Errorf("MatchType = %q, want it to name the %q leg — an entity matching in both "+
			"populations is the agreement signal rank fusion exists to reward, and it is "+
			"invisible if both populations report as one leg",
			got[0].MatchType, legVectorProse)
	}
}

// Cross-population agreement outranks a single population.
//
// This is the property that makes two legs worth having rather than one merged
// ranking: the entity found by both its name and its prose should beat one
// found by a marginally closer name alone.
func TestFusedSearchPrefersAgreementAcrossPopulations(t *testing.T) {
	store := bm25Store(t)
	const pid = "p"

	query := unitVec(0)

	// Closest name vector in the graph, but nothing else backs it.
	nameOnly, err := store.CreateEntity("nameOnly", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity nameOnly: %v", err)
	}
	if err := store.SetEmbedding(nameOnly.ID, pid, unitVec(0.01)); err != nil {
		t.Fatalf("SetEmbedding nameOnly: %v", err)
	}

	// Second-closest name, plus prose agreeing with the query.
	agreeing, err := store.CreateEntity("agreeing", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity agreeing: %v", err)
	}
	if err := store.SetEmbedding(agreeing.ID, pid, unitVec(0.2)); err != nil {
		t.Fatalf("SetEmbedding agreeing: %v", err)
	}
	obs, err := store.CreateObservation(agreeing.ID, "prose", pid)
	if err != nil {
		t.Fatalf("CreateObservation: %v", err)
	}
	if err := store.SetObservationEmbedding(obs.ID, pid, unitVec(0.3)); err != nil {
		t.Fatalf("SetObservationEmbedding: %v", err)
	}

	got, err := store.HybridSearch(pid, "", query, vectorOnly(5))
	if err != nil {
		t.Fatalf("HybridSearch: %v", err)
	}
	if len(got) < 2 {
		t.Fatalf("got %d results %v, want both entities", len(got), names(got))
	}
	if got[0].Entity.ID != agreeing.ID {
		t.Errorf("order is %v; want the entity matching in both populations first. It is "+
			"second on name similarity alone, so this only holds if the prose leg adds "+
			"to its score", names(got))
	}
}

// A graph with no embedded observations has an empty prose population, and
// searching it must still work rather than divide by its size or widen forever.
func TestFusedSearchWithAnEmptyProsePopulation(t *testing.T) {
	store := bm25Store(t)
	const pid = "p"

	only, err := store.CreateEntity("lonely", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	if err := store.SetEmbedding(only.ID, pid, unitVec(0)); err != nil {
		t.Fatalf("SetEmbedding: %v", err)
	}

	got, err := store.HybridSearch(pid, "", unitVec(0), vectorOnly(5))
	if err != nil {
		t.Fatalf("HybridSearch over a graph with no observation vectors: %v", err)
	}
	if len(got) != 1 || got[0].Entity.ID != only.ID {
		t.Fatalf("got %v, want just the one embedded entity", names(got))
	}
	if strings.Contains(got[0].MatchType, legVectorProse) {
		t.Errorf("MatchType = %q names the prose leg, but no observation is embedded",
			got[0].MatchType)
	}
}

// VectorSearchFiltered keeps reporting cosine similarity.
//
// It is exported, and summedHybridSearch adds its Score to a CONTAINS score of
// 1.0 — so a fused score here would be two orders of magnitude too small and
// would silently stop affecting the fallback ranking. The populations are
// separate underneath; this entry point still collapses them to one
// best-per-entity cosine on purpose.
func TestVectorSearchFilteredStillScoresByCosine(t *testing.T) {
	store := bm25Store(t)
	const pid = "p"

	e, err := store.CreateEntity("exact", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	if err := store.SetEmbedding(e.ID, pid, unitVec(0)); err != nil {
		t.Fatalf("SetEmbedding: %v", err)
	}

	got, err := store.VectorSearchFiltered(pid, unitVec(0), 5, SearchFilter{})
	if err != nil {
		t.Fatalf("VectorSearchFiltered: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d results, want 1", len(got))
	}
	// An exact direction match is cosine 1.0. A fused score would be ~0.016.
	if got[0].Score < 0.99 {
		t.Errorf("Score = %v for an exact vector match; want ~1.0. A score near 1/(60+1) "+
			"means this path started returning fused ranks, which summedHybridSearch adds "+
			"to a CONTAINS score of 1.0 and would therefore ignore", got[0].Score)
	}

	// An entity present in both populations reports its BEST vector, not its
	// worst and not the last one merged. Asymmetric on purpose: a weak name and
	// a strong prose match, so keeping the wrong one is visible in the score.
	mixed, err := store.CreateEntity("mixed", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity mixed: %v", err)
	}
	if err := store.SetEmbedding(mixed.ID, pid, unitVec(1.2)); err != nil { // cosine ~0.36
		t.Fatalf("SetEmbedding mixed: %v", err)
	}
	obs, err := store.CreateObservation(mixed.ID, "prose", pid)
	if err != nil {
		t.Fatalf("CreateObservation: %v", err)
	}
	if err := store.SetObservationEmbedding(obs.ID, pid, unitVec(0.2)); err != nil { // ~0.98
		t.Fatalf("SetObservationEmbedding: %v", err)
	}

	got, err = store.VectorSearchFiltered(pid, unitVec(0), 5, SearchFilter{})
	if err != nil {
		t.Fatalf("VectorSearchFiltered: %v", err)
	}
	var score float64 = -2
	for _, r := range got {
		if r.Entity.ID == mixed.ID {
			score = r.Score
		}
	}
	if score < 0.9 {
		t.Errorf("the entity with a weak name vector (~0.36) and a strong prose vector "+
			"(~0.98) scored %v; want the better of the two. Keeping the weaker one buries "+
			"an entity whose prose is an excellent match behind its own name", score)
	}
}

// Both populations reach into the shared entity map that fuseRRF resolves
// through. An ID that is not in the map is skipped silently, so a population
// whose entities were never registered would contribute nothing and look
// exactly like a population with no matches.
func TestVectorOrdersRegisterBothPopulationsEntities(t *testing.T) {
	store := bm25Store(t)
	const pid = "p"

	name, err := store.CreateEntity("named", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity named: %v", err)
	}
	if err := store.SetEmbedding(name.ID, pid, unitVec(0)); err != nil {
		t.Fatalf("SetEmbedding: %v", err)
	}

	doc, err := store.CreateEntity("doc.md", "file", pid)
	if err != nil {
		t.Fatalf("CreateEntity doc: %v", err)
	}
	obs, err := store.CreateObservation(doc.ID, "prose", pid)
	if err != nil {
		t.Fatalf("CreateObservation: %v", err)
	}
	if err := store.SetObservationEmbedding(obs.ID, pid, unitVec(0.1)); err != nil {
		t.Fatalf("SetObservationEmbedding: %v", err)
	}

	entities := map[string]*Entity{}
	nameIDs, proseIDs, err := store.vectorOrders(pid, unitVec(0), 10, SearchFilter{}, entities)
	if err != nil {
		t.Fatalf("vectorOrders: %v", err)
	}
	if len(nameIDs) != 1 || nameIDs[0] != name.ID {
		t.Errorf("name population returned %v, want just %q", nameIDs, name.ID)
	}
	if len(proseIDs) != 1 || proseIDs[0] != doc.ID {
		t.Errorf("prose population returned %v, want just %q", proseIDs, doc.ID)
	}
	for _, id := range []string{name.ID, doc.ID} {
		if entities[id] == nil {
			t.Errorf("entity %q is not registered in the shared map; fuseRRF resolves IDs "+
				"through it and skips what it cannot find, so this leg would contribute "+
				"nothing and be indistinguishable from an empty one", id)
		}
	}
}
