package kglib

import "fmt"

// CountUnembedded reports how many entities and observations in a project have
// no vector, without reading the rows.
//
// The counts are printed by `kg index`, returned by the `index_project` MCP
// tool, and compared to zero by `kg embed`, and every one of those callers
// used to get them by taking len() of GetUnembeddedEntities and
// GetUnembeddedObservations. That fetches and deserializes every un-embedded
// observation's FULL CONTENT in order to discard it on the next line -- on a
// freshly indexed project, the whole prose corpus, on every `kg index` and
// every `index_project` call an agent makes on its own initiative. Precisely
// the cost this change set elsewhere goes to trouble to avoid.
//
// Two queries rather than one: Entity and Observation are separate node tables
// and the two counts are reported separately, so there is nothing to combine.
func (s *Store) CountUnembedded(projectID string) (entities, observations int, err error) {
	entities, err = s.countQuery(`
		MATCH (e:Entity)
		WHERE e.project_id = $project_id AND e.embedding IS NULL
		RETURN count(e)
	`, projectID)
	if err != nil {
		return 0, 0, fmt.Errorf("count un-embedded entities: %w", err)
	}
	observations, err = s.countQuery(`
		MATCH (e:Entity)-[:HAS_OBSERVATION]->(o:Observation)
		WHERE e.project_id = $project_id AND o.embedding IS NULL
		RETURN count(o)
	`, projectID)
	if err != nil {
		return 0, 0, fmt.Errorf("count un-embedded observations: %w", err)
	}
	return entities, observations, nil
}

// countQuery runs a single-row RETURN count(...) and reads it as an int.
//
// Kuzu returns a count as int64; a bare .(int) assertion would panic on it,
// and the panic would be inside an index run's reporting step.
func (s *Store) countQuery(query, projectID string) (int, error) {
	result, err := s.QueryParams(query, map[string]any{"project_id": projectID})
	if err != nil {
		return 0, err
	}
	defer result.Close()
	if !result.HasNext() {
		return 0, nil
	}
	row, err := result.Next()
	if err != nil {
		return 0, err
	}
	raw, _ := row.GetValue(0)
	switch n := raw.(type) {
	case int64:
		return int(n), nil
	case int:
		return n, nil
	case int32:
		return int(n), nil
	default:
		return 0, fmt.Errorf("count returned %T, not an integer", raw)
	}
}
