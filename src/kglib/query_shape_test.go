package kglib

import (
	"strings"
	"testing"
)

func TestClassifyQuery(t *testing.T) {
	// The rule is "a single token that is not a plain lowercase word". These
	// cases are the rule's own boundaries, not samples from the judged set --
	// the judged queries are checked separately, below, and that check is
	// validation rather than the specification.
	cases := []struct {
		query string
		want  QueryShape
	}{
		// Code identifiers: an internal capital is the signal.
		{"checkEmbedModel", ShapeSymbol},
		{"VectorProvenance", ShapeSymbol},
		{"BM25SearchFiltered", ShapeSymbol},
		{"FuseRankedLists", ShapeSymbol},
		// Other symbol spellings in one token.
		{"snake_case_name", ShapeSymbol},
		{"Store.VectorProvenance", ShapeSymbol},
		{"sha256", ShapeSymbol},
		// Plain lowercase words are concepts, whatever they also name.
		{"embedding", ShapeNatural},
		{"search", ShapeNatural},
		{"journal", ShapeNatural},
		// Anything with a space is a phrase, including one made of symbols --
		// a phrase is never a single identifier however it is spelled.
		{"checkEmbedModel and recipeToRecord", ShapeNatural},
		{"split camelCase identifiers into searchable words", ShapeNatural},
		{"hybrid search query vector", ShapeNatural},
		// Surrounding whitespace is not content.
		{"  checkEmbedModel  ", ShapeSymbol},
		{"  embedding  ", ShapeNatural},
		// Degenerate input must not be a symbol: routing an empty query to the
		// lexical legs would weight a leg that cannot run at all.
		{"", ShapeNatural},
		{"   ", ShapeNatural},
		// A tab is whitespace too, which IndexFunc(unicode.IsSpace) gets and a
		// strings.Contains(" ") would not.
		{"embed\tmodel", ShapeNatural},
	}
	for _, tc := range cases {
		if got := ClassifyQuery(tc.query); got != tc.want {
			t.Errorf("ClassifyQuery(%q) = %s, want %s", tc.query, got, tc.want)
		}
	}
}

func TestRoutedWeightsFavourTheMeasuredLeg(t *testing.T) {
	// Which leg is favoured is the whole content of the routing, so pin the
	// direction rather than the constants: a sign error here would route every
	// query to exactly the wrong leg while every other test still passed.
	kw, vec := routedWeights(ShapeSymbol)
	if kw <= vec {
		t.Errorf("symbol query: keyword weight %.2f must exceed vector %.2f -- "+
			"bm25 scores 0.811 against the vector legs' 0.589 on identifiers", kw, vec)
	}
	kw, vec = routedWeights(ShapeNatural)
	if vec <= kw {
		t.Errorf("natural query: vector weight %.2f must exceed keyword %.2f -- "+
			"the vector legs win prose, phrase and generic", vec, kw)
	}
	// Neither side may be switched off. A leg at zero contributes no reach,
	// so a query whose answer only that leg can see becomes unanswerable
	// rather than mis-ranked.
	for _, shape := range []QueryShape{ShapeSymbol, ShapeNatural} {
		kw, vec := routedWeights(shape)
		if kw <= 0 || vec <= 0 {
			t.Errorf("%s: both legs must keep a non-zero weight, got keyword=%.3f vector=%.3f",
				shape, kw, vec)
		}
	}
}

