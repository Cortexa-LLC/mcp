package kglib

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// setUpdatedAt backdates an entity so ORDER BY updated_at DESC puts it last.
// The keyword path orders by recency, so a fixture that leaves every row at
// "now" cannot distinguish relevance ranking from insertion order.
func setUpdatedAt(t *testing.T, store *Store, id string, ts time.Time) {
	t.Helper()
	r, err := store.QueryParams(
		`MATCH (e:Entity) WHERE e.id = $id SET e.updated_at = $ts`,
		map[string]any{"id": id, "ts": ts})
	if err != nil {
		t.Fatalf("setUpdatedAt: %v", err)
	}
	r.Close()
}

func addTopic(t *testing.T, store *Store, name, content, projectID string) *Entity {
	t.Helper()
	e, err := store.CreateEntity(name, "topic", projectID)
	if err != nil {
		t.Fatalf("CreateEntity(%q): %v", name, err)
	}
	if content != "" {
		if _, err := store.CreateObservation(e.ID, content, projectID); err != nil {
			t.Fatalf("CreateObservation(%q): %v", name, err)
		}
	}
	return e
}

func bm25Store(t *testing.T) *Store {
	t.Helper()
	store := setupTestStore(t)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func names(results []*SearchResult) []string {
	out := make([]string, len(results))
	for i, r := range results {
		out[i] = r.Entity.Name
	}
	return out
}

// The point of the whole exercise: BM25 ranks by relevance, and the CONTAINS
// path does not rank at all — it orders by recency, so the best lexical match
// sinks purely for being old.
//
// The fixture makes the strongest match the OLDEST row, which is what separates
// "ranked by relevance" from "ranked by insertion order". Without the
// backdating both searches would agree and the test would prove nothing.
func TestBM25RanksByRelevanceWhereKeywordRanksByRecency(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}

	// The precise match: one rare term in a short document.
	best := addTopic(t, store, "quicksort note", "Quicksort partitions in place.", "p")
	setUpdatedAt(t, store, best.ID, time.Now().UTC().Add(-90*24*time.Hour))

	// Diluted matches: the same term buried in long documents, updated now.
	filler := strings.Repeat("This paragraph is padding about unrelated infrastructure topics. ", 40)
	for i := 0; i < 5; i++ {
		e := addTopic(t, store, fmt.Sprintf("zz long doc %d", i),
			filler+" quicksort "+filler, "p")
		setUpdatedAt(t, store, e.ID, time.Now().UTC())
	}

	bm, err := store.BM25Search("p", "quicksort", 10)
	if err != nil {
		t.Fatalf("BM25Search: %v", err)
	}
	if len(bm) == 0 {
		t.Fatal("BM25 returned nothing for a term present in six documents")
	}
	if bm[0].Entity.Name != "quicksort note" {
		t.Errorf("BM25 ranked %q first, want %q — length normalization and term "+
			"weighting should put the short precise match on top; got order %v",
			bm[0].Entity.Name, "quicksort note", names(bm))
	}
	if bm[0].Score <= 0 {
		t.Errorf("top BM25 score is %v, want a positive score — a zero score means "+
			"the score column was not read", bm[0].Score)
	}

	// And the contrast that motivates the flag: the keyword path buries it.
	kw, err := store.KeywordSearch("p", "quicksort", 10)
	if err != nil {
		t.Fatalf("KeywordSearch: %v", err)
	}
	if len(kw) > 0 && kw[0].Entity.Name == "quicksort note" {
		t.Skip("keyword search happened to rank the precise match first; " +
			"this fixture no longer demonstrates the difference")
	}
}

