package knowledge

import (
	"context"
	"fmt"
	"time"

	"github.com/cortexa-llc/mcp/kglib"
)

// handWriteResult is what a write tool returns: the record it created, plus
// one line on whether that record is searchable semantically yet.
//
// The second field is the point. A write tool that returns only the row leaves
// its caller unable to tell a note that is fully searchable from one that is
// lexical-only, and those rank differently enough that the difference decides
// whether a later search finds it at all. Omitted when empty, so a write with
// nothing to say about vectors still marshals to just the record.
type handWriteResult struct {
	Written   any    `json:"written"`
	Embedding string `json:"embedding,omitempty"`
}

// Budgets for the two callers below. A hand-write is two rows and finishes in
// milliseconds against a local provider, so a short bound is enough and a
// wedged provider costs the caller nothing.
//
// The index budget used to be 30 minutes, which is a number no client will
// honour: MCP hosts commonly cap a single tool call well under that, so the
// host gives up on `index_project` long before the budget does and the caller
// is left with a tool that never returned rather than a report of what is
// pending. A smaller budget that reports the remainder is strictly better than
// a larger one nobody waits for -- the remainder is `kg embed`'s job either
// way, and pendingEmbedNote names it.
const (
	handWriteEmbedTimeout = 10 * time.Second
	indexEmbedTimeout     = 2 * time.Minute
)

// embedHandWrite fills the vectors a single hand-write left missing.
//
// Hosted providers are allowed here: a note is two rows, so the cost of
// embedding one is bounded and tiny whoever serves it. That bound is what the
// ids are for -- the caller names the rows IT wrote, so the run cannot grow
// into the project's whole backlog under a ten-second deadline.
func embedHandWrite(s *Store, projectID, aiDir string, entityIDs, observationIDs []string) string {
	return fillMissingVectors(s, projectID, aiDir, true, handWriteEmbedTimeout, entityIDs, observationIDs)
}

// embedAfterIndexProject fills the vectors an index_project call left missing.
//
// Hosted providers are NOT allowed here, which is the one place the old
// defer-everything rule was actually right: an index is the whole corpus, so
// against OpenAI it is thousands of paid calls uploading every entity name and
// every line of prose. That is a decision worth making per run rather than per
// `index_project` call an agent makes on its own initiative, and `kg embed`
// or `kg index --embed` is where it gets made.
func embedAfterIndexProject(s *Store, projectID, aiDir string) string {
	// No ids: an index rewrites the whole tree, so the project-wide sweep is
	// the right scope here, and the only caller for which it is.
	return fillMissingVectors(s, projectID, aiDir, false, indexEmbedTimeout, nil, nil)
}

// skippedEmbedNote reports what an index left un-embedded when the caller asked
// for no embedding at all.
//
// This is the state `index_project` used to leave unconditionally, kept
// reachable because the embed step now runs by default and an agent that must
// not touch a provider needs a way to say so -- the MCP equivalent of
// `kg index --no-embed`. Reported rather than silent for the same reason every
// other path here reports: a caller told nothing cannot tell a fully searchable
// graph from a lexical-only one.
func skippedEmbedNote(s *Store, projectID string) string {
	entities, observations, err := unembeddedCounts(s, projectID)
	if err != nil || (entities == 0 && observations == 0) {
		return ""
	}
	return pendingEmbedNote(entities, observations,
		"no_embed was set, so nothing was embedded and nothing was sent anywhere")
}

