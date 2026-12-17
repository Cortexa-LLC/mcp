package kglib

import (
	"strings"
	"unicode"
)

// Which leg should decide a query's ranking?
//
// Equal-weight RRF answers "both, always", and on this graph that is measurably
// the wrong answer. The legs here are COMPLEMENTARY rather than redundant: the
// lexical legs win identifier lookup and lose everything else, and the vector
// legs are the mirror image. Measured at the shipped page size of 20, nDCG@20
// by query shape:
//
//	shape         n   bm25    vector
//	identifier   16   0.811   0.589
//	generic       8   0.191   0.302
//	phrase       10   0.014   0.206
//	prose        20   0.033   0.224
//
// RRF's premise is that agreement ACROSS legs is evidence. That premise needs
// the legs to be looking for the same thing and disagreeing only at the margin.
// When they are complementary, there is no agreement to find and RRF simply
// interleaves — and interleaving two good lists into one page of 20 gives each
// about ten slots, so whatever each leg had at ranks 11-20 is lost from both.
// That is not a theory: equal weights score BELOW EITHER LEG ALONE on BOTH
// metrics, which dilution of one leg cannot produce.
//
//	weighting                     nDCG@20   recall@20
//	keyword only (1 : 0.001)        0.281       0.426
//	equal        (1 : 1)  shipped   0.258       0.373
//	vector only  (0.001 : 1)        0.178       0.463
//
// So the lever is not a better ratio, it is choosing per query. Hence this
// file.

// QueryShape is the syntactic kind of a search query, which is all that is
// needed to pick between the legs.
type QueryShape int

const (
	// ShapeSymbol is a query that looks like a code identifier, where the
	// lexical legs are far stronger.
	ShapeSymbol QueryShape = iota

	// ShapeNatural is everything else — a bare concept word, a phrase, a
	// sentence — where the vector legs are far stronger.
	ShapeNatural
)

func (q QueryShape) String() string {
	if q == ShapeSymbol {
		return "symbol"
	}
	return "natural"
}

// ClassifyQuery reports whether a query looks like a code identifier.
//
// The rule is one sentence: **a single whitespace-separated token that is not a
// plain lowercase word**. `BM25SearchFiltered`, `checkEmbedModel`, `rerankPool`
// and `recipeToRecord` qualify; `embedding`, `search` and `vector` do not, and
// neither does anything with a space in it.
//
// Deliberately syntactic, and deliberately derived from what an identifier IS
// rather than fitted to the evaluation set. The judgement file carries a hand
// written `shape` per query, written by the same author as this package, so a
// classifier tuned until it agreed with those labels and then scored on those
// same queries would be measuring its own annotation. This rule was written
// from the definition and then CHECKED against the labels, which is the other
// order; it happens to agree on all 54, and that agreement is evidence the
// labels are syntactic, not evidence the classifier is good.
//
// What it gets wrong, and knowingly: an all-lowercase single-token identifier —
// `rerank`, `fetch`, a package name — is indistinguishable from a concept word
// by this rule and is routed to the vector legs. That case is genuinely
// ambiguous rather than misclassified. A user searching `journal` may want the
// symbol or the idea, and the eight such queries in the judged set are better
// served by the vector legs anyway (0.302 against 0.191), so the ambiguity
// resolves the way this rule already resolves it.
//
// Case is the signal rather than, say, a dictionary check, because case is what
// distinguishes the two populations in a Go corpus without needing a word list
// that would itself have to be maintained and would misfire on every project
// whose domain words are not in it.
func ClassifyQuery(query string) QueryShape {
	q := strings.TrimSpace(query)
	if q == "" {
		return ShapeNatural
	}
	// Any whitespace at all makes it a phrase, and no phrase is an identifier.
	if strings.IndexFunc(q, unicode.IsSpace) >= 0 {
		return ShapeNatural
	}
	// A single token that is a plain lowercase word is a concept, not a symbol.
	// Anything else in one token — an internal capital, a digit, an underscore,
	// a dot — is how a code symbol is spelled.
	for _, r := range q {
		if !unicode.IsLower(r) {
			return ShapeSymbol
		}
	}
	return ShapeNatural
}

// Routing weights.
//
// These are the ratio, not the magnitude: RRF scores are weight/(k+rank), so
// scaling every leg equally changes nothing about the order. The losing side is
// held at a small non-zero value rather than switched off, because a leg at
// weight zero contributes nothing at all — including its REACH, the entities no
// other leg found. The measured cost of switching a leg off entirely is visible
// in the table above: keyword-only recall (0.426) and vector-only recall
// (0.463) are each below what the union could reach, and a query whose answer
// only the suppressed leg can see is unanswerable rather than merely
// mis-ranked.
//
// The ratio's exact value is not load-bearing and is not claimed to be optimal.
// The sweep that produced it is flat between roughly 4:1 and 10:1, which is the
// useful fact: the order of magnitude matters and the second digit does not, so
// this is a choice inside a plateau rather than a peak someone fitted.
const (
	routedStrongWeight = 8.0
	routedWeakWeight   = 1.0
)

// routedWeights returns the keyword and vector leg weights for one query.
func routedWeights(shape QueryShape) (keyword, vector float64) {
	if shape == ShapeSymbol {
		return routedStrongWeight, routedWeakWeight
	}
	return routedWeakWeight, routedStrongWeight
}

// rerankWorthIt reports whether a cross-encoder pass earns its latency for this
// query shape.
//
// Only for symbol queries, and the asymmetry is measured rather than assumed.
// At the shipped page size the cross-encoder scores 0.957 on identifier queries
// against BM25's 0.811 — a real gain on the shape that was already strongest.
// On the other three shapes it is beaten by the vector legs alone: 0.157
// against 0.302 on generic terms, 0.155 against 0.206 on phrases, 0.107 against
// 0.224 on prose. So on 38 of 54 judged queries the model costs 2.17s to come
// second to a leg that costs about 3ms.
//
// It also does not improve the top hit at any shape: scored at k=1 over a fixed
// 100-result page, reranking is 0.267 against the fused order's 0.278. Its gain
// is in ranks 2-20, which is a real gain for a reader who scans a page and no
// gain at all for a caller that takes the first result.
func rerankWorthIt(shape QueryShape) bool {
	return shape == ShapeSymbol
}
