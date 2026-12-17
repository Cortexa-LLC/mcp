package knowledge

import (
	"path/filepath"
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

// A scoped write reports ITS OWN rows, not the project's backlog.
//
// The note is the caller's only signal about whether what it just wrote is
// searchable semantically, so counting the whole project tells a caller whose
// note embedded fine that N entities have no embedding -- on a freshly indexed
// graph, every entity in the tree. Deferral is used as the vehicle because it
// reaches the same counts with no provider and no network: the figures are read
// before anything is embedded either way.
func TestFillMissingVectorsCountsOnlyTheNamedRows(t *testing.T) {
	writeUserConfig(t, "")
	t.Setenv("KNOWLEDGE_EMBED_MODEL", "")

	store, err := OpenStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	const projectID = "proj-scoped-note"
	// The backlog an index left behind, which the write did not dirty.
	for _, name := range []string{"backlog_a.go", "backlog_b.go", "backlog_c.go"} {
		if _, err := store.CreateEntity(name, "file", projectID); err != nil {
			t.Fatalf("CreateEntity %s: %v", name, err)
		}
	}

	written, err := store.CreateEntity("written.go", "file", projectID)
	if err != nil {
		t.Fatalf("CreateEntity written: %v", err)
	}
	obs, err := store.CreateObservation(written.ID, "what this write recorded", projectID)
	if err != nil {
		t.Fatalf("CreateObservation: %v", err)
	}

	note := fillMissingVectors(store, projectID, t.TempDir(), true, handWriteEmbedTimeout,
		[]string{obs.EntityID}, []string{obs.ID})

	if !strings.Contains(note, "1 entity and 1 observation") {
		t.Errorf("note = %q, want it to report the write's own two rows (1 entity and 1 observation)", note)
	}
	if strings.Contains(note, "4 entities") {
		t.Errorf("note = %q, want it to leave the project's backlog out: the write is not "+
			"answerable for rows it did not touch", note)
	}
}

// index_project's opt-out still has to say what it skipped.
//
// no_embed suppresses the embed step, and a caller that is told nothing cannot
// tell an indexed-and-embedded graph from an indexed one. Same contract as
// every other deferral here: name the counts and name `kg embed`.
func TestSkippedEmbedNoteReportsThePendingBacklog(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	const projectID = "proj-no-embed"
	if note := skippedEmbedNote(store, projectID); note != "" {
		t.Errorf("skippedEmbedNote on an empty project = %q, want nothing to report", note)
	}

	entity, err := store.CreateEntity("indexed.go", "file", projectID)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	if _, err := store.CreateObservation(entity.ID, "indexed prose", projectID); err != nil {
		t.Fatalf("CreateObservation: %v", err)
	}

	note := skippedEmbedNote(store, projectID)
	for _, want := range []string{"1 entity and 1 observation", "no_embed", "kg embed"} {
		if !strings.Contains(note, want) {
			t.Errorf("skippedEmbedNote() = %q, want it to contain %q", note, want)
		}
	}
}
