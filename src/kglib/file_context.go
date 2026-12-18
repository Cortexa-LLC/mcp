package kglib

import (
	"fmt"
	"path/filepath"
	"strings"
)

// GetFileContext returns the entities a file holds: the functions, types and
// other symbols declared in it, plus the packages it imports.
//
// This exists because the MCP tool that fronts it used to call ListEntities,
// whose second parameter is an entity TYPE rather than a path. A real file path
// matched no type and the tool returned nothing for every file in the graph;
// an absent argument became "", which ListEntities reads as "no filter" and
// answered with every entity in the project. Neither branch ever looked at a
// file. Nothing in the schema would have caught it: both parameters are
// strings, so the wrong one type-checks.
//
// The traversal is the edge set the indexer already writes from a file node —
// CONTAINS for the symbols declared in the file, IMPORTS for its imports.
// Matching on the id prefix "type:path:" would also work for the symbols, but
// not for imports: an import entity is global ("import:context"), shared by
// every file that imports it, and carries no path to match. BELONGS_TO is
// deliberately left out; it points at the module the file is part of, which is
// context about the file rather than content of it.
func (s *Store) GetFileContext(projectID, path string) ([]*Entity, error) {
	path = NormalizeFilePath(path)
	if path == "" {
		return nil, fmt.Errorf("file path is empty")
	}

	// The file node's own id, as the indexer writes it.
	fileID := "file:" + path

	result, err := s.QueryParams(`
		MATCH (f:Entity)-[:CONTAINS|IMPORTS]->(e:Entity)
		WHERE f.id = $file_id AND f.project_id = $project_id
		  AND e.project_id = $project_id
		RETURN `+s.entityColumns()+`
	`, map[string]any{"file_id": fileID, "project_id": projectID})
	if err != nil {
		return nil, fmt.Errorf("query file context: %w", err)
	}
	defer result.Close()

	var entities []*Entity
	for result.HasNext() {
		tuple, err := result.Next()
		if err != nil {
			return nil, fmt.Errorf("get next: %w", err)
		}
		row, err := tuple.GetAsSlice()
		tuple.Close()
		if err != nil {
			return nil, fmt.Errorf("get row: %w", err)
		}
		entities = append(entities, entityFromRow(row))
	}

	return entities, nil
}

// NormalizeFilePath reduces a caller's path to the repo-relative, slash-separated
// form the indexer stores in entity ids.
//
// An agent holding an absolute path is the common case — it has just read the
// file — and the graph has no absolute paths in it, so without this the honest
// answer to a perfectly good path is an empty list. A leading "./" is the other
// shape that reaches here, from shell completion.
//
// It cannot strip a repo root it has not been told about; ResolveFilePath does
// that. This handles the forms that need no knowledge of where the repo is.
func NormalizeFilePath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	path = filepath.ToSlash(path)
	path = strings.TrimPrefix(path, "./")
	return strings.TrimPrefix(path, "/")
}

// ResolveFilePath makes path relative to projectRoot when it points inside it,
// then normalizes it.
//
// Returns the normalized path unchanged when projectRoot is empty or the path
// lies outside it: a path from another tree is wrong rather than
// reinterpretable, and silently rewriting it into something that happens to
// match an entity would be worse than finding nothing.
func ResolveFilePath(projectRoot, path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if projectRoot != "" && filepath.IsAbs(path) {
		if rel, err := filepath.Rel(projectRoot, path); err == nil &&
			rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			path = rel
		}
	}
	return NormalizeFilePath(path)
}
