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
	indexScopeName string
	indexAll       bool
	indexWipe      bool
)

var indexCmd = &cobra.Command{
	Use:   "index",
	Short: "Index the codebase and populate the knowledge graph with structural data",
	Long: `Index the codebase into one or more knowledge graph scopes.

By default, indexes the default scope (or all scopes if no default is set).
Use --scope to index a specific scope, or --all to index all defined scopes.

Examples:
  kg index                  # Index default scope (or legacy knowledge.db)
  kg index --scope selling  # Index only the selling scope
  kg index --all            # Index all scopes`,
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

	fmt.Printf("✅ Total duration: %.3fs\n", time.Since(start).Seconds())
	return nil
}

func init() {
	rootCmd.AddCommand(indexCmd)
	indexCmd.Flags().StringVar(&indexScopeName, "scope", "", "Index a specific scope")
	indexCmd.Flags().BoolVar(&indexAll, "all", false, "Index all defined scopes")
	indexCmd.Flags().BoolVar(&indexWipe, "wipe", false, "Clear ALL project data (including hand-written knowledge) before indexing")
}
