package kglib

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// stubReranker scores by a substring the caller nominates, so a test can say
// "this document should win" without running a model.
type stubReranker struct {
	// prefer scores a document higher the earlier this string appears in it;
	// documents not containing it score 0.
	prefer string
	// calls records every document list it was handed, so a test can assert
	// what the reranker was actually asked to judge.
	calls [][]string
	err   error
	// scoreCount, when non-zero, overrides how many scores are returned.
	scoreCount int
	// offset is added to every score. A real cross-encoder emits logits, which
	// are negative for a weak match; set this to put the whole head below zero,
	// where a fused RRF sum would outrank it.
	offset float64
}

func (s *stubReranker) Model() string { return "stub" }

func (s *stubReranker) Rerank(_ context.Context, _ string, docs []string) ([]float64, error) {
	s.calls = append(s.calls, docs)
	if s.err != nil {
		return nil, s.err
	}
	out := make([]float64, len(docs))
	for i, d := range docs {
		out[i] = s.offset
		if strings.Contains(d, s.prefer) {
			out[i] = 1.0 + s.offset
		}
	}
	if s.scoreCount != 0 {
		if s.scoreCount <= len(out) {
			return out[:s.scoreCount], nil
		}
		return append(out, make([]float64, s.scoreCount-len(out))...), nil
	}
	return out, nil
}

// The property that justifies the whole feature: a reranker can promote a
// result from BELOW the requested page into it.
//
// If the page were truncated before reranking, a reranker could only reorder
// rows the user was already going to see — which is a cosmetic change, not a
// relevance one. The fixture puts the answer outside the page on purpose.
func TestRerankPromotesACandidateFromBelowThePage(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}
	const pid = "p"

	// Six entities all matching the query lexically. The one whose prose holds
	// the answer is created FIRST and is therefore the oldest, so the recency
	// tiebreak pushes it to the back of the fused order rather than leaving its
	// position to chance.
	// Five candidates against a default pool of limit*5 = 5, so every one is
	// inside the pool and the only thing keeping the answer out of the page is
	// its position in the fused order.
	//
	// The answer is reachable only by SUBSTRING: "xmarmaladex" is one token, so
	// BM25 never matches it, and the substring leg places every entity it alone
	// found at one uniform rank BEHIND the whole BM25 list. That is what makes
	// "outside the page" deterministic. Naming the candidates alike instead
	// does not work: BM25 scores them identically and its query then orders the
	// tie by entity id, which is a UUID, so the answer landed at rank 1 or rank
	// 5 depending on the run.
	//
	// It is also the realistic case for a reranker — a substring-only hit that
	// no lexical score can rank, whose prose is the actual answer.
	answer := addTopic(t, store, "xmarmaladex", "the needle is in this prose", pid)
	for i := 0; i < 4; i++ {
		addTopic(t, store, "marmalade "+string(rune('b'+i)), "unrelated body text", pid)
	}

	cfg := DefaultSearchConfig()
	cfg.Limit = 1

	plain, err := store.HybridSearch(pid, "marmalade", nil, cfg)
	if err != nil {
		t.Fatalf("HybridSearch: %v", err)
	}
	for _, r := range plain {
		if r.Entity.ID == answer.ID {
			t.Fatalf("fixture invalid: the answer is already inside the top %d (%v), so "+
				"this test cannot show a promotion from below the page", cfg.Limit, names(plain))
		}
	}

	cfg.Reranker = &stubReranker{prefer: "needle"}
	got, err := store.HybridSearch(pid, "marmalade", nil, cfg)
	if err != nil {
		t.Fatalf("HybridSearch with reranker: %v", err)
	}
	if len(got) != cfg.Limit {
		t.Fatalf("got %d results %v, want %d", len(got), names(got), cfg.Limit)
	}
	if got[0].Entity.ID != answer.ID {
		t.Errorf("order is %v; want the entity whose prose the reranker preferred first. "+
			"It was outside the top %d of the fused order, so it can only appear here if "+
			"the pool is fetched wider than the page and truncated after reranking",
			names(got), cfg.Limit)
	}

	// The reranker's score replaces the fused one. Unlike a fused rank, a
	// cross-encoder score means something on its own, and a caller reading
	// Score after reranking must get the reranker's number — a stale fused
	// score peaks near 0.03 and would silently misreport relevance.
	if got[0].Score != 1.0 {
		t.Errorf("Score = %v, want the reranker's 1.0; the result still carries its "+
			"fused score", got[0].Score)
	}
	if !strings.Contains(got[0].MatchType, "rerank") {
		t.Errorf("MatchType = %q, want it to record that a reranker ran", got[0].MatchType)
	}
}

// Observations reach the reranker.
//
// A cross-encoder judging bare entity names adds nothing over the name
// embedding that already exists; the prose is the reason to pay for a forward
// pass. If observations were attached after reranking — the order the code had
// before — every document would be a name and the feature would be inert while
// appearing to work.
func TestRerankSeesObservationProse(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}
	const pid = "p"

	addTopic(t, store, "marmalade", "a sentence that appears nowhere in the name", pid)
	// A second candidate, so the list being reranked is one a reordering could
	// act on — and so this test cannot pass through a single-result shortcut.
	addTopic(t, store, "marmalade jam", "other body", pid)

	stub := &stubReranker{prefer: "nowhere"}
	cfg := DefaultSearchConfig()
	cfg.Reranker = stub

	if _, err := store.HybridSearch(pid, "marmalade", nil, cfg); err != nil {
		t.Fatalf("HybridSearch: %v", err)
	}
	if len(stub.calls) != 1 {
		t.Fatalf("reranker was called %d times, want 1", len(stub.calls))
	}
	joined := strings.Join(stub.calls[0], "\n---\n")
	if !strings.Contains(joined, "a sentence that appears nowhere in the name") {
		t.Errorf("the reranker was handed %q, which does not include the observation "+
			"prose. A cross-encoder reading only entity names cannot do anything the "+
			"name embedding does not already do", joined)
	}
}

// A reranker failure returns the fused order instead of failing the search.
//
// The fused ranking is a real ranking. Failing a search because an optional
// model was unreachable would be a worse outcome than ignoring it, which is the
// same judgement the missing-full-text-index fallback makes.
func TestRerankFailureFallsBackToTheFusedOrder(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}
	const pid = "p"

	addTopic(t, store, "marmalade", "first", pid)
	addTopic(t, store, "marmalade jam", "second", pid)

	cfg := DefaultSearchConfig()
	want, err := store.HybridSearch(pid, "marmalade", nil, cfg)
	if err != nil {
		t.Fatalf("HybridSearch: %v", err)
	}

	cfg.Reranker = &stubReranker{err: errors.New("model unreachable")}
	got, err := store.HybridSearch(pid, "marmalade", nil, cfg)
	if err != nil {
		t.Fatalf("a failing reranker failed the whole search: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("got %d results, want the %d of the fused order", len(got), len(want))
	}
	for i := range got {
		if got[i].Entity.ID != want[i].Entity.ID {
			t.Errorf("order is %v, want the fused order %v", names(got), names(want))
			break
		}
	}
}

// A score list of the wrong length is refused, not realigned.
//
// Matching n documents to m scores by position attaches one candidate's score
// to another. That is indistinguishable from a working reranker that ranks
// badly, which is the worst possible failure mode for a relevance change.
func TestRerankRefusesAMismatchedScoreCount(t *testing.T) {
	results := []*SearchResult{
		{Entity: &Entity{ID: "a", Name: "a"}},
		{Entity: &Entity{ID: "b", Name: "b"}},
		{Entity: &Entity{ID: "c", Name: "c"}},
	}
	stub := &stubReranker{prefer: "a", scoreCount: 2}

	got, scored, err := rerank(context.Background(), stub, "query", results)
	if err == nil {
		t.Fatal("expected an error for 2 scores against 3 documents")
	}
	if scored {
		t.Error("rerank reported scored on a refused score list; a caller reading that " +
			"would anchor a tail to scores that were never applied")
	}
	if !strings.Contains(err.Error(), "2 scores for 3 documents") {
		t.Errorf("error %q should say how many scores arrived for how many documents", err)
	}
	for i := range got {
		if got[i].Entity.ID != results[i].Entity.ID {
			t.Errorf("order changed to %v on a refused rerank; the input order must stand",
				names(got))
			break
		}
	}
}

