package knowledge

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cortexa-llc/mcp/kg/internal/mcp"
	"github.com/cortexa-llc/mcp/kglib"
)

// nestedTestEnv is mcpTestEnv with the one thing that fixture lacks: a source
// file inside a DIRECTORY.
//
// That absence is why this bug survived. relPath comes from filepath.Rel, which
// returns the host's separator, and it becomes the identity of every entity the
// walk produces -- so on Windows the ids read "file:src\pkg\thing.go" while
// everywhere else they read "file:src/pkg/thing.go". A fixture whose only source
// file is "main.go" at the root has no separator in any path it produces, so it
// cannot tell the two apart and the Windows CI job passed throughout.
func nestedTestEnv(t *testing.T) (map[string]mcp.ToolHandler, string) {
	t.Helper()
	root := t.TempDir()
	aiDir := filepath.Join(root, ".ai")
	if err := os.MkdirAll(aiDir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	pkgDir := filepath.Join(root, "src", "pkg")
	if err := os.MkdirAll(pkgDir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "thing.go"),
		[]byte("package pkg\n\nimport \"fmt\"\n\ntype Thing struct{}\n\nfunc Make() Thing { fmt.Print(); return Thing{} }\n"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "main.go"),
		[]byte("package main\n\nfunc Run() {}\n"), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	dbPath := filepath.Join(aiDir, "knowledge.db")
	store, err := OpenStore(dbPath)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	store.Close()

	_, handlers := buildTools(aiDir, nil, "testproj", root, PersonalConfig{})
	return handlers, dbPath
}

// Every id the indexer writes must be slash-separated, whatever host indexed it.
// A graph is read by tools that normalise toward slashes and may be exported,
// shared through the hub, or queried from another machine entirely, so the id
// vocabulary cannot depend on where the walk happened to run.
//
// On a POSIX host this passes with or without the fix, because filepath.Rel
// already returns slashes there. It is the Windows CI job that this exists for:
// without the normalisation, the ids carry backslashes and every assertion here
// fails.
func TestIndexedIDsAreSlashSeparated(t *testing.T) {
	handlers, _ := nestedTestEnv(t)

	if _, err := mcpCall(t, handlers, "index_project", map[string]interface{}{
		"no_embed": true,
	}); err != nil {
		t.Fatalf("index_project: %v", err)
	}

	got, err := mcpCall(t, handlers, "query_graph", map[string]interface{}{
		"cypher": "MATCH (e:Entity) WHERE e.id CONTAINS 'thing.go' RETURN e.id",
	})
	if err != nil {
		t.Fatalf("query_graph: %v", err)
	}
	rows, ok := got.([][]any)
	if !ok {
		t.Fatalf("query_graph returned %T", got)
	}
	if len(rows) == 0 {
		t.Fatal("the nested file produced no entities at all")
	}

	var sawFileNode bool
	for _, row := range rows {
		id, _ := row[0].(string)
		if strings.Contains(id, `\`) {
			t.Errorf("id %q carries a backslash; ids must be slash-separated on every host", id)
		}
		if !strings.Contains(id, "src/pkg/thing.go") {
			t.Errorf("id %q does not carry the expected slash-separated path", id)
		}
		if id == "file:src/pkg/thing.go" {
			sawFileNode = true
		}
	}
	if !sawFileNode {
		t.Errorf("no file node with the canonical id file:src/pkg/thing.go; got %v", rows)
	}
}

// The consequence that matters to a caller: with host-separator ids, nothing
// with a directory in its path can be looked up at all, because every lookup
// normalises toward slashes. This is the end-to-end form of the assertion above.
func TestGetFileContextResolvesANestedFile(t *testing.T) {
	handlers, _ := nestedTestEnv(t)

	if _, err := mcpCall(t, handlers, "index_project", map[string]interface{}{
		"no_embed": true,
	}); err != nil {
		t.Fatalf("index_project: %v", err)
	}

	got, err := mcpCall(t, handlers, "get_file_context", map[string]interface{}{
		"file": "src/pkg/thing.go",
	})
	if err != nil {
		t.Fatalf("get_file_context: %v", err)
	}
	entities, ok := got.([]*kglib.Entity)
	if !ok {
		t.Fatalf("get_file_context returned %T", got)
	}
	if len(entities) == 0 {
		t.Fatal("a nested file returned nothing; on a host whose separator is not '/', its id never matched the slash path every lookup builds")
	}

	var names []string
	for _, e := range entities {
		names = append(names, e.Name)
	}
	var sawMake bool
	for _, n := range names {
		if n == "Make" {
			sawMake = true
		}
	}
	if !sawMake {
		t.Errorf("the function declared in the nested file is missing from its context: %v", names)
	}
}

// springBootLogFixture writes a nested application log that the Spring Boot
// plugin matches and parses into at least one entity. Nested on purpose: a log
// at the project root has no separator in its relative path and so cannot tell
// the two id vocabularies apart, which is the same blind spot that hid the
// source-indexer bug.
func springBootLogFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	logDir := filepath.Join(root, "src", "logs")
	if err := os.MkdirAll(logDir, 0755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	body := "2024-01-15 10:30:45.123  INFO 12345 --- [main] com.example.App : starting\n" +
		"2024-01-15 10:30:46.456 ERROR 12345 --- [main] com.example.App : java.lang.IllegalStateException: boom\n" +
		"\tat com.example.App.run(App.java:42)\n"
	if err := os.WriteFile(filepath.Join(logDir, "app.log"), []byte(body), 0644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	return root
}

// logEntityNames returns every "log:"-prefixed entity name in the project.
func logEntityNames(t *testing.T, store *Store, projectID string) []string {
	t.Helper()
	result, err := store.QueryParams(`
		MATCH (e:Entity {project_id: $project_id})
		WHERE e.name STARTS WITH 'log:'
		RETURN e.name
	`, map[string]any{"project_id": projectID})
	if err != nil {
		t.Fatalf("query log entities: %v", err)
	}
	defer result.Close()
	var names []string
	for result.HasNext() {
		row, err := result.Next()
		if err != nil {
			t.Fatalf("row: %v", err)
		}
		v, _ := row.GetValue(0)
		if s, ok := v.(string); ok {
			names = append(names, s)
		}
	}
	return names
}

// withBackslashPath rewrites the <relPath> component of a "log:<relPath>:<name>"
// entity name into backslash form, reproducing what a Windows host wrote before
// ids were canonicalised.
func withBackslashPath(name string) string {
	parts := strings.SplitN(name, ":", 3)
	if len(parts) < 3 {
		return name
	}
	return parts[0] + ":" + strings.ReplaceAll(parts[1], "/", `\`) + ":" + parts[2]
}

// A log entity written by a host with a different separator must still satisfy
// the idempotency guard, or re-indexing duplicates it permanently.
//
// This is the read side of the id canonicalisation. relPath is not only written
// into "log:<relPath>:<name>", it is the key this walk dedups against, and the
// map it checks is built by splitting existing entity names back apart. Fixing
// only the write side leaves a pre-fix Windows graph holding backslash-keyed
// names that the new slash-form relPath no longer matches -- and log-derived
// entities are deliberately excluded from codeDerivedIDPrefixes, so the miss
// does not overwrite a stale row, it adds a second one that no re-index clears.
//
// Unlike the two tests above, this one is sensitive on POSIX as well: the
// pre-fix name is seeded with literal backslashes rather than produced by the
// host, so the mismatch it guards against is reproducible anywhere.
func TestApplicationLogReindexDoesNotDuplicateWindowsWrittenEntities(t *testing.T) {
	if testing.Short() {
		t.Skip("Skipping integration test in short mode")
	}

	const projectID = "test-project"

	// First, establish what this fixture really writes, so the pre-fix names
	// seeded below are derived from behaviour rather than assumed. A fixture
	// that silently matched no plugin would otherwise yield a test that passes
	// because nothing was ever indexed.
	freshRoot := springBootLogFixture(t)
	freshStore, err := OpenStore(filepath.Join(t.TempDir(), "fresh.db"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	stats, err := IndexApplicationLogs(freshStore, projectID, freshRoot, nil)
	if err != nil {
		freshStore.Close()
		t.Fatalf("IndexApplicationLogs: %v", err)
	}
	written := logEntityNames(t, freshStore, projectID)
	freshStore.Close()

	if stats.Entities == 0 || len(written) == 0 {
		t.Fatalf("the fixture indexed no log entities at all (stats=%+v); it cannot demonstrate anything about duplicates", stats)
	}
	for _, n := range written {
		if strings.Contains(n, `\`) {
			t.Errorf("log entity name %q carries a backslash; names must be slash-separated on every host", n)
		}
		if !strings.Contains(n, "log:src/logs/app.log:") {
			t.Errorf("log entity name %q does not carry the expected slash-separated path", n)
		}
	}

	// Now the real case: a graph that already holds those same entities under
	// the pre-fix Windows spelling, re-indexed by this binary.
	root := springBootLogFixture(t)
	store, err := OpenStore(filepath.Join(t.TempDir(), "windows.db"))
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	defer store.Close()

	for _, n := range written {
		seeded := withBackslashPath(n)
		if seeded == n {
			t.Fatalf("seeding %q produced no backslash form; the fixture has no directory in its path and cannot express the bug", n)
		}
		if _, err := store.CreateEntity(seeded, "error", projectID); err != nil {
			t.Fatalf("CreateEntity(%q): %v", seeded, err)
		}
	}
	before := len(logEntityNames(t, store, projectID))

	stats, err = IndexApplicationLogs(store, projectID, root, nil)
	if err != nil {
		t.Fatalf("IndexApplicationLogs: %v", err)
	}

	after := logEntityNames(t, store, projectID)
	if len(after) != before {
		t.Errorf("re-index grew the log entity count from %d to %d; the idempotency guard compared a slash-form relPath against a backslash-keyed name, so it re-inserted every entity the Windows run had already written. Log entities are excluded from the code-derived sweep, so these duplicates are permanent. Names now: %v",
			before, len(after), after)
	}
	if stats.LogsIndexed != 0 || stats.Entities != 0 {
		t.Errorf("re-index wrote %d entities across %d files; it should have skipped the already-indexed log entirely (stats=%+v)",
			stats.Entities, stats.LogsIndexed, stats)
	}
	if stats.LogsSkipped == 0 {
		t.Errorf("the already-indexed log was not counted as skipped (stats=%+v); the guard never recognised it", stats)
	}
}
