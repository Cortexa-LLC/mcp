package kglib

import (
	"context"
	"log"
	"strings"
	"testing"
)

func TestIdentifierWords(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"camelCase", "parseConfig", "parse config"},
		{"PascalCase", "BatchEmbed", "batch embed"},
		{"acronym keeps its run and gives up the last letter", "parseHTTPConfig", "parse http config"},
		{"trailing acronym", "readJSON", "read json"},
		{"snake_case", "parse_config_file", "parse config file"},
		{"kebab-case", "parse-config", "parse config"},
		{"dotted path", "src/kglib/search.go", "src kglib search go"},
		{"package qualified", "kglib.Store.BatchEmbed", "kglib store batch embed"},
		{"go method receiver", "(*Store).BatchEmbed", "store batch embed"},
		{"cpp scope", "Store::batchEmbed", "store batch embed"},
		{"digits split from letters", "parseV2Config", "parse v 2 config"},
		// The guard against writing a name twice. "parse" says nothing that
		// "function: parse" has not already said, and repeating it would
		// double its weight in the vector.
		{"single lowercase word adds nothing", "parse", ""},
		{"single word in caps adds nothing", "PARSE", ""},
		{"single capitalised word adds nothing", "Parse", ""},
		{"empty", "", ""},
		{"separators only", "__--..", ""},
		// A leading underscore is a real distinction in several languages, so
		// the bare word is worth adding even though it is one word.
		{"underscore prefix", "_internal", "internal"},
		{"unicode letters are letters", "parseDonnée", "parse donnée"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := identifierWords(c.in); got != c.want {
				t.Errorf("identifierWords(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

// The identity line comes first and is unchanged, because it is what an exact
// identifier query matches and what version 1 of the recipe produced.
func TestEntityEmbedText(t *testing.T) {
	got := entityEmbedText(&Entity{Type: "function", Name: "parseConfig"}, nil)
	const want = "function: parseConfig\nparse config"
	if got != want {
		t.Errorf("entityEmbedText = %q, want %q", got, want)
	}

	// A name that splits into nothing new must not gain a line: a trailing
	// newline or a repeated word is a different vector, for no added meaning.
	if got := entityEmbedText(&Entity{Type: "file", Name: "readme"}, nil); got != "file: readme" {
		t.Errorf("entityEmbedText for a plain name = %q, want %q", got, "file: readme")
	}

	if got := entityEmbedText(nil, nil); got != "" {
		t.Errorf("entityEmbedText(nil, nil) = %q, want empty", got)
	}
}

// The text is bounded, and the bound cuts on a rune boundary.
//
// A name is short by nature, so this is a backstop — but an unbounded text
// reaching a model with a fixed window is truncated inside the model, where
// nothing can report it.
func TestEntityEmbedTextIsBounded(t *testing.T) {
	// Multi-byte runes, so a byte-wise cut would land mid-rune.
	e := &Entity{Type: "topic", Name: strings.Repeat("é", entityEmbedMaxBytes)}
	got := entityEmbedText(e, nil)
	if len(got) > entityEmbedMaxBytes {
		t.Errorf("entityEmbedText is %d bytes, want at most %d", len(got), entityEmbedMaxBytes)
	}
	if strings.ContainsRune(got, '�') {
		t.Error("entityEmbedText cut mid-rune; the model would read a replacement character")
	}
}

// capturingEmbedder records the texts it was asked to embed.
type capturingEmbedder struct {
	dim   int
	model string
	seen  []string
}

func (c *capturingEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	c.seen = append(c.seen, texts...)
	out := make([][]float32, len(texts))
	for i := range out {
		vec := make([]float32, c.dim)
		for j := range vec {
			vec[j] = float32(i+1) * 0.01
		}
		out[i] = vec
	}
	return out, nil
}

func (c *capturingEmbedder) Dimensions() int { return c.dim }
func (c *capturingEmbedder) Model() string {
	if c.model == "" {
		return "capturing"
	}
	return c.model
}

// BatchEmbed must send the enriched text, not the bare identity line.
//
// Asserted at the embedder rather than on entityEmbedText alone: the recipe
// being correct and the recipe being *used* are different claims, and the call
// site is a plain loop that is easy to leave behind.
func TestBatchEmbedSendsTheEnrichedText(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()
	const pid = "proj-enriched"

	if _, err := store.CreateEntity("parseHTTPConfig", "function", pid); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	emb := &capturingEmbedder{dim: embeddingDim}
	if err := store.BatchEmbed(context.Background(), pid, emb); err != nil {
		t.Fatalf("BatchEmbed: %v", err)
	}

	if len(emb.seen) != 1 {
		t.Fatalf("embedder saw %d texts, want 1: %q", len(emb.seen), emb.seen)
	}
	got := emb.seen[0]
	if !strings.Contains(got, "function: parseHTTPConfig") {
		t.Errorf("embed text %q dropped the identity line", got)
	}
	if !strings.Contains(got, "parse http config") {
		t.Errorf("embed text %q carries no split identifier; a natural-language query has "+
			"nothing in it to match", got)
	}
}

// The recipe is stamped even when the model has not changed.
//
// That is the only case this stamp exists for: a recipe bump ships with a kg
// upgrade, with the same model configured. An implementation that returns
// early once the model matches records nothing exactly then.
func TestRecordEmbedStampRecordsTheRecipeWhenTheModelIsUnchanged(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()
	const pid = "proj-stamp"

	if err := store.SetMeta(KGMeta{ProjectID: pid, EmbedModel: "m1", EmbedTextVersion: "1"}); err != nil {
		t.Fatalf("SetMeta: %v", err)
	}
	if err := store.recordEmbedStamp(pid, "m1", "2"); err != nil {
		t.Fatalf("recordEmbedStamp: %v", err)
	}

	meta, err := store.GetMeta(pid)
	if err != nil {
		t.Fatalf("GetMeta: %v", err)
	}
	if meta.EmbedTextVersion != "2" {
		t.Errorf("EmbedTextVersion = %q, want %q — a recipe change with the model unchanged "+
			"is the case the stamp is for", meta.EmbedTextVersion, "2")
	}
	if meta.EmbedModel != "m1" {
		t.Errorf("EmbedModel = %q, want it left alone at %q", meta.EmbedModel, "m1")
	}

	// An embedder that will not name itself must not erase a good model stamp.
	if err := store.recordEmbedStamp(pid, "", "3"); err != nil {
		t.Fatalf("recordEmbedStamp with no model: %v", err)
	}
	meta, err = store.GetMeta(pid)
	if err != nil {
		t.Fatalf("GetMeta: %v", err)
	}
	if meta.EmbedModel != "m1" {
		t.Errorf("EmbedModel = %q; an unnamed embedder erased the stamp", meta.EmbedModel)
	}
	if meta.EmbedTextVersion != "3" {
		t.Errorf("EmbedTextVersion = %q, want %q", meta.EmbedTextVersion, "3")
	}

	// An empty recipe means the caller has nothing to assert about the graph —
	// not that the graph's recipe is unknown. Erasing the recorded recipe here
	// would leave a mismatch that no longer names what the vectors were built
	// from, which is a mismatch nobody can diagnose or report.
	if err := store.recordEmbedStamp(pid, "m1", ""); err != nil {
		t.Fatalf("recordEmbedStamp with no recipe: %v", err)
	}
	meta, err = store.GetMeta(pid)
	if err != nil {
		t.Fatalf("GetMeta: %v", err)
	}
	if meta.EmbedTextVersion != "3" {
		t.Errorf("EmbedTextVersion = %q; an empty recipe erased the stamp, leaving an "+
			"un-diagnosable mismatch", meta.EmbedTextVersion)
	}
}

// A graph written before the recipe column existed must still read.
//
// Read-only opens never run schema DDL, so on such a database the column is
// genuinely absent and selecting it is a binder error. Failing GetMeta there
// would take out every caller that reads provenance — which is what happened
// the last time a column was added without this fallback.
func TestGetMetaSurvivesAMissingRecipeColumn(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()
	const pid = "proj-premigration"

	if err := store.SetMeta(KGMeta{
		ProjectID: pid, EmbedModel: "m1", KGVersion: "1.2.3", EmbedTextVersion: "2",
	}); err != nil {
		t.Fatalf("SetMeta: %v", err)
	}

	// Simulate the pre-migration shape by removing the column.
	r, err := store.Query("ALTER TABLE KGMeta DROP embed_text_version")
	if err != nil {
		t.Fatalf("drop column: %v", err)
	}
	r.Close()

	meta, err := store.GetMeta(pid)
	if err != nil {
		t.Fatalf("GetMeta on a pre-migration database: %v", err)
	}
	if meta == nil {
		t.Fatal("GetMeta returned no stamp; the other columns are still there")
	}
	if meta.EmbedTextVersion != "" {
		t.Errorf("EmbedTextVersion = %q, want empty — the recipe is unknown, not guessed",
			meta.EmbedTextVersion)
	}
	// The point of the fallback is that the REST of the stamp still arrives.
	if meta.EmbedModel != "m1" || meta.KGVersion != "1.2.3" {
		t.Errorf("stamp came back as %+v; the columns that exist must still be read", meta)
	}
}

// isMissingPropertyError must not swallow a binder error about some other
// property, or a genuine query bug would be retried into a second failure that
// cannot explain itself.
func TestIsMissingPropertyErrorIsSpecific(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	_, err := store.Query("MATCH (m:KGMeta) RETURN m.no_such_column")
	if err == nil {
		t.Fatal("expected an error selecting a column that does not exist")
	}
	if isMissingPropertyError(err, "embed_text_version") {
		t.Errorf("error %q was read as a missing embed_text_version", err)
	}
	if !isMissingPropertyError(err, "no_such_column") {
		t.Errorf("error %q was not recognised for the property it actually names; the "+
			"fallback in GetMeta depends on this matching", err)
	}
}

// A recipe mismatch must NOT fail the run.
//
// This pins a severity decision, which is the kind of thing a later reader is
// most likely to "correct" by symmetry with checkEmbedModel's refusal. The
// cases are not symmetric: two models' vectors share no coordinate space, so
// similarity between them is noise and refusing is the only honest answer; two
// recipes' vectors share one space and every similarity is real, just unevenly
// informative. Refusing here would break `kg embed` on every existing graph
// the moment the recipe is bumped, turning a quality regression on some
// entities into a hard stop on all of them.
func TestRecipeMismatchWarnsRatherThanRefusing(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()
	const pid = "proj-recipe-mismatch"

	// An entity with a vector, stamped with an older recipe — the exact state
	// a kg upgrade leaves behind.
	if _, err := store.CreateEntity("alreadyEmbedded", "function", pid); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	emb := &capturingEmbedder{dim: embeddingDim, model: "m1"}
	if err := store.BatchEmbed(context.Background(), pid, emb); err != nil {
		t.Fatalf("first BatchEmbed: %v", err)
	}
	meta, err := store.GetMeta(pid)
	if err != nil {
		t.Fatalf("GetMeta: %v", err)
	}
	meta.EmbedTextVersion = "0-older-than-anything"
	if err := store.SetMeta(*meta); err != nil {
		t.Fatalf("SetMeta: %v", err)
	}
	if has, err := store.HasEmbeddings(pid); err != nil || !has {
		t.Fatalf("fixture invalid: HasEmbeddings = %v, %v; the warning is gated on vectors "+
			"existing, so without them this test would pass for the wrong reason", has, err)
	}

	// A new entity, so the run has something to do.
	if _, err := store.CreateEntity("newlyAdded", "function", pid); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}

	// Captured, because the warning IS the behaviour. Asserting only that the
	// run succeeds would pass just as well for a check that is never called —
	// measured: that mutation went uncaught until this assertion existed.
	var logged strings.Builder
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&logged)
	log.SetFlags(0)
	defer func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	}()

	if err := store.BatchEmbed(context.Background(), pid, emb); err != nil {
		t.Fatalf("BatchEmbed refused a recipe mismatch: %v. The vectors share one "+
			"coordinate space; this is a quality regression, not noise, and refusing "+
			"would stop every existing graph from embedding at all", err)
	}

	if got := logged.String(); !strings.Contains(got, "0-older-than-anything") ||
		!strings.Contains(got, "--reset") {
		t.Errorf("a recipe mismatch logged %q; it must name the recipe the vectors were "+
			"built from and the command that rebuilds them, or the state is undiagnosable",
			got)
	}

	// And the run must NOT restamp. BatchEmbed only fills rows whose embedding
	// is NULL, so it rebuilt none of the vectors the recorded recipe describes;
	// claiming the current recipe here is a false all-clear that makes the next
	// checkEmbedTextVersion see a matching stamp and skip the warning — for
	// good, since nothing short of --reset re-triggers it.
	meta, err = store.GetMeta(pid)
	if err != nil {
		t.Fatalf("GetMeta after: %v", err)
	}
	if meta.EmbedTextVersion != "0-older-than-anything" {
		t.Errorf("EmbedTextVersion = %q after an incremental run, want %q left alone: the "+
			"run added vectors beside the old ones and rebuilt none of them, so stamping "+
			"%q would silence the warning permanently with the old corpus still in place",
			meta.EmbedTextVersion, "0-older-than-anything", embedTextVersion)
	}
}

