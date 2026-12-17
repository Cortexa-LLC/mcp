package kglib

import (
	"math"
	"sort"
)

// Ranking quality against relevance judgements.
//
// Everything else in this package measures what a ranking COSTS or how far two
// rankings differ. Neither answers the only question that justifies paying for
// a reranker: does the ranking get better. That needs labels, and labels are
// the one input the code cannot produce for itself.
//
// Two metrics, because they answer different questions and disagree usefully:
//
//   - Recall@k asks whether the right entities are on the page at all. It is
//     the question a reranker CANNOT improve: reranking reorders a candidate
//     pool, so an entity the retrieval legs never fetched stays missing. A
//     reranker that raises recall@k is measuring a wider pool, not a better
//     model.
//   - nDCG@k asks whether they are near the top, and is graded, so promoting
//     the best match above a merely-adequate one scores higher than swapping
//     two equally-good ones. That IS the thing a reranker can move, which is
//     why it is the headline number rather than recall.
//
// THE LIMIT THAT HAS TO BE STATED WHEREVER THESE NUMBERS ARE: both are computed
// over the JUDGED set, not the corpus. An unjudged entity counts as irrelevant
// whether or not it is, so recall@k is "recall over the entities someone
// labelled" and is biased upward for the rankings whose results were looked at
// while labelling. The honest use is comparing variants on ONE judgement file,
// never quoting an absolute as though it described the repository.

// relevantGrade is the lowest grade that counts as relevant for recall.
//
// Grades run 0..3 and 1 means "related, would not be wrong to return". Recall
// asks whether the page holds anything useful, so the threshold is the lowest
// non-zero grade; nDCG is what distinguishes a 1 from a 3.
const relevantGrade = 1

// RecallAtK reports the share of judged-relevant IDs that appear in the top k.
//
// Returns 0 and false when the query has nothing judged relevant: a query with
// no positive grades has no recall to report, and averaging a 0 for it would
// quietly drag every variant's mean down by the same amount while looking like
// a measurement. The caller decides whether to skip or to count it, and
// search-eval reports the skipped count rather than hiding it.
func RecallAtK(ranked []string, grades map[string]int, k int) (float64, bool) {
	total := 0
	for _, g := range grades {
		if g >= relevantGrade {
			total++
		}
	}
	if total == 0 {
		return 0, false
	}

	found := 0
	for i, id := range ranked {
		if i >= k {
			break
		}
		if grades[id] >= relevantGrade {
			found++
		}
	}
	return float64(found) / float64(total), true
}

// NDCGAtK reports discounted cumulative gain at k over the ideal ordering.
//
// Gain is 2^grade - 1 and the discount is log2(rank+2), the convention every
// published retrieval number uses, so a 3 is worth 7 and a 1 is worth 1 — the
// gap between "the answer" and "related" is deliberately wide, because a
// reranker that merely reshuffles related rows has not earned a forward pass.
//
// The ideal DCG comes from the judgement file's own grades, so a query whose
// best judged entity is a 2 can still score 1.0 by putting that 2 first. The
// alternative — an ideal that assumes a 3 exists — would make a query's ceiling
// depend on how generously it happened to be labelled.
//
// Returns false on the same no-positive-grades condition as RecallAtK, for the
// same reason.
func NDCGAtK(ranked []string, grades map[string]int, k int) (float64, bool) {
	ideal := make([]int, 0, len(grades))
	for _, g := range grades {
		if g >= relevantGrade {
			ideal = append(ideal, g)
		}
	}
	if len(ideal) == 0 {
		return 0, false
	}
	sort.Sort(sort.Reverse(sort.IntSlice(ideal)))

	idcg := 0.0
	for i, g := range ideal {
		if i >= k {
			break
		}
		idcg += gain(g) / discount(i)
	}
	if idcg == 0 {
		return 0, false
	}

	dcg := 0.0
	for i, id := range ranked {
		if i >= k {
			break
		}
		if g, ok := grades[id]; ok && g >= relevantGrade {
			dcg += gain(g) / discount(i)
		}
	}
	return dcg / idcg, true
}

// gain is the relevance weight of one grade: 2^g - 1.
func gain(grade int) float64 {
	if grade <= 0 {
		return 0
	}
	return math.Exp2(float64(grade)) - 1
}

// discount is the positional penalty at a zero-based rank: log2(rank+2), so the
// first position divides by 1 rather than by 0.
func discount(rank int) float64 {
	return math.Log2(float64(rank) + 2)
}