// Stemming is the capability CONTAINS cannot emulate: a query for one
// inflection finds another. Without the porter stemmer this returns nothing.
func TestBM25StemsQueryTerms(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}
	addTopic(t, store, "journal", "The journal is replayed after indexing.", "p")

	// "replay" must find "replayed" — a substring match would also do this, so
	// the discriminating direction is the other one, below.
	got, err := store.BM25Search("p", "replaying", 10)
	if err != nil {
		t.Fatalf("BM25Search: %v", err)
	}
	if len(got) == 0 {
		t.Error(`a BM25 search for "replaying" found nothing in content saying ` +
			`"replayed" — the porter stemmer is not reducing the query term`)
	}

	// Proof that this is beyond substring matching: CONTAINS cannot do it.
	kw, err := store.KeywordSearch("p", "replaying", 10)
	if err != nil {
		t.Fatalf("KeywordSearch: %v", err)
	}
	if len(kw) != 0 {
		t.Errorf("substring search unexpectedly matched %q — fixture no longer "+
			"isolates stemming", names(kw))
	}
}

// A punctuation-only query tokenizes to nothing, and QUERY_FTS_INDEX then
// behaves like match-all rather than erroring — so `kg search '***'` would
// return arbitrary rows ranked by nothing. strings.Fields alone does not catch
// this: "***" is a field.
func TestBM25RejectsQueryWithNoSearchableTerms(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}
	addTopic(t, store, "a topic", "some content that should not be returned", "p")

	for _, q := range []string{"***", "!!! ???", "   ", "-", "..."} {
		results, err := store.BM25Search("p", q, 10)
		if err == nil {
			t.Errorf("BM25Search(%q) returned %d result(s) and no error; a query with "+
				"no letters or digits must be rejected, not treated as match-all",
				q, len(results))
		}
	}

	// A query that does carry a term is still accepted, so the guard is not
	// simply rejecting everything.
	if _, err := store.BM25Search("p", "content", 10); err != nil {
		t.Errorf("BM25Search(\"content\") was rejected: %v", err)
	}
}

// PublicOnly has to hold on this leg too. The vector path shipped with this
// filter bypassed, dormant only because no caller passed an embedding — so a
// new leg gets the test the old one lacked.
//
// It first asserts the private entity IS returned unfiltered. Without that the
// test would pass on a fixture where BM25 never matched the row at all.
func TestBM25PublicOnlyExcludesPrivateEntities(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}

	priv, err := store.CreateEntity("internalEmbedder", "function", "p")
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	if _, err := store.CreateObservation(priv.ID, "embedder internals, unexported", "p"); err != nil {
		t.Fatalf("CreateObservation: %v", err)
	}
	if err := setVisibility(store, priv.ID, VisibilityPrivate); err != nil {
		t.Fatalf("setVisibility: %v", err)
	}
	pub, err := store.CreateEntity("PublicEmbedder", "function", "p")
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	// The observation carries the term as its own word. The identifier
	// "PublicEmbedder" is a single FTS token and would NOT match a query for
	// "embedder" — see TestBM25DoesNotSubstringMatchIdentifiers.
	if _, err := store.CreateObservation(pub.ID, "the exported embedder entry point", "p"); err != nil {
		t.Fatalf("CreateObservation: %v", err)
	}
	if err := setVisibility(store, pub.ID, VisibilityPublic); err != nil {
		t.Fatalf("setVisibility: %v", err)
	}

	// Unfiltered: the private entity must actually be reachable, or the
	// filtered assertion below proves nothing.
	all, err := store.BM25Search("p", "embedder", 10)
	if err != nil {
		t.Fatalf("BM25Search: %v", err)
	}
	var sawPrivate bool
	for _, r := range all {
		if r.Entity.Name == "internalEmbedder" {
			sawPrivate = true
		}
	}
	if !sawPrivate {
		t.Fatalf("unfiltered BM25 did not return the private entity (%v); the "+
			"filtered assertion below would be vacuous", names(all))
	}

	// Filtered: it must be gone.
	public, err := store.BM25SearchFiltered("p", "embedder", 10, SearchFilter{PublicOnly: true})
	if err != nil {
		t.Fatalf("BM25SearchFiltered: %v", err)
	}
	for _, r := range public {
		if r.Entity.Visibility == VisibilityPrivate {
			t.Errorf("public-only BM25 returned the private entity %q (score %.3f) — "+
				"the BM25 path bypassed PublicOnly", r.Entity.Name, r.Score)
		}
	}
	if len(public) == 0 {
		t.Error("public-only BM25 returned nothing while an exported match exists")
	}
}

