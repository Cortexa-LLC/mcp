package kglib

import (
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// indexedFile builds the shape the indexer writes for one file: a file node,
// the symbols it declares joined by CONTAINS, and the packages it imports
// joined by IMPORTS. Import entities are global, exactly as the indexer makes
// them — no path in the id, shared by every file importing them.
func indexedFile(t *testing.T, s *Store, projectID, path string, symbols map[string]string, imports []string) {
	t.Helper()

	fileID := "file:" + path
	if _, err := s.createEntityWithID(fileID, filepath.Base(path), "file", projectID); err != nil {
		t.Fatalf("create file entity %s: %v", fileID, err)
	}
	for name, kind := range symbols {
		id := kind + ":" + path + ":" + name
		if _, err := s.createEntityWithID(id, name, kind, projectID); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
		if err := s.CreateRelation(fileID, id, "CONTAINS", projectID); err != nil {
			t.Fatalf("link CONTAINS %s: %v", id, err)
		}
	}
	for _, imp := range imports {
		id := "import:" + imp
		if _, err := s.GetEntity(id, projectID); err != nil {
			if _, err := s.createEntityWithID(id, imp, "import", projectID); err != nil {
				t.Fatalf("create %s: %v", id, err)
			}
		}
		if err := s.CreateRelation(fileID, id, "IMPORTS", projectID); err != nil {
			t.Fatalf("link IMPORTS %s: %v", id, err)
		}
	}
}

func entityIDSet(entities []*Entity) map[string]bool {
	got := map[string]bool{}
	for _, e := range entities {
		got[e.ID] = true
	}
	return got
}

// The defect: the MCP tool passed its file argument to ListEntities, whose
// second parameter is an entity type. A real path matched no type, so every
// file in the graph returned nothing. This asserts the path actually selects
// that file's contents — and, because the old code would have returned the
// whole project for an unmatched filter, that it excludes the other file's.
func TestGetFileContextReturnsOneFilesContents(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	indexedFile(t, store, "proj1", "src/kglib/search.go",
		map[string]string{"HybridSearch": "function", "SearchConfig": "type"},
		[]string{"fmt", "sort"})
	indexedFile(t, store, "proj1", "src/kglib/elsewhere.go",
		map[string]string{"NotThisOne": "function"},
		[]string{"os"})

	got, err := store.GetFileContext("proj1", "src/kglib/search.go")
	if err != nil {
		t.Fatalf("GetFileContext: %v", err)
	}

	ids := entityIDSet(got)
	for _, want := range []string{
		"function:src/kglib/search.go:HybridSearch",
		"type:src/kglib/search.go:SearchConfig",
		"import:fmt",
		"import:sort",
	} {
		if !ids[want] {
			t.Errorf("missing %s from the file's context; got %v", want, ids)
		}
	}
	if ids["function:src/kglib/elsewhere.go:NotThisOne"] {
		t.Error("returned a symbol from another file: the path is not selecting")
	}
	if ids["import:os"] {
		t.Error("returned an import belonging only to another file")
	}
	if len(got) != 4 {
		t.Errorf("want exactly the 4 entities this file holds, got %d: %v", len(got), ids)
	}
}

// Imports are the reason this traverses edges instead of matching the id
// prefix "type:path:". An import entity is global and carries no path, so a
// prefix match would silently drop every import while looking correct for
// functions and types.
func TestGetFileContextIncludesSharedImports(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	indexedFile(t, store, "proj1", "a.go", map[string]string{"A": "function"}, []string{"fmt"})
	indexedFile(t, store, "proj1", "b.go", map[string]string{"B": "function"}, []string{"fmt"})

	for _, path := range []string{"a.go", "b.go"} {
		got, err := store.GetFileContext("proj1", path)
		if err != nil {
			t.Fatalf("GetFileContext(%s): %v", path, err)
		}
		if !entityIDSet(got)["import:fmt"] {
			t.Errorf("%s lost its shared import; a prefix match on the id would do exactly this", path)
		}
	}
}

// An empty path is the value the old handler produced from a missing argument,
// and the one ListEntities read as "no filter" before answering with the whole
// project. It must be an error, never a listing.
func TestGetFileContextRejectsEmptyPath(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	indexedFile(t, store, "proj1", "a.go", map[string]string{"A": "function"}, []string{"fmt"})

	got, err := store.GetFileContext("proj1", "")
	if err == nil {
		t.Fatalf("an empty path was accepted and returned %d entities; this is the whole-project dump", len(got))
	}
	if got != nil {
		t.Errorf("an empty path returned entities alongside its error: %v", entityIDSet(got))
	}
}

// A path the graph has never indexed is empty, not an error and not everything.
func TestGetFileContextUnknownFileIsEmpty(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	indexedFile(t, store, "proj1", "a.go", map[string]string{"A": "function"}, []string{"fmt"})

	got, err := store.GetFileContext("proj1", "never/indexed.go")
	if err != nil {
		t.Fatalf("an unindexed path should be empty, not an error: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("an unindexed path returned %d entities: %v", len(got), entityIDSet(got))
	}
}

// Another project's identically-named file must not leak through. The file id
// is the same string in both, so only the project_id filter separates them.
func TestGetFileContextIsScopedToItsProject(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	indexedFile(t, store, "proj1", "a.go", map[string]string{"Mine": "function"}, nil)
	indexedFile(t, store, "proj2", "a.go", map[string]string{"Theirs": "function"}, nil)

	got, err := store.GetFileContext("proj1", "a.go")
	if err != nil {
		t.Fatalf("GetFileContext: %v", err)
	}
	ids := entityIDSet(got)
	if ids["function:a.go:Theirs"] {
		t.Error("another project's entity leaked into this file's context")
	}
	if !ids["function:a.go:Mine"] {
		t.Errorf("lost this project's own entity; got %v", ids)
	}
}

func TestNormalizeFilePath(t *testing.T) {
	cases := map[string]string{
		"src/kglib/search.go":   "src/kglib/search.go",
		"./src/kglib/search.go": "src/kglib/search.go",
		"  src/a.go  ":          "src/a.go",
		"":                      "",
		"   ":                   "",
		// Interior "." and ".." segments. An id holds a clean path, so leaving
		// these in place would answer a valid path with silence -- the same
		// shape as the defect this file fixes, by a rarer route.
		"src/kglib/../kglib/search.go": "src/kglib/search.go",
		"src/./kglib/search.go":        "src/kglib/search.go",
		"./src/kglib/./search.go":      "src/kglib/search.go",
		// Cleans to ".", which names the project root rather than any file.
		".":  "",
		"./": "",
	}
	for in, want := range cases {
		if got := NormalizeFilePath(in); got != want {
			t.Errorf("NormalizeFilePath(%q) = %q, want %q", in, got, want)
		}
	}
}

// The rooted-no-volume dialect -- "/src/a.go", and "/" and "/.." with it -- is
// the one input family whose normalization depends on the HOST, so it is the
// one family the table above cannot hold.
//
// The reason is a policy table, not a code path: unresolvableHere is
// build-tagged, and on Windows it refuses pathPOSIXRoot because a leading
// separator with no volume behind it means "the root of the CURRENT drive",
// which is kg-process working-directory state rather than anything the request
// carries. NormalizeFilePath consults foreignWindowsPath first and short-circuits
// on a refused dialect, returning the string RAW -- untrimmed and unconverted --
// so that whoever inspects it next can still see which dialect arrived. Off
// Windows the same kind resolves, the short-circuit is not taken, and the
// leading separator is trimmed exactly as it always was.
//
// Asserted on BOTH hosts rather than skipped on Windows, which was the other
// option on the table. A skip would leave the Windows CI leg validating nothing
// about the function whose Windows behaviour this change alters -- the same
// blind-spot shape that let a separator defect live untested for months behind a
// fixture whose every path was a single segment. Both expectations are written
// out literally, neither derived from unresolvableHere: a test that asks
// production what to expect agrees with production by construction and cannot
// catch it changing.
//
// Shaped after TestWindowsPolicyRefusesTheVolumelessRoots in
// path_dialect_lookup_test.go, which this change split out the same way.
//
// This is a TEST-suite host-dependence, not a production one. Both entry points
// refuse a volumeless root before NormalizeFilePath is reached -- GetFileContext
// via foreignWindowsPath and then its classifyPath != pathRelative check, and
// ResolveFilePath via foreignWindowsPath -- so no caller outside this file can
// observe the raw string being returned.
func TestNormalizeFilePathRootedNoVolumeIsHostDependent(t *testing.T) {
	// Trimmed: this host can place a path rooted in its own filesystem.
	posix := map[string]string{
		"/src/kglib/search.go": "src/kglib/search.go",
		"/src/../src/a.go":     "src/a.go",
		"/":                    "",
		"/..":                  "",
	}
	// Raw: no volume, so nothing in the request places it, and the dialect is
	// refused with its spelling intact for the error message to name.
	windows := map[string]string{
		"/src/kglib/search.go": "/src/kglib/search.go",
		"/src/../src/a.go":     "/src/../src/a.go",
		"/":                    "/",
		"/..":                  "/..",
	}

	// Every input here must really be the dialect this test is about; otherwise
	// it would pin host-dependence for a kind that has none, and pass for the
	// wrong reason. Checked against classifyPath, which is host-independent by
	// construction, so this half asserts the same thing on both legs.
	for in := range posix {
		if kind, _ := classifyPath(in); kind != pathPOSIXRoot {
			t.Fatalf("classifyPath(%q) = %v, want pathPOSIXRoot: this test only covers the rooted-no-volume dialect", in, kind)
		}
	}

	want, why := posix, "off Windows the root is placeable, so it is trimmed"
	if runtime.GOOS == "windows" {
		want, why = windows, "on Windows the volumeless root is refused, so the raw string comes back"
	}
	for in, w := range want {
		if got := NormalizeFilePath(in); got != w {
			t.Errorf("NormalizeFilePath(%q) = %q, want %q (%s)", in, got, w, why)
		}
	}

	// The two halves must actually DISAGREE on every input. Without this, the
	// cheapest way to make a future failure go away is to copy one table over
	// the other, which would pass on both legs while asserting nothing about the
	// host split -- and on the POSIX leg would silently re-admit the laundering
	// this package spent three releases removing.
	for in := range posix {
		if posix[in] == windows[in] {
			t.Errorf("the two host expectations agree for %q (%q); then this test no longer pins any host-dependence", in, posix[in])
		}
	}
}

// A path that climbs out of the repo cannot match any id, since no id holds
// "..". It must stay unmatched rather than be cleaned into something that does.
func TestNormalizeFilePathKeepsAnEscapingPathUnmatchable(t *testing.T) {
	for _, in := range []string{"../outside.go", "../../etc/passwd", "src/../../outside.go"} {
		got := NormalizeFilePath(in)
		if !strings.HasPrefix(got, "..") {
			t.Errorf("NormalizeFilePath(%q) = %q, which no longer escapes; it must not be rewritten into a matchable path", in, got)
		}
	}
}

// The cleaning has to reach the store, not just the helper: a path with an
// interior ".." must find the file it names.
func TestGetFileContextResolvesInteriorSegments(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	indexedFile(t, store, "proj1", "src/kglib/search.go",
		map[string]string{"HybridSearch": "function"}, []string{"fmt"})

	for _, in := range []string{
		"src/kglib/search.go",
		"src/kglib/../kglib/search.go",
		"./src/kglib/search.go",
		"src/./kglib/search.go",
	} {
		got, err := store.GetFileContext("proj1", in)
		if err != nil {
			t.Fatalf("GetFileContext(%q): %v", in, err)
		}
		if !entityIDSet(got)["function:src/kglib/search.go:HybridSearch"] {
			t.Errorf("GetFileContext(%q) found nothing; got %v", in, entityIDSet(got))
		}
	}
}

// An agent that has just read a file holds its absolute path, while the graph
// holds only repo-relative ones. Without this the honest answer to a perfectly
// good path is an empty list.
func TestResolveFilePathStripsTheProjectRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX paths")
	}
	root := "/Users/me/Projects/mcp"

	if got := ResolveFilePath(root, "/Users/me/Projects/mcp/src/kglib/search.go"); got != "src/kglib/search.go" {
		t.Errorf("absolute path inside the project = %q, want src/kglib/search.go", got)
	}
	if got := ResolveFilePath(root, "src/kglib/search.go"); got != "src/kglib/search.go" {
		t.Errorf("a relative path should pass through, got %q", got)
	}
	// A path outside the project is wrong rather than reinterpretable: rewriting
	// it into "../.."-relative junk, or into something that happens to match,
	// would both be worse than finding nothing.
	//
	// This assertion used to contradict the sentence above it. It required
	// ResolveFilePath(root, "/etc/passwd") == "etc/passwd" -- exactly the
	// "something that happens to match" just called worse than nothing -- because
	// the ".." guard below declines to rewrite the path and then
	// NormalizeFilePath's unconditional TrimPrefix rewrote it anyway. Whoever
	// wrote it was reasoning about the "../.." half and did not notice the trim
	// doing the other half. The path is now returned AS GIVEN, root marker
	// included, which is what lets GetFileContext name it rather than answering
	// about a top-level "etc/".
	outside := "/etc/passwd"
	if got := ResolveFilePath(root, outside); got != outside {
		t.Errorf("a path outside the project = %q, want it unchanged as %q; trimming the root marker is what let it match an in-project lookalike", got, outside)
	}
	// Same rule where the root is unknown rather than known-not-to-contain it.
	// "Inside the project" is unestablished either way, and only an established
	// containment licenses stripping the marker.
	if got := ResolveFilePath("", "/Users/me/Projects/mcp/src/a.go"); got != "/Users/me/Projects/mcp/src/a.go" {
		t.Errorf("with no project root there is nothing to measure containment against, so the path must come back unchanged, got %q", got)
	}
}

