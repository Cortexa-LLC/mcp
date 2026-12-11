package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/cortexa-llc/mcp/kg/internal/knowledge"
	"github.com/cortexa-llc/mcp/kglib"
	"github.com/spf13/cobra"
)

var (
	searchScopeName  string
	searchAll        bool
	searchPublicOnly bool
	searchBM25       bool
	searchFuse       bool
)

// lexicalRankingSelected reports whether either opt-in lexical ranking is on.
// Both are built on the BM25 full-text indexes, so both carry the same
// single-database restriction.
func lexicalRankingSelected() bool { return searchBM25 || searchFuse }

// lexicalSearch runs whichever opt-in lexical ranking the flags selected.
//
// --fuse is the superset: it adds the substring leg to the two BM25 legs. They
// are separate flags rather than one because --bm25 alone is what makes a
// comparison possible — folding CONTAINS in unconditionally would mean never
// being able to measure BM25 on its own again.
func lexicalSearch(store *knowledge.Store, projectID, query string) ([]*knowledge.SearchResult, error) {
	cfg := searchConfig()
	if searchFuse {
		return store.FusedSearchFiltered(projectID, query, cfg.Limit, cfg.Filter)
	}
	return store.BM25SearchFiltered(projectID, query, cfg.Limit, cfg.Filter)
}

var searchCmd = &cobra.Command{
	Use:   "search [query]",
	Short: "Search the knowledge graph",
	Long: `Search the knowledge graph across one or more scopes.

By default, searches the default scope (including its layers).
Use --scope to search a specific scope, or --all to search all scopes.
Use --personal to search the personal knowledge store instead of this project,
or --with-personal to search this project's graph and the personal store together.

Examples:
  kg search "authentication"              # Search default scope + layers
  kg search "api endpoint" --scope team-a # Search team-a scope + layers
  kg search "database" --all              # Search all scopes
  kg search "retention" --personal          # Search the personal store only
  kg search "retention" --with-personal     # This project's graph plus personal
  kg search "handler" --public-only         # Only exported symbols
  kg search "journal replay" --bm25         # BM25 relevance ranking
  kg search "embed" --fuse                  # BM25 fused with substring matching

Unexported symbols are indexed and searchable; they rank below equally-relevant
exported ones. Use --public-only to see just a package's API surface.

--bm25 ranks by term weighting and stemming instead of matching substrings, but
it matches whole tokens, so it cannot see "embed" inside "PublicEmbedder".
--fuse adds the substring leg back and merges the two by Reciprocal Rank Fusion,
which keeps BM25's ordering while leaving camelCase identifiers findable. Both
need the index built by 'kg index' and work on a single scope at a time.`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if usePersonal && withPersonal {
			return fmt.Errorf("--personal and --with-personal are mutually exclusive: " +
				"--personal searches only the personal store, --with-personal adds it to this project's search")
		}

		if usePersonal {
			store, projectID, err := openPersonalStore(true)
			if err != nil {
				return err
			}
			defer store.Close()

			if lexicalRankingSelected() {
				results, err := lexicalSearch(store, projectID, args[0])
				if err != nil {
					return err
				}
				printResults(results)
				return nil
			}

			results, err := store.HybridSearch(projectID, args[0],
				knowledge.SearchEmbedding(store, projectID, args[0]), searchConfig())
			if err != nil {
				return err
			}
			printResults(results)
			return nil
		}

		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		root := findProjectRoot(cwd)
		aiDir := filepath.Join(root, ".ai")
		projectID := projectIDFromCwd(cwd)

		query := args[0]

		// Determine which scope to search
		scopeName := searchScopeName
		if scopeName == "" && !searchAll {
			// Use default scope
			defaultScope, err := knowledge.GetDefaultScope(aiDir)
			if err != nil {
				return err
			}
			scopeName = defaultScope
		}

		if searchAll {
			// Same reason as the federated refusal below. RRF would be the right
			// tool for merging scopes, but it needs each scope's ranks, and
			// searchAllScopes adds scores from separately-indexed databases
			// instead. Fusing across scopes is now possible; it is not done.
			if lexicalRankingSelected() {
				return fmt.Errorf("--bm25 and --fuse cannot be combined with --all yet: " +
					"each scope has its own full-text index, and this path adds scores " +
					"rather than fusing ranks; search one scope at a time")
			}
			return searchAllScopes(aiDir, projectID, query)
		}

		return searchScope(aiDir, projectID, scopeName, query)
	},
}