// Routing end to end, which the unit tests above deliberately do not cover.
//
// ClassifyQuery and routedWeights are pure and tested in isolation, and that is
// exactly the gap the reviewer on PR #32 named: a sign error in the weights, a
// wrong name on the merged leg, or an off-by-one in the lexical collapse would
// misroute every query while every test above still passed. These assert the
// WIRING — that a query of each shape reaches the legs routing says it should.
//
// MatchType is the observable: fuseRRF joins the name of every leg that placed
// an entity, so the leg names in a result say which legs ran.
func TestShapeRoutingWiresTheLegsItClaims(t *testing.T) {
	store := bm25Store(t)
	const pid = "p"
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}

	// One entity reachable by BOTH sides: its name is a camelCase identifier
	// (so BM25 and the substring tier find it) and it carries prose with an
	// observation vector (so the vector legs find it). Reachable by both is what
	// makes the leg NAMES the only thing distinguishing the two routes.
	e, err := store.CreateEntity("checkEmbedModel", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	obs, err := store.CreateObservation(e.ID, "refuses to mix two embedding models in one database", pid)
	if err != nil {
		t.Fatalf("CreateObservation: %v", err)
	}
	// Embedding AFTER the observation, deliberately: CreateObservation clears
	// the parent's vector because entityEmbedText reads its observations, so
	// embedding first would leave the entity with no name vector at all.
	if err := store.SetEmbedding(e.ID, pid, unitVec(0.05)); err != nil {
		t.Fatalf("SetEmbedding: %v", err)
	}
	if err := store.SetObservationEmbedding(obs.ID, pid, unitVec(0.1)); err != nil {
		t.Fatalf("SetObservationEmbedding: %v", err)
	}

	routed := func(query string) ([]*SearchResult, error) {
		cfg := DefaultSearchConfig()
		cfg.Limit = 10
		cfg.ShapeRouting = true
		return store.HybridSearch(pid, query, unitVec(0), cfg)
	}

	t.Run("a natural-language query merges the vector populations", func(t *testing.T) {
		// ClassifyQuery sends a multi-word query to ShapeNatural, which routes to
		// vectorMergedOrder: ONE leg over both populations, named legVectorMerged.
		got, err := routed("refuses to mix two embedding models")
		if err != nil {
			t.Fatalf("HybridSearch: %v", err)
		}
		if len(got) == 0 {
			t.Fatal("no results")
		}
		mt := got[0].MatchType
		if !strings.Contains(mt, legVectorMerged) {
			t.Errorf("MatchType = %q, want the %q leg — a natural query must reach the "+
				"merged vector ranking", mt, legVectorMerged)
		}
		// The split legs must NOT appear: their presence would mean the routed
		// branch never ran and the query fell through to unrouted fusion.
		if strings.Contains(mt, legVectorName) || strings.Contains(mt, legVectorProse) {
			t.Errorf("MatchType = %q, want neither %q nor %q — the populations are "+
				"rank-fused only on the UNROUTED path", mt, legVectorName, legVectorProse)
		}
	})

	t.Run("lexical hits are reach, not order, on a natural query", func(t *testing.T) {
		// The claim the routed path rests on: a lexical-only entity stays
		// REACHABLE but contributes nothing above the vector ranking. Pinned as
		// behaviour rather than as the uniformRank constant, because the
		// constant alone is inert: mutation testing showed that even
		// uniformRank = 1, putting the lexical tier at the very top, reorders
		// nothing, because at 8:1 a lexical hit scores 1/61 against a vector
		// hit's 8/100 forty ranks down. The WEIGHT enforces this invariant and
		// the rank does not, so this asserts the invariant rather than either
		// mechanism — it would catch a weight regression, which is the one that
		// can actually break it.
		lexOnly, err := store.CreateEntity("embeddingModelMismatch", "function", pid)
		if err != nil {
			t.Fatalf("CreateEntity: %v", err)
		}

		got, err := routed("refuses to mix two embedding models")
		if err != nil {
			t.Fatalf("HybridSearch: %v", err)
		}
		vectorRank, lexRank := -1, -1
		for i, r := range got {
			switch r.Entity.ID {
			case e.ID:
				vectorRank = i
			case lexOnly.ID:
				lexRank = i
			}
		}
		if vectorRank < 0 {
			t.Fatalf("the vector-reached entity is absent from %v", names(got))
		}
		if lexRank >= 0 && lexRank < vectorRank {
			t.Errorf("a lexical-only entity ranked %d, above the vector-reached one at %d — "+
				"on a natural query the lexical tier must sit beneath the whole vector "+
				"ranking", lexRank, vectorRank)
		}
	})

	t.Run("a symbol query keeps the populations apart", func(t *testing.T) {
		// A single camelCase token is ShapeSymbol, which keeps the ordinary fused
		// legs: two vector legs, ranked separately and fused by rank.
		got, err := routed("checkEmbedModel")
		if err != nil {
			t.Fatalf("HybridSearch: %v", err)
		}
		if len(got) == 0 {
			t.Fatal("no results")
		}
		// Assert the SPLIT legs are present, which is the positive form. An
		// earlier version of this checked that legVectorMerged was absent by
		// testing for `"vector+"` or exact equality — and "bm25+vector" contains
		// neither, so an inverted classifier that routed EVERY query to the
		// merged ranking passed it. A negative assertion about one leg name is
		// not the same as a positive one about the two that should be there.
		//
		// OBSERVED ON A VECTOR-ONLY ENTITY, not on the top hit. reachOnly strips
		// a subordinate leg's id when a dominant leg already ranked it, so on a
		// symbol query the top hit — reachable by both sides — now reports its
		// lexical legs alone. That is the routing working, not the wiring
		// missing: a subordinate leg is supposed to contribute nothing to an
		// entity the trusted leg found. The only place a subordinate leg can
		// still be OBSERVED is an entity nothing else reached, which is what
		// this seeds. Reading the top hit instead would make this test fail
		// whenever reach-only semantics are correct.
		vecOnly, err := store.CreateEntity("zzzNoSharedTokens", "function", pid)
		if err != nil {
			t.Fatalf("CreateEntity: %v", err)
		}
		if err := store.SetEmbedding(vecOnly.ID, pid, unitVec(0.02)); err != nil {
			t.Fatalf("SetEmbedding: %v", err)
		}

		got, err = routed("checkEmbedModel")
		if err != nil {
			t.Fatalf("HybridSearch: %v", err)
		}

		var sawSplit bool
		for _, r := range got {
			if strings.Contains(r.MatchType, legVectorName) ||
				strings.Contains(r.MatchType, legVectorProse) {
				sawSplit = true
			}
			// The inverted-classifier guard, and the reason this loop reads
			// every row rather than one: if a symbol query were routed to the
			// merged ranking, that leg would be DOMINANT and would name itself
			// on whatever it ranked.
			if strings.Contains(r.MatchType, legVectorMerged) {
				t.Errorf("MatchType = %q on %q — a symbol query reached the MERGED "+
					"vector ranking, so the classifier or the route is inverted",
					r.MatchType, r.Entity.Name)
			}
		}
		if !sawSplit {
			t.Errorf("no %q or %q leg anywhere in %v — a symbol query must keep the "+
				"populations ranked separately, and a vector-only entity is where "+
				"that is visible", legVectorName, legVectorProse, names(got))
		}

		if mt := got[0].MatchType; !strings.Contains(mt, legBM25) &&
			!strings.Contains(mt, legContains) {
			t.Errorf("MatchType = %q, want a lexical leg — a symbol query is routed to "+
				"the lexical side", mt)
		}
	})
}
