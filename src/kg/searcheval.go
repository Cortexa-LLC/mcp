package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/cortexa-llc/mcp/kglib"
	"github.com/spf13/cobra"
)

// Scoring the rankings against relevance judgements.
//
// search-compare answers "how much did this ranking MOVE", which is the right
// question while changing a ranking and the wrong one for deciding whether a
// stage earns its cost. A cross-encoder costs a batched forward pass over the
// whole candidate pool (see BenchmarkRerankPool: ~20ms per candidate, 2.17s for
// the default pool of 100), and nothing in this repository said whether that
// buys a better ranking. This does, by scoring each variant against labels.
//
// It shares search-compare's variants deliberately: the legs under test have to
// be the SAME functions the shipped search calls, or the report describes a
// ranking nobody runs.

var (
	evalJudgments   string
	evalK           int
	evalOut         string
	evalSummaryOnly bool
	evalBaseline    string
)

// judgmentFile is the on-disk shape of a judgement set.
//
// JSON rather than YAML because neither module depends on a YAML parser and a
// judgement file is not worth one.
type judgmentFile struct {
	// About is free text describing who labelled this and how, which belongs
	// WITH the file: a judgement set whose provenance is unknown cannot be
	// read honestly, and the provenance is the first thing a reader of the
	// resulting numbers should see.
	About string `json:"about"`

	// K is the cutoff the set was designed for. A set labelled three deep
	// cannot report nDCG@20 meaningfully, so the file states its own k and the
	// --k flag overrides it only on purpose.
	K int `json:"k"`

	Queries []judgedQuery `json:"queries"`
}

// judgedQuery is one query and its graded entities.
type judgedQuery struct {
	Query string `json:"query"`

	// Relevant maps a DETERMINISTIC entity ID to a grade of 0..3:
	//
	//	3  this is the answer
	//	2  substantially answers it
	//	1  related; returning it is not wrong
	//	0  judged and NOT relevant (recorded so a known-bad hit stays recorded)
	Relevant map[string]int `json:"relevant"`
}

