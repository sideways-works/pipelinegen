package report

import (
	"testing"
	"time"

	"github.com/sideways-works/pipelinegen/internal/gitstore"
)

// A build that beats holds its suite for the suite's heartbeat after its newest beat or record; one that
// doesn't, or whose beat is an earlier build's or stamped ahead of the reader's clock, for twice the
// suite's time limit after its newest record.
func TestASuiteLapsesByItsBeatElseByTwiceItsLimit(t *testing.T) {
	cfg := testConfig("", false)
	id := ID{Run: "pr", Change: "pr-7", Commit: "abc123"}
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	at := func(ago time.Duration) gitstore.Ref { return gitstore.Ref{Time: now.Add(-ago)} }
	twice := 2 * time.Duration(cfg.SuiteMinutes("pr", "e2e")) * time.Minute

	for name, tc := range map[string]struct {
		refs  map[string]gitstore.Ref
		beats bool
		at    time.Time
	}{
		"no beat": {
			refs: map[string]gitstore.Ref{id.BeganRef("e2e"): at(time.Hour), id.StateRef("e2e", "a"): at(30 * time.Minute)},
			at:   now.Add(-30 * time.Minute).Add(twice),
		},
		"a fresh beat": {
			refs:  map[string]gitstore.Ref{id.BeganRef("e2e"): at(time.Hour), id.BeatRef("e2e"): at(time.Minute)},
			beats: true, at: now.Add(-time.Minute).Add(15 * time.Minute),
		},
		"a beat older than a record": {
			refs:  map[string]gitstore.Ref{id.BeganRef("e2e"): at(time.Hour), id.BeatRef("e2e"): at(20 * time.Minute), id.StateRef("e2e", "a"): at(10 * time.Minute)},
			beats: true, at: now.Add(5 * time.Minute),
		},
		"a beat gone silent": {
			refs:  map[string]gitstore.Ref{id.BeganRef("e2e"): at(time.Hour), id.BeatRef("e2e"): at(20 * time.Minute)},
			beats: true, at: now.Add(-5 * time.Minute),
		},
		"an earlier build's beat": {
			refs: map[string]gitstore.Ref{id.BeganRef("e2e"): at(time.Hour), id.BeatRef("e2e"): at(2 * time.Hour)},
			at:   now.Add(-time.Hour).Add(twice),
		},
		"a beat ahead of the clock": {
			refs: map[string]gitstore.Ref{id.BeganRef("e2e"): at(time.Hour), id.BeatRef("e2e"): at(-time.Hour)},
			at:   now.Add(-time.Hour).Add(twice),
		},
	} {
		got := SuiteLapse(cfg, tc.refs, id, "e2e", now)
		if got.Beats != tc.beats || !got.At.Equal(tc.at) {
			t.Errorf("%s: %+v, want beats %v at %s", name, got, tc.beats, tc.at)
		}
	}
}

// Another suite's beat holds no suite but its own.
func TestABeatHoldsOnlyItsOwnSuite(t *testing.T) {
	cfg := testConfig("", false)
	id := ID{Run: "pr", Change: "pr-7", Commit: "abc123"}
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	refs := map[string]gitstore.Ref{id.BeganRef("e2e"): {Time: now.Add(-time.Hour)}, id.BeatRef("go"): {Time: now}}
	if got := SuiteLapse(cfg, refs, id, "e2e", now); got.Beats {
		t.Errorf("e2e held by go's beat: %+v", got)
	}
}
