package kglib

import (
	"testing"
)

// A CHARACTERISATION test for a known defect, not a specification of desired
// behaviour. It fails if the defect is fixed, and that is the point: the fix is
// a ranking change that needs its own measurement, so it should have to come
// past this test deliberately rather than silently.
//
// THE DEFECT. Routing sends a natural-language query to the vector ranking and
// collapses the lexical legs to one rank beneath it, which fusedHybridSearch
// describes as supplying "reach, not order". That holds for a lexical-ONLY
// entity, which cannot displace a vector hit at 8:1. It does not hold for an
// entity in BOTH, because RRF sums across legs: the entity collects the vector
// term AND the lexical bonus.
//
// The bonus is large against the spread it competes in. One lexical leg
// contributes 1/(rrfK+fetch+1) = 1/81 = 0.0123, while the vector leg's entire
// twenty ranks span 8/61 - 8/80 = 0.0311. At 40% of the whole spread, one
// lexical match promotes an entity past seven better vector matches.
//
// Measured consequence: on the judged set's six generic queries this scores
// 0.175 nDCG@20 where ranking the same candidates by similarity alone scores
// 0.377. See "The lexical tier reorders the vector page" in
// docs/kg-cli-reference.md.
func TestRoutedLexicalBonusReordersTheVectorPage(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}
	const pid = "p"

	// Six entities on a widening arc from the query vector, so their similarity
	// order is their creation order and nothing else decides it. Prose is
	// deliberately free of the query's tokens, so none of them matches
	// lexically...
	type seed struct {
		name  string
		prose string
		theta float64
	}
	seeds := []seed{
		{"alpha", "the nearest neighbour by cosine", 0.00},
		{"bravo", "second nearest by cosine", 0.05},
		{"charlie", "third nearest by cosine", 0.10},
		// ...except this one, which carries the query's own word. It sits at
		// vector rank 4, comfortably inside the seven-rank promotion window.
		{"delta", "a note about marmalade", 0.15},
		{"echo", "fifth nearest by cosine", 0.20},
		{"foxtrot", "sixth nearest by cosine", 0.25},
	}

	for _, sd := range seeds {
		e := addTopic(t, store, sd.name, sd.prose, pid)
		if err := store.SetEmbedding(e.ID, pid, unitVec(sd.theta)); err != nil {
			t.Fatalf("SetEmbedding(%s): %v", sd.name, err)
		}
	}

	query := unitVec(0)

	// The ranking routing CLAIMS to deliver for a natural-language query: the
	// merged vector order, by similarity.
	pure, err := store.VectorSearchFiltered(pid, query, 20, SearchFilter{})
	if err != nil {
		t.Fatalf("VectorSearchFiltered: %v", err)
	}
	if len(pure) < 4 {
		t.Fatalf("vector search returned %d results, want the seeded page", len(pure))
	}

	// Two spaces make it ShapeNatural, so this is the routed-to-vectors path.
	const q = "marmalade preserve recipe"
	if shape := ClassifyQuery(q); shape != ShapeNatural {
		t.Fatalf("ClassifyQuery(%q) = %v, want ShapeNatural — this test is about "+
			"the natural-language route", q, shape)
	}

	routed, err := store.HybridSearch(pid, q, query, DefaultSearchConfig())
	if err != nil {
		t.Fatalf("HybridSearch: %v", err)
	}
	if len(routed) == 0 {
		t.Fatal("no routed results")
	}

	// The defect, stated as the property rather than as a rank number: the
	// lexical matcher outranks entities that are strictly closer to the query
	// vector, on a route documented to be ordered by that vector.
	if routed[0].Entity.Name != "delta" {
		t.Errorf("routed top hit = %q (page %v); want %q.\n"+
			"If this now fails because the lexical bonus no longer reorders the "+
			"vector page, the defect is FIXED — re-measure the generic shape in "+
			"kg search-eval and replace this characterisation test with a "+
			"specification of the new order.",
			routed[0].Entity.Name, names(routed), "delta")
	}

	// And the thing the fused path's own comment asserts, which this does not
	// contradict: a lexical-ONLY entity still cannot displace a vector hit. Here
	// every entity has a vector, so the check that matters is that "delta" was
	// promoted by AGREEMENT rather than by the lexical leg outranking anything:
	// it must appear above where similarity alone puts it, not at the bottom.
	if pure[0].Entity.Name != "alpha" {
		t.Errorf("similarity order starts with %q, want %q — the seeds' arc did "+
			"not produce the intended vector ranking, so the promotion above is "+
			"not evidence of anything", pure[0].Entity.Name, "alpha")
	}
}