// uuidLike matches the IDs `kg` mints for hand-written entities.
//
// Judgement files must not name them, and the loader refuses rather than
// warns, for two independent reasons:
//
//  1. They are not stable. A hand-written entity's ID is minted per row, so a
//     file naming one silently stops matching after the note is rewritten —
//     and a judgement that matches nothing looks exactly like a ranking that
//     found nothing.
//  2. They are not publishable. Code-derived entities are keyed
//     "kind:path:name" from public source, but a UUID here identifies a
//     hand-written note whose title and content are the author's own. A
//     judgement file is meant to be committed and read by strangers.
var uuidLike = regexp.MustCompile(
	`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

var searchEvalCmd = &cobra.Command{
	Use:    "search-eval",
	Short:  "Score search rankings against relevance judgements",
	Hidden: true,
	Long: `Run every ranking over a judged query set and report nDCG and recall.

Unlike search-compare, this needs labels: a judgement file naming, per query,
the entities that answer it and how well. It reports which ranking puts them
nearest the top, which is the only evidence that a stage like reranking earns
what it costs.

  kg search-eval --judgments docs/eval/kg-judgments.json

WHAT THE NUMBERS MEAN, AND DO NOT MEAN. Both metrics are computed over the
JUDGED set, not the corpus: an entity nobody labelled counts as irrelevant
whether or not it is. So recall here is "recall over the labelled entities" and
is biased upward for whichever ranking was consulted while labelling. Compare
variants within one file; never quote an absolute as if it described the graph.

Judgements name deterministic entity IDs ("function:src/kglib/rerank.go/..."),
never the UUIDs of hand-written notes — those are neither stable across a
rewrite nor yours to publish. The loader refuses a file that names one.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if strings.TrimSpace(evalJudgments) == "" {
			return fmt.Errorf("--judgments is required: a judgement file is the whole input")
		}
		set, err := loadJudgments(evalJudgments)
		if err != nil {
			return err
		}

		k := evalK
		if k <= 0 {
			k = set.K
		}
		if k <= 0 {
			k = 10
		}

		store, projectID, dbPath, err := openCompareStore()
		if err != nil {
			return err
		}
		defer store.Close()

		variants := compareVariants()
		if _, ok := variantNamed(variants, evalBaseline); !ok {
			return fmt.Errorf("unknown baseline %q: choose one of %s",
				evalBaseline, strings.Join(variantNames(variants), ", "))
		}

		hasFTS, err := store.HasFTSIndexes()
		if err != nil {
			return fmt.Errorf("check for the full-text index: %w", err)
		}

		// Same pinning as search-compare: recency is anchored to the newest
		// entity rather than the wall clock, so re-running the eval tomorrow
		// scores the same rankings rather than decaying all of them.
		now, err := newestEntityUpdate(store, projectID)
		if err != nil {
			return fmt.Errorf("find the newest entity: %w", err)
		}

		out := cmd.OutOrStdout()
		if evalOut != "" {
			f, err := os.Create(evalOut)
			if err != nil {
				return fmt.Errorf("create %s: %w", evalOut, err)
			}
			defer f.Close()
			out = f
		}

		rel := dbPath
		if wd, err := os.Getwd(); err == nil {
			if r, err := filepath.Rel(findProjectRoot(wd), dbPath); err == nil {
				rel = r
			}
		}

		fmt.Fprintf(out, "# kg search-eval\n")
		fmt.Fprintf(out, "# database:   %s\n", rel)
		fmt.Fprintf(out, "# project:    %s\n", projectID)
		fmt.Fprintf(out, "# judgements: %s (%d queries)\n", evalJudgments, len(set.Queries))
		fmt.Fprintf(out, "# k:          %d\n", k)
		fmt.Fprintf(out, "# recency:    pinned to the newest entity, %s\n", now.UTC().Format(time.RFC3339))
		fmt.Fprintf(out, "# reranker:   available=%v\n", rerankerAvailable())
		fmt.Fprintf(out, "# full-text index present: %v\n", hasFTS)
		if set.About != "" {
			fmt.Fprintf(out, "#\n# %s\n", strings.ReplaceAll(strings.TrimSpace(set.About), "\n", "\n# "))
		}
		fmt.Fprintf(out, "#\n")

		cfg := kglib.DefaultSearchConfig()
		cfg.Filter.PublicOnly = searchPublicOnly
		cfg.Now = now
		cfg.Limit = k

		type agg struct {
			ndcg    float64
			recall  float64
			scored  int
			skipped int
			failed  int
		}
		totals := map[string]*agg{}
		for _, v := range variants {
			totals[v.name] = &agg{}
		}

		for _, jq := range set.Queries {
			if !evalSummaryOnly {
				fmt.Fprintf(out, "## %s\n", jq.Query)
			}
			for _, v := range variants {
				t := totals[v.name]
				if v.needsFTS && !hasFTS {
					t.failed++
					continue
				}
				if v.needsReranker && !rerankerAvailable() {
					t.failed++
					continue
				}

				results, err := v.run(store, projectID, jq.Query, k, cfg)
				if err != nil {
					t.failed++
					if !evalSummaryOnly {
						fmt.Fprintf(out, "  %-9s error: %v\n", v.name, err)
					}
					continue
				}
				ranked := resultIDs(results)

				ndcg, okN := kglib.NDCGAtK(ranked, jq.Relevant, k)
				recall, okR := kglib.RecallAtK(ranked, jq.Relevant, k)
				if !okN || !okR {
					t.skipped++
					if !evalSummaryOnly {
						fmt.Fprintf(out, "  %-9s (no relevant entity judged)\n", v.name)
					}
					continue
				}
				t.ndcg += ndcg
				t.recall += recall
				t.scored++

				if !evalSummaryOnly {
					// Only the JUDGED ids are printed, with the rank each
					// landed at. Printing every returned row would put
					// hand-written note titles in a file meant to be shared;
					// the judged ids are public by construction.
					fmt.Fprintf(out, "  %-9s nDCG@%d %.3f  recall@%d %.3f   %s\n",
						v.name, k, ndcg, k, recall, judgedRanks(ranked, jq.Relevant, k))
				}
			}
			if !evalSummaryOnly {
				fmt.Fprintf(out, "\n")
			}
		}

		fmt.Fprintf(out, "## summary (means over scored queries)\n\n")
		fmt.Fprintf(out, "  %-9s %10s %10s %8s %8s %8s\n",
			"variant", fmt.Sprintf("nDCG@%d", k), fmt.Sprintf("recall@%d", k),
			"scored", "skipped", "failed")
		base := totals[evalBaseline]
		for _, v := range variants {
			t := totals[v.name]
			if t.scored == 0 {
				fmt.Fprintf(out, "  %-9s %10s %10s %8d %8d %8d\n",
					v.name, "-", "-", t.scored, t.skipped, t.failed)
				continue
			}
			meanN := t.ndcg / float64(t.scored)
			meanR := t.recall / float64(t.scored)
			delta := ""
			if base != nil && base.scored > 0 && v.name != evalBaseline {
				delta = fmt.Sprintf("  (%+.3f vs %s)", meanN-base.ndcg/float64(base.scored), evalBaseline)
			}
			fmt.Fprintf(out, "  %-9s %10.3f %10.3f %8d %8d %8d%s\n",
				v.name, meanN, meanR, t.scored, t.skipped, t.failed, delta)
		}
		fmt.Fprintf(out, "\n  Both metrics are over the JUDGED set, not the corpus — see --help.\n")
		fmt.Fprintf(out, "  recall is what a reranker CANNOT improve: it reorders a pool, it does\n")
		fmt.Fprintf(out, "  not widen it, so a recall change between hybrid and rerank is a pool\n")
		fmt.Fprintf(out, "  size effect, not a model effect.\n")
		return nil
	},
}

