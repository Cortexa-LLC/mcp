package main

import (
	"errors"
	"strings"
	"testing"
)

// An empty recipe stamp means two different things, and `kg meta` is the only
// place that can tell them apart — it holds both the stamp and the graph.
//
// Collapsing both into a bare "(unknown)" is what this guards against: the
// case that matters is a graph embedded before the stamp existed, whose
// vectors really are an older recipe and really do want a rebuild. That is
// indistinguishable, from the stamp alone, from a graph with nothing embedded
// at all, which wants nothing.
func TestEmbedRecipeDescription(t *testing.T) {
	probeFailed := errors.New("probe failed")
	cases := []struct {
		name             string
		stamp            string
		hasEntityVectors bool
		probeErr         error
		want             string
		wantContains     []string
	}{
		{
			name:  "a recorded recipe is reported verbatim",
			stamp: "2", hasEntityVectors: true, want: "2",
		},
		{
			name:  "a recorded recipe is reported even with nothing embedded",
			stamp: "2", hasEntityVectors: false, want: "2",
		},
		{
			name:  "no stamp and no vectors is simply unknown",
			stamp: "", hasEntityVectors: false, want: "(unknown)",
		},
		{
			// The whole point of the probe.
			name:  "no stamp with vectors names the remedy",
			stamp: "", hasEntityVectors: true,
			wantContains: []string{"unknown", "predate", "kg embed --reset"},
		},
		{
			// A probe that failed is not evidence. Recommending a rebuild on it
			// would be advice this command cannot justify.
			name:  "an unanswerable probe falls back to plain unknown",
			stamp: "", hasEntityVectors: true, probeErr: probeFailed,
			want: "(unknown)",
		},
		{
			name:  "a recorded recipe survives a failed probe",
			stamp: "2", hasEntityVectors: false, probeErr: probeFailed, want: "2",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := embedRecipeDescription(c.stamp, c.hasEntityVectors, c.probeErr)
			if c.want != "" && got != c.want {
				t.Fatalf("embedRecipeDescription(%q, %v, %v) = %q, want %q",
					c.stamp, c.hasEntityVectors, c.probeErr, got, c.want)
			}
			for _, want := range c.wantContains {
				if !strings.Contains(got, want) {
					t.Errorf("embedRecipeDescription(%q, %v, %v) = %q, missing %q",
						c.stamp, c.hasEntityVectors, c.probeErr, got, want)
				}
			}
		})
	}

	// Stated separately because it is the property, not an example: the two
	// empty-stamp cases must not render the same. A reader who sees the same
	// text either way learns nothing from it.
	withVectors := embedRecipeDescription("", true, nil)
	without := embedRecipeDescription("", false, nil)
	if withVectors == without {
		t.Errorf("both empty-stamp cases render as %q; a graph whose vectors predate the "+
			"stamp needs a rebuild and one with no vectors needs nothing, and this is "+
			"the only surface that can tell them apart", withVectors)
	}
}
