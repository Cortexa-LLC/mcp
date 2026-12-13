package kglib

import (
	"fmt"
	"strings"
	"unicode"
)

// embedTextVersion identifies the recipe entityEmbedText implements.
//
// Version 1 was `"<type>: <name>"` and nothing else. Vectors built from one
// recipe and vectors built from another are in the SAME coordinate space — the
// model has not changed — so they are not noise the way two models' vectors
// are. They are unevenly informative, which is a quieter problem: an entity
// embedded under v1 competes for the same query against one embedded under v2
// with more of its meaning in the vector, and loses for reasons that have
// nothing to do with relevance.
//
// Recorded in KGMeta so that state is reportable instead of invisible. See
// checkEmbedTextVersion for why a mismatch warns rather than refusing.
const embedTextVersion = "2"

// embedTextVersionLegacy is the recipe that produced every entity vector
// written before the stamp existed.
//
// It is an inference, but not a guess: this build records the stamp before the
// first vector of a run reaches the graph, so "entity vectors present, recipe
// stamp empty" is a state no build carrying this constant can leave behind. It
// can only mean vectors older than the stamp, and the only recipe older than
// the stamp is version 1.
//
// That inference has a precondition, and it is not local to this package:
// nothing may blank the stamp while leaving entity vectors in place. KGMeta is
// written by a full-row replace, so any caller that rebuilds the struct from
// scratch erases this field — knowledge.StampMeta did exactly that, which made
// `kg index` turn a current graph into one that reported itself stale. It now
// carries the field forward, and a test pins that. Anything else that writes
// KGMeta owes the same.
const embedTextVersionLegacy = "1"

// entityEmbedMaxBytes bounds one entity's embed text. Entity names are short
// by nature, so this is a backstop against a pathological one (a generated
// symbol, a markdown heading used as a name) rather than a routine cut; ~2000
// bytes is about 512 tokens, which is the context window of the narrowest
// embedding model worth using and the same bound the indexer chunks to.
const entityEmbedMaxBytes = 2000

// entityEmbedText is the text an entity's vector is built from.
//
// `"<type>: <name>"` alone — the whole of version 1 — is semantically close to
// empty. In this graph 2,141 of 2,433 entity vectors were built from a text
// like "function: parseConfig", and two things go wrong with that. The text is
// short, which puts it in the compressed region of the embedding space where
// cosine similarity against any short query runs high regardless of meaning
// (the defect the vector-population split exists to contain). And the one
// content-bearing token is an identifier that the model's tokenizer shreds
// into word fragments that no natural-language query produces: a query asking
// how configuration gets parsed has little to match in `parseConfig`.
//
// So the identifier is also written out as the words it is made of. That costs
// nothing at query time, needs no extra data, and gives the model the form a
// question is actually asked in.
//
// What is deliberately NOT here is the entity's observation prose, even though
// it is the richest text available and the obvious thing to reach for. Two
// reasons, and the first is disqualifying:
//
// Entity text must depend only on fields that cannot change without the vector
// being rebuilt. CreateObservation and DeleteObservation do not touch
// e.embedding, and GetUnembeddedEntities only returns entities whose embedding
// is NULL — so an entity that gains observations after it was embedded would
// keep, permanently, a vector built from text that no longer describes it.
// Nothing in the system could detect that or repair it short of re-embedding
// the whole graph. Name and type cannot drift that way.
//
// Second, it would mostly duplicate a signal the system already has. The
// observation prose is embedded as its own population, ranked independently
// and fused by rank, which is exactly what that split was built to do. Adding
// it here would put correlated evidence in two legs and let rank fusion count
// the agreement twice.
//
// Including observations is still the better recipe IF their writes invalidate
// the entity vector first. That is the next lever, and it is a change to the
// observation write path, not to this function.
func entityEmbedText(e *Entity) string {
	if e == nil {
		return ""
	}
	text := fmt.Sprintf("%s: %s", e.Type, e.Name)
	if words := identifierWords(e.Name); words != "" {
		text += "\n" + words
	}
	if len(text) > entityEmbedMaxBytes {
		// Cut on a rune boundary; a half-written rune reaches the model as a
		// replacement character.
		text = truncateRunes(text, entityEmbedMaxBytes)
	}
	return text
}

// identifierWords renders an identifier as the lowercase words it is built
// from: "parseHTTPConfig" becomes "parse http config", and
// "src/kglib/search.go" becomes "src kglib search go".
//
// It returns "" when splitting yields nothing the name did not already say, so
// a name that is already one plain word is not written twice.
func identifierWords(name string) string {
	var words []string
	var cur strings.Builder

	flush := func() {
		if cur.Len() > 0 {
			words = append(words, strings.ToLower(cur.String()))
			cur.Reset()
		}
	}

	runes := []rune(name)
	for i, r := range runes {
		switch {
		case !isIdentifierRune(r):
			// Any separator — "_", "-", ".", "/", "::", a space, a paren from a
			// Go method receiver like "(*Store).BatchEmbed".
			flush()
			continue
		case i > 0 && unicode.IsUpper(r) && !unicode.IsUpper(runes[i-1]) && isIdentifierRune(runes[i-1]):
			// camelCase: "parseConfig" -> "parse" | "Config".
			flush()
		case i > 0 && unicode.IsUpper(r) && i+1 < len(runes) && unicode.IsLower(runes[i+1]) && unicode.IsUpper(runes[i-1]):
			// The end of a run of capitals, which belongs to the next word:
			// "parseHTTPConfig" -> "parse" | "HTTP" | "Config", not
			// "parse" | "HTTPC" | "onfig".
			flush()
		case i > 0 && unicode.IsDigit(r) != unicode.IsDigit(runes[i-1]) && isIdentifierRune(runes[i-1]):
			// "parseV2" -> "parse" | "V" | "2". Splitting letters from digits
			// is what makes a version or an index its own token rather than
			// part of a word the tokenizer has never seen.
			flush()
		}
		cur.WriteRune(r)
	}
	flush()

	if len(words) == 0 {
		return ""
	}
	if len(words) == 1 && words[0] == strings.ToLower(name) {
		// One word, and it is the name: writing it twice would add no signal
		// while doubling its weight in the vector.
		return ""
	}
	return strings.Join(words, " ")
}

// isIdentifierRune reports whether r is part of a word rather than a boundary
// between words. Letters and digits only: everything a language uses to join
// identifier parts — "_", ".", "/", "::", "(", "*" — is a boundary.
func isIdentifierRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r)
}