// With no reranker the pool equals the page, so nothing extra is fetched and
// the result is exactly what it was before the feature existed.
func TestNoRerankerChangesNothing(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}
	const pid = "p"
	for i := 0; i < 6; i++ {
		addTopic(t, store, "marmalade "+string(rune('a'+i)), "body", pid)
	}

	cfg := DefaultSearchConfig()
	cfg.Limit = 3
	got, err := store.HybridSearch(pid, "marmalade", nil, cfg)
	if err != nil {
		t.Fatalf("HybridSearch: %v", err)
	}
	if len(got) != 3 {
		t.Errorf("got %d results %v, want exactly the limit of 3 — a widened rerank pool "+
			"must not leak into a search with no reranker", len(got), names(got))
	}
}

// A single result is still reranked.
//
// Reranking one candidate cannot reorder anything, so short-circuiting it looks
// free. It is not: the reranker replaces Score with its own, which unlike a
// fused rank is a relevance estimate meaningful on its own. Skipping the call
// would make Score's meaning depend on how many results came back, and
// MatchType would stop saying "rerank" exactly when someone is looking at one
// result closely.
func TestRerankRunsForASingleResult(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}
	const pid = "p"
	addTopic(t, store, "marmalade", "the only candidate", pid)

	stub := &stubReranker{prefer: "only"}
	cfg := DefaultSearchConfig()
	cfg.Reranker = stub

	got, err := store.HybridSearch(pid, "marmalade", nil, cfg)
	if err != nil {
		t.Fatalf("HybridSearch: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d results, want 1", len(got))
	}
	if len(stub.calls) != 1 {
		t.Fatalf("the reranker ran %d times for a single result, want 1", len(stub.calls))
	}
	if got[0].Score != 1.0 {
		t.Errorf("Score = %v, want the reranker's 1.0 — a single result still carries its "+
			"fused score, so Score means different things at different result counts",
			got[0].Score)
	}
	if !strings.Contains(got[0].MatchType, "rerank") {
		t.Errorf("MatchType = %q, want it to record that a reranker ran", got[0].MatchType)
	}
}

// The forward-pass budget must not cap the page.
//
// rerankPoolMax bounds how many candidates can afford a model pass. It is a
// cost bound, and for a while it doubled as a page bound: a caller asking for
// 150 results with a reranker configured got 100, silently, with more than 150
// matching entities in the graph. Both halves have to hold at once —
//
//  1. the page is filled to the requested limit; and
//  2. the reranker is still asked to score only rerankPool(limit) documents.
//
// Asserting (1) alone would pass for a fix that just reranks everything, which
// is the cost bound removed rather than decoupled.
func TestRerankPoolDoesNotCapThePage(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}
	const pid = "p"

	// More matching entities than the page, and a page larger than the cap.
	const entities = rerankPoolMax + 60 // 160
	const limit = rerankPoolMax + 50    // 150
	for i := 0; i < entities; i++ {
		addTopic(t, store, fmt.Sprintf("marmalade %03d", i), "body text", pid)
	}

	stub := &stubReranker{prefer: "body"}
	cfg := DefaultSearchConfig()
	cfg.Limit = limit
	cfg.Reranker = stub

	got, err := store.HybridSearch(pid, "marmalade", nil, cfg)
	if err != nil {
		t.Fatalf("HybridSearch: %v", err)
	}

	if len(got) != limit {
		t.Errorf("got %d results for a limit of %d; %d entities match. The rerank pool's "+
			"cost cap (%d) must not bound the page — a caller asking for %d results and "+
			"getting %d has no way to tell that happened",
			len(got), limit, entities, rerankPoolMax, limit, len(got))
	}

	if len(stub.calls) != 1 {
		t.Fatalf("the reranker ran %d times, want 1", len(stub.calls))
	}
	wantScored := cfg.rerankPool(limit)
	if wantScored != rerankPoolMax {
		t.Fatalf("fixture invalid: rerankPool(%d) = %d, want the cap %d so this test "+
			"exercises a page wider than the pool", limit, wantScored, rerankPoolMax)
	}
	if n := len(stub.calls[0]); n != wantScored {
		t.Errorf("the reranker was asked to score %d documents, want exactly the pool's "+
			"%d. Filling the page by paying for a forward pass on every candidate removes "+
			"the cost bound instead of decoupling it from the page", n, wantScored)
	}

	// The scored head sits above the unscored tail, and no result is repeated —
	// the merge must not drop or duplicate a candidate when it stitches the two
	// back together.
	seen := make(map[string]bool, len(got))
	for _, r := range got {
		if seen[r.Entity.ID] {
			t.Fatalf("entity %s appears twice in %d results; the head/tail merge "+
				"duplicated a candidate", r.Entity.ID, len(got))
		}
		seen[r.Entity.ID] = true
	}
	for i, r := range got[:wantScored] {
		if !strings.Contains(r.MatchType, "rerank") {
			t.Errorf("result %d has MatchType %q; the first %d results are the reranked "+
				"head and should record that a reranker ran", i, r.MatchType, wantScored)
			break
		}
	}
	for i, r := range got[wantScored:] {
		if strings.Contains(r.MatchType, "rerank") {
			t.Errorf("result %d has MatchType %q; results past the pool kept their fused "+
				"order and were never scored", wantScored+i, r.MatchType)
			break
		}
	}
}