func searchScope(aiDir, projectID, scopeName, query string) error {
	// Check if scopes are defined
	configs, err := knowledge.ListScopeConfigs(aiDir)
	if err != nil {
		return err
	}

	// Resolve the scope being searched. Legacy projects (no scope configs, or no
	// scope selected) get a synthetic config pointing at .ai/knowledge.db so the
	// federation path below works the same either way.
	var scopeConfig *knowledge.ScopeConfig
	if len(configs) == 0 || scopeName == "" {
		scopeConfig = &knowledge.ScopeConfig{Name: "knowledge", Database: "knowledge.db"}
	} else {
		scopeConfig, err = knowledge.LoadScopeConfig(aiDir, scopeName)
		if err != nil {
			return err
		}
	}

	// --with-personal adds the personal store as a lowest-priority layer, so
	// project knowledge outranks it wherever both match.
	var extra []knowledge.LayerConfig
	if withPersonal {
		layer, err := personalLayer()
		if err != nil {
			return err
		}
		if layer == nil {
			path, _ := personalDBPath()
			fmt.Fprintf(os.Stderr,
				"Note: no personal knowledge store at %s — searching this project only (create it with 'kg personal init')\n",
				path)
		} else {
			extra = append(extra, *layer)
		}
	}

	// Nothing to merge: read the single database directly.
	if len(scopeConfig.Layers) == 0 && len(scopeConfig.Remotes) == 0 && len(extra) == 0 {
		store, err := knowledge.OpenStoreReadOnly(filepath.Join(aiDir, scopeConfig.Database))
		if err != nil {
			return err
		}
		defer store.Close()

		if lexicalRankingSelected() {
			results, err := lexicalSearch(store, projectID, query)
			if err != nil {
				return err
			}
			printResults(results)
			return nil
		}

		results, err := store.HybridSearch(projectID, query,
			knowledge.SearchEmbedding(store, projectID, query), searchConfig())
		if err != nil {
			return err
		}
		printResults(results)
		return nil
	}

	// The lexical legs live on *Store, not FederatedStore. Fusing across layers
	// is the natural extension — RRF needs only each layer's rank order, which
	// is exactly what a per-layer search produces — but FederatedStore adds
	// scores today, and plumbing ranks through it is separate work. Refused
	// rather than silently falling back, so a comparison run cannot quietly
	// measure the wrong search.
	if lexicalRankingSelected() {
		return fmt.Errorf("--bm25 and --fuse do not support layered or federated scopes yet: " +
			"search a single database (no layers, no remotes, without --with-personal)")
	}

	fs, err := knowledge.OpenFederatedStoreWithExtra(aiDir, scopeConfig, true, extra)
	if err != nil {
		return err
	}
	defer fs.Close()

	results, err := fs.HybridSearch(projectID, query,
		knowledge.SearchEmbedding(knowledge.EmbedSourceFor(fs), projectID, query), searchConfig())
	if err != nil {
		return err
	}
	printResults(results)
	return nil
}

func searchAllScopes(aiDir, projectID, query string) error {
	configs, err := knowledge.ListScopeConfigs(aiDir)
	if err != nil {
		return err
	}

	if len(configs) == 0 {
		return fmt.Errorf("no scopes defined")
	}

	// Collect results from all scopes
	allResults := make(map[string]*knowledge.SearchResult)

	for _, cfg := range configs {
		dbPath := filepath.Join(aiDir, cfg.Database)
		store, err := knowledge.OpenStoreReadOnly(dbPath)
		if err != nil {
			fmt.Printf("Warning: failed to open %s: %v\n", cfg.Name, err)
			continue
		}

		results, err := store.HybridSearch(projectID, query,
			knowledge.SearchEmbedding(store, projectID, query), searchConfig())
		store.Close()

		if err != nil {
			fmt.Printf("Warning: search in %s failed: %v\n", cfg.Name, err)
			continue
		}

		// Merge results (simple dedup by entity ID)
		for _, result := range results {
			if existing, found := allResults[result.Entity.ID]; found {
				// Combine scores
				existing.Score += result.Score
			} else {
				allResults[result.Entity.ID] = result
			}
		}
	}

	// Convert to slice and print
	merged := make([]*knowledge.SearchResult, 0, len(allResults))
	for _, result := range allResults {
		merged = append(merged, result)
	}

	printResults(merged)
	return nil
}

// searchConfig builds the config for this invocation. --public-only becomes a
// database predicate rather than a print-time skip: the limit truncates before
// any print-time filter runs, so filtering there returns whatever share of the
// top N happens to be public — routinely none.
func searchConfig() knowledge.SearchConfig {
	cfg := knowledge.DefaultSearchConfig()
	cfg.Filter.PublicOnly = searchPublicOnly
	return cfg
}

func printResults(results []*knowledge.SearchResult) {
	for _, res := range results {
		fmt.Printf("%s\t%s\t%s%s\n", res.Entity.ID, res.Entity.Type, res.Entity.Name,
			visibilitySuffix(res.Entity.Visibility))
	}
}

// visibilitySuffix marks unexported symbols in output. Only private is marked:
// annotating everything would put a tag on every file and hand-written note,
// where the concept does not apply.
func visibilitySuffix(visibility string) string {
	if visibility == kglib.VisibilityPrivate {
		return "\t(unexported)"
	}
	return ""
}

func init() {
	rootCmd.AddCommand(searchCmd)
	searchCmd.Flags().StringVar(&searchScopeName, "scope", "", "Search a specific scope")
	searchCmd.Flags().BoolVar(&searchAll, "all", false, "Search all scopes")
	searchCmd.Flags().BoolVar(&searchPublicOnly, "public-only", false,
		"Show only exported symbols, hiding unexported ones")
	searchCmd.Flags().BoolVar(&searchBM25, "bm25", false,
		"Rank with BM25 full-text search instead of substring matching (prototype; single scope only)")
	searchCmd.Flags().BoolVar(&searchFuse, "fuse", false,
		"Rank by fusing BM25 with substring matching, so camelCase identifiers stay findable (prototype; single scope only)")
	searchCmd.Flags().BoolVar(&withPersonal, "with-personal", false,
		"Also search your personal knowledge store, ranked below project results")
	registerPersonalFlag(searchCmd)
}
