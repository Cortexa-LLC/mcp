package kglib

import (
	"runtime"
	"strings"
	"testing"
)

// The eighth member of the path family, and the first reachable with no Windows
// dialect involved at all: an absolute path OUTSIDE the project was answered with
// an in-project lookalike.
//
// ResolveFilePath's ".." guard correctly declines to rewrite such a path --
// filepath.Rel("/Users/someone/project", "/etc/config.go") returns
// "../../../etc/config.go" with a NIL error, so the error check catches nothing
// and the ".." test is what refuses it -- and then NormalizeFilePath's
// unconditional strings.TrimPrefix(p, "/") rewrote it anyway, one function later.
// A guard and its undoing, four lines apart.
//
// The hostile precondition is a repository with a top-level "etc/", which is
// ordinary. Without the decoy below a regression answers with nothing and a bare
// "found something" assertion waves it through; with it, a regression answers
// with the WRONG FILE, which is the outcome worth failing on.
func TestAnAbsolutePathOutsideTheProjectIsRefusedNotLaundered(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX-rooted paths are not filepath.IsAbs on Windows, so nothing strips the root from them there; see path_policy_windows.go")
	}
	store := setupTestStore(t)
	defer store.Close()

	const root = "/Users/someone/project"
	indexedFile(t, store, "proj1", "src/kglib/search.go",
		map[string]string{"HybridSearch": "function"}, nil)
	// The decoy: the exact id the laundered form produces. "/etc/config.go" minus
	// its root marker is "etc/config.go", and a repository with a top-level "etc/"
	// has that file indexed for real.
	indexedFile(t, store, "proj1", "etc/config.go",
		map[string]string{"Decoy": "function"}, nil)

	got, err := store.GetFileContext("proj1", ResolveFilePath(root, "/etc/config.go"))
	if err == nil {
		t.Errorf("GetFileContext(ResolveFilePath(%q, %q)) resolved to %v; a path outside the project must be named, not reinterpreted as project-relative",
			root, "/etc/config.go", entityIDSet(got))
	} else if !strings.Contains(err.Error(), "outside this project") {
		t.Errorf("refused, but the message does not say what is wrong with the path: %v", err)
	}
	if entityIDSet(got)["function:etc/config.go:Decoy"] {
		t.Error("an out-of-project absolute path matched a real in-project file whose path happened to share its tail — the wrong file, not no file")
	}
}

// The other side of the same bound, and the reason the check keys on the ROOT
// MARKER rather than on where the path appears to point.
//
// Three things must keep resolving: an absolute path inside the project (Rel
// strips the root), the ordinary relative form, and -- the one a careless fix
// breaks -- a legitimate relative path spelled with the same letters as the
// laundered form. "etc/config.go" is a real file in this repository and naming it
// must work; it is only "/etc/config.go", with the marker, that names somewhere
// else. A fix that refused on content instead of on rootedness would pass the
// refusal test above and break this one.
func TestRootednessDecidesTheRefusalNotTheLetters(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX-rooted paths are not filepath.IsAbs on Windows")
	}
	store := setupTestStore(t)
	defer store.Close()

	const root = "/Users/someone/project"
	indexedFile(t, store, "proj1", "src/kglib/search.go",
		map[string]string{"HybridSearch": "function"}, nil)
	indexedFile(t, store, "proj1", "etc/config.go",
		map[string]string{"Decoy": "function"}, nil)

	for _, tc := range []struct {
		in   string
		want string
	}{
		{"/Users/someone/project/src/kglib/search.go", "function:src/kglib/search.go:HybridSearch"},
		{"src/kglib/search.go", "function:src/kglib/search.go:HybridSearch"},
		{"etc/config.go", "function:etc/config.go:Decoy"},
	} {
		got, err := store.GetFileContext("proj1", ResolveFilePath(root, tc.in))
		if err != nil {
			t.Errorf("GetFileContext(ResolveFilePath(%q)) = %v; this path is inside the project and must resolve", tc.in, err)
			continue
		}
		if !entityIDSet(got)[tc.want] {
			t.Errorf("GetFileContext(ResolveFilePath(%q)) did not reach %s; got %v", tc.in, tc.want, entityIDSet(got))
		}
	}
}

// GetFileContext has no projectRoot, so it cannot tell an in-project root from an
// out-of-project one -- it refuses every rooted path and says so. That is not a
// narrowing: the MCP handler calls ResolveFilePath first, which strips the root
// from the paths that are inside the project, so the only rooted paths that
// reach here are ones ResolveFilePath declined to place or ones that never went
// through it.
//
// Pinned separately from the pair above because it is the half that holds when
// the caller is a library consumer rather than the tool, and because "refuse what
// you cannot verify" is the property, not "refuse what ResolveFilePath handed
// back".
func TestGetFileContextRefusesAnyRootedPath(t *testing.T) {
	store := setupTestStore(t)
	defer store.Close()

	indexedFile(t, store, "proj1", "src/kglib/search.go",
		map[string]string{"HybridSearch": "function"}, nil)

	for _, in := range []string{
		"/src/kglib/search.go",
		"/Users/someone/project/src/kglib/search.go",
	} {
		if _, err := store.GetFileContext("proj1", in); err == nil {
			t.Errorf("GetFileContext(%q) resolved; with no project root to measure against, a rooted path cannot be shown to name a file in this graph and must be refused rather than trimmed", in)
		}
	}
	// And the relative form of the same file still resolves, so the check is on
	// the root marker and not on the path's contents.
	got, err := store.GetFileContext("proj1", "src/kglib/search.go")
	if err != nil {
		t.Fatalf("the relative form must resolve: %v", err)
	}
	if !entityIDSet(got)["function:src/kglib/search.go:HybridSearch"] {
		t.Errorf("the relative form did not reach the file it names; got %v", entityIDSet(got))
	}
}
