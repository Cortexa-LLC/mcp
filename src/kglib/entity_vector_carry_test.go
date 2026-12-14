package kglib

import "testing"

// CarryableEntityVectors is the snapshot `kg index` takes before it deletes
// and rebuilds its entity rows. What it includes decides which vectors survive
// a re-index; what it excludes decides which ones would have gone stale.
func TestCarryableEntityVectors(t *testing.T) {
	const pid = "proj-carry"
	store := setupTestStore(t)
	defer store.Close()

	plain, err := store.CreateEntity("parseConfig", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	annotated, err := store.CreateEntity("README.md", "file", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	unembedded, err := store.CreateEntity("neverEmbedded", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}

	if _, err := store.CreateObservation(annotated.ID, "a section of prose", pid); err != nil {
		t.Fatalf("CreateObservation: %v", err)
	}
	// After the observation, so the vector is one that genuinely included it.
	for _, id := range []string{plain.ID, annotated.ID} {
		if err := store.SetEmbedding(id, pid, make([]float32, embeddingDim)); err != nil {
			t.Fatalf("SetEmbedding: %v", err)
		}
	}

	carried, err := store.CarryableEntityVectors(pid)
	if err != nil {
		t.Fatalf("CarryableEntityVectors: %v", err)
	}

	got, ok := carried[plain.ID]
	if !ok {
		t.Fatal("an embedded entity with no observations was not offered for carrying; " +
			"its text is the identity line and identifier words, both reproduced exactly " +
			"by a rebuild with the same name and type")
	}
	if got.Name != "parseConfig" || got.Type != "function" {
		t.Errorf("carried %+v, want the name and type the text was built from", got)
	}
	if len(got.Embedding) != embeddingDim {
		t.Errorf("carried a %d-wide vector, want %d", len(got.Embedding), embeddingDim)
	}

	if _, ok := carried[annotated.ID]; ok {
		t.Error("an entity holding observations was offered for carrying; its prose is " +
			"deleted and rewritten by a re-index, and an entity whose observations are " +
			"removed entirely would keep a vector nothing is left to invalidate")
	}
	if _, ok := carried[unembedded.ID]; ok {
		t.Error("an entity with no vector was offered for carrying")
	}
}

// Another project's vectors are not this project's to carry.
func TestCarryableEntityVectorsIsScopedToTheProject(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	const sharedID = "shared-entity-id"
	if _, err := store.createEntityWithID(sharedID, "parseConfig", "function", "proj1"); err != nil {
		t.Fatalf("createEntityWithID proj1: %v", err)
	}
	if _, err := store.createEntityWithID(sharedID, "parseConfig", "function", "proj2"); err != nil {
		t.Fatalf("createEntityWithID proj2: %v", err)
	}
	if err := store.SetEmbedding(sharedID, "proj2", make([]float32, embeddingDim)); err != nil {
		t.Fatalf("SetEmbedding: %v", err)
	}

	carried, err := store.CarryableEntityVectors("proj1")
	if err != nil {
		t.Fatalf("CarryableEntityVectors: %v", err)
	}
	if _, ok := carried[sharedID]; ok {
		t.Error("proj1 was offered proj2's vector")
	}
}
