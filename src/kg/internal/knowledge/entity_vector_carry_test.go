package knowledge

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const carryProject = "carry-project"

// carryFixture indexes a one-file tree and returns the store, the indexer, and
// the id the tree-sitter indexer derives for func F — stable by construction,
// which is what makes carrying a vector across a rebuild possible at all.
func carryFixture(t *testing.T) (*Store, *Indexer, string) {
	t.Helper()
	tmpDir := t.TempDir()
	srcDir := filepath.Join(tmpDir, "src")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "a.go"), []byte("package p\n\nfunc F() {}\n"), 0o644); err != nil {
		t.Fatalf("write source: %v", err)
	}
	store, err := OpenStore(filepath.Join(tmpDir, "test.db"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })

	idx, err := NewIndexer(store, carryProject, srcDir)
	if err != nil {
		t.Fatalf("NewIndexer: %v", err)
	}
	if _, err := idx.Index(); err != nil {
		t.Fatalf("first Index: %v", err)
	}
	const id = "function:a.go:F"
	if _, err := store.GetEntity(id, carryProject); err != nil {
		t.Fatalf("fixture did not index %s: %v", id, err)
	}
	return store, idx, id
}

func hasEntityVector(t *testing.T, store *Store, entityID string) bool {
	t.Helper()
	pending, err := store.GetUnembeddedEntities(carryProject)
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

// A re-index keeps the vectors of entities it rebuilds unchanged.
//
// This is the cost that made `kg index` and `kg embed` feel like they should
// be one command: the clear deleted every code-derived entity and the
// replacements were born with a NULL embedding, so `index → embed → index`
// returned to zero vectors and the next embed paid for the whole graph again.
// The provenance stamp survived, so the graph reported a model and a recipe
// while holding nothing.
func TestReindexKeepsEntityVectors(t *testing.T) {
	store, idx, id := carryFixture(t)

	if err := store.SetEmbedding(id, carryProject, make([]float32, 1536)); err != nil {
		t.Fatalf("SetEmbedding: %v", err)
	}
	if !hasEntityVector(t, store, id) {
		t.Fatal("fixture invalid: the entity has no vector to carry")
	}

	if _, err := idx.Index(); err != nil {
		t.Fatalf("re-Index: %v", err)
	}

	if _, err := store.GetEntity(id, carryProject); err != nil {
		t.Fatalf("the re-index did not recreate %s: %v", id, err)
	}
	if !hasEntityVector(t, store, id) {
		t.Error("the re-index discarded the entity's vector; its name and type are " +
			"unchanged and it holds no observations, so the text behind that vector is " +
			"byte-for-byte what it was")
	}
}

// An entity that HAS observations is not carried.
//
// Its observations are deleted by the clear and rewritten by the walk, so
// whether the new set produces the same text is not answerable before the walk
// runs. The mirror case is what makes this strict rather than cautious: an
// entity whose observations are all REMOVED by a re-index would otherwise keep
// a vector built from prose that no longer exists, and because no observation
// is written for it, nothing would ever invalidate it.
func TestReindexDoesNotKeepVectorsOfEntitiesWithObservations(t *testing.T) {
	store, idx, id := carryFixture(t)

	if _, err := store.CreateObservation(id, "a note about F", carryProject); err != nil {
		t.Fatalf("CreateObservation: %v", err)
	}
	if err := store.SetEmbedding(id, carryProject, make([]float32, 1536)); err != nil {
		t.Fatalf("SetEmbedding: %v", err)
	}
	if !hasEntityVector(t, store, id) {
		t.Fatal("fixture invalid: the entity has no vector")
	}

	if _, err := idx.Index(); err != nil {
		t.Fatalf("re-Index: %v", err)
	}
	if hasEntityVector(t, store, id) {
		t.Error("an entity with observations kept its vector across a re-index; the prose " +
			"that vector was built from was deleted and rewritten, and an entity whose " +
			"observations are removed entirely would keep a vector describing text that " +
			"no longer exists, with nothing left to invalidate it")
	}
}

// --wipe discards everything, vectors included.
//
// It exists to leave nothing behind; carrying vectors through it would make it
// a partial wipe with an invisible exception.
func TestWipeDoesNotKeepEntityVectors(t *testing.T) {
	store, idx, id := carryFixture(t)

	if err := store.SetEmbedding(id, carryProject, make([]float32, 1536)); err != nil {
		t.Fatalf("SetEmbedding: %v", err)
	}
	idx.SetWipe(true)
	if _, err := idx.Index(); err != nil {
		t.Fatalf("re-Index --wipe: %v", err)
	}
	if hasEntityVector(t, store, id) {
		t.Error("--wipe kept a vector; it is documented as clearing ALL project data")
	}
}

// carriedVectorFor is the decision itself, enumerated here because a wrong
// answer is a vector describing text the entity does not have.
func TestCarriedVectorFor(t *testing.T) {
	idx := &Indexer{carriedVectors: map[string]CarriedEntityVector{
		"function:a.go:F": {Name: "F", Type: "function", Embedding: []float32{0.5}},
		"function:a.go:G": {Name: "G", Type: "function", Embedding: nil},
	}}

	cases := []struct {
		name string
		rec  entityRecord
		want bool
	}{
		{"an exact match is carried",
			entityRecord{ID: "function:a.go:F", Name: "F", Type: "function"}, true},
		{"an unknown id is not carried",
			entityRecord{ID: "function:a.go:Z", Name: "Z", Type: "function"}, false},
		{"a changed name is not carried",
			entityRecord{ID: "function:a.go:F", Name: "Renamed", Type: "function"}, false},
		{"a changed type is not carried",
			entityRecord{ID: "function:a.go:F", Name: "F", Type: "type"}, false},
		{"an empty stored vector is not carried",
			entityRecord{ID: "function:a.go:G", Name: "G", Type: "function"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := idx.carriedVectorFor(c.rec)
			if (len(got) > 0) != c.want {
				t.Errorf("carriedVectorFor(%+v) = %v, want carried=%v", c.rec, got, c.want)
			}
		})
	}

	// A nil map is the ordinary state when the snapshot failed or was skipped,
	// and must read as "carry nothing" rather than panicking an index run.
	empty := &Indexer{}
	if got := empty.carriedVectorFor(entityRecord{ID: "function:a.go:F", Name: "F", Type: "function"}); len(got) > 0 {
		t.Errorf("a nil snapshot carried something: %v", got)
	}
}

// The COPY row must report carrying honestly, and must leave an UNTYPED nil
// where there is no vector.
//
// Both halves exist because of the same shipped bug: a []float32(nil) in a
// map[string]any is an interface carrying a type, so testing the map entry
// against nil reported every absent vector as carried. A fresh index announced
// "Vectors kept: 3" over a graph that had never been embedded.
func TestEntityCopyRowReportsCarryingHonestly(t *testing.T) {
	idx := &Indexer{carriedVectors: map[string]CarriedEntityVector{
		"function:a.go:F": {Name: "F", Type: "function", Embedding: []float32{0.5}},
	}}

	t.Run("nothing carried", func(t *testing.T) {
		row, carried := idx.entityCopyRow(entityRecord{ID: "function:a.go:Z", Name: "Z", Type: "function"})
		if carried {
			t.Error("reported a carried vector for an entity that has none")
		}
		if row["embedding"] != nil {
			t.Errorf("embedding = %#v, want an untyped nil. A typed nil here is what made "+
				"the count lie, and only an untyped nil marshals to the JSON null that "+
				"leaves the column NULL", row["embedding"])
		}
	})

	t.Run("carried", func(t *testing.T) {
		row, carried := idx.entityCopyRow(entityRecord{ID: "function:a.go:F", Name: "F", Type: "function"})
		if !carried {
			t.Error("did not report carrying a vector that was carried")
		}
		if row["embedding"] == nil {
			t.Error("the carried vector did not reach the row")
		}
	})
}

// The "Vectors kept" line says nothing when nothing was kept.
//
// It is printed from each write path after that path has actually written,
// rather than once while the payload is being built: COPY is all-or-nothing,
// but the row-by-row fallback warns past an individual SetEmbedding failure
// and carries on, so the two paths can preserve different numbers and a
// summary taken before either ran can overstate both.
func TestReportCarriedVectorsSaysNothingWhenNoneWereKept(t *testing.T) {
	for _, n := range []int{0, -1} {
		if out := captureStdout(t, func() { reportCarriedVectors(n) }); out != "" {
			t.Errorf("reportCarriedVectors(%d) printed %q, want silence", n, out)
		}
	}
	out := captureStdout(t, func() { reportCarriedVectors(7) })
	if !strings.Contains(out, "7") {
		t.Errorf("reportCarriedVectors(7) = %q, want it to name the count", out)
	}
}
