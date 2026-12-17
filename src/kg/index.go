package main

import (
	"fmt"
	"os"
	"time"

	"github.com/cortexa-llc/mcp/kg/internal/knowledge"
	"github.com/cortexa-llc/mcp/kglib"
	"github.com/spf13/cobra"
)

var (
	indexScopeName  string
	indexAll        bool
	indexWipe       bool
	indexEmbed      bool
	indexNoEmbed    bool
	indexEmbedModel string
)

var indexCmd = &cobra.Command{
	Use:   "index",
	Short: "Index the codebase and populate the knowledge graph with structural data",
	Long: `Index the codebase into one or more knowledge graph scopes.

By default, indexes the default scope (or all scopes if no default is set).
Use --scope to index a specific scope, or --all to index all defined scopes.

Indexing writes no vectors itself, but it now fills in what it left missing
when it can do so locally and for free: when "kg config set-embed-model" names
a LOCAL model, this embeds the rows this run created, so semantic search works
without a second command. Nothing is sent anywhere in the two cases that would
be someone else's decision — with no model configured nothing is embedded and
nothing leaves the machine, and a HOSTED model (OpenAI) is never used
implicitly, because indexing a whole project through one is thousands of paid
calls carrying every entity name and every line of prose off this machine. Both
print what they skipped and what to run.

Use --embed to embed regardless, including through a hosted provider; it
resolves a model the way "kg embed" does and fails rather than degrading if it
cannot. Use --no-embed to index without touching a provider at all. --embed
refuses on a graph whose vectors were built from an older text recipe, because
adding to that mix does not make it searchable under one recipe — "kg embed
--reset" is what does.

Examples:
  kg index                  # Index, embedding locally if a local model is set
  kg index --scope selling  # Index only the selling scope
  kg index --all            # Index all scopes
  kg index --embed          # Embed even through a hosted provider
  kg index --no-embed       # Index only, never contact a provider`,
	RunE: func(cmd *cobra.Command, args []string) error {
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		root := findProjectRoot(cwd)
		aiDir := root + "/.ai"

		// Determine which scopes to index
		scopes, err := determineScopesToIndex(aiDir, indexScopeName, indexAll)
		if err != nil {
			return err
		}

		// Index each scope
		totalStart := time.Now()
		for _, scopeName := range scopes {
			if err := indexScopeDB(root, aiDir, scopeName, nil); err != nil {
				return fmt.Errorf("index scope %s: %w", scopeName, err)
			}
		}

		if len(scopes) > 1 {
			fmt.Printf("✅ All scopes indexed in %.3fs\n", time.Since(totalStart).Seconds())
		}
		return nil
	},
}

func determineScopesToIndex(aiDir, requestedScope string, all bool) ([]string, error) {
	// Check if scopes are defined
	configs, err := knowledge.ListScopeConfigs(aiDir)
	if err != nil {
		return nil, err
	}

	// No scopes defined - use legacy mode
	if len(configs) == 0 {
		return []string{""}, nil // Empty string = legacy knowledge.db
	}

	// Explicit --all flag
	if all {
		names := make([]string, len(configs))
		for i, cfg := range configs {
			names[i] = cfg.Name
		}
		return names, nil
	}

	// Explicit --scope flag
	if requestedScope != "" {
		return []string{requestedScope}, nil
	}

	// Check for default scope
	defaultScope, err := knowledge.GetDefaultScope(aiDir)
	if err != nil {
		return nil, err
	}
	if defaultScope != "" {
		return []string{defaultScope}, nil
	}

	// No default set - index all scopes
	names := make([]string, len(configs))
	for i, cfg := range configs {
		names[i] = cfg.Name
	}
	return names, nil
}

