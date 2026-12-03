package cli

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sideways-works/pipelinegen/internal/affected"
	"github.com/sideways-works/pipelinegen/internal/bazel"
	"github.com/sideways-works/pipelinegen/internal/config"
	"github.com/sideways-works/pipelinegen/internal/report"
	"github.com/sideways-works/pipelinegen/internal/testrepo"
)

// A train that left out one of the branch run's suites promotes the one it ran: the branch run's build
// of the landed commit still plans it, takes the train's suite as it ran, runs only the other, and the
// next commit's build waits for that round.
func TestABranchRunPlansACommitATrainLandedWithFewerSuites(t *testing.T) {
	w := newContinuousWorld(t)

	cfg := *w.cfg
	cfg.Suites = maps.Clone(w.cfg.Suites)
	cfg.Suites["stripe"] = cfg.Suites["e2e"]
	cfg.Runs = maps.Clone(w.cfg.Runs)

	full := cfg.Runs["full"]
	full.Record = false
	full.Suites = map[string]config.RunSuite{"e2e": {}, "stripe": {}}
	cfg.Runs["full"] = full
	cfg.Runs["train"] = config.Run{Trigger: config.Trigger{Train: &config.Train{Run: "full"}}, Compare: config.CompareMergedTarget, Select: config.SelectAll, Suites: map[string]config.RunSuite{"e2e": {}}}
	w.cfg = &cfg

	landed := w.push()
	from := report.ID{Run: "train", Change: "train-1", Commit: landed, Proposed: true}

	tr := &report.Reporter{Config: &cfg, ID: from, Store: w.store, GitHub: report.Nowhere{}, Throttle: -1}

	plan := `{"head": "` + strings.Repeat("9", 40) + `", "merged": "` + landed + `", "suites": [{"suite": "e2e", "selected": [{"name": "a.e2e", "label": "//a:e2e"}], "untouched": [], "whole_suite": []}]}`
	if err := report.WritePlan(t.Context(), w.store, from, []byte(plan)); err != nil {
		t.Fatal(err)
	}

	if err := tr.Start(t.Context()); err != nil {
		t.Fatal(err)
	}

	result := filepath.Join(t.TempDir(), "result.json")
	if err := os.WriteFile(result, []byte(`{"passed": true}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := tr.Slice(t.Context(), report.SliceEvent{Suite: "e2e", Slice: "a.e2e", Label: "//a:e2e", Result: result}); err != nil {
		t.Fatal(err)
	}

	if _, err := tr.Suite(t.Context(), "e2e"); err != nil {
		t.Fatal(err)
	}

	if _, err := tr.Finish(t.Context()); err != nil {
		t.Fatal(err)
	}

	ch := w.change(landed)
	if _, err := report.Promote(t.Context(), w.store, &cfg, from, reportID(ch)); err != nil {
		t.Fatal(err)
	}

	got := <-w.decideFirst(t, landed, filepath.Join(t.TempDir(), "handoff"))
	if got.err != nil || !got.run {
		t.Fatalf("the branch run's build of a commit a train landed with fewer suites: %+v", got)
	}

	// the branch run's own plan selects e2e anew; the train's stands for it
	own := &affected.Plan{Head: landed, Suites: []affected.SuitePlan{
		{Suite: "e2e", Selected: []bazel.Slice{{Name: "b.e2e", Label: "//b:e2e"}}},
		{Suite: "stripe", Selected: []bazel.Slice{{Name: "a.stripe", Label: "//a:stripe"}}},
	}}

	r := &report.Reporter{Config: &cfg, ID: reportID(ch), Store: w.store, GitHub: report.Nowhere{}, Throttle: -1}
	if err := startRun(t.Context(), w.store, r, own, nil); err != nil {
		t.Fatal(err)
	}

	stored, ok, err := readPlan(t.Context(), w.store, r.ID)
	if err != nil || !ok {
		t.Fatalf("the branch run's plan: %v %v", ok, err)
	}

	e2e, _ := suitePlan(stored, "e2e")
	stripe, _ := suitePlan(stored, "stripe")

	if e2e.Promoted != "train train-1" || len(e2e.Selected) != 1 || e2e.Selected[0].Name != "a.e2e" || runsHere(e2e, true) {
		t.Errorf("e2e in the branch run's plan: %+v", e2e)
	}

	if stripe.Promoted != "" || !runsHere(stripe, true) {
		t.Errorf("stripe in the branch run's plan: %+v", stripe)
	}

	if s := summary(stored); s != "e2e ran in train train-1, stripe 1 of 1" {
		t.Errorf("the plan's summary: %q", s)
	}

	if state, err := report.RunState(t.Context(), w.store, &cfg, r.ID); err != nil || state != "pending" {
		t.Errorf("the branch run while stripe runs: %q %v", state, err)
	}

	// the round of the landed commit runs stripe: the next commit's build waits for it
	next := w.push()

	select {
	case got := <-w.decideFirst(t, next, filepath.Join(t.TempDir(), "handoff")):
		t.Fatalf("the next commit's build didn't wait for stripe: %+v", got)
	case <-time.After(time.Second):
	}
}

// A suite's deal and tree run nothing of a suite another run's stands for, and say whose it is.
func TestAPromotedSuiteIsDealtNothing(t *testing.T) {
	_, _, store := runEnv(t)

	r := testrepo.New(t)
	r.Write("pipelinegen.yaml", branchConfig)
	commit := r.Commit("config")

	t.Chdir(t.TempDir())

	id := report.ID{Run: "main", Change: "main", Commit: commit}
	plan := `{"head": "` + commit + `", "suites": [{"suite": "e2e", "promoted": "train train-1", "selected": [
		{"name": "e2e/a.spec.ts", "label": "@pipelinegen_deps//slices:e2e/a.spec.ts", "sources": ["e2e/a.spec.ts"]}],
		"untouched": [], "whole_suite": ["reconcile"]}]}`

	if err := report.WritePlan(t.Context(), store, id, []byte(plan)); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code := run(t, "deal", "--run", "main", "--suite", "e2e", "--trigger", r.Dir, "--out", "dealt")
	if code != 0 || !strings.Contains(stdout, "e2e ran in train train-1: nothing to run") {
		t.Fatalf("the deal: %d\n%s%s", code, stdout, stderr)
	}

	for file, want := range map[string]string{"dealt/gate/gate.json": "[]\n", "dealt/batches/batches.json": "[]\n"} {
		if got := readText(t, file); got != want {
			t.Errorf("%s: %q", file, got)
		}
	}

	stdout, stderr, code = run(t, "tree", "--run", "main", "--suite", "e2e", "--trigger", r.Dir, "--out", "tree", "--gate", "tree-gate")
	if code != 0 || !strings.Contains(stdout, "e2e ran in train train-1: nothing to run") {
		t.Fatalf("the tree: %d\n%s%s", code, stdout, stderr)
	}
}
