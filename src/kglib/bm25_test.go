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
	// truncation becomes a no-op: each leg fetches `limit` rows, so two legs
	// returning the same rows yield exactly `limit` entities and the final
	// slice never fires. Mutation-confirmed — an earlier fixture where every
	// entity matched both legs could not catch a removed truncation.
	//
	// Six match by name only and six by observation only, so with a limit of 3
	// each leg returns 3 and the merged set is 6.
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

// The payoff, and the reason fusion exists rather than a choice between legs:
// an identifier BM25 cannot tokenize is still reachable.
//
// TestBM25DoesNotSubstringMatchIdentifiers pins the limitation; this pins the
// remedy. If fusion ever stops surfacing PublicEmbedder, the CONTAINS leg has
// been dropped from the fusion and the regression is silent — the query still
// returns plausible results, just not that one.
func TestFusedSearchFindsIdentifiersBM25Cannot(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}
	if _, err := store.CreateEntity("batch_embed_worker", "function", "p"); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	if _, err := store.CreateEntity("PublicEmbedder", "function", "p"); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}

	bm, err := store.BM25Search("p", "embed", 10)
	if err != nil {
		t.Fatalf("BM25Search: %v", err)
	}
	for _, r := range bm {
		if r.Entity.Name == "PublicEmbedder" {
			t.Fatalf("BM25 alone already finds PublicEmbedder; this test can no longer "+
				"show what fusion adds (results: %v)", names(bm))
		}
	}

	fused, err := store.FusedSearch("p", "embed", 10)
	if err != nil {
		t.Fatalf("FusedSearch: %v", err)
	}
	var found bool
	for _, r := range fused {
		if r.Entity.Name == "PublicEmbedder" {
			found = true
			if r.MatchType != legContains {
				t.Errorf("PublicEmbedder matched via %q, want %q — only the substring "+
					"leg can see inside a camelCase identifier", r.MatchType, legContains)
			}
		}
	}
	if !found {
		t.Errorf("fused search returned %v; PublicEmbedder is missing, so the CONTAINS "+
			"leg is not contributing to the fusion", names(fused))
	}
}

// A substring-only match joins the results but never outranks a BM25 match.
//
// This is what the uniform rank at the pool floor buys: BM25 stays in charge of
// ordering everything it can tokenize, and the substring leg adds reach at the
// bottom rather than noise at the top. Scoring that leg positionally instead
// would let an alphabetically-early junk match lead.
func TestFusedSearchRanksBM25MatchesAboveSubstringOnlyMatches(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}

	// Named to sort FIRST alphabetically, so a positional substring leg would
	// put it at rank 1 and it would lead. Only BM25-invisible: "embed" is
	// inside a camelCase word.
	if _, err := store.CreateEntity("AaaEmbedderJunk", "function", "p"); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	// A real BM25 match: the tokenizer splits on underscores.
	if _, err := store.CreateEntity("zzz_embed_handler", "function", "p"); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}

	fused, err := store.FusedSearch("p", "embed", 10)
	if err != nil {
		t.Fatalf("FusedSearch: %v", err)
	}
	if len(fused) != 2 {
		t.Fatalf("got %d results %v, want both identifiers", len(fused), names(fused))
	}
	if fused[0].Entity.Name != "zzz_embed_handler" {
		t.Errorf("fused order is %v; the BM25 match must lead the substring-only match "+
			"even though the latter sorts first alphabetically", names(fused))
	}
}

// mergeBM25 keeps an entity's strongest score, not the sum and not the weakest.
//
// Asserted on the merge function directly, with scores chosen to make all three
// rules give different answers: max=9, sum=12, min=1. Going through the store
// would make the assertion depend on Okapi values that shift with any corpus or
// tokenizer change, which is what the earlier version of this test did wrong.
func TestMergeBM25KeepsTheStrongestScore(t *testing.T) {
	name := []bm25Hit{{id: "both", score: 9}, {id: "nameOnly", score: 5}}
	obs := []bm25Hit{{id: "obsOnly", score: 7}, {id: "both", score: 3}}

	got := mergeBM25(name, obs)

	// 9 (both, max of 9 and 3) > 7 (obsOnly) > 5 (nameOnly). Summing would put
	// "both" at 12 — still first, so order alone cannot distinguish max from
	// sum; taking the minimum would put it last, at 3.
	want := []string{"both", "obsOnly", "nameOnly"}
	if len(got) != len(want) {
		t.Fatalf("merged %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("merged order is %v, want %v — the merge is not keeping each "+
				"entity's strongest score", got, want)
		}
	}
}

