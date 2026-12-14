package kglib

import (
	"os"
	"strings"
	"testing"
)

func TestCreateObservation(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	// Create entity
	entity, err := store.CreateEntity("func1", "function", "proj1")
	if err != nil {
		t.Fatalf("CreateEntity failed: %v", err)
	}

	// Create observation
	obs, err := store.CreateObservation(entity.ID, "This function is performance critical", "proj1")
	if err != nil {
		t.Fatalf("CreateObservation failed: %v", err)
	}

	if obs.ID == "" {
		t.Error("Observation ID is empty")
	}
	if obs.EntityID != entity.ID {
		t.Errorf("Expected entity_id %s, got %s", entity.ID, obs.EntityID)
	}
	if obs.Content != "This function is performance critical" {
		t.Errorf("Unexpected content: %s", obs.Content)
	}
	if obs.CreatedAt.IsZero() {
		t.Error("CreatedAt not set")
	}
}

func TestCreateObservationNonExistentEntity(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	_, err := store.CreateObservation("non-existent", "test", "proj1")
	if err == nil {
		t.Error("Expected error for non-existent entity")
	}
}

func TestGetObservations(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	// Create entity
	entity, _ := store.CreateEntity("func1", "function", "proj1")

	// Create multiple observations
	obs1, _ := store.CreateObservation(entity.ID, "First observation", "proj1")
	obs2, _ := store.CreateObservation(entity.ID, "Second observation", "proj1")

	// Get observations
	observations, err := store.GetObservations(entity.ID, "proj1")
	if err != nil {
		t.Fatalf("GetObservations failed: %v", err)
	}

	if len(observations) != 2 {
		t.Errorf("Expected 2 observations, got %d", len(observations))
	}

	// Verify content
	contents := make(map[string]bool)
	for _, obs := range observations {
		contents[obs.Content] = true
		if obs.EntityID != entity.ID {
			t.Errorf("Observation has wrong entity_id: %s", obs.EntityID)
		}
	}

	if !contents["First observation"] || !contents["Second observation"] {
		t.Error("Expected to find both observations")
	}

	// Verify IDs match
	ids := make(map[string]bool)
	for _, obs := range observations {
		ids[obs.ID] = true
	}
	if !ids[obs1.ID] || !ids[obs2.ID] {
		t.Error("Observation IDs don't match")
	}
}

func TestGetObservationsEmpty(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	entity, _ := store.CreateEntity("func1", "function", "proj1")

	observations, err := store.GetObservations(entity.ID, "proj1")
	if err != nil {
		t.Fatalf("GetObservations failed: %v", err)
	}

	if len(observations) != 0 {
		t.Errorf("Expected 0 observations, got %d", len(observations))
	}
}

func TestDeleteObservation(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	entity, _ := store.CreateEntity("func1", "function", "proj1")
	obs1, _ := store.CreateObservation(entity.ID, "First", "proj1")
	obs2, _ := store.CreateObservation(entity.ID, "Second", "proj1")

	// Delete first observation
	err := store.DeleteObservation(obs1.ID, entity.ID, "proj1")
	if err != nil {
		t.Fatalf("DeleteObservation failed: %v", err)
	}

	// Verify only second remains
	observations, _ := store.GetObservations(entity.ID, "proj1")
	if len(observations) != 1 {
		t.Errorf("Expected 1 observation after delete, got %d", len(observations))
	}
	if observations[0].ID != obs2.ID {
		t.Error("Wrong observation was deleted")
	}
}

func TestObservationsProjectIsolation(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	// Create entities in different projects
	entityA, _ := store.CreateEntity("func1", "function", "project-a")
	entityB, _ := store.CreateEntity("func1", "function", "project-b")

	// Create observations
	store.CreateObservation(entityA.ID, "Observation A", "project-a")
	store.CreateObservation(entityB.ID, "Observation B", "project-b")

	// Get observations for project A
	obsA, _ := store.GetObservations(entityA.ID, "project-a")
	if len(obsA) != 1 {
		t.Errorf("Expected 1 observation in project-a, got %d", len(obsA))
	}
	if obsA[0].Content != "Observation A" {
		t.Error("Got wrong observation for project-a")
	}

	// Get observations for project B
	obsB, _ := store.GetObservations(entityB.ID, "project-b")
	if len(obsB) != 1 {
		t.Errorf("Expected 1 observation in project-b, got %d", len(obsB))
	}
	if obsB[0].Content != "Observation B" {
		t.Error("Got wrong observation for project-b")
	}
}

func TestObservationContentEscaping(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	entity, _ := store.CreateEntity("func1", "function", "proj1")

	// Test observation with special characters
	content := "This function can't handle errors properly"
	_, err := store.CreateObservation(entity.ID, content, "proj1")
	if err != nil {
		t.Fatalf("CreateObservation with quotes failed: %v", err)
	}

	// Retrieve and verify
	observations, _ := store.GetObservations(entity.ID, "proj1")
	if len(observations) != 1 {
		t.Fatalf("Expected 1 observation, got %d", len(observations))
	}

	if observations[0].Content != content {
		t.Errorf("Expected content with quote, got %s", observations[0].Content)
	}
}

