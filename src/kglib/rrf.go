package kglib

import (
	"sort"
	"strings"
	"time"
)

// Reciprocal Rank Fusion merges several ranked result lists without requiring
// their scores to be comparable.
//
//	score(e) = Σ_legs 1 / (rrfK + rank_leg(e))
//
// Why this exists: the lexical legs are different retrieval paradigms. BM25
// produces a graded relevance order; CONTAINS produces a set with no usable
// order at all. There is no scale on which their outputs can be added, but
// their rank orders are comparable by construction, which is what RRF needs.
//
// Where it must NOT be used, because this was measured rather than reasoned
// about: fusing the two BM25 legs — names and observation content — by rank is
// worse than keeping the stronger score, and not marginally. RRF reads only
// ranks, so it throws away the Okapi scores, and the scores are where the IDF
// weighting lives. IDF is the entire reason BM25 beats CONTAINS here: it is
// what knows that "knowledge" is near-worthless in a corpus where most files
// live under internal/knowledge/. Discard it and an entity ranked first for a
// worthless term scores exactly what one ranked first for a rare term scores —
// then the cross-leg agreement bonus doubles it, because a common word tends to
// appear in both a name and its prose. Measured on the real graph, a query for
// "wiping hand-written knowledge" went from returning the two notes that
// document the wipe hazard to returning generic "Personal Knowledge Store"
// documentation, and "journal replay" demoted journal_replay.go below a topic.
// mergeBM25 keeps the max for that reason.
//
// So: max-merge within a paradigm, where the scores mean the same thing and
// carry information; RRF across paradigms, where they do not.
//
// Two things are deliberately NOT folded into the fused score, both because
// they would decide the order outright rather than adjust it:
//
//   - Recency. HybridSearch adds RecencyWeight*recency, up to 0.1. A three-leg
//     fused score peaks at 3/(60+1) ≈ 0.049, so a recency term twice that size
//     would rank by age and use relevance as the tiebreak.
//   - The visibility penalty. defaultVisibilityPenalty is 0.15 — three times
//     that same maximum — so every private entity would sort below every public
//     one no matter how much better it matched. Visibility is applied in rank
//     space instead; see rrfVisibilityOffset.
const (
	// rrfK is the conventional smoothing constant from the original RRF paper.
	// It damps the gap between adjacent ranks: with k=60 a rank-1 hit scores
	// 1/61 and a rank-5 hit 1/65, a 6% difference, so fusion favours agreement
	// across legs over a strong placement in any one of them. That is the
	// intended behaviour here — the legs disagree about what "strong" means.
	rrfK = 60.0

	// rrfVisibilityOffset demotes unexported symbols by treating them as though
	// they placed this many positions lower in every leg that found them.
	//
	// Stated exactly, because a penalty whose effect nobody can predict is how
	// the float version went wrong: at offset 2 a private entity ranked 1 is
	// beaten by a public entity ranked 1 or 2, ties one ranked 3, and beats one
	// ranked 4 or worse. Unlike subtracting a constant from the score, this does
	// not depend on how the scores happen to be distributed.
	rrfVisibilityOffset = 2
)

// rrfLeg is one retrieval leg's contribution to a fusion.
type rrfLeg struct {
	// name labels the leg in the fused result's MatchType, so a surprising
	// ranking can be traced to the leg that produced it.
	name string

	// weight scales this leg's contribution. Zero means 1.0, so an unset
	// weight is plain unweighted RRF.
	//
	// Equal weights are the only setting with anything behind them, which is
	// to say no evidence against. There is no measured basis for preferring
	// any other ratio, and inventing one would be the third unjustified
	// constant on this path — so the knob exists, defaults to neutral, and
	// `kg search-compare` is how a different value would be justified.
	weight float64

	// ids are entity IDs. When uniformRank is 0 they are a ranking, best
	// first, and must already be deduplicated — a repeated ID would be scored
	// twice at two different ranks.
	ids []string

	// uniformRank, when non-zero, says this leg has no meaningful internal
	// order: every member is scored at this one rank.
	//
	// The CONTAINS leg is such a leg, and not by choice. KeywordSearchFiltered
	// orders by updated_at DESC so that recency decides which rows survive the
	// LIMIT — but it scores every row exactly 1.0, so rankResults then re-sorts
	// the survivors into (visibility, entity ID) order. What comes back is
	// alphabetical, and scoring it positionally would encode alphabetical order
	// as relevance. A set is what it actually is, so a set is what it
	// contributes.
	uniformRank int
}

