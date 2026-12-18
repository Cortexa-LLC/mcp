package knowledge

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/cortexa-llc/mcp/kglib"
)

// These go through the real handler map, which is where the defect lived: the
// store was fine, the handler passed a file path into ListEntities' entity-type
// parameter. A test of the store alone would have passed throughout, and so
// would one that only checked the handler returned without error.

func TestGetFileContextHandlerReturnsThatFilesEntities(t *testing.T) {
	handlers, dbPath := mcpTestEnv(t)
	root := filepath.Dir(filepath.Dir(dbPath)) // .ai/knowledge.db -> project root

	if _, err := mcpCall(t, handlers, "index_project", map[string]interface{}{
		"no_embed": true,
	}); err != nil {
		t.Fatalf("index_project: %v", err)
	}

	got, err := mcpCall(t, handlers, "get_file_context", map[string]interface{}{
		"file": "main.go",
	})
	if err != nil {
		t.Fatalf("get_file_context: %v", err)
	}

	entities, ok := got.([]*kglib.Entity)
	if !ok {
		t.Fatalf("get_file_context returned %T, want []*kglib.Entity", got)
	}
	if len(entities) == 0 {
		t.Fatal("get_file_context returned nothing for an indexed file; this is the original defect, where a real path matched no entity type")
	}

	var foundRun bool
	for _, e := range entities {
		if e.Name == "Run" {
			foundRun = true
		}
		// Everything returned must belong to the file that was asked for.
		// The defect's other half returned the entire project, which this
		// catches however large the project grows.
		if e.Type != "import" && !strings.Contains(e.ID, "main.go") {
			t.Errorf("entity %s does not belong to main.go", e.ID)
		}
	}
	if !foundRun {
		t.Errorf("the function declared in main.go is missing from its context: %v", ids(entities))
	}

	// The absolute path an agent holds after reading the file must resolve to
	// the same answer as the repo-relative one.
	abs, err := mcpCall(t, handlers, "get_file_context", map[string]interface{}{
		"file": filepath.Join(root, "main.go"),
	})
	if err != nil {
		t.Fatalf("get_file_context with an absolute path: %v", err)
	}
	absEntities, _ := abs.([]*kglib.Entity)
	if len(absEntities) != len(entities) {
		t.Errorf("an absolute path inside the project gave %d entities, the relative path gave %d",
			len(absEntities), len(entities))
	}
}

// The whole-project dump, pinned directly: an empty file argument must not be
// answered with every entity in the graph.
func TestGetFileContextHandlerRefusesAnEmptyPath(t *testing.T) {
	handlers, _ := mcpTestEnv(t)

	if _, err := mcpCall(t, handlers, "index_project", map[string]interface{}{
		"no_embed": true,
	}); err != nil {
		t.Fatalf("index_project: %v", err)
	}

	got, err := mcpCall(t, handlers, "get_file_context", map[string]interface{}{
		"file": "",
	})
	if err == nil {
		entities, _ := got.([]*kglib.Entity)
		t.Fatalf("an empty file argument was answered with %d entities instead of an error", len(entities))
	}
}

func TestGetFileContextHandlerUnknownFileIsEmptyNotEverything(t *testing.T) {
	handlers, _ := mcpTestEnv(t)

	if _, err := mcpCall(t, handlers, "index_project", map[string]interface{}{
		"no_embed": true,
	}); err != nil {
		t.Fatalf("index_project: %v", err)
	}

	got, err := mcpCall(t, handlers, "get_file_context", map[string]interface{}{
		"file": "no/such/file.go",
	})
	if err != nil {
		t.Fatalf("an unindexed path should be empty, not an error: %v", err)
	}
	entities, _ := got.([]*kglib.Entity)
	if len(entities) != 0 {
		t.Errorf("an unindexed path returned %d entities: %v", len(entities), ids(entities))
	}
}

// An entity type passed where a path belongs used to be the one input that
// "worked", by reaching ListEntities' type filter. It must now find nothing:
// there is no file called "function".
func TestGetFileContextHandlerDoesNotAnswerAnEntityType(t *testing.T) {
	handlers, _ := mcpTestEnv(t)

	if _, err := mcpCall(t, handlers, "index_project", map[string]interface{}{
		"no_embed": true,
	}); err != nil {
		t.Fatalf("index_project: %v", err)
	}

	got, err := mcpCall(t, handlers, "get_file_context", map[string]interface{}{
		"file": "function",
	})
	if err != nil {
		t.Fatalf("get_file_context: %v", err)
	}
	entities, _ := got.([]*kglib.Entity)
	if len(entities) != 0 {
		t.Errorf("an entity type was still answered as if it were a path, returning %d entities: %v",
			len(entities), ids(entities))
	}
}

func ids(entities []*kglib.Entity) []string {
	out := make([]string, 0, len(entities))
	for _, e := range entities {
		out = append(out, e.ID)
	}
	return out
}