// The full-rebuild path is the one that may claim the current recipe — and the
// only thing that resolves a mismatch.
//
// Without this, "never stamp anything" would satisfy every other test here
// while leaving `kg embed --reset` unable to clear the warning it tells the
// user to run.
func TestFullRebuildStampsTheCurrentRecipe(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()
	const pid = "proj-full-rebuild"

	if _, err := store.CreateEntity("alreadyEmbedded", "function", pid); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	emb := &capturingEmbedder{dim: embeddingDim, model: "m1"}
	if err := store.BatchEmbed(context.Background(), pid, emb); err != nil {
		t.Fatalf("first BatchEmbed: %v", err)
	}
	meta, err := store.GetMeta(pid)
	if err != nil {
		t.Fatalf("GetMeta: %v", err)
	}
	meta.EmbedTextVersion = "0-older-than-anything"
	if err := store.SetMeta(*meta); err != nil {
		t.Fatalf("SetMeta: %v", err)
	}

	// What `kg embed --reset` does: clear every vector, then embed.
	if err := store.ClearEmbeddings(pid); err != nil {
		t.Fatalf("ClearEmbeddings: %v", err)
	}
	if err := store.BatchEmbed(context.Background(), pid, emb); err != nil {
		t.Fatalf("BatchEmbed after reset: %v", err)
	}

	meta, err = store.GetMeta(pid)
	if err != nil {
		t.Fatalf("GetMeta after: %v", err)
	}
	if meta.EmbedTextVersion != embedTextVersion {
		t.Errorf("EmbedTextVersion = %q after a full rebuild, want %q: every vector in the "+
			"graph was written by this run, so the current recipe describes all of them "+
			"and --reset must clear the mismatch it is advertised to clear",
			meta.EmbedTextVersion, embedTextVersion)
	}
}

