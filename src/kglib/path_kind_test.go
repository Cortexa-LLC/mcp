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
	} {
		_, what := classifyPath(in)
		if !strings.Contains(what, want) {
			t.Errorf("classifyPath(%q) descriptor %q does not name %q", in, what, want)
		}
	}
	// A resolvable dialect gets no descriptor: there is nothing to report.
	for _, in := range []string{"src/a.go", "/src/a.go", `src\a.go`} {
		if _, what := classifyPath(in); what != "" {
			t.Errorf("classifyPath(%q) described %q for a resolvable path", in, what)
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