// An entity matching through several observations is counted once per leg, so
// its merged score is the best of those matches rather than a tally of them.
//
// Without the per-leg deduplication the observation leg would emit three hits
// for one entity. The merge takes a max, so the score would be unchanged — the
// damage is to the ranking: three slots of the leg's `limit` rows go to one
// entity, pushing genuine matches out of the window entirely.
func TestBM25CountsAnEntityOncePerLeg(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}

	// Name deliberately does NOT match, so this entity reaches the merge
	// through the observation leg alone and consumes one of its rows.
	many, err := store.CreateEntity("orange spread notes", "topic", "p")
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	for i := 0; i < 3; i++ {
		if _, err := store.CreateObservation(many.ID, "marmalade", "p"); err != nil {
			t.Fatalf("CreateObservation %d: %v", i, err)
		}
	}
	// Two more observation-leg matches, with LONGER observations so they score
	// below the three short ones above. That ordering is what makes the
	// deduplication observable: without it the leg's three rows all belong to
	// the entity above and these two never enter the merge at all.
	addTopic(t, store, "citrus notes",
		"marmalade jam and other preserves made from whole citrus fruit", "p")
	addTopic(t, store, "preserve notes",
		"marmalade jam and other preserves made from shredded citrus peel", "p")

	got, err := store.BM25Search("p", "marmalade", 3)
	if err != nil {
		t.Fatalf("BM25Search: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d results %v, want 3 distinct entities — a single entity is "+
			"consuming several rows of the observation leg", len(got), names(got))
	}
	seen := map[string]bool{}
	for _, r := range got {
		if seen[r.Entity.ID] {
			t.Fatalf("%q appears twice in %v", r.Entity.Name, names(got))
		}
		seen[r.Entity.ID] = true
	}
}

// A substring-only match must score strictly below a BM25 match, which is what
// pinning the CONTAINS leg at the pool floor buys.
//
// The fixture needs a BM25 match that CONTAINS cannot see, which stemming
// provides: a query for "marmalades" stems to the same root as "marmalade", so
// BM25 matches, while "marmalades" is not a substring of "marmalade" so
// CONTAINS does not. Scoring the substring leg at rank 1 instead would make
// these two equal, which is why the comparison is strict.
func TestFusedSearchScoresSubstringOnlyMatchesBelowBM25Matches(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}

	// Found by BM25 via the porter stemmer; invisible to CONTAINS.
	stemmed, err := store.CreateEntity("marmalade", "topic", "p")
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	// Found by CONTAINS as a substring; invisible to BM25, which sees one token.
	substring, err := store.CreateEntity("AaaMarmaladesJunk", "function", "p")
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}

	fused, err := store.FusedSearch("p", "marmalades", 10)
	if err != nil {
		t.Fatalf("FusedSearch: %v", err)
	}

	var bm25Score, substringScore float64
	var sawBM25, sawSubstring bool
	for _, r := range fused {
		switch r.Entity.ID {
		case stemmed.ID:
			bm25Score, sawBM25 = r.Score, true
			if r.MatchType != legBM25 {
				t.Fatalf("fixture invalid: %q matched via %q, want %q only — CONTAINS "+
					"should not see it", r.Entity.Name, r.MatchType, legBM25)
			}
		case substring.ID:
			substringScore, sawSubstring = r.Score, true
			if r.MatchType != legContains {
				t.Fatalf("fixture invalid: %q matched via %q, want %q only — BM25 "+
					"should not see it", r.Entity.Name, r.MatchType, legContains)
			}
		}
	}
	if !sawBM25 || !sawSubstring {
		t.Fatalf("fixture incomplete (bm25=%v substring=%v) in %v", sawBM25, sawSubstring, names(fused))
	}
	if !(bm25Score > substringScore) {
		t.Errorf("BM25-only match scored %v and substring-only match %v; the substring "+
			"leg sits at the pool floor, so it must score strictly lower",
			bm25Score, substringScore)
	}
}

// Equal scores are ordered by entity ID. Without it the merge inherits Go's
// randomised map iteration and the limit truncates a differently-ordered slice
// on every run, so identical queries return different results.
func TestMergeBM25TiesBreakByEntityID(t *testing.T) {
	got := mergeBM25([]bm25Hit{{id: "zz", score: 4}, {id: "aa", score: 4}, {id: "mm", score: 4}})

	want := []string{"aa", "mm", "zz"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("tie order is %v, want %v (ascending entity ID)", got, want)
		}
	}
}

