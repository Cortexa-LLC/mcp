package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/cortexa-llc/mcp/kg/internal/knowledge"
	"github.com/cortexa-llc/mcp/kglib"
	"github.com/spf13/cobra"
)

// Scoring the rankings against relevance judgements.
//
// search-compare answers "how much did this ranking MOVE", which is the right
// question while changing a ranking and the wrong one for deciding whether a
// stage earns its cost. This answers the second, by scoring each variant against
// labels.
//
// It was built to settle whether a cross-encoder earned its 2.17s per search,
// and it settled that: the model was removed, because gated to the queries it
// helped it moved recall@20 by 0.000 — it reordered pages it could not widen.
// This comment used to cite BenchmarkRerankPool for the cost figure; that
// benchmark went with the model. The harness outlasting the question it was
// built for is the point rather than an accident: every ranking change since
// has been argued with it.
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
	evalNow         string
	evalDB          string
	evalSnapshot    string
	evalExact       bool
	evalLimit       int
	evalKeywordWt   float64
	evalVectorWt    float64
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

	// Now pins the instant recency is measured from, RFC3339.
	//
	// Without it this anchors to the newest entity in the graph, which is not
	// stable: HybridSearch adds RecencyWeight*recency, so ANY write to the
	// graph moves the anchor and every recency-sensitive score with it. That
	// is not hypothetical -- an unrelated note written by another process
	// between two runs of this set moved `hybrid` from nDCG@10 0.226 to 0.202
	// with no ranking change at all, which is exactly large enough to be
	// mistaken for a result.
	//
	// Pinning it makes the set reproducible while keeping recency in the
	// ranking, which matters because recency IS part of the shipped search:
	// switching it off would measure a ranking nobody runs.
	Now string `json:"now,omitempty"`

	Queries []judgedQuery `json:"queries"`
}

