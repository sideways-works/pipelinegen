package cli

import (
	"context"
	"maps"
	"slices"

	"github.com/sideways-works/pipelinegen/internal/affected"
	"github.com/sideways-works/pipelinegen/internal/bazel"
	"github.com/sideways-works/pipelinegen/internal/config"
	"github.com/sideways-works/pipelinegen/internal/gitstore"
	"github.com/sideways-works/pipelinegen/internal/report"
)

// reuseSources is, of the runs at the plan's tree, each that ran the suite exactly as run does (the same
// params), with the slices of sp its plan tested as sp would: the same target, and whole or
// with every test sp selects. A run whose plan left slices of the suite to a sample, or took the suite
// from another run, stands for none.
func reuseSources(ctx context.Context, cfg *config.Config, store *gitstore.Store, run string, sp affected.SuitePlan, ids []report.ID) ([]report.Source, error) {
	var out []report.Source

	for _, id := range ids {
		if !sameSuiteRun(cfg, run, id.Run, sp.Suite) {
			continue
		}

		plan, ok, err := readPlan(ctx, store, id)
		if err != nil {
			return nil, err
		}

		theirs, ok := suitePlanOf(plan, ok, sp.Suite)
		if !ok || theirs.Promoted != "" || sampledSuite(theirs) {
			continue
		}

		tested := make(map[string]bazel.Slice, len(theirs.Selected))
		for _, sl := range theirs.Selected {
			tested[sl.Name] = sl
		}

		var names []string

		for _, sl := range sp.Selected {
			if t, ok := tested[sl.Name]; ok && covers(t, sl) {
				names = append(names, sl.Name)
			}
		}

		if len(names) > 0 {
			out = append(out, report.Source{ID: id, Slices: names})
		}
	}

	return out, nil
}

// sameSuiteRun tells whether two runs run suite with the same params: a test may read them, so only
// then does one's pass stand for the other's. Secrets are credentials and differ between runs by design.
func sameSuiteRun(cfg *config.Config, a, b, suite string) bool {
	ra, oka := cfg.Runs[a].Suites[suite]
	rb, okb := cfg.Runs[b].Suites[suite]

	return oka && okb && maps.Equal(ra.Params, rb.Params)
}

func sampledSuite(sp affected.SuitePlan) bool {
	return slices.ContainsFunc(sp.Narrowed, func(n affected.Narrowed) bool { return n.Kind == affected.NarrowedSampled })
}

// covers tells whether tested, a slice as another run tested it, ran at least what want selects: the
// same target, and every test, or every test want narrows to.
func covers(tested, want bazel.Slice) bool {
	if tested.Label != want.Label || tested.Kind != want.Kind {
		return false
	}

	if len(tested.Tests) == 0 {
		return true
	}

	if len(want.Tests) == 0 {
		return false
	}

	for _, t := range want.Tests {
		if !slices.Contains(tested.Tests, t) {
			return false
		}
	}

	return true
}
