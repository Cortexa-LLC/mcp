package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/cortexa-llc/mcp/kg/internal/knowledge"
	"github.com/cortexa-llc/mcp/kglib"
)

func recipeTestStore(t *testing.T) *knowledge.Store {
	t.Helper()
	store, err := knowledge.OpenStore(filepath.Join(t.TempDir(), "knowledge.db"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

// `kg index --embed` refuses on an older recipe rather than embedding into it.
//
// This is the one place in the codebase where a recipe mismatch REFUSES, and
// the asymmetry is deliberate: `kg embed` warns, because refusing there would
// break every existing graph the moment a recipe ships. --embed is new and has
// no installed base, and its whole purpose is to leave a graph searchable in
// one command -- which embedding new vectors beside old-recipe ones does not
// achieve, since an ordinary run rebuilds none of the old ones.
func TestIndexEmbedRefusesAnOlderRecipe(t *testing.T) {
	const pid = "proj-stale-recipe"

	t.Run("a recorded older recipe", func(t *testing.T) {
		store := recipeTestStore(t)
		entity, err := store.CreateEntity("alreadyEmbedded", "function", pid)
		if err != nil {
			t.Fatalf("CreateEntity: %v", err)
		}
		if err := store.SetEmbedding(entity.ID, pid, make([]float32, 1536)); err != nil {
			t.Fatalf("SetEmbedding: %v", err)
		}
		if err := store.SetMeta(kglib.KGMeta{
			ProjectID:        pid,
			EmbedModel:       "m1",
			EmbedTextVersion: "0-older-than-anything",
		}); err != nil {
			t.Fatalf("SetMeta: %v", err)
		}

		err = embedAfterIndex(store, pid, t.TempDir())
		if err == nil {
			t.Fatal("--embed proceeded on an older recipe; it would add new vectors beside " +
				"old-recipe ones and leave the graph needing a rebuild anyway")
		}
		if !strings.Contains(err.Error(), "0-older-than-anything") {
			t.Errorf("error does not name the recipe the vectors were built from: %v", err)
		}
		if !strings.Contains(err.Error(), "--reset") {
			t.Errorf("error does not name the command that fixes it: %v", err)
		}
	})

	t.Run("pre-stamp vectors", func(t *testing.T) {
		store := recipeTestStore(t)
		entity, err := store.CreateEntity("alreadyEmbedded", "function", pid)
		if err != nil {
			t.Fatalf("CreateEntity: %v", err)
		}
		if err := store.SetEmbedding(entity.ID, pid, make([]float32, 1536)); err != nil {
			t.Fatalf("SetEmbedding: %v", err)
		}
		// Entity vectors, meta row present, recipe field empty: a graph
		// embedded before the stamp existed.
		if err := store.SetMeta(kglib.KGMeta{ProjectID: pid, EmbedModel: "m1"}); err != nil {
			t.Fatalf("SetMeta: %v", err)
		}

		err = embedAfterIndex(store, pid, t.TempDir())
		if err == nil {
			t.Fatal("--embed proceeded on pre-stamp vectors")
		}
		if !strings.Contains(err.Error(), "--reset") {
			t.Errorf("error does not name the command that fixes it: %v", err)
		}
		// The message must not read as though a recipe were recorded, since
		// none is. Worded from Recorded == "" with Stale set.
		if strings.Contains(err.Error(), "from recipe  ") {
			t.Errorf("the message has an empty recipe where a name should be: %v", err)
		}
	})
}

// A graph with nothing embedded must not be refused: there is no older recipe,
// and this is the case --embed exists for -- a project indexed for the first
// time, made searchable in one command.
func TestIndexEmbedDoesNotRefuseAFreshGraph(t *testing.T) {
	const pid = "proj-fresh-recipe"
	store := recipeTestStore(t)
	if _, err := store.CreateEntity("brandNew", "function", pid); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}

	// No model is configured in this environment, so the run gets as far as
	// resolving one and then refuses for THAT reason. Which is the assertion:
	// the recipe check let it through.
	t.Setenv("KNOWLEDGE_EMBED_MODEL", "")
	t.Setenv("KG_HOME", t.TempDir())

	err := embedAfterIndex(store, pid, t.TempDir())
	if err == nil {
		return // a model was resolvable; the recipe check still let it through
	}
	if strings.Contains(err.Error(), "--reset") || strings.Contains(err.Error(), "recipe") {
		t.Errorf("a fresh graph was refused for its recipe: %v", err)
	}
}

// The index-time notice must stay silent on a fully embedded project.
//
// A line that appears after every index, including the ones with nothing to
// report, is a line its reader learns to skip — and then misses the run where
// it mattered.
func TestUnembeddedNotice(t *testing.T) {
	if got := unembeddedNotice(0, 0); got != "" {
		t.Errorf("unembeddedNotice(0, 0) = %q, want silence", got)
	}
	for _, c := range []struct{ entities, observations int }{{1, 0}, {0, 1}, {12, 3}} {
		got := unembeddedNotice(c.entities, c.observations)
		if got == "" {
			t.Errorf("unembeddedNotice(%d, %d) said nothing", c.entities, c.observations)
			continue
		}
		if !strings.Contains(got, "kg embed") {
			t.Errorf("notice does not name the command that fixes it: %q", got)
		}
	}
	// Singular and plural both read correctly; the counts are the whole content
	// of this line.
	if got := unembeddedNotice(1, 1); !strings.Contains(got, "1 entity ") || !strings.Contains(got, "1 observation ") {
		t.Errorf("singular forms wrong: %q", got)
	}
	if got := unembeddedNotice(2, 2); !strings.Contains(got, "2 entities ") || !strings.Contains(got, "2 observations ") {
		t.Errorf("plural forms wrong: %q", got)
	}
}

// --embed must not imply --reset, and must not ask for a provider it does not
// need.
//
// Both follow from one observable: on a graph that is already fully embedded
// under the current recipe there is nothing to do, so the run returns cleanly
// WITHOUT resolving a model. If --embed implied --reset it would skip the
// nothing-to-do check, resolve a model in order to rebuild, and fail here for
// want of one — after having cleared every vector in a graph that was fine.
//
// Measured: without this, flipping the reset argument to true went uncaught.
func TestIndexEmbedNeitherResetsNorAsksForAModelWhenIdle(t *testing.T) {
	const pid = "proj-idle-embed"
	store := recipeTestStore(t)

	entity, err := store.CreateEntity("alreadyEmbedded", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	if err := store.SetEmbedding(entity.ID, pid, make([]float32, 1536)); err != nil {
		t.Fatalf("SetEmbedding: %v", err)
	}
	obs, err := store.CreateObservation(entity.ID, "prose", pid)
	if err != nil {
		t.Fatalf("CreateObservation: %v", err)
	}
	// CreateObservation cleared the parent, which is the point of this PR; put
	// the vector back so the graph really is fully embedded.
	if err := store.SetEmbedding(entity.ID, pid, make([]float32, 1536)); err != nil {
		t.Fatalf("SetEmbedding: %v", err)
	}
	if err := store.SetObservationEmbedding(obs.ID, pid, make([]float32, 1536)); err != nil {
		t.Fatalf("SetObservationEmbedding: %v", err)
	}
	if err := store.SetMeta(kglib.KGMeta{
		ProjectID:        pid,
		EmbedModel:       "m1",
		EmbedTextVersion: currentEmbedTextRecipe(t, store, pid),
	}); err != nil {
		t.Fatalf("SetMeta: %v", err)
	}

	// Nothing nameable anywhere: if the run tries to resolve a model, it fails.
	t.Setenv("KNOWLEDGE_EMBED_MODEL", "")
	t.Setenv("KG_HOME", t.TempDir())

	if err := embedAfterIndex(store, pid, t.TempDir()); err != nil {
		t.Fatalf("--embed on an already-embedded graph: %v\n"+
			"Nothing needed embedding, so nothing should have been resolved. An error here "+
			"means the run went looking for a provider — which only the --reset path does, "+
			"and that path clears every vector first", err)
	}

	// And the vectors are still there.
	pending, err := store.GetUnembeddedEntities(pid)
	if err != nil {
		t.Fatalf("GetUnembeddedEntities: %v", err)
	}
	for i := range pending {
		if pending[i].ID == entity.ID {
			t.Fatal("--embed cleared an existing vector: it behaved as --reset, which " +
				"discards work the user did not ask to discard")
		}
	}
}

// currentEmbedTextRecipe reads the recipe this build writes, which kglib keeps
// unexported — EmbedTextRecipeState is the only thing that reports it.
func currentEmbedTextRecipe(t *testing.T, store *knowledge.Store, projectID string) string {
	t.Helper()
	state, err := store.EmbedTextRecipeState(projectID)
	if err != nil {
		t.Fatalf("EmbedTextRecipeState: %v", err)
	}
	return state.Current
}

// --embed and --no-embed ask for opposite things, so passing both is a usage
// error rather than a preference.
//
// The switch in runIndex tests --embed first, so before this was marked the
// pair embedded and silently ignored the flag that said not to -- the worst
// available reading of an ambiguous invocation, since --no-embed exists
// precisely for someone who must not touch a provider.
func TestIndexEmbedFlagsAreMutuallyExclusive(t *testing.T) {
	flags := indexCmd.Flags()
	t.Cleanup(func() {
		// These are package-level flags on a package-level command, so the
		// state has to go back exactly as it was for every other test here.
		for _, name := range []string{"embed", "no-embed"} {
			if err := flags.Set(name, "false"); err != nil {
				t.Fatalf("reset --%s: %v", name, err)
			}
			flags.Lookup(name).Changed = false
		}
		indexEmbed, indexNoEmbed = false, false
	})

	for _, name := range []string{"embed", "no-embed"} {
		if err := flags.Set(name, "true"); err != nil {
			t.Fatalf("set --%s: %v", name, err)
		}
	}

	err := indexCmd.ValidateFlagGroups()
	if err == nil {
		t.Fatal("--embed and --no-embed together were accepted; the run would embed and " +
			"ignore --no-embed entirely")
	}
	for _, want := range []string{"embed", "no-embed"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name --%s, so it does not say what to drop", err, want)
		}
	}
}
