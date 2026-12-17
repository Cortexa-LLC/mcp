package kglib

import "testing"

// The same corpus must fingerprint the same twice. Everything else here rests
// on that: a digest that moved on its own would condemn every comparison as
// incomparable and the line would stop being read.
func TestCorpusFingerprintIsStableAcrossCalls(t *testing.T) {
	const pid = "proj-fp-stable"
	store := setupTestStore(t)
	defer store.Close()

	if _, err := store.CreateEntity("Alpha", "function", pid); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	first, err := store.CorpusFingerprint(pid)
	if err != nil {
		t.Fatalf("CorpusFingerprint: %v", err)
	}
	second, err := store.CorpusFingerprint(pid)
	if err != nil {
		t.Fatalf("CorpusFingerprint: %v", err)
	}
	if first != second {
		t.Errorf("fingerprint moved with no change: %+v then %+v", first, second)
	}
	if first.Digest == "" {
		t.Error("digest is empty for a non-empty graph")
	}
}

// Adding an entity must change the digest. This is the drift that was actually
// observed: another process recording a note adds an entity, that entity can
// take a slot on a result page, and the measurement moves.
func TestCorpusFingerprintChangesWhenAnEntityIsAdded(t *testing.T) {
	const pid = "proj-fp-add"
	store := setupTestStore(t)
	defer store.Close()

	if _, err := store.CreateEntity("Alpha", "function", pid); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	before, err := store.CorpusFingerprint(pid)
	if err != nil {
		t.Fatalf("CorpusFingerprint: %v", err)
	}

	if _, err := store.CreateEntity("Beta", "topic", pid); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	after, err := store.CorpusFingerprint(pid)
	if err != nil {
		t.Fatalf("CorpusFingerprint: %v", err)
	}

	if after.Entities != before.Entities+1 {
		t.Errorf("entity count %d -> %d, want +1", before.Entities, after.Entities)
	}
	if after.Digest == before.Digest {
		t.Error("digest unchanged after adding an entity")
	}
}

// THE CASE COUNTS ALONE CANNOT CATCH, and the reason the digest exists: one
// entity removed and one added leaves both counts identical while changing
// what a search can return.
func TestCorpusFingerprintCatchesAnEqualAddAndDelete(t *testing.T) {
	const pid = "proj-fp-swap"
	store := setupTestStore(t)
	defer store.Close()

	keep, err := store.CreateEntity("Keep", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	doomed, err := store.CreateEntity("Doomed", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	before, err := store.CorpusFingerprint(pid)
	if err != nil {
		t.Fatalf("CorpusFingerprint: %v", err)
	}

	if err := store.DeleteEntity(doomed.ID, pid); err != nil {
		t.Fatalf("DeleteEntity: %v", err)
	}
	if _, err := store.CreateEntity("Replacement", "function", pid); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	after, err := store.CorpusFingerprint(pid)
	if err != nil {
		t.Fatalf("CorpusFingerprint: %v", err)
	}

	if after.Entities != before.Entities {
		t.Fatalf("precondition: counts should match, %d vs %d",
			before.Entities, after.Entities)
	}
	if after.Digest == before.Digest {
		t.Error("digest unchanged after an equal add and delete -- counts alone " +
			"would call these the same corpus, which is why the digest exists")
	}
	_ = keep
}

// Scoped to the project. A fingerprint that moved because an unrelated project
// was indexed would condemn comparisons that are perfectly valid.
func TestCorpusFingerprintIsScopedToTheProject(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	if _, err := store.CreateEntity("Mine", "function", "proj-fp-a"); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	before, err := store.CorpusFingerprint("proj-fp-a")
	if err != nil {
		t.Fatalf("CorpusFingerprint: %v", err)
	}

	if _, err := store.CreateEntity("Theirs", "function", "proj-fp-b"); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	after, err := store.CorpusFingerprint("proj-fp-a")
	if err != nil {
		t.Fatalf("CorpusFingerprint: %v", err)
	}
	if after != before {
		t.Errorf("another project's entity moved this one's fingerprint: %+v -> %+v",
			before, after)
	}
}

// Observations are counted but deliberately not hashed: editing one changes
// nothing about which rows a ranking can reach, and a digest that moved for it
// would raise a false alarm in the one line a reader trusts.
func TestCorpusFingerprintCountsObservationsWithoutHashingThem(t *testing.T) {
	const pid = "proj-fp-obs"
	store := setupTestStore(t)
	defer store.Close()

	ent, err := store.CreateEntity("Host", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	before, err := store.CorpusFingerprint(pid)
	if err != nil {
		t.Fatalf("CorpusFingerprint: %v", err)
	}

	if _, err := store.CreateObservation(ent.ID, "a note", pid); err != nil {
		t.Fatalf("CreateObservation: %v", err)
	}
	after, err := store.CorpusFingerprint(pid)
	if err != nil {
		t.Fatalf("CorpusFingerprint: %v", err)
	}

	if after.Observations != before.Observations+1 {
		t.Errorf("observation count %d -> %d, want +1",
			before.Observations, after.Observations)
	}
	if after.Digest != before.Digest {
		t.Error("digest moved for an observation, which does not change which " +
			"entities a ranking can reach")
	}
}

// An empty project fingerprints without error. The eval opens before it knows
// whether the graph holds anything, and an error here would read as a broken
// database rather than an empty one.
func TestCorpusFingerprintOnAnEmptyProject(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	got, err := store.CorpusFingerprint("proj-fp-empty")
	if err != nil {
		t.Fatalf("CorpusFingerprint: %v", err)
	}
	if got.Entities != 0 || got.Observations != 0 {
		t.Errorf("non-zero counts on an empty project: %+v", got)
	}
	if got.Digest == "" {
		t.Error("digest is empty even as a string; it should be the hash of nothing")
	}
}
