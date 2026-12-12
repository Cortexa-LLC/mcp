package kglib

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

// newLayerStore creates an independent store to act as one federation layer.
func newLayerStore(t *testing.T, name string) *Store {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), name+".db")
	store, err := OpenStore(dbPath, testSchemaConfig())
	if err != nil {
		t.Fatalf("open layer %s: %v", name, err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func mustEntity(t *testing.T, s *Store, name, entityType, projectID string) *Entity {
	t.Helper()
	e, err := s.CreateEntity(name, entityType, projectID)
	if err != nil {
		t.Fatalf("create entity %s: %v", name, err)
	}
	return e
}

// insertEntityWithID inserts an entity with a caller-chosen ID, mirroring the
// deterministic IDs the kg indexer assigns (e.g. "function:path/file.go:Name").
// CreateEntity assigns a random UUID instead, so it cannot produce the
// cross-layer ID collisions that priority merging exists to resolve.
func insertEntityWithID(t *testing.T, s *Store, id, name, entityType, projectID string) {
	t.Helper()
	now := time.Now().UTC()
	result, err := s.QueryParams(`
		CREATE (e:Entity {
			pk: $pk, id: $id, name: $name, type: $type, project_id: $project_id,
			created_at: $created_at, updated_at: $updated_at
		})
	`, map[string]any{
		"pk": PK(projectID, id),
		"id": id, "name": name, "type": entityType, "project_id": projectID,
		"created_at": now, "updated_at": now,
	})
	if err != nil {
		t.Fatalf("insert entity %s: %v", id, err)
	}
	result.Close()
}

func resultNames(results []*SearchResult) []string {
	names := make([]string, 0, len(results))
	for _, r := range results {
		names = append(names, r.Entity.Name)
	}
	return names
}

func contains(names []string, want string) bool {
	for _, n := range names {
		if n == want {
			return true
		}
	}
	return false
}

// A federated search returns entities from every layer.
func TestFederatedStore_SearchesAllLayers(t *testing.T) {
	base := newLayerStore(t, "base")
	primary := newLayerStore(t, "primary")

	mustEntity(t, base, "platformAuthHelper", "function", "proj")
	mustEntity(t, primary, "teamAuthHandler", "function", "proj")

	fs := NewFederatedStore([]LayerConfig{
		{Name: "base", Store: base, Priority: 1},
		{Name: "primary", Store: primary, Priority: 11},
	})

	results, err := fs.KeywordSearch("proj", "auth", 20)
	if err != nil {
		t.Fatalf("KeywordSearch: %v", err)
	}

	names := resultNames(results)
	if !contains(names, "platformAuthHelper") || !contains(names, "teamAuthHandler") {
		t.Fatalf("expected entities from both layers, got %v", names)
	}
}

// The highest-priority layer wins for an entity present in several layers.
func TestFederatedStore_HigherPriorityWins(t *testing.T) {
	base := newLayerStore(t, "base")
	primary := newLayerStore(t, "primary")

	// Same entity ID in both layers, as happens when two scopes index the same file.
	const sharedID = "function:internal/auth/token.go:validateAuthToken"
	insertEntityWithID(t, base, sharedID, "validateAuthToken", "function", "proj")
	insertEntityWithID(t, primary, sharedID, "validateAuthToken", "function", "proj")

	if _, err := primary.CreateObservation(sharedID, "team-specific detail", "proj"); err != nil {
		t.Fatalf("create observation: %v", err)
	}

	fs := NewFederatedStore([]LayerConfig{
		{Name: "base", Store: base, Priority: 1},
		{Name: "primary", Store: primary, Priority: 11},
	})

	results, err := fs.KeywordSearch("proj", "validateAuthToken", 20)
	if err != nil {
		t.Fatalf("KeywordSearch: %v", err)
	}

	var matches int
	for _, r := range results {
		if r.Entity.ID != sharedID {
			continue
		}
		matches++
		if len(r.Observations) == 0 {
			t.Error("expected the higher-priority layer's version (with its observation) to win")
		}
	}
	if matches != 1 {
		t.Fatalf("expected the duplicate entity exactly once after merging, got %d", matches)
	}
}

// An entity two layers both return ranks above one only a single layer returned.
//
// This used to be implemented by summing the two layers' scores and is now a
// placement from each leg of the fusion. The property is what matters and it is
// unchanged, which is why this test did not need rewriting when the mechanism
// did.
func TestFederatedStore_CrossLayerAgreementOutranksASingleLayer(t *testing.T) {
	left := newLayerStore(t, "left")
	right := newLayerStore(t, "right")

	const sharedID = "function:internal/auth/token.go:authShared"
	insertEntityWithID(t, left, sharedID, "authShared", "function", "proj")
	insertEntityWithID(t, right, sharedID, "authShared", "function", "proj")

	single := NewFederatedStore([]LayerConfig{
		{Name: "left", Store: left, Priority: 5},
	})
	singleResults, err := single.KeywordSearch("proj", "authShared", 20)
	if err != nil {
		t.Fatalf("KeywordSearch (single): %v", err)
	}
	if len(singleResults) != 1 {
		t.Fatalf("expected 1 result from one layer, got %d", len(singleResults))
	}

	both := NewFederatedStore([]LayerConfig{
		{Name: "left", Store: left, Priority: 5},
		{Name: "right", Store: right, Priority: 5},
	})
	bothResults, err := both.KeywordSearch("proj", "authShared", 20)
	if err != nil {
		t.Fatalf("KeywordSearch (both): %v", err)
	}
	if len(bothResults) != 1 {
		t.Fatalf("expected the duplicate merged into 1 result, got %d", len(bothResults))
	}
	if bothResults[0].Score <= singleResults[0].Score {
		t.Errorf("an entity found by two layers scored %f, no better than the same "+
			"entity found by one (%f); cross-layer agreement must count for something",
			bothResults[0].Score, singleResults[0].Score)
	}
}

// A per-layer ProjectID lets a layer that files entities under its own project
// ID participate in a search scoped to a different project — the case a
// user-global personal graph needs.
func TestFederatedStore_PerLayerProjectID(t *testing.T) {
	personal := newLayerStore(t, "personal")
	project := newLayerStore(t, "project")

	mustEntity(t, personal, "authRetroLearning", "learning", "personal")
	mustEntity(t, project, "authMiddleware", "function", "my-repo")

	// Without the override the personal layer contributes nothing.
	plain := NewFederatedStore([]LayerConfig{
		{Name: "personal", Store: personal, Priority: 1},
		{Name: "project", Store: project, Priority: 11},
	})
	results, err := plain.KeywordSearch("my-repo", "auth", 20)
	if err != nil {
		t.Fatalf("KeywordSearch: %v", err)
	}
	if contains(resultNames(results), "authRetroLearning") {
		t.Fatal("personal entity leaked into a differently-scoped search without an override")
	}

	// With the override it does.
	withOverride := NewFederatedStore([]LayerConfig{
		{Name: "personal", Store: personal, Priority: 1, ProjectID: "personal"},
		{Name: "project", Store: project, Priority: 11},
	})
	results, err = withOverride.KeywordSearch("my-repo", "auth", 20)
	if err != nil {
		t.Fatalf("KeywordSearch: %v", err)
	}
	names := resultNames(results)
	if !contains(names, "authRetroLearning") {
		t.Errorf("expected the personal layer's entity via ProjectID override, got %v", names)
	}
	if !contains(names, "authMiddleware") {
		t.Errorf("expected the project layer's entity, got %v", names)
	}
}

// The merged result set honours the configured limit.
func TestFederatedStore_AppliesLimit(t *testing.T) {
	base := newLayerStore(t, "base")
	primary := newLayerStore(t, "primary")

	for _, n := range []string{"authOne", "authTwo", "authThree"} {
		mustEntity(t, base, n, "function", "proj")
	}
	for _, n := range []string{"authFour", "authFive"} {
		mustEntity(t, primary, n, "function", "proj")
	}

	fs := NewFederatedStore([]LayerConfig{
		{Name: "base", Store: base, Priority: 1},
		{Name: "primary", Store: primary, Priority: 11},
	})

	results, err := fs.HybridSearch("proj", "auth", nil, SearchConfig{Limit: 2, KeywordWeight: 0.4})
	if err != nil {
		t.Fatalf("HybridSearch: %v", err)
	}
	if len(results) > 2 {
		t.Fatalf("expected at most 2 results, got %d (%v)", len(results), resultNames(results))
	}
}

// Results come back sorted by score, descending.
func TestFederatedStore_SortsByScoreDescending(t *testing.T) {
	base := newLayerStore(t, "base")
	primary := newLayerStore(t, "primary")

	mustEntity(t, base, "authHandler", "function", "proj")
	mustEntity(t, primary, "authHandlerFactoryBuilder", "function", "proj")

	fs := NewFederatedStore([]LayerConfig{
		{Name: "base", Store: base, Priority: 1},
		{Name: "primary", Store: primary, Priority: 11},
	})

	results, err := fs.KeywordSearch("proj", "authHandler", 20)
	if err != nil {
		t.Fatalf("KeywordSearch: %v", err)
	}
	for i := 1; i < len(results); i++ {
		if results[i-1].Score < results[i].Score {
			t.Fatalf("results not sorted by score: %f before %f", results[i-1].Score, results[i].Score)
		}
	}
}

// A failing layer degrades the search rather than failing it.
func TestFederatedStore_SurvivesFailingLayer(t *testing.T) {
	good := newLayerStore(t, "good")
	broken := newLayerStore(t, "broken")

	mustEntity(t, good, "authHandler", "function", "proj")

	// Break the layer by removing the table its queries depend on. (Closing the
	// store instead would crash: Kuzu's C layer segfaults on use-after-close
	// rather than returning an error.)
	for _, relType := range append([]string{"HAS_OBSERVATION"}, testRelTypes...) {
		if _, err := broken.Query("DROP TABLE " + relType); err != nil {
			t.Fatalf("drop rel table %s: %v", relType, err)
		}
	}
	if _, err := broken.Query("DROP TABLE Entity"); err != nil {
		t.Fatalf("drop entity table: %v", err)
	}

	fs := NewFederatedStore([]LayerConfig{
		{Name: "broken", Store: broken, Priority: 1},
		{Name: "good", Store: good, Priority: 11},
	})

	results, err := fs.KeywordSearch("proj", "auth", 20)
	if err != nil {
		t.Fatalf("a failing layer must not fail the search: %v", err)
	}
	if !contains(resultNames(results), "authHandler") {
		t.Fatalf("expected the healthy layer's results, got %v", resultNames(results))
	}
}

// fakeLayer is a SearchLayer backed by canned results, exercising federation
// with a non-*Store layer the way a future remote hub layer would plug in.
type fakeLayer struct{ results []*SearchResult }

func (f *fakeLayer) HybridSearch(projectID, query string, emb []float32, cfg SearchConfig) ([]*SearchResult, error) {
	return f.results, nil
}

func (f *fakeLayer) Close() error { return nil }

func fakeResult(id string, score float64) *SearchResult {
	return &SearchResult{
		Entity:    &Entity{ID: id, Name: id},
		Score:     score,
		MatchType: "keyword",
	}
}

// A custom SearchLayer implementation participates in the fusion exactly like a
// local store: its order is one leg, duplicates keep the higher-priority
// layer's copy, and agreement across layers ranks above a single layer's hit.
//
// This asserts those properties rather than the arithmetic. The previous
// version checked for the literal scores 0.2 and 0.6, which were the summed
// merge's output — numbers that said a layer's own score survived into the
// result, and that stopped being true the moment layers were fused by rank.
// The scores a layer reports are now deliberately unused: only its order is.
func TestFederatedStoreCustomSearchLayer(t *testing.T) {
	// The scores below are intentionally misleading — `low` rates validate
	// highest and `high` rates it lowest — to show that none of them reach
	// the merged ranking.
	low := &fakeLayer{results: []*SearchResult{
		fakeResult("function:auth.go:validate", 0.9),
		fakeResult("function:auth.go:shared", 0.3),
		fakeResult("function:auth.go:onlyLow", 0.85),
	}}
	// Same priority as `low`, sharing one entity with it.
	peer := &fakeLayer{results: []*SearchResult{
		fakeResult("function:auth.go:shared", 0.3),
	}}
	// Higher priority, duplicating `validate`, and carrying an observation
	// that identifies its copy as the surviving one.
	highCopy := fakeResult("function:auth.go:validate", 0.2)
	highCopy.Observations = []*Observation{{ID: "obs-high", Content: "the high layer's copy"}}
	high := &fakeLayer{results: []*SearchResult{highCopy}}

	fs := NewFederatedStore([]LayerConfig{
		{Name: "low", Store: low, Priority: 1},
		{Name: "peer", Store: peer, Priority: 1},
		{Name: "high", Store: high, Priority: 2},
	})

	results, err := fs.KeywordSearch("proj", "auth", 20)
	if err != nil {
		t.Fatalf("KeywordSearch: %v", err)
	}
	if len(results) != 3 {
		t.Fatalf("expected 3 merged results, got %d (%v)", len(results), resultNames(results))
	}

	byID := make(map[string]*SearchResult, len(results))
	for _, r := range results {
		byID[r.Entity.ID] = r
	}

	// Duplicate across priorities: the higher-priority layer's copy survives,
	// identified by the observation only it carries.
	validate := byID["function:auth.go:validate"]
	if len(validate.Observations) != 1 || validate.Observations[0].ID != "obs-high" {
		t.Errorf("validate carries observations %v; want the high-priority layer's copy, "+
			"which is the one holding obs-high", validate.Observations)
	}

	// Two layers found `shared`, one found `onlyLow`. Agreement wins, even
	// though the single layer rated its own find far higher (0.85 against 0.3).
	if byID["function:auth.go:shared"].Score <= byID["function:auth.go:onlyLow"].Score {
		t.Errorf("shared scored %v and onlyLow %v; an entity two layers returned must "+
			"rank above one a single layer returned, whatever scores those layers "+
			"reported", byID["function:auth.go:shared"].Score, byID["function:auth.go:onlyLow"].Score)
	}

	// MatchType names the layers that contributed, which is how a surprising
	// federated ranking gets traced back to a layer.
	if got := byID["function:auth.go:shared"].MatchType; got != "low+peer" {
		t.Errorf("MatchType = %q, want \"low+peer\"", got)
	}

	for i := 1; i < len(results); i++ {
		if results[i-1].Score < results[i].Score {
			t.Fatalf("results not sorted by score: %f before %f", results[i-1].Score, results[i].Score)
		}
	}
}

// PrimaryStore returns the highest-priority (last) layer, and nil when empty.
func TestFederatedStore_PrimaryStore(t *testing.T) {
	base := newLayerStore(t, "base")
	primary := newLayerStore(t, "primary")

	fs := NewFederatedStore([]LayerConfig{
		{Name: "base", Store: base, Priority: 1},
		{Name: "primary", Store: primary, Priority: 11},
	})
	if got := fs.PrimaryStore(); got != primary {
		t.Error("PrimaryStore should return the last layer's store")
	}

	if got := NewFederatedStore(nil).PrimaryStore(); got != nil {
		t.Error("PrimaryStore on an empty federation should be nil")
	}
}

// Go randomises map iteration and the rank sort is stable, so a merge that
// converts the map to a slice without ordering it first returns a different
// result set on identical back-to-back calls — and ties are the norm here,
// since KeywordSearch assigns every result a score of exactly 1.0.
func TestFederatedSearchIsDeterministic(t *testing.T) {
	tmpDir := t.TempDir()

	makeLayer := func(name string, names []string) LayerConfig {
		store, err := OpenStore(filepath.Join(tmpDir, name+".db"), testSchemaConfig())
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		for _, n := range names {
			if _, err := store.CreateEntity(n, "topic", "p"); err != nil {
				t.Fatalf("CreateEntity: %v", err)
			}
		}
		// Identical timestamps, so the recency term cannot distinguish results
		// and every score ties. Ties are what expose ordering that depends on
		// map iteration; distinct scores would sort deterministically no matter
		// how the slice was built, and the test would pass either way.
		fixed, err := store.QueryParams(
			`MATCH (e:Entity) WHERE e.project_id = $p SET e.updated_at = $ts`,
			map[string]any{"p": "p", "ts": time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)})
		if err != nil {
			t.Fatalf("normalise timestamps: %v", err)
		}
		fixed.Close()
		return LayerConfig{Name: name, Store: store, Priority: len(name)}
	}

	var entities []string
	for i := 0; i < 30; i++ {
		entities = append(entities, fmt.Sprintf("shared-topic-%02d", i))
	}
	fs := NewFederatedStore([]LayerConfig{
		makeLayer("base", entities[:15]),
		makeLayer("primary", entities[15:]),
	})
	defer fs.Close()

	first, err := fs.KeywordSearch("p", "shared-topic", 10)
	if err != nil {
		t.Fatalf("KeywordSearch: %v", err)
	}
	ids := func(rs []*SearchResult) []string {
		out := make([]string, 0, len(rs))
		for _, r := range rs {
			out = append(out, r.Entity.ID)
		}
		return out
	}
	want := ids(first)

	for i := 0; i < 8; i++ {
		again, err := fs.KeywordSearch("p", "shared-topic", 10)
		if err != nil {
			t.Fatalf("KeywordSearch: %v", err)
		}
		got := ids(again)
		if len(got) != len(want) {
			t.Fatalf("run %d returned %d results, first run returned %d", i, len(got), len(want))
		}
		sameSet := map[string]bool{}
		for _, id := range want {
			sameSet[id] = true
		}
		missing := 0
		for _, id := range got {
			if !sameSet[id] {
				missing++
			}
		}
		for j := range got {
			if got[j] != want[j] {
				t.Fatalf("run %d differs from the first at position %d: %s vs %s (%d of %d results are a different SET)\n"+
					"identical queries against an unchanged database must return the same results",
					i, j, got[j], want[j], missing, len(got))
			}
		}
	}
}

// A supporting layer failing degrades the answer. The primary layer failing
// means there is no answer — and reporting that as an empty result set tells an
// agent the project has no knowledge, which is a different thing entirely.
func TestFederatedSearchFailsWhenPrimaryLayerFails(t *testing.T) {
	tmpDir := t.TempDir()

	good, err := OpenStore(filepath.Join(tmpDir, "good.db"), testSchemaConfig())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	if _, err := good.CreateEntity("auth", "topic", "p"); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}

	fs := NewFederatedStore([]LayerConfig{
		{Name: "supporting", Store: failingLayer{}, Priority: 1},
		{Name: "primary", Store: good, Priority: 10},
	})
	defer fs.Close()

	// A supporting layer failing must not stop local search answering.
	results, err := fs.KeywordSearch("p", "auth", 10)
	if err != nil {
		t.Fatalf("a failing supporting layer broke the whole search: %v", err)
	}
	if len(results) == 0 {
		t.Error("local results were lost when a supporting layer failed")
	}

	// The primary failing is a failure.
	broken := NewFederatedStore([]LayerConfig{
		{Name: "supporting", Store: good, Priority: 1},
		{Name: "primary", Store: failingLayer{}, Priority: 10},
	})
	defer broken.Close()

	if _, err := broken.KeywordSearch("p", "auth", 10); err == nil {
		t.Error("a failing primary layer returned no error — indistinguishable from an empty graph")
	}
}

