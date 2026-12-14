package kglib

import (
	"context"
	"testing"
)

// CountUnembedded must agree with the row fetches it replaced, in every state
// those were used to measure: nothing embedded, partly embedded, fully
// embedded.
//
// Agreement is the whole contract — `kg embed` compares these to zero to
// decide whether to resolve a provider at all, so a count that disagrees with
// what BatchEmbed will find either asks someone to choose a provider for no
// work or reports "nothing to embed" over work that exists.
func TestCountUnembeddedAgreesWithTheRowFetches(t *testing.T) {
	const pid = "proj-counts"
	store := setupTestStore(t)
	defer store.Close()

	assertAgrees := func(t *testing.T, stage string) {
		t.Helper()
		gotE, gotO, err := store.CountUnembedded(pid)
		if err != nil {
			t.Fatalf("[%s] CountUnembedded: %v", stage, err)
		}
		rowsE, err := store.GetUnembeddedEntities(pid)
		if err != nil {
			t.Fatalf("[%s] GetUnembeddedEntities: %v", stage, err)
		}
		rowsO, err := store.GetUnembeddedObservations(pid)
		if err != nil {
			t.Fatalf("[%s] GetUnembeddedObservations: %v", stage, err)
		}
		if gotE != len(rowsE) || gotO != len(rowsO) {
			t.Errorf("[%s] CountUnembedded = (%d, %d), row fetches = (%d, %d)",
				stage, gotE, gotO, len(rowsE), len(rowsO))
		}
	}

	assertAgrees(t, "empty graph")

	entity, err := store.CreateEntity("parseConfig", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	if _, err := store.CreateObservation(entity.ID, "reads the config", pid); err != nil {
		t.Fatalf("CreateObservation: %v", err)
	}
	other, err := store.CreateEntity("helper", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	assertAgrees(t, "nothing embedded")

	// Partly embedded: one entity has a vector, the observation does not.
	if err := store.SetEmbedding(other.ID, pid, make([]float32, embeddingDim)); err != nil {
		t.Fatalf("SetEmbedding: %v", err)
	}
	assertAgrees(t, "partly embedded")

	emb := &capturingEmbedder{dim: embeddingDim, model: "m1"}
	if err := store.BatchEmbed(context.Background(), pid, emb); err != nil {
		t.Fatalf("BatchEmbed: %v", err)
	}
	assertAgrees(t, "fully embedded")

	gotE, gotO, err := store.CountUnembedded(pid)
	if err != nil {
		t.Fatalf("CountUnembedded: %v", err)
	}
	if gotE != 0 || gotO != 0 {
		t.Errorf("after a full embed, counts = (%d, %d), want (0, 0)", gotE, gotO)
	}
}

// Another project's un-embedded rows are not this project's work.
func TestCountUnembeddedIsScopedToTheProject(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	if _, err := store.CreateEntity("inOther", "function", "proj2"); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	entities, observations, err := store.CountUnembedded("proj1")
	if err != nil {
		t.Fatalf("CountUnembedded: %v", err)
	}
	if entities != 0 || observations != 0 {
		t.Errorf("proj1 counted proj2's rows: (%d, %d)", entities, observations)
	}
}
