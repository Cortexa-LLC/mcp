package kglib

import (
	"bufio"
	"fmt"
	"os"
	"strings"
	"unicode"
)

// WordPiece is the tokenizer BERT-family cross-encoders use.
//
// It is here in pure Go, rather than bound to HuggingFace's Rust tokenizers,
// because a tokenizer is the one part of running a model locally that must be
// bit-exact and is cheap to get exactly right for this family. WordPiece is a
// greedy longest-match over a vocabulary file: no merge table, no unigram
// Viterbi, no sentencepiece proto to parse. A mismatch with the model's
// training tokenizer does not fail — it silently shifts every token id, and
// the model returns confident scores for text it never saw.
//
// It deliberately does NOT cover SentencePiece/Unigram models such as
// bge-reranker-v2-m3 (XLM-RoBERTa). Those need a different algorithm, and
// approximating them here would be exactly the silent-mismatch failure above.
// The Reranker interface is the seam for adding one.
type WordPiece struct {
	vocab map[string]int32
	// unk, cls, sep and pad are resolved once from the vocabulary rather than
	// hardcoded, because a model whose vocabulary orders them differently would
	// otherwise be tokenized with another model's special-token ids.
	unk, cls, sep, pad int32
	lowercase          bool
	maxChars           int
}

// wordPieceContinuation marks a subword that is not the start of a word.
const wordPieceContinuation = "##"

// wordPieceMaxCharsPerToken bounds the greedy match. A "word" longer than this
// is emitted as [UNK] rather than scanned, which is what the reference
// implementation does; without it a pathological token costs O(n²).
const wordPieceMaxCharsPerToken = 100

// LoadWordPiece reads a BERT vocab.txt: one token per line, line number is the
// id.
func LoadWordPiece(path string, lowercase bool) (*WordPiece, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open vocabulary: %w", err)
	}
	defer f.Close()

	vocab := make(map[string]int32, 32000)
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	var id int32
	for scanner.Scan() {
		// Only the trailing newline is stripped, never surrounding spaces. A
		// vocabulary token can be or begin with a space, and TrimSpace would
		// rewrite those entries into ones that already exist. Ids do not shift
		// — id++ below is unconditional — so the damage is subtler than that:
		// the trimmed entry claims the id of a different token, and with the
		// first-wins rule below, the real token then keeps the wrong id or
		// becomes unreachable. Every sequence containing it is mislabelled,
		// silently.
		line := strings.TrimRight(scanner.Text(), "\r\n")
		if _, dup := vocab[line]; !dup {
			vocab[line] = id
		}
		id++
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read vocabulary: %w", err)
	}
	return newWordPiece(vocab, lowercase)
}

func newWordPiece(vocab map[string]int32, lowercase bool) (*WordPiece, error) {
	wp := &WordPiece{vocab: vocab, lowercase: lowercase, maxChars: wordPieceMaxCharsPerToken}
	for _, spec := range []struct {
		token string
		dst   *int32
	}{
		{"[UNK]", &wp.unk},
		{"[CLS]", &wp.cls},
		{"[SEP]", &wp.sep},
		{"[PAD]", &wp.pad},
	} {
		id, ok := vocab[spec.token]
		if !ok {
			// Refused rather than defaulted. A guessed [CLS] id puts the wrong
			// token at position 0 of every sequence, and a cross-encoder reads
			// its score off exactly that position.
			return nil, fmt.Errorf(
				"vocabulary has no %s token, so this is not a BERT-family WordPiece "+
					"vocabulary (SentencePiece models such as bge-reranker-v2-m3 need a "+
					"different tokenizer)", spec.token)
		}
		*spec.dst = id
	}
	return wp, nil
}

// Tokenize returns the ids for one piece of text, without special tokens.
func (wp *WordPiece) Tokenize(text string) []int32 {
	var ids []int32
	for _, word := range wp.split(text) {
		ids = append(ids, wp.wordToIDs(word)...)
	}
	return ids
}

