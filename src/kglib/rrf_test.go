package kglib

import (
	"testing"
)

// reg builds the entity registry fuseRRF resolves IDs against.
func reg(ents ...*Entity) map[string]*Entity {
	m := map[string]*Entity{}
	for _, e := range ents {
		m[e.ID] = e
	}
	return m
}

func pub(id string) *Entity { return &Entity{ID: id, Name: id, Type: "topic"} }
func priv(id string) *Entity {
	return &Entity{ID: id, Name: id, Type: "function", Visibility: VisibilityPrivate}
}

// scoreOf finds one entity's fused score.
func scoreOf(t *testing.T, results []*SearchResult, id string) float64 {
	t.Helper()
	for _, r := range results {
		if r.Entity.ID == id {
			return r.Score
		}
	}
	t.Fatalf("%q is missing from the fused results", id)
	return 0
}

// The fusion rule itself: scores add across legs, so two mediocre placements
// beat one good placement. Values are asserted exactly, because the whole point
// of RRF is that the arithmetic depends on nothing but rank.
func TestFuseRRFSumsAcrossLegs(t *testing.T) {
	entities := reg(pub("x"), pub("y"), pub("z"))
	results := fuseRRF([]rrfLeg{
		{name: "alpha", ids: []string{"x", "y"}},
		{name: "beta", ids: []string{"x", "z"}},
	}, entities)

	if len(results) != 3 {
		t.Fatalf("got %d results, want 3", len(results))
	}

	wantX := 1.0/(rrfK+1) + 1.0/(rrfK+1)
	if got := scoreOf(t, results, "x"); got != wantX {
		t.Errorf("x scored %v, want %v — rank 1 in both legs should sum, not max", got, wantX)
	}
	wantSingle := 1.0 / (rrfK + 2)
	if got := scoreOf(t, results, "y"); got != wantSingle {
		t.Errorf("y scored %v, want %v (rank 2, one leg)", got, wantSingle)
	}
	if results[0].Entity.ID != "x" {
		t.Errorf("order is %v; the entity both legs ranked first must lead",
			[]string{results[0].Entity.ID, results[1].Entity.ID, results[2].Entity.ID})
	}
}

// The visibility demotion, stated exactly rather than approximately.
//
// rrfVisibilityOffset is 2, which means a private entity is scored as though it
// placed two positions lower. The three relationships below are the whole
// contract: it loses to a public entity one place above it, ties one two places
// above, and beats one three places above. A float penalty could not state
// this, because its effect depended on how the scores happened to be spread.
func TestFuseRRFVisibilityOffsetIsExactlyTwoPlaces(t *testing.T) {
	if rrfVisibilityOffset != 2 {
		t.Fatalf("this test encodes an offset of 2; rrfVisibilityOffset is %d", rrfVisibilityOffset)
	}

	entities := reg(priv("unexported"), pub("second"), pub("third"), pub("fourth"))
	results := fuseRRF([]rrfLeg{
		{name: "alpha", ids: []string{"unexported", "second", "third", "fourth"}},
	}, entities)

	private := scoreOf(t, results, "unexported")
	second := scoreOf(t, results, "second")
	third := scoreOf(t, results, "third")
	fourth := scoreOf(t, results, "fourth")

	if !(second > private) {
		t.Errorf("public at rank 2 scored %v, private at rank 1 scored %v; the public "+
			"result one place behind should still win", second, private)
	}
	if third != private {
		t.Errorf("public at rank 3 scored %v, private at rank 1 scored %v; with an "+
			"offset of 2 these must be exactly equal", third, private)
	}
	if !(private > fourth) {
		t.Errorf("private at rank 1 scored %v, public at rank 4 scored %v; the demotion "+
			"is only two places and must not sink it below rank 4", private, fourth)
	}
}

// A uniform-rank leg contributes membership, not order. Every member scores
// identically no matter where it sits in the slice — which is what makes it
// safe to pass the CONTAINS leg's alphabetically-ordered rows in.
func TestFuseRRFUniformRankLegScoresEveryMemberEqually(t *testing.T) {
	entities := reg(pub("a"), pub("b"), pub("c"))
	results := fuseRRF([]rrfLeg{
		{name: "set", ids: []string{"a", "b", "c"}, uniformRank: 5},
	}, entities)

	want := 1.0 / (rrfK + 5)
	for _, id := range []string{"a", "b", "c"} {
		if got := scoreOf(t, results, id); got != want {
			t.Errorf("%s scored %v, want %v — a uniform-rank leg must not encode "+
				"slice position as relevance", id, got, want)
		}
	}
}