// An unknown recipe stays unknown: no run invents a value for it.
//
// A graph embedded before the stamp existed has entity vectors and an empty
// field, and the inference "those vectors predate the stamp, so they are the
// older recipe" is sound. It is deliberately NOT written back here. Storing it
// would make this field hold a recipe no run ever used, and could only be
// acted on by the run AFTER the one that wrote it, since checkEmbedTextVersion
// reads the graph before the current run's stamp. `kg meta` makes the same
// inference at read time, where it is immediate and where a graph re-embedded
// in the meantime simply stops reporting.
//
// What this pins is that an incremental run neither invents a recipe nor
// claims the current one. Claiming the current one is the worse of the two —
// it is a false all-clear over a corpus that was never rebuilt.
func TestIncrementalEmbedLeavesAnUnknownRecipeUnknown(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()
	const pid = "proj-unknown-recipe"

	if _, err := store.CreateEntity("alreadyEmbedded", "function", pid); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	emb := &capturingEmbedder{dim: embeddingDim, model: "m1"}
	if err := store.BatchEmbed(context.Background(), pid, emb); err != nil {
		t.Fatalf("first BatchEmbed: %v", err)
	}

	// Vectors present, recipe unknown: a graph embedded before the stamp.
	meta, err := store.GetMeta(pid)
	if err != nil {
		t.Fatalf("GetMeta: %v", err)
	}
	meta.EmbedTextVersion = ""
	if err := store.SetMeta(*meta); err != nil {
		t.Fatalf("SetMeta: %v", err)
	}
	if has, err := store.HasEntityEmbeddings(pid); err != nil || !has {
		t.Fatalf("fixture invalid: HasEntityEmbeddings = %v, %v; without entity vectors "+
			"the run would legitimately stamp the current recipe and this test would "+
			"pass for the wrong reason", has, err)
	}

	// A new entity, so the run is incremental rather than a no-op.
	if _, err := store.CreateEntity("newlyAdded", "function", pid); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	if err := store.BatchEmbed(context.Background(), pid, emb); err != nil {
		t.Fatalf("second BatchEmbed: %v", err)
	}

	meta, err = store.GetMeta(pid)
	if err != nil {
		t.Fatalf("GetMeta after: %v", err)
	}
	if meta.EmbedTextVersion != "" {
		t.Errorf("EmbedTextVersion = %q after an incremental run, want it still empty. "+
			"This run rebuilt none of the vectors already stored, so it knows no recipe "+
			"that describes them -- %q would be a false all-clear and any other value "+
			"would be a recipe no run ever used",
			meta.EmbedTextVersion, embedTextVersion)
	}
}

