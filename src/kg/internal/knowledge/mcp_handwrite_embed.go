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
// wedged provider costs the caller nothing. An index is the whole corpus, so
// the bound has to be generous enough not to abort real work -- but it is still
// bounded, because an MCP tool call that never returns is the one failure the
// caller cannot do anything about.
const (
	handWriteEmbedTimeout = 10 * time.Second
	indexEmbedTimeout     = 30 * time.Minute
)

// embedHandWrite fills the vectors a single hand-write left missing.
//
// Hosted providers are allowed here: a note is two rows, so the cost of
// embedding one is bounded and tiny whoever serves it.
func embedHandWrite(s *Store, projectID, aiDir string) string {
	return fillMissingVectors(s, projectID, aiDir, true, handWriteEmbedTimeout)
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
	return fillMissingVectors(s, projectID, aiDir, false, indexEmbedTimeout)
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
// parent's vector. BatchEmbed embeds only what is missing, so it covers exactly
// the set a write dirtied -- the new row plus the invalidated parent -- with no
// selection logic here to drift out of step with that rule.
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
func fillMissingVectors(s *Store, projectID, aiDir string, allowHosted bool, budget time.Duration) string {
	entities, observations, err := unembeddedCounts(s, projectID)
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

	// BatchEmbed refuses to mix vectors from two models, which is a refusal
	// worth keeping rather than overriding: a row embedded in a second model's
	// coordinate space would rank as noise beside everything else.
	if err := s.BatchEmbed(ctx, projectID, embedder); err != nil {
		return pendingEmbedNote(entities, observations, fmt.Sprintf(
			"embedding with %s failed: %v", choice.Model, err))
	}

	return fmt.Sprintf("Embedded %s with %s, so this is searchable semantically now.",
		rowsPhrase(entities, observations), embedder.Model())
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
