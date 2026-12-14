package knowledge

// Query-side embedding for semantic search.
//
// Vectors were written into the graph long before anything read them: every
// caller of HybridSearch passed a nil query embedding, which skips VectorSearch
// entirely (see kglib.Store.HybridSearch), so every search in every surface —
// the CLI, the MCP tools, the hub — was keyword substring matching. `kg embed`
// filled a column nothing consulted.
//
// This file is the missing half. SearchEmbedding turns a query string into a
// vector when, and only when, doing so can help:
//
//   - the graph has at least one vector (HasEmbeddings), and
//   - an embedding provider is configured and answers.
//
// Anything else returns nil, which is not an error: nil means keyword-only
// search, the behaviour every caller had before, and degrading to it silently
// is correct. A missing OPENAI_API_KEY is the default state of most checkouts,
// not a fault to report on every query.

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/cortexa-llc/mcp/kglib"
)

// queryEmbedTimeout bounds the provider call. A search is interactive and an
// agent's preflight blocks on it; a hung Ollama host or a stalled HTTPS
// connection must cost a bounded delay and then fall back to keyword, not hang
// the session.
const queryEmbedTimeout = 10 * time.Second

// embedModelSource is the part of a store that query embedding needs: which
// model its stored vectors are in, and whether it holds any. Taking the
// interface rather than *Store lets a federated store answer for its whole
// federation, and lets tests substitute a stub without a Kuzu database.
//
// One method rather than a presence probe and a meta read, because the two
// answers are only ever useful together and their ORDER is load-bearing — a
// stamp over a graph with no vectors describes nothing. Keeping them separate
// here put that ordering in the caller, where a federation got it wrong in
// both directions at once: it read the primary's stamp whatever the layers
// held, and it read the primary's presence as the federation's. See
// kglib.Store.VectorProvenance.
type embedModelSource interface {
	VectorProvenance(projectID string) kglib.VectorProvenance
}

// QueryVector is a query vector together with what was learned about the stored
// vectors while building it.
//
// The provenance travels with the vector because a federated search needs the
// same answer again — to decide which layers may be searched with this vector
// at all — and the two decisions have to come from one reading. See
// kglib.SearchConfig.Provenance.
type QueryVector struct {
	// Vector is the query embedding, or nil for "keyword only".
	Vector []float32

	// Provenance is the stored-vector provenance this vector was built from.
	// Zero when no store was available to probe.
	Provenance kglib.VectorProvenance
}

// Apply attaches this vector's provenance to a search config, so the search
// does not re-probe for an answer the caller already has.
//
// Only attached when a vector was actually built. A nil vector means the
// search is keyword-only and will not consult the provenance at all, and a
// zero provenance from an unprobed store must not be mistaken for a real
// reading of one.
func (qv QueryVector) Apply(config kglib.SearchConfig) kglib.SearchConfig {
	if len(qv.Vector) > 0 {
		provenance := qv.Provenance
		config.Provenance = &provenance
	}
	return config
}

// SearchEmbedding returns a query vector for semantic search, or a zero
// QueryVector to mean "keyword only". It never returns an error: every failure
// mode here is a degradation to the behaviour the caller had before, and a
// search that still works is a better answer than one that fails.
//
// store may be nil (a surface with no handle on the primary database), in which
// case the embedding-presence probe is skipped and the model comes from the
// environment alone.
func SearchEmbedding(store embedModelSource, projectID, query string) QueryVector {
	if query == "" {
		return QueryVector{}
	}

	var provenance kglib.VectorProvenance
	if store != nil {
		provenance = store.VectorProvenance(projectID)
		if !provenance.HasVectors {
			// No vectors to search: VectorSearch over an empty index can only
			// return nothing, so the provider call would be pure cost. A
			// failed probe reports the same way — a search that still works
			// beats one that fails over a diagnostic query.
			return QueryVector{}
		}
	}

	model := resolveEmbedModel(provenance.Model)
	if model == "" {
		// Nothing says which model these vectors are in, so there is no model
		// a query vector could be built in. Returning nil degrades to keyword
		// rather than picking a provider, which would both cost a request and
		// send the query text somewhere nobody chose.
		return QueryVector{}
	}
	embedder, err := newEmbedderForModel(model)
	if err != nil {
		// No provider configured (the usual case: no OPENAI_API_KEY).
		return QueryVector{}
	}

	ctx, cancel := context.WithTimeout(context.Background(), queryEmbedTimeout)
	defer cancel()

	vectors, err := embedder.Embed(ctx, []string{query})
	if err != nil || len(vectors) == 0 {
		return QueryVector{}
	}
	return QueryVector{Vector: vectors[0], Provenance: provenance}
}

