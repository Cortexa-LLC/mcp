package main

import (
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
)

var rerankCmd = &cobra.Command{
	Use:   "rerank",
	Short: "Report what cross-encoder reranking resolved to",
	Long: `Show whether search results are reranked, and by what.

Reranking needs no configuration. A cross-encoder is used when one is found in
.ai/rerank (this project) or ~/.kg/rerank (every project); a directory holding
an .onnx file and a vocab.txt is enough. Case folding and sequence length are
read from the model's own tokenizer_config.json, or inferred from the
vocabulary when it ships without one.

Every failure mode here is silent in search output — a missing shared library,
a vocabulary from a different model, a sequence length longer than the model
was trained for — so this command exists to make them visible. It loads the
model, which is the only way to tell a model that is present from one that
works.

Install ONNX Runtime once (brew install onnxruntime). Set KG_RERANK_OFF=1 to
switch reranking off without deleting anything.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		out := cmd.OutOrStdout()

		if rerankDisabled() {
			fmt.Fprintf(out, "Reranking:   off (%s is set)\n", envRerankOff)
			return nil
		}

		src, err := resolveReranker()
		if err != nil {
			return err
		}

		fmt.Fprintf(out, "ONNX Runtime: %s\n", orNone(src.Library, "not found — "+onnxInstallHint))

		switch {
		case src.Explicit != nil:
			fmt.Fprintf(out, "Source:       %s / %s\n", envRerankModel, envRerankVocab)
			fmt.Fprintf(out, "Model:        %s\n", src.Explicit.ModelPath)
			fmt.Fprintf(out, "Vocabulary:   %s\n", src.Explicit.VocabPath)
			fmt.Fprintf(out, "Lowercase:    %t (from %s, default true)\n",
				src.Explicit.Lowercase, envRerankLowercase)
		case src.Files != nil:
			fmt.Fprintf(out, "Source:       discovered in %s\n", src.Files.Dir)
			fmt.Fprintf(out, "Model:        %s\n", src.Files.ModelPath)
			fmt.Fprintf(out, "Vocabulary:   %s\n", src.Files.VocabPath)
			fmt.Fprintf(out, "Lowercase:    %t\n", src.Files.Lowercase)
			fmt.Fprintf(out, "Max seq len:  %d\n", src.Files.MaxSeqLen)
		default:
			fmt.Fprintf(out, "Model:        none found\n")
			fmt.Fprintf(out, "Searched:     %s\n", strings.Join(rerankSearchDirs(), "\n              "))
			fmt.Fprintf(out, "\nDrop an .onnx cross-encoder and its vocab.txt into one of those\n"+
				"directories and search results will be reranked. Nothing else to configure.\n")
			return nil
		}

		// Loading is the whole point: a model file that is present and a model
		// that runs are different things, and only search output distinguishes
		// them otherwise.
		reranker, err := src.load()
		if err != nil {
			fmt.Fprintf(out, "Status:       UNUSABLE — %v\n", err)
			// Not a command failure. The command's job is to report the state,
			// and it reported it.
			return nil
		}
		fmt.Fprintf(out, "Status:       ready (%s)\n", reranker.Model())
		// Asserted rather than called directly: kglib.Reranker deliberately
		// does not require Close, because a reranker reached over HTTP holds
		// nothing to close. Only a session-holding one does, and kglib pins
		// that its Close keeps this name — the assertion itself is invisible
		// to the compiler, so a rename would quietly make every close here a
		// no-op and leak the native session.
		if closer, ok := reranker.(io.Closer); ok {
			_ = closer.Close()
		}
		fmt.Fprintf(out, "Pool:         %s\n", poolDescription())
		return nil
	},
}

// poolDescription renders the candidate-pool setting.
func poolDescription() string {
	if n := rerankPool(); n > 0 {
		return fmt.Sprintf("%d candidates (from %s)", n, envRerankPool)
	}
	return fmt.Sprintf("default (set %s to override)", envRerankPool)
}

// orNone renders an empty string as a fallback message.
func orNone(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}