// judgedQuery is one query and its graded entities.
type judgedQuery struct {
	Query string `json:"query"`

	// Shape groups queries that stress the same thing, and exists because the
	// aggregate lied by omission. The first run of this set reported a mean
	// nDCG@10 of 0.226-0.331 across variants; sliced by shape, the identifier
	// queries scored 0.6-0.97 and the prose and phrase queries scored 0.00-0.03
	// for EVERY variant. Thirty of fifty-four queries contributed nothing, so
	// the headline described identifier lookup while appearing to describe
	// search. Optional: a file that declares no shapes just gets the one table.
	Shape string `json:"shape,omitempty"`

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

		// The page size the search is asked for, which is NOT the metric
		// cutoff. They were one number until a run at four cutoffs showed why
		// they must not be: `hybrid` scored 0.272 at k=10 and 0.258 at k=20,
		// which a cutoff alone cannot do — a deeper cutoff over one ranking can
		// only add non-negative terms to the DCG while the ideal stays fixed.
		// What moved was the RANKING. SearchConfig.Limit feeds each leg's fetch
		// depth, the rerank pool, and the substring tier's uniformRank (which is
		// literally limit+1), so raising the cutoff silently reconfigured the
		// thing being measured, and four "depths" were four different rankings.
		//
		// Holding this fixed while k varies is what separates "where does a
		// relevant entity sit in one ranking" from "how good is a search
		// configured to return n results". Both are worth measuring; conflating
		// them means neither was.
		limit, err := resolveEvalLimit(evalLimit, k)
		if err != nil {
			return err
		}

		store, projectID, dbPath, pinnedCorpus, err := openEvalStore()
		if err != nil {
			return err
		}
		defer store.Close()

		// Before any search, so no index is built under the other mode and
		// silently reused. Applied here rather than inside openEvalStore
		// because that function has three success paths and this must hold on
		// all of them; one call on the single caller cannot be half-applied.
		store.SetExactVectorSearch(evalExact)

		variants := compareVariants()
		if _, ok := variantNamed(variants, evalBaseline); !ok {
			return fmt.Errorf("unknown baseline %q: choose one of %s",
				evalBaseline, strings.Join(variantNames(variants), ", "))
		}

		hasFTS, err := store.HasFTSIndexes()
		if err != nil {
			return fmt.Errorf("check for the full-text index: %w", err)
		}

		// Recency anchor. The file's own pin first, because it is the only
		// option that is stable across writes to the graph; the newest entity
		// is the fallback, and it warns, because a number that moves when an
		// unrelated note is written is a number someone will misread as a
		// ranking change.
		var now time.Time
		pinned := false
		if s := strings.TrimSpace(evalNow); s != "" {
			parsed, err := time.Parse(time.RFC3339, s)
			if err != nil {
				return fmt.Errorf("--now %q is not RFC3339: %w", s, err)
			}
			now, pinned = parsed, true
		} else if s := strings.TrimSpace(set.Now); s != "" {
			parsed, err := time.Parse(time.RFC3339, s)
			if err != nil {
				return fmt.Errorf("%s: \"now\" is not RFC3339: %w", evalJudgments, err)
			}
			now, pinned = parsed, true
		} else {
			var err error
			now, err = newestEntityUpdate(store, projectID)
			if err != nil {
				return fmt.Errorf("find the newest entity: %w", err)
			}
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
		if fp, err := store.CorpusFingerprint(projectID); err == nil {
			fmt.Fprintf(out, "# corpus:     %s%s\n", fp,
				map[bool]string{true: " (pinned)", false: ""}[pinnedCorpus])
		} else {
			fmt.Fprintf(out, "# corpus:     unreadable: %v\n", err)
		}
		fmt.Fprintf(out, "# k:          %d\n", k)
		if limit == k {
			fmt.Fprintf(out, "# limit:      %d (page size, following k)\n", limit)
		} else {
			fmt.Fprintf(out, "# limit:      %d (page size, pinned independently of k)\n", limit)
		}
		if pinned {
			fmt.Fprintf(out, "# recency:    pinned by the judgement set, %s\n", now.UTC().Format(time.RFC3339))
		} else {
			fmt.Fprintf(out, "# recency:    newest entity, %s\n", now.UTC().Format(time.RFC3339))
			fmt.Fprintf(out, "#\n# WARNING: this judgement set pins no \"now\", so recency is anchored to\n")
			fmt.Fprintf(out, "# the newest entity in the graph. ANY write to the graph moves that anchor\n")
			fmt.Fprintf(out, "# and every recency-sensitive score with it, so these numbers are not\n")
			fmt.Fprintf(out, "# comparable with a run taken before that write. Add \"now\" to the file.\n")
		}
		fmt.Fprintf(out, "# vectors:    %s\n",
			map[bool]string{
				true:  "exhaustive scan (exact, deterministic)",
				false: "approximate index (NOT deterministic; see the warning below)",
			}[store.ExactVectorSearch()])
		fmt.Fprintf(out, "# weights:    keyword=%s vector=%s\n",
			weightLabel(evalKeywordWt), weightLabel(evalVectorWt))
		fmt.Fprintf(out, "# full-text index present: %v\n", hasFTS)
		if !pinnedCorpus {
			fmt.Fprintf(out, "#\n# WARNING: this ran against the LIVE graph, which other processes write\n")
			fmt.Fprintf(out, "# to. Every write adds entities a result page can surface, so a run here\n")
			fmt.Fprintf(out, "# is only comparable with another whose corpus digest matches, above.\n")
			fmt.Fprintf(out, "# Use --snapshot to pin it.\n")
		}
		if !store.ExactVectorSearch() {
			fmt.Fprintf(out, "#\n# WARNING: vector queries went through the APPROXIMATE index, whose graph\n")
			fmt.Fprintf(out, "# is rebuilt per process and whose answer therefore differs between runs\n")
			fmt.Fprintf(out, "# over identical vectors. Measured on a pinned corpus with the reranker\n")
			fmt.Fprintf(out, "# off, six runs of a 54-query set ranged 0.052 nDCG@10 for the vector arm\n")
			fmt.Fprintf(out, "# and 0.040 for hybrid, while the lexical-only arms were bit-identical.\n")
			fmt.Fprintf(out, "# Any difference smaller than that is the index, not the ranking.\n")
			fmt.Fprintf(out, "# Remove --exact-vectors=false to measure the ranking instead.\n")
		}
		if set.About != "" {
			fmt.Fprintf(out, "#\n# %s\n", strings.ReplaceAll(strings.TrimSpace(set.About), "\n", "\n# "))
		}
		fmt.Fprintf(out, "#\n")

		cfg := kglib.DefaultSearchConfig()
		cfg.Filter.PublicOnly = searchPublicOnly
		cfg.Now = now
		cfg.Limit = limit
		// Zero is neutral (1.0) in rrfLeg, so an unset flag leaves fusion
		// exactly as it ships. These exist so a weight ratio can be chosen from
		// a measured curve rather than asserted, which is what rrfLeg.weight's
		// own comment asks for.
		cfg.KeywordWeight = evalKeywordWt
		cfg.VectorWeight = evalVectorWt
		// Routing OVERRIDES both of those. routedWeights replaces each leg's
		// weight whenever ShapeRouting is on, and DefaultSearchConfig now ships
		// with it on -- so a sweep that left it alone would set the flags,
		// measure the routed weights instead, and report the difference as
		// though the weights had moved. Neither silent choice is acceptable
		// here: ignoring the flags measures nothing, and ignoring routing
		// without saying so hides which ranking was actually measured.
		if evalKeywordWt != 0 || evalVectorWt != 0 {
			cfg.ShapeRouting = false
			fmt.Fprintf(out, "# NOTE: shape routing DISABLED for this run because explicit leg\n")
			fmt.Fprintf(out, "# weights were given; routing overrides them, so the two cannot be\n")
			fmt.Fprintf(out, "# measured together. Drop --keyword-weight/--vector-weight to measure\n")
			fmt.Fprintf(out, "# the routed ranking instead.\n#\n")
		}

		type agg struct {
			ndcg    float64
			recall  float64
			scored  int
			skipped int
			failed  int
		}
		// perQuery[query][variant] = nDCG, kept for the per-shape table below.
		perQuery := map[string]map[string]float64{}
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

				// limit, not k: every variant does cfg.Limit = n, so passing the
				// cutoff here would overwrite the page size and make --limit a
				// no-op. It was exactly that for one run, which reported a
				// "fixed 100-result page" whose every figure matched the
				// varying-page run byte for byte -- the tell that caught it.
				results, err := v.run(store, projectID, jq.Query, limit, cfg)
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
				if perQuery[jq.Query] == nil {
					perQuery[jq.Query] = map[string]float64{}
				}
				perQuery[jq.Query][v.name] = ndcg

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
		// Paired comparison against the baseline, computed HERE rather than by
		// hand afterwards.
		//
		// It is in the tool because doing it outside produced a published
		// contradiction: the aggregate table came from one run and the paired
		// numbers from a later one, and because pinning `now` does not pin the
		// CORPUS, the graph had changed in between. The two tables then
		// disagreed by 0.027 on every comparison involving the baseline --
		// large enough to read as a finding, and caused only by mixing runs.
		//
		// mean(A) - mean(B) equals mean(A - B) over one query set, so the delta
		// column and this table cannot disagree when both come from this loop.
		// That identity is the check: if they ever differ, two runs got mixed.
		fmt.Fprintf(out, "\n## paired against %s (per query)\n\n", evalBaseline)
		fmt.Fprintf(out, "  %-10s %5s %5s %5s %10s %9s\n",
			"variant", "win", "loss", "tie", "mean dNDCG", "sign p")
		for _, v := range variants {
			if v.name == evalBaseline {
				continue
			}
			win, loss, tie, sum, n := 0, 0, 0, 0.0, 0
			for _, jq := range set.Queries {
				scores := perQuery[jq.Query]
				got, okA := scores[v.name]
				base, okB := scores[evalBaseline]
				if !okA || !okB {
					continue
				}
				n++
				sum += got - base
				switch {
				case got > base+1e-9:
					win++
				case base > got+1e-9:
					loss++
				default:
					tie++
				}
			}
			if n == 0 {
				fmt.Fprintf(out, "  %-10s %5s %5s %5s %10s %9s\n", v.name, "-", "-", "-", "-", "-")
				continue
			}
			fmt.Fprintf(out, "  %-10s %5d %5d %5d %+10.3f %9.3f\n",
				v.name, win, loss, tie, sum/float64(n), signTestP(win, loss))
		}
		fmt.Fprintf(out, "\n  Ties are queries both rankings scored identically, and on a small set\n")
		fmt.Fprintf(out, "  they are most of them. The sign test counts only the queries that\n")
		fmt.Fprintf(out, "  SEPARATE the two, so read win-loss as the sample size: a 17-5 split is\n")
		fmt.Fprintf(out, "  22 informative queries, not 54.\n")

		// Per-shape breakdown, when the file declares shapes. Printed AFTER the
		// aggregate rather than instead of it, because the aggregate is what a
		// reader quotes and the breakdown is what stops them quoting it wrong.
		shapes := map[string]bool{}
		for _, jq := range set.Queries {
			if jq.Shape != "" {
				shapes[jq.Shape] = true
			}
		}
		if len(shapes) > 0 {
			names := make([]string, 0, len(shapes))
			for s := range shapes {
				names = append(names, s)
			}
			sort.Strings(names)

			fmt.Fprintf(out, "\n## by query shape (mean nDCG@%d)\n\n", k)
			fmt.Fprintf(out, "  %-12s %4s", "shape", "n")
			for _, v := range variants {
				fmt.Fprintf(out, " %9s", v.name)
			}
			fmt.Fprintf(out, "\n")
			for _, name := range names {
				sum := map[string]float64{}
				cnt := map[string]int{}
				n := 0
				for _, jq := range set.Queries {
					if jq.Shape != name {
						continue
					}
					n++
					for vn, score := range perQuery[jq.Query] {
						sum[vn] += score
						cnt[vn]++
					}
				}
				fmt.Fprintf(out, "  %-12s %4d", name, n)
				for _, v := range variants {
					if cnt[v.name] == 0 {
						fmt.Fprintf(out, " %9s", "-")
						continue
					}
					fmt.Fprintf(out, " %9.3f", sum[v.name]/float64(cnt[v.name]))
				}
				fmt.Fprintf(out, "\n")
			}
			fmt.Fprintf(out, "\n  A shape whose every variant scores near zero is not a ranking\n")
			fmt.Fprintf(out, "  result: it is a query shape this graph cannot answer at all, and it\n")
			fmt.Fprintf(out, "  drags every mean toward zero by the same amount.\n")
		}

		fmt.Fprintf(out, "\n  Both metrics are over the JUDGED set, not the corpus — see --help.\n")
		fmt.Fprintf(out, "  recall is what a reranker CANNOT improve: it reorders a pool, it does\n")
		fmt.Fprintf(out, "  not widen it, so a recall change between hybrid and rerank is a pool\n")
		fmt.Fprintf(out, "  size effect, not a model effect.\n")
		return nil
	},
}

