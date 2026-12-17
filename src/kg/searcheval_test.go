package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cortexa-llc/mcp/kg/internal/knowledge"
	"github.com/cortexa-llc/mcp/kglib"
)

// writeJudgments writes a judgement file and returns its path.
func writeJudgments(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "judgments.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	return path
}

// The shipped set must load. A judgement file that the tool refuses is a
// judgement file nobody can score against, and this one is quoted in the docs.
func TestTheShippedJudgementSetLoads(t *testing.T) {
	set, err := loadJudgments("../../docs/eval/kg-judgments.json")
	if err != nil {
		t.Fatalf("the repository's own judgement set does not load: %v", err)
	}
	if len(set.Queries) == 0 {
		t.Fatal("loaded zero queries")
	}
	if strings.TrimSpace(set.Now) == "" {
		t.Error("the shipped set pins no \"now\", so its numbers move whenever " +
			"anything writes to the graph -- see the --help text")
	}
	if set.K <= 0 {
		t.Errorf("K = %d, want a positive cutoff", set.K)
	}
	for _, q := range set.Queries {
		if q.Shape == "" {
			t.Errorf("query %q declares no shape, so it cannot appear in the "+
				"per-shape table that stops the aggregate being misread", q.Query)
			break
		}
	}
}

// A UUID is the one id shape that must be refused rather than warned about:
// it is minted per row, so the judgement silently stops matching when the note
// is rewritten, and it names content that is not public source.
func TestLoadJudgmentsRefusesAHandWrittenEntityUUID(t *testing.T) {
	path := writeJudgments(t, `{"k":10,"queries":[{"query":"q",
		"relevant":{"dec98164-c704-461e-87c4-014a88d2d571":3}}]}`)
	_, err := loadJudgments(path)
	if err == nil {
		t.Fatal("accepted a UUID entity id")
	}
	if !strings.Contains(err.Error(), "UUID") {
		t.Errorf("error does not say what is wrong: %v", err)
	}
}

// A deterministic id that merely CONTAINS hex must still be accepted -- the
// refusal keys on the UUID shape, not on hex appearing anywhere.
func TestLoadJudgmentsAcceptsDeterministicIDs(t *testing.T) {
	path := writeJudgments(t, `{"k":10,"queries":[{"query":"q",
		"relevant":{"function:src/kglib/rrf.go:FuseRankedLists":3,
		            "file:src/kglib/dec98164.go":1}}]}`)
	if _, err := loadJudgments(path); err != nil {
		t.Fatalf("refused deterministic ids: %v", err)
	}
}

// Out-of-range grades are refused rather than clamped: gain is 2^grade-1, so a
// grade of 7 contributes 127 and silently dominates every other judgement in
// the mean while looking like an ordinary number.
func TestLoadJudgmentsRefusesAnOutOfRangeGrade(t *testing.T) {
	for _, grade := range []string{"7", "-1", "4"} {
		path := writeJudgments(t, `{"k":10,"queries":[{"query":"q",
			"relevant":{"function:a.go:B":`+grade+`}}]}`)
		if _, err := loadJudgments(path); err == nil {
			t.Errorf("accepted grade %s", grade)
		}
	}
}

// A duplicate query would be scored twice and counted twice in every mean,
// which moves the number without moving the ranking.
func TestLoadJudgmentsRefusesADuplicateQuery(t *testing.T) {
	path := writeJudgments(t, `{"k":10,"queries":[
		{"query":"same","relevant":{"function:a.go:B":3}},
		{"query":"same","relevant":{"function:c.go:D":3}}]}`)
	_, err := loadJudgments(path)
	if err == nil {
		t.Fatal("accepted a duplicate query")
	}
	if !strings.Contains(err.Error(), "twice") {
		t.Errorf("error does not explain the double-count: %v", err)
	}
}

