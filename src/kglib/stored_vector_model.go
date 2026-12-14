package kglib

// Which model are a graph's stored vectors in?
//
// Search asks this before it builds a query vector, because cosine similarity
// between vectors from two different models is not a weak signal, it is no
// signal — the models share no coordinate space. checkEmbedModel refuses to
// mix two models inside one database for that reason. This file answers the
// same question on the read side, where the stakes are the mirror image: a
// query vector in the wrong model produces a ranking that is noise, presented
// identically to signal.
//
// A federation makes the question non-trivial. One query vector is handed to
// every layer (see FederatedStore.HybridSearch), but each layer is a separate
// database with its own KGMeta.EmbedModel, written at its own time by whatever
// model its owner was using. Asking only the primary layer and applying the
// answer to all of them is how a personal store embedded with a local model
// came to be searched with a hosted model's query vector.
//
// The answer is computed ONCE per search and carried forward in
// SearchConfig.Provenance. Two things need it — the caller, to decide which
// model to build a query vector in, and HybridSearch, to decide which layers
// may be searched with it — and the two must agree. Recomputing it in the
// second place paid for every layer's probes twice, and left a window in which
// a concurrent write could make the second pass choose a different model than
// the vector was actually built in, so HybridSearch would withhold the vector
// from the very layer it was built for.

// vectorProvenanceSource is a search layer that can report the provenance of
// its stored vectors. A remote hub layer deliberately does not implement it:
// it discards the query embedding and builds its own from its own graph's
// stamp, so it has no coordinate space to agree or disagree with.
type vectorProvenanceSource interface {
	VectorProvenance(projectID string) VectorProvenance
}

// compile-time check: a local store can report its own vector provenance.
var _ vectorProvenanceSource = (*Store)(nil)

// VectorProvenance is one pass's answer to "which model must a query vector for
// this search be built in, and is there anything to search at all?".
type VectorProvenance struct {
	// Model is the model a query vector must be built in to be comparable with
	// the stored vectors, or "" when nothing names one. An empty Model is
	// "unknown", not "none": vectors written before the stamp existed resolve
	// here, and callers read unknown as "nothing to contradict".
	Model string

	// HasVectors reports whether any vector exists to search. For a federation
	// this is the union across layers, not the primary layer's answer.
	HasVectors bool

	// layers is the per-layer detail, index-aligned with the federation's
	// layers. Nil for a plain store, which has no layers to include or
	// exclude. Unexported: it is meaningful only against the federation it was
	// computed from, and HybridSearch checks that before trusting it.
	layers []layerVectors
}

// layerVectors is one layer's stored-vector provenance.
type layerVectors struct {
	model string
	has   bool
}

// VectorProvenance reports the model this project's stored vectors were built
// with, and whether the project holds any vector at all.
//
// The presence probe runs FIRST and its answer gates the stamp, because a stamp
// over a graph with no vectors describes nothing: `kg index` writes the model
// from the environment before anything has been embedded, and a graph whose
// vectors were later cleared keeps the stamp of vectors that are gone. Reading
// the stamp first would let either of those decide which model a query vector
// is built in — and, in a federation, exclude the layer that actually holds the
// vectors. This is the same ordering checkEmbedModel and recipeToRecord use,
// for the same reason.
//
// Errors are not reported. A failed probe and an unreadable stamp both mean
// "nothing known", which every caller already handles by degrading to keyword
// search; returning an error instead made a graph that search can still use
// into one it refuses to embed a query for.
//
// The `err != nil` below is belt-and-braces and deliberately untested:
// HasEmbeddings returns false alongside every error it reports, so dropping
// the check changes no behaviour today. It stays because the ordering it
// protects — never read the stamp for a graph whose vectors could not be
// confirmed — must survive HasEmbeddings growing a path that answers true and
// errors, and because reading it here is free.
func (s *Store) VectorProvenance(projectID string) VectorProvenance {
	has, err := s.HasEmbeddings(projectID)
	if err != nil || !has {
		return VectorProvenance{}
	}
	meta, err := s.GetMeta(projectID)
	if err != nil || meta == nil {
		// Vectors with no readable stamp. The vectors are the fact here; the
		// unreadable stamp only means the model is unknown.
		return VectorProvenance{HasVectors: true}
	}
	return VectorProvenance{Model: meta.EmbedModel, HasVectors: true}
}

