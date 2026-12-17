package kglib

import (
	"context"
	"fmt"
	"log"
)

// maxEmbedBatch is how many texts go in one call to Embedder.Embed.
//
// 2048 is OpenAI's documented ceiling on the input array, and exceeding it is
// a hard 400 that embeds nothing at all:
//
//	Invalid 'input': array length must be 2048 or less.
//
// This used to send the whole corpus in one call, so any project with more
// entities than this could not be embedded at all — 2115 entities was enough
// to make `kg embed` a no-op that reported an error and wrote nothing. The
// Ollama embedder sends one text per request and is unaffected either way.
//
// 512 rather than 2048 because the array length is not the constraint that
// binds first. The same endpoint caps a request at 300,000 tokens summed over
// every input, and the indexer sizes its chunks at ~2000 bytes — about 512
// tokens of dense prose, which is what that size was chosen for. 2048 of those
// is roughly 1,050,000 tokens, over the token cap by more than 3x, so a
// 2048-text batch would be rejected for its token count long before it ever
// reached the array ceiling. 512 chunks is ~262,000 tokens, which fits with
// room for prose denser than the estimate. The smaller batch also bounds the
// re-work when one fails, since embedInBatches writes each batch as it returns.
const maxEmbedBatch = 512

// BatchEmbed processes all un-embedded entities and observations in a project.
//
// Three guards stand between an embedder and the graph, because each failure
// they prevent is one that would otherwise surface late, after work has been
// paid for: the embedder's width must fit the column and the model must match
// whatever already embedded this graph — both checked before any text is sent —
// and the returned vectors must line up with the texts that produced them,
// which can only be checked as each batch comes back.
func (s *Store) BatchEmbed(ctx context.Context, projectID string, embedder Embedder) error {
	// Unscoped: every un-embedded row in the project, which is the whole
	// backlog and is what `kg embed` and a full index run are for.
	return s.batchEmbed(ctx, projectID, embedder, false, nil, nil)
}

// BatchEmbedRows embeds only the named entities and observations, skipping any
// that already have a vector. It exists because a hand-write dirties a bounded
// set -- the row written plus the parent its prose invalidated -- and must not
// pay for the whole project's backlog under a write-sized timeout.
//
// Under that timeout the unscoped call is not merely slower, it is wrong: it
// reads every un-embedded row in the project in no particular order, so on a
// graph with a backlog the deadline fires before the first batch returns and
// the row the caller just wrote is the one left without a vector.
//
// Every guard BatchEmbed performs is performed here too, in the same order:
// how many rows a run covers says nothing about whether the embedder's width
// fits the column or whether its model matches the one this graph holds.
func (s *Store) BatchEmbedRows(ctx context.Context, projectID string, embedder Embedder, entityIDs, observationIDs []string) error {
	return s.batchEmbed(ctx, projectID, embedder, true, entityIDs, observationIDs)
}

