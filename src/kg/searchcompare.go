package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cortexa-llc/mcp/kg/internal/knowledge"
	"github.com/cortexa-llc/mcp/kglib"
	"github.com/spf13/cobra"
)

// search-compare exists to make a change to ranking a measurement rather than
// an assertion.
//
// It was written after a ranking change that was built, tested green, and
// mutation-swept before anyone ran it on a real graph — where it turned out to
// be worse on every query tried. The cost of finding that out was an hour; with
// this it would have been a minute.
//
// It deliberately calls the kglib functions directly rather than shelling out
// to `kg search` with a flag per ranking, which is why it still works now that
// those flags are gone and the fused ranking is the default: a variant here is
// a function call, not a command line.

var (
	cmpQueriesFile string
	cmpLimit       int
	cmpBaseline    string
	cmpOut         string
	cmpSummaryOnly bool
	cmpExact       bool
)

// compareVariant is one ranking under test.
type compareVariant struct {
	name          string
	needsFTS      bool
	needsReranker bool
	run           func(store *kglib.Store, projectID, query string, limit int, cfg kglib.SearchConfig) ([]*kglib.SearchResult, error)
}

// Fixed order, so two reports of the same database diff cleanly.
func compareVariants() []compareVariant {
	return []compareVariant{
		{
			// Today's lexical leg on its own: CONTAINS, every hit 1.0, ordered
			// by updated_at.
			name: "contains",
			run: func(s *kglib.Store, p, q string, n int, cfg kglib.SearchConfig) ([]*kglib.SearchResult, error) {
				return s.KeywordSearchFiltered(p, q, n, cfg.Filter)
			},
		},
		{
			name:     "bm25",
			needsFTS: true,
			run: func(s *kglib.Store, p, q string, n int, cfg kglib.SearchConfig) ([]*kglib.SearchResult, error) {
				return s.BM25SearchFiltered(p, q, n, cfg.Filter)
			},
		},
		{
			name:     "fused",
			needsFTS: true,
			run: func(s *kglib.Store, p, q string, n int, cfg kglib.SearchConfig) ([]*kglib.SearchResult, error) {
				return s.FusedSearchFiltered(p, q, n, cfg.Filter)
			},
		},
		{
			// The shipped default, whatever it currently is. Everything else is
			// measured against this, so when the default changes the report
			// shows what the change did rather than silently moving with it.
			name: "hybrid",
			run: func(s *kglib.Store, p, q string, n int, cfg kglib.SearchConfig) ([]*kglib.SearchResult, error) {
				cfg.Limit = n
				qv := knowledge.SearchEmbedding(s, p, q)
				return s.HybridSearch(p, q, qv.Vector, qv.Apply(cfg))
			},
		},
		{
			// The shipped default plus a cross-encoder over a wider candidate
			// pool. Skipped unless KG_RERANK_MODEL is configured and this
			// binary was built with a backend, so the report is identical to
			// one from an unconfigured machine until there is something to
			// measure.
			//
			// Measured against "hybrid" rather than on its own, because the
			// question a reranker has to answer is whether reading the text
			// beats the fused order — not whether it differs from it.
			name:          "rerank",
			needsFTS:      true,
			needsReranker: true,
			run: func(s *kglib.Store, p, q string, n int, cfg kglib.SearchConfig) ([]*kglib.SearchResult, error) {
				cfg.Limit = n
				applyReranker(&cfg)
				if cfg.Reranker == nil {
					return nil, fmt.Errorf("no reranker available")
				}
				qv := knowledge.SearchEmbedding(s, p, q)
				return s.HybridSearch(p, q, qv.Vector, qv.Apply(cfg))
			},
		},
		{
			// The vector leg ALONE, with no lexical leg to carry it.
			//
			// Added because `kg search-eval` showed `hybrid` behind `bm25` on
			// this graph and the report could not say why: `hybrid` is the
			// lexical legs PLUS this one, so a weak vector leg and a badly
			// fused good one look identical from outside. Measuring it alone
			// is the difference between knowing which and guessing.
			//
			// Deliberately no p-value here. An earlier version of this comment
			// cited "17-4, p=0.007" for that gap -- a figure THIS PR retracts,
			// because it came from an unpinned recency anchor. A statistic in a
			// code comment cannot be regenerated when the measurement is, so it
			// rots silently; `kg search-eval` prints the current one.
			//
			// Fails rather than returning nothing when the graph has no
			// vectors, because a silent empty result here reads as "the vector
			// leg is useless" when it means "there was nothing to search".
			name:     "vector",
			needsFTS: false,
			run: func(s *kglib.Store, p, q string, n int, cfg kglib.SearchConfig) ([]*kglib.SearchResult, error) {
				qv := knowledge.SearchEmbedding(s, p, q)
				if len(qv.Vector) == 0 {
					return nil, fmt.Errorf("no query vector: the graph has no embeddings")
				}
				return s.VectorSearchFiltered(p, qv.Vector, n, cfg.Filter)
			},
		},
		{
			// The pre-fusion ranking, kept measurable after it stopped being the
			// default: CONTAINS at 1.0, cosine added on top, additive recency.
			// Appended last so adding it does not reorder an earlier report and
			// make a before/after diff unreadable.
			name: "legacy",
			run: func(s *kglib.Store, p, q string, n int, cfg kglib.SearchConfig) ([]*kglib.SearchResult, error) {
				cfg.Limit = n
				cfg.Ranking = kglib.RankingSummed
				qv := knowledge.SearchEmbedding(s, p, q)
				return s.HybridSearch(p, q, qv.Vector, qv.Apply(cfg))
			},
		},
		{
			// Per-query leg routing: a symbol query to the lexical legs, a
			// natural-language query to the merged vector ranking, the losing
			// leg kept as reach beneath the winner, and the cross-encoder run
			// only on symbol queries. See kglib.ClassifyQuery.
			//
			// Carries the flag explicitly because ShapeRouting is opt-in, so
			// "hybrid" -- documented to follow the shipped default, whatever it
			// currently is -- is still equal-weight fusion and remains the
			// baseline this is measured against. If the default is ever flipped
			// this variant inverts rather than disappears: it becomes
			// ShapeRouting=false under a name saying so, because comparing the
			// default against itself measures nothing.
			//
			// It needs a reranker for the same reason "rerank" does, because
			// half of what it measures is the DECISION not to call one: with no
			// model installed it would silently become "routed fusion" and be
			// reported under a name claiming more. That also keeps it and
			// "hybrid" differing in exactly one thing.
			//
			// Goes last in the slice regardless of where it belongs
			// conceptually, because inserting it would reorder every existing
			// report -- the same reason "vector" was appended rather than
			// inserted.
			name:          "routed",
			needsFTS:      true,
			needsReranker: true,
			run: func(s *kglib.Store, p, q string, n int, cfg kglib.SearchConfig) ([]*kglib.SearchResult, error) {
				cfg.Limit = n
				cfg.ShapeRouting = true
				applyReranker(&cfg)
				if cfg.Reranker == nil {
					return nil, fmt.Errorf("no reranker available")
				}
				qv := knowledge.SearchEmbedding(s, p, q)
				return s.HybridSearch(p, q, qv.Vector, qv.Apply(cfg))
			},
		},
	}
}