// missingPKHint is forwarded to archiveIfMismatch: the `kg migrate` caller has
// already computed databaseMissingPK for this database and passes it in to avoid
// a second read-only open; the standalone `kg index` caller passes nil.
func indexScopeDB(root, aiDir, scopeName string, missingPKHint *bool) error {
	var dbPath string
	var scopeConfig *knowledge.ScopeConfig

	if scopeName != "" {
		cfg, err := knowledge.LoadScopeConfig(aiDir, scopeName)
		if err != nil {
			return err
		}
		scopeConfig = cfg
		dbPath = aiDir + "/" + cfg.Database
		fmt.Printf("🔍 Indexing scope '%s' at %s...\n", scopeName, root)
	} else {
		dbPath = aiDir + "/knowledge.db"
		fmt.Printf("🔍 Indexing codebase at %s...\n", root)
	}

	// A database written by a different Kuzu storage format cannot be opened at
	// all, so the check has to happen before the open, not in response to its
	// error. Indexing is exactly the operation that repairs one: the derived
	// content is about to be regenerated from the tree anyway.
	aside, err := archiveIfMismatch(dbPath, os.Stdout, missingPKHint)
	if err != nil {
		return fmt.Errorf("rebuild %s: %w", dbPath, err)
	}
	journalSrc := kglib.JournalPath(dbPath)
	if aside != "" {
		// The journal moved with the archived database.
		journalSrc = kglib.JournalPath(aside)
	}

	store, err := knowledge.OpenStore(dbPath)
	if err != nil {
		return fmt.Errorf("open Kuzu store: %w", err)
	}
	defer store.Close()

	projectID := projectIDFromCwd(root)
	indexer, err := knowledge.NewIndexer(store, projectID, root)
	if err != nil {
		return err
	}

	// Set scope filter if defined
	if scopeConfig != nil {
		indexer.SetScopeFilter(scopeConfig)
	}

	// By default a re-index rebuilds only code-derived data and preserves
	// hand-written knowledge; --wipe clears everything first.
	if indexWipe {
		fmt.Println("⚠️  --wipe: clearing ALL project data, including hand-written knowledge (kg add, MCP add_entity/add_observation). Only journaled hand-writes can be restored.")
		indexer.SetWipe(true)
	}

	start := time.Now()
	stats, err := indexer.Index()
	if err != nil {
		return err
	}
	codesDur := time.Since(start)
	fmt.Println("✅ Source indexing complete!")
	fmt.Printf("   Files scanned:     %d\n", stats.FilesScanned)
	fmt.Printf("   Entities created:  %d\n", stats.EntitiesCreated)
	fmt.Printf("   Relations created: %d\n", stats.RelationsCreated)
	if stats.BinarySkipped > 0 {
		fmt.Printf("   Binary files skipped: %d\n", stats.BinarySkipped)
	}
	fmt.Printf("   Duration:          %.3fs\n", codesDur.Seconds())

	// Second pass: index agent execution logs from .ai/tasks/
	fmt.Println("📋 Indexing execution logs...")
	execStart := time.Now()
	logStats, err := knowledge.IndexExecutionLogs(store, projectID, root)
	if err != nil {
		fmt.Printf("Warning: execution log indexing failed: %v\n", err)
	} else {
		fmt.Printf("   Logs found:        %d\n", logStats.LogsFound)
		fmt.Printf("   Logs indexed:      %d\n", logStats.LogsIndexed)
		if logStats.LogsSkipped > 0 {
			fmt.Printf("   Logs skipped:      %d\n", logStats.LogsSkipped)
		}
		fmt.Printf("   Observations:      %d\n", logStats.Observations)
		fmt.Printf("   Duration:          %.3fs\n", time.Since(execStart).Seconds())
	}

	// Third pass: index application logs (Spring Boot, Android, iOS, etc.)
	fmt.Println("📱 Indexing application logs...")
	appStart := time.Now()
	appStats, err := knowledge.IndexApplicationLogs(store, projectID, root, scopeConfig)
	if err != nil {
		fmt.Printf("Warning: application log indexing failed: %v\n", err)
	} else {
		fmt.Printf("   Files scanned:     %d\n", appStats.FilesScanned)
		fmt.Printf("   Logs matched:      %d\n", appStats.LogsMatched)
		fmt.Printf("   Logs indexed:      %d\n", appStats.LogsIndexed)
		if appStats.LogsSkipped > 0 {
			fmt.Printf("   Logs skipped:      %d\n", appStats.LogsSkipped)
		}
		fmt.Printf("   Entities:          %d\n", appStats.Entities)
		fmt.Printf("   Observations:      %d\n", appStats.Observations)
		fmt.Printf("   Duration:          %.3fs\n", time.Since(appStart).Seconds())
	}

	// A default re-index preserves hand-written entities in place, but a --wipe
	// (or a format migration, which rebuilds into a fresh database) deletes
	// them, and the journal is the only copy. Replay is idempotent, so running
	// it after every index is cheap insurance either way — it also restores
	// hand-written links to code entities that the selective clear removed
	// along with their code-derived endpoints.
	if _, err := restoreHandWrites(store, dbPath, journalSrc, os.Stdout); err != nil {
		fmt.Printf("Warning: restoring hand-written knowledge failed: %v\n", err)
	}

	// Build the BM25 full-text index if this database has none. Only a
	// read-write open can create it, and `kg search` opens read-only, so this
	// is the only place it can happen without a separate command.
	//
	// Non-fatal, though BM25 is no longer optional: it is one of `kg search`'s
	// fused ranking legs and is always on. A graph without the full-text index
	// falls back to the legacy summed ranking, so a failure here degrades
	// search rather than breaking it, and must not fail an otherwise good
	// index. Kuzu maintains the index across the COPY bulk loads above, so
	// creating it once is enough — it does not need dropping and rebuilding
	// per run.
	if err := store.EnsureFTSIndexes(); err != nil {
		fmt.Printf("Warning: building the BM25 full-text index failed (kg search "+
			"will fall back to its legacy ranking for this graph): %v\n", err)
	}

	// Stamp provenance so the database records which commit it reflects
	// (docs/kg-shared-service-design.md, Phase 1).
	if meta, err := knowledge.StampMeta(store, projectID, root, Version); err != nil {
		fmt.Printf("Warning: recording KGMeta stamp failed: %v\n", err)
	} else if meta.Commit != "" {
		short := meta.Commit
		if len(short) > 12 {
			short = short[:12]
		}
		dirty := ""
		if meta.Dirty {
			dirty = " (dirty)"
		}
		fmt.Printf("🏷️  Provenance: commit %s%s\n", short, dirty)
	}

	// Indexing writes no vectors itself, so a freshly indexed project searches
	// by keyword alone. This used to stop at REPORTING that, on the grounds
	// that embedding resolves a model and that choice decides whether the
	// graph's text leaves the machine -- an index run being offline, free and
	// fast, and not something that should acquire a network egress, a paid API
	// call or a dependency on a model server by default.
	//
	// Two of those three still hold, and are still enforced below: nothing is
	// embedded when no model is configured (no egress, nothing sent), and
	// nothing is embedded against a HOSTED provider (no paid call) unless
	// --embed asks for it. What does not hold is the third, once the user has
	// run `kg config set-embed-model` with a local model: they have already
	// accepted a model server, and deferring then just means every index leaves
	// the graph keyword-only until a second command nobody remembers to run.
	//
	// So the default is now "embed what this run left missing, if that can be
	// done locally and silently". --no-embed restores the old behaviour for
	// anyone scripting an index that must not touch a provider at all.
	if pendingEntities, pendingObservations, err := unembeddedCounts(store, projectID); err != nil {
		// A count that cannot be taken is not worth failing an index over.
		fmt.Printf("Warning: counting un-embedded rows failed: %v\n", err)
	} else if pendingEntities > 0 || pendingObservations > 0 {
		switch {
		case indexEmbed:
			// Explicit --embed keeps its old contract exactly: it resolves a
			// model the way `kg embed` does and FAILS if it cannot, because
			// someone who typed it is entitled to an error rather than a
			// silent downgrade.
			fmt.Println()
			if err := embedAfterIndex(store, projectID, aiDir); err != nil {
				return err
			}
		case indexNoEmbed:
			if notice := unembeddedNotice(pendingEntities, pendingObservations); notice != "" {
				fmt.Println(notice)
			}
		case localEmbedModelConfigured(store, projectID, aiDir):
			fmt.Println()
			if err := embedAfterIndex(store, projectID, aiDir); err != nil {
				// Implicit, so a failure here must not fail the index: the
				// graph is correct and complete, only its vectors are behind.
				fmt.Printf("Warning: embedding failed, so semantic search covers "+
					"only previously embedded rows — run `kg embed` to retry: %v\n", err)
			}
		default:
			if notice := unembeddedNotice(pendingEntities, pendingObservations); notice != "" {
				fmt.Println(notice)
			}
		}
	}

	fmt.Printf("✅ Total duration: %.3fs\n", time.Since(start).Seconds())
	return nil
}

