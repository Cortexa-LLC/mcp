package kglib

import (
	"strings"
	"testing"
)

// classifyPath is host-independent by construction, so these run and mean the
// same thing on every host -- unlike the guard family this replaced, which went
// inert on Windows and left the Windows CI job validating none of it.
func TestClassifyPathDialects(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want pathKind
	}{
		// Relative in either dialect. A backslash-separated relative path
		// resolves rather than being refused: there is no root to be wrong about.
		{"src/kglib/search.go", pathRelative},
		{`src\kglib\search.go`, pathRelative},
		{"search.go", pathRelative},
		{"", pathRelative},
		{"./src/a.go", pathRelative},
		// Rooted in the server's own dialect.
		{"/src/kglib/search.go", pathPOSIXRoot},
		{"///Users/someone/x.go", pathPOSIXRoot},
		{"////x.go", pathPOSIXRoot},
		// Rooted in Windows' dialect, no drive. The count does not matter; only
		// that it is a backslash and is not exactly two.
		{`\src\kglib\search.go`, pathWindowsRoot},
		{`\\\Users\someone\x.go`, pathWindowsRoot},
		{`\\\\Users\someone\x.go`, pathWindowsRoot},
		// Exactly two separators is a network root, in either spelling.
		{`\\fileserver\repo\a.go`, pathWindowsUNC},
		{"//fileserver/repo/a.go", pathWindowsUNC},
		// A drive element anywhere, which beats every other classification.
		{`C:\repo\a.go`, pathWindowsDrive},
		{"C:/repo/a.go", pathWindowsDrive},
		{"./C:/../foo", pathWindowsDrive},
		{"a/../C:/../foo", pathWindowsDrive},
		{`\\host\C:\x`, pathWindowsDrive},
	} {
		got, _ := classifyPath(tc.in)
		if got != tc.want {
			t.Errorf("classifyPath(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// The descriptor names the offending part, because that is what a caller needs
// in order to fix their input. Asserted as containment of the element, never as
// the surrounding wording -- an earlier test in this package pinned the literal
// word "drive" and broke the moment the message grew to cover a second kind.
func TestClassifyPathNamesTheOffendingPart(t *testing.T) {
	for in, want := range map[string]string{
		`C:\repo\a.go`:           "C:",
		"d:/repo/a.go":           "d:",
		`\\fileserver\repo\a.go`: "fileserver",
		"//fileserver/repo/a.go": "fileserver",
		`\src\a.go`:              `\`,
		`\\\Users\someone\x.go`:  `\`,
		// Described too, though a POSIX host resolves it: the descriptor is a
		// property of the string, and Windows refuses this dialect because a
		// leading separator with no volume behind it names the root of whichever
		// drive the process is on. The earlier rule here was "a resolvable
		// dialect gets no descriptor", which tied a property of the string to a
		// property of a host and left the Windows refusal with nothing to name.
		"/src/a.go": "/",
	} {
		_, what := classifyPath(in)
		if !strings.Contains(what, want) {
			t.Errorf("classifyPath(%q) descriptor %q does not name %q", in, what, want)
		}
	}
	// Only a RELATIVE path gets no descriptor: it has no root to report. That is
	// the line, and it is host-independent -- which "resolvable" was not.
	for _, in := range []string{"src/a.go", `src\a.go`, "src/kglib/../kglib/a.go"} {
		if _, what := classifyPath(in); what != "" {
			t.Errorf("classifyPath(%q) described %q for a path with no root at all", in, what)
		}
	}
}

// A bare "C:foo" is a legal POSIX filename -- the colon is not followed by a
// separator, so the element is not a bare drive. Guard against the drive check
// being widened into "any element containing a colon".
func TestDriveCheckLeavesOrdinaryNamesAlone(t *testing.T) {
	for _, in := range []string{"C:foo", "src/C:foo", "notes:2026.md", "a/b:c/d.go"} {
		if kind, what := classifyPath(in); kind == pathWindowsDrive {
			t.Errorf("classifyPath(%q) called it a drive (%q); a colon not followed by a separator is an ordinary filename", in, what)
		}
	}
}

// The mixed-separator boundary, which is the one classification in this file
// decided by a judgement rather than by a fact about the string, and so the one
// that needed pinning rather than merely documenting.
//
// A two-separator lead is a network root in EVERY spelling, mixed pairs
// included, because classifyPath tests the leading-separator count before it
// looks at the first byte. Pinned from both sides: a lead of one is still a root
// in its own dialect however the REMAINDER is separated, so it is only the
// leading run that decides, and a mixed remainder must not drag a path into the
// UNC case.
func TestClassifyPathMixedSeparatorBoundary(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want pathKind
	}{
		// Exactly two, mixed either way round.
		{`/\Users\someone\x.go`, pathWindowsUNC},
		{`\/Users/someone/x.go`, pathWindowsUNC},
		// One separator: the leading run decides, and a mixed remainder does not
		// promote it. Without this half the test would still pass if the UNC case
		// were widened to "contains both separators".
		{`/Users\someone\x.go`, pathPOSIXRoot},
		{`\Users/someone/x.go`, pathWindowsRoot},
		// Three, mixed: not two, so it falls to the first byte's dialect -- the
		// other side of the count rule.
		{`//\Users\someone\x.go`, pathPOSIXRoot},
		{`\\/Users/someone/x.go`, pathWindowsRoot},
	} {
		if got, _ := classifyPath(tc.in); got != tc.want {
			t.Errorf("classifyPath(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}

	// The descriptor for a mixed pair names the host element, not the separator
	// spelling: the element is what a caller has to change.
	for _, in := range []string{`/\fileserver\repo\a.go`, `\/fileserver/repo/a.go`} {
		if _, what := classifyPath(in); !strings.Contains(what, "fileserver") {
			t.Errorf("classifyPath(%q) descriptor %q does not name the host element", in, what)
		}
	}
}