// failingLayer is a SearchLayer that always errors.
type failingLayer struct{}

func (failingLayer) HybridSearch(projectID, query string, embedding []float32, config SearchConfig) ([]*SearchResult, error) {
	return nil, fmt.Errorf("simulated layer failure")
}
func (failingLayer) Close() error { return nil }

// Layers on different score scales interleave by rank, not by magnitude.
//
// This is the defect Phase 2 fixes, and it was not hypothetical: a local
// database with a full-text index ranks by fused scores that peak near 0.05,
// while one without it scores every CONTAINS hit at 1.0 and adds recency on
// top, and a hub across the network returns whatever it runs. Added together,
// the layer with the larger numbers won outright regardless of relevance —
// and for a remote layer nothing on this side could even tell which scale had
// arrived.
//
// The fixture puts the whole of one layer's output above the other's under the
// old arithmetic: 1.05 and 1.02 against 0.0328. Fused, the second layer's only
// result shares rank 1 and must therefore beat the first layer's rank 2.
func TestFederatedStoreFusesLayersOnDifferentScoreScales(t *testing.T) {
	summed := &fakeLayer{results: []*SearchResult{
		fakeResult("function:a.go:summedFirst", 1.05),
		fakeResult("function:a.go:summedSecond", 1.02),
	}}
	fused := &fakeLayer{results: []*SearchResult{
		fakeResult("function:b.go:fusedOnly", 0.0328),
	}}

	fs := NewFederatedStore([]LayerConfig{
		{Name: "summed", Store: summed, Priority: 1},
		{Name: "fused", Store: fused, Priority: 2},
	})

	results, err := fs.KeywordSearch("proj", "anything", 20)
	if err != nil {
		t.Fatalf("KeywordSearch: %v", err)
	}
	if len(results) != 3 {
		t.Fatalf("got %d results %v, want 3", len(results), resultNames(results))
	}

	pos := map[string]int{}
	for i, r := range results {
		pos[r.Entity.ID] = i
	}
	if pos["function:b.go:fusedOnly"] >= pos["function:a.go:summedSecond"] {
		t.Errorf("order is %v; the second layer's only result placed first in its own "+
			"layer and must outrank the other layer's second place. Its raw score is "+
			"0.0328 against 1.02, so comparing scores across layers puts it last",
			resultNames(results))
	}
}

