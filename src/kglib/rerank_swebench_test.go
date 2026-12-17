package kglib

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// External ranking-quality measurement for the ONNX cross-encoder.
//
// BenchmarkRerankPool next door measures what a forward pass COSTS. It says
// nothing about whether the ranking improves, and a cost without a benefit is
// not a case for shipping a reranker. This test supplies the external half of
// that evidence against mteb/SWEbenchLiteRR -- a public, MIT-licensed dataset
// whose queries are GitHub issue bodies and whose documents are functions
// prefixed with a path-qualified name, which is close to the shape `kg search`
// reranks. The in-repo judgement set is a separate workstream; this is the
// outside opinion, and the two are meant to disagree usefully.
//
// Build the input file first -- the dataset is ~0.6GB and is never committed,
// nor is the model:
//
//	python3 -I tools/swebench_rr_prep.py --data-dir <scratch>/raw --out <scratch>/rr.jsonl
//	KG_SWEBENCH_RR_JSONL=<scratch>/rr.jsonl go test ./ -run TestSWEbenchLiteRR -v -timeout 30m
//
// The default -timeout of 10m is NOT enough: 274 queries x 100 candidates at
// the measured ~20ms per candidate is roughly nine minutes of pure inference,
// and the margin is thinner than it looks. Set -timeout, or cap the run with
// KG_SWEBENCH_RR_MAX_QUERIES.
//
// It skips when either the JSONL or a model is missing, because CI has
// neither.
//
// WHAT IT DELIBERATELY DOES NOT ASSERT: a quality threshold. This is a
// measurement, and a floor on nDCG would turn every model swap into a red
// build -- the number would then be defended rather than read. The assertions
// cover invariants that must hold whatever the model scores.
const (
	// swebenchJSONLEnv overrides the prepared input path.
	swebenchJSONLEnv = "KG_SWEBENCH_RR_JSONL"

	// swebenchMaxQueriesEnv caps queries scored, for a fast smoke run.
	swebenchMaxQueriesEnv = "KG_SWEBENCH_RR_MAX_QUERIES"

	// swebenchDefaultSubdir and swebenchDefaultFile name the default prepared
	// input, resolved under os.TempDir() rather than written out as an absolute
	// path. An absolute default would have to name SOMEONE's machine, and the
	// one this was first run on was a per-session scratch directory that stops
	// existing when the session does -- a default that rots into a path nobody
	// can reach, in committed source, while still looking authoritative.
	// Absent on any machine that has not run the prep script, which is exactly
	// the skip condition.
	swebenchDefaultSubdir = "kg-swebench-rr"
	swebenchDefaultFile   = "swebench_rr_pool100.jsonl"

	// swebenchK is the cutoff both metrics are reported at: a search page.
	swebenchK = 10

	// swebenchShuffleSeed fixes the label-free baseline ordering, so two runs
	// on one file produce the same baseline and only the model can move.
	swebenchShuffleSeed = 20261216
)

// swebenchCandidate is one judged document in a query's rerank pool.
type swebenchCandidate struct {
	ID   string `json:"id"`
	Text string `json:"text"`
	Rel  int    `json:"rel"`
}

// swebenchQuery is one line of the prepared JSONL.
type swebenchQuery struct {
	QueryID    string              `json:"query_id"`
	Query      string              `json:"query"`
	Candidates []swebenchCandidate `json:"candidates"`
}

// swebenchInput opens the prepared JSONL, or skips.
func swebenchInput(t *testing.T) *os.File {
	t.Helper()

	path := strings.TrimSpace(os.Getenv(swebenchJSONLEnv))
	if path == "" {
		path = filepath.Join(os.TempDir(), swebenchDefaultSubdir, swebenchDefaultFile)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Skipf("no prepared dataset at %s (set %s, or run "+
			"tools/swebench_rr_prep.py): %v", path, swebenchJSONLEnv, err)
	}
	t.Cleanup(func() { _ = file.Close() })
	return file
}

// loadSWEbenchQueries streams the JSONL.
//
// json.Decoder rather than bufio.Scanner because a line holds 100 documents
// and runs to tens of kilobytes, well past Scanner's default token limit --
// which would fail as a short read rather than an obvious error.
func loadSWEbenchQueries(t *testing.T, r io.Reader, max int) []swebenchQuery {
	t.Helper()

	decoder := json.NewDecoder(bufio.NewReaderSize(r, 1<<20))
	var queries []swebenchQuery
	for {
		var q swebenchQuery
		switch err := decoder.Decode(&q); {
		case err == io.EOF:
			return queries
		case err != nil:
			t.Fatalf("decode query %d: %v", len(queries), err)
		}
		queries = append(queries, q)
		if max > 0 && len(queries) >= max {
			return queries
		}
	}
}