// weightLabel renders an RRF weight for the report header, naming the zero case
// rather than printing "0" — a reader seeing weight=0 would reasonably conclude
// the leg was switched off, when zero means neutral (see rrfLeg.weight).
func weightLabel(w float64) string {
	if w == 0 {
		return "1.0 (neutral)"
	}
	return fmt.Sprintf("%.2f", w)
}

// resolveEvalLimit returns the page size the search is asked for, which is NOT
// the metric cutoff.
//
// They were one number until a run at four cutoffs showed why they must not be:
// `hybrid` scored 0.272 at k=10 and 0.258 at k=20, which a cutoff alone cannot
// do — a deeper cutoff over ONE ranking can only add non-negative terms to the
// DCG while the ideal stays fixed (NDCGAtK sums its ideal over min(k, relevant),
// and no query here has more than four relevant). What moved was the ranking.
// SearchConfig.Limit feeds each leg's fetch depth, the rerank pool, and the
// substring tier's uniformRank — which is literally limit+1 — so raising the
// cutoff silently reconfigured the thing being measured, and four "depths" were
// four different rankings.
//
// Holding the page fixed while k varies is what separates "where does a relevant
// entity sit in one ranking" from "how good is a search configured to return n
// results". Both are worth measuring; conflating them means neither was.
//
// Zero means follow k, which is the behaviour every run before this flag had.
func resolveEvalLimit(limit, k int) (int, error) {
	if limit <= 0 {
		return k, nil
	}
	if limit < k {
		// Every rank from limit+1 to k is then guaranteed empty, so both
		// metrics silently collapse to their own value at `limit` while the
		// column header goes on claiming k. That is not a measurement with a
		// caveat, it is a mislabelled one — and it is the exact failure mode
		// that made the cutoff worth separating from the page in the first
		// place, so it is refused rather than warned about.
		return 0, fmt.Errorf(
			"--limit %d is below --k %d: the page would end before the cutoff, so "+
				"nDCG@%d and recall@%d would score %d blank ranks and report the "+
				"value at %d under the wrong name",
			limit, k, k, k, k-limit, limit)
	}
	return limit, nil
}