// fuseRRF scores entities by Reciprocal Rank Fusion and returns them ordered.
//
// entities supplies the Entity for every ID any leg mentions; an ID with no
// entity is skipped rather than returned with a nil Entity, since every
// consumer dereferences it. Legs are independent: an entity found by one leg
// and missed by the others is still returned, which is the point — it is how a
// camelCase identifier that BM25 cannot tokenize survives at all.
func fuseRRF(legs []rrfLeg, entities map[string]*Entity) []*SearchResult {
	scores := make(map[string]float64, len(entities))
	matchedBy := make(map[string][]string, len(entities))

	for _, leg := range legs {
		// One placement per ID per leg. A leg that repeats a row would
		// otherwise be scored twice, at two different ranks, manufacturing the
		// cross-leg agreement signal that is the whole output of RRF — from a
		// single leg agreeing with itself. The first occurrence is kept because
		// it is the leg's own best placement for that row.
		//
		// Scoped to the leg, not to the fusion: an ID found by several legs
		// must still accumulate, since that agreement is the signal.
		placed := make(map[string]bool, len(leg.ids))

		for i, id := range leg.ids {
			entity, ok := entities[id]
			if !ok || entity == nil {
				continue
			}
			if placed[id] {
				continue
			}
			placed[id] = true

			rank := leg.uniformRank
			if rank == 0 {
				rank = i + 1
			}
			if entity.Visibility == VisibilityPrivate {
				rank += rrfVisibilityOffset
			}

			weight := leg.weight
			if weight == 0 {
				weight = 1.0
			}
			scores[id] += weight / (rrfK + float64(rank))
			matchedBy[id] = append(matchedBy[id], leg.name)
		}
	}

	results := make([]*SearchResult, 0, len(scores))
	for id, score := range scores {
		results = append(results, &SearchResult{
			Entity:    entities[id],
			Score:     score,
			MatchType: strings.Join(matchedBy[id], "+"),
		})
	}

	// A total order, not a stable sort: results are built out of a map and Go
	// randomises map iteration, so "stable" would only preserve randomness and
	// the limit would then truncate a differently-ordered slice on every run.
	// Ties are routine here — two entities at the same rank in the same set of
	// legs score bit-identically, which is exactly what a uniform-rank leg
	// produces in bulk.
	//
	// Recency breaks those ties, and only those ties. It used to be additive —
	// HybridSearch added RecencyWeight*recency, up to 0.1 — which cannot work
	// against fused scores that peak near 0.05: age would decide the order and
	// relevance would become the tiebreak. As a tiebreak it keeps the useful
	// half of the old behaviour, that the newer of two equally relevant results
	// comes first, and it needs no reference instant, so it stays deterministic
	// without one being pinned.
	sort.Slice(results, func(i, j int) bool {
		if results[i].Score != results[j].Score {
			return results[i].Score > results[j].Score
		}
		ui, uj := updatedAtOf(results[i]), updatedAtOf(results[j])
		if !ui.Equal(uj) {
			return ui.After(uj)
		}
		return entityIDOf(results[i]) < entityIDOf(results[j])
	})

	return results
}

// updatedAtOf reads a result's timestamp for the recency tiebreak, tolerating a
// nil Entity the way entityIDOf does.
func updatedAtOf(r *SearchResult) time.Time {
	if r.Entity == nil {
		return time.Time{}
	}
	return r.Entity.UpdatedAt
}

// RankedList is one source's results in rank order, best first.
type RankedList struct {
	// Name identifies the source in the fused result's MatchType.
	Name string

	// Results are that source's own ranking. Only the order is read: the
	// scores are not, and must not be, because two separately-indexed
	// databases do not produce comparable ones.
	Results []*SearchResult
}

