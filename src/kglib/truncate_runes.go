package kglib

// Rune-safe truncation, which outlived the cross-encoder it was written for.
//
// It used to live in rerank.go, where it cut a document to the model's context
// window: a half-written rune fed to a WordPiece tokenizer becomes a
// replacement character inside the model's input. The reranker is gone and the
// need is not — entityEmbedText bounds the text it hands an embedder the same
// way, and for the same reason, since an embedding provider receives this
// string over HTTP as JSON and invalid UTF-8 there is either rejected or
// silently replaced.
//
// Moved rather than inlined into its one caller because the next caller to
// bound a model's input should find it here instead of writing the byte-vs-rune
// bug again.

// truncateRunes cuts s to at most n bytes without splitting a rune.
func truncateRunes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// utf8RuneStart reports whether b can begin a UTF-8 rune.
//
// A continuation byte is 10xxxxxx; every other leading-bit pattern starts a
// rune. Hand-written rather than using utf8.RuneStart so the condition is
// visible at the one place the truncation depends on it.
func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }
