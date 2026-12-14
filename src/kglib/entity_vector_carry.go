package kglib

import "fmt"

// CarriedEntityVector is a stored entity vector together with the fields the
// text behind it was built from, so a caller rebuilding the row can tell
// whether the vector still describes the entity.
type CarriedEntityVector struct {
	Name      string
	Type      string
	Embedding []float32
}

// CarryableEntityVectors returns the entity vectors in a project that can
// safely outlive a rebuild of the entity rows themselves, keyed by entity id.
//
// `kg index` clears its code-derived entities and recreates them from the
// tree, which until now threw away every vector they held: the rows are
// deleted, the replacements are born with a NULL embedding, and the next
// `kg embed` pays to rebuild all of them. On a graph of a few thousand
// entities that is the dominant cost of re-indexing, and it was invisible
// because the provenance stamp survives -- a graph could report a model and a
// recipe while holding no entity vectors at all.
//
// The qualifying condition is an entity with NO observations. Entity text is
// the identity line, the identifier words, and the entity's observation prose;
// the first two are reproduced exactly by a rebuild that yields the same name
// and type, so a vector for an entity with no prose in it is still correct. An
// entity that HAS observations is excluded rather than reasoned about: its
// observations are deleted by the clear and rewritten by the re-index, and
// whether the new set produces the same text is not a question this can answer
// before the walk has run.
//
// That leaves the mirror case closed too. An entity whose observations are all
// REMOVED by a re-index would otherwise keep a vector built from prose that no
// longer exists -- no observation is written for it, so nothing would
// invalidate it. Excluding anything that had observations means such an entity
// is never carried in the first place.
//
// Deliberately NOT a filter on whether the file changed. Entity text does not
// depend on file contents, so a function whose body was rewritten has the same
// embed text as before; requiring an unchanged file would discard correct
// vectors for no reason.
//
// Two queries rather than one with a subquery, because the set of entities
// holding observations is cheap to fetch and subtract in Go, and this runs
// once per index.
func (s *Store) CarryableEntityVectors(projectID string) (map[string]CarriedEntityVector, error) {
	withObservations := map[string]struct{}{}
	result, err := s.QueryParams(`
		MATCH (e:Entity)-[:HAS_OBSERVATION]->(o:Observation)
		WHERE e.project_id = $project_id
		RETURN DISTINCT e.id
	`, map[string]any{"project_id": projectID})
	if err != nil {
		return nil, fmt.Errorf("query entities holding observations: %w", err)
	}
	for result.HasNext() {
		row, err := result.Next()
		if err != nil {
			result.Close()
			return nil, fmt.Errorf("next observation-holder row: %w", err)
		}
		id, _ := row.GetValue(0)
		withObservations[stringOrEmpty(id)] = struct{}{}
	}
	result.Close()

	carried := map[string]CarriedEntityVector{}
	result, err = s.QueryParams(`
		MATCH (e:Entity)
		WHERE e.project_id = $project_id AND e.embedding IS NOT NULL
		RETURN e.id, e.name, e.type, e.embedding
	`, map[string]any{"project_id": projectID})
	if err != nil {
		return nil, fmt.Errorf("query entity vectors: %w", err)
	}
	defer result.Close()

	for result.HasNext() {
		tuple, err := result.Next()
		if err != nil {
			return nil, fmt.Errorf("next entity vector row: %w", err)
		}
		row, err := tuple.GetAsSlice()
		tuple.Close()
		if err != nil {
			return nil, fmt.Errorf("entity vector row: %w", err)
		}

		id := stringOrEmpty(row[0])
		if id == "" {
			continue
		}
		if _, hasObs := withObservations[id]; hasObs {
			continue
		}
		rawEmb, ok := row[3].([]any)
		if !ok || len(rawEmb) == 0 {
			continue
		}
		// Shares embeddingFromRaw with the index build: a component of an
		// unhandled type excludes the whole vector rather than defaulting to
		// zero, which would silently distort every distance it took part in.
		emb, ok := embeddingFromRaw(rawEmb)
		if !ok {
			continue
		}
		carried[id] = CarriedEntityVector{
			Name:      stringOrEmpty(row[1]),
			Type:      stringOrEmpty(row[2]),
			Embedding: emb,
		}
	}
	return carried, nil
}
