package kglib

import (
	"fmt"
	"math/rand"
	"sort"
	"testing"

	"github.com/coder/hnsw"
)

// Exhaustive vector search exists to give a measurement a fixed instrument —
// see vectorPopulation.exactSearch. These tests pin the three properties that
// makes it worth having: it returns the TRUE nearest neighbours, it returns
// them in the same order every time including under ties, and the mode it was
// built in cannot be confused with the other one.
//
// What is deliberately NOT tested: that the approximate path is wrong. It is
// allowed to miss neighbours — that is what approximate means — and a test
// asserting a particular miss would pin one graph shape rather than any
// behaviour. See hnswSeed for why the divergence resists unit testing and had
// to be measured on the real graph instead.

// axisVec returns a d-dimensional vector pointing mostly along axis `axis`,
// with `noise` spread over the others, so similarity to a query along one axis
// is ordered and predictable without depending on float details.
func axisVec(d, axis int, noise float32) []float32 {
	v := make([]float32, d)
	for i := range v {
		v[i] = noise
	}
	v[axis] = 1
	return v
}

func keysOf(nodes []hnsw.Node[string]) []string {
	out := make([]string, len(nodes))
	for i, n := range nodes {
		out[i] = n.Key
	}
	return out
}

func TestExactSearchReturnsTrueNearest(t *testing.T) {
	const d = 16
	pop := newVectorPopulation(true)

	// Five vectors whose similarity to a query along axis 0 is strictly
	// ordered: the more noise, the lower the cosine against a clean axis-0
	// query. Inserted in the REVERSE of the expected answer so returning
	// insertion order would fail.
	noise := []float32{0.8, 0.6, 0.4, 0.2, 0.0}
	for i, n := range noise {
		pop.add([]hnsw.Node[string]{hnsw.MakeNode(fmt.Sprintf("v%d", i), axisVec(d, 0, n))})
	}

	got := keysOf(pop.search(axisVec(d, 0, 0), 3))
	want := []string{"v4", "v3", "v2"}
	if len(got) != len(want) {
		t.Fatalf("search returned %d nodes, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("rank %d: got %s, want %s (full order %v)", i, got[i], want[i], got)
		}
	}
}

func TestExactSearchScansWholePopulation(t *testing.T) {
	// The property an approximate index cannot offer: the single best vector is
	// found however many vectors it is buried among, and wherever it was
	// inserted. A graph search can legitimately fail this.
	const d = 32
	const n = 500
	pop := newVectorPopulation(true)

	rng := rand.New(rand.NewSource(1)) //nolint:gosec // fixture, not secrecy
	nodes := make([]hnsw.Node[string], 0, n)
	for i := 0; i < n; i++ {
		v := make([]float32, d)
		for j := range v {
			v[j] = rng.Float32()
		}
		nodes = append(nodes, hnsw.MakeNode(fmt.Sprintf("noise%03d", i), v))
	}
	// The answer sits in the middle of the insertion order, pointing at an axis
	// the random vectors only weakly cover.
	answer := axisVec(d, 7, 0)
	nodes = append(nodes[:n/2], append([]hnsw.Node[string]{hnsw.MakeNode("answer", answer)}, nodes[n/2:]...)...)
	pop.add(nodes)

	got := pop.search(answer, 1)
	if len(got) != 1 || got[0].Key != "answer" {
		t.Errorf("searching for the exact stored vector returned %v, want [answer]", keysOf(got))
	}
}

