package kglib

import (
	"fmt"
	"log"
	"math/rand"
	"sort"
	"sync"
	"time"

	"github.com/coder/hnsw"
)

// vectorPopulation is one searchable set of vectors over one kind of vector,
// answered either approximately through an HNSW graph or exactly by scanning
// every vector.
//
// nodeCount is how many vectors the population holds. A neighbour search needs
// it as the ceiling for growing k: without it, a search asking for more
// distinct entities than the population can supply would widen forever.
//
// nodes is every vector in insertion order, and is populated ONLY in exact mode,
// because only exactSearch reads it.
//
// It was kept in both modes at first, on the stated grounds that an approximate
// population could then produce the exact answer it is being compared against
// without a second pass over Kuzu. Nothing ever did that. Every recall
// measurement here — TestVectorIndexRecallAgainstExact,
// BenchmarkVectorSearchRecall — builds a separate exact population and compares
// the two, which is the second read the field was supposed to avoid, and in the
// approximate mode every live search runs in the slice was written on every
// index build and read by nothing. A field justified by a benefit no caller
// takes is dead weight, and the comment asserting the benefit was simply false.
//
// Keeping the two populations separate is also the honest shape for that
// comparison: measuring an approximate index against an exact one needs two
// indexes, and pretending one can be both hid a Kuzu read rather than removing
// it.
type vectorPopulation struct {
	graph     *hnsw.Graph[string] // nil in exact mode
	nodes     []hnsw.Node[string] // populated in exact mode only
	nodeCount int
}

// newVectorPopulation returns an empty population.
//
// exact selects the search method and nothing else: the two modes hold the same
// vectors and return results in the same shape, so every caller above `search`
// is indifferent to which one it got. An exact population does not build the
// graph at all — there is nothing to approximate with — so it also skips
// the insertion cost the graph charges per vector.
func newVectorPopulation(exact bool) *vectorPopulation {
	if exact {
		return &vectorPopulation{}
	}
	g := hnsw.NewGraph[string]()
	g.Distance = hnsw.CosineDistance           // smaller = more similar
	g.Rng = rand.New(rand.NewSource(hnswSeed)) //nolint:gosec // reproducibility, not secrecy
	return &vectorPopulation{graph: g}
}

// add inserts nodes and records the new size.
//
// Exactly one of the two stores receives them, keyed on the mode this population
// was built for: the graph in approximate mode, the flat slice in exact mode.
// nodeCount is kept either way, since the widening loop in `nearest` needs the
// population size as its ceiling in both modes.
func (p *vectorPopulation) add(nodes []hnsw.Node[string]) {
	if len(nodes) == 0 {
		return
	}
	if p.graph != nil {
		p.graph.Add(nodes...)
	} else {
		p.nodes = append(p.nodes, nodes...)
	}
	p.nodeCount += len(nodes)
}

// search returns the k nodes nearest to query, nearest first, by whichever
// method this population was built for.
//
// The one place the two modes diverge. Everything above it — `nearest`, its
// widening loop, the per-entity collapse, both callers — is written against
// this signature and cannot tell the methods apart, which is what makes the
// mode a property of how a result was COMPUTED rather than of what it means.
func (p *vectorPopulation) search(query []float32, k int) []hnsw.Node[string] {
	if p.graph != nil {
		return p.graph.Search(query, k)
	}
	return p.exactSearch(query, k)
}

