//go:build windows

package kglib

// unresolvableHere reports whether this server can act on a path of this
// dialect. On Windows it can act on all of them, so nothing is refused here.
//
// A drive letter, a UNC root and a drive-relative root are all ordinary on this
// host and filepath handles them natively: ResolveFilePath turns a path inside
// the project into a relative one, and a path outside it is left alone under the
// same rule as any other foreign tree -- it keeps its ".." and stays
// deliberately unmatchable rather than being rewritten into something that might
// match the wrong entity.
//
// A POSIX-rooted path ("/src/a.go") is resolvable too: Windows accepts "/" as a
// separator, and such a path is drive-relative in exactly the way a leading "\"
// is.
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