// swebenchMaxQueries reads the cap, 0 meaning "every query".
func swebenchMaxQueries(t *testing.T) int {
	t.Helper()

	raw := strings.TrimSpace(os.Getenv(swebenchMaxQueriesEnv))
	if raw == "" {
		return 0
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		t.Fatalf("%s=%q is not a non-negative integer", swebenchMaxQueriesEnv, raw)
	}
	return n
}

// swebenchGrades maps candidate id to relevance grade for one query.
//
// Grades come only from the pool, so the recall denominator is "positives
// inside the pool", not "positives in the dataset". For this dataset at pool
// 100 the two coincide -- the prep script reports all 318 positives kept --
// but a smaller pool would silently lower the ceiling, which is why the
// truncation is printed with the results.
func swebenchGrades(q swebenchQuery) map[string]int {
	grades := make(map[string]int, len(q.Candidates))
	for _, c := range q.Candidates {
		if c.Rel > 0 {
			grades[c.ID] = c.Rel
		}
	}
	return grades
}

// swebenchOrder lists candidate ids in their current slice order.
func swebenchOrder(candidates []swebenchCandidate) []string {
	ids := make([]string, len(candidates))
	for i, c := range candidates {
		ids[i] = c.ID
	}
	return ids
}

// swebenchShuffled copies the ids and shuffles them with the given source.
func swebenchShuffled(candidates []swebenchCandidate, rng *rand.Rand) []string {
	ids := swebenchOrder(candidates)
	rng.Shuffle(len(ids), func(i, j int) { ids[i], ids[j] = ids[j], ids[i] })
	return ids
}

// swebenchRescored orders candidate ids by model score, highest first.
//
// Mirrors rerank()'s comparator exactly (rerank.go, the sort.SliceStable near
// the end of it): a stable sort on score descending, so ties keep the input
// order rather than falling to an arbitrary one. Any other tie rule here would
// measure a ranking the production path does not produce.
func swebenchRescored(candidates []swebenchCandidate, scores []float64) []string {
	idx := make([]int, len(candidates))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool {
		return scores[idx[a]] > scores[idx[b]]
	})

	ids := make([]string, len(idx))
	for i, j := range idx {
		ids[i] = candidates[j].ID
	}
	return ids
}

// swebenchArm accumulates one ordering's metrics across queries.
type swebenchArm struct {
	name  string
	ndcg  float64
	recap float64
	n     int
}

// add records one query's scores for this arm.
func (a *swebenchArm) add(ranked []string, grades map[string]int) (bool, error) {
	ndcg, okN := NDCGAtK(ranked, grades, swebenchK)
	recall, okR := RecallAtK(ranked, grades, swebenchK)
	if okN != okR {
		return false, fmt.Errorf("%s: NDCGAtK ok=%v but RecallAtK ok=%v for one "+
			"grade set; both document the same no-positive-grades condition",
			a.name, okN, okR)
	}
	if !okN {
		return false, nil
	}
	a.ndcg += ndcg
	a.recap += recall
	a.n++
	return true, nil
}

// mean returns the arm's averages over the queries it scored.
func (a *swebenchArm) mean() (float64, float64) {
	if a.n == 0 {
		return 0, 0
	}
	return a.ndcg / float64(a.n), a.recap / float64(a.n)
}