// An ID no leg can resolve is dropped rather than returned with a nil Entity,
// which every consumer dereferences.
func TestFuseRRFSkipsIDsWithNoEntity(t *testing.T) {
	entities := reg(pub("real"))
	results := fuseRRF([]rrfLeg{
		{name: "alpha", ids: []string{"ghost", "real"}},
	}, entities)

	if len(results) != 1 {
		t.Fatalf("got %d results, want 1 — the unresolvable ID should be skipped", len(results))
	}
	if results[0].Entity.ID != "real" {
		t.Errorf("kept %q, want \"real\"", results[0].Entity.ID)
	}
	// "real" was second in the slice but the ghost consumed no rank: skipping
	// happens before scoring, so a dropped ID must not shift its neighbours.
	if want := 1.0 / (rrfK + 2); results[0].Score != want {
		t.Errorf("real scored %v, want %v — a skipped ID still occupies its position",
			results[0].Score, want)
	}
}

// Equal scores are ordered by entity ID, not by map iteration. Without this the
// limit truncates a differently-ordered slice on every run and identical
// queries return different results.
func TestFuseRRFTiesBreakByEntityID(t *testing.T) {
	entities := reg(pub("zz"), pub("aa"), pub("mm"))
	results := fuseRRF([]rrfLeg{
		{name: "set", ids: []string{"zz", "aa", "mm"}, uniformRank: 1},
	}, entities)

	got := []string{results[0].Entity.ID, results[1].Entity.ID, results[2].Entity.ID}
	want := []string{"aa", "mm", "zz"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("tie order is %v, want %v (ascending entity ID)", got, want)
		}
	}
}

// MatchType names every leg that contributed, so a surprising ranking can be
// traced to its source.
func TestFuseRRFNamesEveryContributingLeg(t *testing.T) {
	entities := reg(pub("x"), pub("y"))
	results := fuseRRF([]rrfLeg{
		{name: "alpha", ids: []string{"x", "y"}},
		{name: "beta", ids: []string{"x"}},
	}, entities)

	if got := results[0].MatchType; got != "alpha+beta" {
		t.Errorf("MatchType = %q, want \"alpha+beta\"", got)
	}
	for _, r := range results {
		if r.Entity.ID == "y" && r.MatchType != "alpha" {
			t.Errorf("single-leg MatchType = %q, want \"alpha\"", r.MatchType)
		}
	}
}

// A leg's weight scales its contribution, so a caller who has measured a
// reason to favour one retrieval paradigm can act on it.
func TestFuseRRFAppliesLegWeights(t *testing.T) {
	entities := reg(pub("heavy"), pub("light"))
	results := fuseRRF([]rrfLeg{
		{name: "strong", ids: []string{"heavy"}, weight: 2.0},
		{name: "weak", ids: []string{"light"}, weight: 0.5},
	}, entities)

	if want := 2.0 / (rrfK + 1); scoreOf(t, results, "heavy") != want {
		t.Errorf("weighted score = %v, want %v", scoreOf(t, results, "heavy"), want)
	}
	if want := 0.5 / (rrfK + 1); scoreOf(t, results, "light") != want {
		t.Errorf("weighted score = %v, want %v", scoreOf(t, results, "light"), want)
	}
	if results[0].Entity.ID != "heavy" {
		t.Errorf("order is %q first, want \"heavy\" — the weight did not affect ranking",
			results[0].Entity.ID)
	}
}

// An unset weight is neutral, not silent. Every leg built without the field
// must still count, or a struct literal would drop a whole retrieval path.
func TestFuseRRFTreatsAnUnsetWeightAsOne(t *testing.T) {
	entities := reg(pub("a"))
	results := fuseRRF([]rrfLeg{{name: "unweighted", ids: []string{"a"}}}, entities)

	if len(results) != 1 {
		t.Fatalf("got %d results, want 1 — an unset weight silenced the leg", len(results))
	}
	if want := 1.0 / (rrfK + 1); results[0].Score != want {
		t.Errorf("score = %v, want %v", results[0].Score, want)
	}
}
