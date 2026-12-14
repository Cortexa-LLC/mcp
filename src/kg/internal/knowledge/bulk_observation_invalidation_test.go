package knowledge

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestBulkObservationLoadInvalidatesParentVectors pins the guard on the path
// that does NOT go through Store.CreateObservation.
//
// The indexer COPYs observation nodes and edges straight in, so the parent
// invalidation CreateObservation performs is skipped entirely here. That
// divergence is the hazard worth a test of its own: every single-row test in
// the suite passes while the bulk path silently leaves thousands of entity
// vectors describing text those entities no longer have.
func TestBulkObservationLoadInvalidatesParentVectors(t *testing.T) {
	const pid = "proj1"
	dbPath := filepath.Join(t.TempDir(), "test.db")
	store, err := OpenStore(dbPath)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	parent, err := store.CreateEntity("README.md", "file", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	bystander, err := store.CreateEntity("untouched.md", "file", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}

	embedded := func(entityID string) bool {
		t.Helper()
		pending, err := store.GetUnembeddedEntities(pid)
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

	for _, id := range []string{parent.ID, bystander.ID} {
		if err := store.SetEmbedding(id, pid, make([]float32, 1536)); err != nil {
			t.Fatalf("SetEmbedding: %v", err)
		}
		if !embedded(id) {
			t.Fatalf("entity %s reads as un-embedded right after SetEmbedding", id)
		}
	}

	// Two observations on the one parent, so the loader's duplicate parent ids
	// are exercised the way an indexed multi-section document produces them.
	obs := []obsRecord{
		{id: uuid.New().String(), entityID: parent.ID, content: "first section", created: time.Now().UTC(), projectID: pid},
		{id: uuid.New().String(), entityID: parent.ID, content: "second section", created: time.Now().UTC(), projectID: pid},
	}
	if err := bulkLoadExecObservations(store, obs); err != nil {
		t.Fatalf("bulkLoadExecObservations: %v", err)
	}

	if embedded(parent.ID) {
		t.Error("the bulk path left the parent's vector in place: it describes text the entity no longer has")
	}
	if !embedded(bystander.ID) {
		t.Error("the bulk path cleared an entity that gained no observation")
	}
}

// A post-COPY invalidation failure must not look like "nothing was written".
//
// The two failures bulkLoadExecObservations can report need opposite
// responses. A COPY failure happens before anything commits, so retrying
// row-by-row is right. The invalidation runs AFTER both COPYs commit, so the
// same retry inserts a second copy of every observation — and CreateObservation
// mints a fresh UUID per call with no dedup, making each duplicate a
// fully-functional observation nothing reconciles. The sentinel is what lets a
// caller tell them apart.
func TestBulkObservationLoadReportsAPostCommitInvalidationDistinctly(t *testing.T) {
	const pid = "proj-post-commit"
	store, err := OpenStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	parent, err := store.CreateEntity("README.md", "file", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}

	// Break the invalidation while leaving the COPY path working.
	r, err := store.Query("ALTER TABLE Entity DROP embedding")
	if err != nil {
		t.Fatalf("drop embedding column: %v", err)
	}
	r.Close()
	if err := store.InvalidateEntityEmbeddings(pid, parent.ID); err == nil {
		t.Fatal("fixture invalid: InvalidateEntityEmbeddings still succeeds, so the " +
			"post-commit branch is never reached")
	}

	obs := []obsRecord{
		{id: uuid.New().String(), entityID: parent.ID, content: "first section", created: time.Now().UTC(), projectID: pid},
		{id: uuid.New().String(), entityID: parent.ID, content: "second section", created: time.Now().UTC(), projectID: pid},
	}
	err = bulkLoadExecObservations(store, obs)
	if err == nil {
		t.Fatal("the invalidation failure was not reported at all")
	}
	if !errors.Is(err, ErrObservationsWrittenVectorsStale) {
		t.Errorf("error does not carry the written-but-stale sentinel, so a caller cannot "+
			"tell it from a COPY failure and will duplicate the whole batch: %v", err)
	}

	// And the rows really are there, exactly once — which is what makes the
	// row-by-row retry a duplication rather than a repair.
	stored, err := store.GetObservations(parent.ID, pid)
	if err != nil {
		t.Fatalf("GetObservations: %v", err)
	}
	if len(stored) != 2 {
		t.Errorf("got %d observations, want the 2 the COPY committed", len(stored))
	}
}

// loadObservations is where the distinction is acted on: it must not retry a
// batch that is already written.
func TestLoadObservationsDoesNotDuplicateAWrittenBatch(t *testing.T) {
	const pid = "proj-no-dupes"
	store, err := OpenStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	parent, err := store.CreateEntity("app.log", "file", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	r, err := store.Query("ALTER TABLE Entity DROP embedding")
	if err != nil {
		t.Fatalf("drop embedding column: %v", err)
	}
	r.Close()

	obs := []obsRecord{
		{id: uuid.New().String(), entityID: parent.ID, content: "line one", created: time.Now().UTC(), projectID: pid},
		{id: uuid.New().String(), entityID: parent.ID, content: "line two", created: time.Now().UTC(), projectID: pid},
	}
	loadObservations(store, obs, pid, "test observations")

	stored, err := store.GetObservations(parent.ID, pid)
	if err != nil {
		t.Fatalf("GetObservations: %v", err)
	}
	if len(stored) != 2 {
		t.Errorf("got %d observations, want 2. More than 2 means the row-by-row fallback "+
			"ran over a batch the COPY had already committed, duplicating every row",
			len(stored))
	}
}

// The ordinary path must not retry either. This is the case that matters most
// — every successful bulk load in every index run goes through it — and the
// one the failure-path tests above cannot reach, since they force an error.
//
// Measured: without this, removing loadObservations' success early-return went
// uncaught, which would have duplicated every observation of every index.
func TestLoadObservationsDoesNotDuplicateOnSuccess(t *testing.T) {
	const pid = "proj-happy-path"
	store, err := OpenStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	parent, err := store.CreateEntity("app.log", "file", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	obs := []obsRecord{
		{id: uuid.New().String(), entityID: parent.ID, content: "line one", created: time.Now().UTC(), projectID: pid},
		{id: uuid.New().String(), entityID: parent.ID, content: "line two", created: time.Now().UTC(), projectID: pid},
	}
	loadObservations(store, obs, pid, "test observations")

	stored, err := store.GetObservations(parent.ID, pid)
	if err != nil {
		t.Fatalf("GetObservations: %v", err)
	}
	if len(stored) != 2 {
		t.Errorf("got %d observations, want 2 — a successful bulk load must not also run "+
			"the row-by-row path", len(stored))
	}
}
