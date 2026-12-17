package kglib

import (
	"testing"
)

// Routing picks a leg to trust for a query; reachOnly is what makes that choice
// stick. These two tests pin its two halves, which pull in opposite directions
// and are both required:
//
//   - ORDER. The leg routing trusted decides the page. A subordinate leg must
//     not reorder it, including by agreeing with it.
//   - REACH. A subordinate leg still contributes entities no dominant leg
//     found, beneath them. This is the whole reason the losing leg is held at
//     weight 1 rather than switched off, and it is the case for routing being
//     the default at all (recall@20 0.558 against equal-weight fusion's 0.372).
//
// Before reachOnly, only the second held. RRF sums across legs, so an entity in
// both a lexical and the vector leg collected both terms: one lexical leg
// contributes 1/81 = 0.0123 where the vector leg's whole twenty ranks span
// 8/61 - 8/80 = 0.0311, so a single match promoted an entity past seven better
// vector matches. The weight ratio bounds DISPLACEMENT by a subordinate-only
// entity and says nothing about AGREEMENT, which was the axis that moved.

// seedArc builds entities on a widening arc from the query vector, so their
// similarity order is their declaration order and nothing else decides it.
func seedArc(t *testing.T, store *Store, pid string, seeds []struct {
	name  string
	prose string
	theta float64
},
) {
	t.Helper()
	for _, sd := range seeds {
		e := addTopic(t, store, sd.name, sd.prose, pid)
		if err := store.SetEmbedding(e.ID, pid, unitVec(sd.theta)); err != nil {
			t.Fatalf("SetEmbedding(%s): %v", sd.name, err)
		}
	}
}

// ORDER: an entity that matches lexically must not be promoted above entities
// strictly closer to the query vector, on a route documented to be ordered by
// that vector.
func TestRoutedPageKeepsTheTrustedLegsOrder(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}
	const pid = "p"

	seedArc(t, store, pid, []struct {
		name  string
		prose string
		theta float64
	}{
		{"alpha", "the nearest neighbour by cosine", 0.00},
		{"bravo", "second nearest by cosine", 0.05},
		{"charlie", "third nearest by cosine", 0.10},
		// Carries the query's own word, at vector rank 4 -- inside the seven-rank
		// window the old bonus could promote through.
		{"delta", "a note about marmalade", 0.15},
		{"echo", "fifth nearest by cosine", 0.20},
		{"foxtrot", "sixth nearest by cosine", 0.25},
	})

	query := unitVec(0)
	const q = "marmalade preserve recipe"
	if shape := ClassifyQuery(q); shape != ShapeNatural {
		t.Fatalf("ClassifyQuery(%q) = %v, want ShapeNatural", q, shape)
	}

	// The order routing promises to deliver, from the same candidates.
	pure, err := store.VectorSearchFiltered(pid, query, 20, SearchFilter{})
	if err != nil {
		t.Fatalf("VectorSearchFiltered: %v", err)
	}
	routed, err := store.HybridSearch(pid, q, query, DefaultSearchConfig())
	if err != nil {
		t.Fatalf("HybridSearch: %v", err)
	}
	if len(pure) < 6 || len(routed) < 6 {
		t.Fatalf("got %d pure and %d routed results, want the six seeded entities",
			len(pure), len(routed))
	}

	for i := 0; i < 6; i++ {
		if routed[i].Entity.Name != pure[i].Entity.Name {
			t.Fatalf("routed page = %v\n      similarity order = %v\n"+
				"first divergence at %d: a subordinate leg reordered the leg "+
				"routing trusted", names(routed), names(pure), i)
		}
	}
}

// REACH: an entity only the subordinate leg can see still reaches the page,
// beneath everything the trusted leg found. Removing the id is what preserves
// this; zeroing the weight would have taken it away.
func TestRoutedPageStillReachesLexicalOnlyEntities(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}
	const pid = "p"

	seedArc(t, store, pid, []struct {
		name  string
		prose string
		theta float64
	}{
		{"alpha", "the nearest neighbour by cosine", 0.00},
		{"bravo", "second nearest by cosine", 0.05},
		{"charlie", "third nearest by cosine", 0.10},
	})

	// No vector at all, so no vector leg can ever find it. Only the lexical legs
	// can, and only because it carries the query's word.
	addTopic(t, store, "unvectored", "a note about marmalade", pid)

	routed, err := store.HybridSearch(pid, "marmalade preserve recipe", unitVec(0),
		DefaultSearchConfig())
	if err != nil {
		t.Fatalf("HybridSearch: %v", err)
	}

	at := -1
	for i, r := range routed {
		if r.Entity.Name == "unvectored" {
			at = i
			break
		}
	}
	if at < 0 {
		t.Fatalf("routed page = %v; %q is absent. Stripping it from the "+
			"subordinate leg took its REACH with it, which is the failure mode "+
			"reachOnly exists to avoid -- an entity no dominant leg can find "+
			"must still be findable", names(routed), "unvectored")
	}
	if at < 3 {
		t.Errorf("routed page = %v; %q is at %d, above entities the trusted leg "+
			"ranked — reach must sit BENEATH the winner, not inside it",
			names(routed), "unvectored", at)
	}
}
