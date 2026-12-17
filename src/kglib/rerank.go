package kglib

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// Reranker re-scores a candidate list against the query by reading the
// documents, rather than by comparing precomputed vectors.
//
// This is a cross-encoder's job and it is a different operation from the ones
// already in the ranking. BM25 scores term overlap. A bi-encoder embeds the
// query and the document independently and compares the two points, so each
// side is compressed to a fixed vector with no knowledge of the other. A
// cross-encoder sees the pair together and can answer the question the other
// two cannot: does THIS text answer THIS query. The pool is scored in one
// batched forward pass, but that pass costs time linear in the pool, which is
// why it reranks a short list instead of searching.
//
// It also solves, directly, the problem the vector-population split works
// around: scores from a cross-encoder are comparable across candidates by
// construction, because one model produced all of them from the same input
// pair shape. An entity reached by its name and one reached by a paragraph of
// prose come back on one scale.
//
// Scores must be returned in the same order as the documents, one per
// document, and are only required to be comparable among themselves — no
// particular range is assumed.
type Reranker interface {
	Rerank(ctx context.Context, query string, documents []string) ([]float64, error)
	// Model identifies what produced the scores, for provenance and for error
	// messages that have to name a model.
	Model() string
}

// rerankPoolDefault is how many fused candidates are reranked when the caller
// does not say.
//
// It is a multiple of the requested limit, not a constant: reranking fewer
// than the page size would leave the tail unranked, and the value of a
// reranker is entirely in the candidates it promotes from BELOW the page into
// it. Five is a starting point, not a measured optimum — the cost is linear in
// this number and the benefit is not, so it is a knob (RerankPool) rather than
// a constant, and it is deliberately not tuned here against a corpus of one.
const rerankPoolDefault = 5

// rerankPoolMax caps how many candidates get scored, however large the limit
// is. The cost is linear in the pool — the whole pool is one batched forward
// pass, but its per-candidate time is flat at ~20ms from a pool of 1 to this
// cap (BenchmarkRerankPool) — so a caller asking for 200 results should not
// silently buy 1000 candidates' worth of scoring.
//
// It does NOT bound how many results come back. The page size is the caller's
// limit; this is only the budget for scoring it. Conflating the two meant a
// caller asking for 200 results with a reranker configured got 100.
const rerankPoolMax = 100

// fetchDepth is how deep each search leg should fetch.
//
// It is at least the rerank pool, not just the page, and that distinction is
// the difference between the feature working and the feature being inert. A
// reranker can only promote a candidate it is given; the legs decide which
// candidates exist. With the legs fetching at page depth, asking BM25 for 1 hit
// and then "reranking a pool of 5" reranks the 1 hit that exists — measured
// while building this: a 5-entity fixture produced 2 candidates for a pool of
// 5, and the answer was never among them.
//
// With no reranker this is the page, so nothing is over-fetched.
func (c SearchConfig) fetchDepth(limit int) int {
	if c.Reranker == nil {
		return limit
	}
	// The pool is the forward-pass budget, capped at rerankPoolMax. That cap
	// is a cost bound, not a page size: fetching only the pool meant a caller
	// asking for 200 results with a reranker configured got 100, silently.
	// Fetch the deeper of the two — the page still needs filling whether or
	// not every candidate in it can afford a model pass.
	depth := c.rerankPool(limit)
	if limit > depth {
		depth = limit
	}
	return depth
}

// rerankPool is how many candidates to rerank for a given request.
func (c SearchConfig) rerankPool(limit int) int {
	pool := c.RerankPool
	if pool <= 0 {
		pool = limit * rerankPoolDefault
	}
	if pool < limit {
		// A pool smaller than the page cannot fill it, and silently returning
		// fewer results than were asked for is worse than ignoring the knob.
		pool = limit
	}
	if pool > rerankPoolMax {
		pool = rerankPoolMax
	}
	return pool
}