func TestExactSearchOrderIsTotalUnderTies(t *testing.T) {
	// Identical vectors tie on similarity, so only the key tiebreak decides the
	// order — and a truncation at k is reproducible only if that order is
	// total. Build the same tied set twice in different insertion orders and
	// require the same answer: without the tiebreak, sort.Slice is not stable
	// and the two disagree.
	const d = 8
	v := axisVec(d, 0, 0.1)
	keys := []string{"a", "b", "c", "d", "e"}

	forward := newVectorPopulation(true)
	for _, k := range keys {
		forward.add([]hnsw.Node[string]{hnsw.MakeNode(k, v)})
	}
	reverse := newVectorPopulation(true)
	for i := len(keys) - 1; i >= 0; i-- {
		reverse.add([]hnsw.Node[string]{hnsw.MakeNode(keys[i], v)})
	}

	query := axisVec(d, 0, 0)
	gotF := keysOf(forward.search(query, 3))
	gotR := keysOf(reverse.search(query, 3))

	want := []string{"a", "b", "c"}
	for i := range want {
		if gotF[i] != want[i] {
			t.Errorf("forward insertion, rank %d: got %s, want %s (%v)", i, gotF[i], want[i], gotF)
		}
		if gotR[i] != want[i] {
			t.Errorf("reverse insertion, rank %d: got %s, want %s (%v)", i, gotR[i], want[i], gotR)
		}
	}
}

func TestExactSearchIsDeterministic(t *testing.T) {
	// Determinism here means agreement with the one ranking the vectors define,
	// NOT merely that repeated calls agree. Repetition alone proves nothing
	// about this: HNSW is also deterministic within a single process — its
	// divergence is between processes, across graph builds, which no in-process
	// test can reach (see hnswSeed). A repetition-only test therefore passes
	// just as happily when `search` is routed to the graph, so it would not
	// notice the exact path being bypassed entirely.
	//
	// What does notice is ground truth computed independently, below, from the
	// same definition of cosine the ranking must satisfy. The two together —
	// the right answer, and the same answer every time — are the guarantee a
	// measurement needs; the graph can offer the second without the first.
	const d = 24
	const n = 200
	pop := newVectorPopulation(true)
	rng := rand.New(rand.NewSource(7)) //nolint:gosec // fixture, not secrecy
	vecs := map[string][]float32{}
	for i := 0; i < n; i++ {
		v := make([]float32, d)
		for j := range v {
			v[j] = rng.Float32()
		}
		key := fmt.Sprintf("n%03d", i)
		vecs[key] = v
		pop.add([]hnsw.Node[string]{hnsw.MakeNode(key, v)})
	}

	query := make([]float32, d)
	for j := range query {
		query[j] = rng.Float32()
	}

	if pop.graph != nil {
		t.Fatal("exact population has a graph; this test would measure the approximate path")
	}

	// Ground truth: score every vector, order by similarity then key — the same
	// total order exactSearch must produce, derived here rather than borrowed
	// from it.
	type pair struct {
		key string
		sim float64
	}
	truth := make([]pair, 0, n)
	for key, v := range vecs {
		truth = append(truth, pair{key, cosineSimilarity32(query, v)})
	}
	sort.Slice(truth, func(a, b int) bool {
		if truth[a].sim != truth[b].sim {
			return truth[a].sim > truth[b].sim
		}
		return truth[a].key < truth[b].key
	})

	const k = 10
	for run := 0; run < 20; run++ {
		got := keysOf(pop.search(query, k))
		if len(got) != k {
			t.Fatalf("run %d returned %d nodes, want %d", run, len(got), k)
		}
		for r := range got {
			if got[r] != truth[r].key {
				t.Fatalf("run %d, rank %d: got %s (sim %.6f), want %s (sim %.6f)",
					run, r, got[r], cosineSimilarity32(query, vecs[got[r]]),
					truth[r].key, truth[r].sim)
			}
		}
	}
}

func TestExactSearchClampsK(t *testing.T) {
	const d = 4
	pop := newVectorPopulation(true)
	pop.add([]hnsw.Node[string]{
		hnsw.MakeNode("a", axisVec(d, 0, 0)),
		hnsw.MakeNode("b", axisVec(d, 1, 0)),
	})

	if got := pop.search(axisVec(d, 0, 0), 99); len(got) != 2 {
		t.Errorf("k above the population size returned %d nodes, want 2", len(got))
	}
	if got := pop.search(axisVec(d, 0, 0), 0); got != nil {
		t.Errorf("k=0 returned %v, want nil", keysOf(got))
	}
	empty := newVectorPopulation(true)
	if got := empty.search(axisVec(d, 0, 0), 5); got != nil {
		t.Errorf("empty population returned %v, want nil", keysOf(got))
	}
}