// exactSearch scores every vector in the population and returns the k best.
//
// O(n·d) per query against HNSW's O(log n)-ish, which is the whole reason the
// graph exists — but the constant is a dot product over a few hundred floats,
// and the graph is rebuilt from Kuzu once per process. Below some corpus size
// the build alone costs more than every exact query a process will ever run,
// and on this repository's own graph it does; see
// BenchmarkVectorSearchExactVsHNSW.
//
// Two properties the graph cannot offer, and the reasons this exists:
//
//   - It is exact. An approximate search legitimately misses neighbours, so a
//     measurement taken through one cannot separate a ranking change from a
//     recall change in the index underneath it.
//   - It is deterministic. HNSW's connectivity depends on insertion order and
//     its level RNG, and the index is in-memory and rebuilt per process, so two
//     runs over identical vectors return different neighbours. hnswSeed fixes
//     the RNG and buildIndex fixes the order, and together they are still not
//     enough: measured on a bit-identical corpus with the reranker off, nDCG@10
//     for the vector leg ranged 0.052 across six runs while the exact-scan legs
//     were bit-identical.
//
// The sort is total — similarity, then node key — so a truncation at k is
// reproducible even when several vectors tie, which the float32-sourced
// similarities do more often than their width suggests.
//
// It selects the top k with a bounded heap rather than sorting all n, which
// matters because `nearest` calls this again on every widening round when
// observation-collapse under-fills a page.
//
// The first version sorted the whole population, and this comment argued the
// change would be "unmeasurable here" because the cosine scan dominates the
// ordering. The first half of that was wrong and the second half was right:
// measured on BenchmarkVectorSearchExactVsHNSW, one query at k=40 went from
// 3.33ms to 3.09ms at 2,500 vectors and 33.5ms to 30.7ms at 25,000 — about
// 7-8%, small precisely BECAUSE the scan dominates, but not nothing and not
// noise. A
// prediction of "no effect" is worth less than a measurement of a small one,
// and claiming the former without running the latter is the habit this package
// has been correcting all week.
func (p *vectorPopulation) exactSearch(query []float32, k int) []hnsw.Node[string] {
	if k <= 0 || len(p.nodes) == 0 {
		return nil
	}
	if k > len(p.nodes) {
		k = len(p.nodes)
	}

	// A bounded min-heap of the k best so far, not a sort of all n. The scan
	// itself is unavoidable — every vector has to be scored to know it is not in
	// the top k — but ordering all n of them to return k of them is not, and
	// `nearest` re-runs this whole call on every widening round, so the cost was
	// paid repeatedly.
	//
	// The heap's comparator is the INVERSE of the output order, so its root is
	// the worst candidate held and a better one evicts it in O(log k). It must
	// invert the output order exactly, ties included: if the two disagreed about
	// equal similarities, which of two tied vectors got evicted would depend on
	// arrival order, and the total order below would then be a total order over
	// a non-deterministic set — reproducible-looking output over an
	// irreproducible selection, which is the worst of both.
	h := &scoredHeap{keep: k}
	for i := range p.nodes {
		h.offer(scoredNode{
			node: &p.nodes[i],
			sim:  cosineSimilarity32(query, p.nodes[i].Value),
		})
	}

	// Sorting only the survivors: k log k rather than n log n.
	ranked := h.items
	sort.Slice(ranked, func(a, b int) bool {
		if ranked[a].sim != ranked[b].sim {
			return ranked[a].sim > ranked[b].sim
		}
		return ranked[a].node.Key < ranked[b].node.Key
	})

	out := make([]hnsw.Node[string], len(ranked))
	for i := range out {
		out[i] = *ranked[i].node
	}
	return out
}

// scoredNode is one vector and its similarity to the query.
type scoredNode struct {
	node *hnsw.Node[string]
	sim  float64
}

// scoredHeap keeps the best `keep` nodes seen, as a min-heap whose root is the
// WORST of them.
//
// Hand-rolled rather than container/heap: that interface requires Push/Pop on
// `any`, which boxes every candidate and allocates once per offer on the hot
// path of a scan over the whole population. The sift here is twenty lines and
// allocates once for the whole search.
type scoredHeap struct {
	items []scoredNode
	keep  int
}

// worse reports whether a ranks below b in the OUTPUT order — higher similarity
// first, then lower key. The heap orders by this, so items[0] is the first
// candidate to evict, and the ordering matches the final sort exactly.
func (h *scoredHeap) worse(a, b scoredNode) bool {
	if a.sim != b.sim {
		return a.sim < b.sim
	}
	return a.node.Key > b.node.Key
}

// offer admits a candidate if the heap is not yet full, or if it beats the
// worst one held.
func (h *scoredHeap) offer(c scoredNode) {
	if len(h.items) < h.keep {
		h.items = append(h.items, c)
		h.up(len(h.items) - 1)
		return
	}
	// items[0] is the worst held: anything not better than it cannot enter, and
	// anything better replaces it and sifts down. Node keys are unique, so
	// "neither better nor worse" means the same node and the replace would be a
	// no-op either way.
	if h.worse(c, h.items[0]) {
		return
	}
	h.items[0] = c
	h.down(0)
}