// A Windows path reaching a POSIX server used to be answered with an empty
// result, which reads as "that file is not indexed" when the real problem is
// that the path describes a different machine. The caller cannot act on
// silence, so the drive prefix is now named.
func TestGetFileContextNamesAForeignWindowsPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a drive prefix is ordinary on Windows and filepath resolves it")
	}
	store := setupTestStore(t)
	defer store.Close()

	indexedFile(t, store, "proj1", "src/kglib/search.go",
		map[string]string{"HybridSearch": "function"}, nil)

	// The element that made the path unresolvable, not the wording around it:
	// asserting on the word "drive" pinned a phrasing rather than the property,
	// and broke when the message grew to cover UNC roots too.
	for in, want := range map[string]string{
		`C:\repo\src\kglib\search.go`: "C:",
		"C:/repo/src/kglib/search.go": "C:",
		`d:\repo\a.go`:                "d:",
		`\\fileserver\repo\a.go`:      "fileserver",
		"//fileserver/repo/a.go":      "fileserver",
	} {
		got, err := store.GetFileContext("proj1", in)
		if err == nil {
			t.Errorf("GetFileContext(%q) returned %d entities and no error; a path this server cannot resolve must say so, not read as an unindexed file",
				in, len(got))
			continue
		}
		if !strings.Contains(err.Error(), want) {
			t.Errorf("GetFileContext(%q) error does not name %q, the element that made it unresolvable: %v", in, want, err)
		}
	}
}

