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
)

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

Unexported symbols are indexed and searchable; they rank below equally-relevant
exported ones. Use --public-only to see just a package's API surface.

Results are ranked by BM25 relevance over the full-text index that 'kg index'
builds, fused with substring matching so camelCase identifiers stay findable,
and with semantic similarity when the graph has embeddings. A graph indexed
before that index existed falls back to substring matching; re-run 'kg index'.`,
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

			qv := knowledge.SearchEmbedding(store, projectID, args[0])
			results, err := store.HybridSearch(projectID, args[0],
				qv.Vector, qv.Apply(searchConfig()))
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

	// --with-personal adds the personal store as a lowest-priority layer.
	//
	// Priority decides which copy of a DUPLICATE entity survives the merge, not
	// how the layers interleave — so "project knowledge outranks personal"
	// holds only for an entity both stores contain, which for a personal store
	// filed under its own project ID is rare. That was true before the layers
	// were fused by rank as well; making priority affect the ranking would mean
	// inventing a priority-to-weight mapping with no measurement behind it.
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

		qv := knowledge.SearchEmbedding(store, projectID, query)
		results, err := store.HybridSearch(projectID, query,
			qv.Vector, qv.Apply(searchConfig()))
		if err != nil {
			return err
		}
		printResults(results)
		return nil
	}

	fs, err := knowledge.OpenFederatedStoreWithExtra(aiDir, scopeConfig, true, extra)
	if err != nil {
		return err
	}
	defer fs.Close()

	qv := knowledge.SearchEmbedding(knowledge.EmbedSourceFor(fs), projectID, query)
	results, err := fs.HybridSearch(projectID, query,
		qv.Vector, qv.Apply(searchConfig()))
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

	cfg := searchConfig()

	// One ranked list per scope, fused rather than summed.
	//
	// Each scope is a separate database with its own full-text index and its
	// own corpus statistics, so an identical score from two of them means two
	// different things and adding them is meaningless. This used to add them,
	// and then print the map it accumulated them in — unsorted, so the output
	// order came from Go's randomised map iteration and an identical query
	// returned a differently-ordered answer every run.
	var lists []kglib.RankedList
	for _, scope := range configs {
		dbPath := filepath.Join(aiDir, scope.Database)
		store, err := knowledge.OpenStoreReadOnly(dbPath)
		if err != nil {
			fmt.Printf("Warning: failed to open %s: %v\n", scope.Name, err)
			continue
		}

		qv := knowledge.SearchEmbedding(store, projectID, query)
		results, err := store.HybridSearch(projectID, query,
			qv.Vector, qv.Apply(cfg))
		store.Close()

		if err != nil {
			fmt.Printf("Warning: search in %s failed: %v\n", scope.Name, err)
			continue
		}
		lists = append(lists, kglib.RankedList{Name: scope.Name, Results: results})
	}

	printResults(kglib.FuseRankedLists(lists, cfg.Limit))
	return nil
}

// searchConfig builds the config for this invocation. --public-only becomes a
// database predicate rather than a print-time skip: the limit truncates before
// any print-time filter runs, so filtering there returns whatever share of the
// top N happens to be public — routinely none.
func searchConfig() knowledge.SearchConfig {
	cfg := knowledge.DefaultSearchConfig()
	cfg.Filter.PublicOnly = searchPublicOnly
	applyReranker(&cfg)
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
	searchCmd.Flags().BoolVar(&withPersonal, "with-personal", false,
		"Also search your personal knowledge store alongside this project's graph")
	registerPersonalFlag(searchCmd)
}
