package kglib

import (
	"testing"
)

// hasVector reports whether an entity currently holds a vector, by asking the
// same question the embed run asks: GetUnembeddedEntities is the only thing
// that decides what gets rebuilt, so a test that checked the column directly
// could pass while the embed run still skipped the entity.
func hasVector(t *testing.T, store *Store, entityID, projectID string) bool {
	t.Helper()
	pending, err := store.GetUnembeddedEntities(projectID)
	if err != nil {
		t.Fatalf("GetUnembeddedEntities: %v", err)
	}
	for i := range pending {
		if pending[i].ID == entityID {
			return false
		}
	}
	return true
}

func embedEntity(t *testing.T, store *Store, entityID, projectID string) {
	t.Helper()
	if err := store.SetEmbedding(entityID, projectID, make([]float32, embeddingDim)); err != nil {
		t.Fatalf("SetEmbedding: %v", err)
	}
	if !hasVector(t, store, entityID, projectID) {
		t.Fatalf("entity %s still reads as un-embedded right after SetEmbedding", entityID)
	}
}

// TestObservationWritesInvalidateTheParentVector is the property that makes
// entityEmbedText's dependence on observation prose safe. Without it an entity
// embedded before an observation arrived would keep a vector built from text
// that no longer describes it, undetectably and forever.
func TestObservationWritesInvalidateTheParentVector(t *testing.T) {
	const pid = "proj1"

	t.Run("create", func(t *testing.T) {
		store := setupTestStore(t)
		defer store.Close()

		entity, err := store.CreateEntity("parseConfig", "function", pid)
		if err != nil {
			t.Fatalf("CreateEntity: %v", err)
		}
		embedEntity(t, store, entity.ID, pid)

		if _, err := store.CreateObservation(entity.ID, "reads the TOML config", pid); err != nil {
			t.Fatalf("CreateObservation: %v", err)
		}
		if hasVector(t, store, entity.ID, pid) {
			t.Error("parent kept its vector after gaining an observation: the vector was " +
				"built from text that no longer describes the entity")
		}
	})

	t.Run("delete", func(t *testing.T) {
		store := setupTestStore(t)
		defer store.Close()

		entity, err := store.CreateEntity("parseConfig", "function", pid)
		if err != nil {
			t.Fatalf("CreateEntity: %v", err)
		}
		obs, err := store.CreateObservation(entity.ID, "reads the TOML config", pid)
		if err != nil {
			t.Fatalf("CreateObservation: %v", err)
		}
		// Embed AFTER the observation exists, so the vector being cleared is
		// one that genuinely included this prose.
		embedEntity(t, store, entity.ID, pid)

		if err := store.DeleteObservation(obs.ID, entity.ID, pid); err != nil {
			t.Fatalf("DeleteObservation: %v", err)
		}
		if hasVector(t, store, entity.ID, pid) {
			t.Error("parent kept its vector after losing an observation")
		}
	})
}

// TestInvalidateEntityEmbeddingsTouchesOnlyWhatItIsGiven pins the blast
// radius. An invalidation that cleared more than it was asked to would be
// invisible in ordinary use -- the next embed run would quietly rebuild the
// extra vectors and everything would still work, just at full cost every time
// a single observation was written.
func TestInvalidateEntityEmbeddingsTouchesOnlyWhatItIsGiven(t *testing.T) {
	const pid = "proj1"
	store := setupTestStore(t)
	defer store.Close()

	target, err := store.CreateEntity("target", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	bystander, err := store.CreateEntity("bystander", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	embedEntity(t, store, target.ID, pid)
	embedEntity(t, store, bystander.ID, pid)

	// An empty call must be a no-op. Not because `IN []` matches nothing --
	// go-kuzu refuses to bind an empty slice as a LIST, so reaching the query
	// at all is an error, not an empty match. A caller passing a batch that
	// happened to hold no parents is ordinary, so that error would surface as
	// a failed index run rather than as nothing happening.
	if err := store.InvalidateEntityEmbeddings(pid); err != nil {
		t.Fatalf("InvalidateEntityEmbeddings with no ids: %v", err)
	}
	if !hasVector(t, store, target.ID, pid) || !hasVector(t, store, bystander.ID, pid) {
		t.Fatal("an empty invalidation cleared vectors: it was read as 'invalidate everything'")
	}

	// Duplicates and empty ids are the caller's ordinary input -- the bulk
	// indexer passes one id per observation, so an entity with ten sections
	// appears ten times -- and must not change the outcome.
	if err := store.InvalidateEntityEmbeddings(pid, target.ID, target.ID, ""); err != nil {
		t.Fatalf("InvalidateEntityEmbeddings: %v", err)
	}
	if hasVector(t, store, target.ID, pid) {
		t.Error("target kept its vector")
	}
	if !hasVector(t, store, bystander.ID, pid) {
		t.Error("bystander lost its vector: the invalidation was wider than its arguments")
	}
}

// TestInvalidateEntityEmbeddingsIsScopedToTheProject matches SetEmbedding's
// own guarantee. Two projects in one database can hold the same entity id, and
// a bare-id match would clear both.
func TestInvalidateEntityEmbeddingsIsScopedToTheProject(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	const sharedID = "shared-entity-id"
	if _, err := store.createEntityWithID(sharedID, "parseConfig", "function", "proj1"); err != nil {
		t.Fatalf("createEntityWithID proj1: %v", err)
	}
	if _, err := store.createEntityWithID(sharedID, "parseConfig", "function", "proj2"); err != nil {
		t.Fatalf("createEntityWithID proj2: %v", err)
	}
	embedEntity(t, store, sharedID, "proj1")
	embedEntity(t, store, sharedID, "proj2")

	if err := store.InvalidateEntityEmbeddings("proj1", sharedID); err != nil {
		t.Fatalf("InvalidateEntityEmbeddings: %v", err)
	}
	if hasVector(t, store, sharedID, "proj1") {
		t.Error("proj1 kept its vector")
	}
	if !hasVector(t, store, sharedID, "proj2") {
		t.Error("proj2 lost its vector: the match was not namespaced by project")
	}
}
