package kglib

import (
	"context"
	"testing"
)

// EmbedTextRecipeState is the one answer two callers share -- the embed run's
// warning and `kg index --embed`'s refusal. Its cases are enumerated here
// rather than only through those callers, because a wrong answer reaches both.
func TestEmbedTextRecipeState(t *testing.T) {
	const pid = "proj-recipe-state"

	t.Run("no meta row at all", func(t *testing.T) {
		store := setupTestStore(t)
		defer store.Close()
		state, err := store.EmbedTextRecipeState(pid)
		if err != nil {
			t.Fatalf("EmbedTextRecipeState: %v", err)
		}
		if state.Stale || state.Recorded != "" {
			t.Errorf("state = %+v, want not stale with no recorded recipe", state)
		}
		if state.Current != embedTextVersion {
			t.Errorf("Current = %q, want %q", state.Current, embedTextVersion)
		}
	})

	t.Run("stamp matches the current recipe", func(t *testing.T) {
		store := setupTestStore(t)
		defer store.Close()
		if _, err := store.CreateEntity("embedded", "function", pid); err != nil {
			t.Fatalf("CreateEntity: %v", err)
		}
		emb := &capturingEmbedder{dim: embeddingDim, model: "m1"}
		if err := store.BatchEmbed(context.Background(), pid, emb); err != nil {
			t.Fatalf("BatchEmbed: %v", err)
		}
		state, err := store.EmbedTextRecipeState(pid)
		if err != nil {
			t.Fatalf("EmbedTextRecipeState: %v", err)
		}
		if state.Stale {
			t.Errorf("a graph on the current recipe reads as stale: %+v", state)
		}
	})

	t.Run("recorded recipe disagrees over real vectors", func(t *testing.T) {
		store := setupTestStore(t)
		defer store.Close()
		if _, err := store.CreateEntity("embedded", "function", pid); err != nil {
			t.Fatalf("CreateEntity: %v", err)
		}
		emb := &capturingEmbedder{dim: embeddingDim, model: "m1"}
		if err := store.BatchEmbed(context.Background(), pid, emb); err != nil {
			t.Fatalf("BatchEmbed: %v", err)
		}
		meta, err := store.GetMeta(pid)
		if err != nil {
			t.Fatalf("GetMeta: %v", err)
		}
		meta.EmbedTextVersion = "0-older-than-anything"
		if err := store.SetMeta(*meta); err != nil {
			t.Fatalf("SetMeta: %v", err)
		}
		state, err := store.EmbedTextRecipeState(pid)
		if err != nil {
			t.Fatalf("EmbedTextRecipeState: %v", err)
		}
		if !state.Stale || state.Recorded != "0-older-than-anything" {
			t.Errorf("state = %+v, want stale naming the recorded recipe", state)
		}
	})

	t.Run("entity vectors with no stamp are pre-stamp", func(t *testing.T) {
		store := setupTestStore(t)
		defer store.Close()
		if _, err := store.CreateEntity("embedded", "function", pid); err != nil {
			t.Fatalf("CreateEntity: %v", err)
		}
		emb := &capturingEmbedder{dim: embeddingDim, model: "m1"}
		if err := store.BatchEmbed(context.Background(), pid, emb); err != nil {
			t.Fatalf("BatchEmbed: %v", err)
		}
		meta, err := store.GetMeta(pid)
		if err != nil {
			t.Fatalf("GetMeta: %v", err)
		}
		meta.EmbedTextVersion = ""
		if err := store.SetMeta(*meta); err != nil {
			t.Fatalf("SetMeta: %v", err)
		}
		state, err := store.EmbedTextRecipeState(pid)
		if err != nil {
			t.Fatalf("EmbedTextRecipeState: %v", err)
		}
		if !state.Stale {
			t.Error("entity vectors with no stamp must read as stale: they can only be " +
				"pre-stamp, since the stamp is written before a run's first vector")
		}
		if state.Recorded != "" {
			t.Errorf("Recorded = %q, want empty -- the pre-stamp case is what an empty "+
				"Recorded with Stale set means, and callers word their message from it",
				state.Recorded)
		}
	})

	t.Run("a recorded recipe over no entity vectors describes nothing", func(t *testing.T) {
		store := setupTestStore(t)
		defer store.Close()
		if err := store.SetMeta(KGMeta{
			ProjectID:        pid,
			EmbedModel:       "m1",
			EmbedTextVersion: "0-older-than-anything",
		}); err != nil {
			t.Fatalf("SetMeta: %v", err)
		}
		state, err := store.EmbedTextRecipeState(pid)
		if err != nil {
			t.Fatalf("EmbedTextRecipeState: %v", err)
		}
		if state.Stale {
			t.Error("a stamp over a graph with no entity vectors reads as stale; it " +
				"describes no vectors, so there is nothing to rebuild and nothing to refuse")
		}
	})
}
