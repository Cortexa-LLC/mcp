package kglib

import (
	"fmt"
	"path"
	"path/filepath"
	"runtime"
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
func (s *Store) GetFileContext(projectID, filePath string) ([]*Entity, error) {
	// Normalized here as well as in ResolveFilePath, which the MCP handler calls
	// first. Deliberate, not redundant: NormalizeFilePath is idempotent, and
	// this is the only normalization a direct caller of GetFileContext gets --
	// every test below among them. Removing it as a duplicate would leave those
	// callers passing raw paths straight into the query.
	filePath = NormalizeFilePath(filePath)
	if filePath == "" {
		return nil, fmt.Errorf("file path is empty")
	}
	// A foreign-looking path is named rather than searched for. On a POSIX
	// server filepath.IsAbs says no to "C:\repo\src\a.go", so ResolveFilePath
	// leaves the drive letter on and the lookup finds nothing -- a valid path
	// from the caller's point of view, answered with silence, which is the
	// defect this file exists to fix. The path cannot be translated: it
	// describes a different machine than the one that indexed this graph. So
	// say that, instead of reporting it as a file nobody has indexed.
	if foreign, ok := foreignWindowsPath(filePath); ok {
		return nil, fmt.Errorf("file path %q names another machine (%s), which this server cannot resolve; pass a path relative to the project root, as the indexer records them",
			filePath, foreign)
	}

	// The file node's own id, as the indexer writes it.
	fileID := "file:" + filePath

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
// Interior "." and ".." segments are resolved too. An id holds a clean path, so
// "src/kglib/../kglib/search.go" would match nothing and be reported as an
// unindexed file — a valid input answered with silence, which is the shape of
// the defect this file exists to fix, just reached by a rarer input.
//
// Cleaning runs on the slash form via path.Clean rather than filepath.Clean,
// which on Windows would hand back backslashes and so never match an id.
//
// A foreign drive prefix is returned uncleaned, so that GetFileContext can see
// it and say so. path.Clean has no concept of a volume name — "C:" is an
// ordinary element to it — so a ".." straight after the drive root consumes the
// prefix: Clean("C:/../src/kglib/search.go") is "src/kglib/search.go", which not
// only loses the evidence but names a real indexed file. The caller would get a
// confident answer about a local file for a path describing another machine,
// which is the "wrong file rather than no file" this package refuses elsewhere.
// Guarded here, ahead of this function's own Clean, because a check downstream
// of it would inspect an already-cleaned path. ResolveFilePath guards its raw
// input separately, ahead of filepath.Rel, which cleans too -- this function is
// not a chokepoint for paths that reach Rel first, and an earlier version of
// this comment wrongly claimed it was.
//
// It cannot strip a repo root it has not been told about; ResolveFilePath does
// that. This handles the forms that need no knowledge of where the repo is.
func NormalizeFilePath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	p = toSlashAnyHost(p)
	if _, foreign := foreignWindowsPath(p); foreign {
		return p
	}
	p = path.Clean(p)
	p = strings.TrimPrefix(p, "/")
	// Clean turns "." and "./" into ".", which names the project root rather
	// than any file: no id can match it, and returning it would read as a real
	// path downstream.
	if p == "." {
		return ""
	}
	return p
}

// ResolveFilePath makes path relative to projectRoot when it points inside it,
// then normalizes it.
//
// Returns the normalized path unchanged when projectRoot is empty or the path
// lies outside it: a path from another tree is wrong rather than
// reinterpretable, and silently rewriting it into something that happens to
// match an entity would be worse than finding nothing.
//
// Absoluteness is decided by the GOOS this server runs on, so a Windows-style
// path ("C:\repo\src\a.go") reaching a POSIX server is not recognised as
// absolute and keeps its drive letter. It is not translated here -- guessing at
// foreign path syntax is how a lookup starts matching the wrong file instead of
// no file -- but GetFileContext reports the drive element rather than searching
// for it, so the caller is told what is wrong instead of being handed a result
// that reads as "this file is not indexed", or worse, one about a real file.
//
// The drive check runs on the RAW input, before filepath.Rel. Rel cleans both
// of its arguments as its first step, so an embedded drive followed by ".."
// disappears inside it: Rel("/root", "/root/C:/../src/kglib/search.go") is
// "src/kglib/search.go" with no trace of the drive left -- structurally absent,
// not merely unclean -- and that names a real indexed file. Three separate
// cleaning primitives have now eaten this evidence (path.Clean twice,
// filepath.Rel once), which is the actual rule: ANY path primitive upstream of
// the check can delete what the check looks for. So every exported entry point
// here tests the raw string before calling anything, rather than one of them
// being nominated as a chokepoint -- an earlier comment claimed exactly that
// guarantee for NormalizeFilePath and was false for every absolute input.
//
// Note the blast radius that raw check carries: it runs on the WHOLE input,
// projectRoot's own prefix included, before the root is stripped. So if a repo
// were checked out under a directory literally named "C:" -- the pathological
// case foreignWindowsPath already accepts as a trade for file-relative paths --
// the refusal would cover every lookup in that project, not just the one file
// whose path contained such an element. Still the right trade (a colon is
// invalid in Windows directory names and vanishingly rare on POSIX, and this
// fails loud rather than answering about the wrong file), but it is a wider
// trade than the one documented on foreignWindowsPath, so it is written down
// here rather than left to be rediscovered.
func ResolveFilePath(projectRoot, p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if _, foreign := foreignWindowsPath(toSlashAnyHost(p)); foreign {
		return NormalizeFilePath(p)
	}
	if projectRoot != "" && filepath.IsAbs(p) {
		if rel, err := filepath.Rel(projectRoot, p); err == nil &&
			rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			p = rel
		}
	}
	return NormalizeFilePath(p)
}

