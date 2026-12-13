package kglib

import (
	"fmt"
	"log"
	"math/rand"
	"sync"
	"time"

	"github.com/coder/hnsw"
)

// vectorPopulation is one HNSW graph over one kind of vector.
//
// nodeCount is how many vectors the graph holds. A neighbour search needs it
// as the ceiling for growing k: without it, a search asking for more distinct
// entities than the graph can supply would widen forever.
type vectorPopulation struct {
	graph     *hnsw.Graph[string]
	nodeCount int
}

// newVectorPopulation returns an empty, reproducibly seeded graph.
func newVectorPopulation() *vectorPopulation {
	g := hnsw.NewGraph[string]()
	g.Distance = hnsw.CosineDistance           // smaller = more similar
	g.Rng = rand.New(rand.NewSource(hnswSeed)) //nolint:gosec // reproducibility, not secrecy
	return &vectorPopulation{graph: g}
}

// add inserts nodes and records the new size.
func (p *vectorPopulation) add(nodes []hnsw.Node[string]) {
	if len(nodes) == 0 {
		return
	}
	p.graph.Add(nodes...)
	p.nodeCount += len(nodes)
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
// a stable key (e.id, o.id). Seed plus insertion order together are what make
// an index built twice from the same vectors have the same shape, and a query
// against it return the same results.
//
// hnsw.NewGraph seeds from time.Now().UnixNano(). The index is in-memory and
// lazily rebuilt, so every process gets a different graph shape from identical
// data — and recall genuinely diverged on that: two runs of the same probe
// over the same 221 vectors disagreed about whether a given document was
// reachable at all. An approximate index legitimately misses things; it must
// at least miss the same things every time, for the same reason
// KeywordSearchFiltered carries an id tiebreak.
//
// No unit test pins this. Divergence needs a marginal neighbourhood, and every
// fixture small enough to build in a test returned identical results seeded or
// not — so a test here would pass either way and guarantee nothing. The one
// line stands on the mechanism: a clock-seeded index cannot be reproducible.
//
// The value itself is arbitrary. Only its fixedness matters.
const hnswSeed = 0x6b67 // "kg"

// obsNodeKey namespaces an observation's ID for use as an HNSW node key, so
// an observation vector can never collide with the entity vector of an entity
// that happens to share its ID.
func obsNodeKey(observationID string) string {
	return "obs:" + observationID
}

// vectorIndexCache manages per-project HNSW indices.
// It is embedded in Store and is safe for concurrent use.
type vectorIndexCache struct {
	mu      sync.RWMutex
	indices map[string]*projectIndex // project ID → index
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

// get returns the cached index for projectID, building it if necessary.
// It uses double-checked locking: a fast read-lock path for cache hits and a
// write-lock path (with a second check) to ensure only one goroutine triggers
// the expensive KuzuDB rebuild for any given project.
func (c *vectorIndexCache) get(projectID string, build func() (*projectIndex, error)) (*projectIndex, error) {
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
	idx, err := build()
	if err != nil {
		return nil, err
	}
	c.indices[projectID] = idx
	return idx, nil
}

// buildIndex fetches every embedded vector for projectID from Kuzu — entity
// vectors and observation vectors both — and constructs one HNSW graph per
// population. It is called lazily on the first VectorSearch after a cache miss
// or invalidation.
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
func (s *Store) buildIndex(projectID string) (*projectIndex, error) {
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

	entityVecs := newVectorPopulation()
	obsVecs := newVectorPopulation()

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