// The drive check must not swallow ordinary POSIX paths. A bare "C:foo" has no
// separator after the colon and is a legal filename, so it stays a lookup --
// one that finds nothing, which is the correct answer for a file nobody indexed.
func TestForeignWindowsPathLeavesOrdinaryPathsAlone(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX filenames")
	}
	for _, in := range []string{
		"src/kglib/search.go",
		"C:foo", // no separator after the colon: an ordinary filename
		"CC:/x", // two letters is not a drive
		"1:/x",  // not a letter
		"a/bc:/x",
	} {
		if drive, ok := foreignWindowsPath(in); ok {
			t.Errorf("foreignWindowsPath(%q) claimed drive %q; this is an ordinary path", in, drive)
		}
	}
	// Matched per element, not per position -- "./" and a preceding segment
	// both defeated an offset-0 check, and path.Clean then ate the drive.
	for _, in := range []string{
		`C:\x`, "C:/x", `z:\x`,
		"./C:/../foo", "a/../C:/../foo", "src/C:/x", `foo\C:\x`,
	} {
		if _, ok := foreignWindowsPath(in); !ok {
			t.Errorf("foreignWindowsPath(%q) missed a drive element", in)
		}
	}
}

// path.Clean has no concept of a volume name, so a ".." immediately after the
// drive root used to consume the drive prefix before the guard could see it:
// Clean("C:/../src/kglib/search.go") is "src/kglib/search.go". That does not
// merely lose the evidence -- it names a REAL indexed file, so the caller got a
// confident answer about a local file for a path describing another machine.
//
// Driven through ResolveFilePath as well as GetFileContext, because the MCP
// handler normalizes first and a guard downstream of that would inspect an
// already-cleaned path.
func TestGetFileContextCatchesADriveSwallowedByClean(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a drive prefix is ordinary on Windows")
	}
	store := setupTestStore(t)
	defer store.Close()

	indexedFile(t, store, "proj1", "src/kglib/search.go",
		map[string]string{"HybridSearch": "function"}, nil)

	for _, in := range []string{
		"C:/../src/kglib/search.go",
		"C:/../foo",
		"C:/../../src/kglib/search.go",
		"c:/../src/kglib/search.go",
	} {
		// Direct.
		got, err := store.GetFileContext("proj1", in)
		if err == nil {
			t.Errorf("GetFileContext(%q) answered with %d entities instead of naming the drive prefix; Clean ate it",
				in, len(got))
		}
		// Through the handler's own path, which normalizes first.
		resolved := ResolveFilePath("/Users/someone/project", in)
		got, err = store.GetFileContext("proj1", resolved)
		if err == nil {
			t.Errorf("GetFileContext(ResolveFilePath(%q)) = %q answered with %d entities; the guard must survive the handler's normalization",
				in, resolved, len(got))
		}
	}
}

