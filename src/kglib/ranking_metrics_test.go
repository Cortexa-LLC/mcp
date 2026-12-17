package kglib

import (
	"math"
	"testing"
)

const metricEpsilon = 1e-9

func closeTo(got, want float64) bool { return math.Abs(got-want) < metricEpsilon }

// Recall must divide by the number of JUDGED relevant entities, not by k and
// not by how many were returned. Dividing by k would make a query with one
// relevant entity top out at 1/k however perfectly it was answered.
func TestRecallAtKDividesByTheJudgedRelevantCount(t *testing.T) {
	grades := map[string]int{"a": 3, "b": 1, "c": 2}
	got, ok := RecallAtK([]string{"a", "z", "b"}, grades, 10)
	if !ok {
		t.Fatal("RecallAtK reported no judgements for a graded query")
	}
	if !closeTo(got, 2.0/3.0) {
		t.Errorf("recall = %v, want 2/3 (found a and b of three relevant)", got)
	}
}

// k has to truncate. A reranker is judged on the page, and a relevant entity at
// rank 50 is not on it.
func TestRecallAtKTruncatesAtK(t *testing.T) {
	grades := map[string]int{"a": 1, "b": 1}
	got, ok := RecallAtK([]string{"a", "b"}, grades, 1)
	if !ok {
		t.Fatal("RecallAtK reported no judgements")
	}
	if !closeTo(got, 0.5) {
		t.Errorf("recall@1 = %v, want 0.5 — the second hit is past k", got)
	}
}

// A grade of 0 is an explicit "judged, not relevant". It must not count toward
// recall's numerator OR its denominator, or labelling a known-bad result would
// change the score of a ranking that never returned it.
func TestRecallAtKIgnoresGradeZero(t *testing.T) {
	grades := map[string]int{"a": 1, "bad": 0}
	got, ok := RecallAtK([]string{"bad", "a"}, grades, 10)
	if !ok {
		t.Fatal("RecallAtK reported no judgements")
	}
	if !closeTo(got, 1.0) {
		t.Errorf("recall = %v, want 1.0 — the only relevant entity was found", got)
	}
}

// No positive grades is not a score of zero, it is the absence of a score.
// Averaging a 0 across variants would look like a measurement while actually
// being the same constant subtracted from all of them.
func TestMetricsReportNoReadingWhenNothingIsJudgedRelevant(t *testing.T) {
	grades := map[string]int{"a": 0, "b": 0}
	if _, ok := RecallAtK([]string{"a", "b"}, grades, 10); ok {
		t.Error("RecallAtK returned a reading for a query with no relevant entity")
	}
	if _, ok := NDCGAtK([]string{"a", "b"}, grades, 10); ok {
		t.Error("NDCGAtK returned a reading for a query with no relevant entity")
	}
	if _, ok := RecallAtK([]string{"a"}, map[string]int{}, 10); ok {
		t.Error("RecallAtK returned a reading for an empty judgement set")
	}
}

// The ideal ordering scores exactly 1.0. If this drifts, every other nDCG in
// the report is scaled by an unknown constant.
func TestNDCGAtKIsOneForTheIdealOrder(t *testing.T) {
	grades := map[string]int{"best": 3, "mid": 2, "low": 1}
	got, ok := NDCGAtK([]string{"best", "mid", "low"}, grades, 10)
	if !ok {
		t.Fatal("NDCGAtK reported no judgements")
	}
	if !closeTo(got, 1.0) {
		t.Errorf("nDCG = %v, want exactly 1.0 for the ideal order", got)
	}
}

// The property that makes nDCG worth having over recall: it must prefer the
// better entity first. Both orders below have identical recall.
func TestNDCGAtKPrefersTheHigherGradeFirst(t *testing.T) {
	grades := map[string]int{"best": 3, "low": 1}
	good, _ := NDCGAtK([]string{"best", "low"}, grades, 10)
	bad, _ := NDCGAtK([]string{"low", "best"}, grades, 10)
	if !(good > bad) {
		t.Errorf("nDCG did not reward ordering: best-first %v, low-first %v", good, bad)
	}
	if recGood, _ := RecallAtK([]string{"best", "low"}, grades, 10); !closeTo(recGood, 1.0) {
		t.Fatalf("precondition: both orders should have recall 1.0, got %v", recGood)
	}
}

// The ideal comes from the judgement file's OWN grades. A query whose best
// judged entity is a 2 must be able to score 1.0 by ranking it first —
// otherwise a query's ceiling depends on how generously it was labelled, and
// averaging across queries silently weights the generous ones.
func TestNDCGAtKIdealUsesTheQueriesOwnGrades(t *testing.T) {
	got, ok := NDCGAtK([]string{"only"}, map[string]int{"only": 2}, 10)
	if !ok {
		t.Fatal("NDCGAtK reported no judgements")
	}
	if !closeTo(got, 1.0) {
		t.Errorf("nDCG = %v, want 1.0 — a lone grade-2 ranked first IS the ideal", got)
	}
}

// Gain must be exponential in the grade, which is what makes a 3 meaningfully
// different from a 1 rather than 3x it. With gain 2^g-1, a lone 3 at rank 0
// against a lone 1 at rank 0 both score 1.0, so the ratio has to be read where
// the grades compete: one at rank 0 and one at rank 1.
func TestNDCGAtKGainIsExponentialInTheGrade(t *testing.T) {
	// best=3 first, low=1 second: DCG = 7/1 + 1/log2(3); ideal is the same.
	// Swapping them gives DCG = 1/1 + 7/log2(3), which is strictly less only
	// because the gains differ by more than the discount does.
	grades := map[string]int{"best": 3, "low": 1}
	swapped, _ := NDCGAtK([]string{"low", "best"}, grades, 10)
	wantSwapped := (1.0 + 7.0/math.Log2(3)) / (7.0 + 1.0/math.Log2(3))
	if !closeTo(swapped, wantSwapped) {
		t.Errorf("nDCG = %v, want %v — gain must be 2^g-1 and discount log2(rank+2)",
			swapped, wantSwapped)
	}
}

// Rank 0 must divide by 1, not by 0. log2(0+2) = 1.
func TestDiscountStartsAtOne(t *testing.T) {
	if !closeTo(discount(0), 1.0) {
		t.Errorf("discount(0) = %v, want 1.0", discount(0))
	}
	if !(discount(1) > discount(0)) {
		t.Error("discount must increase with rank")
	}
}

// Unjudged IDs in the ranking are skipped, not treated as a grade. A variant
// returning rows nobody labelled must not be penalised beyond the positions
// those rows occupy.
func TestNDCGAtKIgnoresUnjudgedResults(t *testing.T) {
	grades := map[string]int{"a": 3}
	withNoise, _ := NDCGAtK([]string{"a", "unjudged", "also-unjudged"}, grades, 10)
	if !closeTo(withNoise, 1.0) {
		t.Errorf("nDCG = %v, want 1.0 — trailing unjudged rows cost nothing", withNoise)
	}
}

// k truncates the ideal too. Without that, a query with 20 relevant entities
// could never score 1.0 at k=10 and the metric would be bounded below 1 for
// reasons that have nothing to do with the ranking.
func TestNDCGAtKTruncatesTheIdealAtK(t *testing.T) {
	grades := map[string]int{"a": 1, "b": 1, "c": 1}
	got, ok := NDCGAtK([]string{"a", "b"}, grades, 2)
	if !ok {
		t.Fatal("NDCGAtK reported no judgements")
	}
	if !closeTo(got, 1.0) {
		t.Errorf("nDCG@2 = %v, want 1.0 — the ideal at k=2 holds only two entities", got)
	}
}