// A read-only open of a database written before the visibility column exists
// is a live code path, and entityColumns is narrower there — so the trailing
// score sits at a different offset. This asserts the leg works at all on such
// a database and still produces a usable score.
//
// Note on scope: it does NOT prove the row is split from the end. Handing the
// full row to entityFromRow is indistinguishable here, because stringOrEmpty
// yields "" for the float it would find. Mutation-confirmed; see the comment
// in collectBM25.
func TestBM25WorksOnPreVisibilityDatabase(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy.db")

	store, err := OpenStore(dbPath, testSchemaConfig())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	addTopic(t, store, "pagination", "Pagination uses a widening overfetch loop.", "p")
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}
	// Simulate a database written before the visibility column existed.
	r, err := store.Query("ALTER TABLE Entity DROP visibility")
	if err != nil {
		t.Fatalf("drop column: %v", err)
	}
	r.Close()
	store.Close()

	legacy, err := OpenStoreReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenStoreReadOnly: %v", err)
	}
	defer legacy.Close()
	if legacy.hasVisibility {
		t.Fatal("a database without the column reports having it")
	}

	got, err := legacy.BM25Search("p", "pagination", 10)
	if err != nil {
		t.Fatalf("BM25Search on a pre-visibility database: %v", err)
	}
	if len(got) == 0 {
		t.Fatal("BM25 returned nothing")
	}
	if got[0].Entity.Visibility != "" {
		t.Errorf("visibility = %q, want empty — the trailing score column was read "+
			"as the visibility string", got[0].Entity.Visibility)
	}
	if got[0].Score <= 0 {
		t.Errorf("score = %v, want positive — the score was not read from the end of the row",
			got[0].Score)
	}
}

// A read-only database that was never indexed by this build has no FTS index,
// and QUERY_FTS_INDEX fails the whole query. The caller gets a message naming
// the fix rather than a Kuzu binder exception.
func TestBM25WithoutIndexExplainsItself(t *testing.T) {
	store := bm25Store(t)

	has, err := store.HasFTSIndexes()
	if err != nil {
		t.Fatalf("HasFTSIndexes: %v", err)
	}
	if has {
		t.Fatal("a fresh test store already has FTS indexes")
	}

	_, err = store.BM25Search("p", "anything", 10)
	if err == nil {
		t.Fatal("BM25Search succeeded with no FTS index present")
	}
	if !strings.Contains(err.Error(), "kg index") {
		t.Errorf("error %q does not tell the caller how to build the index", err)
	}
}

// CREATE_FTS_INDEX on an existing index is a hard error, not a no-op, so the
// ensure path has to check before creating — and has to stay correct when run
// twice, which is what every kg index does after the first.
func TestEnsureFTSIndexesIsIdempotent(t *testing.T) {
	store := bm25Store(t)

	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("first EnsureFTSIndexes: %v", err)
	}
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Errorf("second EnsureFTSIndexes failed: %v — CREATE_FTS_INDEX was reissued "+
			"against an index that already exists", err)
	}
	has, err := store.HasFTSIndexes()
	if err != nil {
		t.Fatalf("HasFTSIndexes: %v", err)
	}
	if !has {
		t.Error("HasFTSIndexes is false after EnsureFTSIndexes succeeded twice")
	}
}

