package kglib

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// testVocab writes a vocab.txt and returns its path. The order IS the ids, so
// the specials are placed where a real BERT vocabulary puts them relative to
// each other rather than first, which is what makes an id mix-up visible.
func testVocab(t *testing.T, tokens ...string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "vocab.txt")
	if err := os.WriteFile(path, []byte(strings.Join(tokens, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("write vocab: %v", err)
	}
	return path
}

func loadTestWordPiece(t *testing.T, lowercase bool, tokens ...string) *WordPiece {
	t.Helper()
	wp, err := LoadWordPiece(testVocab(t, tokens...), lowercase)
	if err != nil {
		t.Fatalf("LoadWordPiece: %v", err)
	}
	return wp
}

// Greedy longest-match, with every piece after the first marked "##".
//
// The vocabulary holds both "search" and "sea", so a non-greedy match would
// produce ["sea", "##r", "##ch"] and a model trained on ["search"] would read
// three tokens it associates with the ocean.
func TestWordPieceMatchesTheLongestPieceFirst(t *testing.T) {
	wp := loadTestWordPiece(t, true,
		"[PAD]", "[UNK]", "[CLS]", "[SEP]", "sea", "search", "##r", "##ch", "##ing")

	got := wp.Tokenize("searching")
	want := []int32{wp.vocab["search"], wp.vocab["##ing"]}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Tokenize(%q) = %v, want %v — a shorter match first would split a word "+
			"the model knows whole", "searching", got, want)
	}
}

// A word that cannot be fully covered becomes one [UNK], not the pieces that
// did match plus [UNK] for the rest.
//
// Emitting partial pieces produces a token sequence the model never saw during
// training, which it will still score confidently. The reference
// implementation discards the whole word for this reason.
func TestWordPieceEmitsUnknownForAPartiallyCoveredWord(t *testing.T) {
	wp := loadTestWordPiece(t, true,
		"[PAD]", "[UNK]", "[CLS]", "[SEP]", "sea", "##r")

	got := wp.Tokenize("search")
	want := []int32{wp.vocab["[UNK]"]}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Tokenize(%q) = %v, want a single [UNK] (%v). Returning the pieces that "+
			"matched builds a sequence the model was never trained on", "search", got, want)
	}
}

// Punctuation is its own token.
//
// Left attached, "search." is a vocabulary miss and the whole word degrades to
// [UNK] — so a trailing period silently deletes a common word.
func TestWordPieceSplitsPunctuation(t *testing.T) {
	wp := loadTestWordPiece(t, true,
		"[PAD]", "[UNK]", "[CLS]", "[SEP]", "search", ".", ",")

	got := wp.Tokenize("search, search.")
	want := []int32{
		wp.vocab["search"], wp.vocab[","],
		wp.vocab["search"], wp.vocab["."],
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Tokenize = %v, want %v", got, want)
	}
}

// Case folding follows the model, and only when asked.
func TestWordPieceLowercasing(t *testing.T) {
	tokens := []string{"[PAD]", "[UNK]", "[CLS]", "[SEP]", "search", "Search"}

	lower := loadTestWordPiece(t, true, tokens...)
	if got := lower.Tokenize("SEARCH"); !reflect.DeepEqual(got, []int32{lower.vocab["search"]}) {
		t.Errorf("uncased tokenizer: Tokenize(%q) = %v, want the lowercase id", "SEARCH", got)
	}

	cased := loadTestWordPiece(t, false, tokens...)
	if got := cased.Tokenize("Search"); !reflect.DeepEqual(got, []int32{cased.vocab["Search"]}) {
		t.Errorf("cased tokenizer: Tokenize(%q) = %v, want the capitalised id — folding "+
			"case for a cased model sends it tokens it rarely saw", "Search", got)
	}
}

// Ids are line numbers, and nothing may shift them.
//
// A vocabulary line can be a single space or begin with one. Trimming
// whitespace per line would merge those entries and shift the id of every
// token after them — which does not fail, it silently re-labels the whole
// vocabulary.
func TestWordPieceIdsAreLineNumbers(t *testing.T) {
	wp := loadTestWordPiece(t, false, "[PAD]", "[UNK]", "[CLS]", "[SEP]", " ", "after")

	if wp.pad != 0 || wp.unk != 1 || wp.cls != 2 || wp.sep != 3 {
		t.Errorf("special ids are pad=%d unk=%d cls=%d sep=%d, want 0,1,2,3",
			wp.pad, wp.unk, wp.cls, wp.sep)
	}
	if got := wp.vocab["after"]; got != 5 {
		t.Errorf("id of the token after a space-only line is %d, want 5", got)
	}
}

