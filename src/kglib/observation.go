package kglib

import (
	"fmt"
	"time"

	"github.com/google/uuid"
)

// CreateObservation adds a new observation to an entity.
// The Observation node and its HAS_OBSERVATION edge are created in a single
// Cypher statement so the write is atomic – there is no window where an
// orphaned Observation node can exist if the relationship step fails.
func (s *Store) CreateObservation(entityID, content, projectID string) (*Observation, error) {
	// Verify entity exists and belongs to this project. The entity is kept
	// because the journal names its parent by (name, type), not by UUID.
	entity, err := s.GetEntity(entityID, projectID)
	if err != nil {
		return nil, fmt.Errorf("entity: %w", err)
	}

	obs := &Observation{
		ID:        uuid.New().String(),
		EntityID:  entityID,
		Content:   content,
		CreatedAt: time.Now().UTC(),
	}

	// Single atomic statement: match the parent Entity, create the Observation
	// node, and link them in one go.  Because everything happens in one Cypher
	// statement there is no risk of an orphaned Observation node if the edge
	// creation were to fail.
	result, err := s.QueryParams(`
		MATCH (e:Entity {pk: $entity_pk})
		CREATE (o:Observation {
			pk: $pk,
			id: $id,
			entity_id: $entity_id,
			content: $content,
			created_at: $created_at
		})
		CREATE (e)-[:HAS_OBSERVATION]->(o)
	`, map[string]any{
		"entity_pk":  PK(projectID, entityID),
		"entity_id":  entityID,
		"pk":         PK(projectID, obs.ID),
		"id":         obs.ID,
		"content":    content,
		"created_at": obs.CreatedAt,
	})
	if err != nil {
		return nil, fmt.Errorf("create observation: %w", err)
	}
	result.Close()

	// Journal BEFORE invalidating, and the order is the whole point.
	//
	// The journal is the only thing that survives a re-index: `kg index`
	// deletes the observations of code-derived entities and replay is what
	// puts hand-written ones back. An invalidation failure that returned
	// before this append would leave the observation in the graph and absent
	// from the journal, and the next index would delete it permanently with
	// nothing to restore it from -- trading a stale vector, which
	// `kg embed --reset` fixes, for silent data loss, which nothing fixes.
	if err := s.appendJournal(JournalRecord{
		Op:        OpCreateObservation,
		ProjectID: projectID,
		Entity:    entityRef(entity),
		Content:   content,
	}); err != nil {
		return obs, errJournalNote(err)
	}

	// The parent's vector was built from text that included its observations,
	// so it no longer describes the entity. Cleared here rather than left for
	// a later reconciliation because nothing reconciles: a stale entity vector
	// is indistinguishable from a current one and would be ranked as signal
	// forever. See entityEmbedText and InvalidateEntityEmbeddings.
	//
	// Still an error rather than a note, because a graph holding a vector for
	// text that no longer exists is the precise failure the recipe's
	// dependence on observations is only safe without. The message says the
	// observation was written, since by now it has been, in both the graph and
	// the journal -- a bare "invalidate entity embeddings" error reads as
	// though the whole call failed.
	if err := s.InvalidateEntityEmbeddings(projectID, entityID); err != nil {
		return obs, fmt.Errorf("observation created, but clearing the parent entity's "+
			"stale vector failed (run `kg embed --reset` to rebuild): %w", err)
	}

	return obs, nil
}

// GetObservations retrieves all observations for an entity
func (s *Store) GetObservations(entityID, projectID string) ([]*Observation, error) {
	// Verify entity exists and belongs to this project
	_, err := s.GetEntity(entityID, projectID)
	if err != nil {
		return nil, err
	}

	result, err := s.QueryParams(`
		MATCH (e:Entity)-[:HAS_OBSERVATION]->(o:Observation)
		WHERE e.id = $entity_id AND e.project_id = $project_id
		RETURN o.id, o.entity_id, o.content, o.created_at
	`, map[string]any{"entity_id": entityID, "project_id": projectID})
	if err != nil {
		return nil, fmt.Errorf("query observations: %w", err)
	}
	defer result.Close()

	var observations []*Observation
	for result.HasNext() {
		tuple, err := result.Next()
		if err != nil {
			return nil, fmt.Errorf("get next: %w", err)
		}

		row, err := tuple.GetAsSlice()
		tuple.Close()
		if err != nil {
			return nil, fmt.Errorf("get row: %w", err)
		}

		obs := &Observation{
			ID:       stringOrEmpty(row[0]),
			EntityID: stringOrEmpty(row[1]),
			Content:  stringOrEmpty(row[2]),
		}

		obs.CreatedAt = timeOrZero(row[3])

		observations = append(observations, obs)
	}

	return observations, nil
}

// DeleteObservation removes an observation
func (s *Store) DeleteObservation(obsID, entityID, projectID string) error {
	// Verify entity exists and belongs to this project
	entity, err := s.GetEntity(entityID, projectID)
	if err != nil {
		return err
	}

	// Observations have no name — the journal identifies one by its content and
	// parent, so the content has to be read before the node goes away. Only
	// needed when journaling is on; deletes are rare enough that the extra read
	// costs nothing worth optimising.
	var deletedContent string
	if s.JournalEnabled() {
		existing, err := s.GetObservations(entityID, projectID)
		if err != nil {
			return fmt.Errorf("read observation before delete: %w", err)
		}
		for _, o := range existing {
			if o.ID == obsID {
				deletedContent = o.Content
				break
			}
		}
	}

	result, err := s.QueryParams(`
		MATCH (e:Entity)-[:HAS_OBSERVATION]->(o:Observation)
		WHERE o.id = $obs_id AND e.id = $entity_id AND e.project_id = $project_id
		DETACH DELETE o
	`, map[string]any{"obs_id": obsID, "entity_id": entityID, "project_id": projectID})
	if err != nil {
		return fmt.Errorf("delete observation: %w", err)
	}
	defer result.Close()

	// Journalled before the invalidation, for the reason CreateObservation
	// gives: a failed invalidation must not cost the journal record.
	if err := s.appendJournal(JournalRecord{
		Op:        OpDeleteObservation,
		ProjectID: projectID,
		Entity:    entityRef(entity),
		Content:   deletedContent,
	}); err != nil {
		return errJournalNote(err)
	}

	// Same reason as CreateObservation: the parent's vector was built from a
	// text that included this observation's prose, and now it is gone.
	if err := s.InvalidateEntityEmbeddings(projectID, entityID); err != nil {
		return fmt.Errorf("observation deleted, but clearing the parent entity's stale "+
			"vector failed (run `kg embed --reset` to rebuild): %w", err)
	}

	return nil
}