// A --reset run DOES record the recipe, which is what makes the stamp reachable
// at all. ClearEmbeddings runs first, so every vector afterwards is one that
// run built.
func TestResetRecordsTheCurrentRecipe(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()
	const pid = "proj-reset-recipe"

	if _, err := store.CreateEntity("alreadyEmbedded", "function", pid); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	emb := &capturingEmbedder{dim: embeddingDim, model: "m1"}
	if err := store.BatchEmbed(context.Background(), pid, emb); err != nil {
		t.Fatalf("first BatchEmbed: %v", err)
	}
	meta, err := store.GetMeta(pid)
	if err != nil {
		t.Fatalf("GetMeta: %v", err)
	}
	meta.EmbedTextVersion = "0-older-than-anything"
	if err := store.SetMeta(*meta); err != nil {
		t.Fatalf("SetMeta: %v", err)
	}

	if err := store.ClearEmbeddings(pid); err != nil {
		t.Fatalf("ClearEmbeddings: %v", err)
	}
	if err := store.BatchEmbed(context.Background(), pid, emb); err != nil {
		t.Fatalf("BatchEmbed after reset: %v", err)
	}

	meta, err = store.GetMeta(pid)
	if err != nil {
		t.Fatalf("GetMeta after: %v", err)
	}
	if meta.EmbedTextVersion != embedTextVersion {
		t.Errorf("EmbedTextVersion = %q after a reset, want %q. A reset clears every "+
			"vector first, so this run built all of them and the stamp is the one thing "+
			"that lets a later recipe change be reported at all",
			meta.EmbedTextVersion, embedTextVersion)
	}
}