func (h *scoredHeap) up(i int) {
	for i > 0 {
		parent := (i - 1) / 2
		if !h.worse(h.items[i], h.items[parent]) {
			return
		}
		h.items[i], h.items[parent] = h.items[parent], h.items[i]
		i = parent
	}
}

func (h *scoredHeap) down(i int) {
	n := len(h.items)
	for {
		smallest, l, r := i, 2*i+1, 2*i+2
		if l < n && h.worse(h.items[l], h.items[smallest]) {
			smallest = l
		}
		if r < n && h.worse(h.items[r], h.items[smallest]) {
			smallest = r
		}
		if smallest == i {
			return
		}
		h.items[i], h.items[smallest] = h.items[smallest], h.items[i]
		i = smallest
	}
}

// projectIndex holds the lazily built vector indices for a single project plus
// a reverse map from node key to the *Entity a hit resolves to, so we can
// reconstruct SearchResult without a second round-trip to Kuzu.
//
// A node key is not an entity ID. There are two kinds of vector:
//
//   - an entity vector, keyed by the entity's own ID
//   - an observation vector, keyed by obsNodeKey(observation ID)
//
// Both resolve to the entity a result is reported against, so several keys can
// map to the same *Entity. Callers must therefore deduplicate by entity ID;
// VectorSearch does.
//
// They live in TWO graphs rather than one, and that separation is load-bearing.
// An entity vector is the embedding of entityEmbedText — an identity line plus
// the name's identifier split into words, so a handful of tokens and tens at
// the outside. An observation vector is the embedding of a markdown section, a
// PDF page or a hand-written note — hundreds. Cosine similarity against a short
// query is not comparable between those populations: a short text sits in a
// compressed, low-information region of the space and scores HIGHER against a
// short query than a long passage that actually answers it. Measured on this
// repository's own graph with qwen3-embedding:0.6b, for the query "wiping
// hand-written knowledge":
//
//	0.5556  the Durability section's prose, which is the correct answer
//	0.7195  the entity name "topic: The Personal Knowledge Store"
//	0.6619  the entity name "topic: The Shared Knowledge Hub"
//
// Those three numbers were measured under entity-embed-text recipe 1, when an
// entity vector was the embedding of "<type>: <name>" and nothing else. Recipe
// 2 appends the split identifier words, which lengthens the text without
// changing its kind — still a name, still orders of magnitude shorter than a
// passage — so the gap between the populations narrows by some unmeasured
// amount but does not close. Treat the figures as the recipe-1 evidence that
// motivated the split, not as the current margin; re-measure before leaning on
// the magnitudes for anything new.
//
// One graph ranked by raw cosine therefore puts three irrelevant names above
// the passage that answers the query, and no similarity floor can separate
// them — any cut that admits 0.72 admits the noise and any cut that rejects it
// also rejects the answer. The populations have to be ranked independently and
// fused by RANK, which is what fuseRRF is for and what the fused search path
// does. Comparing scores across sources whose scales differ is the same defect
// this package removed from layer, scope and hub merging; it was still here,
// inside the index.
//
// Two graphs, not one graph searched twice: HNSW's connectivity is built from
// the vectors in it, so a mixed graph's neighbourhoods are themselves shaped by
// the other population, and a filtered search over it spends its k budget on
// nodes it will discard.
type projectIndex struct {
	entityVecs *vectorPopulation
	obsVecs    *vectorPopulation
	entities   map[string]*Entity // node key → the entity a hit resolves to
	builtAt    time.Time
}

// totalNodes is how many vectors the project has across both populations.
func (idx *projectIndex) totalNodes() int {
	return idx.entityVecs.nodeCount + idx.obsVecs.nodeCount
}