// A vocabulary entry that begins with a space keeps its own id, and does not
// take the id of the token it would trim to.
//
// Ids are not shifted by trimming — the counter advances per line regardless —
// so the harm is this instead: " x" trimmed to "x" claims id 4, the real "x"
// at id 5 is then a duplicate and is dropped, and every sequence containing
// "x" is labelled with another token's id. Nothing fails; the model is simply
// fed the wrong vocabulary. The order here matters, the trimmed entry first,
// which is what makes the first-wins rule bite (mutation-confirmed: a
// vocabulary with the plain token first passes either way).
func TestWordPieceKeepsSpaceBearingVocabularyEntriesDistinct(t *testing.T) {
	wp := loadTestWordPiece(t, false, "[PAD]", "[UNK]", "[CLS]", "[SEP]", " x", "x")

	if got := wp.vocab["x"]; got != 5 {
		t.Errorf("id of %q is %d, want 5 — it has been given the id of the %q entry "+
			"above it, so every sequence containing it is mislabelled", "x", got, " x")
	}
	if got := wp.Tokenize("x"); len(got) != 1 || got[0] != 5 {
		t.Errorf("Tokenize(%q) = %v, want [5]", "x", got)
	}
}

// A vocabulary without the special tokens is refused.
//
// Defaulting [CLS] to a guess puts the wrong token at position 0 of every
// sequence, and a cross-encoder reads its score off exactly that position. The
// message has to point at the actual cause, which is usually a SentencePiece
// model being handed to a WordPiece tokenizer.
func TestWordPieceRefusesAVocabularyWithoutSpecialTokens(t *testing.T) {
	_, err := LoadWordPiece(testVocab(t, "<s>", "</s>", "<unk>", "search"), true)
	if err == nil {
		t.Fatal("expected an error for a vocabulary with no [CLS]/[SEP]/[UNK]/[PAD]")
	}
	if !strings.Contains(err.Error(), "SentencePiece") {
		t.Errorf("error %q should name the likely cause, a SentencePiece vocabulary", err)
	}
}

// The pair layout is what a BERT cross-encoder expects, down to the segment
// ids: [CLS] query [SEP] document [SEP], with the query in segment 0 and the
// document in segment 1.
func TestWordPieceEncodePairLayout(t *testing.T) {
	wp := loadTestWordPiece(t, true,
		"[PAD]", "[UNK]", "[CLS]", "[SEP]", "query", "doc")

	const maxLen = 8
	ids, mask, types := wp.EncodePair("query", "doc", maxLen)

	wantIDs := []int32{
		wp.cls, wp.vocab["query"], wp.sep, wp.vocab["doc"], wp.sep,
		wp.pad, wp.pad, wp.pad,
	}
	if !reflect.DeepEqual(ids, wantIDs) {
		t.Errorf("ids = %v, want %v", ids, wantIDs)
	}
	if want := []int32{1, 1, 1, 1, 1, 0, 0, 0}; !reflect.DeepEqual(mask, want) {
		t.Errorf("mask = %v, want %v — padding must be masked out or the model attends "+
			"to [PAD]", mask, want)
	}
	// The second [SEP] belongs to the document's segment, as in the reference
	// implementation.
	if want := []int32{0, 0, 0, 1, 1, 0, 0, 0}; !reflect.DeepEqual(types, want) {
		t.Errorf("token types = %v, want %v — the segment ids are how the model tells the "+
			"query from the document", types, want)
	}
	for _, got := range [][]int32{ids, mask, types} {
		if len(got) != maxLen {
			t.Errorf("length %d, want exactly maxLen %d", len(got), maxLen)
		}
	}
}