// The pool is bounded, and bounded above the page.
func TestRerankPoolBounds(t *testing.T) {
	cases := []struct {
		name  string
		cfg   SearchConfig
		limit int
		want  int
	}{
		{"unset multiplies the limit", SearchConfig{}, 10, 50},
		{"explicit value is honoured", SearchConfig{RerankPool: 12}, 10, 12},
		{"below the page is raised to it", SearchConfig{RerankPool: 3}, 10, 10},
		{"above the cap is capped", SearchConfig{RerankPool: 10000}, 10, rerankPoolMax},
		{"a large limit is capped too", SearchConfig{}, 200, rerankPoolMax},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.cfg.rerankPool(c.limit); got != c.want {
				t.Errorf("rerankPool(%d) = %d, want %d", c.limit, got, c.want)
			}
		})
	}
}

// A document is bounded, and the bound cuts on a rune boundary.
//
// The string goes straight into a cross-encoder's tokenizer. A half-written
// rune becomes a replacement character inside the model, where nothing can
// report it.
func TestRerankDocumentBoundsOnRuneBoundaries(t *testing.T) {
	const max = 100

	// Three-byte runes, so a byte-wise cut lands mid-rune unless guarded — but
	// only for the right budget. "topic: " is 7 bytes and the runes are 3, so a
	// budget of 100 cuts at exactly 7+93 and lands ON a boundary by luck; the
	// rune guard could be deleted and a single-value test would still pass
	// (mutation-confirmed). Sweeping consecutive budgets guarantees at least
	// one off-boundary cut and keeps it that way if the prefix ever changes
	// length.
	for _, budget := range []int{98, 99, 100, 101, 102, 103} {
		long := &SearchResult{
			Entity: &Entity{ID: "e", Name: strings.Repeat("日", 200), Type: "topic"},
		}
		doc := rerankDocument(long, budget)
		if len(doc) > budget {
			t.Errorf("budget %d: document is %d bytes", budget, len(doc))
		}
		if !utf8Valid(doc) {
			t.Errorf("budget %d: document %q is not valid UTF-8; the cut split a rune",
				budget, doc)
		}
	}

	// The observation loop never appends past the budget, so the FINAL cut is
	// reachable only through the part written unconditionally: the entity's
	// type and name.
	r := &SearchResult{
		Entity: &Entity{ID: "e", Name: strings.Repeat("日", 200), Type: "topic"},
	}
	doc := rerankDocument(r, max)

	// Several observations that fit all land, newest-first. This is the case
	// that the `break`-on-overflow version got wrong: it stopped at the first
	// observation it could not fit and discarded everything behind it.
	multi := &SearchResult{
		Entity: &Entity{ID: "e", Name: "name", Type: "topic"},
		Observations: []*Observation{
			{Content: "newest note"},
			{Content: "older note"},
		},
	}
	doc = rerankDocument(multi, max)
	for _, want := range []string{"name", "newest note", "older note"} {
		if !strings.Contains(doc, want) {
			t.Errorf("document %q is missing %q; every observation that fits in the "+
				"budget should reach the model", doc, want)
		}
	}

	// An observation too long for the remaining budget contributes its prefix
	// rather than being dropped, and the budget is actually used. Dropping it
	// would waste the rest of the window; skipping it to fit a later, shorter
	// observation would order the material by size, so the model would read an
	// old short note instead of the newest long one.
	overflowing := &SearchResult{
		Entity:       &Entity{ID: "e", Name: "name", Type: "topic"},
		Observations: []*Observation{{Content: strings.Repeat("x", max*3)}},
	}
	doc = rerankDocument(overflowing, max)
	if len(doc) > max {
		t.Errorf("document is %d bytes, want at most %d", len(doc), max)
	}
	if len(doc) < max-1 {
		t.Errorf("document is only %d of %d bytes; an oversized observation should fill "+
			"the remaining budget with its prefix, not be dropped", len(doc), max)
	}
	if !strings.Contains(doc, "xxx") {
		t.Errorf("document %q contains none of the oversized observation", doc)
	}
}

