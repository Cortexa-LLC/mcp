//go:build !windows

package kglib

// unresolvableHere reports whether this server can act on a path of this
// dialect. Off Windows, it cannot act on any of the Windows-rooted forms.
//
// This is the half of path handling that the host genuinely decides, and the
// only half that is build-tagged. classifyPath says what dialect a string is
// written in, which is a property of the string; this says what this process can
// do about it, which is a property of the machine. Keeping them apart is what
// lets a POSIX build RECOGNISE a Windows path in order to refuse it by name,
// rather than failing to parse it and answering with silence.
//
// It also makes the classifier testable on every host. The runtime.GOOS branch
// this replaced sat inside the matcher and returned "not foreign" wholesale on
// Windows, so every test of that logic was POSIX-only and the Windows CI job
// validated none of it -- the same shape of blind spot as a fixture with no
// directory in any path it produces.
//
// Why each of the three is refused rather than translated:
//
//   - A drive element names a volume on another machine. There is no mapping
//     from "C:" to anything this process can see, and guessing is how a lookup
//     starts answering about the wrong file instead of no file.
//   - A UNC root names a host on a network. Same, more so.
//   - A drive-relative root ("\src\a.go") names the root of the CURRENT drive on
//     a Windows machine. Off Windows there is no current drive for it to be
//     relative to, so there is nothing to resolve it against.
//
// The last one is the newest and was the most dangerous, because it was not
// refused at all: it is not filepath.IsAbs on a POSIX host, so ResolveFilePath
// never stripped the project root from it, and NormalizeFilePath then converted
// its separators, cleaned it, and trimmed the leading slash as though it were a
// root-relative convenience form. An input naming another machine's drive root
// arrived at the query as an ordinary-looking relative path, which a repository
// with a matching top-level directory answers with the WRONG FILE.
//
// The cost is a POSIX path that legitimately begins with a backslash -- a file
// named "\weird" in the repository root -- which is refused rather than looked
// up. Same trade as the drive-element check: such a name is pathological, a
// Windows client is not, and a refusal naming the offending part beats a
// confident answer about a file nobody asked for.
func unresolvableHere(kind pathKind) bool {
	switch kind {
	case pathWindowsDrive, pathWindowsUNC, pathWindowsRoot:
		return true
	default:
		return false
	}
}