// batchEmbed is the single implementation behind both entry points.
//
// scoped chooses where the work comes from and nothing else. The guards, the
// recipe stamp and the two embed legs are shared precisely because a bulk path
// that skips a guard the narrow path performs is the defect this file has
// already paid for once (see EmbedTextRecipeState).
func (s *Store) batchEmbed(ctx context.Context, projectID string, embedder Embedder, scoped bool, entityIDs, observationIDs []string) error {
	if err := checkEmbedderDimensions(embedder); err != nil {
		return err
	}
	if err := s.checkEmbedModel(projectID, embedder.Model()); err != nil {
		return err
	}
	// Reported before anything is embedded, because HasEmbeddings has to be
	// read against the graph as it stands rather than as this run leaves it.
	if err := s.checkEmbedTextVersion(projectID); err != nil {
		return err
	}

	// Stamp the model before the FIRST vector of this run reaches the graph,
	// not after the last one. embedInBatches writes each batch as it returns,
	// so a run that fails partway leaves model A's vectors behind; stamping
	// afterwards would leave them with no stamp at all, and checkEmbedModel
	// reads a missing stamp as "nothing to contradict" -- so a retry with a
	// different model would be allowed to embed the remainder into the same
	// graph and then stamp it as model B. That graph mixes two coordinate
	// spaces with no trace of having done so, which is the exact failure the
	// stamp exists to prevent.
	//
	// Stamping first is safe in the other direction: if the run then writes
	// nothing at all, the stamp describes no vectors, and checkEmbedModel
	// already handles that case by consulting HasEmbeddings rather than
	// trusting the stamp alone.
	//
	// What is recorded is the model that actually produced these vectors. The
	// stamp written at index time comes from KNOWLEDGE_EMBED_MODEL in the
	// environment, which is an intention rather than a fact: it is set before
	// anything is embedded and stays whatever it was even if `kg embed` then
	// ran with a different model. Search resolves the query model from this
	// field, so a stamp that does not describe the stored vectors silently
	// produces query vectors from the wrong model — noise, ranked and displayed
	// exactly like signal.
	// Resolved BEFORE anything is written, like checkEmbedTextVersion above:
	// whether this run rebuilds the whole corpus is a fact about the graph as
	// it stands, not as this run leaves it.
	recipeStamp := s.recipeToRecord(projectID)

	stamped := false
	stampModel := func() error {
		if stamped {
			return nil
		}
		if err := s.recordEmbedStamp(projectID, embedder.Model(), recipeStamp); err != nil {
			return fmt.Errorf("record embedding model: %w", err)
		}
		stamped = true
		return nil
	}

	var entities []Entity
	var err error
	if scoped {
		entities, err = s.unembeddedEntitiesByID(projectID, entityIDs)
	} else {
		entities, err = s.GetUnembeddedEntities(projectID)
	}
	if err != nil {
		return fmt.Errorf("get un-embedded entities: %w", err)
	}
	if len(entities) > 0 {
		ids := make([]string, len(entities))
		for i := range entities {
			ids[i] = entities[i].ID
		}
		// One query for the whole run's prose, not one per entity: this is on
		// the path of a first embed over an entire graph.
		prose, err := s.entityEmbedObservations(projectID, ids)
		if err != nil {
			return fmt.Errorf("read observation prose: %w", err)
		}
		texts := make([]string, len(entities))
		for i := range entities {
			texts[i] = entityEmbedText(&entities[i], prose[entities[i].ID])
		}
		if err := s.embedInBatches(ctx, embedder, texts, func(i int, vec []float32) error {
			// Stamp, then write: the order is load-bearing. A failed stamp
			// writes nothing, while a failed write leaves a stamp describing
			// no vectors, which HasEmbeddings makes harmless.
			if err := stampModel(); err != nil {
				return err
			}
			// entity.ProjectID equals the projectID being embedded
			// (GetUnembeddedEntities filters on it); passing it keeps
			// SetEmbedding on this project's node and invalidates this
			// project's index.
			return s.SetEmbedding(entities[i].ID, entities[i].ProjectID, vec)
		}); err != nil {
			return fmt.Errorf("embed entities: %w", err)
		}
	}

	var observations []Observation
	if scoped {
		observations, err = s.unembeddedObservationsByID(projectID, observationIDs)
	} else {
		observations, err = s.GetUnembeddedObservations(projectID)
	}
	if err != nil {
		return fmt.Errorf("get un-embedded observations: %w", err)
	}
	if len(observations) > 0 {
		obsTexts := make([]string, len(observations))
		for i, obs := range observations {
			obsTexts[i] = obs.Content
		}
		if err := s.embedInBatches(ctx, embedder, obsTexts, func(i int, vec []float32) error {
			// Stamp before the write, as above: the entity leg may have had
			// nothing to embed, so this can be the first vector of the run.
			if err := stampModel(); err != nil {
				return err
			}
			// projectID is the project BatchEmbed is embedding
			// (GetUnembeddedObservations filtered on it), so it scopes the
			// write to this project's observation rows.
			return s.SetObservationEmbedding(observations[i].ID, projectID, vec)
		}); err != nil {
			return fmt.Errorf("embed observations: %w", err)
		}
	}

	return nil
}

// embedInBatches sends texts in chunks and stores each vector through store.
//
// The index passed to store is the position in the ORIGINAL texts slice, not in
// the chunk, so a caller can use it to index a parallel slice of entities.
func (s *Store) embedInBatches(ctx context.Context, embedder Embedder, texts []string, store func(i int, vec []float32) error) error {
	for start := 0; start < len(texts); start += maxEmbedBatch {
		end := start + maxEmbedBatch
		if end > len(texts) {
			end = len(texts)
		}
		chunk := texts[start:end]

		vectors, err := embedder.Embed(ctx, chunk)
		if err != nil {
			return fmt.Errorf("generate embeddings for items %d-%d: %w", start, end-1, err)
		}
		// Embed talks to an external service (or any third-party Embedder
		// implementation), so the returned slice is untrusted input, not a
		// language-level guarantee. A short response used to be an
		// index-out-of-range panic in the loop below -- a remote party crashing
		// the process. Length is the whole contract here: vectors[i] is only
		// the vector for chunk[i] if the two line up positionally.
		if len(vectors) != len(chunk) {
			return fmt.Errorf("embedder returned %d embeddings for %d texts: "+
				"results are matched by position, so a mismatched count cannot be used",
				len(vectors), len(chunk))
		}

		for i, vec := range vectors {
			if err := store(start+i, vec); err != nil {
				return err
			}
		}
	}
	return nil
}

