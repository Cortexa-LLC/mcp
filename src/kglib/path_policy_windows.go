//go:build windows

package kglib

// unresolvableHere reports whether this server can act on a path of this
// dialect. On Windows it can reach a file through all of them, so nothing is
// refused here -- but "nothing is refused" is not "every dialect is resolved the
// same way", and the difference is the one thing this file has to get right.
//
// Two of the five are resolved by filepath, as you would expect:
//
//   - A drive letter ("C:\repo\src\a.go"). volumeNameLen is 2 and the byte after
//     it is a separator, so filepath.IsAbs is true, ResolveFilePath enters its
//     filepath.Rel branch, and a path inside the project comes back relative. A
//     path outside it keeps its ".." and stays deliberately unmatchable rather
//     than being rewritten into something that might match the wrong entity --
//     the same rule as any other foreign tree.
//   - A UNC root ("\\fileserver\repo\a.go"). volumeNameLen covers the host and
//     share and the path starts with two separators, so IsAbs is true here too
//     and the same Rel branch applies.
//
// The other two are NOT, and an earlier version of this comment claimed they
// were. Correcting that claim is the reason this paragraph is long:
//
//   - A drive-relative root ("\src\a.go") and a POSIX-rooted path
//     ("/src/a.go") both have volumeNameLen 0 on Windows -- no drive letter, and
//     not two leading separators -- so filepath.IsAbs is FALSE for both. The
//     filepath.Rel branch in ResolveFilePath is never entered. Both fall through
//     to NormalizeFilePath, which converts separators, cleans, and then trims
//     the leading slash unconditionally. The project root is not stripped from
//     them; the leading separator is simply removed, and whatever follows is
//     handed to the query as though it were project-relative.
//
// That trim is the same laundering this change removes off Windows, and on
// Windows it is RETAINED. It is written down here rather than asserted away: a
// Windows caller passing "\Users\someone\project\src\a.go" gets a lookup for
// "Users/someone/project/src/a.go", which a repository with a top-level "Users"
// directory answers with the wrong file, exactly as it did on POSIX before the
// guard existed.
//
// Why it is left that way for now, rather than refused: refusing a dialect on
// Windows is a behavioural change on a platform this package's authors cannot
// exercise locally (go-kuzu's cgo does not cross-compile for Windows), it would
// refuse "/src/a.go", which a Windows agent may legitimately send since Windows
// accepts "/" as a separator, and whether the trade is worth making is a
// decision for the project rather than a comment. Pinned instead by
// TestWindowsPolicyResolvesEveryDialect and
// TestWindowsRootedPathIsTrimmedNotRelResolved in path_dialect_lookup_test.go,
// which run on the Windows CI leg and assert the behaviour described above
// rather than the behaviour one might assume. If the policy here ever changes,
// those tests fail and say which half changed.
//
// This file exists so that the policy is WRITTEN DOWN for this host rather than
// implied by a matcher returning false. The runtime.GOOS branch it replaces made
// the whole guard family inert on Windows, which meant the Windows behaviour was
// never stated anywhere and never tested -- it was whatever fell out of
// filepath. Stating it costs one build-tagged function and makes the Windows CI
// job meaningful for this package.
func unresolvableHere(kind pathKind) bool {
	return false
}