// The document is truncated, never the query.
//
// Truncating the query changes the question being asked, so every pair in the
// batch would be scored against something the caller did not ask for.
func TestWordPieceEncodePairTruncatesTheDocumentNotTheQuery(t *testing.T) {
	wp := loadTestWordPiece(t, true,
		"[PAD]", "[UNK]", "[CLS]", "[SEP]", "q", "d")

	// Room for 3 content tokens after [CLS] q [SEP] ... [SEP].
	const maxLen = 8
	query := "q q q"
	doc := strings.TrimSpace(strings.Repeat("d ", 20))

	ids, _, types := wp.EncodePair(query, doc, maxLen)
	if len(ids) != maxLen {
		t.Fatalf("length %d, want %d", len(ids), maxLen)
	}

	qID, dID := wp.vocab["q"], wp.vocab["d"]
	var queryTokens, docTokens int
	for i, id := range ids {
		switch {
		case id == qID:
			queryTokens++
			if types[i] != 0 {
				t.Errorf("query token at %d has segment id %d, want 0", i, types[i])
			}
		case id == dID:
			docTokens++
		}
	}
	if queryTokens != 3 {
		t.Errorf("%d of 3 query tokens survived; the query must not be truncated",
			queryTokens)
	}
	if docTokens == 0 {
		t.Error("the document was truncated away entirely")
	}
	if docTokens >= 20 {
		t.Errorf("%d document tokens fit in a %d-token window; it was not truncated",
			docTokens, maxLen)
	}
}

// A query that alone exceeds the window is itself truncated, and then there is
// no room for a document at all.
//
// This is the edge the "document, never the query" rule cannot honour: the
// layout is fixed-width and EncodePair has no error to return, so an enormous
// query has to be cut. What must still hold is the shape — exactly maxLen
// tokens, [CLS] opening, [SEP] closing, and the query cut to the budget rather
// than overflowing it or crowding a partial document in.
func TestWordPieceEncodePairTruncatesAnOversizedQuery(t *testing.T) {
	wp := loadTestWordPiece(t, true,
		"[PAD]", "[UNK]", "[CLS]", "[SEP]", "q", "d")

	const maxLen = 8
	const budget = maxLen - 3 // [CLS] q [SEP] d [SEP]
	query := strings.TrimSpace(strings.Repeat("q ", 30))
	doc := "d d d"

	ids, mask, types := wp.EncodePair(query, doc, maxLen)

	for name, got := range map[string][]int32{"ids": ids, "mask": mask, "types": types} {
		if len(got) != maxLen {
			t.Errorf("%s has length %d, want exactly maxLen %d", name, len(got), maxLen)
		}
	}
	if ids[0] != wp.cls {
		t.Errorf("ids[0] = %d, want [CLS] (%d)", ids[0], wp.cls)
	}
	// [CLS] + budget query tokens + [SEP] + [SEP] fills maxLen exactly, so the
	// closing [SEP] is the last token and nothing is padded.
	if ids[maxLen-1] != wp.sep {
		t.Errorf("ids[%d] = %d, want the closing [SEP] (%d); ids = %v",
			maxLen-1, ids[maxLen-1], wp.sep, ids)
	}

	qID, dID := wp.vocab["q"], wp.vocab["d"]
	var queryTokens, docTokens int
	for _, id := range ids {
		switch id {
		case qID:
			queryTokens++
		case dID:
			docTokens++
		}
	}
	if queryTokens != budget {
		t.Errorf("%d query tokens survived, want the whole budget of %d; a query longer "+
			"than the window must be cut to it, not overflow it or lose more than it must",
			queryTokens, budget)
	}
	if docTokens != 0 {
		t.Errorf("%d document tokens survived; a query that fills the window leaves no "+
			"room for any of the document", docTokens)
	}
}

// bertBaseUncasedFixture lays out a vocabulary with bert-base-uncased's real
// special-token ids: [PAD]=0, [unused0]..[unused98]=1..99, [UNK]=100,
// [CLS]=101, [SEP]=102, [MASK]=103 — the opening of that model's vocab.txt,
// line for line, because the line number IS the id.
//
// Content tokens follow at 104. "embed", "embedding" and "embeddings" are
// absent, exactly as they are in the real file; that absence is the whole
// reason greedy longest-match segments "embeddings" into four pieces.
//
// The single letters are there for the same fidelity reason, and they are what
// makes the segmentation assertion load-bearing: bert-base-uncased really does
// contain "e" and "##m"/"##b"/"##d"/…, so a shortest-match scan would cover
// "embeddings" perfectly well as e ##m ##b ##e ##d ##d ##i ##n ##g ##s — ten
// tokens the model associates with nothing. Without these entries the four
// pieces are the only possible covering and the test passes either way
// (mutation-confirmed).
func bertBaseUncasedFixture(t *testing.T) *WordPiece {
	t.Helper()

	tokens := make([]string, 0, 128)
	tokens = append(tokens, "[PAD]")
	for i := 0; i < 99; i++ {
		tokens = append(tokens, fmt.Sprintf("[unused%d]", i))
	}
	tokens = append(tokens, "[UNK]", "[CLS]", "[SEP]", "[MASK]")
	for _, letter := range []string{"b", "d", "e", "g", "i", "m", "n", "s"} {
		tokens = append(tokens, letter, wordPieceContinuation+letter)
	}
	tokens = append(tokens, "em", "##bed", "##ding", "search")
	return loadTestWordPiece(t, true, tokens...)
}