func utf8Valid(s string) bool {
	for _, r := range s {
		if r == '�' {
			return false
		}
	}
	return true
}

// One page, one scale.
//
// Reranking only the head leaves the tail holding fused RRF sums while the head
// holds cross-encoder logits. Those are not comparable, and the failure is not
// cosmetic: logits are routinely negative for a weak match and an RRF sum is
// always positive, so the tail can report a HIGHER Score than the head ranked
// above it. Score is the field every consumer sees and the field this package
// sorts by elsewhere, so a caller re-sorting the page it was handed would put
// the worst candidates on top.
//
// The stub's offset puts the entire head below zero, which is what makes the
// inversion reachable rather than theoretical.
func TestRerankTailSharesTheHeadsScale(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}
	const pid = "p"

	const entities = rerankPoolMax + 60 // 160
	const limit = rerankPoolMax + 50    // 150
	for i := 0; i < entities; i++ {
		addTopic(t, store, fmt.Sprintf("marmalade %03d", i), "body text", pid)
	}

	cfg := DefaultSearchConfig()
	cfg.Limit = limit
	cfg.Reranker = &stubReranker{prefer: "body", offset: -5}

	got, err := store.HybridSearch(pid, "marmalade", nil, cfg)
	if err != nil {
		t.Fatalf("HybridSearch: %v", err)
	}
	pool := cfg.rerankPool(limit)
	if len(got) <= pool {
		t.Fatalf("fixture invalid: %d results for a pool of %d — this test needs a page "+
			"wider than the pool to have a tail at all", len(got), pool)
	}

	for i := 1; i < len(got); i++ {
		if got[i].Score > got[i-1].Score {
			t.Fatalf("Score rises from %g at rank %d to %g at rank %d. One page must carry "+
				"one scale: anything re-sorting this page by Score would reorder it",
				got[i-1].Score, i-1, got[i].Score, i)
		}
	}

	// Stated as a separate property, because monotonicity alone would hold for
	// a tail that merely happened to sort low. Every tail score must be below
	// every head score, which is the ordering rerank-top-K already committed
	// to when it decided the tail could not be promoted.
	headMin := got[0].Score
	for _, r := range got[:pool] {
		if r.Score < headMin {
			headMin = r.Score
		}
	}
	for i, r := range got[pool:] {
		if r.Score >= headMin {
			t.Fatalf("tail result %d scores %g, at or above the head's lowest %g; the tail "+
				"was never scored by the model and cannot outrank a row that was",
				pool+i, r.Score, headMin)
		}
	}

	// The scale is now shared, so MatchType is the only thing left that says
	// which rows a model actually read. It must still say it.
	if !strings.Contains(got[0].MatchType, "rerank") {
		t.Errorf("head MatchType = %q, want it to record that a reranker ran", got[0].MatchType)
	}
	if mt := got[pool].MatchType; strings.Contains(mt, "rerank") {
		t.Errorf("tail MatchType = %q; sharing the head's scale must not claim the tail "+
			"was scored by the model", mt)
	}
}

// A rerank that FAILS must not have its tail anchored.
//
// On the failure and no-op paths the head is handed back untouched, so head and
// tail are both still on the fused RRF scale — which is already one scale and
// already monotone. Anchoring the tail below a head that holds RRF sums would
// take a consistent page and push the tail onto a scale nothing produced,
// turning a degraded search into a wrong one. This is why rescoreTail is gated
// on rerank's `scored` and not on its error being nil: the no-op paths return
// neither scores nor an error.
func TestRerankFailureLeavesOnePageOnTheFusedScale(t *testing.T) {
	store := bm25Store(t)
	if err := store.EnsureFTSIndexes(); err != nil {
		t.Fatalf("EnsureFTSIndexes: %v", err)
	}
	const pid = "p"

	const entities = rerankPoolMax + 60
	const limit = rerankPoolMax + 50
	for i := 0; i < entities; i++ {
		addTopic(t, store, fmt.Sprintf("marmalade %03d", i), "body text", pid)
	}

	cfg := DefaultSearchConfig()
	cfg.Limit = limit
	cfg.Reranker = &stubReranker{prefer: "body", err: errors.New("model unreachable")}

	got, err := store.HybridSearch(pid, "marmalade", nil, cfg)
	if err != nil {
		t.Fatalf("HybridSearch: %v; a reranker failure must degrade to the fused order", err)
	}
	pool := cfg.rerankPool(limit)
	if len(got) <= pool {
		t.Fatalf("fixture invalid: %d results for a pool of %d", len(got), pool)
	}

	for i, r := range got {
		if r.Score <= 0 {
			t.Fatalf("result %d scores %g; every row should still carry its positive fused "+
				"RRF sum, so a non-positive score means the tail was anchored to a head "+
				"the model never scored", i, r.Score)
		}
	}
	for i := 1; i < len(got); i++ {
		if got[i].Score > got[i-1].Score {
			t.Fatalf("Score rises from %g at rank %d to %g at rank %d on the fallback path",
				got[i-1].Score, i-1, got[i].Score, i)
		}
	}
}

// rescoreTail's three properties, pinned directly.
func TestRescoreTail(t *testing.T) {
	// Deliberately NOT sorted, and the minimum is not first. Reading the anchor
	// off head[0] would put the tail above head[1] — an inversion inside the
	// page — and would pass a test whose head happened to be sorted.
	head := []*SearchResult{
		{Entity: &Entity{ID: "h0"}, Score: 1.0},
		{Entity: &Entity{ID: "h1"}, Score: -3.0},
		{Entity: &Entity{ID: "h2"}, Score: 0.5},
	}
	tail := make([]*SearchResult, 5)
	for i := range tail {
		tail[i] = &SearchResult{Entity: &Entity{ID: fmt.Sprintf("t%d", i)}, Score: 0.03}
	}

	rescoreTail(head, tail)

	const headMin = -3.0
	for i, r := range tail {
		if r.Score >= headMin {
			t.Errorf("tail[%d] = %g, want strictly below the head's minimum %g",
				i, r.Score, headMin)
		}
		if r.Score <= headMin-rerankTailGap {
			t.Errorf("tail[%d] = %g, want above headMin-gap (%g); an unbounded tail would "+
				"run away from the head's scale as the page grows",
				i, r.Score, headMin-rerankTailGap)
		}
		if i > 0 && r.Score >= tail[i-1].Score {
			t.Errorf("tail[%d] = %g is not below tail[%d] = %g; the tail keeps its fused "+
				"ORDER, so its scores must descend with it", i, r.Score, i-1, tail[i-1].Score)
		}
	}

	// A head that was never scored is not an anchor, and neither is no head.
	for _, c := range []struct {
		name       string
		head, tail []*SearchResult
	}{
		{"no head", nil, []*SearchResult{{Entity: &Entity{ID: "t"}, Score: 0.03}}},
		{"no tail", head, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := make([]float64, len(c.tail))
			for i, r := range c.tail {
				before[i] = r.Score
			}
			rescoreTail(c.head, c.tail)
			for i, r := range c.tail {
				if r.Score != before[i] {
					t.Errorf("tail[%d] moved from %g to %g with %s", i, before[i], r.Score, c.name)
				}
			}
		})
	}
}
