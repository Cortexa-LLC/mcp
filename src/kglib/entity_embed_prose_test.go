package kglib

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// Recipe 3: the prose follows the identity line and the identifier words, in
// the order it is given.
func TestEntityEmbedTextIncludesObservationProse(t *testing.T) {
	e := &Entity{Type: "function", Name: "parseConfig"}
	got := entityEmbedText(e, []string{"reads the TOML config", "called once at startup"})
	const want = "function: parseConfig\n" +
		"parse config\n" +
		"reads the TOML config\n" +
		"called once at startup"
	if got != want {
		t.Errorf("entityEmbedText =\n%q\nwant\n%q", got, want)
	}
}

// Blank observations must not punctuate the text. An empty line is a different
// vector for no added meaning, and the graph does hold empty-content rows (a
// NULL content column reads back as "").
func TestEntityEmbedTextSkipsBlankObservations(t *testing.T) {
	e := &Entity{Type: "file", Name: "readme"}
	got := entityEmbedText(e, []string{"", "   \n\t ", "actual prose"})
	const want = "file: readme\nactual prose"
	if got != want {
		t.Errorf("entityEmbedText = %q, want %q", got, want)
	}
}

// The identity line is never sacrificed to prose, and the budget is enforced
// before an observation is appended rather than by truncating afterwards.
func TestEntityEmbedTextBudgetsProseBehindTheIdentity(t *testing.T) {
	e := &Entity{Type: "function", Name: "parseConfig"}
	huge := strings.Repeat("x", entityEmbedMaxBytes)

	got := entityEmbedText(e, []string{huge})
	if !strings.HasPrefix(got, "function: parseConfig\nparse config") {
		t.Errorf("identity and words did not survive an oversized observation: %q", truncateRunes(got, 80))
	}
	if strings.Contains(got, "x") {
		t.Error("an observation that could not fit was appended and then truncated mid-text; " +
			"a half-sentence is noise in the vector, so it should be dropped whole")
	}
	if len(got) > entityEmbedMaxBytes {
		t.Errorf("text is %d bytes, over the %d budget", len(got), entityEmbedMaxBytes)
	}

	// Stop at the first observation that does not fit, rather than skipping it
	// and taking a later shorter one: otherwise the text depends on the
	// lengths of its neighbours, and two entities with the same observations in
	// the same order could be embedded from different bytes.
	got = entityEmbedText(e, []string{huge, "short enough to fit"})
	if strings.Contains(got, "short enough to fit") {
		t.Error("skipped past an observation that did not fit to take a later one; " +
			"order must not depend on what happens to fit")
	}
}

