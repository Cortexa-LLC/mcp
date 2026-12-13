package main

import (
	"os"
	"path/filepath"
	"testing"
)

// The metric decides every conclusion drawn from a comparison, so it is pinned
// rather than eyeballed.
func TestDiffAgainstCountsKeptAddedAndDropped(t *testing.T) {
	// Asymmetric on purpose: with equal counts of kept and added, swapping the
	// two counters would leave both numbers unchanged and the test would pass
	// on broken code (mutation-confirmed).
	base := []string{"a", "b", "c", "d"}
	got := []string{"b", "x", "y", "z"}

	d := diffAgainst(base, got, 5)

	if d.kept != 1 {
		t.Errorf("kept = %d, want 1 (b)", d.kept)
	}
	if d.added != 3 {
		t.Errorf("added = %d, want 3 (x, y, z)", d.added)
	}
	if d.dropped != 3 {
		t.Errorf("dropped = %d, want 3 (a, c, d)", d.dropped)
	}
	// Every returned row is either kept or added — if these stop summing, one
	// of the two is being counted against the wrong list.
	if d.kept+d.added != len(got) {
		t.Errorf("kept(%d) + added(%d) = %d, want %d", d.kept, d.added, d.kept+d.added, len(got))
	}
}

func TestDiffAgainstOnIdenticalLists(t *testing.T) {
	list := []string{"a", "b", "c"}

	d := diffAgainst(list, list, 5)

	if d.kept != 3 || d.added != 0 || d.dropped != 0 {
		t.Errorf("kept=%d added=%d dropped=%d, want 3/0/0", d.kept, d.added, d.dropped)
	}
	// topOf is capped by the baseline's length, not by the window: claiming
	// "3/5" for a three-row baseline would read as two missing rows.
	if d.topOf != 3 {
		t.Errorf("topOf = %d, want 3 — the window must be capped by the baseline length", d.topOf)
	}
	if d.topKept != 3 {
		t.Errorf("topKept = %d, want 3", d.topKept)
	}
}

func TestDiffAgainstOnDisjointLists(t *testing.T) {
	d := diffAgainst([]string{"a", "b"}, []string{"x", "y"}, 5)

	if d.kept != 0 {
		t.Errorf("kept = %d, want 0", d.kept)
	}
	if d.added != 2 || d.dropped != 2 {
		t.Errorf("added=%d dropped=%d, want 2/2", d.added, d.dropped)
	}
	if d.topKept != 0 {
		t.Errorf("topKept = %d, want 0", d.topKept)
	}
}

// topKept measures MEMBERSHIP of the top window, not order within it.
//
// Pinned because the report prints it as "top5 5/5", which reads like the top
// five are unchanged — they may be entirely reshuffled. A reader drawing
// conclusions from that number needs to know which question it answers.
func TestDiffAgainstTopWindowIgnoresOrderWithinIt(t *testing.T) {
	base := []string{"a", "b", "c", "d", "e", "f"}
	reversed := []string{"e", "d", "c", "b", "a", "f"}

	d := diffAgainst(base, reversed, 5)

	if d.topKept != 5 {
		t.Errorf("topKept = %d, want 5 — the same five results are present, in a "+
			"different order, and this metric is about presence", d.topKept)
	}
}

// A result outside the window does not count as kept in it, which is the whole
// point of having a window.
func TestDiffAgainstTopWindowExcludesResultsBelowIt(t *testing.T) {
	base := []string{"a", "b", "c", "d", "e"}
	// "a" survives, but demoted to rank 6 — outside the top 5.
	demoted := []string{"v", "w", "x", "y", "z", "a"}

	d := diffAgainst(base, demoted, 5)

	if d.topKept != 0 {
		t.Errorf("topKept = %d, want 0 — the one surviving baseline result sits at "+
			"rank 6, below the window", d.topKept)
	}
	if d.kept != 1 {
		t.Errorf("kept = %d, want 1 — it is still in the results overall", d.kept)
	}
}

func TestLoadCompareQueriesUsesTheBuiltInSetByDefault(t *testing.T) {
	got, err := loadCompareQueries("")
	if err != nil {
		t.Fatalf("loadCompareQueries(\"\"): %v", err)
	}
	if len(got) != len(defaultCompareQueries) {
		t.Errorf("got %d queries, want the built-in %d", len(got), len(defaultCompareQueries))
	}
}

