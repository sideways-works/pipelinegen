package report

import (
	"errors"
	"strings"
	"testing"

	"github.com/sideways-works/pipelinegen/internal/config"
)

func TestALandedTrainsRunIsTheBranchRunsRoundOfItsCommit(t *testing.T) {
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

	green, red := strings.Repeat("a", 40), strings.Repeat("b", 40)
	train := func(commit string) ID { return ID{Run: "train", Change: "train-1", Commit: commit, Proposed: true} }
	main := func(commit string) ID { return ID{Run: "main", Change: "main", Commit: commit} }

	runTrain := func(commit, b string) {
		t.Helper()

		r := &Reporter{Config: cfg, ID: train(commit), Store: testStore(t, remote), GitHub: Nowhere{}, Throttle: -1}

		plan := `{"base": "` + strings.Repeat("0", 40) + `", "head": "` + strings.Repeat("9", 40) + `", "merged": "` + commit + `", "suites": [{"suite": "lint", "selected": [{"label": "//a:lint"}, {"label": "//b:lint"}], "untouched": [], "whole_suite": []}]}`
		if err := WritePlan(ctx, r.Store, r.ID, []byte(plan)); err != nil {
			t.Fatal(err)
		}

		if err := r.Start(ctx); err != nil {
			t.Fatal(err)
		}

		for _, slice := range []string{"a.lint", "b.lint"} {
			result := `{"passed": true}`
			if slice == "b.lint" {
				result = b
			}

			if _, err := r.Slice(ctx, SliceEvent{Suite: "lint", Slice: slice, Label: "//" + slice[:1] + ":lint", Result: writeResult(t, result)}); err != nil {
				t.Fatal(err)
			}
		}

		if _, err := r.Suite(ctx, "lint"); err != nil {
			t.Fatal(err)
		}

		if _, err := r.Finish(ctx); err != nil {
			t.Fatal(err)
		}
	}

	ranOwn := strings.Repeat("c", 40)

	runTrain(green, `{"passed": true}`)
	runTrain(red, `{"passed": false}`)
	runTrain(ranOwn, `{"passed": true}`)

	s := testStore(t, remote)

	if _, err := Promote(ctx, s, cfg, train(red), main(red)); !errors.Is(err, ErrNotPromoted) || !strings.Contains(err.Error(), "is failure, not passed") {
		t.Fatalf("a red candidate: %v", err)
	}

	if state, err := RunState(ctx, s, cfg, main(red)); err != nil || state != "" {
		t.Fatalf("a red candidate leaves the branch run unplanned: %q %v", state, err)
	}

	if _, err := Promote(ctx, s, cfg, train(green), main(red)); !errors.Is(err, ErrNotPromoted) {
		t.Fatalf("another commit: %v", err)
	}

	n, err := Promote(ctx, s, cfg, train(green), main(green))
	if err != nil {
		t.Fatal(err)
	}

	if n < 2 {
		t.Errorf("records copied: %d", n)
	}

	if state, err := RunState(ctx, s, cfg, main(green)); err != nil || state != "success" {
		t.Fatalf("the branch run at the landed commit: %q %v", state, err)
	}

	if got := storedPlan(t, remote, main(green)); strings.Contains(got, "merged") || !strings.Contains(got, `"head":"`+green+`"`) {
		t.Errorf("the branch run's plan tests its own commit, merged into nothing: %s", got)
	}

	passes, err := Passes(ctx, s, "main", "main", []string{green})
	if err != nil {
		t.Fatal(err)
	}

	if len(passes) != 2 || passes["lint/a.lint"].Commit != green || passes["lint/b.lint"].Commit != green {
		t.Errorf("the branch run's passes at the landed commit: %v", passes)
	}

	if _, err := Promote(ctx, s, cfg, train(green), main(green)); err != nil {
		t.Errorf("promoting again: %v", err)
	}

	own := main(ranOwn)
	if err := WritePlan(ctx, s, own, []byte(`{"head": "`+ranOwn+`", "suites": []}`)); err != nil {
		t.Fatal(err)
	}

	if _, err := Promote(ctx, s, cfg, train(ranOwn), own); !errors.Is(err, ErrNotPromoted) || !strings.Contains(err.Error(), "planned "+ranOwn[:12]+" on its own") {
		t.Errorf("a commit the branch run planned on its own: %v", err)
	}
}
