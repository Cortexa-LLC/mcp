//go:build windows

package kglib

// unresolvableHere reports whether this server can act on a path of this
// dialect. On Windows the answer splits on one thing only: whether the path
// carries a VOLUME.
//
// Two of the five dialects do, and they resolve:
//
//   - A drive letter ("C:\repo\src\a.go"). volumeNameLen is 2 and the byte after
//     it is a separator, so filepath.IsAbs is true, ResolveFilePath enters its
//     filepath.Rel branch, and a path inside the project comes back relative. A
//     path outside it keeps its ".." and is returned unchanged rather than
//     rewritten into something that might match the wrong entity -- the same
//     rule as any other foreign tree.
//   - A UNC root ("\\fileserver\repo\a.go"). volumeNameLen covers the host and
//     share and the path starts with two separators, so IsAbs is true here too
//     and the same Rel branch applies.
//
// Two do not, and are refused:
//
//   - A drive-relative root ("\src\a.go") and a POSIX-rooted path ("/src/a.go").
//     Both have volumeNameLen 0 on Windows -- no drive letter, and not two
//     leading separators -- so filepath.IsAbs is FALSE for both and the
//     filepath.Rel branch is never entered. Windows reads them as "the root of
//     the CURRENT drive", which is process state (the per-drive working
//     directory), not anything the path itself says. A server cannot honour that
//     reading on behalf of a caller who may be on another machine entirely.
//
// Until this change they were not refused either. They fell through to
// NormalizeFilePath, which converted separators, cleaned, and trimmed the
// leading slash unconditionally -- so a Windows caller passing
// "\Users\someone\project\src\a.go" got a lookup for
// "Users/someone/project/src/a.go", which a repository with a top-level "Users"
// directory answers with the WRONG FILE. That was the same laundering removed
// off Windows one release earlier, retained here because the authors could not
// exercise this platform locally (go-kuzu's cgo does not cross-compile for
// Windows), and because refusing "/src/a.go" costs a Windows agent a spelling it
// might reasonably send. Both reasons were real and neither was good enough: a
// documented wrong-file answer is still a wrong-file answer, and the inconsistency
// was worse than the cost -- the same input was refused by a Linux-hosted graph
// and laundered by a Windows-hosted one. The cost is now paid identically on
// every host: a rooted path is refused and the error says to send a
// project-relative one.
//
// What is deliberately NOT done is to resolve these against the current drive
// with filepath.Abs. That would make them placeable -- Abs implements exactly the
// "root of the current drive" reading -- and it would be defensible for a local
// CLI. It is wrong for a server: the answer would depend on the working directory
// of the kg process, so the same request would resolve differently for two
// clients of the same graph, and a path that resolved yesterday could resolve to
// a different file tomorrow. Refusing what cannot be placed from the request
// alone is the rule everywhere else in this package.
//
// This file exists so that the policy is WRITTEN DOWN for this host rather than
// implied by a matcher returning false. The runtime.GOOS branch it replaced made
// the whole guard family inert on Windows, which meant the Windows behaviour was
// never stated anywhere and never tested -- it was whatever fell out of
// filepath.
func unresolvableHere(kind pathKind) bool {
	switch kind {
	case pathWindowsRoot, pathPOSIXRoot:
		// Rooted with no volume. See above: Windows resolves these against the
		// current drive, which is process state rather than anything the request
		// carries.
		return true
	default:
		// pathWindowsDrive and pathWindowsUNC carry a volume, so filepath places
		// them and ResolveFilePath measures containment the usual way.
		// pathRelative needs no root at all.
		return false
	}
}