// defaultCompareQueries spans the shapes that separate these rankings, because
// a query set of only easy queries reports that everything is equally good.
//
//   - rationale in prose, where the words are rare and BM25's weighting wins
//   - queries whose terms are near-worthless in THIS corpus ("knowledge",
//     "store", "test"), which is where CONTAINS returns noise
//   - camelCase identifiers. This entry used to say BM25 "cannot tokenize"
//     them and that "only the substring leg reaches" them. MEASURED FALSE on
//     this corpus: over the 16 identifier queries in
//     docs/eval/kg-judgments.json, BM25 scores nDCG@10 0.811 against the
//     substring leg's 0.619, and `fused` differs from `bm25` on NONE of them.
//     The shape is still worth keeping, because it is where every ranking does
//     its best work, but it does not isolate the substring tier and nothing
//     here does -- see `kg search-eval`
//   - multi-word phrases, where OR-matching every token is at its worst
var defaultCompareQueries = []string{
	// Rationale and design notes.
	"wiping hand-written knowledge",
	"journal replay",
	"selective re-index",
	"why rebase instead of merge",
	"kuzu read only sandbox",
	"format mismatch detection",
	"visibility penalty",
	"mutation testing",
	"zero padding embeddings",
	// Terms that appear almost everywhere in this repository.
	"knowledge",
	"store",
	"test",
	"search",
	// Whole identifiers. These were added believing BM25 could not tokenize
	// camelCase and that only the substring leg would reach them. Measured on
	// this repository, that is wrong: "setEntityVisibility" and
	// "BM25SearchFiltered" both arrive through the BM25 leg, because Kuzu's
	// tokenizer splits on more than whitespace — "embedder_ollama.go" becomes
	// "embedder", "ollama", "go". They are kept because they separate the
	// rankings anyway, but they do NOT exercise the substring leg; the
	// fragments below are what does.
	"embedder",
	"setEntityVisibility",
	"BM25SearchFiltered",
	"batch embed",
	// Phrases.
	"personal knowledge store",
	"hub authentication",
	// Fragments: a query that is part of a token rather than a whole one. This
	// is the shape the substring leg exists for, and until these were added
	// nothing in the set reached it — the leg contributed 0 of 95 top-5 results
	// over the queries above, which reads as dead weight and is not.
	//
	// Appended at the end, like a new variant, because the report numbers
	// queries [n/total]: inserting one earlier renumbers every line after it
	// and makes a before/after diff unreadable.
	//
	// Chosen by measurement, not by looking like fragments. Each one below puts
	// substring-leg candidates in the top 10; the counts are without and with
	// reranking, since the pool depth decides whether the leg's candidates
	// survive truncation at all:
	//
	//	journ   9/7    verif   6/7    trunc   1/2
	//	visib   0/3    dedup   0/3
	//
	// Fragments that did NOT reach the leg, so they are not here: "embed",
	// "stale", "padd", "hnsw", "namespac", "migrat", "scope", "wipe",
	// "cypher", "tokeniz", "rerank".
	"journ",
	"verif",
	"visib",
	"dedup",
	"trunc",
}

