package kglib

import (
	"strings"
	"testing"
	"time"
)

// With the full-text index present, the default ranking is the fused one.
//
// MatchType is the discriminator: the summed path labels everything "hybrid",
// the fused path names the legs that contributed.
func TestHybridSearchFusesWhenTheIndexExists(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}
	addTopic(t, store, "marmalade", "a note about marmalade", "p")

	got, err := store.HybridSearch("p", "marmalade", nil, DefaultSearchConfig())
	if err != nil {
		t.Fatalf("HybridSearch: %v", err)
	}
	if len(got) == 0 {
		t.Fatal("no results")
	}
	if got[0].MatchType == "hybrid" {
		t.Errorf("MatchType = %q, which is the summed path's label — the fused "+
			"ranking did not run even though the index exists", got[0].MatchType)
	}
	if !strings.Contains(got[0].MatchType, legBM25) {
		t.Errorf("MatchType = %q, want it to name the %q leg", got[0].MatchType, legBM25)
	}
}

// The requirement that makes this change safe to ship: a database with no
// full-text index still searches, by falling back to the original ranking.
//
// Every graph indexed before the index existed is in this state, and
// `kg search` opens read-only so it cannot build one. Failing here would mean
// upgrading the binary broke search for anyone who had not re-indexed.
func TestHybridSearchFallsBackWhenTheIndexIsMissing(t *testing.T) {
	store := bm25Store(t)
	// Deliberately NOT calling EnsureFTSIndexes.
	addTopic(t, store, "marmalade", "a note about marmalade", "p")

	if has, err := store.HasFTSIndexes(); err != nil || has {
		t.Fatalf("fixture invalid: HasFTSIndexes = %v, %v; this test needs a database "+
			"without the index", has, err)
	}

	got, err := store.HybridSearch("p", "marmalade", nil, DefaultSearchConfig())
	if err != nil {
		t.Fatalf("HybridSearch on an un-indexed database returned an error, so "+
			"upgrading would break search for any graph not yet re-indexed: %v", err)
	}
	if len(got) == 0 {
		t.Fatal("no results from the fallback ranking")
	}
	if got[0].MatchType != "hybrid" {
		t.Errorf("MatchType = %q, want \"hybrid\" — the fallback should be the summed "+
			"ranking, not a fused one over an index that does not exist", got[0].MatchType)
	}
}

// Only a missing index falls back. Any other failure of the fused path is a
// real failure and must surface, not be masked by quietly ranking differently.
func TestHybridSearchDoesNotFallBackOnARealError(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}
	addTopic(t, store, "marmalade", "a note about marmalade", "p")

	// Punctuation tokenizes to nothing, which the fused path rejects. The
	// summed path would accept it and return an empty result set, so a
	// fallback here would turn a rejected query into a silent zero.
	_, err := store.HybridSearch("p", "***", nil, DefaultSearchConfig())
	if err == nil {
		t.Error("expected an error for a query with no searchable terms; falling back " +
			"to the summed ranking would report it as simply no matches")
	}
}

// An explicit RankingSummed request is honoured even where the index exists.
// FederatedStore and the hub depend on this: their merges assume that scale.
func TestHybridSearchHonoursAnExplicitSummedRequest(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}
	addTopic(t, store, "marmalade", "a note about marmalade", "p")

	cfg := DefaultSearchConfig()
	cfg.Ranking = RankingSummed

	got, err := store.HybridSearch("p", "marmalade", nil, cfg)
	if err != nil {
		t.Fatalf("HybridSearch: %v", err)
	}
	if len(got) == 0 {
		t.Fatal("no results")
	}
	if got[0].MatchType != "hybrid" {
		t.Errorf("MatchType = %q, want \"hybrid\" — an explicit summed request was "+
			"overridden by the fused default", got[0].MatchType)
	}
	// The summed path scores CONTAINS hits at 1.0 before the recency term; a
	// fused score would be two orders of magnitude smaller.
	if got[0].Score < 1.0 {
		t.Errorf("score %v is below 1.0, so this is not the summed scale", got[0].Score)
	}
}

