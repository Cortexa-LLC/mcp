package kglib

import "strings"

// pathKind is the DIALECT a raw path string is written in: a property of the
// string, decided by inspecting it, with no reference to the host.
//
// Splitting dialect from host is the point of this file, and it is worth stating
// why the obvious alternative is wrong. The tempting shape is one path handler
// per GOOS, selected with build tags, so that a POSIX build parses POSIX paths
// and a Windows build parses Windows paths. That bakes in exactly the assumption
// every defect in this package has come from: that the path a caller sent is
// written in the dialect of the machine that received it. It is not. This is a
// server; an agent on Windows can query a graph indexed and served on Linux, and
// "C:\repo\src\a.go" is a thing a POSIX build must RECOGNISE in order to refuse
// it. A per-GOOS parser cannot recognise a dialect it was not compiled for, so
// it answers such a path with silence or, worse, with the wrong file.
//
// So the split is in two parts, not one:
//
//   - classifyPath, here, is host-independent. The dialects are a fixed, small
//     set and the string is the string. Being host-independent it is also
//     testable on every host, which the old runtime.GOOS branch was not: that
//     branch made the whole guard family inert on Windows, so the Windows CI job
//     validated none of it.
//   - unresolvableHere, in path_policy_{posix,windows}.go, is genuinely
//     OS-specific and IS build-tagged. It answers the one question the host
//     really does decide: which of these dialects this server can act on. On
//     Windows a drive letter is ordinary and filepath resolves it; off Windows
//     it names a machine this process cannot see.
//
// Classification runs on the RAW string, before any cleaning or separator
// conversion. That is this package's hardest-won rule: path.Clean, filepath.Rel
// and separator conversion have each, in turn, deleted the very evidence a guard
// downstream of them was looking for. A leading "\" converted to "/" stops being
// a Windows drive-relative root and starts looking like an ordinary POSIX
// absolute path -- the same string, a different dialect, and a different answer.
type pathKind int

const (
	// pathRelative has no root marker: "src/kglib/search.go", and also
	// "src\kglib\search.go", which is relative in either dialect and resolves.
	pathRelative pathKind = iota

	// pathPOSIXRoot is rooted with forward slashes: "/src/kglib/search.go".
	// Rooted in the SERVER's own filesystem, so it is the one rooted form a
	// POSIX host can reason about.
	pathPOSIXRoot

	// pathWindowsRoot is rooted with backslashes and carries no drive:
	// "\src\kglib\search.go". On Windows this means "the root of the current
	// drive"; off Windows there is no current drive for it to be relative to.
	//
	// This is the kind that was missing, and its absence was not cosmetic. Such
	// a path is not filepath.IsAbs on a POSIX host, so ResolveFilePath never
	// stripped the project root from it; NormalizeFilePath then converted the
	// backslashes, cleaned the result, and trimmed the leading slash as though
	// it were a root-relative convenience form -- handing the query
	// "Users/someone/project/src/kglib/search.go" for an input that named a
	// location on another machine's drive. A repository with a top-level
	// directory named "Users" answers that with the WRONG FILE.
	pathWindowsRoot

	// pathWindowsDrive has an "X:" element anywhere in it, not merely at the
	// front: path.Clean lets a ".." consume whatever precedes it, drive letters
	// included, so "./C:/../foo" and "a/../C:/../foo" both clean to "foo".
	// Position is the wrong thing to key on when the transformation being
	// guarded against reorders and deletes elements; element identity survives.
	pathWindowsDrive

	// pathWindowsUNC is rooted with EXACTLY two separators: "\\fileserver\repo".
	// Exactly two, because POSIX reserves only the two-slash form as
	// implementation-defined -- three or more means a single slash -- so
	// "///Users/x" is an ordinary absolute path with a redundant separator and
	// must still resolve.
	pathWindowsUNC
)

