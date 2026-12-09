package cli

import (
	"strings"
	"testing"

	"github.com/sideways-works/pipelinegen/internal/gitstore/storetest"
	"github.com/sideways-works/pipelinegen/internal/report"
	"github.com/sideways-works/pipelinegen/internal/runs"
)

// A commit a train landed while the run at its base still ran passes for last_passed only once that base
// has passed: a base that failed sends the walk past both, one still going holds the commit as going.
func TestALandingOnABaseStillRunningPassesOnlyOnceItsBaseHas(t *testing.T) {
	store := storetest.Open(t, storetest.Bare(t))
	ch := runs.Change{Run: "main", ID: "main", Branch: "main"}

	tip, base, older := strings.Repeat("c", 40), strings.Repeat("b", 40), strings.Repeat("a", 40)
	if err := report.MarkOpenBase(t.Context(), store, report.ID{Run: "main", Change: "main", Commit: tip}, base); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		base, want string
		inFlight   bool
	}{
		{"success", tip, false},
		{"failure", older, false},
		{"error", older, false},
		{"pending", older, false},
	} {
		states := map[string]string{tip: "success", base: c.base, older: "success"}

		got, inFlight, err := baseAmong([]string{tip, base, older}, openBased(t.Context(), store, ch, func(commit string) (string, error) { return states[commit], nil }))
		if err != nil || got != c.want || inFlight != c.inFlight {
			t.Errorf("base %s: last passed %s (going %v), %v; want %s", c.base, short12(got), inFlight, err, short12(c.want))
		}
	}

	// with nothing passed further back, a tip whose base still runs is the run still going
	states := map[string]string{tip: "success", base: "pending"}

	if got, inFlight, err := baseAmong([]string{tip, base}, openBased(t.Context(), store, ch, func(commit string) (string, error) { return states[commit], nil })); err != nil || got != tip || !inFlight {
		t.Errorf("no pass further back: %s (going %v), %v", short12(got), inFlight, err)
	}

	// a commit landed on a base that had passed carries no mark, and counts as its status says
	states = map[string]string{base: "success", older: "failure"}

	if got, _, err := baseAmong([]string{base, older}, openBased(t.Context(), store, ch, func(commit string) (string, error) { return states[commit], nil })); err != nil || got != base {
		t.Errorf("an unmarked pass: %s, %v", short12(got), err)
	}
}