// The guard must not be bought by disabling cleaning for everyone: ordinary
// interior ".." must still resolve.
func TestCleaningStillAppliesToOrdinaryPaths(t *testing.T) {
	if got := NormalizeFilePath("src/kglib/../kglib/search.go"); got != "src/kglib/search.go" {
		t.Errorf("ordinary interior .. no longer cleaned: got %q", got)
	}
	if got := NormalizeFilePath("./src/./a.go"); got != "src/a.go" {
		t.Errorf("ordinary cleaning regressed: got %q", got)
	}
}

// An offset-0 check was defeated by anything preceding the drive letter, and
// path.Clean then consumed it: "./C:/../src/kglib/search.go" cleaned to
// "src/kglib/search.go", a real indexed file, so the caller got a confident
// answer about a local file for a path naming another machine. A leading "./"
// is expected input here by NormalizeFilePath's own documentation, so this was
// not exotic.
func TestGetFileContextCatchesADrivePrecededByAnotherElement(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a drive prefix is ordinary on Windows")
	}
	store := setupTestStore(t)
	defer store.Close()

	indexedFile(t, store, "proj1", "src/kglib/search.go",
		map[string]string{"HybridSearch": "function"}, nil)

	for _, in := range []string{
		"./C:/../foo",
		"./C:/../src/kglib/search.go",
		"a/../C:/../foo",
		"a/../C:/../src/kglib/search.go",
		"src/C:/x",
	} {
		got, err := store.GetFileContext("proj1", in)
		if err == nil {
			t.Errorf("GetFileContext(%q) answered with %d entities; a drive element preceded by another element must still be caught",
				in, len(got))
		}
		resolved := ResolveFilePath("/Users/someone/project", in)
		got, err = store.GetFileContext("proj1", resolved)
		if err == nil {
			t.Errorf("GetFileContext(ResolveFilePath(%q)) = %q answered with %d entities; the guard must survive the handler's normalization",
				in, resolved, len(got))
		}
	}
}