// hnswSeed fixes the level-generation RNG, which is one of the two inputs to
// an index's shape. The other is insertion order: HNSW connectivity depends on
// the sequence vectors arrive in, so a fixed seed alone would not make a
// rebuild reproducible if Kuzu yielded the build rows in a different order
// between processes. buildIndex and addObservationVectors therefore ORDER BY
// a stable key (e.id, o.id).
//
// hnsw.NewGraph seeds from time.Now().UnixNano(). The index is in-memory and
// lazily rebuilt, so every process gets a different graph shape from identical
// data — and recall genuinely diverged on that: two runs of the same probe
// over the same 221 vectors disagreed about whether a given document was
// reachable at all. Fixing the seed narrows that; it does not close it.
//
// IT DOES NOT MAKE A REBUILD REPRODUCIBLE, and this comment claimed it did.
// Measured against the repository's own graph — a bit-identical pinned corpus,
// a verified-deterministic embedder, the reranker off — six runs of the same
// judged query set gave nDCG@10 of 0.268 six times for the lexical-only arms
// and 0.154 0.181 0.190 0.181 0.169 0.138 for the vector arm, a range of 0.052.
// So seed plus insertion order leave something else varying. They are worth
// keeping: they remove two sources of divergence, and a narrower spread is
// better than a wider one. They are simply not a guarantee, and the fix for
// code that needs one is to stop approximating — see
// vectorPopulation.exactSearch and Store.SetExactVectorSearch, which is what
// `kg search-eval --exact-vectors` uses so a measurement is not reporting the
// index's variance as the ranking's.
//
// No unit test pins the seed. Divergence needs a marginal neighbourhood, and
// every fixture small enough to build in a test returned identical results
// seeded or not — so a test here would pass either way and guarantee nothing.
// The determinism that IS testable is the exact path's, and
// TestExactSearchIsDeterministic pins that instead.
//
// The value itself is arbitrary. Only its fixedness matters.
const hnswSeed = 0x6b67 // "kg"

// obsNodeKey namespaces an observation's ID for use as an HNSW node key, so
// an observation vector can never collide with the entity vector of an entity
// that happens to share its ID.
func obsNodeKey(observationID string) string {
	return "obs:" + observationID
}

// vectorIndexCache manages per-project vector indices.
// It is embedded in Store and is safe for concurrent use.
//
// It also owns the exact/approximate mode, rather than Store doing so. The mode
// decides how every population in a cached index was BUILT — an exact one has
// no graph at all — so an index built under one mode and searched under the
// other would answer approximately while the caller believed otherwise. Keeping
// the flag behind the same mutex as the map is what makes that unrepresentable:
// the mode in force and the indices built from it change together, or not at
// all.
type vectorIndexCache struct {
	mu      sync.RWMutex
	indices map[string]*projectIndex // project ID → index
	exact   bool                     // build populations for exhaustive scan
}

func newVectorIndexCache() *vectorIndexCache {
	return &vectorIndexCache{
		indices: make(map[string]*projectIndex),
	}
}

// invalidate marks the index for projectID as stale so it will be rebuilt on
// the next call to VectorSearch.
func (c *vectorIndexCache) invalidate(projectID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.indices, projectID)
}

// setExact changes the search method and discards every index built under the
// old one. A no-op when the mode is unchanged, so repeated configuration does
// not throw away a warm index.
func (c *vectorIndexCache) setExact(on bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.exact == on {
		return
	}
	c.exact = on
	c.indices = make(map[string]*projectIndex)
}

// exactMode reports the current search method.
//
// Never call this from inside a build func passed to get: get holds the write
// lock while it builds, and sync.RWMutex is not reentrant, so the RLock here
// would deadlock. That is precisely why get hands the mode to build as an
// argument instead of letting it ask.
func (c *vectorIndexCache) exactMode() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.exact
}

// get returns the cached index for projectID, building it if necessary.
// It uses double-checked locking: a fast read-lock path for cache hits and a
// write-lock path (with a second check) to ensure only one goroutine triggers
// the expensive KuzuDB rebuild for any given project.
//
// build receives the mode read under the same write lock that will store its
// result, so a concurrent setExact cannot land between the two and leave a
// graph-backed index filed under exact mode.
func (c *vectorIndexCache) get(projectID string, build func(exact bool) (*projectIndex, error)) (*projectIndex, error) {
	// Fast path: allow concurrent reads.
	c.mu.RLock()
	idx, ok := c.indices[projectID]
	c.mu.RUnlock()
	if ok {
		return idx, nil
	}

	// Slow path: acquire write lock and double-check before building.
	c.mu.Lock()
	defer c.mu.Unlock()
	if idx, ok = c.indices[projectID]; ok {
		return idx, nil // another goroutine built it while we waited
	}
	idx, err := build(c.exact)
	if err != nil {
		return nil, err
	}
	c.indices[projectID] = idx
	return idx, nil
}

