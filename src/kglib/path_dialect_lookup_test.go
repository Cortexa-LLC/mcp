package kglib

import (
	"runtime"
	"testing"
)

// A Windows drive-relative root reaches the query as a plausible relative path
// unless something refuses it, and a repository with a matching top-level
// directory then answers with the WRONG FILE.
//
// The hostile precondition is the point of this test: the decoy is indexed at
// exactly the path the laundering produces, so a regression returns a confident
// wrong answer rather than merely nothing. A bare "it errored" assertion would
// wave that through.
//
// The leading-separator COUNT is deliberately varied. Three backslashes is how
// this was first reported, but the count was never what mattered -- one, three
// and four all launder identically, and only exactly two were ever caught, as a
// UNC root. Pinning several counts stops a fix that special-cases the reported
// one from passing.
func TestWindowsRootedPathIsRefusedNotLaundered(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a drive-relative root is resolvable on Windows")
	}
	store := setupTestStore(t)
	defer store.Close()

	indexedFile(t, store, "proj1", "src/kglib/search.go",
		map[string]string{"HybridSearch": "function"}, nil)
	indexedFile(t, store, "proj1", "Users/someone/project/src/kglib/search.go",
		map[string]string{"Decoy": "function"}, nil)

	const decoyID = "function:Users/someone/project/src/kglib/search.go:Decoy"

	for _, in := range []string{
		`\Users\someone\project\src\kglib\search.go`,
		`\\\Users\someone\project\src\kglib\search.go`,
		`\\\\Users\someone\project\src\kglib\search.go`,
		`\src\kglib\search.go`,
	} {
		got, err := store.GetFileContext("proj1", in)
		if err == nil {
			t.Errorf("GetFileContext(%q) answered with %d entities (%v); a path rooted on another machine's drive must be refused, not reinterpreted as project-relative",
				in, len(got), entityIDSet(got))
		}
		if entityIDSet(got)[decoyID] {
			t.Errorf("GetFileContext(%q) matched the laundered path — the wrong file, not no file", in)
		}
	}

	// Through the handler's own entry point as well, since that is the path a
	// real caller takes and ResolveFilePath cleans before NormalizeFilePath ever
	// runs.
	root := t.TempDir()
	for _, in := range []string{
		`\Users\someone\project\src\kglib\search.go`,
		`\\\Users\someone\project\src\kglib\search.go`,
	} {
		got, err := store.GetFileContext("proj1", ResolveFilePath(root, in))
		if err == nil {
			t.Errorf("GetFileContext(ResolveFilePath(%q)) answered with %d entities (%v); the refusal must survive resolution too",
				in, len(got), entityIDSet(got))
		}
		if entityIDSet(got)[decoyID] {
			t.Errorf("ResolveFilePath(%q) laundered onto the decoy", in)
		}
	}
}

// The bound, from both sides: the same shape of path gets opposite answers
// depending only on which dialect its separators are written in. Three forward
// slashes are a redundant POSIX separator and must resolve; three backslashes
// are a Windows drive-relative root and must be refused.
//
// Both halves are asserted together on purpose. A test that only checked the
// refusal would pass if the fix were widened to reject every rooted path, which
// would break the absolute-path resolution PR #35 established; a test that only
// checked the resolution would pass if the refusal were dropped. Neither
// mistake can hide here.
func TestSeparatorDialectDecidesTheAnswer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("both dialects are resolvable on Windows")
	}
	store := setupTestStore(t)
	defer store.Close()

	const root = "/Users/someone/project"
	indexedFile(t, store, "proj1", "src/kglib/search.go",
		map[string]string{"HybridSearch": "function"}, nil)
	indexedFile(t, store, "proj1", "Users/someone/project/src/kglib/search.go",
		map[string]string{"Decoy": "function"}, nil)

	// Forward slashes: an ordinary absolute path inside the project. Resolves,
	// and to the real file rather than the decoy.
	for _, in := range []string{
		"/Users/someone/project/src/kglib/search.go",
		"///Users/someone/project/src/kglib/search.go",
	} {
		got, err := store.GetFileContext("proj1", ResolveFilePath(root, in))
		if err != nil {
			t.Errorf("GetFileContext(ResolveFilePath(%q)) = %v; a POSIX-rooted path inside the project must still resolve", in, err)
			continue
		}
		if !entityIDSet(got)["function:src/kglib/search.go:HybridSearch"] {
			t.Errorf("ResolveFilePath(%q) did not reach the file it names; got %v", in, entityIDSet(got))
		}
	}

	// The same path, backslashed. Refused.
	for _, in := range []string{
		`\Users\someone\project\src\kglib\search.go`,
		`\\\Users\someone\project\src\kglib\search.go`,
	} {
		if _, err := store.GetFileContext("proj1", ResolveFilePath(root, in)); err == nil {
			t.Errorf("GetFileContext(ResolveFilePath(%q)) resolved; a backslash root is not filepath.IsAbs here, so nothing strips the project root from it and it must be refused rather than trimmed",
				in)
		}
	}

	// And exactly two is still a network root in either spelling -- narrowing
	// the rooted check must not swallow the UNC one.
	for _, in := range []string{
		"//fileserver/repo/a.go",
		`\\fileserver\repo\a.go`,
	} {
		if _, err := store.GetFileContext("proj1", ResolveFilePath(root, in)); err == nil {
			t.Errorf("GetFileContext(ResolveFilePath(%q)) resolved; exactly two separators is a host reference", in)
		}
	}
}

// The policy half of the split, asserted directly: off Windows, the three
// Windows-rooted dialects are unresolvable and the other two are not.
//
// Worth pinning separately from the lookup tests because this is the function
// the build tags select. If a future edit makes the POSIX build resolvable for
// a Windows dialect, the lookup tests above would fail with a confusing
// wrong-file message; this one fails saying which policy entry changed.
func TestPOSIXPolicyRefusesTheWindowsDialects(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("this pins the non-Windows policy")
	}
	for kind, want := range map[pathKind]bool{
		pathRelative:     false,
		pathPOSIXRoot:    false,
		pathWindowsRoot:  true,
		pathWindowsDrive: true,
		pathWindowsUNC:   true,
	} {
		if got := unresolvableHere(kind); got != want {
			t.Errorf("unresolvableHere(%v) = %v, want %v", kind, got, want)
		}
	}
}