// judgedRanks renders where each judged entity landed, as "grade@rank".
//
// Missing entities are shown as "-", which is the detail that makes a low score
// diagnosable: a judged entity absent from every variant is usually a labelling
// error or an entity the index never built, not a ranking failure.
func judgedRanks(ranked []string, grades map[string]int, k int) string {
	at := map[string]int{}
	for i, id := range ranked {
		if _, seen := at[id]; !seen {
			at[id] = i
		}
	}

	ids := make([]string, 0, len(grades))
	for id, g := range grades {
		if g >= 1 {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool {
		gi, gj := grades[ids[i]], grades[ids[j]]
		if gi != gj {
			return gi > gj
		}
		return ids[i] < ids[j]
	})

	parts := make([]string, 0, len(ids))
	for _, id := range ids {
		short := id
		if i := strings.LastIndex(id, ":"); i >= 0 && i+1 < len(id) {
			short = id[i+1:]
		}
		if r, ok := at[id]; ok && r < k {
			parts = append(parts, fmt.Sprintf("%s=%d@%d", short, grades[id], r+1))
		} else {
			parts = append(parts, fmt.Sprintf("%s=%d@-", short, grades[id]))
		}
	}
	return strings.Join(parts, " ")
}

// loadJudgments reads and validates a judgement file.
//
// Validation is strict and refuses rather than warning, because every condition
// it checks produces a believable WRONG number rather than an error: a grade of
// 7 silently dominates every gain, a duplicate query double-counts in the mean,
// and a UUID id matches nothing while looking like a ranking miss.
func loadJudgments(path string) (*judgmentFile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read judgements: %w", err)
	}
	var set judgmentFile
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&set); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if len(set.Queries) == 0 {
		return nil, fmt.Errorf("%s holds no queries", path)
	}

	seen := map[string]bool{}
	for i, q := range set.Queries {
		if strings.TrimSpace(q.Query) == "" {
			return nil, fmt.Errorf("%s: query %d is empty", path, i)
		}
		if seen[q.Query] {
			return nil, fmt.Errorf("%s: query %q appears twice, which would "+
				"double-count it in every mean", path, q.Query)
		}
		seen[q.Query] = true
		if len(q.Relevant) == 0 {
			return nil, fmt.Errorf("%s: query %q judges nothing", path, q.Query)
		}
		for id, grade := range q.Relevant {
			if strings.TrimSpace(id) == "" {
				return nil, fmt.Errorf("%s: query %q has an empty entity id", path, q.Query)
			}
			if grade < 0 || grade > 3 {
				return nil, fmt.Errorf("%s: query %q grades %s as %d; grades are 0..3",
					path, q.Query, id, grade)
			}
			if uuidLike.MatchString(id) {
				return nil, fmt.Errorf("%s: query %q names %s, a hand-written "+
					"entity's UUID. Those are minted per row, so the judgement "+
					"stops matching when the note is rewritten, and they are not "+
					"yours to publish. Judge deterministic ids "+
					"(\"kind:path:name\") instead", path, q.Query, id)
			}
		}
	}
	return &set, nil
}

func init() {
	searchEvalCmd.Flags().StringVar(&evalJudgments, "judgments", "", "Relevance judgement file (required)")
	searchEvalCmd.Flags().IntVar(&evalK, "k", 0, "Cutoff for nDCG and recall (default: the file's own k, else 10)")
	searchEvalCmd.Flags().StringVar(&evalBaseline, "baseline", "hybrid", "Variant the nDCG delta is measured against")
	searchEvalCmd.Flags().StringVar(&evalOut, "out", "", "Write the report here instead of stdout")
	searchEvalCmd.Flags().BoolVar(&evalSummaryOnly, "summary-only", false, "Skip the per-query detail")
	searchEvalCmd.Flags().StringVar(&searchScopeName, "scope", "", "Scope to evaluate")
	searchEvalCmd.Flags().BoolVar(&searchPublicOnly, "public-only", false, "Only exported symbols")
	rootCmd.AddCommand(searchEvalCmd)
}
