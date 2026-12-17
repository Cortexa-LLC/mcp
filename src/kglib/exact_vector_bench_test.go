package kglib

import (
	"fmt"
	"math/rand"
	"os"
	"testing"

	"github.com/coder/hnsw"
)

// What an approximate index actually buys, at the corpus sizes this tool sees.
//
// The question is not "is HNSW faster than a scan" — asymptotically it is, and
// at some size the answer stops being close. The question is where the
// crossover sits for a graph that is held in memory and REBUILT ONCE PER
// PROCESS: a `kg search` invocation pays the build and then runs a handful of
// queries, so the honest comparison is amortised build-plus-query, not query
// alone. BenchmarkVectorIndexBuild and BenchmarkVectorSearchExactVsHNSW measure
// the two halves separately so the crossover can be computed for any query
// count rather than assumed for one.
//
// Vectors are EmbeddingDims wide because that is what the column holds. Note
// that qwen3-embedding:0.6b emits 1024 and is zero-padded to 1536 on write
// (fitEmbedding), so a third of every dot product below multiplies zeros — a
// real cost of the fixed column width, paid by the exact path in full and by
// the graph on every distance it computes too.

// benchSizes are the corpus sizes worth knowing about: a small project, this
// repository's own graph (~2,900 vectors across both populations as of
// December 2026), and an order of magnitude beyond it.
var benchSizes = []int{250, 2500, 25000}

// benchNodes builds n deterministic pseudo-random vectors. Deterministic so two
// runs of the benchmark measure the same work; pseudo-random because real
// embeddings are dense and the scan's cost does not depend on their content.
func benchNodes(n int) []hnsw.Node[string] {
	rng := rand.New(rand.NewSource(int64(n))) //nolint:gosec // fixture, not secrecy
	nodes := make([]hnsw.Node[string], n)
	for i := range nodes {
		v := make([]float32, EmbeddingDims)
		for j := range v {
			v[j] = rng.Float32()*2 - 1
		}
		nodes[i] = hnsw.MakeNode(fmt.Sprintf("n%06d", i), v)
	}
	return nodes
}

func benchVectorQuery() []float32 {
	rng := rand.New(rand.NewSource(99)) //nolint:gosec // fixture, not secrecy
	q := make([]float32, EmbeddingDims)
	for j := range q {
		q[j] = rng.Float32()*2 - 1
	}
	return q
}

// BenchmarkVectorIndexBuild measures what each mode costs to make searchable.
// This is the cost a process pays before its FIRST query, once, and it is where
// the two modes differ most: exact mode appends a slice, approximate mode
// inserts every vector into a graph.
func BenchmarkVectorIndexBuild(b *testing.B) {
	for _, n := range benchSizes {
		nodes := benchNodes(n)
		for _, exact := range []bool{true, false} {
			name := fmt.Sprintf("n=%d/%s", n, modeName(exact))
			b.Run(name, func(b *testing.B) {
				b.ReportMetric(float64(n), "vectors")
				for i := 0; i < b.N; i++ {
					pop := newVectorPopulation(exact)
					pop.add(nodes)
				}
			})
		}
	}
}

// BenchmarkVectorSearchExactVsHNSW measures one query against a warm index, for
// k=40 — DefaultSearchConfig().Limit of 20 times the vectorOverfetch of 4 is
// 80, split across two populations, so 40 per population is the realistic ask
// for a default search before any widening.
//
// Build cost is excluded deliberately, and must be added back per process to
// compare the modes honestly: see BenchmarkVectorIndexBuild and the crossover
// arithmetic in docs/kg-cli-reference.md.
func BenchmarkVectorSearchExactVsHNSW(b *testing.B) {
	const k = 40
	query := benchVectorQuery()
	for _, n := range benchSizes {
		nodes := benchNodes(n)
		for _, exact := range []bool{true, false} {
			pop := newVectorPopulation(exact)
			pop.add(nodes)
			b.Run(fmt.Sprintf("n=%d/%s", n, modeName(exact)), func(b *testing.B) {
				b.ReportMetric(float64(n), "vectors")
				for i := 0; i < b.N; i++ {
					if got := pop.search(query, k); len(got) == 0 {
						b.Fatal("search returned nothing")
					}
				}
			})
		}
	}
}