// collectBM25 must read the score from the trailing cell, not any other.
//
// Asserted on the leg directly, because the failure is invisible downstream:
// the score decides only the merge ORDER, and the Score a caller finally sees
// is a fusion value computed from rank, so it stays plausibly positive even
// when every BM25 score has been decoded as zero. A leg whose scores are all
// zero still returns results, just in entity-ID order.
func TestCollectBM25ReadsTheScoreCell(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}
	// Same matching term, very different document lengths, so BM25's length
	// normalization must give them different scores.
	if _, err := store.CreateEntity("marmalade", "topic", "p"); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	if _, err := store.CreateEntity(
		"marmalade preserves conserves jellies spreads and sundry sweet things",
		"topic", "p"); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}

	query := fmt.Sprintf(`
		CALL QUERY_FTS_INDEX('Entity', '%s', $q)
		WITH node AS e, score
		WHERE e.project_id = $project_id
		RETURN `+store.entityColumns()+`, score
		ORDER BY score DESC, e.id
	`, ftsEntityIndex)
	hits, err := store.collectBM25(query,
		map[string]any{"q": "marmalade", "project_id": "p"}, map[string]*Entity{})
	if err != nil {
		t.Fatalf("collectBM25: %v", err)
	}
	if len(hits) != 2 {
		t.Fatalf("got %d hits, want 2", len(hits))
	}
	if !(hits[0].score > hits[1].score) {
		t.Errorf("leg scores are %v and %v; the short document must outscore the long "+
			"one, so a non-decreasing pair means the score was read from the wrong cell",
			hits[0].score, hits[1].score)
	}
}

// An entity both legs find is scored once, by BM25 alone.
//
// This is what restricting the substring tier to BM25's misses buys. Were they
// allowed to overlap, the tier's contribution — 1/(k+limit+1) — would be added
// on top, and it dwarfs the gap between adjacent BM25 ranks (1/61 against
// 1/62), so BM25's ordering would be reshuffled by which entities happen to
// contain the query as a literal substring.
func TestFusedSearchDoesNotBoostEntitiesBothLegsFound(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}
	// Matched by BM25 (a whole token) and by CONTAINS (a literal substring).
	both, err := store.CreateEntity("marmalade", "topic", "p")
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}

	// Confirm the premise: the substring leg really does find it, so the
	// exclusion is doing work rather than the leg being empty.
	kw, err := store.KeywordSearch("p", "marmalade", 10)
	if err != nil {
		t.Fatalf("KeywordSearch: %v", err)
	}
	var inContains bool
	for _, r := range kw {
		if r.Entity.ID == both.ID {
			inContains = true
		}
	}
	if !inContains {
		t.Fatalf("fixture invalid: the substring leg does not match %q", both.Name)
	}

	const limit = 10
	fused, err := store.FusedSearch("p", "marmalade", limit)
	if err != nil {
		t.Fatalf("FusedSearch: %v", err)
	}
	if len(fused) != 1 {
		t.Fatalf("got %d results %v, want 1", len(fused), names(fused))
	}
	if want := 1.0 / (rrfK + 1); fused[0].Score != want {
		t.Errorf("score is %v, want %v — a single BM25 placement at rank 1. A larger "+
			"value means the substring tier is adding a bonus on top of BM25 for an "+
			"entity BM25 already found", fused[0].Score, want)
	}
	if fused[0].MatchType != legBM25 {
		t.Errorf("MatchType = %q, want %q — the substring tier should not claim an "+
			"entity BM25 found", fused[0].MatchType, legBM25)
	}
}

// An entity is ranked by its BEST matching observation, not its worst.
//
// The aggregation that collapses observation rows to one row per entity has to
// pick a score, and min is the plausible wrong choice: it would punish a
// well-matched entity for also carrying a long, loosely-related note, which is
// the normal shape of a topic that has accumulated history.
func TestBM25RanksAnEntityByItsBestObservation(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}

	// Names deliberately do not match, so only the observation leg ranks these.
	best, err := store.CreateEntity("alpha notes", "topic", "p")
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	// One very short observation — the strongest possible match — and one long
	// one, the weakest. max picks the first, min the second.
	if _, err := store.CreateObservation(best.ID, "marmalade", "p"); err != nil {
		t.Fatalf("CreateObservation: %v", err)
	}
	if _, err := store.CreateObservation(best.ID,
		"a rambling note which eventually mentions marmalade in passing among a "+
			"great many other words that have nothing whatsoever to do with it", "p"); err != nil {
		t.Fatalf("CreateObservation: %v", err)
	}

	// One observation of middling length: below the short one, above the long.
	addTopic(t, store, "beta notes", "a shorter note about marmalade and jam", "p")

	got, err := store.BM25Search("p", "marmalade", 10)
	if err != nil {
		t.Fatalf("BM25Search: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d results %v, want 2", len(got), names(got))
	}
	if got[0].Entity.ID != best.ID {
		t.Errorf("order is %v; want %q first. Its best observation is an exact "+
			"one-word match, so ranking it below an entity whose only note is "+
			"longer means the aggregation is keeping the weakest score, not the "+
			"strongest", names(got), best.Name)
	}
}