// Three separate cleaning primitives have eaten the drive evidence in turn --
// path.Clean at offset 0, path.Clean behind a preceding element, and
// filepath.Rel inside ResolveFilePath. The rule they share is that ANY path
// primitive upstream of the check can delete what the check looks for, so this
// covers every exported entry point against every input family at once rather
// than adding one case per primitive discovered.
//
// filepath.Rel is the one that bit hardest: it cleans both arguments as its
// first step, so for an absolute input the drive is structurally gone before
// NormalizeFilePath is ever called, and what it resolves to is a REAL indexed
// file rather than nothing.
func TestDriveElementSurvivesEveryEntryPoint(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a drive element is ordinary on Windows")
	}
	store := setupTestStore(t)
	defer store.Close()

	const root = "/Users/someone/project"
	indexedFile(t, store, "proj1", "src/kglib/search.go",
		map[string]string{"HybridSearch": "function"}, nil)

	inputs := []string{
		// Bare, at offset 0.
		"C:/../src/kglib/search.go",
		`C:\repo\src\kglib\search.go`,
		// Behind a preceding element.
		"./C:/../src/kglib/search.go",
		"a/../C:/../src/kglib/search.go",
		"src/C:/x",
		// Absolute, so ResolveFilePath routes through filepath.Rel.
		root + "/C:/../src/kglib/search.go",
		root + "/a/../C:/../src/kglib/search.go",
		root + "/C:/../foo",
		root + "/src/C:/x",
	}

	for _, in := range inputs {
		t.Run(in, func(t *testing.T) {
			// Entry point 1: the raw string, as a direct caller passes it.
			if _, ok := foreignWindowsPath(filepath.ToSlash(strings.TrimSpace(in))); !ok {
				t.Errorf("foreignWindowsPath missed the drive in the raw input")
			}
			// Entry point 2: GetFileContext directly.
			if got, err := store.GetFileContext("proj1", in); err == nil {
				t.Errorf("GetFileContext answered with %d entities instead of naming the drive", len(got))
			}
			// Entry point 3: the MCP handler's own route, ResolveFilePath first.
			resolved := ResolveFilePath(root, in)
			if _, ok := foreignWindowsPath(resolved); !ok {
				t.Errorf("ResolveFilePath returned %q, with the drive cleaned away", resolved)
			}
			if got, err := store.GetFileContext("proj1", resolved); err == nil {
				t.Errorf("GetFileContext(ResolveFilePath(...)) = %q answered with %d entities", resolved, len(got))
			}
		})
	}
}

