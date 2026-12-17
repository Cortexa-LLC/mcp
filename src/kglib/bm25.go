package kglib

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"sync"
	"unicode"
)

// BM25 (Okapi) full-text search over Kuzu's bundled FTS extension.
//
// This is an alternative to KeywordSearchFiltered, which matches with CONTAINS:
// substring matching, OR'd per token, every hit scored 1.0. That has no term
// weighting (a match on a rare word counts the same as one on "the"), no
// stemming ("replayed" does not find "replay"), and no ranking at all — the
// order is by updated_at, so relevance plays no part in which results survive
// the limit.
//
// BM25 supplies all three. It is not semantic: it will not connect "monorepos"
// to a section called "Problem Statement" the way an embedding does. It is the
// lexical leg done properly, and it needs no model, no network, and no new
// dependency — the extension ships inside go-kuzu.
const (
	// Table and index names must be literal expressions in a Kuzu CALL — they
	// cannot be parameterized (verified: "The table and index name must be
	// literal expressions"). So they are package constants and never reach the
	// query from a caller. The search *term* does parameterize, and that is the
	// only part that comes from user input.
	ftsEntityIndex      = "kg_entity_fts"
	ftsObservationIndex = "kg_obs_fts"

	// Porter stemming is what makes a query for "replayed" match "replay".
	// Without it BM25 is still weighted, but no better than CONTAINS at
	// morphology.
	ftsStemmer = "porter"
)

// Leg names, which become a result's MatchType so a surprising ranking can be
// traced to the leg that produced it.
const (
	legBM25     = "bm25"
	legContains = "contains"
	// Two vector legs, because entity-name vectors and observation-prose
	// vectors are separate populations: see projectIndex.
	legVectorName  = "vector-name"
	legVectorProse = "vector-prose"
	// One leg over both vector populations, score-merged rather than
	// rank-fused. Named distinctly so a result's MatchType says which of the
	// two vector orderings produced it.
	legVectorMerged = "vector"
)

// errNoFTSIndex means this database carries no full-text index, which is a
// recoverable condition rather than a failure: HybridSearch falls back to the
// summed ranking on it. A sentinel, so that fallback keys off the cause instead
// of matching the message.
var errNoFTSIndex = errors.New(
	"this database has no BM25 full-text index: run `kg index` to build one " +
		"(a read-only open cannot create it)")

// HasFTSIndexes reports whether both BM25 indexes exist in this database.
//
// Read-only opens never create them, so a search path has to be able to ask
// rather than assume: a missing index makes QUERY_FTS_INDEX fail the whole
// query with "Table Entity doesn't have an index with name ...".
func (s *Store) HasFTSIndexes() (bool, error) {
	found, err := s.ftsIndexNames()
	if err != nil {
		return false, err
	}
	return found[ftsEntityIndex] && found[ftsObservationIndex], nil
}

// ftsIndexNames returns the set of index names this database carries.
func (s *Store) ftsIndexNames() (map[string]bool, error) {
	result, err := s.Query(`CALL SHOW_INDEXES() RETURN *`)
	if err != nil {
		return nil, fmt.Errorf("list indexes: %w", err)
	}
	defer result.Close()

	found := map[string]bool{}
	for result.HasNext() {
		tuple, err := result.Next()
		if err != nil {
			return nil, fmt.Errorf("next index row: %w", err)
		}
		row, err := tuple.GetAsSlice()
		tuple.Close()
		if err != nil {
			return nil, fmt.Errorf("index row: %w", err)
		}
		// SHOW_INDEXES yields (table, name, type, properties, ...). Only the
		// name is needed, and it is column 1.
		if len(row) > 1 {
			found[stringOrEmpty(row[1])] = true
		}
	}
	return found, nil
}