// localEmbedModelConfigured reports whether this index run may embed what it
// left missing without asking anyone anything.
//
// True only when a model resolves AND that model is local. Both halves matter
// and for different reasons: an unresolved model must never be guessed, because
// every guess either uploads the graph's text or silently declines to; and a
// hosted one must never be used implicitly, because a full index against it is
// thousands of paid calls carrying every entity name and every line of prose
// off the machine. A local model is the one case where the user has already
// decided and the decision costs nothing to honour.
//
// Deliberately mirrors knowledge.embedDecision rather than sharing code with
// it: the two differ in what they do with the answer -- this one picks between
// embedding and a notice, that one between embedding and a reported deferral --
// and the shared part, the rule itself, lives in ResolveEmbedModelForWrite and
// kglib.ProviderFor, which both call.
func localEmbedModelConfigured(store *knowledge.Store, projectID, aiDir string) bool {
	var storedModel string
	if meta, err := store.GetMeta(projectID); err == nil && meta != nil {
		storedModel = meta.EmbedModel
	}

	choice, err := knowledge.ResolveEmbedModelForWrite(knowledge.EmbedModelRequest{
		Stored: storedModel,
		AIDir:  aiDir,
	})
	if err != nil {
		return false
	}

	provider, _ := kglib.ProviderFor(choice.Model)
	return !provider.Hosted()
}