// The two things the PR body claims about bert-base-uncased, pinned.
//
// This is a REDUCED fixture: it carries bert-base-uncased's real special-token
// ids and the handful of vocabulary entries this one documented example needs,
// not the full 30522-entry vocab.txt (which is not committed — no model
// weights or vocabularies belong in this repo). It therefore pins the special
// ids and the "embeddings" segmentation the PR describes; it is NOT a
// side-by-side run against HuggingFace `transformers`, and does not claim to
// be one.
func TestWordPieceBERTBaseUncasedFixture(t *testing.T) {
	wp := bertBaseUncasedFixture(t)

	// Resolved from the vocabulary, not guessed. A wrong [CLS] puts the wrong
	// token at position 0, which is exactly where a cross-encoder reads its
	// score.
	for _, spec := range []struct {
		token string
		got   int32
		want  int32
	}{
		{"[PAD]", wp.pad, 0},
		{"[UNK]", wp.unk, 100},
		{"[CLS]", wp.cls, 101},
		{"[SEP]", wp.sep, 102},
	} {
		if spec.got != spec.want {
			t.Errorf("%s resolved to id %d, want bert-base-uncased's %d",
				spec.token, spec.got, spec.want)
		}
	}

	// "embeddings" → em ##bed ##ding ##s, the segmentation the PR documents.
	// The vocabulary has no "embed"/"embedding"/"embeddings", so each piece is
	// the longest entry that matches at its position.
	gotIDs := wp.Tokenize("embeddings")
	wantIDs := []int32{
		wp.vocab["em"], wp.vocab["##bed"], wp.vocab["##ding"], wp.vocab["##s"],
	}
	if !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Errorf("Tokenize(%q) = %v, want %v (em ##bed ##ding ##s) — a shortest-match "+
			"scan or a missing %q prefix changes every subword id the model sees",
			"embeddings", gotIDs, wantIDs, wordPieceContinuation)
	}

	// [CLS] query [SEP] document [SEP], with 101 and 102 in the real
	// positions.
	const maxLen = 10
	ids, mask, types := wp.EncodePair("search", "embeddings", maxLen)
	wantPair := []int32{
		101, wp.vocab["search"], 102,
		wp.vocab["em"], wp.vocab["##bed"], wp.vocab["##ding"], wp.vocab["##s"], 102,
		0, 0,
	}
	if !reflect.DeepEqual(ids, wantPair) {
		t.Errorf("EncodePair ids = %v, want %v — [CLS]=101 at position 0 and [SEP]=102 "+
			"around the document are what the cross-encoder was trained on",
			ids, wantPair)
	}
	if want := []int32{1, 1, 1, 1, 1, 1, 1, 1, 0, 0}; !reflect.DeepEqual(mask, want) {
		t.Errorf("EncodePair mask = %v, want %v", mask, want)
	}
	if want := []int32{0, 0, 0, 1, 1, 1, 1, 1, 0, 0}; !reflect.DeepEqual(types, want) {
		t.Errorf("EncodePair token types = %v, want %v", types, want)
	}
}

// A word longer than the scan bound becomes [UNK] rather than being scanned,
// which is both the reference behaviour and what keeps the greedy match from
// going quadratic on a pathological token.
func TestWordPieceBoundsTheScannedWordLength(t *testing.T) {
	wp := loadTestWordPiece(t, true, "[PAD]", "[UNK]", "[CLS]", "[SEP]", "a", "##a")

	long := strings.Repeat("a", wordPieceMaxCharsPerToken+1)
	if got := wp.Tokenize(long); !reflect.DeepEqual(got, []int32{wp.unk}) {
		t.Errorf("Tokenize of a %d-character word returned %d tokens, want a single [UNK]",
			len(long), len(got))
	}
}