// BenchmarkVectorSearchRecall is not a timing benchmark: it reports how many
// of the true k nearest the graph actually finds, which is the quality the
// speed above is traded for. Run with -benchtime=1x; the metric, not the
// ns/op, is the output.
//
// Ground truth comes from a SECOND population built over the same vectors in
// exact mode, not from the graph-backed one: an approximate population retains
// no flat vector list, because nothing reads it (see vectorPopulation). Here
// both are built from one in-memory fixture, so the duplication costs an
// insertion pass and no extra Kuzu read; TestVectorIndexRecallAgainstExact
// pays for two real builds, which is the honest price of comparing an
// approximate index against an exact one.
func BenchmarkVectorSearchRecall(b *testing.B) {
	const k = 40
	query := benchVectorQuery()
	for _, n := range benchSizes {
		nodes := benchNodes(n)
		approx := newVectorPopulation(false)
		approx.add(nodes)
		exact := newVectorPopulation(true)
		exact.add(nodes)

		b.Run(fmt.Sprintf("n=%d", n), func(b *testing.B) {
			truth := map[string]bool{}
			for _, node := range exact.search(query, k) {
				truth[node.Key] = true
			}
			found := 0
			got := approx.search(query, k)
			for _, node := range got {
				if truth[node.Key] {
					found++
				}
			}
			b.ReportMetric(float64(found)/float64(k), "recall@40")
			b.ReportMetric(float64(len(got)), "returned")
		})
	}
}

func modeName(exact bool) string {
	if exact {
		return "exact"
	}
	return "hnsw"
}

// recallDBEnv points this at a real knowledge graph. The synthetic recall
// figures above are measured over uniformly random vectors, and in 1536
// dimensions those are very nearly equidistant from everything — the "true top
// 40" is then a near-arbitrary slice of a near-tie, so a graph search missing
// it says more about the fixture than about the index. Real embeddings occupy a
// far lower-dimensional manifold inside the column's width, and that is the
// geometry the index actually faces.
//
//	KG_VECTOR_RECALL_DB=/path/to/knowledge.db \
//	  go test -run TestVectorIndexRecallAgainstExact -v ./...
const recallDBEnv = "KG_VECTOR_RECALL_DB"

// TestVectorIndexRecallAgainstExact reports how much of the true neighbourhood
// the approximate index finds on a real graph. It asserts nothing: recall is a
// property of the graph being searched, not of this code, so there is no
// threshold to fail against. It exists so the figure can be regenerated rather
// than quoted.
//
// Queries are the normalised mean of three randomly chosen stored vectors. Not
// uniform noise, for the reason above; not a stored vector verbatim, because
// retrieving the exact vector you asked for is the one query an approximate
// index never misses, so it would measure nothing. A centroid of a few real
// embeddings sits on the same manifold a real query lands on without being
// any stored point.
func TestVectorIndexRecallAgainstExact(t *testing.T) {
	dbPath := os.Getenv(recallDBEnv)
	if dbPath == "" {
		t.Skipf("set %s to a knowledge.db to measure recall on real embeddings", recallDBEnv)
	}

	store, err := OpenStoreReadOnly(dbPath)
	if err != nil {
		t.Fatalf("open %s: %v", dbPath, err)
	}
	defer store.Close()

	projectID := os.Getenv("KG_VECTOR_RECALL_PROJECT")
	if projectID == "" {
		projectID = "mcp"
	}

	approxIdx, err := store.buildIndex(projectID, false)
	if err != nil {
		t.Fatalf("build approximate index: %v", err)
	}
	exactIdx, err := store.buildIndex(projectID, true)
	if err != nil {
		t.Fatalf("build exact index: %v", err)
	}

	rng := rand.New(rand.NewSource(11)) //nolint:gosec // fixture, not secrecy
	for _, pop := range []struct {
		name          string
		approx, exact *vectorPopulation
	}{
		{"entities", approxIdx.entityVecs, exactIdx.entityVecs},
		{"observations", approxIdx.obsVecs, exactIdx.obsVecs},
	} {
		if pop.approx.nodeCount == 0 {
			t.Logf("%s: empty, skipped", pop.name)
			continue
		}
		for _, k := range []int{10, 40} {
			total := 0.0
			const trials = 50
			for i := 0; i < trials; i++ {
				query := centroidQuery(rng, pop.exact.nodes, 3)
				truth := map[string]bool{}
				for _, n := range pop.exact.search(query, k) {
					truth[n.Key] = true
				}
				found := 0
				for _, n := range pop.approx.search(query, k) {
					if truth[n.Key] {
						found++
					}
				}
				total += float64(found) / float64(len(truth))
			}
			t.Logf("%s (n=%d): approximate recall@%d = %.3f over %d queries",
				pop.name, pop.approx.nodeCount, k, total/trials, trials)
		}
	}
}

// centroidQuery averages m randomly chosen vectors. Cosine ignores magnitude,
// so the mean needs no normalising.
func centroidQuery(rng *rand.Rand, nodes []hnsw.Node[string], m int) []float32 {
	if m > len(nodes) {
		m = len(nodes)
	}
	q := make([]float32, EmbeddingDims)
	for i := 0; i < m; i++ {
		v := nodes[rng.Intn(len(nodes))].Value
		for j := range v {
			if j < len(q) {
				q[j] += v[j]
			}
		}
	}
	return q
}
