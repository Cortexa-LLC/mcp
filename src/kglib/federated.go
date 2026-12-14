package kglib

import (
	"fmt"
	"os"
	"time"
)

// SearchLayer is anything that can answer a federated search: a local Kuzu
// *Store, or (in future phases) a remote hub graph queried over HTTP. Only
// search federates — writes always go to the primary local store — so the
// interface is deliberately this small.
type SearchLayer interface {
	HybridSearch(projectID, query string, queryEmbedding []float32, config SearchConfig) ([]*SearchResult, error)
	Close() error
}

// compile-time check: a local store is a valid federation layer
var _ SearchLayer = (*Store)(nil)

// FederatedStore wraps multiple stores to enable cross-layer queries.
// Each layer is a separate KG database, with priority determining precedence
// when merging results (higher priority wins for duplicate entities).
type FederatedStore struct {
	layers []*layeredStore
}

type layeredStore struct {
	name      string
	store     SearchLayer
	priority  int
	projectID string
}

// LayerConfig describes a database layer for federation
type LayerConfig struct {
	Name     string
	Store    SearchLayer
	Priority int

	// ProjectID optionally overrides the project ID used when querying this
	// layer. Layers written by a different tool (or under a different
	// convention) do not necessarily share the caller's project ID — a
	// user-global personal graph, for example, files everything under
	// "personal" regardless of which project is being searched. Empty means
	// "use the project ID passed to the search call".
	ProjectID string
}

// NewFederatedStore creates a federated store from a list of configured layers.
// Layers should be ordered from lowest to highest priority (primary/read-write last).
func NewFederatedStore(layers []LayerConfig) *FederatedStore {
	fs := &FederatedStore{
		layers: make([]*layeredStore, 0, len(layers)),
	}

	for _, layer := range layers {
		fs.layers = append(fs.layers, &layeredStore{
			name:      layer.Name,
			store:     layer.Store,
			priority:  layer.Priority,
			projectID: layer.ProjectID,
		})
	}

	return fs
}

