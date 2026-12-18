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
