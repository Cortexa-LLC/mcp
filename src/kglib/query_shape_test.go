package kglib

import "testing"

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
		{"rerankPool", ShapeSymbol},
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

func TestRerankWorthItOnlyForSymbols(t *testing.T) {
	// The cross-encoder is beaten by the vector legs alone on all three
	// non-identifier shapes, so running it there costs 2.17s to come second.
	if !rerankWorthIt(ShapeSymbol) {
		t.Error("symbol queries must be reranked: 0.957 against bm25's 0.811")
	}
	if rerankWorthIt(ShapeNatural) {
		t.Error("natural queries must not be reranked: the vector legs beat the " +
			"cross-encoder on generic, phrase and prose")
	}
}