// checkEmbedModel refuses to add vectors from a different model than the ones
// already stored.
//
// Cosine similarity between vectors from two different models is not a weak
// signal, it is no signal: the two models do not share a coordinate space at
// all. A graph holding both ranks them against each other anyway and presents
// the result identically to a real match, so a half-finished model switch is
// worse than either model alone and leaves no trace of what happened.
func (s *Store) checkEmbedModel(projectID, model string) error {
	meta, err := s.GetMeta(projectID)
	if err != nil || meta == nil || meta.EmbedModel == "" || model == "" {
		// No recorded model, or an embedder that will not name itself: nothing
		// to contradict. A missing stamp is the normal state for a graph whose
		// vectors predate this check.
		return nil
	}
	// Compared as resolved identities, not as strings — see sameEmbedModel for
	// why, and for why the read side shares this one comparison. The case that
	// motivated it is here: a stamp seeded straight from KNOWLEDGE_EMBED_MODEL
	// by an index run on a graph that had no model recorded — exactly the
	// pre-stamp graph described above, vectors and all. A prefixed seed
	// compares unequal to the identical trimmed model, and this would refuse a
	// graph it has no quarrel with, telling the user to `kg embed --reset` away
	// vectors that were never in any danger.
	if sameEmbedModel(meta.EmbedModel, model) {
		return nil
	}

	hasVectors, err := s.HasEmbeddings(projectID)
	if err != nil || !hasVectors {
		// The stamp describes no vectors, so it describes nothing. This is the
		// common case: `kg index` writes the stamp from the environment before
		// anything has been embedded.
		return nil
	}
	return fmt.Errorf(
		"this graph was embedded with %s and you are using %s: vectors from two "+
			"models share no coordinate space, so similarity between them is noise "+
			"that would be ranked like signal. Re-embed everything with one model "+
			"(`kg embed --reset`) or switch back to %s",
		meta.EmbedModel, model, meta.EmbedModel)
}

// checkEmbedTextVersion reports a graph whose entity vectors were built from a
// different entityEmbedText recipe than this binary writes.
//
// It WARNS where checkEmbedModel refuses, and the difference in severity is
// the difference in what goes wrong. Two models' vectors share no coordinate
// space at all, so similarity between them is noise that would be ranked and
// displayed exactly like signal — there is no useful answer to give, so the
// only honest move is to refuse. Two recipes' vectors share one coordinate
// space: the model is the same and every similarity is meaningful. They are
// unevenly informative, which costs ranking quality, not correctness.
//
// Refusing would also be the wrong trade in practice. A recipe bump ships with
// a kg upgrade, so refusing would break `kg embed` for every existing graph
// until its owner re-embedded from scratch — turning a quality regression on
// some entities into a hard stop on all of them.
//
// An empty stamp is reported too, and that took a second look to get right.
// Warning on it directly would fire on every freshly indexed project, which
// has nothing embedded yet and no older recipe to warn about -- so for a while
// this check stayed quiet on it and left the report to `kg meta`. The cost of
// that silence was paid by exactly the graphs the v1->v2 bump affected: a
// graph embedded before the stamp existed got no warning from the command it
// would run, only from one it had no reason to run.
//
// The distinction the check was missing is the one `kg meta` makes: read the
// stamp and the presence of ENTITY vectors together, and "no recipe to
// report" separates cleanly from "a recipe that was never recorded". Entity
// vectors specifically, because the recipe describes entityEmbedText's output
// and nothing else -- a graph holding only observation vectors has no recipe
// to have lost.
//
// Reporting rather than inferring a value and storing it keeps this field
// describing only what was observed, and makes the report immediate -- a
// stored inference could only be acted on by the run after the one that wrote
// it, since this check reads the graph before the run's own stamp.
func (s *Store) checkEmbedTextVersion(projectID string) error {
	state, err := s.EmbedTextRecipeState(projectID)
	if err != nil {
		return fmt.Errorf("read embedding recipe stamp: %w", err)
	}
	if !state.Stale {
		return nil
	}

	if state.Recorded == "" {
		log.Printf(
			"embed (project %s): this graph's entity vectors were built before the text "+
				"recipe was recorded, so they predate recipe %s. Search still works -- "+
				"they are the same model -- but they carry less of each entity's meaning "+
				"than vectors written since and will rank below them for reasons "+
				"unrelated to relevance. Run `kg embed --reset` to rebuild every vector "+
				"under the current recipe.",
			projectID, embedTextVersion)
		return nil
	}

	log.Printf(
		"embed (project %s): this graph's entity vectors were built from text recipe %s "+
			"and this build writes recipe %s. Both use the same model, so search still "+
			"works -- but entities embedded under the older recipe carry less of their "+
			"meaning in their vector and will rank below newer ones for reasons unrelated "+
			"to relevance. Run `kg embed --reset` to rebuild every vector under one recipe.",
		projectID, state.Recorded, embedTextVersion)
	return nil
}