// buildIndex fetches every embedded vector for projectID from Kuzu — entity
// vectors and observation vectors both — and constructs one population per
// kind. It is called lazily on the first VectorSearch after a cache miss or
// invalidation.
//
// exact comes from the cache, under the lock that will store the result (see
// vectorIndexCache.get), and selects how the populations answer: an HNSW graph
// per population, or an exhaustive scan with no graph built. The Kuzu read is
// identical either way — the same rows, the same stable ORDER BY — so the two
// modes differ only in what is done with the vectors after they are read.
//
// Observation vectors are what make semantic search useful. An entity vector
// is the embedding of entityEmbedText (see BatchEmbed) — the entity's type and
// name, plus that name split into words — so a graph indexing only those can
// match a query against a symbol name and nothing else; the prose — a PDF's
// text, a markdown section's body, a hand-written review finding — lives in
// observations. They were embedded and stored from the
// start, and until this query existed nothing ever read them.
//
// Why they are kept apart rather than indexed together is on projectIndex.
func (s *Store) buildIndex(projectID string, exact bool) (*projectIndex, error) {
	result, err := s.QueryParams(`
		MATCH (e:Entity)
		WHERE e.project_id = $project_id AND e.embedding IS NOT NULL
		RETURN `+s.entityColumns()+`, e.embedding
		ORDER BY e.id
	`, map[string]any{"project_id": projectID})
	if err != nil {
		return nil, fmt.Errorf("query entities for index build: %w", err)
	}
	defer result.Close()

	entityVecs := newVectorPopulation(exact)
	obsVecs := newVectorPopulation(exact)

	entities := make(map[string]*Entity)
	nodes := make([]hnsw.Node[string], 0, 256)
	dropped := 0
	// Counted per row, not derived at the end: rows whose embedding column is
	// missing or empty are skipped before `dropped` is touched, so
	// dropped+len(nodes) would omit them and understate what was actually read.
	read := 0

	for result.HasNext() {
		read++
		tuple, err := result.Next()
		if err != nil {
			return nil, fmt.Errorf("index build next: %w", err)
		}

		row, err := tuple.GetAsSlice()
		if err != nil {
			tuple.Close()
			return nil, fmt.Errorf("index build row: %w", err)
		}
		tuple.Close()

		// Shares entityColumns/entityFromRow with every other entity
		// projection. This query was the one the centralisation missed, so
		// entities reached through the vector path carried no visibility and
		// slipped past --public-only while their keyword-found twins did not.
		entity := entityFromRow(row)

		// The embedding is appended after entityColumns, whose width varies with
		// what the database actually has — so index from the end, not by number.
		rawEmb, ok := row[len(row)-1].([]any)
		if !ok || len(rawEmb) == 0 {
			continue
		}
		emb, ok := embeddingFromRaw(rawEmb)
		if !ok {
			// A component of unhandled type must exclude the whole node: the
			// old behaviour left it at 0, silently distorting every distance
			// this vector participated in. Excluding it is correct but just as
			// invisible from the outside — the entity simply stops appearing
			// in vector results — so the count is reported below.
			dropped++
			continue
		}

		entities[entity.ID] = entity
		nodes = append(nodes, hnsw.MakeNode(entity.ID, emb))
	}

	// Entity nodes are complete; they become the first population before the
	// observation query runs, so the two slices can never be mixed up.
	entityVecs.add(nodes)

	obsNodes := make([]hnsw.Node[string], 0, 256)
	obsRead, obsDropped, err := s.addObservationVectors(projectID, entities, &obsNodes)
	if err != nil {
		return nil, err
	}
	read += obsRead
	dropped += obsDropped
	obsVecs.add(obsNodes)

	if dropped > 0 {
		// Not an error — the index is still usable — but silently reduced
		// recall is exactly the kind of thing nobody discovers from search
		// results, so say it once per build.
		log.Printf("index build (project %s): dropped %d of %d vectors read, whose components had unhandled types",
			projectID, dropped, read)
	}

	return &projectIndex{
		entityVecs: entityVecs,
		obsVecs:    obsVecs,
		entities:   entities,
		builtAt:    time.Now().UTC(),
	}, nil
}