// foreignWindowsPath reports a path that names a machine rather than a location in
// this project: a Windows drive reference ("C:") anywhere in the path, or a UNC root
// ("\\\\fileserver") at the front of it. Neither is resolvable here, and both are
// returned as a short description for the error message.
//
// Only off Windows. On Windows such a prefix is ordinary and filepath handles
// it: ResolveFilePath turns a path inside the project into a relative one, and
// a path outside it is left alone under the same rule as any other foreign
// tree. Off Windows, filepath.IsAbs returns false for it, so nothing strips it
// and it reaches the query as a literal segment that no id can match.
//
// The rule is per ELEMENT, not per position: no element of the path may be a
// bare drive letter. An earlier version checked only offset 0, which any
// preceding element defeated -- "./C:/../foo" and "a/../C:/../foo" both clean to
// "foo", because path.Clean lets a ".." consume whatever precedes it, drive
// letters included. Position is the wrong thing to key on when the very
// transformation being guarded against reorders and deletes elements; element
// identity survives it. A leading "./" is explicitly expected here (see
// NormalizeFilePath), so that was not a contrived input.
//
// Splitting on both separators, because a Windows path reaching a POSIX server
// has no "/" in it at all: "C:\\repo\\a.go" is a single element until
// backslashes are treated as separators too.
//
// The cost is a POSIX path containing a directory literally named "C:" --
// "C:/notes.md", or "src/C:/x" -- which is rejected rather than looked up. That
// is the deliberate trade: such a directory is pathological, a Windows path
// arriving at this tool is not, and the rejection is a message naming the
// element rather than a confident answer about the wrong file. A bare "C:foo"
// is an ordinary filename and is left alone, since the colon is not followed by
// a separator and so the element is not a bare drive.
func foreignWindowsPath(p string) (string, bool) {
	if runtime.GOOS == "windows" {
		return "", false
	}
	// A UNC root names a HOST, not a directory: "\\\\fileserver\\repo\\a.go" describes a
	// machine on the network, and no amount of separator work makes it local.
	//
	// Checked before the drive scan and before path.Clean, because Clean is what
	// made this the worst-behaved member of the family. Separator conversion turns
	// the input into "//fileserver/repo/a.go"; Clean's first documented rule
	// collapses repeated separators, giving "/fileserver/repo/a.go"; the leading
	// slash is then trimmed as an absolute-path marker. What reaches the query is
	// "fileserver/repo/a.go" -- not merely unmatched but laundered into a perfectly
	// ordinary-looking relative path, with the host silently demoted to a directory.
	// Every other family in this file merely failed to match; this one fabricates a
	// plausible path, so it is the one that could match the WRONG file rather than
	// none.
	//
	// EXACTLY two, not two-or-more. POSIX reserves a leading "//" as
	// implementation-defined and nothing else: a run of THREE or more leading
	// slashes is specified to mean the same as a single one, and path.Clean's
	// first documented rule collapses it accordingly. So "///Users/someone/repo/a.go"
	// is an ordinary absolute path with a redundant slash -- the kind naive joining
	// ("/" + absPath, or a trailing-slash root joined to a leading-slash path)
	// produces -- and filepath.Rel resolves it to the real file. An earlier version
	// tested only HasPrefix(p, "//"), which is true of every longer run too, so that
	// path was refused as `\\Users`: a loud, confident error about another machine
	// for a local file that resolves fine. The threshold now matches what the
	// paragraph below has always claimed it was.
	//
	// The cost is a POSIX path beginning with exactly two slashes, which POSIX itself
	// leaves implementation-defined and which naive string joining can produce. Such
	// a path is refused with a message instead of being collapsed and looked up. Same
	// trade as the rest of this file, and for the same reason: a named refusal beats
	// a confident answer about a file the caller did not ask for.
	//
	// Converted once into a local: two calls on the same input invite the two
	// thresholds to drift apart, which is exactly the defect being fixed here.
	slashed := toSlashAnyHost(p)
	if strings.HasPrefix(slashed, "//") && !strings.HasPrefix(slashed, "///") {
		host := strings.SplitN(strings.TrimLeft(slashed, "/"), "/", 2)[0]
		if host == "" {
			host = "(empty)"
		}
		return `\\` + host, true
	}
	for _, elem := range strings.FieldsFunc(p, func(r rune) bool {
		return r == '/' || r == '\\'
	}) {
		if len(elem) != 2 || elem[1] != ':' {
			continue
		}
		c := elem[0]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			return elem, true
		}
	}
	return "", false
}