// The partial case: one index present, the other missing, which is what an
// earlier run that failed part way leaves behind.
//
// This is the only scenario in which the per-index check inside the loop is
// load-bearing. With both indexes present the function returns early and the
// loop never runs, so TestEnsureFTSIndexesIsIdempotent cannot distinguish a
// working per-index check from a missing one — mutation-confirmed, which is why
// this test exists.
func TestEnsureFTSIndexesCompletesAPartialBuild(t *testing.T) {
	store := bm25Store(t)

	// Create only the entity index, by hand, the way a half-finished run would
	// have left it.
	r, err := store.Query(fmt.Sprintf(
		`CALL CREATE_FTS_INDEX('Entity', '%s', ['name'], stemmer := '%s')`, ftsEntityIndex, ftsStemmer))
	if err != nil {
		t.Fatalf("create one index: %v", err)
	}
	r.Close()

	if has, err := store.HasFTSIndexes(); err != nil || has {
		t.Fatalf("fixture should have exactly one index (has=%v err=%v)", has, err)
	}

	// Must create the missing one without reissuing CREATE on the existing one.
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes on a partial build: %v — it reissued "+
			"CREATE_FTS_INDEX against the index that was already there", err)
	}

	has, err := store.HasFTSIndexes()
	if err != nil {
		t.Fatalf("HasFTSIndexes: %v", err)
	}
	if !has {
		t.Error("the missing index was not created")
	}
}

// The limit has to truncate. Both legs over-fetch deliberately, so without the
// final slice a caller asking for 3 results can receive up to 2*limit.
func TestBM25RespectsTheLimit(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}

	// The two legs must return DISJOINT sets, or the merge collapses them and
	// truncation becomes a no-op: with legLimit == limit, two legs returning
	// the same rows yield exactly `limit` entities and the final slice never
	// fires. Mutation-confirmed — an earlier fixture where every entity matched
	// both legs could not catch a removed truncation.
	//
	// Six match by name only, six by observation only, so the merged set is
	// twice the leg window.
	for i := 0; i < 6; i++ {
		addTopic(t, store, fmt.Sprintf("marmalade topic %d", i),
			fmt.Sprintf("prose with no query term, number %d", i), "p")
	}
	for i := 0; i < 6; i++ {
		addTopic(t, store, fmt.Sprintf("plain topic %d", i),
			fmt.Sprintf("a note about marmalade number %d", i), "p")
	}

	const limit = 3
	got, err := store.BM25Search("p", "marmalade", limit)
	if err != nil {
		t.Fatalf("BM25Search: %v", err)
	}
	if len(got) > limit {
		t.Errorf("BM25Search(limit=%d) returned %d results (%v); the over-fetched "+
			"legs were not truncated to the caller's limit", limit, len(got), names(got))
	}
	if len(got) != limit {
		t.Errorf("got %d results, want exactly %d — 12 entities match", len(got), limit)
	}
}

// When an entity matches in both legs, the merged score is the larger of the
// two, not the smaller and not the sum.
//
// The expected value is derived by running each leg on its own rather than
// hard-coded, so the test states the merge rule instead of a BM25 constant
// that would change with any tokenizer or corpus tweak.
func TestBM25MergeTakesTheStrongerLeg(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}

	// Matches on BOTH its name and its observation, with different strengths:
	// the name is a short document (one token), the prose a longer one.
	both, err := store.CreateEntity("marmalade", "topic", "p")
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	if _, err := store.CreateObservation(both.ID,
		"A longer note that mentions marmalade among several other words here.", "p"); err != nil {
		t.Fatalf("CreateObservation: %v", err)
	}
	// Corpus filler so BM25 has non-degenerate document statistics.
	for i := 0; i < 4; i++ {
		addTopic(t, store, fmt.Sprintf("unrelated %d", i), "nothing of interest here", "p")
	}

	params := map[string]any{"q": "marmalade", "project_id": "p"}

	nameScores := map[string]float64{}
	nameEnts := map[string]*Entity{}
	nameQ := fmt.Sprintf(`
		CALL QUERY_FTS_INDEX('Entity', '%s', $q)
		WITH node AS e, score
		WHERE e.project_id = $project_id
		RETURN `+store.entityColumns()+`, score
	`, ftsEntityIndex)
	if err := store.collectBM25(nameQ, params, nameScores, nameEnts); err != nil {
		t.Fatalf("name leg: %v", err)
	}

	obsScores := map[string]float64{}
	obsEnts := map[string]*Entity{}
	obsQ := fmt.Sprintf(`
		CALL QUERY_FTS_INDEX('Observation', '%s', $q)
		WITH node AS o, score
		MATCH (e:Entity)-[:HAS_OBSERVATION]->(o)
		WHERE e.project_id = $project_id
		RETURN `+store.entityColumns()+`, score
	`, ftsObservationIndex)
	if err := store.collectBM25(obsQ, params, obsScores, obsEnts); err != nil {
		t.Fatalf("observation leg: %v", err)
	}

	nameScore, okName := nameScores[both.ID]
	obsScore, okObs := obsScores[both.ID]
	if !okName || !okObs {
		t.Fatalf("fixture does not match in both legs (name=%v obs=%v); the merge rule "+
			"cannot be observed", okName, okObs)
	}
	if nameScore == obsScore {
		t.Fatalf("both legs scored %v identically; max and min are indistinguishable "+
			"on this fixture", nameScore)
	}
	want := nameScore
	if obsScore > want {
		want = obsScore
	}

	merged, err := store.BM25Search("p", "marmalade", 10)
	if err != nil {
		t.Fatalf("BM25Search: %v", err)
	}
	var got float64
	var found bool
	for _, r := range merged {
		if r.Entity.ID == both.ID {
			got, found = r.Score, true
		}
	}
	if !found {
		t.Fatalf("the doubly-matching entity is missing from %v", names(merged))
	}
	if got != want {
		t.Errorf("merged score = %v, want %v (max of name=%v, observation=%v); "+
			"the merge is not taking the stronger leg",
			got, want, nameScore, obsScore)
	}
}