// fillMissingVectors embeds whatever has no vector, and reports what happened
// in one line.
//
// WHY THIS RUNS AT ALL, rather than leaving a `kg embed` reminder. The rule it
// used to follow -- never embed implicitly, because choosing a model decides
// whether the graph's text leaves the machine -- is sound only while the model
// is UNRESOLVED. Once the user has run `kg config set-embed-model`, that
// decision is already theirs and re-asking it just means every note and every
// index leaves the graph lexical-only until someone remembers a second command.
// Using a model the user already chose is not the same act as choosing one for
// them, and only the second is what the rule was protecting against.
//
// TWO ROWS PER NOTE, NOT ONE. An entity's vector is built from its type and
// name AND its observation prose, so writing an observation CLEARS its
// parent's vector. A hand-write therefore names two rows -- the row it created
// and the parent its prose invalidated -- and BatchEmbedRows covers those and
// nothing else. The project's remaining backlog is `kg embed`'s job: an
// unscoped run under a write-sized deadline does not clear it and does not
// embed the caller's row either, because the deadline fires first.
//
// NO MODEL IS EVER GUESSED. ResolveEmbedModelForWrite errors rather than
// defaulting, because every possible default either ships the graph's text to a
// third party or silently declines to. Here that error is a FALLBACK, not a
// failure: the user has not said where their text may go, so nothing is sent
// and the pending work is reported instead.
//
// EVERY FAILURE IS NON-FATAL. The write or index has already committed.
// Returning an error for a missing vector would cost the caller durable work to
// report a degraded search, so each failure path falls back to precisely the
// state this used to leave unconditionally: written, journalled,
// keyword-searchable, pending `kg embed`.
//
// THE SCOPE IS THE CALLER'S. Naming no rows at all (both id slices nil) means
// the project-wide sweep, which only an index run wants; every other caller
// names what it wrote.
func fillMissingVectors(s *Store, projectID, aiDir string, allowHosted bool, budget time.Duration,
	entityIDs, observationIDs []string) string {
	scoped := entityIDs != nil || observationIDs != nil

	entities, observations, err := scopedUnembeddedCounts(s, projectID, scoped, entityIDs, observationIDs)
	if err != nil {
		// Counting is the cheap part; if it fails, say nothing rather than
		// claim a state that was never read.
		return ""
	}
	if entities == 0 && observations == 0 {
		return ""
	}

	// A graph with no stamp yet leaves this "", which is the unconfigured case
	// the resolver refuses rather than guesses at.
	var storedModel string
	if meta, metaErr := s.GetMeta(projectID); metaErr == nil && meta != nil {
		storedModel = meta.EmbedModel
	}

	choice, deferReason := embedDecision(storedModel, aiDir, allowHosted)
	if deferReason != "" {
		return pendingEmbedNote(entities, observations, deferReason)
	}

	embedder, err := NewEmbedderForModel(choice.Model)
	if err != nil {
		return pendingEmbedNote(entities, observations, fmt.Sprintf(
			"the embedding provider for %s (from %s) is unavailable: %v",
			choice.Model, choice.Source, err))
	}

	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()

	// Both entry points refuse to mix vectors from two models, which is a
	// refusal worth keeping rather than overriding: a row embedded in a second
	// model's coordinate space would rank as noise beside everything else.
	var embedErr error
	if scoped {
		embedErr = s.BatchEmbedRows(ctx, projectID, embedder, entityIDs, observationIDs)
	} else {
		embedErr = s.BatchEmbed(ctx, projectID, embedder)
	}
	if embedErr != nil {
		// Re-read rather than report the figures from before the run. Each
		// batch is written as it returns, so a run that failed or ran out of
		// budget partway may have embedded rows already, and the pre-run counts
		// would report work that is done as still pending. A recount of zero is
		// not used: the run did fail, so claiming nothing is left would be the
		// opposite error.
		pendingEntities, pendingObservations := entities, observations
		if e, o, countErr := scopedUnembeddedCounts(s, projectID, scoped, entityIDs, observationIDs); countErr == nil && (e > 0 || o > 0) {
			pendingEntities, pendingObservations = e, o
		}
		return pendingEmbedNote(pendingEntities, pendingObservations, fmt.Sprintf(
			"embedding with %s failed: %v", choice.Model, embedErr))
	}

	return fmt.Sprintf("Embedded %s with %s, so this is searchable semantically now.",
		rowsPhrase(entities, observations), embedder.Model())
}

// scopedUnembeddedCounts reports the rows this run is answerable for.
//
// The project total is the wrong figure for a scoped run and wrong in the
// direction that misleads: it would tell a caller whose note was embedded fine
// that N entities have no embedding, whenever anything ELSE in the graph lacks
// one -- which on a freshly indexed project is everything.
func scopedUnembeddedCounts(s *Store, projectID string, scoped bool,
	entityIDs, observationIDs []string) (entities, observations int, err error) {
	if !scoped {
		return unembeddedCounts(s, projectID)
	}
	return s.CountUnembeddedRows(projectID, entityIDs, observationIDs)
}

// embedDecision answers the only question in this file that has no side
// effects: may these rows be embedded right now, and with what?
//
// Returns either a usable choice and an empty reason, or a zero choice and the
// reason to defer, which is reported to the caller verbatim. Split out from
// fillMissingVectors so the policy can be tested without a store, a provider or
// a network -- the two rules worth pinning are "never guess a model" and "never
// upload a corpus implicitly", and both are decided entirely here.
func embedDecision(storedModel, aiDir string, allowHosted bool) (EmbedModelChoice, string) {
	choice, err := ResolveEmbedModelForWrite(EmbedModelRequest{
		Stored: storedModel,
		AIDir:  aiDir,
	})
	if err != nil {
		return EmbedModelChoice{}, "no embedding model is configured, so nothing was sent anywhere"
	}

	if provider, _ := kglib.ProviderFor(choice.Model); provider.Hosted() && !allowHosted {
		return EmbedModelChoice{}, fmt.Sprintf(
			"%s is a hosted provider, so embedding this many rows would upload every one of them and bill for it; "+
				"run `kg embed` to do that deliberately", choice.Model)
	}

	return choice, ""
}

// pendingEmbedNote states what is NOT searchable semantically, and why.
//
// It names the remedy because the alternative -- a caller that writes a note,
// searches for it, and finds it ranked only lexically -- is the failure this
// whole path exists to prevent, and a reason without a remedy does not prevent
// it.
func pendingEmbedNote(entities, observations int, reason string) string {
	return fmt.Sprintf(
		"Written, but %s have no embedding: %s. "+
			"Semantic search covers only embedded rows until someone runs `kg embed`.",
		rowsPhrase(entities, observations), reason)
}

// rowsPhrase renders the two counts, which are separate node tables and so are
// never combined into one number.
func rowsPhrase(entities, observations int) string {
	return fmt.Sprintf("%d entit%s and %d observation%s",
		entities, pluralY(entities), observations, pluralS(observations))
}

func pluralY(n int) string {
	if n == 1 {
		return "y"
	}
	return "ies"
}

func pluralS(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