// EnsureFTSIndexes creates the BM25 indexes if they are missing.
//
// Idempotent by checking first: CREATE_FTS_INDEX on an existing index is a hard
// error ("Index ... already exists in table Entity"), not a no-op, so this
// cannot simply be run unconditionally.
//
// Requires a read-write open. Kuzu maintains the index across COPY bulk loads
// as well as ordinary CREATEs (verified), so the indexer does not have to drop
// and rebuild it after loading — creating it once is enough.
func (s *Store) EnsureFTSIndexes() error {
	has, err := s.HasFTSIndexes()
	if err != nil {
		return err
	}
	// An optimization, not a guard: the per-index check below is what makes
	// this safe to re-run, and removing this early return changes nothing
	// observable (mutation-confirmed) — it only avoids a second catalog read on
	// the common path where both indexes already exist.
	if has {
		return nil
	}

	// Each is created independently: a database may carry one and not the
	// other if an earlier run failed part way. The set is read once rather
	// than per index — CREATE_FTS_INDEX on an existing one is a hard error, so
	// the check has to be right, not just cheap.
	existing, err := s.ftsIndexNames()
	if err != nil {
		return err
	}
	for _, idx := range []struct{ table, name, property string }{
		{"Entity", ftsEntityIndex, "name"},
		{"Observation", ftsObservationIndex, "content"},
	} {
		if existing[idx.name] {
			continue
		}
		// Literals only — see the comment on the constants above.
		stmt := fmt.Sprintf(
			`CALL CREATE_FTS_INDEX('%s', '%s', ['%s'], stemmer := '%s')`,
			idx.table, idx.name, idx.property, ftsStemmer)
		result, err := s.Query(stmt)
		if err != nil {
			return fmt.Errorf("create FTS index %s on %s: %w", idx.name, idx.table, err)
		}
		result.Close()
	}
	return nil
}

