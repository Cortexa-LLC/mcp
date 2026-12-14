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

// storedVectorModeler is a search layer that can report the provenance of its
// stored vectors. A remote hub layer deliberately does not implement it: it
// discards the query embedding and builds its own from its own graph's stamp,
// so it has no coordinate space to agree or disagree with.
type storedVectorModeler interface {
	StoredVectorModel(projectID string) (string, bool, error)
}

// compile-time check: a local store can report its own vector provenance.
var _ storedVectorModeler = (*Store)(nil)

// StoredVectorModel reports the model this project's stored vectors were built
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
// An empty model with hasVectors true is a real state, not a failure: vectors
// written before the stamp existed, or by a path that recorded no model. It
// means "unknown", which callers read as "nothing to contradict" rather than as
// a disagreement.
func (s *Store) StoredVectorModel(projectID string) (string, bool, error) {
	has, err := s.HasEmbeddings(projectID)
	if err != nil || !has {
		return "", false, err
	}
	meta, err := s.GetMeta(projectID)
	if err != nil || meta == nil {
		// Vectors with no readable stamp. The vectors are the fact here; the
		// unreadable stamp only means the model is unknown, so the error is
		// not propagated — doing so would turn a graph that search can still
		// use into one it refuses to embed a query for.
		return "", true, nil
	}
	return meta.EmbedModel, true, nil
}

// layerVectors is one layer's stored-vector provenance, as HybridSearch needs
// it: index-aligned with fs.layers so the search loop can consult it without a
// second probe.
type layerVectors struct {
	model string
	has   bool
}

// vectorStamps probes every layer's stored-vector provenance once, and reports
// the model a query vector for this federation must be built in.
//
// queryModel is the stamp of the highest-priority layer that actually holds
// vectors and names a model. Highest priority rather than, say, the most
// common: that layer is the project's own graph in every ordinary federation,
// it contributes the most results, and its copy of a duplicate entity is
// already the one that survives the merge — so making its vectors the ones the
// query is comparable with keeps the two choices consistent.
//
// Layers are read in slice order, which is ascending priority with the primary
// last; PrimaryStore and isPrimary make the same assumption.
//
// A layer that cannot be probed, or that holds no vectors, contributes nothing
// to queryModel but is not an error: the federation's other layers still
// answer. A layer that holds vectors and names no model counts toward
// hasVectors without claiming the query model, so a federation whose layers are
// all unstamped resolves to "" and nothing below is excluded.
func (fs *FederatedStore) vectorStamps(projectID string) (stamps []layerVectors, queryModel string, hasVectors bool) {
	stamps = make([]layerVectors, len(fs.layers))
	for i, layer := range fs.layers {
		source, ok := layer.store.(storedVectorModeler)
		if !ok {
			continue
		}
		layerProjectID := projectID
		if layer.projectID != "" {
			layerProjectID = layer.projectID
		}
		model, has, err := source.StoredVectorModel(layerProjectID)
		if err != nil || !has {
			continue
		}
		stamps[i] = layerVectors{model: model, has: true}
		hasVectors = true
	}
	// Descending priority: the last layer is the primary.
	for i := len(stamps) - 1; i >= 0; i-- {
		if stamps[i].has && stamps[i].model != "" {
			queryModel = stamps[i].model
			break
		}
	}
	return stamps, queryModel, hasVectors
}

// StoredVectorModel reports the model a query vector must be built in for this
// federation, and whether ANY layer holds vectors.
//
// The union is the point. Probing only the primary layer meant that a project
// indexed but never embedded switched semantic search off for every layer that
// was embedded — the personal store, a shared scope — and did so silently, with
// the query falling back to keyword as though no vectors existed anywhere.
func (fs *FederatedStore) StoredVectorModel(projectID string) (string, bool, error) {
	_, queryModel, hasVectors := fs.vectorStamps(projectID)
	return queryModel, hasVectors, nil
}

// sameEmbedModel reports whether two model names denote the same embedder.
//
// Compared as resolved identities, not as strings. Both sides are usually an
// embedder's own Model(), which ProviderFor has already trimmed, but a stamp
// can also have been seeded straight from KNOWLEDGE_EMBED_MODEL by an index
// run, and a prefixed seed ("ollama:nomic-embed-text") compares unequal to the
// identical trimmed model ("nomic-embed-text").
//
// One function rather than the comparison written out at each site: the read
// side and the write side disagreeing about what counts as the same model is
// exactly the kind of divergence that makes a guard refuse a graph it has no
// quarrel with, or wave through one it does.
func sameEmbedModel(a, b string) bool {
	providerA, nameA := ProviderFor(a)
	providerB, nameB := ProviderFor(b)
	return providerA == providerB && nameA == nameB
}