// split performs BERT's basic tokenization: split on whitespace, then split
// punctuation into its own tokens, lowercasing if configured.
//
// Punctuation has to be separated before the greedy match, not left attached:
// "search." and "search" are different vocabulary lookups, and leaving the
// period attached turns a common word into [UNK] plus a subword soup.
func (wp *WordPiece) split(text string) []string {
	if wp.lowercase {
		text = strings.ToLower(text)
	}
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for _, r := range text {
		switch {
		case unicode.IsSpace(r):
			flush()
		case isWordPiecePunct(r):
			flush()
			out = append(out, string(r))
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return out
}

// isWordPiecePunct matches the reference implementation's notion of
// punctuation: the Unicode punctuation categories plus the ASCII symbol ranges
// it treats as punctuation even though Unicode classes them as symbols.
func isWordPiecePunct(r rune) bool {
	if (r >= 33 && r <= 47) || (r >= 58 && r <= 64) ||
		(r >= 91 && r <= 96) || (r >= 123 && r <= 126) {
		return true
	}
	return unicode.IsPunct(r)
}

// wordToIDs greedily matches the longest vocabulary entry at each position,
// prefixing every piece after the first with "##".
func (wp *WordPiece) wordToIDs(word string) []int32 {
	runes := []rune(word)
	if len(runes) > wp.maxChars {
		return []int32{wp.unk}
	}

	var ids []int32
	start := 0
	for start < len(runes) {
		end := len(runes)
		matched := int32(-1)
		for end > start {
			piece := string(runes[start:end])
			if start > 0 {
				piece = wordPieceContinuation + piece
			}
			if id, ok := wp.vocab[piece]; ok {
				matched = id
				break
			}
			end--
		}
		if matched < 0 {
			// The whole word is unknown if any position fails, which is the
			// reference behaviour: emitting the pieces found so far plus [UNK]
			// for the rest produces a token sequence the model never saw.
			return []int32{wp.unk}
		}
		ids = append(ids, matched)
		start = end
	}
	return ids
}

// EncodePair builds the input ids, attention mask and token type ids for one
// (query, document) pair, in the layout a BERT cross-encoder expects:
//
//	[CLS] query [SEP] document [SEP]
//
// The document is truncated in preference to the query. A truncated query
// changes what is being asked; a truncated document loses some of the answer,
// which is the lesser harm and the choice the reference implementations make.
//
// The query is truncated only when it alone exceeds the window — a query of
// more than maxLen-3 tokens, which leaves no room for a document at all, so
// nothing of the document survives either. There is no better answer available
// here: the layout is fixed-width and this function has no error to return.
//
// Returns ids, mask and type ids of exactly maxLen, padded with [PAD].
func (wp *WordPiece) EncodePair(query, document string, maxLen int) (ids, mask, types []int32) {
	q := wp.Tokenize(query)
	d := wp.Tokenize(document)

	// [CLS] q [SEP] d [SEP] — three special tokens.
	budget := maxLen - 3
	if budget < 0 {
		budget = 0
	}
	if len(q) > budget {
		q = q[:budget]
	}
	if room := budget - len(q); len(d) > room {
		if room < 0 {
			room = 0
		}
		d = d[:room]
	}

	ids = make([]int32, 0, maxLen)
	types = make([]int32, 0, maxLen)

	ids = append(ids, wp.cls)
	types = append(types, 0)
	for _, id := range q {
		ids = append(ids, id)
		types = append(types, 0)
	}
	ids = append(ids, wp.sep)
	types = append(types, 0)
	for _, id := range d {
		ids = append(ids, id)
		types = append(types, 1)
	}
	ids = append(ids, wp.sep)
	types = append(types, 1)

	mask = make([]int32, len(ids), maxLen)
	for i := range mask {
		mask[i] = 1
	}

	for len(ids) < maxLen {
		ids = append(ids, wp.pad)
		mask = append(mask, 0)
		types = append(types, 0)
	}
	return ids, mask, types
}