// openEvalStore opens the database to measure, and reports whether it is pinned.
//
// "Pinned" means nothing else can write to it for the duration, which the live
// graph cannot promise: other MCP servers hold it open and record notes, and
// each note is an entity a result page can surface. Comparing two runs across
// that is comparing two corpora.
func openEvalStore() (*kglib.Store, string, string, bool, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, "", "", false, err
	}
	projectID := projectIDFromCwd(cwd)

	if evalDB != "" && evalSnapshot != "" {
		return nil, "", "", false, fmt.Errorf(
			"--db and --snapshot are alternatives: one evaluates a database that " +
				"already exists, the other makes one first")
	}

	if evalDB != "" {
		store, err := knowledge.OpenStoreReadOnly(evalDB)
		if err != nil {
			return nil, "", "", false, fmt.Errorf("open %s: %w", evalDB, err)
		}
		return store, projectID, evalDB, true, nil
	}

	// Resolve the live path through the ordinary scope logic, then let go of it
	// before copying: a snapshot taken while this process holds the database
	// open is still a consistent FILE copy, but releasing first keeps the two
	// opens from being confused for each other in a lock error.
	live, projectID, dbPath, err := openCompareStore()
	if err != nil {
		return nil, "", "", false, err
	}
	if evalSnapshot == "" {
		return live, projectID, dbPath, false, nil
	}
	live.Close()

	copyPath, err := snapshotDatabase(dbPath, evalSnapshot)
	if err != nil {
		return nil, "", "", false, err
	}
	store, err := knowledge.OpenStoreReadOnly(copyPath)
	if err != nil {
		return nil, "", "", false, fmt.Errorf("open snapshot %s: %w", copyPath, err)
	}
	return store, projectID, copyPath, true, nil
}