// FuseRankedLists merges results from several independently-ranked sources by
// Reciprocal Rank Fusion, returning at most limit of them.
//
// This is the exported form of the fusion, for callers outside this package
// that hold result lists from separate databases — `kg search --all`, which
// searches every scope independently. Such a caller cannot add the scores
// together: each scope has its own full-text index and its own corpus
// statistics, so an identical score from two scopes means two different things.
// Adding them is what --all did, which rewarded an entity for appearing in
// several scopes with an amount that depended on which ranking each scope
// happened to be using.
//
// An entity several sources return keeps the FIRST source's copy, so callers
// should pass their highest-priority source first. Observations travel with
// that copy rather than being refetched, since this package cannot know which
// database to refetch them from.
//
// A limit of zero or less means no limit: every fused result is returned. That
// is this codebase's convention for a limit, and it is the useful reading here
// — a caller that wants nothing does not call a fusion.
func FuseRankedLists(lists []RankedList, limit int) []*SearchResult {
	entities := map[string]*Entity{}
	originals := map[string]*SearchResult{}
	legs := make([]rrfLeg, 0, len(lists))

	for _, list := range lists {
		ids := make([]string, 0, len(list.Results))
		seen := make(map[string]bool, len(list.Results))
		for _, r := range list.Results {
			if r == nil || r.Entity == nil {
				continue
			}
			id := r.Entity.ID
			if _, known := originals[id]; !known {
				originals[id] = r
				entities[id] = r.Entity
			}
			// One placement per source, so a source that repeats a row cannot
			// manufacture the cross-source agreement signal.
			if seen[id] {
				continue
			}
			seen[id] = true
			ids = append(ids, id)
		}
		legs = append(legs, rrfLeg{name: list.Name, ids: ids})
	}

	fused := fuseRRF(legs, entities)
	for _, r := range fused {
		if original, ok := originals[r.Entity.ID]; ok {
			r.Observations = original.Observations
		}
	}
	if limit > 0 && len(fused) > limit {
		fused = fused[:limit]
	}
	return fused
}

// reachOnly strips from the SUBORDINATE legs every entity a dominant leg
// already ranked, so the subordinate ones contribute reach without reordering
// the winner's page.
//
// This is what "reach, not order" always meant, and what the weight alone could
// not deliver. RRF sums across legs, so an entity present in both a dominant and
// a subordinate leg collected both terms. One subordinate leg contributes
// 1/(rrfK+uniformRank) = 1/81 = 0.0123 against a dominant leg whose entire
// twenty ranks span 8/61 - 8/80 = 0.0311 -- 40% of the whole spread, enough to
// promote an entity past seven better matches, or fifteen when two subordinate
// legs agree. The weight ratio bounds DISPLACEMENT by a subordinate-only entity
// and says nothing about AGREEMENT, which is the axis that was moving.
//
// Removing the id rather than zeroing the weight is the point: a weight of zero
// would take the leg's reach with it, and reach is the whole case for keeping
// the losing leg at all. An entity only the subordinate leg can see still
// reaches the page, beneath everything the dominant leg found. An entity both
// found keeps exactly its dominant rank.
//
// Applied only under ShapeRouting. Equal-weight fusion has no dominant leg, so
// there is nothing to protect and agreement across legs is the ranking's
// intended signal there -- see TestFusedSearchPrefersAgreementAcrossPopulations,
// which pins that and must keep passing.
func reachOnly(legs []rrfLeg, dominantWeight float64) {
	ranked := make(map[string]struct{})
	for _, leg := range legs {
		if leg.weight != dominantWeight {
			continue
		}
		for _, id := range leg.ids {
			ranked[id] = struct{}{}
		}
	}
	if len(ranked) == 0 {
		return
	}

	for i := range legs {
		if legs[i].weight == dominantWeight {
			continue
		}
		// A fresh slice rather than a filter in place: these id lists are built
		// by the leg constructors and must not be mutated underneath them.
		kept := make([]string, 0, len(legs[i].ids))
		for _, id := range legs[i].ids {
			if _, dup := ranked[id]; !dup {
				kept = append(kept, id)
			}
		}
		legs[i].ids = kept
	}
}