// Observation vectors must not block the entity recipe stamp.
//
// The probe behind the stamp is entity-only on purpose. The recipe describes
// entityEmbedText's output and nothing else, so a graph holding observation
// vectors and no entity vectors has no entity recipe to preserve — every
// entity vector it ends up with is one the current run built, which is exactly
// the condition for stamping.
//
// Using the broader HasEmbeddings here is silent and permanent: the probe says
// "vectors exist", the run records nothing, and since no later run re-derives
// the field, the graph never gets a recipe at all and the next recipe change
// goes unreported. Measured: that swap passed every other test in this file.
func TestObservationVectorsDoNotBlockTheRecipeStamp(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()
	const pid = "proj-obs-only-vectors"

	e, err := store.CreateEntity("hasAnObservation", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	obs, err := store.CreateObservation(e.ID, "some prose about parsing", pid)
	if err != nil {
		t.Fatalf("CreateObservation: %v", err)
	}

	// An observation vector and no entity vector — written directly, because
	// BatchEmbed would fill both and there is no other way to reach this state.
	vec := make([]float32, embeddingDim)
	for i := range vec {
		vec[i] = 0.01
	}
	if err := store.SetObservationEmbedding(obs.ID, pid, vec); err != nil {
		t.Fatalf("SetObservationEmbedding: %v", err)
	}
	if has, err := store.HasEntityEmbeddings(pid); err != nil || has {
		t.Fatalf("fixture invalid: HasEntityEmbeddings = %v, %v; this test needs a graph "+
			"with observation vectors and no entity vectors", has, err)
	}
	if has, err := store.HasEmbeddings(pid); err != nil || !has {
		t.Fatalf("fixture invalid: HasEmbeddings = %v, %v; the broader probe must see "+
			"these vectors or the distinction under test does not exist here", has, err)
	}

	emb := &capturingEmbedder{dim: embeddingDim, model: "m1"}
	if err := store.BatchEmbed(context.Background(), pid, emb); err != nil {
		t.Fatalf("BatchEmbed: %v", err)
	}

	meta, err := store.GetMeta(pid)
	if err != nil {
		t.Fatalf("GetMeta: %v", err)
	}
	if meta == nil || meta.EmbedTextVersion != embedTextVersion {
		t.Errorf("EmbedTextVersion = %v, want %q: every entity vector in this graph was "+
			"built by this run, so the recipe is known. A probe that counts observation "+
			"vectors would record nothing, and nothing re-derives the field later",
			meta, embedTextVersion)
	}
}

// A probe that cannot be answered records nothing.
//
// recipeToRecord stamps the current recipe when the graph holds no entity
// vectors, on the reasoning that this run therefore built all of them. That
// reasoning rests entirely on the probe, so a probe that FAILED must not be
// read as "none": doing so stamps the current recipe over a corpus nobody
// inspected, and since nothing re-derives the field, that false all-clear is
// permanent.
//
// The failure is reached by removing the column the probe selects, which
// leaves the rest of the store working — the same technique the visibility and
// BM25 tests use to stand in for a pre-migration database.
func TestAnUnanswerableProbeRecordsNoRecipe(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()
	const pid = "proj-probe-failure"

	if _, err := store.CreateEntity("anEntity", "function", pid); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	r, err := store.Query("ALTER TABLE Entity DROP embedding")
	if err != nil {
		t.Fatalf("drop embedding column: %v", err)
	}
	r.Close()

	if _, err := store.HasEntityEmbeddings(pid); err == nil {
		t.Fatal("fixture invalid: the probe answered; this test needs it to fail, or it " +
			"would be asserting the ordinary no-vectors path instead")
	}

	if got := store.recipeToRecord(pid); got != "" {
		t.Errorf("recipeToRecord = %q on an unanswerable probe, want empty. An error is "+
			"not evidence that the graph holds no entity vectors, and stamping %q here "+
			"is a false all-clear that nothing later undoes", got, embedTextVersion)
	}
}

// A graph embedded before the stamp existed is diagnosed BY THE EMBED RUN, not
// only by `kg meta`.
//
// This is the gap the read-time diagnosis left open. `kg meta` could always
// tell "no recipe to report" from "a recipe that was never recorded", but it
// is not the command anyone runs after a kg upgrade -- so the graphs the
// recipe bump actually affects were the ones told nothing by the command they
// did run.
func TestEmbedRunReportsAnUnrecordedRecipe(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()
	const pid = "proj-unrecorded"

	if _, err := store.CreateEntity("alreadyEmbedded", "function", pid); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	emb := &capturingEmbedder{dim: embeddingDim, model: "m1"}
	if err := store.BatchEmbed(context.Background(), pid, emb); err != nil {
		t.Fatalf("first BatchEmbed: %v", err)
	}

	// The pre-stamp state: entity vectors present, recipe field empty.
	meta, err := store.GetMeta(pid)
	if err != nil {
		t.Fatalf("GetMeta: %v", err)
	}
	meta.EmbedTextVersion = ""
	if err := store.SetMeta(*meta); err != nil {
		t.Fatalf("SetMeta: %v", err)
	}
	if has, err := store.HasEntityEmbeddings(pid); err != nil || !has {
		t.Fatalf("fixture invalid: HasEntityEmbeddings = %v, %v -- the warning is gated on "+
			"entity vectors existing, so without them this would pass for the wrong reason",
			has, err)
	}

	// Something to do, so the run is an ordinary incremental one.
	if _, err := store.CreateEntity("newlyAdded", "function", pid); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}

	var logged strings.Builder
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&logged)
	log.SetFlags(0)
	defer func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	}()

	if err := store.BatchEmbed(context.Background(), pid, emb); err != nil {
		t.Fatalf("BatchEmbed: %v", err)
	}
	got := logged.String()
	if !strings.Contains(got, "--reset") || !strings.Contains(got, embedTextVersion) {
		t.Errorf("an unrecorded recipe logged %q; it must name the current recipe and the "+
			"command that rebuilds the vectors, or the state is undiagnosable", got)
	}
	// Specific to THIS diagnosis, not merely to some warning. Measured: with
	// the unrecorded-recipe branch removed, an empty stamp falls through to the
	// mismatch warning below it, whose text also contains "--reset" and the
	// recipe number -- so the assertions above passed with the branch gone.
	if !strings.Contains(got, "built before the text recipe was recorded") {
		t.Errorf("the warning does not describe an unrecorded recipe: %q. An empty stamp "+
			"reaching the mismatch message instead reads as \"built from text recipe \" "+
			"with nothing where the recipe should be", got)
	}
}