func TestEachModeStoresVectorsOnce(t *testing.T) {
	// Each mode populates exactly the store it reads and leaves the other empty.
	// The cost claim in exactSearch's doc comment — that an exact population
	// skips the graph build entirely — holds only if no graph is built; the
	// mirror of it, that approximate mode pays nothing for a slice nothing
	// reads, holds only if that slice stays empty.
	//
	// This test used to assert the OPPOSITE of that second half: it required an
	// approximate population to retain `nodes` too, annotated "ground truth for
	// recall". No code ever used it that way — every recall measurement builds a
	// separate exact population — so the assertion pinned a capability that did
	// not exist, which is how a false doc comment survives review.
	const d = 4
	node := []hnsw.Node[string]{hnsw.MakeNode("a", axisVec(d, 0, 0))}

	exact := newVectorPopulation(true)
	exact.add(node)
	if exact.graph != nil {
		t.Error("exact population built an HNSW graph")
	}
	if len(exact.nodes) != 1 {
		t.Errorf("exact population holds %d nodes, want 1 — exactSearch has nothing to scan without them", len(exact.nodes))
	}

	approx := newVectorPopulation(false)
	approx.add(node)
	if approx.graph == nil {
		t.Error("approximate population built no HNSW graph")
	}
	if len(approx.nodes) != 0 {
		t.Errorf("approximate population retained %d nodes; nothing reads them, so they are per-vector dead weight on every index build", len(approx.nodes))
	}

	// Counted in both modes regardless of which store holds the vectors: the
	// widening loop in `nearest` uses it as its ceiling either way.
	if approx.nodeCount != 1 || exact.nodeCount != 1 {
		t.Errorf("nodeCount: exact=%d approx=%d, want 1 each", exact.nodeCount, approx.nodeCount)
	}
}

func TestSetExactVectorSearchDiscardsCachedIndices(t *testing.T) {
	// An index built under one mode must never be served under the other: an
	// exact population has no graph, so a cached approximate index served as
	// "exact" would answer approximately while the report's header said
	// otherwise. The cache is keyed only by project, so the only thing that can
	// enforce this is the discard.
	c := newVectorIndexCache()
	built := 0
	build := func(exact bool) (*projectIndex, error) {
		built++
		return &projectIndex{
			entityVecs: newVectorPopulation(exact),
			obsVecs:    newVectorPopulation(exact),
			entities:   map[string]*Entity{},
		}, nil
	}

	idx, err := c.get("p", build)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if idx.entityVecs.graph == nil {
		t.Fatal("default mode built an exact index; the default is approximate")
	}
	if _, err = c.get("p", build); err != nil {
		t.Fatalf("get: %v", err)
	}
	if built != 1 {
		t.Errorf("a second get rebuilt the index (%d builds), want a cache hit", built)
	}

	c.setExact(true)
	if !c.exactMode() {
		t.Error("exactMode did not report the mode just set")
	}
	idx, err = c.get("p", build)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if built != 2 {
		t.Errorf("switching modes served the stale index (%d builds), want a rebuild", built)
	}
	if idx.entityVecs.graph != nil {
		t.Error("index rebuilt after setExact(true) still has an HNSW graph")
	}

	// Setting the same mode again is not a reason to throw a warm index away.
	c.setExact(true)
	if _, err = c.get("p", build); err != nil {
		t.Fatalf("get: %v", err)
	}
	if built != 2 {
		t.Errorf("setting an unchanged mode discarded the index (%d builds)", built)
	}
}