var searchCompareCmd = &cobra.Command{
	Use:    "search-compare",
	Short:  "Compare search rankings over a fixed query set",
	Hidden: true,
	Long: `Run several rankings over the same queries and the same database, and
report them side by side.

This is a development tool for deciding whether a ranking change is an
improvement. It prints, per query, each ranking's top results, plus how far each
one moves from the baseline. There are no relevance labels: the numbers say how
much a ranking DIFFERS, and a human says whether the difference is better.

Re-run it after a ranking change and diff the two reports. The output is
deterministic for a fixed database, so every line that moves is a line the
change moved.

The report contains entity IDs from your graph — file paths and note titles —
so it goes to stdout by default rather than into the repository. Redirect it
somewhere you are willing to keep it.

  kg search-compare > before.txt
  # ...change the ranking...
  kg search-compare > after.txt
  diff before.txt after.txt`,
	RunE: func(cmd *cobra.Command, args []string) error {
		queries, err := loadCompareQueries(cmpQueriesFile)
		if err != nil {
			return err
		}
		if cmpLimit <= 0 {
			cmpLimit = 10
		}

		store, projectID, dbPath, err := openCompareStore()
		if err != nil {
			return err
		}
		defer store.Close()

		// Same instrument problem as search-eval, and the same default. This
		// report's whole subject is how far two rankings differ, and the
		// approximate index moves the vector-fed rankings by more than some of
		// the differences being reported — so with it on, a diff here cannot be
		// told from the index having been rebuilt. See
		// Store.SetExactVectorSearch.
		store.SetExactVectorSearch(cmpExact)

		variants := compareVariants()
		if _, ok := variantNamed(variants, cmpBaseline); !ok {
			return fmt.Errorf("unknown baseline %q: choose one of %s",
				cmpBaseline, strings.Join(variantNames(variants), ", "))
		}

		hasFTS, err := store.HasFTSIndexes()
		if err != nil {
			return fmt.Errorf("check for the full-text index: %w", err)
		}

		// Recency is pinned to the newest entity in the graph rather than to
		// the wall clock. HybridSearch adds RecencyWeight*recency, which is
		// computed from time.Now() unless the config supplies an instant — so
		// without this, two reports taken on different days differ on every
		// query and the diff says nothing about the code. Anchoring to the
		// newest row keeps recency meaningful (that row scores 1.0 and older
		// ones decay) while holding it still.
		now, err := newestEntityUpdate(store, projectID)
		if err != nil {
			return fmt.Errorf("find the newest entity: %w", err)
		}

		out := cmd.OutOrStdout()
		if cmpOut != "" {
			f, err := os.Create(cmpOut)
			if err != nil {
				return fmt.Errorf("create %s: %w", cmpOut, err)
			}
			defer f.Close()
			out = f
		}

		rel := dbPath
		if root, err := os.Getwd(); err == nil {
			if r, err := filepath.Rel(findProjectRoot(root), dbPath); err == nil {
				rel = r
			}
		}

		fmt.Fprintf(out, "# kg search-compare\n")
		fmt.Fprintf(out, "# database:  %s\n", rel)
		fmt.Fprintf(out, "# project:   %s\n", projectID)
		fmt.Fprintf(out, "# queries:   %d\n", len(queries))
		fmt.Fprintf(out, "# limit:     %d\n", cmpLimit)
		fmt.Fprintf(out, "# baseline:  %s\n", cmpBaseline)
		fmt.Fprintf(out, "# recency:   pinned to the newest entity, %s\n", now.UTC().Format(time.RFC3339))
		fmt.Fprintf(out, "# full-text index present: %v\n", hasFTS)
		if !hasFTS {
			fmt.Fprintf(out, "#\n# WARNING: no full-text index, so the bm25 and fused rankings are\n")
			fmt.Fprintf(out, "# unavailable. Run `kg index` to build one.\n")
		}
		fmt.Fprintf(out, "#\n")

		cfg := kglib.DefaultSearchConfig()
		cfg.Filter.PublicOnly = searchPublicOnly
		cfg.Now = now
		cfg.Limit = cmpLimit

		totals := map[string]*compareTotals{}
		for _, v := range variants {
			totals[v.name] = &compareTotals{}
		}

		for i, query := range queries {
			// Collect every variant's result for this query first, so the
			// baseline is available to compare the others against regardless of
			// the order they are declared in.
			rows := map[string][]*kglib.SearchResult{}
			got := map[string][]string{}
			errs := map[string]error{}
			for _, v := range variants {
				if v.needsFTS && !hasFTS {
					errs[v.name] = fmt.Errorf("skipped: no full-text index")
					continue
				}
				if v.needsReranker && !rerankerAvailable() {
					errs[v.name] = fmt.Errorf("skipped: no reranker (see `kg rerank`)")
					continue
				}
				results, err := v.run(store, projectID, query, cmpLimit, cfg)
				if err != nil {
					errs[v.name] = err
					continue
				}
				rows[v.name] = results
				got[v.name] = resultIDs(results)
			}

			if !cmpSummaryOnly {
				fmt.Fprintf(out, "=== [%d/%d] %q\n", i+1, len(queries), query)
			}
			base := got[cmpBaseline]
			for _, v := range variants {
				d := diffAgainst(base, got[v.name], 5)
				t := totals[v.name]
				if err, failed := errs[v.name]; failed {
					t.failed++
					if !cmpSummaryOnly {
						fmt.Fprintf(out, "  %-9s %v\n", v.name, err)
					}
					continue
				}
				t.queries++
				t.results += len(got[v.name])
				t.kept += d.kept
				t.topKept += d.topKept
				t.added += d.added
				t.dropped += d.dropped

				if cmpSummaryOnly {
					continue
				}
				head := fmt.Sprintf("  %-9s %2d results", v.name, len(got[v.name]))
				if v.name == cmpBaseline {
					fmt.Fprintf(out, "%s   (baseline)\n", head)
				} else {
					fmt.Fprintf(out, "%s   kept %d/%d  top5 %d/%d  +%d -%d\n",
						head, d.kept, len(base), d.topKept, d.topOf, d.added, d.dropped)
				}
				for j, r := range rows[v.name] {
					mark := " "
					if base != nil && v.name != cmpBaseline && !contains(base, r.Entity.ID) {
						mark = "+"
					}
					// Name and type are what a reader judges relevance by; the
					// metrics above are all computed from IDs, so a repeated
					// name (there are a dozen methods called Embed) costs
					// nothing but a moment's ambiguity here. The ID follows for
					// anyone who needs to look one up.
					fmt.Fprintf(out, "   %s%3d  %-9s %-58s %s\n",
						mark, j+1, truncate(r.Entity.Type, 9), truncate(r.Entity.Name, 58), r.Entity.ID)
				}
			}
			if !cmpSummaryOnly {
				fmt.Fprintf(out, "\n")
			}
		}

		fmt.Fprintf(out, "=== summary (against %s)\n", cmpBaseline)
		fmt.Fprintf(out, "  %-9s %8s %8s %8s %8s %8s\n", "variant", "results", "kept", "top5", "added", "failed")
		for _, v := range variants {
			t := totals[v.name]
			fmt.Fprintf(out, "  %-9s %8d %8d %8d %8d %8d\n",
				v.name, t.results, t.kept, t.topKept, t.added, t.failed)
		}
		fmt.Fprintf(out, "\n")
		fmt.Fprintf(out, "  results = rows returned in total; kept = also in the baseline;\n")
		fmt.Fprintf(out, "  top5 = baseline's top 5 still in this variant's top 5;\n")
		fmt.Fprintf(out, "  added = rows the baseline did not return (marked + above).\n")
		fmt.Fprintf(out, "\n")
		fmt.Fprintf(out, "  A ranking that differs is not thereby better. Read the added rows.\n")
		return nil
	},
}