// A freshly indexed project must stay quiet. It has no stamp either, and
// warning there would put a rebuild notice in front of every new project --
// the reason this case went unreported for as long as it did.
func TestEmbedRunStaysQuietOnAGraphWithNoEntityVectors(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()
	const pid = "proj-fresh"

	if _, err := store.CreateEntity("brandNew", "function", pid); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}

	var logged strings.Builder
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&logged)
	log.SetFlags(0)
	defer func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	}()

	emb := &capturingEmbedder{dim: embeddingDim, model: "m1"}
	if err := store.BatchEmbed(context.Background(), pid, emb); err != nil {
		t.Fatalf("BatchEmbed: %v", err)
	}
	if strings.Contains(logged.String(), "--reset") {
		t.Errorf("a fresh graph was told to --reset: %q", logged.String())
	}
}

// Observation vectors are not entity vectors, and the recipe describes only
// the latter. A graph holding prose vectors with no entity vectors has no
// recipe to have lost, so it must stay quiet -- this is the case that
// separates HasEntityEmbeddings from the broader HasEmbeddings, and it is
// otherwise unreachable, since BatchEmbed fills both populations.
func TestEmbedRunStaysQuietOnObservationVectorsAlone(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()
	const pid = "proj-prose-only"

	entity, err := store.CreateEntity("hasProseOnly", "function", pid)
	if err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	obs, err := store.CreateObservation(entity.ID, "some prose", pid)
	if err != nil {
		t.Fatalf("CreateObservation: %v", err)
	}
	if err := store.SetObservationEmbedding(obs.ID, pid, make([]float32, embeddingDim)); err != nil {
		t.Fatalf("SetObservationEmbedding: %v", err)
	}
	// A meta row must EXIST with an empty recipe. Measured: without it
	// checkEmbedTextVersion returns at `meta == nil` before reaching the branch
	// under test, and swapping the entity probe for the any-vector probe went
	// uncaught -- the test passed without exercising anything.
	if err := store.SetMeta(KGMeta{ProjectID: pid, EmbedModel: "m1"}); err != nil {
		t.Fatalf("SetMeta: %v", err)
	}
	if has, err := store.HasEmbeddings(pid); err != nil || !has {
		t.Fatalf("fixture invalid: the graph must hold a vector, HasEmbeddings = %v, %v", has, err)
	}
	if has, err := store.HasEntityEmbeddings(pid); err != nil || has {
		t.Fatalf("fixture invalid: no ENTITY vector may exist, HasEntityEmbeddings = %v, %v", has, err)
	}

	var logged strings.Builder
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&logged)
	log.SetFlags(0)
	defer func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	}()

	emb := &capturingEmbedder{dim: embeddingDim, model: "m1"}
	if err := store.BatchEmbed(context.Background(), pid, emb); err != nil {
		t.Fatalf("BatchEmbed: %v", err)
	}
	if strings.Contains(logged.String(), "--reset") {
		t.Errorf("a graph with no entity vectors was told to --reset: %q", logged.String())
	}
}