// A query judging nothing, and a file holding no queries, are both refused:
// either one scores as an absent reading rather than an error, which reads as
// a ranking that found nothing.
func TestLoadJudgmentsRefusesEmptyInput(t *testing.T) {
	cases := map[string]string{
		"no queries":      `{"k":10,"queries":[]}`,
		"empty query":     `{"k":10,"queries":[{"query":"  ","relevant":{"function:a.go:B":3}}]}`,
		"nothing judged":  `{"k":10,"queries":[{"query":"q","relevant":{}}]}`,
		"empty entity id": `{"k":10,"queries":[{"query":"q","relevant":{"":3}}]}`,
	}
	for name, body := range cases {
		if _, err := loadJudgments(writeJudgments(t, body)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// An unknown field is refused rather than ignored, because the fields here are
// the measurement's parameters: a file with "N" where it meant "k", or "when"
// where it meant "now", would otherwise be scored at silently wrong settings.
func TestLoadJudgmentsRefusesAnUnknownField(t *testing.T) {
	path := writeJudgments(t, `{"k":10,"when":"2026-01-01T00:00:00Z",
		"queries":[{"query":"q","relevant":{"function:a.go:B":3}}]}`)
	if _, err := loadJudgments(path); err == nil {
		t.Fatal("accepted an unknown top-level field")
	}
}

// The optional fields have to survive a round trip, or a set that pins `now`
// would be scored as though it had not.
func TestLoadJudgmentsKeepsTheOptionalFields(t *testing.T) {
	path := writeJudgments(t, `{"about":"a","k":7,"now":"2026-12-16T23:03:50Z",
		"queries":[{"query":"q","shape":"prose","relevant":{"function:a.go:B":2}}]}`)
	set, err := loadJudgments(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if set.K != 7 || set.Now != "2026-12-16T23:03:50Z" || set.About != "a" {
		t.Errorf("round trip lost a field: %+v", *set)
	}
	if set.Queries[0].Shape != "prose" {
		t.Errorf("shape = %q, want prose", set.Queries[0].Shape)
	}
}

// judgedRanks is what makes a low score diagnosable, so its two states have to
// be distinguishable: found at a rank, and absent entirely.
func TestJudgedRanksShowsRankAndAbsence(t *testing.T) {
	got := judgedRanks([]string{"function:a.go:Found"},
		map[string]int{"function:a.go:Found": 3, "function:b.go:Missing": 2}, 10)
	if !strings.Contains(got, "Found=3@1") {
		t.Errorf("rank not reported: %q", got)
	}
	if !strings.Contains(got, "Missing=2@-") {
		t.Errorf("absence not reported: %q", got)
	}
}

// A judged entity returned BELOW the cutoff is absent for scoring purposes, so
// it must render as absent rather than as a rank the reader would trust.
func TestJudgedRanksTreatsBelowCutoffAsAbsent(t *testing.T) {
	ranked := make([]string, 0, 12)
	for i := 0; i < 11; i++ {
		ranked = append(ranked, "filler")
	}
	ranked = append(ranked, "function:a.go:Late")
	got := judgedRanks(ranked, map[string]int{"function:a.go:Late": 3}, 10)
	if !strings.Contains(got, "Late=3@-") {
		t.Errorf("a hit past k should read as absent, got %q", got)
	}
}

// Grade 0 means "judged and not relevant". It is recorded on purpose, and must
// not be rendered as something the ranking was supposed to find.
func TestJudgedRanksOmitsGradeZero(t *testing.T) {
	got := judgedRanks([]string{"function:a.go:Bad"},
		map[string]int{"function:a.go:Bad": 0, "function:b.go:Good": 1}, 10)
	if strings.Contains(got, "Bad") {
		t.Errorf("grade 0 rendered as a target: %q", got)
	}
	if !strings.Contains(got, "Good") {
		t.Errorf("relevant entity missing: %q", got)
	}
}

// The judgement file must stay valid JSON with the fields the loader expects,
// checked independently of the loader so a change to both cannot pass.
func TestShippedJudgementSetIsWellFormedJSON(t *testing.T) {
	raw, err := os.ReadFile("../../docs/eval/kg-judgments.json")
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	var generic map[string]any
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatalf("not valid JSON: %v", err)
	}
	for _, key := range []string{"about", "k", "now", "queries"} {
		if _, ok := generic[key]; !ok {
			t.Errorf("missing %q", key)
		}
	}
}

// A sign test with no separating queries has nothing to test. Returning
// anything but 1 would let a judgement set where every variant tied report a
// significant difference.
func TestSignTestPIsOneWithNoSeparatingQueries(t *testing.T) {
	if got := signTestP(0, 0); got != 1 {
		t.Errorf("signTestP(0,0) = %v, want 1", got)
	}
}

// Symmetric in its arguments: the test says "these differ", not "A is better".
// The direction is carried by the mean, and a p that depended on argument order
// would report a loss as more or less significant than the identical win.
func TestSignTestPIsSymmetric(t *testing.T) {
	for _, c := range [][2]int{{20, 4}, {5, 1}, {13, 12}, {1, 0}} {
		a, b := signTestP(c[0], c[1]), signTestP(c[1], c[0])
		if math.Abs(a-b) > 1e-12 {
			t.Errorf("signTestP(%d,%d)=%v but signTestP(%d,%d)=%v",
				c[0], c[1], a, c[1], c[0], b)
		}
	}
}

// An unbroken run of wins is the strongest evidence n can carry, and equals
// 2*(1/2)^n exactly. This pins the two-sided doubling and the base case
// together: dropping either makes this value wrong by a factor of two.
func TestSignTestPForAnUnbrokenRun(t *testing.T) {
	for _, n := range []int{1, 5, 10, 24} {
		want := 2 * math.Pow(0.5, float64(n))
		if want > 1 {
			want = 1
		}
		if got := signTestP(n, 0); math.Abs(got-want) > 1e-12 {
			t.Errorf("signTestP(%d,0) = %v, want %v", n, got, want)
		}
	}
}

// Never above 1. An even split doubles a total that already exceeds one half,
// and a probability over 1 printed next to a finding would discredit the whole
// report.
func TestSignTestPIsCappedAtOne(t *testing.T) {
	for _, c := range [][2]int{{1, 1}, {2, 2}, {13, 12}, {27, 27}} {
		if got := signTestP(c[0], c[1]); got > 1 {
			t.Errorf("signTestP(%d,%d) = %v, want <= 1", c[0], c[1], got)
		}
	}
}

// More lopsided must mean smaller p, holding n fixed. This is the property the
// report is read through, and it is what a mis-stepped binomial recurrence
// breaks first.
func TestSignTestPFallsAsTheSplitWidens(t *testing.T) {
	const n = 24
	prev := 2.0
	for loss := n / 2; loss >= 0; loss-- {
		got := signTestP(n-loss, loss)
		if got > prev+1e-12 {
			t.Errorf("p rose as the split widened: %d-%d gave %v after %v",
				n-loss, loss, got, prev)
		}
		prev = got
	}
}

// The value the shipped docs quote. A recurrence that is off by one term still
// produces a plausible number, so the headline figure is pinned directly.
func TestSignTestPMatchesTheDocumentedResult(t *testing.T) {
	// rerank vs hybrid: 20 wins, 4 losses, reported as p=0.002 at %.3f.
	got := signTestP(20, 4)
	if got < 0.0010 || got > 0.0025 {
		t.Errorf("signTestP(20,4) = %v, want ~0.0015 (prints as 0.002)", got)
	}
}

// snapshotDatabase had no test at all until the reviewer on PR #31 pointed out
// that it copied two of the four files a Kuzu database is made of. These pin
// both halves of the fix: that a snapshot carries the real corpus, and that it
// carries the sidecars — the WAL above all, whose omission is both invisible
// and wrong.
func TestSnapshotDatabaseCopiesTheWholeDatabase(t *testing.T) {
	live := filepath.Join(t.TempDir(), "knowledge.db")
	store, err := knowledge.OpenStore(live)
	if err != nil {
		t.Fatalf("open live store: %v", err)
	}
	const pid = "snap-test"
	if _, err := store.CreateEntity("snapshotted.go", "file", pid); err != nil {
		store.Close()
		t.Fatalf("CreateEntity: %v", err)
	}
	want, err := store.CorpusFingerprint(pid)
	if err != nil {
		store.Close()
		t.Fatalf("fingerprint the live store: %v", err)
	}
	store.Close()

	// A WAL that the close did not checkpoint away is the condition the fix is
	// for, and a cleanly closed Kuzu database usually leaves none — so plant
	// one. Its CONTENT is irrelevant here (reopening a database with a foreign
	// WAL is not what this asserts); its presence is what must survive the
	// copy, because the old code would have left it behind without a word.
	walMarker := []byte("not a real WAL, just a file that must travel")
	if err := os.WriteFile(live+".wal", walMarker, 0o600); err != nil {
		t.Fatalf("plant a WAL: %v", err)
	}

	dir := filepath.Join(t.TempDir(), "snap")
	copyPath, err := snapshotDatabase(live, dir)
	if err != nil {
		t.Fatalf("snapshotDatabase: %v", err)
	}

	// Every sidecar that exists beside the source must exist beside the copy.
	// Driven off the same list snapshotDatabase iterates, so a suffix added
	// there is covered here without editing this test — the duplication of that
	// list across three sites is what produced the bug.
	for _, suffix := range kglib.DatabaseSuffixes() {
		src := live + suffix
		if _, err := os.Stat(src); err != nil {
			continue // absent beside the source; nothing to copy
		}
		if _, err := os.Stat(copyPath + suffix); err != nil {
			t.Errorf("snapshot is missing %q, which exists beside the source: %v", suffix, err)
		}
	}
	if got, err := os.ReadFile(copyPath + ".wal"); err != nil {
		t.Errorf("read the snapshot's WAL: %v", err)
	} else if string(got) != string(walMarker) {
		t.Errorf("snapshot WAL = %q, want the source's contents", got)
	}

	// And the copy is the same corpus, not merely the same file names.
	snap, err := knowledge.OpenStoreReadOnly(copyPath)
	if err != nil {
		t.Fatalf("open the snapshot: %v", err)
	}
	defer snap.Close()
	got, err := snap.CorpusFingerprint(pid)
	if err != nil {
		t.Fatalf("fingerprint the snapshot: %v", err)
	}
	if got != want {
		t.Errorf("snapshot fingerprint %s != live %s — the copy is not the corpus that was measured", got, want)
	}
	if got.Entities != 1 {
		t.Errorf("snapshot holds %d entities, want the 1 written before the copy", got.Entities)
	}
}

func TestResolveEvalLimit(t *testing.T) {
	// The page size and the metric cutoff are separate knobs, and the one
	// combination that must never run is a page shallower than the cutoff: it
	// reports recall@k that is really recall@limit, under the wrong column
	// heading. See resolveEvalLimit for the measurement that forced the split.
	cases := []struct {
		name    string
		limit   int
		k       int
		want    int
		wantErr bool
	}{
		{"unset follows k", 0, 10, 10, false},
		{"negative follows k", -1, 20, 20, false},
		{"equal to k is the old behaviour", 10, 10, 10, false},
		{"deeper page than cutoff is the point", 100, 10, 100, false},
		{"page one short of the cutoff is refused", 9, 10, 0, true},
		{"page far short of the cutoff is refused", 10, 100, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveEvalLimit(tc.limit, tc.k)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("resolveEvalLimit(%d, %d) = %d, want an error",
						tc.limit, tc.k, got)
				}
				// The message has to name both numbers, or the caller cannot
				// tell which one to change.
				for _, want := range []string{
					fmt.Sprintf("--limit %d", tc.limit),
					fmt.Sprintf("--k %d", tc.k),
				} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("error %q does not mention %q", err, want)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveEvalLimit(%d, %d): %v", tc.limit, tc.k, err)
			}
			if got != tc.want {
				t.Errorf("resolveEvalLimit(%d, %d) = %d, want %d",
					tc.limit, tc.k, got, tc.want)
			}
		})
	}
}