// VectorProvenance probes every layer once and reports the model a query vector
// for this federation must be built in, plus whether ANY layer holds vectors.
//
// The union is the point. Probing only the primary layer meant that a project
// indexed but never embedded switched semantic search off for every layer that
// was embedded — the personal store, a shared scope — and did so silently, with
// the query falling back to keyword as though no vectors existed anywhere.
//
// Model is the stamp of the highest-priority layer that actually holds vectors
// and names a model. Highest priority rather than, say, the most common: that
// layer is the project's own graph in every ordinary federation, it contributes
// the most results, and its copy of a duplicate entity is already the one that
// survives the merge — so making its vectors the ones the query is comparable
// with keeps the two choices consistent.
//
// Layers are read in slice order, which is ascending priority with the primary
// last; PrimaryStore and isPrimary make the same assumption.
//
// A layer that cannot be probed, or that holds no vectors, contributes nothing
// to Model but is not an error: the federation's other layers still answer. A
// layer that holds vectors and names no model counts toward HasVectors without
// claiming the model, so a federation whose layers are all unstamped resolves
// to "" and nothing is excluded below.
func (fs *FederatedStore) VectorProvenance(projectID string) VectorProvenance {
	prov := VectorProvenance{layers: make([]layerVectors, len(fs.layers))}
	for i, layer := range fs.layers {
		source, ok := layer.store.(vectorProvenanceSource)
		if !ok {
			continue
		}
		layerProv := source.VectorProvenance(layer.effectiveProjectID(projectID))
		if !layerProv.HasVectors {
			continue
		}
		prov.layers[i] = layerVectors{model: layerProv.Model, has: true}
		prov.HasVectors = true
	}
	// Descending priority: the last layer is the primary.
	for i := len(prov.layers) - 1; i >= 0; i-- {
		if prov.layers[i].has && prov.layers[i].model != "" {
			prov.Model = prov.layers[i].model
			break
		}
	}
	return prov
}

// describes reports whether this provenance was computed against the given
// federation, and so whether its per-layer detail may be trusted.
//
// A SearchConfig travels by value through code that does not know which store
// will answer, so a provenance computed for a plain store — or for a different
// federation — can reach a federated search. Its layer detail would then be
// read positionally against the wrong layers, excluding whichever ones happened
// to line up. Checking the count makes a mismatch fall back to a fresh pass
// rather than silently mis-attributing stamps.
//
// The count is all it checks, which is deliberately weaker than identity: two
// different federations with the same number of layers would pass. That holds
// only because every caller builds the provenance and runs the search against
// the SAME store, in one expression — `qv := SearchEmbedding(src, ...)` then
// `store.HybridSearch(..., qv.Apply(cfg))`. Carrying a config across stores, or
// stashing one for a later search, breaks the assumption rather than the check,
// and Apply makes that easy to do by accident. A caller that wants to hold a
// config should clear Provenance rather than rely on the length happening to
// differ; tightening this to a federation identity is the fix if one ever does.
func (p VectorProvenance) describes(fs *FederatedStore) bool {
	return len(p.layers) == len(fs.layers)
}

// sameEmbedModel reports whether two model names denote the same embedder.
//
// Compared as resolved identities, not as strings. Both sides are usually an
// embedder's own Model(), which ProviderFor has already trimmed, but a stamp
// can also have been seeded straight from KNOWLEDGE_EMBED_MODEL by an index
// run, and a prefixed seed ("ollama:nomic-embed-text") compares unequal to the
// identical trimmed model ("nomic-embed-text").
//
// An empty name is never the same as anything, including another empty name.
// ProviderFor maps "" to its default provider with an empty name, so without
// this two unknown models would compare EQUAL — and "unknown" is precisely the
// case every caller treats as "nothing to contradict", the opposite of a match.
// Each caller guards the empty case already; stating it here is what keeps the
// next caller from having to know that.
//
// One function rather than the comparison written out at each site: the read
// side and the write side disagreeing about what counts as the same model is
// exactly the kind of divergence that makes a guard refuse a graph it has no
// quarrel with, or wave through one it does.
func sameEmbedModel(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	providerA, nameA := ProviderFor(a)
	providerB, nameB := ProviderFor(b)
	return providerA == providerB && nameA == nameB
}