// An ordinary run on an up-to-date graph says nothing at all.
//
// Measured: without this, removing the early return for a matching stamp went
// uncaught -- every embed run on a healthy graph would have printed a rebuild
// notice, and the suite would have stayed green.
func TestEmbedRunStaysQuietWhenTheRecipeIsCurrent(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()
	const pid = "proj-current"

	if _, err := store.CreateEntity("alreadyEmbedded", "function", pid); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}
	emb := &capturingEmbedder{dim: embeddingDim, model: "m1"}
	if err := store.BatchEmbed(context.Background(), pid, emb); err != nil {
		t.Fatalf("first BatchEmbed: %v", err)
	}
	meta, err := store.GetMeta(pid)
	if err != nil {
		t.Fatalf("GetMeta: %v", err)
	}
	if meta.EmbedTextVersion != embedTextVersion {
		t.Fatalf("fixture invalid: stamp is %q, want the current recipe %q",
			meta.EmbedTextVersion, embedTextVersion)
	}

	// A second entity, so the next run is an ordinary incremental one with
	// work to do against a correctly stamped graph.
	if _, err := store.CreateEntity("newlyAdded", "function", pid); err != nil {
		t.Fatalf("CreateEntity: %v", err)
	}

	var logged strings.Builder
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&logged)
	log.SetFlags(0)
	defer func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	}()

	if err := store.BatchEmbed(context.Background(), pid, emb); err != nil {
		t.Fatalf("second BatchEmbed: %v", err)
	}
	if strings.Contains(logged.String(), "--reset") {
		t.Errorf("an up-to-date graph was told to --reset: %q", logged.String())
	}
}