func TestLoadCompareQueriesSkipsBlanksAndComments(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queries.txt")
	body := "# a comment\n\njournal replay\n   \n  spaced query  \n# another\nlast\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	got, err := loadCompareQueries(path)
	if err != nil {
		t.Fatalf("loadCompareQueries: %v", err)
	}

	want := []string{"journal replay", "spaced query", "last"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("query %d = %q, want %q (surrounding whitespace is trimmed)", i, got[i], want[i])
		}
	}
}

// A file of nothing but comments is a mistake worth reporting, not an empty
// comparison that prints a summary of zeroes and looks like it worked.
func TestLoadCompareQueriesRejectsAFileWithNoQueries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.txt")
	if err := os.WriteFile(path, []byte("# only comments\n\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	if _, err := loadCompareQueries(path); err == nil {
		t.Error("expected an error for a file holding no queries")
	}
}

func TestTruncateKeepsShortStringsAndMarksCutOnes(t *testing.T) {
	if got := truncate("short", 10); got != "short" {
		t.Errorf("truncate(\"short\", 10) = %q, want it unchanged", got)
	}
	if got := truncate("exactly-10", 10); got != "exactly-10" {
		t.Errorf("a string of exactly the width must not be cut, got %q", got)
	}
	got := truncate("far too long to fit", 10)
	if len([]rune(got)) != 10 {
		t.Errorf("truncate(..., 10) = %q, which is %d runes, want 10", got, len([]rune(got)))
	}
	if got[len(got)-len("…"):] != "…" {
		t.Errorf("truncated value %q should end in an ellipsis so a reader knows it was cut", got)
	}
}

// The default query set is the instrument. A set of only easy queries reports
// that every ranking is equally good, so its spread is part of the tool.
func TestDefaultCompareQueriesCoverTheDistinguishingShapes(t *testing.T) {
	if len(defaultCompareQueries) < 15 {
		t.Errorf("only %d default queries; too few to separate rankings across the "+
			"shapes that distinguish them", len(defaultCompareQueries))
	}

	var hasCamelCase, hasMultiWord, hasCorpusCommon, hasFragment bool
	for _, q := range defaultCompareQueries {
		if q != "" && q != lower(q) {
			hasCamelCase = true
		}
		if len(q) > 0 && containsRune(q, ' ') {
			hasMultiWord = true
		}
		if q == "knowledge" || q == "store" || q == "test" {
			hasCorpusCommon = true
		}
		// Named rather than detected, as the corpus-common check is: whether a
		// string is a fragment of a word this repository uses is not decidable
		// from the string.
		switch q {
		case "journ", "verif", "visib", "dedup", "trunc":
			hasFragment = true
		}
	}
	if !hasCamelCase {
		t.Error("no camelCase query: mixed-case identifiers rank differently from the " +
			"lowercase terms around them, so omitting them hides that")
	}
	if !hasFragment {
		t.Error("no fragment query — one that is part of a token rather than a whole " +
			"one. That is the only shape the substring leg reaches: measured over the " +
			"rest of this set it contributed 0 of 95 top-5 results, so without a " +
			"fragment the report makes a load-bearing leg look like dead weight")
	}
	if !hasMultiWord {
		t.Error("no multi-word query: OR-matching every token is where the CONTAINS " +
			"leg is at its worst, so omitting them hides the difference")
	}
	if !hasCorpusCommon {
		t.Error("no query made of terms common in this corpus: those are where IDF " +
			"weighting earns its place")
	}
}

func lower(s string) string {
	out := []rune(s)
	for i, r := range out {
		if r >= 'A' && r <= 'Z' {
			out[i] = r + ('a' - 'A')
		}
	}
	return string(out)
}

func containsRune(s string, r rune) bool {
	for _, c := range s {
		if c == r {
			return true
		}
	}
	return false
}

// The top window is capped on BOTH lists.
//
// A baseline result below the window that a variant promotes into its top five
// is a change worth seeing, but it is not the baseline's top five being kept —
// and without the cap on the baseline side, topKept can exceed topOf and the
// report prints "top5 6/5".
func TestDiffAgainstTopWindowIsCappedOnTheBaselineToo(t *testing.T) {
	base := []string{"a", "b", "c", "d", "e", "f"}
	// "f" is the baseline's sixth result, promoted here to first.
	promoted := []string{"f", "x", "y", "z", "w"}

	d := diffAgainst(base, promoted, 5)

	if d.topOf != 5 {
		t.Fatalf("topOf = %d, want 5", d.topOf)
	}
	if d.topKept != 0 {
		t.Errorf("topKept = %d, want 0 — \"f\" was never in the baseline's top five, "+
			"so promoting it is not a top-five result being kept", d.topKept)
	}
}