// A layer that returns the same entity twice gets one placement for it, not two.
//
// Two placements from one layer would let a single layer's repetition
// manufacture the cross-layer agreement signal that ranks an entity above
// everything else.
func TestFederatedStoreCountsAnEntityOncePerLayer(t *testing.T) {
	const repeated = "function:a.go:repeated"
	repeating := &fakeLayer{results: []*SearchResult{
		fakeResult(repeated, 0.9),
		fakeResult(repeated, 0.8),
		fakeResult("function:a.go:other", 0.7),
	}}
	peer := &fakeLayer{results: []*SearchResult{
		fakeResult("function:a.go:agreed", 0.5),
	}}
	other := &fakeLayer{results: []*SearchResult{
		fakeResult("function:a.go:agreed", 0.5),
	}}

	fs := NewFederatedStore([]LayerConfig{
		{Name: "repeating", Store: repeating, Priority: 1},
		{Name: "peer", Store: peer, Priority: 1},
		{Name: "other", Store: other, Priority: 1},
	})

	results, err := fs.KeywordSearch("proj", "anything", 20)
	if err != nil {
		t.Fatalf("KeywordSearch: %v", err)
	}

	byID := map[string]*SearchResult{}
	for _, r := range results {
		if _, dup := byID[r.Entity.ID]; dup {
			t.Fatalf("%s appears twice in %v", r.Entity.ID, resultNames(results))
		}
		byID[r.Entity.ID] = r
	}
	// Asserted as an exact single placement rather than by comparison with the
	// cross-layer entity: two placements from one layer land at ranks 1 and 2,
	// which sum to 1/61+1/62 — fractionally BELOW the 2/61 that two layers
	// agreeing produce. So the comparison passes either way and says nothing
	// (mutation-confirmed), while the exact value says it precisely.
	if want := 1.0 / (rrfK + 1); byID[repeated].Score != want {
		t.Errorf("the repeated entity scored %v, want exactly %v — one placement at "+
			"rank 1. A larger value means its layer's repetition was scored twice",
			byID[repeated].Score, want)
	}
}