// rerankDocument is the text a reranker is asked to judge for one result.
//
// The entity's name alone is what its own vector already captures — that is
// all entityEmbedText builds from — and judging a name against a query is
// precisely what a cross-encoder adds nothing to. The observations are the point: they hold the
// prose, and reading them is the whole reason to pay for a forward pass. They
// are attached before this runs for that reason.
//
// Observations are taken newest-first, as batchGetObservations returns them,
// and the whole document is bounded: a cross-encoder has a fixed context
// window (512 tokens for bge-reranker-v2-m3), and silently overflowing it
// truncates inside the model where nothing can report it. Bounding here means
// the truncation is ours, is applied to the least-recent material, and is
// visible in this function.
//
// The budget is filled greedily in recency order, and an observation that only
// partly fits contributes its prefix rather than being dropped. Both halves of
// that matter. Dropping it wastes the remaining budget; skipping it to fit a
// later, shorter one would reorder the material by size, so the model would
// read an old short note instead of today's long one. An early version
// `break`ed on the first observation that did not fit, which silently
// discarded every shorter observation behind it — found by a test asserting
// that a short observation behind a long one still lands.
func rerankDocument(r *SearchResult, maxBytes int) string {
	if r == nil || r.Entity == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(r.Entity.Type)
	b.WriteString(": ")
	// The name is written unconditionally, so it is the one part that can
	// overflow the budget on its own — hence the final cut below.
	b.WriteString(r.Entity.Name)

	for _, o := range r.Observations {
		if o == nil || o.Content == "" {
			continue
		}
		room := maxBytes - b.Len() - 1 // -1 for the separator
		if room <= 0 {
			break
		}
		b.WriteString("\n")
		if len(o.Content) <= room {
			b.WriteString(o.Content)
			continue
		}
		b.WriteString(truncateRunes(o.Content, room))
		break
	}

	out := b.String()
	if len(out) > maxBytes {
		// Cut on a rune boundary: a cross-encoder's tokenizer is fed this
		// string, and a half-written rune becomes a replacement character
		// inside the model's input.
		out = truncateRunes(out, maxBytes)
	}
	return out
}

// rerankMaxDocBytes bounds one reranked document. ~2000 bytes is about 512
// tokens of dense prose, which is the context window of the cross-encoders
// worth running locally; it is the same reasoning that sets the indexer's
// chunk size.
const rerankMaxDocBytes = 2000

// truncateRunes cuts s to at most n bytes without splitting a rune.
func truncateRunes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// utf8RuneStart reports whether b can begin a UTF-8 rune.
func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }

