package report

import (
	"strings"
	"testing"
	"time"

	"github.com/sideways-works/pipelinegen/internal/config"
)

func TestARunTakesThePassesOfAnotherRunAtTheSameTree(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	remote := bareRemote(t)

	suites := map[string]config.RunSuite{"lint": {}}
	cfg := &config.Config{
		Git: config.Git{Remote: remote},
		Runs: map[string]config.Run{
			"main":  {Trigger: config.Trigger{Branch: "main"}, Compare: config.CompareLastPassed, Select: config.SelectAffected, Suites: suites},
			"train": {Trigger: config.Trigger{Train: &config.Train{Run: "main"}}, Compare: config.CompareMergedTarget, Select: config.SelectAffected, Suites: suites},
		},
		Suites: map[string]config.Suite{"lint": {}},
	}

	tree, other := strings.Repeat("e", 40), strings.Repeat("f", 40)
	plan := `{"base": "` + strings.Repeat("0", 40) + `", "head": "` + strings.Repeat("9", 40) + `", "suites": [{"suite": "lint", "selected": [{"label": "//a:lint"}, {"label": "//b:lint"}, {"label": "//c:lint"}], "untouched": [], "whole_suite": []}]}`

	// a train's candidate at the tree passed a and c and failed b
	train := ID{Run: "train", Change: "train-1", Commit: strings.Repeat("a", 40), Proposed: true}
	r := &Reporter{Config: cfg, ID: train, Store: testStore(t, remote), GitHub: Nowhere{}, Throttle: -1}

	if err := WritePlan(ctx, r.Store, train, []byte(plan)); err != nil {
		t.Fatal(err)
	}

	if err := MarkTree(ctx, r.Store, train, tree); err != nil {
		t.Fatal(err)
	}

	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}

	for slice, result := range map[string]string{"a.lint": `{"passed": true}`, "b.lint": `{"passed": false}`, "c.lint": `{"passed": true}`} {
		if _, err := r.Slice(ctx, SliceEvent{Suite: "lint", Slice: slice, Label: "//" + slice[:1] + ":lint", Result: writeResult(t, result)}); err != nil {
			t.Fatal(err)
		}
	}

	// main's commit holds the same tree; c already ran in main's own build
	main := ID{Run: "main", Change: "main", Commit: strings.Repeat("b", 40)}
	m := &Reporter{Config: cfg, ID: main, Store: testStore(t, remote), GitHub: Nowhere{}, Throttle: -1}

	if err := WritePlan(ctx, m.Store, main, []byte(plan)); err != nil {
		t.Fatal(err)
	}

	if err := MarkTree(ctx, m.Store, main, tree); err != nil {
		t.Fatal(err)
	}

	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}

	if _, err := m.Slice(ctx, SliceEvent{Suite: "lint", Slice: "c.lint", Label: "//c:lint", Result: writeResult(t, `{"passed": false}`)}); err != nil {
		t.Fatal(err)
	}

	s := testStore(t, remote)

	if ids, err := RunsAtTree(ctx, s, other, []string{"train"}); err != nil || len(ids) != 0 {
		t.Fatalf("another tree: %v %v", ids, err)
	}

	if ids, err := RunsAtTree(ctx, s, tree, []string{"everything"}); err != nil || len(ids) != 0 {
		t.Fatalf("runs the config doesn't name: %v %v", ids, err)
	}

	ids, err := RunsAtTree(ctx, s, tree, []string{"train", "main"})
	if err != nil || len(ids) != 2 {
		t.Fatalf("the runs at the tree: %v %v", ids, err)
	}

	all := []string{"a.lint", "b.lint", "c.lint"}
	sources := []Source{{ID: ids[0], Slices: all}, {ID: ids[1], Slices: all}}

	// a source stands only for the slices it is given
	if took, err := Reuse(ctx, s, main, "lint", []Source{{ID: train, Slices: []string{"b.lint"}}}); err != nil || len(took) != 0 {
		t.Fatalf("a slice the source may not stand for: %v %v", took, err)
	}

	took, err := Reuse(ctx, s, main, "lint", sources)
	if err != nil {
		t.Fatal(err)
	}

	if took["train train-1"] != 1 || len(took) != 1 {
		t.Fatalf("only a, which the train passed and main hasn't run: %v", took)
	}

	states, err := States(ctx, s, main, "lint")
	if err != nil {
		t.Fatal(err)
	}

	if states["a.lint"] != Passed || states["b.lint"] != Pending || states["c.lint"] != Failed {
		t.Fatalf("a taken, b left to run, main's own c kept: %v", states)
	}

	snap, err := readSnapshot(ctx, s, cfg, main)
	if err != nil {
		t.Fatal(err)
	}

	run := buildRun(main, snap, nil)

	for _, sl := range run.Suites[0].Slices {
		if want := map[string]string{"a.lint": "train train-1"}[sl.Name]; sl.Reused != want {
			t.Fatalf("%s reused from %q, want %q", sl.Name, sl.Reused, want)
		}
	}

	if _, desc := run.Suites[0].Status(); !strings.Contains(desc, "1 passed in another run at this tree") {
		t.Fatalf("the status says what was taken: %s", desc)
	}

	if took, err := Reuse(ctx, s, main, "lint", sources); err != nil || len(took) != 0 {
		t.Fatalf("taken once: %v %v", took, err)
	}

	// once the train's records are swept, its mark goes with them, and main's stays
	if _, err := Sweep(ctx, s, time.Now().Add(30*24*time.Hour), Keep{Runs: KeepRuns{Age: 7 * 24 * time.Hour}, PerRun: map[string]KeepRuns{"main": {Last: 5}}}, nil); err != nil {
		t.Fatal(err)
	}

	if ids, err := RunsAtTree(ctx, s, tree, []string{"train", "main"}); err != nil || len(ids) != 1 || ids[0].Run != "main" {
		t.Fatalf("after the sweep: %v %v", ids, err)
	}
}

func TestATreeMarkNeedsATreeID(t *testing.T) {
	t.Parallel()

	s := testStore(t, bareRemote(t))
	id := ID{Run: "main", Change: "main", Commit: strings.Repeat("b", 40)}

	if err := MarkTree(t.Context(), s, id, ""); err != nil {
		t.Fatalf("no tree, no mark: %v", err)
	}

	if err := MarkTree(t.Context(), s, id, "../x"); err == nil {
		t.Fatal("a tree that is no id was marked")
	}
}