// TestSWEbenchLiteRRReranking measures reranking quality on a public dataset.
//
// Three orderings, because two of them would mislead on their own:
//
//   - given: the dataset's own `top_ranked` order, as the prep script emits
//     it. It is NOT a retrieval baseline. Verified over all 274 queries: the
//     lists are in exact alphabetical order of corpus id, and the ids carry
//     their own label -- `apositive_...` sorts ahead of `negative_...` -- so
//     every positive sits in the first five positions and the arm scores a
//     perfect 1.0 by construction. It is reported precisely so nobody quotes
//     it as one; against an oracle every real model looks like a regression.
//   - shuffled: the same pool in a fixed-seed random order. This is the
//     honest baseline -- the only one in which the model has to find the
//     positives rather than inherit them from the filenames.
//   - reranked: the pool rescored by the cross-encoder. Computed from the
//     given order as the brief specifies; the input order is immaterial
//     beyond exact score ties, which the stable sort preserves.
//
// The pool is truncated to 100 by the prep script, mirroring rerankPoolMax, so
// this measures REORDERING WITHIN THE POOL kg actually scores -- not
// retrieval. Recall cannot exceed what those first 100 contain.
func TestSWEbenchLiteRRReranking(t *testing.T) {
	queries := loadSWEbenchQueries(t, swebenchInput(t), swebenchMaxQueries(t))
	if len(queries) == 0 {
		t.Skip("prepared dataset holds no queries")
	}

	reranker := rerankerForTB(t, onnxDefaultSeqLen)
	ctx := context.Background()
	rng := rand.New(rand.NewSource(swebenchShuffleSeed))

	given := &swebenchArm{name: "given"}
	shuffled := &swebenchArm{name: "shuffled"}
	reranked := &swebenchArm{name: "reranked"}
	skipped, pool := 0, 0

	for i, q := range queries {
		if len(q.Candidates) == 0 {
			t.Fatalf("query %s has no candidates", q.QueryID)
		}
		if len(q.Candidates) > rerankPoolMax {
			t.Fatalf("query %s holds %d candidates, above rerankPoolMax %d: "+
				"the prep script's truncation no longer mirrors production",
				q.QueryID, len(q.Candidates), rerankPoolMax)
		}
		pool += len(q.Candidates)

		documents := make([]string, len(q.Candidates))
		for j, c := range q.Candidates {
			documents[j] = c.Text
		}
		scores, err := reranker.Rerank(ctx, q.Query, documents)
		if err != nil {
			t.Fatalf("Rerank %s: %v", q.QueryID, err)
		}
		if len(scores) != len(documents) {
			t.Fatalf("Rerank %s returned %d scores for %d documents",
				q.QueryID, len(scores), len(documents))
		}
		for j, s := range scores {
			if math.IsNaN(s) || math.IsInf(s, 0) {
				t.Fatalf("Rerank %s scored candidate %d as %v", q.QueryID, j, s)
			}
		}

		grades := swebenchGrades(q)
		order := swebenchRescored(q.Candidates, scores)
		if len(order) != len(q.Candidates) {
			t.Fatalf("rescored %s to %d ids from %d candidates",
				q.QueryID, len(order), len(q.Candidates))
		}

		scoredGiven, err := given.add(swebenchOrder(q.Candidates), grades)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := shuffled.add(swebenchShuffled(q.Candidates, rng), grades); err != nil {
			t.Fatal(err)
		}
		if _, err := reranked.add(order, grades); err != nil {
			t.Fatal(err)
		}
		if !scoredGiven {
			skipped++
		}
		if (i+1)%25 == 0 {
			t.Logf("scored %d/%d queries", i+1, len(queries))
		}
	}

	if given.n+skipped != len(queries) {
		t.Fatalf("scored %d queries and skipped %d, but read %d",
			given.n, skipped, len(queries))
	}
	for _, arm := range []*swebenchArm{shuffled, reranked} {
		if arm.n != given.n {
			t.Fatalf("arm %s scored %d queries, arm given scored %d: the arms "+
				"no longer share a grade set", arm.name, arm.n, given.n)
		}
	}
	if given.n == 0 {
		t.Skip("no query in the prepared dataset has a positive grade in its pool")
	}

	reportSWEbench(t, []*swebenchArm{given, shuffled, reranked},
		len(queries), skipped, pool)
}

// reportSWEbench prints the table, with the caveats attached to the numbers
// rather than left in a commit message.
func reportSWEbench(t *testing.T, arms []*swebenchArm, read, skipped, pool int) {
	t.Helper()

	var b strings.Builder
	fmt.Fprintf(&b, "\nmteb/SWEbenchLiteRR reranking quality at k=%d\n", swebenchK)
	fmt.Fprintf(&b, "  model              %s\n", "onnx cross-encoder (see `kg rerank`)")
	fmt.Fprintf(&b, "  queries read       %d\n", read)
	fmt.Fprintf(&b, "  queries measured   %d\n", arms[0].n)
	fmt.Fprintf(&b, "  skipped, no positive grade in pool   %d\n", skipped)
	fmt.Fprintf(&b, "  candidates scored  %d (pool truncated to %d per query, "+
		"mirroring rerankPoolMax)\n", pool, rerankPoolMax)
	fmt.Fprintf(&b, "\n  %-10s %10s %10s\n", "ordering", "nDCG@10", "recall@10")
	for _, arm := range arms {
		ndcg, recall := arm.mean()
		fmt.Fprintf(&b, "  %-10s %10.4f %10.4f\n", arm.name, ndcg, recall)
	}
	b.WriteString("\n  given    = the dataset's own top_ranked order. An ORACLE, " +
		"not a baseline:\n" +
		"             the lists are alphabetical by corpus id and the ids encode " +
		"their\n" +
		"             label (apositive_ sorts before negative_), so every " +
		"positive is\n" +
		"             already in the first five slots. Do not quote it as " +
		"retrieval.\n" +
		"  shuffled = the same pool, fixed-seed random order. The honest " +
		"baseline.\n" +
		"  reranked = the pool rescored by the cross-encoder.\n" +
		"\n  Truncating to the first 100 candidates bounds recall to that pool, " +
		"so this\n" +
		"  measures REORDERING WITHIN THE POOL, not retrieval. Metrics are over " +
		"the\n" +
		"  judged set: an unjudged document counts as irrelevant whether or not " +
		"it is.\n")
	t.Log(b.String())
}
