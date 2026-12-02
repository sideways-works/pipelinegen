package cli

import (
	"strings"
	"testing"

	"github.com/sideways-works/pipelinegen/internal/config"
	"github.com/sideways-works/pipelinegen/internal/spec"
	"github.com/sideways-works/pipelinegen/plugin"
)

const trainRunConfig = `pipeline: p
github: {repository: o/r, token: gh}
suites:
  unit: {tag: slice-unit, run_slice: ci/unit-slice.yml}
runs:
  pr:
    trigger: {pull_requests: {base: main}}
    compare: merged_target
    select: affected
    suites: {unit: {}}
  main:
    trigger: {branch: main}
    compare: last_passed
    select: affected
    suites: {unit: {}}
  train:
    trigger: {train: {run: main, labels: [train], green: pr}}
    compare: merged_target
    select: affected
    suites: {unit: {}}
`

func TestARunnerThatCantBuildATrainIsRefusedOne(t *testing.T) {
	cfg, err := config.Parse([]byte(trainRunConfig))
	if err != nil {
		t.Fatal(err)
	}

	if err := runnerRunsTrains(cfg, "concourse", plugin.Description{Version: "v1"}); err == nil || !strings.Contains(err.Error(), "run train is a train, and runner concourse v1 can't build a train run") {
		t.Errorf("a runner without trains: %v", err)
	}

	if err := runnerRunsTrains(cfg, "concourse", plugin.Description{Capabilities: []string{plugin.CapTrains}}); err != nil {
		t.Errorf("a runner with trains: %v", err)
	}

	sp, err := spec.ForRunner(cfg, nil, true)
	if err != nil {
		t.Fatal(err)
	}

	for _, r := range sp.Runs {
		if r.Name != "train" {
			continue
		}

		tr := r.Trigger
		if tr.Kind != plugin.TriggerTrain || tr.Base != "main" || len(tr.Labels) != 1 || tr.SweepEvery != "5m" || tr.Train == nil || tr.Train.Run != "main" || tr.Train.LandToken != "gh" {
			t.Errorf("the train's trigger in the runner's spec: %+v %+v", tr, tr.Train)
		}
	}

	delete(cfg.Runs, "train")

	if err := runnerRunsTrains(cfg, "concourse", plugin.Description{Version: "v1"}); err != nil {
		t.Errorf("no train run: %v", err)
	}
}
