package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/cortexa-llc/mcp/kg/internal/knowledge"
	"github.com/spf13/cobra"
)

var (
	embedScopeName string
	embedReset     bool
	embedModelFlag string
)

var embedCmd = &cobra.Command{
	Use:   "embed",
	Short: "Generate and attach vector embeddings for entities and observations",
	Long: `Backfill vector embeddings for anything in the graph that lacks them.

Indexing does not embed — this command is the only thing that writes vectors,
so a freshly indexed project has none and search is keyword-only until it runs.
It embeds only what is missing, so re-running it after an index is cheap.

An entity's vector is built from its type and name, that name split into words,
and its observation prose. Writing an observation therefore clears its parent's
vector, so "kg add", the MCP write tools and "kg index" all leave work here —
one entity per observation written, not a full rebuild.

The model is never guessed. It comes from --model, else $KNOWLEDGE_EMBED_MODEL,
else "kg config set-embed-model", else the model this graph's existing vectors
were built with; with none of those, this stops and asks rather than choosing a
provider on your behalf. That choice decides where your graph's text is sent:
"text-embedding-3-small" uploads every entity name and observation to OpenAI
under OPENAI_API_KEY, while "ollama:..." keeps them on this machine (set
OLLAMA_HOST if Ollama is not on localhost:11434). A model named in a
repository's .ai/config.json is reported but never used.

Without embeddings, search still ranks by BM25 relevance fused with substring
matching — it is just not semantic.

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
  kg embed --reset              # clear existing vectors, then re-embed
  kg embed --model ollama:bge-m3 --reset   # re-embed with a different model`,
	RunE: func(cmd *cobra.Command, args []string) error {
		// The store opens BEFORE a model is chosen, because the model this
		// graph's existing vectors were built with is one of the inputs to
		// choosing one. See knowledge.ResolveEmbedModelForWrite: there is no
		// default, so that stored value is what keeps an ordinary re-embed
		// working without anyone configuring anything.
		store, projectID, err := openTarget(false, embedScopeName)
		if err != nil {
			return err
		}
		defer store.Close()

		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		return embedMissing(cmd.OutOrStdout(), store, projectID,
			filepath.Join(findProjectRoot(cwd), ".ai"), embedModelFlag, embedReset)
	},
}

// embedMissing resolves a model and embeds everything in the project that
// lacks a vector.
//
// Shared by `kg embed` and `kg index --embed` rather than written twice: the
// two must not be able to disagree about which model they pick, and a second
// copy of the precedence chain is how they would. The caller supplies aiDir
// because only it knows the project root; it is used solely to REPORT a
// repository's suggestion, never as a source (see ResolveEmbedModelForWrite).
//
// Takes a writer rather than the cobra command: `kg index` reaches this from
// indexScopeDB, which is called per scope and holds no command, and wiring it
// to indexCmd instead created an initialisation cycle. A shared helper that
// only needs somewhere to print should ask for somewhere to print.
func embedMissing(out io.Writer, store *knowledge.Store, projectID, aiDir, modelFlag string, reset bool) error {
	// A graph with no stamp yet leaves this "", which is the unconfigured
	// case the resolver refuses rather than guesses at.
	var storedModel string
	if meta, metaErr := store.GetMeta(projectID); metaErr == nil && meta != nil {
		storedModel = meta.EmbedModel
	}

	// An ordinary run with nothing to do needs no model at all, and asking
	// someone to choose a provider before telling them there is nothing to
	// send would be a refusal with no purpose. So the "nothing to embed"
	// check comes first — except under --reset, where everything is about
	// to become unembedded and the count taken here would be meaningless.
	if !reset {
		pendingEntities, pendingObservations, countErr := unembeddedCounts(store, projectID)
		if countErr != nil {
			return countErr
		}
		if pendingEntities == 0 && pendingObservations == 0 {
			fmt.Fprintf(out, "Nothing to embed — every entity and observation in %s already has an embedding.\n", projectID)
			return nil
		}
	}

	choice, err := knowledge.ResolveEmbedModelForWrite(knowledge.EmbedModelRequest{
		Flag:   modelFlag,
		Stored: storedModel,
		AIDir:  aiDir,
	})
	if err != nil {
		return err
	}
	embedder, err := knowledge.NewEmbedderForModel(choice.Model)
	if err != nil {
		return fmt.Errorf("embedding provider for %s (from %s): %w",
			choice.Model, choice.Source, err)
	}

	// --reset is what makes a model change possible: vectors from two
	// models share no coordinate space, so BatchEmbed refuses to mix them,
	// and without this that refusal has no way out. That also makes it the
	// only path that can move a graph from one provider to another, so the
	// move is announced here instead of being left for the reader to spot
	// in the summary line below.
	if reset {
		if notice := knowledge.EmbedModelSwitchNotice(storedModel, choice.Model); notice != "" {
			fmt.Fprintln(out, notice)
		}
		fmt.Fprintf(out, "Clearing existing embeddings in %s...\n", projectID)
		if err := store.ClearEmbeddings(projectID); err != nil {
			return fmt.Errorf("clear embeddings: %w", err)
		}
	}

	// Counted before the run so the summary can say what was done, rather
	// than reporting the zero that is true afterwards. Re-counted here
	// rather than reusing the figures above, because --reset has changed
	// them in between: everything is unembedded now.
	entities, observations, err := unembeddedCounts(store, projectID)
	if err != nil {
		return err
	}
	if entities == 0 && observations == 0 {
		// Reachable only under --reset, on a graph with nothing in it.
		fmt.Fprintf(out, "Nothing to embed — %s holds no entities or observations.\n", projectID)
		return nil
	}

	fmt.Fprintf(out, "Embedding %d entit%s and %d observation%s with %s (from %s)...\n",
		entities, plural(entities, "y", "ies"),
		observations, plural(observations, "", "s"),
		embedder.Model(), choice.Source)

	start := time.Now()
	if err := store.BatchEmbed(context.Background(), projectID, embedder); err != nil {
		return fmt.Errorf("embed: %w", err)
	}
	fmt.Fprintf(out, "✅ Done in %.1fs\n", time.Since(start).Seconds())
	return nil
}

// unembeddedCounts reports how much work an embed run has, as counts rather
// than the slices themselves: the slices are only ever measured here, and
// BatchEmbed re-queries them for itself.
func unembeddedCounts(store *knowledge.Store, projectID string) (entities, observations int, err error) {
	pendingEntities, err := store.GetUnembeddedEntities(projectID)
	if err != nil {
		return 0, 0, fmt.Errorf("count un-embedded entities: %w", err)
	}
	pendingObservations, err := store.GetUnembeddedObservations(projectID)
	if err != nil {
		return 0, 0, fmt.Errorf("count un-embedded observations: %w", err)
	}
	return len(pendingEntities), len(pendingObservations), nil
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func init() {
	// Same reason as indexCmd: the refusal to guess a provider is the whole
	// point of the message, and cobra's usage dump buries it.
	embedCmd.SilenceUsage = true
	embedCmd.Flags().StringVar(&embedScopeName, "scope", "", "Scope to embed (default: default scope)")
	embedCmd.Flags().BoolVar(&embedReset, "reset", false,
		"Clear existing embeddings first, so a different model can embed the graph from scratch")
	embedCmd.Flags().StringVar(&embedModelFlag, "model", "",
		"Embedding model for this run (overrides $KNOWLEDGE_EMBED_MODEL and `kg config set-embed-model`)")
	registerPersonalFlag(embedCmd)
}