type compareTotals struct {
	queries, results, kept, topKept, added, dropped, failed int
}

// compareDiff is how far one variant's result list sits from the baseline's.
type compareDiff struct {
	kept    int // in both
	added   int // in the variant, not the baseline
	dropped int // in the baseline, not the variant
	topKept int // of the baseline's top N, how many are in the variant's top N
	topOf   int // that N, which is min(topN, len(baseline))
}

func diffAgainst(base, got []string, topN int) compareDiff {
	d := compareDiff{}
	for _, id := range got {
		if contains(base, id) {
			d.kept++
		} else {
			d.added++
		}
	}
	for _, id := range base {
		if !contains(got, id) {
			d.dropped++
		}
	}
	d.topOf = min(topN, len(base))
	for _, id := range firstN(base, topN) {
		if contains(firstN(got, topN), id) {
			d.topKept++
		}
	}
	return d
}

func resultIDs(results []*kglib.SearchResult) []string {
	ids := make([]string, 0, len(results))
	for _, r := range results {
		if r.Entity != nil {
			ids = append(ids, r.Entity.ID)
		}
	}
	return ids
}

// truncate shortens a cell with an ellipsis, so one long note title cannot
// break the column alignment the whole report is read through.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	if n <= 1 {
		return s[:n]
	}
	return s[:n-1] + "…"
}