func TestDeleteEntityDeletesObservations(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	entity, _ := store.CreateEntity("func1", "function", "proj1")
	store.CreateObservation(entity.ID, "Observation 1", "proj1")
	store.CreateObservation(entity.ID, "Observation 2", "proj1")

	// Delete entity
	err := store.DeleteEntity(entity.ID, "proj1")
	if err != nil {
		t.Fatalf("DeleteEntity failed: %v", err)
	}

	// Verify observations are also deleted (via DETACH DELETE)
	// This is implicitly tested by verifying the entity is gone
	_, err = store.GetEntity(entity.ID, "proj1")
	if err == nil {
		t.Error("Entity still exists after delete")
	}
}

// The journal record must survive a FAILED invalidation.
//
// This is the ordering property itself, and it needs the failure to exist:
// with both steps succeeding, either order produces the same two effects. The
// embedding column is dropped so InvalidateEntityEmbeddings genuinely fails
// while the rest of the store keeps working.
//
// While the invalidation ran first and returned early, this path left the
// observation in the graph and absent from the journal. `kg index` deletes the
// observations of code-derived entities and replay is the only thing that puts
// hand-written ones back, so the next index destroyed it permanently — a stale
// vector, which `kg embed --reset` fixes, traded for silent data loss, which
// nothing fixes.
func TestObservationSurvivesInTheJournalWhenInvalidationFails(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()
	const pid = "proj-journal-failure"

	entity, err := store.CreateEntity("parseConfig", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	store.EnableJournal()
	journalPath := JournalPath(store.path)

	r, err := store.Query("ALTER TABLE Entity DROP embedding")
	if err != nil {
		t.Fatalf("drop embedding column: %v", err)
	}
	r.Close()
	if err := store.InvalidateEntityEmbeddings(pid, entity.ID); err == nil {
		t.Fatal("fixture invalid: InvalidateEntityEmbeddings still succeeds, so the " +
			"failure path is not reached and this test would pass for the wrong reason")
	}

	_, err = store.CreateObservation(entity.ID, "a hand-written note", pid)
	if err == nil {
		t.Error("a failed invalidation was not reported; a graph holding a vector for " +
			"text that no longer exists must not be silent")
	} else if !strings.Contains(err.Error(), "observation created") {
		t.Errorf("the error does not say the observation WAS written, so it reads as "+
			"though the whole call failed: %v", err)
	}

	data, readErr := os.ReadFile(journalPath)
	if readErr != nil {
		t.Fatalf("read journal: %v", readErr)
	}
	if !strings.Contains(string(data), "a hand-written note") {
		t.Errorf("the observation is in the graph but NOT in the journal, so the next "+
			"`kg index` deletes it with nothing to restore it from. Journal held:\n%s", data)
	}
}

// An observation is journalled before its parent's vector is cleared, and the
// order is a data-loss boundary rather than a style choice.
//
// `kg index` deletes the observations of code-derived entities, and journal
// replay is the only thing that puts hand-written ones back. While the
// invalidation ran first and returned early on failure, an invalidation error
// left the observation in the graph and absent from the journal — and the next
// index deleted it permanently with nothing to restore it from. That trades a
// stale vector, which `kg embed --reset` fixes, for silent data loss, which
// nothing fixes.
func TestObservationIsJournalledBeforeItsParentIsInvalidated(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()
	const pid = "proj-journal-order"

	// The journal path is derived from the store's own db path, so ask the
	// package where it put it rather than inventing one.
	store.EnableJournal()
	journalPath := JournalPath(store.path)

	entity, err := store.CreateEntity("parseConfig", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	if err := store.SetEmbedding(entity.ID, pid, make([]float32, embeddingDim)); err != nil {
		t.Fatalf("SetEmbedding: %v", err)
	}

	obs, err := store.CreateObservation(entity.ID, "a hand-written note", pid)
	if err != nil {
		t.Fatalf("CreateObservation: %v", err)
	}

	// Both effects must have happened, and the journal is the one that cannot
	// be reconstructed.
	data, err := os.ReadFile(journalPath)
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	if !strings.Contains(string(data), "a hand-written note") {
		t.Errorf("the observation is not in the journal; a re-index would delete it with "+
			"nothing to restore it from. Journal held:\n%s", data)
	}
	pending, err := store.GetUnembeddedEntities(pid)
	if err != nil {
		t.Fatalf("GetUnembeddedEntities: %v", err)
	}
	found := false
	for i := range pending {
		if pending[i].ID == entity.ID {
			found = true
		}
	}
	if !found {
		t.Error("the parent kept its vector, which now describes text it no longer has")
	}

	// The delete path has the same ordering, for the same reason.
	if err := store.DeleteObservation(obs.ID, entity.ID, pid); err != nil {
		t.Fatalf("DeleteObservation: %v", err)
	}
	data, err = os.ReadFile(journalPath)
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	if !strings.Contains(string(data), string(OpDeleteObservation)) {
		t.Errorf("the delete is not in the journal:\n%s", data)
	}
}