// toSlashAnyHost converts Windows separators to "/" whatever this server runs on.
//
// filepath.ToSlash, which this used to call, converts the LOCAL separator -- so on a
// POSIX host, where the separator is already "/", it does nothing at all. A Windows
// client's relative path therefore arrived with its backslashes intact, and because the
// "path" package has no notion of "\\" as a separator, path.Clean treated the whole
// string as one opaque element: "src\\kglib\\search.go" stayed exactly that, matched no
// id (the graph holds "file:src/kglib/search.go"), and GetFileContext returned no
// entities and no error. Silence, for a path that names a real indexed file -- the
// defect this file exists to remove, reached by the one input family every test here
// had missed, because they all carried a drive letter and this one has none.
//
// So the separator conversion has to be unconditional rather than host-dependent: the
// graph's ids are the target form, and the host the query happens to arrive on says
// nothing about the form the caller typed.
//
// The cost is a POSIX filename containing a literal backslash, which becomes
// unreachable through this tool. Same trade as the drive-letter check above, for the
// same reason: such a name is pathological, a Windows client is not, and here the
// outcome is better than a message -- "src\\kglib\\search.go" now resolves to the file
// the caller meant instead of being refused.
func toSlashAnyHost(p string) string {
	return strings.ReplaceAll(p, "\\", "/")
}