func contains(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}

func firstN(s []string, n int) []string {
	if len(s) < n {
		return s
	}
	return s[:n]
}

func variantNamed(vs []compareVariant, name string) (compareVariant, bool) {
	for _, v := range vs {
		if v.name == name {
			return v, true
		}
	}
	return compareVariant{}, false
}

func variantNames(vs []compareVariant) []string {
	names := make([]string, len(vs))
	for i, v := range vs {
		names[i] = v.name
	}
	return names
}

// loadCompareQueries reads one query per line, ignoring blanks and # comments.
func loadCompareQueries(path string) ([]string, error) {
	if path == "" {
		return defaultCompareQueries, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read query file: %w", err)
	}
	var queries []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		queries = append(queries, line)
	}
	if len(queries) == 0 {
		return nil, fmt.Errorf("%s holds no queries", path)
	}
	return queries, nil
}

// openCompareStore resolves the single database to measure.
//
// Layered and federated scopes are refused rather than silently reduced to
// their primary layer: the rankings under test are methods on *Store, so a
// federated comparison would measure something other than what `kg search`
// would do there.
func openCompareStore() (*kglib.Store, string, string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, "", "", err
	}
	root := findProjectRoot(cwd)
	aiDir := filepath.Join(root, ".ai")
	projectID := projectIDFromCwd(cwd)

	configs, err := knowledge.ListScopeConfigs(aiDir)
	if err != nil {
		return nil, "", "", err
	}

	scopeConfig := &knowledge.ScopeConfig{Name: "knowledge", Database: "knowledge.db"}
	if len(configs) > 0 {
		name := searchScopeName
		if name == "" {
			if name, err = knowledge.GetDefaultScope(aiDir); err != nil {
				return nil, "", "", err
			}
		}
		if name != "" {
			if scopeConfig, err = knowledge.LoadScopeConfig(aiDir, name); err != nil {
				return nil, "", "", err
			}
		}
	}
	if len(scopeConfig.Layers) > 0 || len(scopeConfig.Remotes) > 0 {
		return nil, "", "", fmt.Errorf(
			"scope %q has layers or remotes: search-compare measures a single database, "+
				"because the rankings under test are not implemented on the federated store",
			scopeConfig.Name)
	}

	dbPath := filepath.Join(aiDir, scopeConfig.Database)
	store, err := knowledge.OpenStoreReadOnly(dbPath)
	if err != nil {
		return nil, "", "", err
	}
	return store, projectID, dbPath, nil
}