// The tradeoff that decides where this leg belongs: BM25 matches whole tokens,
// so it does NOT find a term inside a camelCase or snake_case identifier, which
// the CONTAINS path does. For code symbols that is a regression, not an
// improvement — the two legs are complementary rather than one superseding the
// other.
//
// Pinned as a test because it is the main reason not to simply replace the
// keyword leg with this one. If a future tokenizer change makes BM25 split
// identifiers, this test fails and the recommendation should be revisited.
func TestBM25DoesNotSubstringMatchIdentifiers(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}
	if _, err := store.CreateEntity("PublicEmbedder", "function", "p"); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	if _, err := store.CreateEntity("batch_embed_worker", "function", "p"); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}

	// CONTAINS finds both.
	kw, err := store.KeywordSearch("p", "embed", 10)
	if err != nil {
		t.Fatalf("KeywordSearch: %v", err)
	}
	if len(kw) != 2 {
		t.Fatalf("substring search found %d of 2 identifiers (%v); fixture broken", len(kw), names(kw))
	}

	// BM25 finds the snake_case one (the tokenizer splits on "_") but not the
	// camelCase one.
	bm, err := store.BM25Search("p", "embed", 10)
	if err != nil {
		t.Fatalf("BM25Search: %v", err)
	}
	for _, r := range bm {
		if r.Entity.Name == "PublicEmbedder" {
			t.Errorf("BM25 matched %q for query \"embed\" — the tokenizer now splits "+
				"camelCase, so the documented tradeoff no longer holds and the "+
				"keyword leg may be replaceable", r.Entity.Name)
		}
	}
	if len(bm) >= len(kw) {
		t.Errorf("BM25 returned %d results and CONTAINS %d (%v vs %v); this test exists "+
			"because BM25 should find strictly fewer identifier matches",
			len(bm), len(kw), names(bm), names(kw))
	}
}

// Observation has no project_id column, so the observation leg scopes through
// the parent entity. Getting that wrong leaks another project's prose.
func TestBM25ObservationLegIsProjectScoped(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}
	addTopic(t, store, "alpha topic", "distinctive marmalade content for alpha", "alpha")
	addTopic(t, store, "beta topic", "distinctive marmalade content for beta", "beta")

	got, err := store.BM25Search("alpha", "marmalade", 10)
	if err != nil {
		t.Fatalf("BM25Search: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d results %v, want exactly the alpha entity", len(got), names(got))
	}
	if got[0].Entity.ProjectID != "alpha" {
		t.Errorf("result belongs to project %q, want alpha — the observation leg is "+
			"not scoped through the parent entity", got[0].Entity.ProjectID)
	}
}
