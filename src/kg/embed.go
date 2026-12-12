package main

import (
	"context"
	"fmt"
	"time"

	"github.com/cortexa-llc/mcp/kg/internal/knowledge"
	"github.com/spf13/cobra"
)

var (
	embedScopeName string
	embedReset     bool
)

var embedCmd = &cobra.Command{
	Use:   "embed",
	Short: "Generate and attach vector embeddings for entities and observations",
	Long: `Backfill vector embeddings for anything in the graph that lacks them.

Indexing does not embed — this command is the only thing that writes vectors,
so a freshly indexed project has none and search is keyword-only until it runs.
It embeds only what is missing, so re-running it after an index is cheap.

Requires OPENAI_API_KEY, or a running Ollama (set OLLAMA_HOST if it is not on
localhost:11434). Without embeddings, search still ranks by BM25 relevance fused
with substring matching — it is just not semantic.

Vectors from two different models share no coordinate space, so similarity
between them is noise. This refuses to mix them; use --reset to clear the
existing vectors and re-embed with a different model.

A model narrower than 1536 dimensions is zero-padded, which preserves cosine
similarity exactly, so local models such as nomic-embed-text (768) or bge-m3
(1024) work as they are.

Examples:
  kg embed                      # default scope
  kg embed --scope selling      # a named scope
  kg embed --personal           # the personal knowledge store
  kg embed --reset              # clear existing vectors, then re-embed`,
	RunE: func(cmd *cobra.Command, args []string) error {
		embedder, err := knowledge.NewEmbedderFromEnv()
		if err != nil {
			return fmt.Errorf("no embedding provider configured: %w\n"+
				"Set OPENAI_API_KEY, or OLLAMA_HOST for a local model", err)
		}

		store, projectID, err := openTarget(false, embedScopeName)
		if err != nil {
			return err
		}
		defer store.Close()

		// --reset is what makes a model change possible: vectors from two
		// models share no coordinate space, so BatchEmbed refuses to mix them,
		// and without this that refusal has no way out.
		if embedReset {
			cmd.Printf("Clearing existing embeddings in %s...\n", projectID)
			if err := store.ClearEmbeddings(projectID); err != nil {
				return fmt.Errorf("clear embeddings: %w", err)
			}
		}

		// Counted before the run so the summary can say what was done, rather
		// than reporting the zero that is true afterwards.
		entities, err := store.GetUnembeddedEntities(projectID)
		if err != nil {
			return fmt.Errorf("count un-embedded entities: %w", err)
		}
		observations, err := store.GetUnembeddedObservations(projectID)
		if err != nil {
			return fmt.Errorf("count un-embedded observations: %w", err)
		}
		if len(entities) == 0 && len(observations) == 0 {
			cmd.Printf("Nothing to embed — every entity and observation in %s already has an embedding.\n", projectID)
			return nil
		}

		cmd.Printf("Embedding %d entit%s and %d observation%s with %s...\n",
			len(entities), plural(len(entities), "y", "ies"),
			len(observations), plural(len(observations), "", "s"),
			embedder.Model())

		start := time.Now()
		if err := store.BatchEmbed(context.Background(), projectID, embedder); err != nil {
			return fmt.Errorf("embed: %w", err)
		}
		cmd.Printf("✅ Done in %.1fs\n", time.Since(start).Seconds())
		return nil
	},
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func init() {
	embedCmd.Flags().StringVar(&embedScopeName, "scope", "", "Scope to embed (default: default scope)")
	embedCmd.Flags().BoolVar(&embedReset, "reset", false,
		"Clear existing embeddings first, so a different model can embed the graph from scratch")
	registerPersonalFlag(embedCmd)
}
