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
// Version 2 added the identifier written out as words. Version 3 added the
// entity's observation prose, which was only safe once an observation write
// cleared its parent's vector -- see InvalidateEntityEmbeddings.
//
// Recorded in KGMeta so that state is reportable instead of invisible. See
// checkEmbedTextVersion for why a mismatch warns rather than refusing.
const embedTextVersion = "3"

// entityEmbedMaxObservations caps how many of an entity's observations are
// offered to the embed text. The byte budget is the real bound -- an indexed
// section runs to ~2000 bytes on its own, so in practice one or two fit -- and
// this only keeps a pathological entity with thousands of observations from
// being read out of the database in full to be discarded.
const entityEmbedMaxObservations = 16

// entityEmbedIDChunk bounds how many entity ids go in one bound Cypher LIST
// when reading prose for a run. A first embed covers every entity in the
// graph, which is tens of thousands of ids on a large one.
const entityEmbedIDChunk = 500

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
// The observation prose follows, which is the richest text an entity has and
// the whole of what version 3 added. It was excluded until now for a
// mechanical reason rather than a stylistic one: entity text may depend only
// on things that cannot change without the vector being rebuilt, and nothing
// rebuilt a vector when an observation was written. That is what
// InvalidateEntityEmbeddings fixed, and it is the precondition this recipe
// rests on — without it, an entity that gained prose after being embedded
// would keep a vector describing text it no longer had, undetectably.
//
// The known cost, accepted rather than solved: observation prose is also
// embedded as its own population, ranked independently and fused by rank. The
// same words now appear in both legs, so an entity whose prose matches a query
// gets agreement across populations that is partly agreement with itself.
// Rank fusion was built to reward independent legs agreeing, and these two are
// no longer fully independent. The byte budget is what bounds the damage: the
// identity line and the identifier words come first, so prose is what gets cut
// when there is too much, and an entity with long observations contributes
// only its first one or two to the name vector while the prose population
// still carries all of them. If the double-count turns out to matter, the
// lever is the budget, not the recipe.
//
// Observations arrive in the order the caller supplies, which
// entityEmbedObservations makes deterministic: a vector is reproducible only
// if the text behind it is, and "the same entity re-embedded tomorrow" must
// mean the same bytes.
func entityEmbedText(e *Entity, observations []string) string {
	if e == nil {
		return ""
	}
	text := fmt.Sprintf("%s: %s", e.Type, e.Name)
	if words := identifierWords(e.Name); words != "" {
		text += "\n" + words
	}
	for _, obs := range observations {
		obs = strings.TrimSpace(obs)
		if obs == "" {
			continue
		}
		if len(text)+1+len(obs) > entityEmbedMaxBytes {
			// Stop at the first observation that does not fit rather than
			// truncating it mid-sentence and rather than skipping it to try a
			// shorter one later: a half-sentence is noise in the vector, and
			// reordering by what happens to fit would make the text depend on
			// the lengths of the observations around it.
			break
		}
		text += "\n" + obs
	}
	if len(text) > entityEmbedMaxBytes {
		// Reachable from the identity line and identifier words alone, which
		// are added before any budget check because an entity must be
		// represented by its own name even when that name is pathological.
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