func TestExactAndApproximateAgreeOnStoredVectors(t *testing.T) {
	// End to end through the Store, which is what the --exact-vectors flag
	// reaches: the same graph searched both ways must return the same entities
	// for a query whose answer is unambiguous. This is a seam test, not a
	// recall comparison — the point is that switching the mode does not change
	// what a result MEANS, only how it was computed.
	store := setupTestStore(t)
	defer store.Close()

	const pid = "exact-test"
	const d = 32
	want := ""
	for i := 0; i < 12; i++ {
		e, err := store.CreateEntity(fmt.Sprintf("sym%02d", i), "function", pid)
		if err != nil {
			t.Fatalf("CreateEntity: %v", err)
		}
		// Entity i points along axis i, so a query along axis 3 has exactly one
		// best answer and no tie to resolve.
		if err := store.SetEmbedding(e.ID, pid, axisVec(d, i, 0.01)); err != nil {
			t.Fatalf("SetEmbedding: %v", err)
		}
		if i == 3 {
			want = e.ID
		}
	}

	query := axisVec(d, 3, 0)
	for _, exact := range []bool{false, true} {
		store.SetExactVectorSearch(exact)
		if store.ExactVectorSearch() != exact {
			t.Fatalf("ExactVectorSearch() = %v after setting %v", store.ExactVectorSearch(), exact)
		}
		results, err := store.VectorSearch(pid, query, 5)
		if err != nil {
			t.Fatalf("exact=%v: VectorSearch: %v", exact, err)
		}
		if len(results) == 0 {
			t.Fatalf("exact=%v: no results", exact)
		}
		if results[0].Entity.ID != want {
			t.Errorf("exact=%v: top result is %s, want %s",
				exact, results[0].Entity.Name, want)
		}
	}
}

func TestExactSearchMatchesAFullSortAtEveryK(t *testing.T) {
	// exactSearch selects the top k with a bounded heap instead of sorting the
	// whole population. The heap is only correct if its comparator is the exact
	// inverse of the output order — ties included — so this pins the one
	// property that catches any disagreement: for every k, the selection must
	// equal the first k of a full sort computed independently here.
	//
	// Heavy ties on purpose. With distinct similarities almost any wrong
	// comparator still returns the right SET, and the bug would only show in the
	// order; with many equal scores the key tiebreak decides membership too, so
	// an inverted or half-inverted comparator evicts the wrong vector and the
	// set itself changes.
	const d = 16
	const n = 300
	pop := newVectorPopulation(true)
	rng := rand.New(rand.NewSource(23)) //nolint:gosec // fixture, not secrecy
	vecs := map[string][]float32{}
	for i := 0; i < n; i++ {
		v := make([]float32, d)
		for j := range v {
			// Quantised hard, so many vectors land on identical similarities.
			v[j] = float32(rng.Intn(3))
		}
		key := fmt.Sprintf("n%03d", i)
		vecs[key] = v
		pop.add([]hnsw.Node[string]{hnsw.MakeNode(key, v)})
	}

	query := make([]float32, d)
	for j := range query {
		query[j] = float32(rng.Intn(3))
	}

	// The reference: score everything, sort by the output order, take k.
	type pair struct {
		key string
		sim float64
	}
	truth := make([]pair, 0, n)
	for key, v := range vecs {
		truth = append(truth, pair{key, cosineSimilarity32(query, v)})
	}
	sort.Slice(truth, func(a, b int) bool {
		if truth[a].sim != truth[b].sim {
			return truth[a].sim > truth[b].sim
		}
		return truth[a].key < truth[b].key
	})

	// Boundaries worth hitting: below, at, and above the population size, plus
	// the k=40 the real search asks for.
	for _, k := range []int{1, 2, 7, 40, 299, 300, 301} {
		got := keysOf(pop.search(query, k))
		want := k
		if want > n {
			want = n
		}
		if len(got) != want {
			t.Fatalf("k=%d returned %d nodes, want %d", k, len(got), want)
		}
		for i := range got {
			if got[i] != truth[i].key {
				t.Fatalf("k=%d, rank %d: got %s (sim %.6f), want %s (sim %.6f) — "+
					"the heap's comparator disagrees with the output order",
					k, i, got[i], cosineSimilarity32(query, vecs[got[i]]),
					truth[i].key, truth[i].sim)
			}
		}
	}
}