// classifyPath reports the dialect of a raw path and, for the kinds that name
// something outside this project, a description of the offending part for an
// error message.
//
// The descriptor is deliberately the OFFENDING ELEMENT and not a sentence: one
// earlier test pinned the literal word "drive" from a message and broke as soon
// as that message grew to cover a second kind. Callers assert that the element
// is named; the wording around it stays free to change.
//
// It carries its own article, because its only caller splices it into
// "it names %s": "a Windows drive element (\"C:\")" reads there, where
// "Windows drive element \"C:\"" does not. The article belongs on the
// descriptor rather than in the format string -- foreignWindowsPath's fallback
// descriptor supplies its own too, and a format string cannot know which kind
// it is about.
func classifyPath(raw string) (pathKind, string) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return pathRelative, ""
	}

	// Drive first, and per element. A drive can sit behind other elements, and
	// a drive-bearing UNC-looking path is still most usefully reported as the
	// drive it carries.
	for _, elem := range strings.FieldsFunc(p, isAnySeparator) {
		if isDriveElement(elem) {
			return pathWindowsDrive, `a Windows drive element ("` + elem + `")`
		}
	}

	lead := leadingSeparators(p)
	switch {
	// The COUNT decides, and it is tested before the first byte's spelling. So a
	// mixed pair -- "/\Users\x" or "\/Users/x" -- is a network root in either
	// spelling, not a drive-relative root with a stray slash in front of it.
	//
	// Deliberate, and the one boundary in this file whose answer is a judgement
	// rather than a fact. Both orderings are refused off Windows and resolved on
	// it whichever kind they land in -- pathWindowsUNC and pathWindowsRoot have
	// identical policy in both path_policy files -- so only the DESCRIPTOR
	// differs, and keying on the count keeps "//host/share" and "\\host\share"
	// answering alike, which element identity would not. The cost is that a
	// POSIX file literally named "\Users\x" at the root is reported as a network
	// root: the same pathological-filename trade already written down on
	// unresolvableHere in path_policy_posix.go, reached by a rarer spelling.
	case lead == 2:
		// The host is the first element after the root, and it is what makes the
		// path foreign: it names a machine on the network.
		host := "(empty)"
		if fields := strings.FieldsFunc(p, isAnySeparator); len(fields) > 0 {
			host = fields[0]
		}
		return pathWindowsUNC, `a Windows network root ("\\` + host + `")`
	case lead > 0 && p[0] == '\\':
		return pathWindowsRoot, `a Windows drive-relative root ("\")`
	case lead > 0:
		// Described, even though a POSIX host resolves it. The descriptor is a
		// property of the STRING, like the kind beside it, so it cannot be gated
		// on whether some host happens to accept the dialect: Windows refuses
		// this one, because a leading separator with no volume behind it names
		// the root of whichever drive the process happens to be on. "Resolvable
		// dialects get no descriptor" was the earlier rule and it was wrong at
		// the seam -- it left the Windows refusal with nothing to name, which is
		// the generic-fallback case foreignWindowsPath documents.
		return pathPOSIXRoot, `a root with no drive letter ("/")`
	default:
		return pathRelative, ""
	}
}

// leadingSeparators counts the run of separators at the front of p, treating
// both forms as separators. Counted on the raw string because conversion and
// cleaning both collapse such runs, and the COUNT is what distinguishes a UNC
// root from a redundant separator.
func leadingSeparators(p string) int {
	n := 0
	for n < len(p) && isAnySeparator(rune(p[n])) {
		n++
	}
	return n
}

func isAnySeparator(r rune) bool { return r == '/' || r == '\\' }

// isDriveElement reports a bare drive letter such as "C:".
//
// Exactly two bytes: a bare "C:foo" is an ordinary POSIX filename, since the
// colon is not followed by a separator, and is left alone.
func isDriveElement(elem string) bool {
	if len(elem) != 2 || elem[1] != ':' {
		return false
	}
	c := elem[0]
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}