// snapshotDatabase copies a Kuzu database and every sidecar into dir.
//
// Which files those are is kglib.DatabaseSuffixes's to say, not this function's.
// It used to name two of them here -- the database and the format stamp -- and
// that omitted the write-ahead log, which is the one sidecar whose absence is
// invisible AND wrong. `--snapshot` exists because other processes hold the live
// graph open and write to it (see openEvalStore), which is precisely the state
// in which a WAL is most likely to hold writes that have not been checkpointed
// into the main file. Copy without it and those writes are silently dropped,
// CorpusFingerprint then digests the truncated copy, and the report's header
// claims "(pinned)" over a corpus that is short of the live graph -- the
// corpus-drift failure this whole flag exists to prevent, reintroduced one level
// underneath it.
//
// The format stamp is equally non-optional for a different reason: go-kuzu does
// not report a format mismatch -- the open fails with a bare status, and the
// sidecar is how this repository tells one storage format from another. A
// snapshot taken with a hand-rolled `cp` that omitted it would open against the
// wrong format expectation and fail in a way that names nothing, which is why
// this is a flag rather than a line in the docs.
func snapshotDatabase(dbPath, dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("create snapshot directory: %w", err)
	}
	dest := filepath.Join(dir, filepath.Base(dbPath))

	// copyFile is journal.go's, and it returns nil for a source that does not
	// exist -- which is the right behaviour for the stamp: a database written
	// before the stamp existed has none, and that is a real state rather than a
	// failure. It reads the whole file into memory, which for a multi-hundred-MB
	// graph is a large but brief allocation; acceptable for a tool that makes a
	// snapshot once per measurement session.
	for _, suffix := range kglib.DatabaseSuffixes() {
		if err := copyFile(dbPath+suffix, dest+suffix); err != nil {
			return "", fmt.Errorf("snapshot %s: %w", filepath.Base(dbPath+suffix), err)
		}
	}
	return dest, nil
}