// newestEntityUpdate returns the latest updated_at in the project, the instant
// recency is measured against so a report is reproducible.
//
// Falls back to the wall clock on an empty graph, where there is nothing to
// anchor to and nothing to rank either.
func newestEntityUpdate(store *kglib.Store, projectID string) (time.Time, error) {
	result, err := store.QueryParams(
		`MATCH (e:Entity) WHERE e.project_id = $project_id
		 RETURN max(e.updated_at)`,
		map[string]any{"project_id": projectID})
	if err != nil {
		return time.Time{}, err
	}
	defer result.Close()

	if result.HasNext() {
		tuple, err := result.Next()
		if err != nil {
			return time.Time{}, err
		}
		row, err := tuple.GetAsSlice()
		tuple.Close()
		if err != nil {
			return time.Time{}, err
		}
		if len(row) > 0 {
			if ts, ok := row[0].(time.Time); ok && !ts.IsZero() {
				return ts.UTC(), nil
			}
		}
	}
	return time.Now().UTC(), nil
}

func init() {
	rootCmd.AddCommand(searchCompareCmd)
	searchCompareCmd.Flags().StringVar(&cmpQueriesFile, "queries", "",
		"File of queries, one per line (# comments allowed); default is a built-in set")
	searchCompareCmd.Flags().IntVar(&cmpLimit, "limit", 10, "Results per ranking")
	searchCompareCmd.Flags().StringVar(&cmpBaseline, "baseline", "hybrid",
		"Ranking the others are compared against")
	searchCompareCmd.Flags().StringVar(&cmpOut, "out", "", "Write the report here instead of stdout")
	searchCompareCmd.Flags().BoolVar(&cmpExact, "exact-vectors", true,
		"Search vectors exhaustively instead of through the approximate index")
	searchCompareCmd.Flags().BoolVar(&cmpSummaryOnly, "summary-only", false,
		"Print only the summary table")
	searchCompareCmd.Flags().StringVar(&searchScopeName, "scope", "", "Scope to measure")
	// Read by the config below, so it has to be settable here too — otherwise
	// the comparison silently only ever measures the unfiltered search.
	searchCompareCmd.Flags().BoolVar(&searchPublicOnly, "public-only", false,
		"Measure the rankings with the public-only filter applied")
}
