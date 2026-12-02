package cli

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sideways-works/pipelinegen/internal/report"
)

// A train promotes its candidate's run to the branch run before it pushes it: the branch run's build of
// the landed commit then finds it run, and the build of the next commit waits for no round of it.
func TestAPromotedCommitIsRunAndTheNextBuildWaitsForNothing(t *testing.T) {
	w := newContinuousWorld(t)

	landed := w.push()
	ch := w.change(landed)

	// a promoted run attaches no lists
	cfg := *w.cfg
	cfg.Runs = maps.Clone(w.cfg.Runs)
	run := cfg.Runs["full"]
	run.Record = false
	cfg.Runs["full"] = run

	r := &report.Reporter{Config: &cfg, ID: reportID(ch), Store: w.store, GitHub: report.Nowhere{}, Throttle: -1}

	plan := `{"head": "` + landed + `", "suites": [{"suite": "e2e", "selected": [{"label": "//a:e2e"}], "untouched": [], "whole_suite": []}]}`
	if err := report.WritePlan(t.Context(), w.store, r.ID, []byte(plan)); err != nil {
		t.Fatal(err)
	}

	if err := r.Start(t.Context()); err != nil {
		t.Fatal(err)
	}

	result := filepath.Join(t.TempDir(), "result.json")
	if err := os.WriteFile(result, []byte(`{"passed": true}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := r.Slice(t.Context(), report.SliceEvent{Suite: "e2e", Slice: "a.e2e", Label: "//a:e2e", Result: result}); err != nil {
		t.Fatal(err)
	}

	if _, err := r.Suite(t.Context(), "e2e"); err != nil {
		t.Fatal(err)
	}

	if _, err := r.Finish(t.Context()); err != nil {
		t.Fatal(err)
	}

	gate := filepath.Join(t.TempDir(), "handoff")

	got := <-w.decideFirst(t, landed, gate)
	if got.err != nil || got.run || got.out != "full "+landed[:12]+": nothing changed since the full of "+landed[:12]+": not run\n" {
		t.Fatalf("the branch run's build of the landed commit: %+v", got)
	}

	w.gateShut(t, gate, landed)

	next := w.push()

	select {
	case got := <-w.decideFirst(t, next, filepath.Join(t.TempDir(), "handoff")):
		if got.err != nil || !got.run || strings.Contains(got.out, "waiting for the round") {
			t.Fatalf("the next commit's build: %+v", got)
		}
	case <-time.After(time.Minute):
		t.Fatal("the next commit's build waits for a round of the landed commit")
	}
}