// resolveEmbedModel returns the model a query vector must be built with, given
// the model the stored vectors are stamped with ("" when nothing names one):
// the stamp when there is one, then $KNOWLEDGE_EMBED_MODEL, then the user's
// configured model, and "" when nothing names one at all.
//
// The stored model wins deliberately. Cosine distance between vectors from two
// different models is meaningless, and their widths need not even match, so a
// stale KNOWLEDGE_EMBED_MODEL in the shell would quietly turn semantic search
// into noise — ranked and presented exactly like signal. Resolution is its own
// function because that precedence is the part worth asserting directly: from
// the outside, every choice fails the same way when no provider answers.
//
// Below the stamp this is the write path's chain minus its two ends: no
// --model, because a query has no flag to carry one, and no final error,
// because an unresolvable model here degrades to keyword search rather than
// failing — SearchEmbedding returns nil, which is the behaviour every caller
// had before query embedding existed. The stamp sits FIRST here and last
// there, which is not an inconsistency: writing asks what these new vectors
// should be, querying asks what the existing ones already are. See
// ResolveEmbedModelForWrite in embed_model.go.
func resolveEmbedModel(stamped string) string {
	if stamped != "" {
		return stamped
	}
	// Below the stamp, the same sources the write path uses, in the same order
	// — shell first, then the user's standing choice. A repository is not among
	// them here either; see embed_model.go.
	if env := strings.TrimSpace(os.Getenv(embedModelEnv)); env != "" {
		return env
	}
	model, err := UserEmbedModel()
	if err != nil {
		return ""
	}
	return model
}

// newEmbedderForModel builds an embedder for an explicit model name. An empty
// name never reaches it: SearchEmbedding resolves the model first and returns
// when nothing resolved, because there is no default to fall back to — kglib
// refuses an empty model rather than choosing a provider.
//
// Still its own seam rather than resolution and construction in one, because
// the model a database was built with is not necessarily the one the
// environment names — and for a query vector only the former is usable.
//
// A var, not a func, so tests can substitute a provider. Every property worth
// asserting here — that an unembedded graph is never embedded against, that
// the stored model is the one used, that a provider failure degrades to
// keyword — is otherwise observable only as "returned nil", which is also what
// a failed network call returns. With no seam, those tests pass whether the
// logic holds or not.
var newEmbedderForModel = func(model string) (Embedder, error) {
	embedder, err := kglib.NewEmbedder(os.Getenv("OPENAI_API_KEY"), model)
	if err != nil {
		return nil, fmt.Errorf("embedding provider: %w", err)
	}
	return embedder, nil
}

// EmbedSourceFor returns the source whose stored vectors a query must be
// comparable with. A plain store is its own source; a federated store answers
// for its whole federation.
//
// It used to hand back a federation's PRIMARY layer, which was wrong in both
// directions at once. A project indexed but never embedded reported "no
// vectors" for a federation whose personal store or shared scope was fully
// embedded, silently turning semantic search off everywhere; and the primary's
// model was applied to layers stamped with a different one, so a query vector
// from a hosted model was matched against a local model's vectors. The
// federated VectorProvenance reports the union and the highest-priority stamp
// instead, and HybridSearch withholds the vector from layers that disagree
// with it.
//
// Returns nil for anything else (a test double, a search layer this package
// does not own), which SearchEmbedding reads as "no probe available": the
// model then comes from the environment and the presence check is skipped.
// A remote-only federation now answers "no vectors" rather than nil, which is
// the better answer — a remote layer discards the query embedding and builds
// its own from its own graph's stamp, so a vector built here was never used.
func EmbedSourceFor(s KeywordSearcher) embedModelSource {
	switch v := s.(type) {
	case *Store:
		return v
	case *FederatedStore:
		return v
	}
	return nil
}
