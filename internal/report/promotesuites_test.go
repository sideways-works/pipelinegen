package report

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/sideways-works/pipelinegen/internal/config"
)

// A train that leaves out a suite of the branch run promotes the suites it ran and no plan: the branch run
// plans the landed commit itself and passes there only once the suite the train left out passed too.
func TestATrainWithFewerSuitesPromotesOnlyThose(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	remote := bareRemote(t)

	cfg := &config.Config{
		Git: config.Git{Remote: remote},
		Runs: map[string]config.Run{
			"main":  {Trigger: config.Trigger{Branch: "main"}, Compare: config.CompareLastPassed, Select: config.SelectAffected, Suites: map[string]config.RunSuite{"lint": {}, "stripe": {}}},
			"train": {Trigger: config.Trigger{Train: &config.Train{Run: "main"}}, Compare: config.CompareMergedTarget, Select: config.SelectAffected, Suites: map[string]config.RunSuite{"lint": {}}},
		},
		Suites: map[string]config.Suite{"lint": {}, "stripe": {}},
	}

	landed, other := strings.Repeat("a", 40), strings.Repeat("c", 40)
	train := func(commit string) ID { return ID{Run: "train", Change: "train-1", Commit: commit, Proposed: true} }
	main := func(commit string) ID { return ID{Run: "main", Change: "main", Commit: commit} }

	for _, commit := range []string{landed, other} {
		r := &Reporter{Config: cfg, ID: train(commit), Store: testStore(t, remote), GitHub: Nowhere{}, Throttle: -1}

		plan := `{"head": "` + strings.Repeat("9", 40) + `", "merged": "` + commit + `", "suites": [{"suite": "lint", "selected": [{"label": "//a:lint"}], "untouched": [], "whole_suite": []}]}`
		if err := WritePlan(ctx, r.Store, r.ID, []byte(plan)); err != nil {
			t.Fatal(err)
		}

		if err := r.Start(ctx); err != nil {
			t.Fatal(err)
		}

		if err := RecordBegan(ctx, r.Store, r.ID, "lint", ""); err != nil {
			t.Fatal(err)
		}

		if _, err := r.Slice(ctx, SliceEvent{Suite: "lint", Slice: "a.lint", Label: "//a:lint", Result: writeResult(t, `{"passed": true}`)}); err != nil {
			t.Fatal(err)
		}

		if _, err := r.Suite(ctx, "lint"); err != nil {
			t.Fatal(err)
		}

		if _, err := r.Finish(ctx); err != nil {
			t.Fatal(err)
		}
	}

	s := testStore(t, remote)

	if suites, all := PromotedSuites(cfg, "train", "main"); all || !slices.Equal(suites, []string{"lint"}) {
		t.Fatalf("promoted suites: %v, all %v", suites, all)
	}

	if n, err := Promote(ctx, s, cfg, train(landed), main(landed)); err != nil || n < 2 {
		t.Fatalf("promote: %d records, %v", n, err)
	}

	// no plan: the branch run plans the commit itself, and isn't green there yet
	if state, err := RunState(ctx, s, cfg, main(landed)); err != nil || state != "" {
		t.Fatalf("the branch run at the landed commit before it planned: %q %v", state, err)
	}

	p, ok, err := ReadPromotion(ctx, s, main(landed))
	if err != nil || !ok || !p.of(train(landed)) || !slices.Equal(p.Suites, []string{"lint"}) || p.By() != "train train-1" {
		t.Fatalf("the promotion: %+v %v %v", p, ok, err)
	}

	end, ok, err := s.First(ctx, []string{main(landed).EndRef("lint")})
	if err != nil || !ok {
		t.Fatalf("lint's end isn't promoted: %v", err)
	}

	// the branch run never begins lint, so a build of it tried again before its own suites began sees
	// none begun
	if began, err := s.List(ctx, main(landed).BeganRef("")); err != nil || len(began) > 0 {
		t.Fatalf("began marks promoted: %v %v", began, err)
	}

	// the branch run's own plan, as its planner writes it, takes lint from the train
	r := &Reporter{Config: cfg, ID: main(landed), Store: s, GitHub: Nowhere{}, Throttle: -1}

	plan := `{"head": "` + landed + `", "suites": [` +
		`{"suite": "lint", "promoted": "train train-1", "selected": [{"label": "//a:lint"}], "untouched": [], "whole_suite": []}, ` +
		`{"suite": "stripe", "selected": [{"label": "//a:stripe"}], "untouched": [], "whole_suite": []}]}`
	if err := WritePlan(ctx, s, r.ID, []byte(plan)); err != nil {
		t.Fatal(err)
	}

	if err := r.Start(ctx); err != nil {
		t.Fatal(err)
	}

	if state, err := RunState(ctx, s, cfg, r.ID); err != nil || state != "pending" {
		t.Fatalf("the branch run while stripe runs: %q %v", state, err)
	}

	// lint's end is the train's, left as it is
	if ok, err := r.Suite(ctx, "lint"); err != nil || !ok {
		t.Fatalf("lint's end in the branch run: %v %v", ok, err)
	}

	if again, _, err := s.First(ctx, []string{main(landed).EndRef("lint")}); err != nil || again.Commit != end.Commit {
		t.Fatalf("lint's end was written again: %v", err)
	}

	if _, err := Promote(ctx, s, cfg, train(landed), main(landed)); err != nil {
		t.Errorf("promoting again once the branch run planned: %v", err)
	}

	if _, err := r.Slice(ctx, SliceEvent{Suite: "stripe", Slice: "a.stripe", Label: "//a:stripe", Result: writeResult(t, `{"passed": true}`)}); err != nil {
		t.Fatal(err)
	}

	if _, err := r.Suite(ctx, "stripe"); err != nil {
		t.Fatal(err)
	}

	if state, err := RunState(ctx, s, cfg, r.ID); err != nil || state != "success" {
		t.Fatalf("the branch run once stripe passed: %q %v", state, err)
	}

	if err := WritePlan(ctx, s, main(other), []byte(`{"head": "`+other+`", "suites": []}`)); err != nil {
		t.Fatal(err)
	}

	if _, err := Promote(ctx, s, cfg, train(other), main(other)); !errors.Is(err, ErrNotPromoted) || !strings.Contains(err.Error(), "planned "+other[:12]+" on its own") {
		t.Errorf("a commit the branch run planned on its own: %v", err)
	}
}