// EmbedTextRecipeState describes how a project's stored entity vectors relate
// to the recipe this build writes.
type EmbedTextRecipeState struct {
	// Recorded is the recipe stamped on the graph, or "" when none is. An
	// empty Recorded with Stale set is the pre-stamp case: vectors built
	// before the stamp existed.
	Recorded string

	// Current is the recipe this build writes.
	Current string

	// Stale reports that the stored entity vectors were built from some recipe
	// other than Current, so they carry less of each entity's meaning than
	// vectors written now and will rank below them for reasons unrelated to
	// relevance. False whenever there is nothing to say: a matching stamp, or a
	// graph with no entity vectors to have built under an older recipe.
	Stale bool
}

// EmbedTextRecipeState answers "were these vectors built by this recipe?" in
// one place.
//
// Exported because two callers need the same answer for different purposes --
// checkEmbedTextVersion warns on it during an embed run, and `kg index
// --embed` refuses on it -- and a second implementation of this reasoning is
// how the two would come to disagree. This change landed in a PR whose own
// worst bug was a bulk path that skipped a guard the single-row path
// performed, so a shared answer is cheaper than the symmetry review it would
// otherwise need.
//
// Entity vectors specifically, throughout: the recipe describes
// entityEmbedText's output and nothing else, so a graph holding only
// observation vectors has no recipe to have lost. A probe that cannot be
// answered reports not-stale -- it is not evidence of anything, and advising a
// full rebuild on an unanswerable question is worse than staying quiet.
func (s *Store) EmbedTextRecipeState(projectID string) (EmbedTextRecipeState, error) {
	state := EmbedTextRecipeState{Current: embedTextVersion}

	meta, err := s.GetMeta(projectID)
	if err != nil {
		return state, err
	}
	if meta == nil {
		return state, nil
	}
	state.Recorded = meta.EmbedTextVersion
	if state.Recorded == embedTextVersion {
		return state, nil
	}

	// Entity vectors with no stamp can only be pre-stamp vectors: the stamp is
	// written before a run's first vector, so "vectors but no stamp" is a state
	// no recipe-aware build can leave behind. With a stamp that disagrees, the
	// same probe answers whether the mismatch describes anything at all -- a
	// recorded recipe over a graph with no entity vectors describes none.
	hasEntityVectors, err := s.HasEntityEmbeddings(projectID)
	if err != nil || !hasEntityVectors {
		return state, nil
	}
	state.Stale = true
	return state, nil
}

// recipeToRecord is the recipe value this run may stamp on the project, or ""
// to leave the recorded recipe alone.
//
// BatchEmbed only ever fills rows whose embedding is NULL, so an ordinary run
// adds vectors beside whatever is already stored and rebuilds none of it.
// Stamping the current recipe there is a false all-clear: checkEmbedTextVersion
// would see a matching stamp and skip its warning from then on, with the whole
// pre-existing corpus still on the old recipe and nothing left to re-trigger
// the report short of --reset. The stamp has to describe the vectors in the
// graph, not the recipe the binary happens to implement.
func (s *Store) recipeToRecord(projectID string) string {
	hasEntityVectors, err := s.HasEntityEmbeddings(projectID)
	if err != nil || hasEntityVectors {
		// Either the probe behind the stamp could not be answered, or this run
		// is adding vectors beside ones it did not build. Both leave the
		// recorded recipe alone: an absent stamp reads as "unknown" and is
		// re-resolved, while a wrong one reads as fact forever.
		return ""
	}
	// Every entity vector in the graph after this run is one this run wrote, so
	// the current recipe describes all of them. This is the --reset path
	// (ClearEmbeddings runs first) and the fresh-graph path.
	return embedTextVersion
}

// recordEmbedStamp stores the model and the text recipe that produced this
// graph's vectors,
// preserving the rest of the provenance stamp.
func (s *Store) recordEmbedStamp(projectID, model, textVersion string) error {
	meta, err := s.GetMeta(projectID)
	if err != nil {
		return err
	}
	if meta == nil {
		meta = &KGMeta{ProjectID: projectID}
	}

	changed := false
	// An embedder that will not name itself leaves the model stamp alone
	// rather than erasing a good one.
	if model != "" && meta.EmbedModel != model {
		meta.EmbedModel = model
		changed = true
	}
	// Checked independently of the model: a recipe change with the model
	// unchanged is the ordinary case for a kg upgrade, and folding the two into
	// one early return meant the recipe went unrecorded in exactly that case —
	// the only case this stamp exists for.
	//
	// An empty textVersion means the caller has nothing to assert about the
	// graph's recipe, which is not the same as asserting it is unknown: see
	// recipeToRecord. Erasing a recorded recipe here would destroy the only
	// evidence that a mismatch exists.
	if textVersion != "" && meta.EmbedTextVersion != textVersion {
		meta.EmbedTextVersion = textVersion
		changed = true
	}
	if !changed {
		return nil
	}
	return s.SetMeta(*meta)
}