// signTestP is the two-sided exact sign-test p-value for win/loss counts.
//
// Ties are excluded, which is what makes it a sign test rather than a vote: a
// query both rankings score identically carries no information about which is
// better, and counting ties would drag every p toward 1 in proportion to how
// easy the query set is.
//
// Exact rather than normal-approximated because n here is the number of
// SEPARATING queries, which on a 54-query set is routinely under 25 -- the
// range where the approximation is worst and where a borderline p decides
// whether a result gets published.
func signTestP(win, loss int) float64 {
	n := win + loss
	if n == 0 {
		return 1
	}
	lo := win
	if loss < lo {
		lo = loss
	}

	// Sum C(n,k) for k = 0..lo, doubled for two-sided, over 2^n. Computed as
	// a running product so the binomial never overflows float64 for the n a
	// judgement set produces.
	total := 0.0
	term := math.Pow(0.5, float64(n)) // k = 0
	total += term
	for k := 1; k <= lo; k++ {
		term *= float64(n-k+1) / float64(k)
		total += term
	}
	p := 2 * total
	if p > 1 {
		return 1
	}
	return p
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
	searchEvalCmd.Flags().StringVar(&evalDB, "db", "", "Evaluate this database instead of the project's (read-only)")
	searchEvalCmd.Flags().StringVar(&evalSnapshot, "snapshot", "", "Copy the project's database into this directory first, and evaluate the copy")
	searchEvalCmd.Flags().BoolVar(&evalExact, "exact-vectors", true, "Search vectors exhaustively instead of through the approximate index (off reports the index's variance as the ranking's)")
	searchEvalCmd.Flags().StringVar(&evalNow, "now", "", "RFC3339 instant recency is measured from (default: the file's own \"now\", else the newest entity)")
	searchEvalCmd.Flags().IntVar(&evalK, "k", 0, "Cutoff for nDCG and recall (default: the file's own k, else 10)")
	searchEvalCmd.Flags().IntVar(&evalLimit, "limit", 0,
		"Results each variant is asked for, held fixed while --k varies (default: follow --k)")
	searchEvalCmd.Flags().Float64Var(&evalKeywordWt, "keyword-weight", 0,
		"RRF weight for the BM25 and substring legs (0 = neutral, which is 1.0)")
	searchEvalCmd.Flags().Float64Var(&evalVectorWt, "vector-weight", 0,
		"RRF weight for the entity-name and observation-prose vector legs (0 = neutral)")
	searchEvalCmd.Flags().StringVar(&evalBaseline, "baseline", "hybrid", "Variant the nDCG delta is measured against")
	searchEvalCmd.Flags().StringVar(&evalOut, "out", "", "Write the report here instead of stdout")
	searchEvalCmd.Flags().BoolVar(&evalSummaryOnly, "summary-only", false, "Skip the per-query detail")
	searchEvalCmd.Flags().StringVar(&searchScopeName, "scope", "", "Scope to evaluate")
	searchEvalCmd.Flags().BoolVar(&searchPublicOnly, "public-only", false, "Only exported symbols")
	rootCmd.AddCommand(searchEvalCmd)
}