// A probe that cannot be answered is not evidence of anything.
//
// Dropping the embedding column breaks HasEntityEmbeddings while the rest of
// the store keeps working, which is the only way to reach this branch. Warning
// on a failed probe would tell someone to rebuild every vector in their graph
// on the strength of a question the database declined to answer.
func TestEmbedRunStaysQuietWhenTheEntityProbeFails(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()
	const pid = "proj-broken-probe"

	if err := store.SetMeta(KGMeta{ProjectID: pid, EmbedModel: "m1"}); err != nil {
		t.Fatalf("SetMeta: %v", err)
	}
	r, err := store.Query("ALTER TABLE Entity DROP embedding")
	if err != nil {
		t.Fatalf("drop embedding column: %v", err)
	}
	r.Close()
	if _, err := store.HasEntityEmbeddings(pid); err == nil {
		t.Fatal("fixture invalid: HasEntityEmbeddings still answers, so the probe-failure " +
			"branch is not reached and this test would pass for the wrong reason")
	}

	var logged strings.Builder
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&logged)
	log.SetFlags(0)
	defer func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	}()

	if err := store.checkEmbedTextVersion(pid); err != nil {
		t.Fatalf("checkEmbedTextVersion failed an embed run over a diagnostic probe: %v", err)
	}
	if strings.Contains(logged.String(), "--reset") {
		t.Errorf("advice was given on an unanswerable probe: %q", logged.String())
	}
}