// addObservationVectors loads every embedded observation in the project and
// appends one node per observation to the observation population's node slice,
// keyed by obsNodeKey and resolving to the parent entity. Returns how many rows
// were read and how many were dropped, which the caller folds into its own
// counts for the single build report.
//
// The parent entity is projected alongside, rather than looked up in the
// `entities` map already built: an entity carries a vector only once it has
// been embedded, and GetUnembeddedEntities/BatchEmbed can leave an entity
// un-embedded while its observations are embedded. Resolving through the map
// would silently drop exactly those — and a file entity whose only content is
// its observations is the common case for PDFs and markdown.
func (s *Store) addObservationVectors(
	projectID string,
	entities map[string]*Entity,
	nodes *[]hnsw.Node[string],
) (read, dropped int, err error) {
	result, err := s.QueryParams(`
		MATCH (e:Entity)-[:HAS_OBSERVATION]->(o:Observation)
		WHERE e.project_id = $project_id AND o.embedding IS NOT NULL
		RETURN `+s.entityColumns()+`, o.id, o.embedding
		ORDER BY o.id
	`, map[string]any{"project_id": projectID})
	if err != nil {
		return 0, 0, fmt.Errorf("query observations for index build: %w", err)
	}
	defer result.Close()

	for result.HasNext() {
		read++
		tuple, err := result.Next()
		if err != nil {
			return read, dropped, fmt.Errorf("index build next observation: %w", err)
		}
		row, err := tuple.GetAsSlice()
		if err != nil {
			tuple.Close()
			return read, dropped, fmt.Errorf("index build observation row: %w", err)
		}
		tuple.Close()

		// Two columns are appended after entityColumns, whose width varies with
		// what the database has — so index from the end, not by number.
		obsID, _ := row[len(row)-2].(string)
		if obsID == "" {
			continue
		}
		rawEmb, ok := row[len(row)-1].([]any)
		if !ok || len(rawEmb) == 0 {
			continue
		}
		emb, ok := embeddingFromRaw(rawEmb)
		if !ok {
			dropped++
			continue
		}

		entity := entityFromRow(row[:len(row)-2])
		key := obsNodeKey(obsID)
		entities[key] = entity
		*nodes = append(*nodes, hnsw.MakeNode(key, emb))
	}

	return read, dropped, nil
}

// embeddingFromRaw converts a Kuzu list cell to an embedding vector. go-kuzu
// returns float32 for FLOAT columns today, but a DOUBLE column — or a driver
// change — arrives as float64; both are accepted. Any other component type
// returns ok=false so the caller can drop the vector: zeroing the component,
// which is what a bare type assertion used to do, silently corrupts every
// distance the vector participates in and is invisible in search results.
func embeddingFromRaw(raw []any) ([]float32, bool) {
	emb := make([]float32, len(raw))
	for i, v := range raw {
		switch f := v.(type) {
		case float32:
			emb[i] = f
		case float64:
			emb[i] = float32(f)
		default:
			return nil, false
		}
	}
	return emb, true
}

// SetExactVectorSearch selects how this store answers vector queries: by
// exhaustive scan when on, through the per-project HNSW graph when off (the
// default). Switching discards every index built under the previous mode, so a
// search immediately after pays one rebuild.
//
// It exists because an approximate index is the wrong instrument to measure a
// ranking with. HNSW's answer varies between processes over identical vectors
// (see hnswSeed), so a difference between two search variants measured through
// it cannot be separated from the index's own variance — which is how a
// published "bm25 beats hybrid, 17-4, p=0.007" turned into p=0.078 and then
// p=0.011 on reruns of the same judged set. `kg search-eval --exact-vectors`
// turns this on for exactly that reason.
//
// It is NOT only a test seam. Exhaustive search is also simply better below
// some corpus size: it is exact, it is free of the per-process graph build, and
// the crossover is a property of the graph being searched rather than of this
// code (BenchmarkVectorSearchExactVsHNSW measures it on whatever graph it is
// pointed at). The default stays approximate because the crossover for graphs
// larger than this repository's has not been measured, not because exhaustive
// is a lesser path.
func (s *Store) SetExactVectorSearch(on bool) {
	s.hnswIdx.setExact(on)
}

// ExactVectorSearch reports whether vector queries are answered exhaustively.
// Reports what the NEXT index build will use, which is also what every cached
// index was built with — setExact discards the cache, so the two cannot
// disagree.
func (s *Store) ExactVectorSearch() bool {
	return s.hnswIdx.exactMode()
}