// The guard must not swallow the ordinary absolute path it exists to support:
// an agent that has just read a file passes one, and it must still resolve.
func TestOrdinaryAbsolutePathStillResolves(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX paths")
	}
	store := setupTestStore(t)
	defer store.Close()

	const root = "/Users/someone/project"
	indexedFile(t, store, "proj1", "src/kglib/search.go",
		map[string]string{"HybridSearch": "function"}, nil)

	for _, in := range []string{
		root + "/src/kglib/search.go",
		root + "/src/kglib/../kglib/search.go",
		"src/kglib/search.go",
	} {
		got, err := store.GetFileContext("proj1", ResolveFilePath(root, in))
		if err != nil {
			t.Fatalf("GetFileContext(ResolveFilePath(%q)): %v", in, err)
		}
		if !entityIDSet(got)["function:src/kglib/search.go:HybridSearch"] {
			t.Errorf("ordinary path %q no longer resolves; got %v", in, entityIDSet(got))
		}
	}
}

// The fourth input family, and the one every test above missed: a Windows RELATIVE
// path, with no drive letter to trip the drive check.
//
// filepath.ToSlash converts the LOCAL separator, so on a POSIX host it does nothing,
// and the "path" package does not treat "\" as a separator either -- so the whole
// backslash string survived as one opaque element, matched no id, and was answered
// with no entities and no error. Silence, for a path naming a real indexed file.
//
// Resolving it beats refusing it: the caller gets the file they meant.
func TestBackslashPathWithoutDriveResolves(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	indexedFile(t, store, "proj1", "src/kglib/search.go",
		map[string]string{"HybridSearch": "function"}, []string{"fmt"})

	for _, in := range []string{
		`src\kglib\search.go`,
		`src\kglib\..\kglib\search.go`,
		`.\src\kglib\search.go`,
	} {
		got, err := store.GetFileContext("proj1", in)
		if err != nil {
			t.Fatalf("GetFileContext(%q): %v", in, err)
		}
		if !entityIDSet(got)["function:src/kglib/search.go:HybridSearch"] {
			t.Errorf("GetFileContext(%q) found nothing; a Windows relative path must reach the file it names, got %v",
				in, entityIDSet(got))
		}
	}
}

