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

// The Windows half of the policy, as a table rather than a blanket claim.
//
// It used to assert that NOTHING is refused on Windows, which was true of the
// code and wrong about the platform: the two no-volume dialects were not refused
// AND not resolved either -- they were laundered into project-relative paths by
// NormalizeFilePath's leading-separator trim. The split here is on whether the
// path carries a volume, which is the only thing that decides whether filepath
// can place it without consulting process state.
//
// Pinned as the mirror of TestPOSIXPolicyRefusesTheWindowsDialects so that an
// edit to either file fails saying which policy entry changed, rather than
// surfacing as a confusing wrong-file message from a lookup test. Note the two
// tables are NOT the same shape: pathPOSIXRoot is resolvable off Windows and
// refused on it, which is the one entry that differs by host and the reason this
// pair cannot be collapsed into one host-independent assertion.
func TestWindowsPolicyRefusesTheVolumelessRoots(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("this pins the Windows policy")
	}
	for kind, want := range map[pathKind]bool{
		pathRelative:     false,
		pathWindowsDrive: false,
		pathWindowsUNC:   false,
		pathWindowsRoot:  true,
		pathPOSIXRoot:    true,
	} {
		if got := unresolvableHere(kind); got != want {
			t.Errorf("unresolvableHere(%v) = %v, want %v", kind, got, want)
		}
	}
}

// HOW a path is resolved on Windows, not merely that it is -- because the
// comment on unresolvableHere has twice claimed the wrong mechanism, and
// "it resolved" cannot tell two mechanisms apart.
//
// The split is the VOLUME. A drive element or a UNC host gives volumeNameLen > 0,
// so filepath.IsAbs is true, ResolveFilePath enters its filepath.Rel branch and
// strips the project root. A drive-relative root and a POSIX-rooted path have
// volumeNameLen 0 -- no drive letter, and not two leading separators -- so IsAbs
// is FALSE for both, Rel never runs, and nothing in filepath can place them: on
// Windows they mean "the root of the current drive", which is process state. They
// are now refused.
//
// Asserted from both sides in one test on purpose. The refusal half alone would
// pass if filepath.Rel stopped working entirely and every dialect were refused;
// the Rel half alone would pass if the refusal were dropped and the trim came
// back. Neither mistake can hide here, and only the contrast distinguishes the
// two mechanisms -- which is what the comment got wrong twice.
//
// This test previously asserted the laundering: it required
// ResolveFilePath(root, `\Users\someone\project\src\kglib\search.go`) to equal
// "Users/someone/project/src/kglib/search.go", the project root intact and the
// string handed to the query as though it were relative. It recorded that as
// current-not-desirable behaviour, in a comment, which is how a test comes to
// protect a defect -- see the eighth entry in this package's catalogue of test
// defects. The assertion is now the opposite.
func TestWindowsVolumelessRootIsRefusedNotTrimmed(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("this pins the Windows resolution path")
	}
	store := setupTestStore(t)
	defer store.Close()

	const root = `C:\Users\someone\project`
	indexedFile(t, store, "proj1", "src/kglib/search.go",
		map[string]string{"HybridSearch": "function"}, nil)
	// The hostile precondition, and the whole reason this is worth refusing: the
	// laundered form names a real file. A regression returns THIS one.
	indexedFile(t, store, "proj1", "Users/someone/project/src/kglib/search.go",
		map[string]string{"Decoy": "function"}, nil)

	// Refused: no volume, so nothing can place them from the request alone.
	for _, in := range []string{
		`\Users\someone\project\src\kglib\search.go`,
		"/Users/someone/project/src/kglib/search.go",
		`\src\kglib\search.go`,
		"/src/kglib/search.go",
	} {
		resolved := ResolveFilePath(root, in)
		got, err := store.GetFileContext("proj1", resolved)
		if err == nil {
			t.Errorf("GetFileContext(ResolveFilePath(%q, %q) = %q) resolved to %v; a root with no volume names the current drive, which is process state, and must be refused rather than trimmed into a project-relative path",
				root, in, resolved, entityIDSet(got))
		}
		if entityIDSet(got)["function:Users/someone/project/src/kglib/search.go:Decoy"] {
			t.Errorf("ResolveFilePath(%q, %q) matched the laundered path — the wrong file, not no file", root, in)
		}
	}

	// Resolved by filepath.Rel -- the mechanism the four above do NOT get. A drive
	// element gives volumeNameLen 2 with a separator behind it, so IsAbs is true
	// and the Rel branch runs.
	for _, in := range []string{
		`C:\Users\someone\project\src\kglib\search.go`,
		"C:/Users/someone/project/src/kglib/search.go",
	} {
		const want = "src/kglib/search.go"
		if got := ResolveFilePath(root, in); got != want {
			t.Errorf("ResolveFilePath(%q, %q) = %q, want %q; a drive-rooted path IS filepath.IsAbs here, so Rel strips the project root from it",
				root, in, got, want)
		}
		got, err := store.GetFileContext("proj1", ResolveFilePath(root, in))
		if err != nil {
			t.Errorf("GetFileContext(ResolveFilePath(%q)) = %v; a drive-rooted path inside the project must still resolve", in, err)
			continue
		}
		if !entityIDSet(got)["function:src/kglib/search.go:HybridSearch"] {
			t.Errorf("ResolveFilePath(%q) did not reach the file it names; got %v", in, entityIDSet(got))
		}
	}

	// And the second Rel-resolved dialect: a UNC root starts with two separators,
	// which IsAbs accepts outright.
	const uncRoot = `\\fileserver\repo`
	if got, want := ResolveFilePath(uncRoot, uncRoot+`\a.go`), "a.go"; got != want {
		t.Errorf("ResolveFilePath(%q, %q) = %q, want %q; a UNC root is filepath.IsAbs here too",
			uncRoot, uncRoot+`\a.go`, got, want)
	}
}