// The recipe being right and the recipe being USED are different claims. This
// asserts at the embedder, because the call site is a plain loop and the prose
// has to be fetched for it -- a correct entityEmbedText reached with an empty
// slice would pass every test above.
func TestBatchEmbedSendsObservationProse(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()
	const pid = "proj-prose"

	entity, err := store.CreateEntity("parseHTTPConfig", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	if _, err := store.CreateObservation(entity.ID, "reads the TOML config at startup", pid); err != nil {
		t.Fatalf("CreateObservation: %v", err)
	}

	emb := &capturingEmbedder{dim: embeddingDim}
	if err := store.BatchEmbed(context.Background(), pid, emb); err != nil {
		t.Fatalf("BatchEmbed: %v", err)
	}

	var entityText string
	for _, text := range emb.seen {
		if strings.HasPrefix(text, "function: parseHTTPConfig") {
			entityText = text
			break
		}
	}
	if entityText == "" {
		t.Fatalf("no entity text was embedded; got %q", emb.seen)
	}
	if !strings.Contains(entityText, "reads the TOML config at startup") {
		t.Errorf("entity text carried no observation prose:\n%q", entityText)
	}
}

// observationAt writes an observation with an explicit id and timestamp, which
// CreateObservation cannot do -- it mints a UUID and stamps time.Now(). Both
// are needed to reach the case the ordering exists for: the indexer bulk-loads
// a document's sections with colliding created_at values, so created_at alone
// leaves ties that nothing in the query breaks.
func observationAt(t *testing.T, store *Store, entityID, projectID, id, content string, created time.Time) {
	t.Helper()
	result, err := store.QueryParams(`
		MATCH (e:Entity {pk: $entity_pk})
		CREATE (o:Observation {
			pk: $pk, id: $id, entity_id: $entity_id,
			content: $content, created_at: $created_at
		})
		CREATE (e)-[:HAS_OBSERVATION]->(o)
	`, map[string]any{
		"entity_pk":  PK(projectID, entityID),
		"pk":         PK(projectID, id),
		"id":         id,
		"entity_id":  entityID,
		"content":    content,
		"created_at": created,
	})
	if err != nil {
		t.Fatalf("write observation %s: %v", id, err)
	}
	result.Close()
}

// A vector is reproducible only if the text behind it is, and the ordering has
// to settle ties for that to hold.
//
// The ids here are inserted in an order that disagrees with their sort order,
// so a query that falls back to whatever the storage engine returns produces a
// different sequence than one that breaks the tie on id.
func TestEntityEmbedObservationsOrdersTiesByID(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()
	const pid = "proj-order"

	entity, err := store.CreateEntity("README.md", "file", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}

	// One instant, three sections -- exactly what a bulk-loaded document
	// produces. Inserted c, a, b; id order is a, b, c.
	tie := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	observationAt(t, store, entity.ID, pid, "obs-c", "charlie", tie)
	observationAt(t, store, entity.ID, pid, "obs-a", "alpha", tie)
	observationAt(t, store, entity.ID, pid, "obs-b", "bravo", tie)

	// And one that is strictly newer, to pin that created_at still dominates
	// the tiebreak rather than the other way round.
	observationAt(t, store, entity.ID, pid, "obs-z", "zulu", tie.Add(time.Hour))

	prose, err := store.entityEmbedObservations(pid, []string{entity.ID})
	if err != nil {
		t.Fatalf("entityEmbedObservations: %v", err)
	}
	want := []string{"zulu", "alpha", "bravo", "charlie"}
	if strings.Join(prose[entity.ID], "|") != strings.Join(want, "|") {
		t.Errorf("order = %v, want %v (newest first, ties by id)", prose[entity.ID], want)
	}

	// Stable across reads, which is the property a reproducible vector needs.
	for i := 0; i < 4; i++ {
		again, err := store.entityEmbedObservations(pid, []string{entity.ID})
		if err != nil {
			t.Fatalf("entityEmbedObservations: %v", err)
		}
		if strings.Join(again[entity.ID], "|") != strings.Join(prose[entity.ID], "|") {
			t.Fatalf("order changed between reads:\n%v\n%v", prose[entity.ID], again[entity.ID])
		}
	}
}

// The per-entity cap keeps a pathological entity from being read out of the
// database in full, and must cut the OLDEST, since the newest describe what
// the entity is now.
func TestEntityEmbedObservationsCapsPerEntity(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()
	const pid = "proj-cap"

	entity, err := store.CreateEntity("busy.go", "file", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	base := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	for i := 0; i < entityEmbedMaxObservations+5; i++ {
		observationAt(t, store, entity.ID, pid,
			fmt.Sprintf("obs-%03d", i), fmt.Sprintf("content-%03d", i),
			base.Add(time.Duration(i)*time.Minute))
	}

	prose, err := store.entityEmbedObservations(pid, []string{entity.ID})
	if err != nil {
		t.Fatalf("entityEmbedObservations: %v", err)
	}
	if len(prose[entity.ID]) != entityEmbedMaxObservations {
		t.Fatalf("got %d observations, want the cap of %d",
			len(prose[entity.ID]), entityEmbedMaxObservations)
	}
	// Newest first, so the first one kept is the last one written.
	if prose[entity.ID][0] != fmt.Sprintf("content-%03d", entityEmbedMaxObservations+4) {
		t.Errorf("cap kept the wrong end: first = %q", prose[entity.ID][0])
	}
}

// Prose is attributed to the entity it belongs to. A map keyed by entity id is
// easy to get subtly wrong -- one entity's observations reaching another's
// vector is invisible in any test with a single entity.
func TestEntityEmbedObservationsKeysByEntity(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()
	const pid = "proj-keys"

	a, err := store.CreateEntity("alpha.go", "file", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	b, err := store.CreateEntity("bravo.go", "file", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	if _, err := store.CreateObservation(a.ID, "belongs to alpha", pid); err != nil {
		t.Fatalf("CreateObservation: %v", err)
	}
	if _, err := store.CreateObservation(b.ID, "belongs to bravo", pid); err != nil {
		t.Fatalf("CreateObservation: %v", err)
	}

	prose, err := store.entityEmbedObservations(pid, []string{a.ID, b.ID})
	if err != nil {
		t.Fatalf("entityEmbedObservations: %v", err)
	}
	if len(prose[a.ID]) != 1 || prose[a.ID][0] != "belongs to alpha" {
		t.Errorf("alpha got %v", prose[a.ID])
	}
	if len(prose[b.ID]) != 1 || prose[b.ID][0] != "belongs to bravo" {
		t.Errorf("bravo got %v", prose[b.ID])
	}
}

// Observations belonging to another project must never reach this project's
// vectors. Same project-blindness class as the pk matching elsewhere.
func TestEntityEmbedObservationsIsScopedToTheProject(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	const sharedID = "shared-entity-id"
	if _, err := store.createEntityWithID(sharedID, "parseConfig", "function", "proj1"); err != nil {
		t.Fatalf("createEntityWithID proj1: %v", err)
	}
	if _, err := store.createEntityWithID(sharedID, "parseConfig", "function", "proj2"); err != nil {
		t.Fatalf("createEntityWithID proj2: %v", err)
	}
	if _, err := store.CreateObservation(sharedID, "only in proj2", "proj2"); err != nil {
		t.Fatalf("CreateObservation: %v", err)
	}

	prose, err := store.entityEmbedObservations("proj1", []string{sharedID})
	if err != nil {
		t.Fatalf("entityEmbedObservations: %v", err)
	}
	if len(prose[sharedID]) != 0 {
		t.Errorf("proj1 picked up proj2's prose: %v", prose[sharedID])
	}
}
