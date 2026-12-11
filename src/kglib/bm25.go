package kglib

import (
	"fmt"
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

// BM25Search runs the lexical leg with BM25 ranking and no visibility filter.
func (s *Store) BM25Search(projectID, query string, limit int) ([]*SearchResult, error) {
	return s.BM25SearchFiltered(projectID, query, limit, SearchFilter{})
}

// BM25SearchFiltered runs BM25 over entity names and observation content,
// merges the two by entity, and ranks by score.
//
// The filter is applied inside the Cypher, before the limit — the same reason
// KeywordSearchFiltered does: a caller-side skip runs after truncation, so
// asking for public results returns whatever share of the top N happened to be
// public, routinely none.
func (s *Store) BM25SearchFiltered(projectID, query string, limit int, filter SearchFilter) ([]*SearchResult, error) {
	if query == "" {
		return nil, fmt.Errorf("query cannot be empty")
	}
	if !hasSearchableTerm(query) {
		return nil, fmt.Errorf("query contains no searchable terms")
	}
	if limit <= 0 {
		limit = 20
	}

	has, err := s.HasFTSIndexes()
	if err != nil {
		return nil, err
	}
	if !has {
		return nil, fmt.Errorf(
			"this database has no BM25 full-text index: run `kg index` to build one " +
				"(a read-only open cannot create it)")
	}

	// Only when the column exists: a database written before it does not carry
	// the property, and Kuzu rejects the whole query for a missing one.
	visibilityClause := ""
	if filter.PublicOnly && s.hasVisibility {
		visibilityClause = fmt.Sprintf(
			" AND (e.visibility IS NULL OR e.visibility <> '%s')", VisibilityPrivate)
	}

	params := map[string]any{"q": query, "project_id": projectID}

	// `limit` per leg is provably enough, and no more is taken.
	//
	// Because the merge keeps the LARGER of an entity's two scores, anything in
	// the global top-N is already in some leg's top-N: if X's merged score came
	// from leg A, every item ahead of X in A has a higher score in A and so a
	// merged score at least that high, meaning it is ahead of X globally too.
	// Fewer than `limit` items can therefore precede X in A without pushing X
	// out of the global top-N.
	//
	// Known gap, deliberately not papered over with an over-fetch factor:
	// rankResults applies the visibility penalty AFTER this truncation, so an
	// exported entity just outside the window cannot be promoted into it. A
	// wider window makes that less likely without fixing it, and no test here
	// could pin the right multiplier — the penalty is a flat 0.15 against BM25
	// scores that span an order of magnitude, so whether it reorders anything
	// is fixture-specific. The real fix is to apply visibility in the query,
	// the way KeywordSearchFiltered applies PublicOnly.
	legLimit := limit

	scores := map[string]float64{}
	entities := map[string]*Entity{}

	// Leg 1: entity names.
	nameQuery := fmt.Sprintf(`
		CALL QUERY_FTS_INDEX('Entity', '%s', $q)
		WITH node AS e, score
		WHERE e.project_id = $project_id%s
		RETURN `+s.entityColumns()+`, score
		ORDER BY score DESC, e.id
		LIMIT %d
	`, ftsEntityIndex, visibilityClause, legLimit)
	if err := s.collectBM25(nameQuery, params, scores, entities); err != nil {
		return nil, fmt.Errorf("bm25 name search: %w", err)
	}

	// Leg 2: observation content, attributed to the parent entity.
	//
	// Observation has no project_id column (verified: "Cannot find property
	// project_id for o"), so the scope comes from the parent entity across
	// HAS_OBSERVATION — the same route GetTopObservations takes.
	obsQuery := fmt.Sprintf(`
		CALL QUERY_FTS_INDEX('Observation', '%s', $q)
		WITH node AS o, score
		MATCH (e:Entity)-[:HAS_OBSERVATION]->(o)
		WHERE e.project_id = $project_id%s
		RETURN `+s.entityColumns()+`, score
		ORDER BY score DESC, e.id
		LIMIT %d
	`, ftsObservationIndex, visibilityClause, legLimit)
	if err := s.collectBM25(obsQuery, params, scores, entities); err != nil {
		return nil, fmt.Errorf("bm25 observation search: %w", err)
	}

	if len(entities) == 0 {
		return []*SearchResult{}, nil
	}

	ids := make([]string, 0, len(entities))
	for id := range entities {
		ids = append(ids, id)
	}
	obsMap, err := s.batchGetObservations(ids, projectID, 3)
	if err != nil {
		// Degrade gracefully — empty observations rather than failing the
		// search, as the keyword path does.
		obsMap = map[string][]*Observation{}
	}

	results := make([]*SearchResult, 0, len(entities))
	for id, entity := range entities {
		obs := obsMap[id]
		if obs == nil {
			obs = []*Observation{}
		}
		results = append(results, &SearchResult{
			Entity:       entity,
			Observations: obs,
			Score:        scores[id],
			MatchType:    "bm25",
		})
	}

	// rankResults imposes a total order, so the map iteration above does not
	// survive it.
	rankResults(results, defaultVisibilityPenalty)

	if len(results) > limit {
		results = results[:limit]
	}
	return results, nil
}

// collectBM25 runs one leg and merges its rows into the running maps.
//
// When an entity matches in both legs — or through several observations — the
// larger score wins rather than the sum. The two indexes score over different
// corpora (short names versus long prose) with different average document
// lengths, so their BM25 values are not on a common scale; adding them lets a
// document that merely has more matching observations outrank a better match.
// Max is the conservative merge for a prototype, and the choice worth revisiting
// with real queries.
func (s *Store) collectBM25(query string, params map[string]any, scores map[string]float64, entities map[string]*Entity) error {
	result, err := s.QueryParams(query, params)
	if err != nil {
		return fmt.Errorf("execute: %w", err)
	}
	defer result.Close()

	for result.HasNext() {
		tuple, err := result.Next()
		if err != nil {
			return fmt.Errorf("next row: %w", err)
		}
		row, err := tuple.GetAsSlice()
		tuple.Close()
		if err != nil {
			return fmt.Errorf("row: %w", err)
		}
		if len(row) < 2 {
			continue
		}

		// score is appended after entityColumns, whose width varies with what
		// the database actually has — so it is read from the end, and the
		// entity is decoded from everything before it. hnsw_index.go indexes
		// from the end for the same reason.
		//
		// The slice is belt-and-braces rather than load-bearing: on a
		// pre-visibility database the score would land in row[6], where
		// entityFromRow looks for the visibility string, but stringOrEmpty
		// discards a failed type assertion and yields "" for a float. So no
		// mutation of this line changes observable behaviour and no test
		// pins it — it is kept because reading a score cell as a string is
		// wrong regardless of what today's helper tolerates.
		score := floatOrZero(row[len(row)-1])
		entity := entityFromRow(row[:len(row)-1])

		if existing, ok := scores[entity.ID]; !ok || score > existing {
			scores[entity.ID] = score
		}
		if _, ok := entities[entity.ID]; !ok {
			entities[entity.ID] = entity
		}
	}
	return nil
}

// floatOrZero reads a BM25 score cell. Kuzu returns DOUBLE for score, but a
// driver change to float32 should not silently zero every score, which is what
// a bare type assertion would do.
func floatOrZero(v any) float64 {
	switch f := v.(type) {
	case float64:
		return f
	case float32:
		return float64(f)
	default:
		return 0
	}
}