// Close closes all layer stores
func (fs *FederatedStore) Close() error {
	var firstErr error
	for _, layer := range fs.layers {
		if err := layer.store.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// LayerNames returns the names of the layers this store federates, in priority
// order. For diagnostics and for tests that need to assert which layers were
// actually built — notably that no remote layer was created against a hub the
// user did not trust.
func (fs *FederatedStore) LayerNames() []string {
	names := make([]string, 0, len(fs.layers))
	for _, l := range fs.layers {
		names = append(names, l.name)
	}
	return names
}

// PrimaryStore returns the primary (highest priority) layer's local store for
// write operations, or nil if there are no layers or the primary layer is not
// a local *Store. Remote layers are read-only by design and are never the
// write target, so callers configure a local store as the final layer.
func (fs *FederatedStore) PrimaryStore() *Store {
	if len(fs.layers) == 0 {
		return nil
	}
	store, _ := fs.layers[len(fs.layers)-1].store.(*Store)
	return store
}

// effectiveProjectID is the project ID this layer is queried under: its own
// override when it has one, the caller's otherwise. See LayerConfig.ProjectID.
//
// One definition, because the search loop and the provenance pass must agree:
// probing the personal store under the caller's project ID rather than
// "personal" reports no vectors for a store that is fully embedded, which is
// the per-layer form of the bug the union fixed.
func (l *layeredStore) effectiveProjectID(projectID string) string {
	if l.projectID != "" {
		return l.projectID
	}
	return projectID
}

// isPrimary reports whether a layer is the project's own graph rather than a
// supporting one.
//
// Priorities are relative — personal store 0, remotes 1..R, local layers above
// those, primary highest — so there is no constant to compare against. Layers
// are ordered lowest to highest with the primary last, which is the same
// assumption PrimaryStore makes.
func (fs *FederatedStore) isPrimary(l *layeredStore) bool {
	return len(fs.layers) > 0 && l.name == fs.layers[len(fs.layers)-1].name
}

// HybridSearch searches every layer and fuses their rankings.
//
// Each layer is one leg of a Reciprocal Rank Fusion, so only each layer's ORDER
// is used and their scores never meet. That is the point: a layer may be a
// local database ranking by BM25 fusion, a pre-index database ranking by
// summed CONTAINS scores, or a hub across the network ranking by whatever it
// runs — three different scales that could not meaningfully be added, and the
// previous merge added them. A remote layer's scores reaching this function at
// all was the worst of it, since nothing here could tell which scale had
// arrived.
//
// What this replaces, and what each piece became:
//
//   - Adding same-priority duplicate scores → an entity several layers return
//     now gains a placement from each, which ranks it above a single-layer hit
//     for a principled reason rather than an arithmetic accident.
//   - A flat 0.15 visibility penalty applied here → the rank-space demotion
//     inside the fusion, applied once per placement. The penalty was three
//     times the largest achievable fused score, so it would have sorted every
//     unexported symbol below every exported one whatever it matched.
//   - Higher priority replacing a lower-priority duplicate → unchanged: the
//     higher-priority layer's copy of an entity, with its observations, is
//     still the one returned.
//
// Layer priority still decides only which COPY of a duplicate survives, not
// how layers interleave — which is what it decided before this change too. The
// documented claim that `--with-personal` ranks personal results below project
// ones is therefore still not implemented, here or anywhere: it holds only for
// an entity both stores contain. Making priority affect the ranking would mean
// choosing a priority-to-weight mapping, and there is no measurement behind any
// particular one.
func (fs *FederatedStore) HybridSearch(projectID, query string, queryEmbedding []float32, config SearchConfig) ([]*SearchResult, error) {
	// Only the limit is filled in: replacing the whole config here dropped
	// config.Filter, so a public-only federated search came back unfiltered.
	if config.Limit == 0 {
		config.Limit = DefaultSearchConfig().Limit
	}
	// One clock for the whole federated query. Each layer would otherwise
	// sample its own, and results queried microseconds apart would carry
	// recency scores that differ in their last digits — enough to reorder
	// results that should tie, differently on every run. Still needed: a layer
	// with no full-text index ranks by the summed path, which uses it.
	if config.Now.IsZero() {
		config.Now = time.Now().UTC()
	}

	// The highest-priority copy of each entity seen so far, which is the one
	// whose observations are returned.
	type layerHit struct {
		result   *SearchResult
		priority int
	}
	best := map[string]layerHit{}
	entities := map[string]*Entity{}
	legs := make([]rrfLeg, 0, len(fs.layers))
	var failures []string

	// Which layers may be searched with THIS query vector.
	//
	// One vector reaches every layer below, but each layer is a separate
	// database stamped with its own embedding model, and vectors from two
	// models share no coordinate space. A layer whose stamp disagrees with the
	// model this vector was built in would rank its own vectors against it
	// anyway and return the result as a match — and because each layer is one
	// leg of a rank fusion, an arbitrarily-ordered leg still contributes
	// full-weight placements. Noise, fused with signal, indistinguishable from
	// it afterwards.
	//
	// Normally the caller has already paid for this pass: it needed the same
	// answer to decide which model to build the query vector in, and passes it
	// back through config.Provenance. Recomputing it here instead probed every
	// layer twice per search — and, worse, could choose a different model than
	// the vector was actually built in if a write landed between the two
	// passes, withholding the vector from the layer it was built for.
	//
	// Consulted only when there is a vector to place: a keyword-only search
	// (the whole of KeywordSearchFiltered, and every search in a checkout with
	// no provider configured) must not pay for a probe per layer.
	var prov VectorProvenance
	if len(queryEmbedding) > 0 {
		if config.Provenance != nil && config.Provenance.describes(fs) {
			prov = *config.Provenance
		} else {
			prov = fs.VectorProvenance(projectID)
		}
	}

	for i, layer := range fs.layers {
		// Query this layer, honouring a per-layer project ID override
		layerProjectID := layer.effectiveProjectID(projectID)

		// A disagreeing layer loses its vector leg, not its place in the
		// search: it still contributes keyword matches, which are in no
		// coordinate space and cannot be wrong about one.
		//
		// Only a layer that NAMES a model can disagree, so both names are
		// required to be non-empty before the comparison. An unstamped layer
		// reads as unknown, which is "nothing to contradict" — the same rule
		// checkEmbedModel applies on the write side. Leaning on
		// sameEmbedModel's empty-is-never-equal rule instead inverts this: it
		// answers false for an unknown, and false here means "withhold", so
		// every pre-stamp layer would silently lose its vectors.
		layerEmbedding := queryEmbedding
		if prov.Model != "" && i < len(prov.layers) && prov.layers[i].has &&
			prov.layers[i].model != "" && !sameEmbedModel(prov.layers[i].model, prov.Model) {
			layerEmbedding = nil
			fmt.Fprintf(os.Stderr,
				"Warning: layer %s was embedded with %s but this search's query vector is in %s — "+
					"vectors from two models share no coordinate space, so %s contributes keyword "+
					"matches only. Re-embed it with %s to include it in semantic search\n",
				layer.name, prov.layers[i].model, prov.Model, layer.name, prov.Model)
		}

		results, err := layer.store.HybridSearch(layerProjectID, query, layerEmbedding, config)
		if err != nil {
			// A supporting layer that fails degrades the answer; the primary
			// one failing means the answer is not an answer.
			//
			// Treating both as a warning made a locked, mid-migration or
			// format-incompatible primary database indistinguishable from a
			// project with no knowledge in it — and in MCP stdio mode the
			// warning goes to a stderr the client never reads, so the agent is
			// told, in effect, that the project is empty.
			if fs.isPrimary(layer) {
				return nil, fmt.Errorf("search in primary layer %s: %w", layer.name, err)
			}
			// Supporting layers still degrade rather than fail: a hub being
			// unreachable should not stop local search from answering.
			failures = append(failures, fmt.Sprintf("%s: %v", layer.name, err))
			fmt.Fprintf(os.Stderr, "Warning: search in layer %s failed: %v\n", layer.name, err)
			continue
		}

		ids := make([]string, 0, len(results))
		seen := make(map[string]bool, len(results))
		for _, result := range results {
			if result.Entity == nil {
				continue
			}
			id := result.Entity.ID
			if cur, known := best[id]; !known || layer.priority > cur.priority {
				best[id] = layerHit{result: result, priority: layer.priority}
				entities[id] = result.Entity
			}
			// One placement per layer. A layer that returned an entity twice
			// would otherwise be scored twice at two ranks, outranking
			// genuine cross-layer agreement with a single layer's repetition.
			if seen[id] {
				continue
			}
			seen[id] = true
			ids = append(ids, id)
		}
		legs = append(legs, rrfLeg{name: layer.name, ids: ids})
	}

	merged := fuseRRF(legs, entities)

	// Observations come from the surviving copy, not refetched: this store has
	// no single database to fetch them from, and the per-layer result already
	// carries the ones that layer found.
	for _, result := range merged {
		if hit, ok := best[result.Entity.ID]; ok {
			result.Observations = hit.result.Observations
		}
	}

	// Apply limit
	if len(merged) > config.Limit {
		merged = merged[:config.Limit]
	}

	return merged, nil
}

// KeywordSearch performs keyword search across all layers and merges results
func (fs *FederatedStore) KeywordSearch(projectID, query string, limit int) ([]*SearchResult, error) {
	return fs.KeywordSearchFiltered(projectID, query, limit, SearchFilter{})
}

// KeywordSearchFiltered is KeywordSearch with the filter pushed down to every
// layer, so each one spends its share of the limit on rows the caller wants
// rather than on rows the caller will discard.
func (fs *FederatedStore) KeywordSearchFiltered(projectID, query string, limit int, filter SearchFilter) ([]*SearchResult, error) {
	// DefaultSearchConfig, not a bare Limit: a zero RecencyWeight leaves every
	// local result at exactly the score KeywordSearch assigns, which made local
	// and remote scores incomparable at the merge.
	cfg := DefaultSearchConfig()
	cfg.Limit = limit
	cfg.Filter = filter
	return fs.HybridSearch(projectID, query, nil, cfg)
}

// VectorSearch performs vector search across all layers and merges results
func (fs *FederatedStore) VectorSearch(projectID string, embedding []float32, limit int) ([]*SearchResult, error) {
	return fs.HybridSearch(projectID, "", embedding, SearchConfig{Limit: limit})
}
