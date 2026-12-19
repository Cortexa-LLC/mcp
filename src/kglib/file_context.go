package kglib

import (
	"fmt"
	"path"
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
func (s *Store) GetFileContext(projectID, filePath string) ([]*Entity, error) {
	// A foreign path is NAMED rather than searched for: it describes a different
	// machine than the one that indexed this graph, so answering with an empty
	// list -- which reads as "that file is not indexed" -- is the defect this
	// file exists to fix.
	//
	// On the RAW argument, ahead of NormalizeFilePath, because normalization
	// converts separators: once converted, a Windows drive-relative root
	// ("\src\a.go") is byte-identical to an ordinary POSIX absolute path
	// ("/src/a.go"), which this host resolves and trims. foreignWindowsPath owns
	// that rule and the reasons behind it; this is only the one call site where
	// getting the order wrong is what let that dialect through.
	if foreign, ok := foreignWindowsPath(filePath); ok {
		return nil, fmt.Errorf("file path %q cannot be resolved here: it names %s; pass a path relative to the project root, as the indexer records them",
			filePath, foreign)
	}
	// A path rooted in this server's OWN filesystem is refused for the same
	// reason, one step further in. Every file id the indexer writes is relative
	// to the project root, so a rooted path matches no id as written -- and what
	// happened instead was worse than a miss: NormalizeFilePath trims the leading
	// separator unconditionally, so "/etc/passwd" reached the query as
	// "etc/passwd" and a repository with a top-level "etc/" answered about a file
	// nobody asked for. The guard that refuses to rewrite an out-of-tree path
	// (ResolveFilePath's ".." test) was immediately followed by the line that
	// rewrote it anyway.
	//
	// GetFileContext cannot tell an in-project root from an out-of-project one:
	// it has no projectRoot to measure against. ResolveFilePath does, and strips
	// the root from the paths that are inside it, so a rooted path arriving here
	// is one of exactly two things -- one ResolveFilePath declined to strip
	// because it lies outside the project, or one that never went through
	// ResolveFilePath at all. Neither can be shown to name a file in this graph,
	// and the caller can act on being told that; it cannot act on a lookalike.
	//
	// classifyPath, not filepath.IsAbs: absoluteness-per-GOOS is what let the
	// Windows dialects through, and this check must not re-learn that mistake.
	// It is reached only for the dialects foreignWindowsPath left alone -- off
	// Windows pathPOSIXRoot, and on Windows the two volume-bearing roots
	// (pathWindowsDrive and pathWindowsUNC), which filepath can place and
	// ResolveFilePath therefore strips when they lie inside the project.
	if kind, _ := classifyPath(filePath); kind != pathRelative {
		return nil, fmt.Errorf("file path %q cannot be resolved here: it names a location outside this project; pass a path relative to the project root, as the indexer records them",
			filePath)
	}
	// Normalized here as well as in ResolveFilePath, which the MCP handler calls
	// first. Deliberate, not redundant: NormalizeFilePath is idempotent, and
	// this is the only normalization a direct caller of GetFileContext gets --
	// every test below among them. Removing it as a duplicate would leave those
	// callers passing raw paths straight into the query.
	filePath = NormalizeFilePath(filePath)
	if filePath == "" {
		return nil, fmt.Errorf("file path is empty")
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
	// Classified before conversion, and returned UNCONVERTED. Converting first
	// would erase the distinction this guard exists to make, and returning a
	// converted string would erase it for whoever inspects the result next:
	// GetFileContext re-checks what it is handed, and a "\\src\\a.go" that came
	// back as "/src/a.go" would pass that re-check on a POSIX host.
	if _, foreign := foreignWindowsPath(p); foreign {
		return p
	}
	p = toSlashAnyHost(p)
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
	if _, foreign := foreignWindowsPath(p); foreign {
		return NormalizeFilePath(p)
	}
	if filepath.IsAbs(p) {
		// Rooted in this server's filesystem. It resolves only if it can be shown
		// to lie INSIDE the project; otherwise it is returned unchanged -- still
		// rooted -- so that GetFileContext names it rather than NormalizeFilePath
		// trimming the root marker off and turning "/etc/passwd" into the
		// project-relative "etc/passwd".
		//
		// Both failing shapes return the path as given, including the one where
		// there is no projectRoot to measure against. An unknown root is not the
		// same as a root the path sits under: with nothing to compare, "inside the
		// project" is unestablished, and trimming on an unestablished premise is
		// precisely the laundering being removed here. In this binary the root is
		// always known (findProjectRoot falls back to the working directory), so
		// that branch is reachable only by a direct library caller.
		if projectRoot == "" {
			return p
		}
		rel, err := filepath.Rel(projectRoot, p)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return p
		}
		p = rel
	}
	return NormalizeFilePath(p)
}

// foreignWindowsPath reports a path this server cannot resolve, with a
// description of the offending part for the error message.
//
// It is now a thin adapter over two pieces that used to be tangled together
// inside it, and the split is the point:
//
//   - classifyPath says which DIALECT the string is written in. That is a
//     property of the string, so it is host-independent and testable on every
//     host.
//   - unresolvableHere says what this host can do about that dialect. That is a
//     property of the machine, so it is build-tagged, one small file per GOOS.
//
// What this replaced was a runtime.GOOS check at the top of this function, which
// returned "not foreign" wholesale on Windows. That conflated the two questions
// and had a cost beyond tidiness: the whole guard family was inert on Windows, so
// every test of it was POSIX-only and the Windows CI job validated none of it,
// while the Windows behaviour itself was never written down anywhere -- it was
// whatever fell out of filepath.
//
// **Call this with the RAW argument.** Not a cleaned one, not a separator-
// converted one. This package has now been bitten four times by a primitive
// upstream of a guard deleting the evidence the guard looks for -- path.Clean
// twice, filepath.Rel once, and separator conversion once -- and the newest
// dialect is the most fragile of all: a leading "\\" converted to "/" stops
// being a Windows drive-relative root and becomes indistinguishable from an
// ordinary POSIX absolute path. Same string, different dialect, different
// answer. There is no chokepoint; every exported entry point classifies its own
// raw input.
//
// So one MCP call classifies the same string FIVE times when the path resolves,
// and three when it is refused -- measured, not estimated: ResolveFilePath here,
// the NormalizeFilePath it delegates to, then GetFileContext's foreign check, its
// rooted-path check, and the NormalizeFilePath inside that. A refusal short-
// circuits the rest. That is the design, not an oversight, and it is cheap:
// classifyPath is one pass over a path-length string plus the FieldsFunc slice it
// splits into, against a graph query. Collapsing a call is exactly how the
// chokepoint assumption comes back, so if a profiling pass ever questions it,
// hoist the KIND through the call chain rather than dropping a check.
//
// Keep the count honest when a guard is added or moved. It read "up to twice"
// until GetFileContext grew its rooted-path check, and a comment that undercounts
// its own call sites is the defect class this file exists to document. Counting
// by eye is how it drifted: an instrumented counter said five where a hand trace
// of the same code said four.
func foreignWindowsPath(p string) (string, bool) {
	kind, what := classifyPath(p)
	if !unresolvableHere(kind) {
		return "", false
	}
	// Every dialect the shipped policies refuse carries a descriptor, so this is
	// unreachable today. It guards the build-tag seam rather than a known input:
	// a future policy that refuses a kind classifyPath describes as "" would
	// otherwise produce "it names ;". Not worth a test -- asserting an outcome
	// no build can reach is how this package has previously pinned fictions.
	//
	// The wording deliberately differs from the out-of-project refusal in
	// GetFileContext, which says "a location outside this project". These are two
	// different guards and the message is the only thing that tells them apart in
	// a bug report: if this fallback ever fires and reads like that one, whoever
	// is debugging goes looking at the wrong check. It names its own provenance
	// instead -- a dialect this build refuses but does not describe.
	if what == "" {
		what = "a root this server cannot resolve"
	}
	return what, true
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
