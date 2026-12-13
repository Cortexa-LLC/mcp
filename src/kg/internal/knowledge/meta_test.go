package knowledge

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// gitRun runs git in dir with identity config flags so commits work in
// environments with no global git config, and with signing/hooks disabled so
// a developer's global commit.gpgsign or core.hooksPath cannot break tests.
func gitRun(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-C", dir,
		"-c", "user.email=t@t", "-c", "user.name=t",
		"-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)
	out, err := exec.Command("git", full...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newTestGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitRun(t, dir, "init")
	gitRun(t, dir, "commit", "-m", "initial", "--allow-empty")
	return dir
}

func newMetaTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := OpenStore(filepath.Join(t.TempDir(), "knowledge.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func TestStampMetaGitRepo(t *testing.T) {
	repo := newTestGitRepo(t)
	head := gitRun(t, repo, "rev-parse", "HEAD")
	store := newMetaTestStore(t)

	meta, err := StampMeta(store, "proj", repo, "1.2.3")
	if err != nil {
		t.Fatalf("StampMeta: %v", err)
	}
	if meta.Commit != head {
		t.Errorf("Commit = %q, want HEAD %q", meta.Commit, head)
	}
	if meta.Dirty {
		t.Error("clean repo stamped as dirty")
	}
	if time.Since(meta.IndexedAt) > time.Minute || meta.IndexedAt.After(time.Now().UTC().Add(time.Second)) {
		t.Errorf("IndexedAt not recent: %v", meta.IndexedAt)
	}
	if meta.KGVersion != "1.2.3" {
		t.Errorf("KGVersion = %q, want 1.2.3", meta.KGVersion)
	}

	got, err := store.GetMeta("proj")
	if err != nil {
		t.Fatalf("GetMeta: %v", err)
	}
	if got == nil {
		t.Fatal("GetMeta returned nil after StampMeta")
	}
	if got.Commit != meta.Commit || got.Dirty != meta.Dirty || got.KGVersion != meta.KGVersion {
		t.Errorf("stored stamp mismatch: got %+v, stamped %+v", got, meta)
	}
}

func TestStampMetaDirty(t *testing.T) {
	repo := newTestGitRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "untracked.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatalf("write untracked file: %v", err)
	}
	store := newMetaTestStore(t)

	meta, err := StampMeta(store, "proj", repo, "dev")
	if err != nil {
		t.Fatalf("StampMeta: %v", err)
	}
	if !meta.Dirty {
		t.Error("repo with untracked file should stamp as dirty")
	}
}

func TestStampMetaNonGit(t *testing.T) {
	dir := t.TempDir()
	store := newMetaTestStore(t)

	meta, err := StampMeta(store, "proj", dir, "dev")
	if err != nil {
		t.Fatalf("StampMeta on non-git dir: %v", err)
	}
	if meta.Commit != "" || meta.RepoURL != "" {
		t.Errorf("non-git stamp should have empty commit/repo, got %+v", meta)
	}
}

func TestGitAheadCount(t *testing.T) {
	repo := newTestGitRepo(t)
	first := gitRun(t, repo, "rev-parse", "HEAD")
	gitRun(t, repo, "commit", "-m", "second", "--allow-empty")

	n, err := GitAheadCount(repo, first)
	if err != nil {
		t.Fatalf("GitAheadCount: %v", err)
	}
	if n != 1 {
		t.Errorf("GitAheadCount = %d, want 1", n)
	}

	if _, err := GitAheadCount(repo, "0000000000000000000000000000000000000000"); err == nil {
		t.Error("expected an error for a commit unknown to local history")
	}
}

// `kg index` must not erase the embed-text recipe.
//
// StampMeta builds a fresh KGMeta and SetMeta is a DELETE followed by a
// CREATE, so every field StampMeta does not set is dropped. That is harmless
// for the fields it owns — it recomputes all of them — but EmbedTextVersion
// describes the stored vectors, which an index run knows nothing about and
// does not touch.
//
// Erasing it is silent and permanent: an embed run records the recipe only
// when the graph held no entity vectors to begin with, so a blanked stamp on
// an embedded graph stays blank until the next `kg embed --reset`. A graph
// correctly embedded under the current recipe would forget it, `kg meta` would
// report "unknown" and recommend a rebuild it does not need, and the next
// recipe change would go unreported. index → embed → index → embed is the
// ordinary workflow.
func TestStampMetaPreservesTheEmbedTextRecipe(t *testing.T) {
	store := newMetaTestStore(t)
	defer store.Close()
	repo := newTestGitRepo(t)
	const pid = "proj-recipe"

	if err := store.SetMeta(KGMeta{ProjectID: pid, EmbedTextVersion: "2"}); err != nil {
		t.Fatalf("SetMeta: %v", err)
	}

	if _, err := StampMeta(store, pid, repo, "1.2.3"); err != nil {
		t.Fatalf("StampMeta: %v", err)
	}

	meta, err := store.GetMeta(pid)
	if err != nil {
		t.Fatalf("GetMeta: %v", err)
	}
	if meta == nil {
		t.Fatal("GetMeta returned no stamp after StampMeta")
	}
	if meta.EmbedTextVersion != "2" {
		t.Errorf("EmbedTextVersion = %q after an index run, want %q preserved. An index "+
			"does not rebuild vectors, so it cannot know their recipe and must not "+
			"overwrite the record of it. Nothing re-derives this field -- an embed run "+
			"records it only for a graph that held no entity vectors to begin with -- so "+
			"blanking it makes a graph that is already current report its recipe as "+
			"unknown and recommend a rebuild it does not need, and leaves the next "+
			"recipe change unreported entirely",
			meta.EmbedTextVersion, "2")
	}
	// The fields StampMeta does own must still be written.
	if meta.KGVersion != "1.2.3" {
		t.Errorf("KGVersion = %q, want %q", meta.KGVersion, "1.2.3")
	}
	if meta.IndexedAt.IsZero() {
		t.Error("IndexedAt is zero; StampMeta must still record the index time")
	}
}

// `kg index` must not erase — or rewrite — the record of which model built a
// graph's vectors.
//
// The same full-row replace as above, on the field the mixing guard reasons
// from. checkEmbedModel reads an empty EmbedModel as "nothing to contradict"
// and returns nil without even asking whether the graph holds vectors, so a
// blanked stamp lets the next `kg embed` write a second model's vectors in
// beside the first — silently, which is the failure the stamp exists to
// prevent.
//
// Rewriting it from the environment is the same hole with one more step: a
// stamp overwritten to match the model about to run makes the guard see two
// values that agree, and it mixes just as silently while the evidence of what
// actually built the vectors is gone. An index run neither builds nor inspects
// vectors, so it has learned nothing that could justify either write. The
// environment seeds the stamp only for a graph with no model recorded at all.
func TestStampMetaPreservesTheEmbedModel(t *testing.T) {
	const stamped = "ollama:bge-m3"

	// A recorded model survives an index run with nothing in the environment.
	t.Run("with no model in the environment", func(t *testing.T) {
		store := newMetaTestStore(t)
		repo := newTestGitRepo(t)
		const pid = "proj-model-unset"
		t.Setenv("KNOWLEDGE_EMBED_MODEL", "")

		if err := store.SetMeta(KGMeta{ProjectID: pid, EmbedModel: stamped}); err != nil {
			t.Fatalf("SetMeta: %v", err)
		}
		if _, err := StampMeta(store, pid, repo, "1.2.3"); err != nil {
			t.Fatalf("StampMeta: %v", err)
		}

		meta := readBackMeta(t, store, pid)
		if meta.EmbedModel != stamped {
			t.Errorf("EmbedModel = %q after an index run, want %q preserved. An index "+
				"does not build or inspect vectors, so it cannot know which model made "+
				"them and must not drop the record of it. checkEmbedModel reads an empty "+
				"stamp as nothing to contradict and returns nil without checking whether "+
				"the graph holds vectors at all, so the next `kg embed` writes a second "+
				"model's vectors in beside the first with no warning and no refusal",
				meta.EmbedModel, stamped)
		}
		// The fields StampMeta does own must still be written.
		if meta.KGVersion != "1.2.3" {
			t.Errorf("KGVersion = %q, want %q", meta.KGVersion, "1.2.3")
		}
		if meta.IndexedAt.IsZero() {
			t.Error("IndexedAt is zero; StampMeta must still record the index time")
		}
	})

	// And survives one with a DIFFERENT model in the environment, which is the
	// half a "only write when the env var is set" fix would miss.
	t.Run("with a different model in the environment", func(t *testing.T) {
		store := newMetaTestStore(t)
		repo := newTestGitRepo(t)
		const pid = "proj-model-env"
		t.Setenv("KNOWLEDGE_EMBED_MODEL", "text-embedding-3-small")

		if err := store.SetMeta(KGMeta{ProjectID: pid, EmbedModel: stamped}); err != nil {
			t.Fatalf("SetMeta: %v", err)
		}
		if _, err := StampMeta(store, pid, repo, "1.2.3"); err != nil {
			t.Fatalf("StampMeta: %v", err)
		}

		meta := readBackMeta(t, store, pid)
		if meta.EmbedModel != stamped {
			t.Errorf("EmbedModel = %q after an index run, want %q kept. The environment "+
				"says nothing about which model built the vectors already stored, and "+
				"overwriting the stamp with the one about to run is worse than blanking "+
				"it: checkEmbedModel then compares a stamp that matches the new model, "+
				"stops refusing, and mixes two models' vectors silently -- having "+
				"destroyed the only evidence of what the first model was",
				meta.EmbedModel, stamped)
		}
	})

	// The seeding case, which is what the environment is still read for: a
	// graph with no model recorded has nothing to protect.
	t.Run("seeds a graph with no model recorded", func(t *testing.T) {
		store := newMetaTestStore(t)
		repo := newTestGitRepo(t)
		const pid = "proj-model-seed"
		t.Setenv("KNOWLEDGE_EMBED_MODEL", "text-embedding-3-small")

		if _, err := StampMeta(store, pid, repo, "1.2.3"); err != nil {
			t.Fatalf("StampMeta: %v", err)
		}

		meta := readBackMeta(t, store, pid)
		if meta.EmbedModel != "text-embedding-3-small" {
			t.Errorf("EmbedModel = %q, want the environment's %q stamped. Protecting a "+
				"recorded model must not stop a graph that has none from recording one",
				meta.EmbedModel, "text-embedding-3-small")
		}
	})
}

func readBackMeta(t *testing.T, store *Store, projectID string) *KGMeta {
	t.Helper()
	meta, err := store.GetMeta(projectID)
	if err != nil {
		t.Fatalf("GetMeta: %v", err)
	}
	if meta == nil {
		t.Fatal("GetMeta returned no stamp after StampMeta")
	}
	return meta
}