// rerank re-scores the fused candidates and returns them in the new order.
//
// A reranker failure is NOT fatal. The fused order is a real ranking, and
// returning it is better than failing a search because an optional model could
// not be reached — the same reasoning that makes a missing full-text index fall
// back rather than error. The error is returned alongside the results so the
// caller can report it once; callers that ignore it get the fused order.
//
// `scored` reports whether the returned Scores came from the model. It is not
// the negation of err: the no-op paths below return no error and no scores, so
// a caller deciding whether the list is on the model's scale cannot read that
// from err alone. rescoreTail needs exactly that distinction — anchoring a
// tail to a head that was never scored would move an already-consistent fused
// scale onto a scale that does not exist.
func rerank(
	ctx context.Context,
	reranker Reranker,
	query string,
	results []*SearchResult,
) ([]*SearchResult, bool, error) {
	if reranker == nil || query == "" || len(results) == 0 {
		// With no query text there is nothing for a cross-encoder to judge
		// against, and an empty page has nothing to judge.
		//
		// Deliberately NOT short-circuited at one result, though reranking one
		// candidate cannot reorder anything. A reranker replaces Score with its
		// own, which — unlike a fused rank — means something on its own as a
		// relevance estimate. Skipping the call for a single result would make
		// Score's meaning depend on how many results came back, and MatchType
		// would stop saying "rerank" exactly when a caller was looking at one
		// result closely. One forward pass is cheap next to the search.
		return results, false, nil
	}

	docs := make([]string, len(results))
	for i, r := range results {
		docs[i] = rerankDocument(r, rerankMaxDocBytes)
	}

	scores, err := reranker.Rerank(ctx, query, docs)
	if err != nil {
		return results, false, fmt.Errorf("rerank with %s: %w", reranker.Model(), err)
	}
	if len(scores) != len(docs) {
		// A score list of the wrong length cannot be matched to documents.
		// Guessing an alignment would silently attach one candidate's score to
		// another, which is indistinguishable from a working reranker that
		// ranks badly.
		return results, false, fmt.Errorf(
			"rerank with %s: got %d scores for %d documents",
			reranker.Model(), len(scores), len(docs))
	}

	reranked := make([]*SearchResult, len(results))
	copy(reranked, results)
	order := make(map[string]int, len(results))
	for i, r := range results {
		order[entityIDOf(r)] = i
	}
	sort.SliceStable(reranked, func(a, b int) bool {
		sa, sb := scores[order[entityIDOf(reranked[a])]], scores[order[entityIDOf(reranked[b])]]
		if sa != sb {
			return sa > sb
		}
		// Ties keep the fused order rather than falling to an arbitrary one:
		// SliceStable plus an index comparison, because the fused order is
		// itself meaningful and a tie carries no information to override it.
		return order[entityIDOf(reranked[a])] < order[entityIDOf(reranked[b])]
	})

	for _, r := range reranked {
		r.Score = scores[order[entityIDOf(r)]]
		if r.MatchType != "" {
			r.MatchType += "+rerank"
		} else {
			r.MatchType = "rerank"
		}
	}
	return reranked, true, nil
}

// rescoreTail puts the candidates below the rerank pool onto the head's scale,
// derived from their rank.
//
// Without this, one page carries two incompatible score scales. The head holds
// cross-encoder logits; the tail keeps the fused RRF sums it arrived with,
// which peak near 0.03. That is not merely untidy. Cross-encoder logits are
// routinely NEGATIVE for a weak match while an RRF sum is always positive, so
// a tail row can show a HIGHER Score than the head rows ranked above it — and
// Score is the field every consumer sees and the field this package itself
// sorts by elsewhere. Anyone re-sorting a returned page by Score would
// scramble it, with the worst candidates on top.
//
// The tail is anchored BELOW the head rather than the head being lowered onto
// the tail's scale, because rerank-top-K has already committed to that
// ordering: a candidate that could not afford a forward pass cannot be
// promoted above one that could. The score only agrees with an ordering the
// page already has. Lowering the head instead would discard the model's own
// estimate for every row that earned one, on every request — including the
// overwhelming majority where no tail exists at all.
//
// The shape is reciprocal rank, as the fusion above uses: the tail descends
// through the interval one gap below headMin, approaching but never reaching
// it. The magnitude of rerankTailGap carries no meaning and is not claimed to
// — what is load-bearing is only that it is positive and finite, which makes
// the whole page monotone non-increasing and every tail score strictly below
// every head score.
//
// A head that was never scored by the model is not an anchor, so callers must
// not call this unless rerank reported scored: on the failure and no-op paths
// head and tail are both still on the fused scale, which is already one scale
// and already monotone.
func rescoreTail(head, tail []*SearchResult) {
	if len(head) == 0 || len(tail) == 0 {
		return
	}
	// Computed over the head rather than read off its last element: that would
	// silently depend on the head still being sorted descending, which is true
	// today and is not this function's business to assume.
	headMin := head[0].Score
	for _, r := range head[1:] {
		if r.Score < headMin {
			headMin = r.Score
		}
	}
	for i, r := range tail {
		r.Score = headMin - rerankTailGap*(1-1/float64(i+2))
	}
}

// rerankTailGap is the interval below the reranked head that the unscored tail
// descends through. Its size is arbitrary; that it is positive and finite is
// not. See rescoreTail.
const rerankTailGap = 1.0