// hasSearchableTerm reports whether a query carries anything the FTS tokenizer
// can match on.
//
// A query of only punctuation is not rejected by QUERY_FTS_INDEX — it
// tokenizes to nothing and the call then behaves like match-all, so
// `kg search '***'` would return arbitrary rows ranked by nothing (verified).
// strings.Fields is not enough on its own: "***" is a field.
func hasSearchableTerm(query string) bool {
	for _, r := range query {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

// BM25Search runs the BM25 legs with no visibility filter.
func (s *Store) BM25Search(projectID, query string, limit int) ([]*SearchResult, error) {
	return s.BM25SearchFiltered(projectID, query, limit, SearchFilter{})
}

// BM25SearchFiltered ranks by BM25 over entity names and observation content.
//
// The filter is applied inside the Cypher, before the limit — the same reason
// KeywordSearchFiltered does: a caller-side skip runs after truncation, so
// asking for public results returns whatever share of the top N happened to be
// public, routinely none.
func (s *Store) BM25SearchFiltered(projectID, query string, limit int, filter SearchFilter) ([]*SearchResult, error) {
	limit, err := s.prepareLexicalSearch(query, limit)
	if err != nil {
		return nil, err
	}

	entities := map[string]*Entity{}
	order, err := s.bm25Order(projectID, query, limit, filter, entities)
	if err != nil {
		return nil, err
	}

	legs := []rrfLeg{{name: legBM25, ids: order}}
	return s.fuseAndAttach(legs, entities, projectID, limit)
}

// FusedSearch runs every lexical leg with no visibility filter.
func (s *Store) FusedSearch(projectID, query string, limit int) ([]*SearchResult, error) {
	return s.FusedSearchFiltered(projectID, query, limit, SearchFilter{})
}

// FusedSearchFiltered adds the substring leg beneath the BM25 ranking.
//
// The two lexical approaches are complementary rather than one superseding the
// other, which is why both are here. BM25 tokenizes, so it ranks prose well but
// cannot see inside a camelCase identifier: a query for "embed" finds
// batch_embed_worker, where the underscore splits, and misses PublicEmbedder
// entirely. CONTAINS finds both and ranks neither.
//
// So the substring leg contributes reach, not order: it is restricted to
// entities BM25 did not find, and sits at a rank below every BM25 result. That
// keeps BM25 in charge of everything it can tokenize while leaving identifiers
// findable. Letting the two legs overlap was tried and is wrong — see fuseRRF.
func (s *Store) FusedSearchFiltered(projectID, query string, limit int, filter SearchFilter) ([]*SearchResult, error) {
	limit, err := s.prepareLexicalSearch(query, limit)
	if err != nil {
		return nil, err
	}

	entities := map[string]*Entity{}
	legs, err := s.lexicalLegs(projectID, query, limit, filter, 0, entities)
	if err != nil {
		return nil, err
	}
	return s.fuseAndAttach(legs, entities, projectID, limit)
}

// lexicalLegs builds the BM25 ranking and the substring tier that sits beneath
// it, recording every entity either found.
//
// Shared by FusedSearchFiltered and by the fused HybridSearch path rather than
// written out in both. It was written out in both, and a mutation of the
// substring tier's rank went uncaught in the HybridSearch copy while the test
// covering the other one passed — two call sites meant two behaviours, one of
// them untested. A zero weight is neutral; see rrfLeg.
func (s *Store) lexicalLegs(projectID, query string, limit int, filter SearchFilter, weight float64, entities map[string]*Entity) ([]rrfLeg, error) {
	order, err := s.bm25Order(projectID, query, limit, filter, entities)
	if err != nil {
		return nil, err
	}
	missed, err := s.containsOnlyLeg(projectID, query, limit, filter, order, entities)
	if err != nil {
		return nil, err
	}
	return []rrfLeg{
		{name: legBM25, ids: order, weight: weight},
		// Strictly below every BM25 rank, which run 1..limit: the substring
		// leg contributes reach, not order.
		{name: legContains, ids: missed, uniformRank: limit + 1, weight: weight},
	}, nil
}

// prepareLexicalSearch validates a query and returns the effective limit.
func (s *Store) prepareLexicalSearch(query string, limit int) (int, error) {
	if query == "" {
		return 0, fmt.Errorf("query cannot be empty")
	}
	if !hasSearchableTerm(query) {
		return 0, fmt.Errorf("query contains no searchable terms")
	}
	if limit <= 0 {
		limit = 20
	}

	has, err := s.HasFTSIndexes()
	if err != nil {
		return 0, err
	}
	if !has {
		return 0, errNoFTSIndex
	}

	return limit, nil
}

// bm25Hit is one row from one FTS index: an entity and its Okapi score.
type bm25Hit struct {
	id    string
	score float64
}

// bm25Order runs both FTS legs and returns their entities in merged BM25 rank
// order, best first.
//
// `limit` rows per leg is provably enough, because the merge below keeps the
// LARGER of an entity's two scores: anything in the global top-N is already in
// some leg's top-N. If X's merged score came from leg A, every item ahead of X
// in A has a higher score in A and so a merged score at least that high,
// meaning it is ahead of X globally too. Fewer than `limit` items can therefore
// precede X in A without pushing X out of the global top-N.
func (s *Store) bm25Order(projectID, query string, limit int, filter SearchFilter, entities map[string]*Entity) ([]string, error) {
	// Only when the column exists: a database written before it does not carry
	// the property, and Kuzu rejects the whole query for a missing one.
	visibilityClause := ""
	if filter.PublicOnly && s.hasVisibility {
		visibilityClause = fmt.Sprintf(
			" AND (e.visibility IS NULL OR e.visibility <> '%s')", VisibilityPrivate)
	}

	params := map[string]any{"q": query, "project_id": projectID}

	nameQuery := fmt.Sprintf(`
		CALL QUERY_FTS_INDEX('Entity', '%s', $q)
		WITH node AS e, score
		WHERE e.project_id = $project_id%s
		RETURN `+s.entityColumns()+`, score
		ORDER BY score DESC, e.id
		LIMIT %d
	`, ftsEntityIndex, visibilityClause, limit)
	nameHits, err := s.collectBM25(nameQuery, params, entities)
	if err != nil {
		return nil, fmt.Errorf("bm25 name search: %w", err)
	}

	// Observation content, attributed to the parent entity.
	//
	// Observation has no project_id column (verified: "Cannot find property
	// project_id for o"), so the scope comes from the parent entity across
	// HAS_OBSERVATION — the same route GetTopObservations takes.
	//
	// The aggregation is load-bearing, not tidiness. This index returns one row
	// per matching OBSERVATION, so without collapsing to one row per entity the
	// LIMIT counts observations: an entity with three matching notes consumes
	// the whole window and genuinely different entities never reach the merge.
	// Deduplicating in Go cannot fix that — it runs after the LIMIT has already
	// thrown the other entities away. max(score) is the same rule mergeBM25
	// applies across legs, pushed into the database where the limit can see it.
	obsQuery := fmt.Sprintf(`
		CALL QUERY_FTS_INDEX('Observation', '%s', $q)
		WITH node AS o, score
		MATCH (e:Entity)-[:HAS_OBSERVATION]->(o)
		WHERE e.project_id = $project_id%s
		WITH e, max(score) AS score
		RETURN `+s.entityColumns()+`, score
		ORDER BY score DESC, e.id
		LIMIT %d
	`, ftsObservationIndex, visibilityClause, limit)
	obsHits, err := s.collectBM25(obsQuery, params, entities)
	if err != nil {
		return nil, fmt.Errorf("bm25 observation search: %w", err)
	}

	return mergeBM25(nameHits, obsHits), nil
}

// mergeBM25 combines the FTS legs by keeping each entity's strongest score.
//
// Max, not the sum: summing lets an entity with several mediocre matching
// observations outrank one precise match, and the two indexes score over
// different corpora — short identifiers against long prose, so different
// average document lengths — which means their values are not on a common
// scale to begin with.
//
// Max, and not Reciprocal Rank Fusion either, which is the non-obvious part.
// Fusing these two legs by rank was measured and is worse: see fuseRRF's note
// on why discarding the scores discards the IDF weighting that makes BM25 an
// improvement over CONTAINS at all.
func mergeBM25(legs ...[]bm25Hit) []string {
	best := map[string]float64{}
	for _, leg := range legs {
		for _, h := range leg {
			if cur, seen := best[h.id]; !seen || h.score > cur {
				best[h.id] = h.score
			}
		}
	}

	ids := make([]string, 0, len(best))
	for id := range best {
		ids = append(ids, id)
	}
	// A total order: ids came out of a map, and Go randomises map iteration, so
	// without the ID tiebreak an identical query against an unchanged database
	// truncates a differently-ordered slice on every run. Ties are routine —
	// the indexer stamps one timestamp per file, and equal-length documents
	// with the same matching term score identically.
	sort.Slice(ids, func(i, j int) bool {
		if best[ids[i]] != best[ids[j]] {
			return best[ids[i]] > best[ids[j]]
		}
		return ids[i] < ids[j]
	})
	return ids
}

// containsOnlyLeg returns the substring matches BM25 missed.
//
// Restricted to what BM25 did not find, deliberately. If an entity appeared in
// both legs its scores would add, and the substring leg's contribution
// (1/(k+limit+1)) is far larger than the gap between adjacent BM25 ranks
// (1/61 against 1/62), so overlap would reshuffle BM25's ordering according to
// which results happen to contain the query as a substring. Excluding the
// overlap also makes every entity's score a single placement, which is what
// restores the per-leg `limit` proof in bm25Order.
func (s *Store) containsOnlyLeg(projectID, query string, limit int, filter SearchFilter, bm25Found []string, entities map[string]*Entity) ([]string, error) {
	results, err := s.KeywordSearchFiltered(projectID, query, limit, filter)
	if err != nil {
		return nil, fmt.Errorf("contains search: %w", err)
	}

	found := make(map[string]bool, len(bm25Found))
	for _, id := range bm25Found {
		found[id] = true
	}

	ids := make([]string, 0, len(results))
	for _, r := range results {
		if r.Entity == nil || found[r.Entity.ID] {
			continue
		}
		if _, known := entities[r.Entity.ID]; !known {
			entities[r.Entity.ID] = r.Entity
		}
		ids = append(ids, r.Entity.ID)
	}
	return ids, nil
}

// fuseAndAttach scores the legs, truncates, fills in observations, and — when
// a reranker is configured — re-scores the page from the text.
//
// Observations are fetched after truncation rather than before: only the rows
// being returned need them.
func (s *Store) fuseAndAttach(legs []rrfLeg, entities map[string]*Entity, projectID string, limit int) ([]*SearchResult, error) {
	return s.fuseAttachAndRerank(legs, entities, projectID, "", SearchConfig{Limit: limit})
}

// fuseAttachAndRerank is fuseAndAttach with the query text and config a
// reranker needs.
//
// The order of the stages is the whole design. Observations are attached
// BEFORE reranking, because the prose is what a cross-encoder reads and
// judging bare entity names against the query is the one thing it adds nothing
// to. The page is truncated AFTER reranking, because a reranker's entire value
// is promoting a candidate from below the page into it — truncating first
// would leave it reordering rows the user was already going to see.
//
// So the fetch widens to the rerank pool and narrows again — but only the
// SCORING is bounded by the pool, never the page: the reranked head and the
// tail below it are both kept, and the page is cut to the limit afterwards.
// The tail is then placed on the head's scale by rank, so one page never
// carries two incomparable kinds of Score.
// With no reranker configured it collapses to exactly the old behaviour:
// pool == limit, one truncation, no model call.
func (s *Store) fuseAttachAndRerank(
	legs []rrfLeg,
	entities map[string]*Entity,
	projectID, query string,
	config SearchConfig,
) ([]*SearchResult, error) {
	limit := config.Limit
	if limit <= 0 {
		limit = DefaultSearchConfig().Limit
	}

	results := fuseRRF(legs, entities)
	if len(results) == 0 {
		return []*SearchResult{}, nil
	}

	// Two different quantities, deliberately kept apart. `pool` is the
	// forward-pass budget — how many candidates can afford a model pass, capped
	// at rerankPoolMax. `limit` is the page. Keeping only `pool` conflated them
	// and silently truncated the page to the cap, so a caller asking for 200
	// results with a reranker configured got 100. Keep the deeper of the two;
	// observations are then attached to everything kept, because the page needs
	// them whether or not its rows were reranked. For every request where
	// limit <= pool — which is all of them below the cap — this is unchanged.
	pool := limit
	if config.Reranker != nil {
		pool = config.rerankPool(limit)
	}
	keep := limit
	if pool > keep {
		keep = pool
	}
	if len(results) > keep {
		results = results[:keep]
	}

	ids := make([]string, 0, len(results))
	for _, r := range results {
		ids = append(ids, r.Entity.ID)
	}
	obsMap, err := s.batchGetObservations(ids, projectID, 3)
	if err != nil {
		// Degrade gracefully — empty observations rather than failing the
		// search, as the keyword path does. Reported for the same reason the
		// reranker fallback below is: results that silently arrive with no
		// prose look like entities that have none.
		log.Printf("search (project %s): fetching observations failed: %v; "+
			"returning results without them", projectID, err)
		obsMap = map[string][]*Observation{}
	}

	for _, r := range results {
		obs := obsMap[r.Entity.ID]
		if obs == nil {
			obs = []*Observation{}
		}
		r.Observations = obs
	}

	if config.Reranker != nil {
		ctx := config.Context
		if ctx == nil {
			ctx = context.Background()
		}
		// Only the head gets a forward pass — that is what rerankPoolMax
		// bounds. The tail keeps its fused ORDER and sits below the reranked
		// head, which is the standard rerank-top-K shape: a candidate that
		// could not afford a model pass cannot be promoted above one that
		// could, but it must still be available to fill the page. Its scores
		// are then rewritten onto the head's scale below; only the order
		// survives the split.
		head, tail := results, []*SearchResult(nil)
		if len(results) > pool {
			head, tail = results[:pool], results[pool:]
		}
		reranked, scored, rerankErr := rerank(ctx, config.Reranker, query, head)
		if rerankErr != nil {
			// The fused order is a real ranking. Failing the search because an
			// optional model was unreachable would be worse than returning it,
			// for the same reason a missing full-text index falls back rather
			// than erroring — but it is reported once rather than swallowed, so
			// a reranker that is configured and silently never running cannot
			// look like one that is working.
			log.Printf("search (project %s): %v; returning the fused order", projectID, rerankErr)
		}
		if scored {
			// One page, one scale. The head now carries cross-encoder logits
			// and the tail still carries fused RRF sums, which are not
			// comparable and can even invert — a negative logit sits below a
			// positive RRF sum. Gated on `scored` rather than on rerankErr
			// because the no-op paths return no error and no scores, and there
			// the two halves are both still on the fused scale, which is
			// already consistent.
			rescoreTail(reranked, tail)
		}
		// Built fresh rather than append(reranked, tail...): head and tail
		// alias one backing array, so appending into head's spare capacity
		// would write over the tail it is copying from. rerank returns its
		// input unchanged on the error path, which makes `reranked` literally
		// be `head` exactly when that aliasing bites.
		merged := make([]*SearchResult, 0, len(reranked)+len(tail))
		merged = append(merged, reranked...)
		merged = append(merged, tail...)
		results = merged
		if len(results) > limit {
			results = results[:limit]
		}
	}

	return results, nil
}

// collectBM25 runs one FTS leg and returns its hits in rank order,
// deduplicated.
//
// The per-leg dedup below is a guard, not a working part: both queries now
// return one row per entity — the name index inherently, the observation index
// because of its max(score) aggregation — so no mutation of it changes
// observable behaviour and no test pins it (mutation-confirmed). It is kept
// because its absence was a real bug for the observation leg, and the
// aggregation that made it redundant is one WITH clause away from being
// removed by someone rewriting that query.
//
// Were it ever load-bearing again, the set must stay per leg: `entities` is the
// registry shared by every leg, so deduplicating against that instead would
// drop an entity from this leg merely because an earlier leg had seen it, and
// the merge would never see the second score at all.
func (s *Store) collectBM25(query string, params map[string]any, entities map[string]*Entity) ([]bm25Hit, error) {
	result, err := s.QueryParams(query, params)
	if err != nil {
		return nil, fmt.Errorf("execute: %w", err)
	}
	defer result.Close()

	var hits []bm25Hit
	inThisLeg := map[string]bool{}
	for result.HasNext() {
		tuple, err := result.Next()
		if err != nil {
			return nil, fmt.Errorf("next row: %w", err)
		}
		row, err := tuple.GetAsSlice()
		tuple.Close()
		if err != nil {
			return nil, fmt.Errorf("row: %w", err)
		}
		if len(row) < 2 {
			continue
		}

		// score is appended after entityColumns, whose width varies with what
		// the database actually has — so it is read from the end, and the
		// entity is decoded from everything before it. hnsw_index.go indexes
		// from the end for the same reason.
		score := floatOrZero(row[len(row)-1])
		entity := entityFromRow(row[:len(row)-1])

		if inThisLeg[entity.ID] {
			continue
		}
		inThisLeg[entity.ID] = true
		if _, known := entities[entity.ID]; !known {
			entities[entity.ID] = entity
		}
		hits = append(hits, bm25Hit{id: entity.ID, score: score})
	}
	return hits, nil
}

// unexpectedScoreType reports a score cell of an unhandled type once per
// process.
//
// floatOrZero runs once per result row, so an unconditional log line would
// turn a driver change into one message per hit of every query — thousands of
// identical lines, which is its own kind of silence. One line names the type
// and the problem; the rest add nothing.
var unexpectedScoreType sync.Once

// floatOrZero reads a BM25 score cell. Kuzu returns DOUBLE for score, but a
// driver change to float32 should not silently zero every score, which is what
// a bare type assertion would do.
//
// Any other type still degrades to zero — the fused ranking survives it,
// falling back to the ID tiebreak — but it says so, because a BM25 leg scoring
// every row zero looks exactly like a BM25 leg that found nothing.
func floatOrZero(v any) float64 {
	switch f := v.(type) {
	case float64:
		return f
	case float32:
		return float64(f)
	default:
		unexpectedScoreType.Do(func() {
			log.Printf("bm25: score cell has unexpected type %T; scoring every "+
				"row 0, so ranking falls back to the id tiebreak", v)
		})
		return 0
	}
}