// Unexported symbols are demoted in federated search too, in rank space.
//
// The flat 0.15 penalty this replaces was applied here after merging, and
// against fused scores peaking near 0.05 it would have sorted every unexported
// symbol below every exported one no matter what it matched.
func TestFederatedStoreDemotesUnexportedSymbolsWithoutSinkingThem(t *testing.T) {
	private := fakeResult("function:a.go:internalThing", 0.9)
	private.Entity.Visibility = VisibilityPrivate
	layer := &fakeLayer{results: []*SearchResult{
		// The private entity placed FIRST in its layer; the demotion is two
		// positions, so it should fall behind rank 2 but stay ahead of rank 4.
		private,
		fakeResult("function:a.go:Second", 0.8),
		fakeResult("function:a.go:Third", 0.7),
		fakeResult("function:a.go:Fourth", 0.6),
	}}

	fs := NewFederatedStore([]LayerConfig{{Name: "only", Store: layer, Priority: 1}})
	results, err := fs.KeywordSearch("proj", "anything", 20)
	if err != nil {
		t.Fatalf("KeywordSearch: %v", err)
	}

	pos := map[string]int{}
	for i, r := range results {
		pos[r.Entity.ID] = i
	}
	if pos["function:a.go:internalThing"] <= pos["function:a.go:Second"] {
		t.Errorf("order is %v; the unexported symbol led its layer but should be "+
			"demoted behind the exported result one place below it", resultNames(results))
	}
	if pos["function:a.go:internalThing"] >= pos["function:a.go:Fourth"] {
		t.Errorf("order is %v; the demotion is two positions and must not sink an "+
			"unexported symbol below every exported one", resultNames(results))
	}
}
