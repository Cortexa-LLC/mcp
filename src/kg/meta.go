package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/cortexa-llc/mcp/kg/internal/knowledge"
	"github.com/spf13/cobra"
)

var metaScopeName string

var metaCmd = &cobra.Command{
	Use:   "meta",
	Short: "Show the provenance stamp of an indexed database",
	Long: `Show the provenance stamp recorded by kg index: which repository and
commit the database was built from, when, with which embedding model
configured, and which entity-embed-text recipe the stored entity vectors were
built from — plus a staleness check against the local HEAD.

By default, shows the default scope. Use --scope to specify a different scope.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		root := findProjectRoot(cwd)
		aiDir := filepath.Join(root, ".ai")
		projectID := projectIDFromCwd(cwd)

		// Determine which scope to use
		scopeName := metaScopeName
		if scopeName == "" {
			defaultScope, err := knowledge.GetDefaultScope(aiDir)
			if err != nil {
				return err
			}
			scopeName = defaultScope
		}

		// Resolve the database path
		var dbPath string
		configs, err := knowledge.ListScopeConfigs(aiDir)
		if err != nil {
			return err
		}

		if len(configs) == 0 || scopeName == "" {
			// Legacy mode
			dbPath = filepath.Join(aiDir, "knowledge.db")
		} else {
			cfg, err := knowledge.LoadScopeConfig(aiDir, scopeName)
			if err != nil {
				return err
			}
			dbPath = filepath.Join(aiDir, cfg.Database)
		}

		store, err := knowledge.OpenStoreReadOnly(dbPath)
		if err != nil {
			return fmt.Errorf("open %s: %w (run `kg index` first to create the database)", dbPath, err)
		}
		defer store.Close()

		meta, err := store.GetMeta(projectID)
		if err != nil {
			return err
		}
		if meta == nil {
			fmt.Println("No provenance stamp found — run `kg index` to record one.")
			return nil
		}

		repo := meta.RepoURL
		if repo == "" {
			repo = "(none)"
		}
		commit := meta.Commit
		if meta.Dirty {
			commit += " (dirty)"
		}
		embedModel := meta.EmbedModel
		if embedModel == "" {
			embedModel = "(not set)"
		}
		// Printed because the recipe is the one piece of embedding provenance
		// that otherwise has no read surface at all: the only other place it
		// surfaces is a log line during an embed run, which a graph in the
		// steady state never produces.
		//
		// The probe is what makes an empty stamp diagnosable rather than just
		// unknown — see embedRecipeDescription, which is also where the probe's
		// failure is decided, so that decision sits in a function a test can
		// reach rather than in this command's wiring.
		hasEntityVectors, probeErr := store.HasEntityEmbeddings(projectID)
		embedRecipe := embedRecipeDescription(meta.EmbedTextVersion, hasEntityVectors, probeErr)

		fmt.Printf("Project:            %s\n", meta.ProjectID)
		fmt.Printf("Database:           %s\n", dbPath)
		fmt.Printf("Repo:               %s\n", repo)
		fmt.Printf("Commit:             %s\n", commit)
		fmt.Printf("Indexed at:         %s\n", meta.IndexedAt.Local().Format("2006-01-02 15:04:05 MST"))
		fmt.Printf("Embed model:        %s\n", embedModel)
		fmt.Printf("Embed text recipe:  %s\n", embedRecipe)
		fmt.Printf("kg version:         %s\n", meta.KGVersion)

		if meta.Commit != "" {
			if n, err := knowledge.GitAheadCount(root, meta.Commit); err != nil {
				fmt.Println("Staleness:          indexed commit not found in local history")
			} else if n == 0 {
				fmt.Println("Staleness:          up to date with local HEAD")
			} else {
				fmt.Printf("Staleness:          local HEAD is %d commit(s) ahead of the indexed commit\n", n)
			}
		}

		return nil
	},
}

func init() {
	rootCmd.AddCommand(metaCmd)
	metaCmd.Flags().StringVar(&metaScopeName, "scope", "", "Show the stamp for a specific scope")
}

// embedRecipeDescription renders the embed-text recipe stamp for `kg meta`.
//
// An empty stamp means two different things, and the difference is the whole
// reason this is a function. A graph with no entity vectors has no recipe to
// report and never did — "(unknown)" is the complete answer. A graph that HAS
// entity vectors and no stamp is a graph embedded before the stamp existed:
// its vectors were built from an older recipe, they will rank below entities
// embedded since for reasons unrelated to relevance, and `kg embed --reset` is
// what fixes it. Printing the same "(unknown)" for both hides the second case
// behind the first.
//
// This is the same inference that was briefly made by writing the legacy
// recipe into KGMeta on the next embed run. Deriving it at read time instead
// is better in three ways: the stamp keeps describing only what was observed,
// the report is immediate rather than arriving one run later (a stored value
// can only be read by the run after the one that wrote it), and a graph that
// is re-embedded in the meantime simply stops reporting instead of carrying a
// stale inference.
//
// checkEmbedTextVersion makes the same inference during an embed run, so this
// is no longer the only place the state is reported. That duplication is
// intentional: the two differ in what they are for. This renders a field of a
// provenance report that is read deliberately, and names the state even when
// there is nothing to act on; the check interrupts a run that is about to
// write vectors, and so stays quiet unless there is something to do about it.
//
// A failed probe is not a reason to fail the command — the stamp alone is
// still worth printing — so it is handled here as "cannot tell" rather than
// propagated.
func embedRecipeDescription(stamp string, hasEntityVectors bool, probeErr error) string {
	if stamp != "" {
		return stamp
	}
	if probeErr != nil || !hasEntityVectors {
		// A probe that could not be answered is not evidence of anything.
		// Recommending a rebuild on it would be advice this command cannot
		// justify, so it falls back to the plain unknown.
		return "(unknown)"
	}
	return "(unknown — entity vectors predate the recipe stamp; " +
		"run `kg embed --reset` to rebuild them under the current recipe)"
}
