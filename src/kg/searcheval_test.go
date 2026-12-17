package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