// Recency breaks ties and nothing else.
//
// The substring tier scores every member at one uniform rank, so its results
// tie exactly — which is where the old additive recency term used to do its
// work, and where it still does.
func TestFusedRankingBreaksTiesByRecency(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}

	// Both are camelCase, so BM25 cannot tokenize either and both arrive
	// through the substring tier at the same uniform rank.
	older, err := store.CreateEntity("AaaEmbedderOne", "function", "p")
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	newer, err := store.CreateEntity("ZzzEmbedderTwo", "function", "p")
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	// Named so that an entity-ID tiebreak alone would put the OLDER one first,
	// which is what makes the recency tiebreak observable.
	setUpdatedAt(t, store, older.ID, time.Now().Add(-90*24*time.Hour))
	setUpdatedAt(t, store, newer.ID, time.Now())

	got, err := store.HybridSearch("p", "embedder", nil, DefaultSearchConfig())
	if err != nil {
		t.Fatalf("HybridSearch: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d results %v, want 2", len(got), names(got))
	}
	if got[0].Score != got[1].Score {
		t.Fatalf("scores %v and %v differ, so this fixture is not testing a tiebreak",
			got[0].Score, got[1].Score)
	}
	if got[0].Entity.ID != newer.ID {
		t.Errorf("order is %v; want the newer entity first. Both tie on score, and "+
			"the entity-ID tiebreak alone would prefer the older one", names(got))
	}
}

// KeywordWeight and VectorWeight scale the legs they name.
//
// Both default to 1.0, so nothing distinguishes them until a caller sets them
// apart — which is exactly why this test sets them apart. With equal defaults a
// vector leg wired to the keyword weight behaves identically and the mistake is
// invisible (mutation-confirmed).
func TestFusedRankingAppliesTheConfiguredLegWeights(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}
	const pid = "p"

	// Found only by the lexical legs: it has no embedding, so the vector
	// search cannot return it.
	lexical, err := store.CreateEntity("marmalade", "topic", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	// Found only by the vector leg: an exact embedding match whose name shares
	// no token with the query.
	semantic, err := store.CreateEntity("citrus preserves", "topic", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	if err := store.SetEmbedding(semantic.ID, pid, unitVec(0)); err != nil {
		t.Fatalf("SetEmbedding: %v", err)
	}

	query := unitVec(0)

	// ShapeRouting off: it OVERRIDES KeywordWeight and VectorWeight by design
	// rather than multiplying with them, so a routed config is the one state in
	// which this test's premise -- that the two weights reach distinct legs --
	// is not supposed to hold. Testing it under routing would assert that a
	// documented override does not happen.
	favourVector := DefaultSearchConfig()
	favourVector.ShapeRouting = false
	favourVector.KeywordWeight = 1
	favourVector.VectorWeight = 10
	got, err := store.HybridSearch(pid, "marmalade", query, favourVector)
	if err != nil {
		t.Fatalf("HybridSearch: %v", err)
	}
	if len(got) < 2 {
		t.Fatalf("got %d results %v, want both entities", len(got), names(got))
	}
	if got[0].Entity.ID != semantic.ID {
		t.Errorf("with VectorWeight 10 against KeywordWeight 1 the order is %v; want "+
			"the vector-only match first", names(got))
	}

	favourKeyword := DefaultSearchConfig()
	favourKeyword.ShapeRouting = false
	favourKeyword.KeywordWeight = 10
	favourKeyword.VectorWeight = 1
	got, err = store.HybridSearch(pid, "marmalade", query, favourKeyword)
	if err != nil {
		t.Fatalf("HybridSearch: %v", err)
	}
	if got[0].Entity.ID != lexical.ID {
		t.Errorf("with the weights reversed the order is %v; want the lexical-only "+
			"match first — the two weights are not reaching distinct legs", names(got))
	}
}