// ClearEmbeddings removes every vector in a project, so a different model can
// embed it from scratch.
//
// The counterpart to checkEmbedModel's refusal: without a way to clear, that
// refusal is a dead end for anyone who wants to change model.
func (s *Store) ClearEmbeddings(projectID string) error {
	for _, stmt := range []string{
		`MATCH (e:Entity) WHERE e.project_id = $project_id SET e.embedding = NULL`,
		`MATCH (e:Entity)-[:HAS_OBSERVATION]->(o:Observation)
		 WHERE e.project_id = $project_id SET o.embedding = NULL`,
	} {
		result, err := s.QueryParams(stmt, map[string]any{"project_id": projectID})
		if err != nil {
			return fmt.Errorf("clear embeddings: %w", err)
		}
		result.Close()
	}
	s.hnswIdx.invalidate(projectID)
	return nil
}

// entityEmbedObservations returns the observation prose that goes into each
// entity's embed text, keyed by entity id and already in the order
// entityEmbedText should consume it.
//
// Ordering is the whole reason this does not reuse batchGetObservations. A
// vector is only reproducible if the text behind it is, so "the same entity,
// re-embedded" has to mean the same bytes in the same order; an ORDER BY on
// created_at alone leaves ties, and the indexer bulk-loads a document's
// sections with timestamps that collide. The id is the tiebreak. It is
// arbitrary -- ids are UUIDs, so among same-instant observations the order
// carries no meaning -- but it is stable, which is what the recipe needs.
// batchGetObservations also exists to serve search result pages and applies a
// per-entity limit chosen for display, neither of which should be able to
// change what a vector is built from by being tuned.
//
// Newest first, because an entity's recent observations describe what it is
// now, and the byte budget cuts from the end.
func (s *Store) entityEmbedObservations(projectID string, entityIDs []string) (map[string][]string, error) {
	out := make(map[string][]string, len(entityIDs))
	if len(entityIDs) == 0 {
		return out, nil
	}

	// Chunked because this runs over every un-embedded entity in the project,
	// which on a first run is the whole graph -- a single bound LIST of tens of
	// thousands of ids is a parameter the driver has no reason to handle well.
	for start := 0; start < len(entityIDs); start += entityEmbedIDChunk {
		end := start + entityEmbedIDChunk
		if end > len(entityIDs) {
			end = len(entityIDs)
		}
		// A Cypher LIST parameter has to be []any, not []string.
		ids := make([]any, 0, end-start)
		for _, id := range entityIDs[start:end] {
			if id != "" {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			// go-kuzu cannot bind an empty slice as a LIST.
			continue
		}

		result, err := s.QueryParams(`
			MATCH (e:Entity)-[:HAS_OBSERVATION]->(o:Observation)
			WHERE e.project_id = $project_id AND o.entity_id IN $entity_ids
			RETURN o.entity_id, o.content
			ORDER BY o.entity_id, o.created_at DESC, o.id
		`, map[string]any{"project_id": projectID, "entity_ids": ids})
		if err != nil {
			return nil, fmt.Errorf("query entity embed observations: %w", err)
		}
		for result.HasNext() {
			row, err := result.Next()
			if err != nil {
				result.Close()
				return nil, fmt.Errorf("get next row: %w", err)
			}
			entityID, _ := row.GetValue(0)
			content, _ := row.GetValue(1)
			// stringOrEmpty rather than a bare assertion: a NULL content
			// column would otherwise panic the whole embed run.
			id := stringOrEmpty(entityID)
			if id == "" {
				continue
			}
			if len(out[id]) >= entityEmbedMaxObservations {
				continue
			}
			out[id] = append(out[id], stringOrEmpty(content))
		}
		result.Close()
	}
	return out, nil
}

// InvalidateEntityEmbeddings clears the stored vector of each named entity, so
// that the next embed run rebuilds it from the entity's current text.
//
// This is the mechanism that lets entityEmbedText depend on anything beyond an
// entity's own name and type. GetUnembeddedEntities finds work by looking for
// a NULL embedding and nothing else, so "this entity's text changed" has to be
// expressed as "this entity has no vector"; there is no dirty flag and no
// other signal a later run could read. Without this call a text that changed
// after the vector was built would stay wrong permanently, and nothing in the
// system could detect it or repair it short of re-embedding the whole graph.
//
// Duplicate and empty ids are dropped, so callers may pass a batch's parent
// ids straight through without grouping them first. Matching on pk keeps the
// write inside the given project, exactly as SetEmbedding does: a bare-id
// match would clear the vector of every project's node sharing that id.
//
// Clearing a vector is not free — the next run pays to rebuild it — so this
// deliberately does nothing when a caller names no entities, rather than
// treating an empty batch as "invalidate everything".
func (s *Store) InvalidateEntityEmbeddings(projectID string, entityIDs ...string) error {
	pks := make([]any, 0, len(entityIDs))
	seen := make(map[string]struct{}, len(entityIDs))
	for _, id := range entityIDs {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		pks = append(pks, PK(projectID, id))
	}
	// Not merely an optimisation: go-kuzu cannot bind an empty slice at all
	// ("failed to create LIST value because the slice is empty"), so without
	// this an empty batch is a hard error rather than the no-op it should be.
	// Same family as the time.Time{} binding gotcha -- the driver's parameter
	// conversion has edges that only show up at runtime.
	if len(pks) == 0 {
		return nil
	}

	// A Cypher LIST parameter has to be []any rather than []string -- see
	// batchGetObservations, which binds ids the same way. One statement for the
	// whole batch matters here: the indexer attaches observations in bulk, so
	// a per-entity statement would put thousands of round trips in the middle
	// of an index run.
	result, err := s.QueryParams(`
		MATCH (e:Entity)
		WHERE e.pk IN $pks AND e.embedding IS NOT NULL
		SET e.embedding = NULL
	`, map[string]any{"pks": pks})
	if err != nil {
		return fmt.Errorf("invalidate entity embeddings: %w", err)
	}
	result.Close()

	// The cleared vectors are nodes in the project's HNSW index, so the index
	// now describes entities that no longer have the vectors it holds. Same
	// invalidation SetEmbedding performs, for the same reason.
	if projectID != "" {
		s.hnswIdx.invalidate(projectID)
	}
	return nil
}

// GetUnembeddedEntities returns all entities without embeddings
func (s *Store) GetUnembeddedEntities(projectID string) ([]Entity, error) {
	result, err := s.QueryParams(`
		MATCH (e:Entity)
		WHERE e.project_id = $project_id AND e.embedding IS NULL
		RETURN `+s.entityColumns()+`
	`, map[string]any{"project_id": projectID})
	if err != nil {
		return nil, fmt.Errorf("query un-embedded entities: %w", err)
	}
	defer result.Close()

	var entities []Entity
	for result.HasNext() {
		row, err := result.Next()
		if err != nil {
			return nil, fmt.Errorf("get next row: %w", err)
		}

		id, _ := row.GetValue(0)
		name, _ := row.GetValue(1)
		typ, _ := row.GetValue(2)
		projID, _ := row.GetValue(3)

		// GetValue already swallows its own error into the discarded second
		// return, so these values can be nil; a bare .(string) would panic on the
		// first NULL column instead of yielding an empty string.
		entity := Entity{
			ID:        stringOrEmpty(id),
			Name:      stringOrEmpty(name),
			Type:      stringOrEmpty(typ),
			ProjectID: stringOrEmpty(projID),
		}
		entities = append(entities, entity)
	}

	return entities, nil
}

// GetUnembeddedObservations returns all observations without embeddings
func (s *Store) GetUnembeddedObservations(projectID string) ([]Observation, error) {
	result, err := s.QueryParams(`
		MATCH (e:Entity)-[:HAS_OBSERVATION]->(o:Observation)
		WHERE e.project_id = $project_id AND o.embedding IS NULL
		RETURN o.id, o.entity_id, o.content, o.created_at
	`, map[string]any{"project_id": projectID})
	if err != nil {
		return nil, fmt.Errorf("query un-embedded observations: %w", err)
	}
	defer result.Close()

	var observations []Observation
	for result.HasNext() {
		row, err := result.Next()
		if err != nil {
			return nil, fmt.Errorf("get next row: %w", err)
		}

		id, _ := row.GetValue(0)
		entityID, _ := row.GetValue(1)
		content, _ := row.GetValue(2)

		obs := Observation{
			ID:       stringOrEmpty(id),
			EntityID: stringOrEmpty(entityID),
			Content:  stringOrEmpty(content),
		}
		observations = append(observations, obs)
	}

	return observations, nil
}

// unembeddedEntitiesByID is GetUnembeddedEntities narrowed to a named set.
//
// "Has no vector" is still the condition, not merely "was named": a row that
// acquired a vector between the caller choosing its ids and this query is
// skipped rather than embedded a second time.
func (s *Store) unembeddedEntitiesByID(projectID string, ids []string) ([]Entity, error) {
	bound := idParams(ids)
	if len(bound) == 0 {
		// No query at all. go-kuzu cannot bind an empty slice as a LIST, so an
		// empty set has to be answered here rather than by the database -- and
		// naming no rows is a no-op, exactly as it is in
		// InvalidateEntityEmbeddings, not an error.
		return nil, nil
	}

	result, err := s.QueryParams(`
		MATCH (e:Entity)
		WHERE e.project_id = $project_id AND e.embedding IS NULL AND e.id IN $ids
		RETURN `+s.entityColumns()+`
	`, map[string]any{"project_id": projectID, "ids": bound})
	if err != nil {
		return nil, fmt.Errorf("query un-embedded entities by id: %w", err)
	}
	defer result.Close()

	var entities []Entity
	for result.HasNext() {
		row, err := result.Next()
		if err != nil {
			return nil, fmt.Errorf("get next row: %w", err)
		}

		id, _ := row.GetValue(0)
		name, _ := row.GetValue(1)
		typ, _ := row.GetValue(2)
		projID, _ := row.GetValue(3)

		// stringOrEmpty rather than a bare assertion, as above: GetValue
		// swallows its own error into the discarded second return, so a NULL
		// column would panic the embed run.
		entities = append(entities, Entity{
			ID:        stringOrEmpty(id),
			Name:      stringOrEmpty(name),
			Type:      stringOrEmpty(typ),
			ProjectID: stringOrEmpty(projID),
		})
	}

	return entities, nil
}

// unembeddedObservationsByID is GetUnembeddedObservations narrowed to a named
// set, on the same terms as unembeddedEntitiesByID.
func (s *Store) unembeddedObservationsByID(projectID string, ids []string) ([]Observation, error) {
	bound := idParams(ids)
	if len(bound) == 0 {
		return nil, nil
	}

	result, err := s.QueryParams(`
		MATCH (e:Entity)-[:HAS_OBSERVATION]->(o:Observation)
		WHERE e.project_id = $project_id AND o.embedding IS NULL AND o.id IN $ids
		RETURN o.id, o.entity_id, o.content, o.created_at
	`, map[string]any{"project_id": projectID, "ids": bound})
	if err != nil {
		return nil, fmt.Errorf("query un-embedded observations by id: %w", err)
	}
	defer result.Close()

	var observations []Observation
	for result.HasNext() {
		row, err := result.Next()
		if err != nil {
			return nil, fmt.Errorf("get next row: %w", err)
		}

		id, _ := row.GetValue(0)
		entityID, _ := row.GetValue(1)
		content, _ := row.GetValue(2)

		observations = append(observations, Observation{
			ID:       stringOrEmpty(id),
			EntityID: stringOrEmpty(entityID),
			Content:  stringOrEmpty(content),
		})
	}

	return observations, nil
}

// CountUnembeddedRows reports how many of the NAMED rows still lack a vector.
//
// The scoped counterpart to CountUnembedded, and the figure a scoped run has to
// report: the project total describes a backlog that a BatchEmbedRows call
// never promised to clear, so reporting it would tell the caller their note is
// un-embedded whenever anything else in the graph is.
//
// This reads the rows where CountUnembedded deliberately counts in the
// database. The scope is the difference -- a hand-write names two ids, where
// fetching them costs nothing -- and going through the same getters keeps
// "still un-embedded" defined once per table rather than twice.
func (s *Store) CountUnembeddedRows(projectID string, entityIDs, observationIDs []string) (entities, observations int, err error) {
	ents, err := s.unembeddedEntitiesByID(projectID, entityIDs)
	if err != nil {
		return 0, 0, fmt.Errorf("count un-embedded entities: %w", err)
	}
	obs, err := s.unembeddedObservationsByID(projectID, observationIDs)
	if err != nil {
		return 0, 0, fmt.Errorf("count un-embedded observations: %w", err)
	}
	return len(ents), len(obs), nil
}

// idParams prepares ids for a Cypher LIST parameter, which has to be []any
// rather than []string, dropping empty ids and duplicates so callers may pass a
// write's ids straight through. Mirrors InvalidateEntityEmbeddings, which binds
// a batch of pks the same way and for the same driver reasons.
func idParams(ids []string) []any {
	out := make([]any, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

// SetEmbedding stores an embedding vector for an entity and invalidates the
// in-memory HNSW index for the entity's project so that the next VectorSearch
// call rebuilds the index with the new vector.
//
// The entity is matched by its project-namespaced pk, not by id alone: under
// multi-project-per-DB a bare-id MATCH would set the embedding on every
// project's node sharing that id (and the old project_id lookup returned an
// arbitrary one of them, invalidating the wrong project's HNSW index). projectID
// is required and is the project whose index is invalidated.
func (s *Store) SetEmbedding(entityID, projectID string, embedding []float32) error {
	embedding, err := fitEmbedding(embedding)
	if err != nil {
		return fmt.Errorf("set embedding for entity %s: %w", entityID, err)
	}
	result, err := s.QueryParams(`
		MATCH (e:Entity {pk: $pk})
		SET e.embedding = $embedding
	`, map[string]any{"pk": PK(projectID, entityID), "embedding": embedding})
	if err != nil {
		return fmt.Errorf("set embedding: %w", err)
	}
	defer result.Close()

	// Invalidate the HNSW index so the next VectorSearch rebuilds it.
	if projectID != "" {
		s.hnswIdx.invalidate(projectID)
	}

	return nil
}

// SetObservationEmbedding stores an embedding vector for an observation and
// invalidates the project's in-memory HNSW index, exactly as SetEmbedding
// does: observation vectors are nodes in that index (see buildIndex), so
// without the invalidation a vector written after the first VectorSearch of a
// process would not be searchable until the index happened to be rebuilt for
// some other reason. That was invisible while the index held entity vectors
// only.
//
// Matched by the project-namespaced pk, consistent with SetEmbedding and every
// other write: an observation id is a UUID so a cross-project collision is
// unlikely, but a bare-id match is the same project-blind pattern this change
// removes elsewhere, and there is no reason to leave one write path on it. No
// !hasPK fallback is needed — writes only happen on a read-write open, which
// refuses a pre-pk database outright (see openStoreWithConfig).
func (s *Store) SetObservationEmbedding(observationID, projectID string, embedding []float32) error {
	embedding, err := fitEmbedding(embedding)
	if err != nil {
		return fmt.Errorf("set embedding for observation %s: %w", observationID, err)
	}
	result, err := s.QueryParams(`
		MATCH (o:Observation {pk: $pk})
		SET o.embedding = $embedding
	`, map[string]any{"pk": PK(projectID, observationID), "embedding": embedding})
	if err != nil {
		return fmt.Errorf("set observation embedding: %w", err)
	}
	defer result.Close()

	// Same invalidation as SetEmbedding, for the same reason: this vector is a
	// node in the project's HNSW index.
	if projectID != "" {
		s.hnswIdx.invalidate(projectID)
	}

	return nil
}

// HasEmbeddings reports whether the project has any vector at all — on an
// entity or on an observation.
//
// Callers use it to decide whether to spend an embedding call on the search
// query. Embedding a query is a network round trip to a paid API; doing it
// against a graph that was never embedded buys a vector search over an empty
// index. The two LIMIT 1 probes below are cheap by comparison, and the answer
// is stable for the life of a read-only open.
func (s *Store) HasEmbeddings(projectID string) (bool, error) {
	probes := []string{
		`MATCH (e:Entity)
		 WHERE e.project_id = $project_id AND e.embedding IS NOT NULL
		 RETURN 1 LIMIT 1`,
		`MATCH (e:Entity)-[:HAS_OBSERVATION]->(o:Observation)
		 WHERE e.project_id = $project_id AND o.embedding IS NOT NULL
		 RETURN 1 LIMIT 1`,
	}
	for _, q := range probes {
		result, err := s.QueryParams(q, map[string]any{"project_id": projectID})
		if err != nil {
			return false, fmt.Errorf("probe embeddings: %w", err)
		}
		found := result.HasNext()
		result.Close()
		if found {
			return true, nil
		}
	}
	return false, nil
}

// HasEntityEmbeddings reports whether this project has any ENTITY vector.
//
// Distinct from HasEmbeddings, which also counts observation vectors: the
// recipe stamp describes entityEmbedText's output and nothing else, so a graph
// with observation vectors and no entity vectors has no recipe to preserve.
//
// Exported because the recipe's only read surface needs it. An empty stamp
// means two different things -- a graph with no entity vectors has no recipe to
// report, while a graph that has them has one that was never recorded -- and
// nothing can tell those apart from the stamp alone.
func (s *Store) HasEntityEmbeddings(projectID string) (bool, error) {
	result, err := s.QueryParams(`
		MATCH (e:Entity)
		 WHERE e.project_id = $project_id AND e.embedding IS NOT NULL
		 RETURN 1 LIMIT 1`, map[string]any{"project_id": projectID})
	if err != nil {
		return false, fmt.Errorf("probe entity embeddings: %w", err)
	}
	defer result.Close()
	return result.HasNext(), nil
}