func TestToSlashAnyHostConvertsRegardlessOfHost(t *testing.T) {
	cases := map[string]string{
		`src\kglib\search.go`: "src/kglib/search.go",
		`\repo\src\a.go`:      "/repo/src/a.go",
		"src/kglib/search.go": "src/kglib/search.go",
		`C:\repo\a.go`:        "C:/repo/a.go",
		`mixed/sep\here.go`:   "mixed/sep/here.go",
	}
	for in, want := range cases {
		if got := toSlashAnyHost(in); got != want {
			t.Errorf("toSlashAnyHost(%q) = %q, want %q", in, got, want)
		}
	}
}

// A drive-bearing backslash path must still be REFUSED rather than translated: the
// drive names a machine, which no amount of separator fixing makes local.
func TestBackslashPathWithDriveIsStillRefused(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a drive element is ordinary on Windows")
	}
	store := setupTestStore(t)
	defer store.Close()

	indexedFile(t, store, "proj1", "src/kglib/search.go",
		map[string]string{"HybridSearch": "function"}, nil)

	for _, in := range []string{`C:\repo\src\kglib\search.go`, `C:\..\src\kglib\search.go`} {
		if got, err := store.GetFileContext("proj1", in); err == nil {
			t.Errorf("GetFileContext(%q) answered with %d entities; a drive element must still be refused after separator conversion",
				in, len(got))
		}
	}
}

// Fifth input family: a Windows UNC path, which names a HOST and has no drive
// letter to trip either earlier check.
//
// This one was the worst-behaved, and the separator conversion is what made it
// so: "\\fileserver\repo\a.go" converts to "//fileserver/repo/a.go", path.Clean
// collapses the doubled separator to "/fileserver/repo/a.go", and the leading
// slash is trimmed as an absolute marker -- leaving "fileserver/repo/a.go", an
// ordinary-looking relative path with the host silently demoted to a directory.
// Every other family merely failed to match; this one fabricates a plausible
// path, so it is the only one that could match the WRONG file rather than none.
func TestUNCPathIsRefusedRatherThanCollapsed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("UNC is resolvable on Windows")
	}
	store := setupTestStore(t)
	defer store.Close()

	// The trap concretely: a repo with a top-level directory sharing the host's
	// name would otherwise be matched for a path naming another machine.
	indexedFile(t, store, "proj1", "fileserver/repo/a.go",
		map[string]string{"Decoy": "function"}, nil)
	indexedFile(t, store, "proj1", "src/kglib/search.go",
		map[string]string{"HybridSearch": "function"}, nil)

	for _, in := range []string{
		`\\fileserver\repo\a.go`,
		"//fileserver/repo/a.go",
		`\\fileserver\repo\src\kglib\search.go`,
	} {
		got, err := store.GetFileContext("proj1", in)
		if err == nil {
			t.Errorf("GetFileContext(%q) answered with %d entities (%v); a UNC path names another machine and must be refused, not collapsed into a relative path",
				in, len(got), entityIDSet(got))
		}
	}

	// And specifically: the decoy must never be returned for the UNC path.
	got, _ := store.GetFileContext("proj1", `\\fileserver\repo\a.go`)
	if entityIDSet(got)["function:fileserver/repo/a.go:Decoy"] {
		t.Error("a UNC path matched a real local file whose top directory happened to share the host name — the wrong file, not no file")
	}
}

