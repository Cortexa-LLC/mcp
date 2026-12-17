package knowledge

import (
	"strings"
	"testing"
)

// Writing a note used to leave it keyword-only until someone remembered
// `kg embed`, and nothing made them remember. Embedding at write time fixes
// that, but it must not fix it by quietly doing either of the two things the
// deferred design existed to prevent: guessing a model, or uploading a corpus.
//
// embedDecision is where both are decided, so both are pinned here.
func TestEmbedDecision(t *testing.T) {
	tests := []struct {
		name string
		// stored is the model the graph's existing vectors were built with,
		// which is the lowest-precedence real source and the one a configured
		// project actually hits.
		stored      string
		allowHosted bool
		wantModel   string
		wantDefer   string // substring; empty means "must embed"
	}{
		{
			// The case this whole change is for: the user has already chosen a
			// local model, so there is no decision left to re-ask.
			name:        "local model embeds, even under the strict index policy",
			stored:      "ollama:qwen3-embedding:0.6b",
			allowHosted: false,
			wantModel:   "ollama:qwen3-embedding:0.6b",
		},
		{
			// An unprefixed name is local by ProviderFor's default arm, which
			// is what keeps a typo from becoming an upload.
			name:        "unprefixed model is local, so it embeds",
			stored:      "bge-m3",
			allowHosted: false,
			wantModel:   "bge-m3",
		},
		{
			// A single note is two rows: bounded cost, so a hosted provider is
			// allowed to serve it.
			name:        "hosted model embeds when the caller bounds the cost",
			stored:      "text-embedding-3-small",
			allowHosted: true,
			wantModel:   "text-embedding-3-small",
		},
		{
			// A whole corpus is not bounded. This is the one place the old
			// defer-everything rule was right, and it has to stay right.
			name:        "hosted model defers rather than uploading a corpus",
			stored:      "text-embedding-3-small",
			allowHosted: false,
			wantDefer:   "text-embedding-3-small",
		},
		{
			name:        "openai-prefixed model defers for the same reason",
			stored:      "openai:some-future-model",
			allowHosted: false,
			wantDefer:   "hosted provider",
		},
		{
			// Nothing configured anywhere. Must refuse rather than pick, and
			// must say nothing was sent -- the user has not said where their
			// text may go.
			name:        "no model anywhere defers and sends nothing",
			stored:      "",
			allowHosted: true,
			wantDefer:   "no embedding model is configured",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The resolver reads the environment and the user's config, so both
			// are neutralised: this test is about the stored model and the
			// hosted rule, not about precedence, which has its own test.
			writeUserConfig(t, "")
			t.Setenv("KNOWLEDGE_EMBED_MODEL", "")

			choice, deferReason := embedDecision(tt.stored, t.TempDir(), tt.allowHosted)

			if tt.wantDefer != "" {
				if deferReason == "" {
					t.Fatalf("embedded with %q; want a deferral mentioning %q",
						choice.Model, tt.wantDefer)
				}
				if !strings.Contains(deferReason, tt.wantDefer) {
					t.Errorf("defer reason = %q, want it to mention %q", deferReason, tt.wantDefer)
				}
				if choice.Model != "" {
					t.Errorf("choice.Model = %q on a deferral, want empty: a caller that "+
						"ignores the reason must not find a usable model", choice.Model)
				}
				return
			}

			if deferReason != "" {
				t.Fatalf("deferred with %q; want it to embed with %q", deferReason, tt.wantModel)
			}
			if choice.Model != tt.wantModel {
				t.Errorf("choice.Model = %q, want %q", choice.Model, tt.wantModel)
			}
		})
	}
}

// The deferral text is the entire user-facing consequence of deferring: a
// caller that is told "not embedded" and not told what to run will write the
// next note into the same hole. Asserted separately from the policy above
// because a reason without a remedy is the failure mode, not a wording nit.
func TestPendingEmbedNoteNamesTheRemedy(t *testing.T) {
	note := pendingEmbedNote(3, 7, "some reason")

	for _, want := range []string{"kg embed", "3 entities", "7 observations", "some reason"} {
		if !strings.Contains(note, want) {
			t.Errorf("pendingEmbedNote() = %q, want it to contain %q", note, want)
		}
	}
}

// The two counts come from separate node tables and are never combined, so a
// singular row must not be reported as "1 entities".
func TestRowsPhrasePluralisation(t *testing.T) {
	if got, want := rowsPhrase(1, 1), "1 entity and 1 observation"; got != want {
		t.Errorf("rowsPhrase(1, 1) = %q, want %q", got, want)
	}
	if got, want := rowsPhrase(0, 2), "0 entities and 2 observations"; got != want {
		t.Errorf("rowsPhrase(0, 2) = %q, want %q", got, want)
	}
}