// unembeddedNotice is the line `kg index` prints about rows it left without a
// vector, or "" when there are none.
//
// Pure, and separate from the counting, because the thing worth pinning is
// that it says NOTHING when there is nothing to say. A notice that fires on
// zero would appear after every index of an already-embedded project and
// train its reader to ignore it — which is how the report that matters gets
// missed.
func unembeddedNotice(entities, observations int) string {
	if entities == 0 && observations == 0 {
		return ""
	}
	return fmt.Sprintf(
		"🔢 Embeddings: %d entit%s and %d observation%s have no vector — run `kg embed` "+
			"(semantic search covers only embedded rows until then)",
		entities, plural(entities, "y", "ies"),
		observations, plural(observations, "", "s"))
}

// embedAfterIndex runs the embed phase for `kg index --embed`, refusing first
// if the graph's existing vectors were built from an older text recipe.
//
// REFUSING HERE IS NOT A CONTRADICTION of the warn-don't-refuse rule that
// governs `kg embed`. That rule exists to protect an installed base: a recipe
// bump ships with a kg upgrade, and refusing would break `kg embed` on every
// existing graph at once, turning a ranking regression on some entities into a
// hard stop on all of them. `--embed` is new and has no installed base, so
// refusing costs nobody anything they already had — `kg embed` still works
// exactly as before, one command away.
//
// And refusing is the more useful answer here. This path exists to leave a
// graph ready to search in one command. Embedding new rows beside old-recipe
// ones does not do that: it grows the half-and-half corpus the recipe stamp
// exists to report, and an ordinary run rebuilds none of the old vectors, so
// the state persists until someone runs `--reset` anyway. Better to say so
// before spending the embedding calls than after.
//
// Deliberately NOT implied: --reset. A flag that silently discarded every
// vector in the graph because it noticed a recipe change is the kind of
// convenience that loses work.
func embedAfterIndex(store *knowledge.Store, projectID, aiDir string) error {
	state, err := store.EmbedTextRecipeState(projectID)
	if err != nil {
		return fmt.Errorf("read the embed-text recipe stamp: %w", err)
	}
	if state.Stale {
		recorded := state.Recorded
		if recorded == "" {
			recorded = "a recipe older than the stamp"
		} else {
			recorded = "recipe " + recorded
		}
		return fmt.Errorf(
			"this graph's entity vectors were built from %s and this build writes recipe %s.\n"+
				"  --embed would add new vectors beside the old ones, leaving the graph on two\n"+
				"  recipes and still needing a rebuild. Run `kg embed --reset` to rebuild every\n"+
				"  vector under the current recipe, or plain `kg embed` to accept the mix",
			recorded, state.Current)
	}
	return embedMissing(os.Stdout, store, projectID, aiDir, indexEmbedModel, false)
}

func init() {
	rootCmd.AddCommand(indexCmd)
	// A failed index is a runtime problem, not a usage problem. Without this,
	// --embed refusing to guess an embedding provider -- a careful message
	// naming two ways to proceed -- is printed above a dump of every flag the
	// command takes, where it reads as though the invocation were malformed.
	indexCmd.SilenceUsage = true
	indexCmd.Flags().StringVar(&indexScopeName, "scope", "", "Index a specific scope")
	indexCmd.Flags().BoolVar(&indexAll, "all", false, "Index all defined scopes")
	indexCmd.Flags().BoolVar(&indexWipe, "wipe", false, "Clear ALL project data (including hand-written knowledge) before indexing")
	indexCmd.Flags().BoolVar(&indexEmbed, "embed", false,
		"Embed what the index leaves un-embedded, so the project is searchable semantically in one command")
	indexCmd.Flags().BoolVar(&indexNoEmbed, "no-embed", false,
		"Index without embedding, even when a local embedding model is configured")
	indexCmd.Flags().StringVar(&indexEmbedModel, "embed-model", "",
		"Embedding model for --embed (overrides $KNOWLEDGE_EMBED_MODEL and the configured model)")
	// The two ask for opposite things, and the switch above reads --embed
	// first, so passing both silently embedded and ignored the flag that said
	// not to. Rejecting the pair says so instead of guessing which one was
	// meant.
	indexCmd.MarkFlagsMutuallyExclusive("embed", "no-embed")
}