// A doubled separator mid-path is not a UNC root and must still resolve: only a
// LEADING one names a host.
func TestInteriorDoubleSeparatorStillResolves(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	indexedFile(t, store, "proj1", "src/kglib/search.go",
		map[string]string{"HybridSearch": "function"}, nil)

	for _, in := range []string{"src//kglib/search.go", `src\\kglib\search.go`} {
		got, err := store.GetFileContext("proj1", in)
		if err != nil {
			t.Fatalf("GetFileContext(%q): %v", in, err)
		}
		if !entityIDSet(got)["function:src/kglib/search.go:HybridSearch"] {
			t.Errorf("GetFileContext(%q) found nothing; only a LEADING double separator is a UNC root, got %v",
				in, entityIDSet(got))
		}
	}
}

// The seventh member of the family, and the first where the GUARD is the bug
// rather than a cleaning primitive: the UNC check refused two-or-more leading
// slashes while its own comment claimed exactly two.
//
// POSIX reserves only a leading "//"; three or more is specified to mean a single
// slash, and path.Clean collapses it that way. So "///Users/someone/project/..."
// is an ordinary absolute path carrying one redundant slash -- what naive joining
// produces -- and it must resolve, not be refused as another machine.
//
// Both sides of the threshold are asserted here. Widening the check back to
// two-or-more breaks the resolve cases; deleting it outright breaks the refusal
// case. A test that only checked one side would call either mistake a pass.
func TestExtraLeadingSlashesResolveButTwoIsStillAUNCRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("UNC is resolvable on Windows")
	}
	store := setupTestStore(t)
	defer store.Close()

	const root = "/Users/someone/project"
	indexedFile(t, store, "proj1", "src/kglib/search.go",
		map[string]string{"HybridSearch": "function"}, nil)
	// The hostile precondition: if the extra slashes were merely collapsed and the
	// absolute path trimmed of its leading separator instead of being made relative
	// to the root, THIS is the file that would answer. Indexing it means a regression
	// returns the wrong file rather than nothing, which a bare "found something"
	// assertion would wave through.
	indexedFile(t, store, "proj1", "Users/someone/project/src/kglib/search.go",
		map[string]string{"Decoy": "function"}, nil)

	for _, in := range []string{
		"///Users/someone/project/src/kglib/search.go",
		"////Users/someone/project/src/kglib/search.go",
		// Slash forms only. A backslash absolute path ("\\\\\\Users\\...") is NOT
		// filepath.IsAbs on a POSIX host, so projectRoot is never stripped from it
		// and it lands on the decoy -- a pre-existing consequence of this file's
		// standing rule that absoluteness is decided by the server's GOOS, not of
		// the UNC threshold under test here. Out of scope for this fix; asserting
		// either answer for it would pin behaviour the reviewer did not ask for.
	} {
		got, err := store.GetFileContext("proj1", ResolveFilePath(root, in))
		if err != nil {
			t.Errorf("GetFileContext(ResolveFilePath(%q)) = %v; three or more leading slashes mean a single one, so this is an ordinary absolute path and must resolve",
				in, err)
			continue
		}
		if !entityIDSet(got)["function:src/kglib/search.go:HybridSearch"] {
			t.Errorf("ResolveFilePath(%q) did not reach the file it names; got %v", in, entityIDSet(got))
		}
		if entityIDSet(got)["function:Users/someone/project/src/kglib/search.go:Decoy"] {
			t.Errorf("ResolveFilePath(%q) matched the laundered absolute path instead of the root-relative one — the wrong file, not no file",
				in)
		}
	}

	// And exactly two is still a host reference, not a slash to collapse.
	if _, err := store.GetFileContext("proj1", ResolveFilePath(root, "//Users/someone/project/src/kglib/search.go")); err == nil {
		t.Error("exactly two leading slashes must still be refused as a UNC root; narrowing the check must not delete it")
	}
}
