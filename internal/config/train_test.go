package config

import (
	"strings"
	"testing"
	"time"

	"github.com/sideways-works/pipelinegen/plugin"
)

const trainBase = `pipeline: p
github: {repository: o/r, token: gh}
suites:
  e2e:
    tag: slice-e2e
    run_slice: ci/e2e-slice.yml
    secrets: {batch: {SECRET}}
  unit:
    tag: slice-unit
    run_slice: ci/unit-slice.yml
runs:
  pr:
    trigger: {pull_requests: {base: main}}
    compare: merged_target
    select: affected
    suites: {e2e: {}, unit: {}}
  main:
    trigger: {branch: main, continuous: true}
    compare: last_passed
    select: affected
    suites: {e2e: {}, unit: {}}
  train:
    trigger: {train: {TRAIN}}
    compare: merged_target
    select: affected
    suites: {e2e: {}, unit: {}}
`

func trainConfig(train, secret string) string {
	return strings.NewReplacer("TRAIN", train, "SECRET", secret).Replace(trainBase)
}

func TestATrainLandsOnABranchRunAndTestsItsSuites(t *testing.T) {
	cfg, err := Parse([]byte(trainConfig("run: main, labels: [train], green: pr", "API: api")))
	if err != nil {
		t.Fatal(err)
	}

	r := cfg.Runs["train"]
	if !r.Proposed() || cfg.Runs["main"].Proposed() || !cfg.Runs["pr"].Proposed() {
		t.Errorf("proposed: train %v, main %v, pr %v", r.Proposed(), cfg.Runs["main"].Proposed(), cfg.Runs["pr"].Proposed())
	}

	tr := r.Trigger.Train
	if tr.SizeOrDefault() != DefaultTrainSize || tr.Missed() != DefaultMissedAfter || tr.EveryOrDefault() != 5*time.Minute {
		t.Errorf("defaults: size %d, missed %s, every %s", tr.SizeOrDefault(), tr.Missed(), tr.EveryOrDefault())
	}

	if got := cfg.TrainBranch("train"); got != "main" {
		t.Errorf("the train's branch: %q", got)
	}

	if got := cfg.TrainBranch("main"); got != "" {
		t.Errorf("a branch run has no train: %q", got)
	}

	cfg, err = Parse([]byte(trainConfig("run: main, size: 2, labels: [train], green: pr, every: 10m, missed_after: 20m", "API: api")))
	if err != nil {
		t.Fatal(err)
	}

	tr = cfg.Runs["train"].Trigger.Train
	if tr.SizeOrDefault() != 2 || tr.Missed() != 20*time.Minute || tr.EveryOrDefault() != 10*time.Minute {
		t.Errorf("set: size %d, missed %s, every %s", tr.SizeOrDefault(), tr.Missed(), tr.EveryOrDefault())
	}

	// a train may leave out a suite, which the run it lands on runs itself
	fewer := strings.Replace(trainConfig("run: main, labels: [train], green: pr", "API: api"),
		"green: pr}}\n    compare: merged_target\n    select: affected\n    suites: {e2e: {}, unit: {}}\n", "green: pr}}\n    compare: merged_target\n    select: affected\n    suites: {unit: {}}\n", 1)
	if !strings.HasSuffix(fewer, "suites: {unit: {}}\n") {
		t.Fatalf("the train's suites weren't replaced:\n%s", fewer)
	}

	if _, err := Parse([]byte(fewer)); err != nil {
		t.Errorf("a train with fewer suites: %v", err)
	}
}

func TestATrainThatCantStandForItsBranchRunIsRefused(t *testing.T) {
	ok := "run: main, labels: [train], green: pr"

	cases := map[string]struct{ text, want string }{
		"no run":              {trainConfig("labels: [train], green: pr", "API: api"), "train needs run"},
		"an unknown run":      {trainConfig("run: nope, labels: [train], green: pr", "API: api"), `train.run names no run: "nope"`},
		"a run of changes":    {trainConfig("run: pr, labels: [train], green: pr", "API: api"), "train.run pr is no branch run"},
		"no labels":           {trainConfig("run: main, green: pr", "API: api"), "train needs labels"},
		"no green":            {trainConfig("run: main, labels: [train]", "API: api"), "train needs green"},
		"green is a branch":   {trainConfig("run: main, labels: [train], green: main", "API: api"), `train.green "main" is no pull_requests run`},
		"too long":            {trainConfig("run: main, size: 9, labels: [train], green: pr", "API: api"), "train.size is from 1 to 8"},
		"every too often":     {trainConfig("run: main, labels: [train], green: pr, every: 30s", "API: api"), "train.every needs a period of a minute or more"},
		"another compare":     {strings.Replace(trainConfig(ok, "API: api"), "trigger: {train: {"+ok+"}}\n    compare: merged_target", "trigger: {train: {"+ok+"}}\n    compare: last_passed", 1), "a train compares its candidate with the tip it was built on"},
		"another run's suite": {strings.Replace(trainConfig(ok, "API: api"), "{branch: main, continuous: true}\n    compare: last_passed\n    select: affected\n    suites: {e2e: {}, unit: {}}", "{branch: main, continuous: true}\n    compare: last_passed\n    select: affected\n    suites: {e2e: {}}", 1), "suite unit isn't the run main's: a train runs only suites of the run it lands on, [e2e]"},
		"no suites":           {strings.Replace(trainConfig(ok, "API: api"), "{train: {"+ok+"}}\n    compare: merged_target\n    select: affected\n    suites: {e2e: {}, unit: {}}", "{train: {"+ok+"}}\n    compare: merged_target\n    select: affected\n    suites: {}", 1), "a train runs suites of the run it lands on, main: [e2e unit]"},
		"another select":      {strings.Replace(trainConfig(ok, "API: api"), "{train: {"+ok+"}}\n    compare: merged_target\n    select: affected", "{train: {"+ok+"}}\n    compare: merged_target\n    select: all", 1), "a train selects as the run it lands on does: select affected"},
		"and a branch":        {strings.Replace(trainConfig(ok, "API: api"), "trigger: {train: {"+ok+"}}", "trigger: {branch: main, train: {"+ok+"}}", 1), "trigger needs exactly one of branch, pull_requests, timer, manual or train"},
	}

	cfg, err := Parse([]byte(trainConfig(ok, "API: gh")))
	if err != nil {
		t.Fatal(err)
	}

	if got := cfg.WritingSecrets("train"); len(got) != 1 || !strings.Contains(got[0], "task e2e/batch is given gh, a token that can write") {
		t.Errorf("a candidate runs the pull requests' code, so its tasks hold no token that writes: %q", got)
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(c.text))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("want %q, got %v", c.want, err)
			}
		})
	}
}

func TestATrainPushesWithTheLandToken(t *testing.T) {
	ok := "run: main, labels: [train], green: pr"
	split := "tokens: {read: r, changes: c, report: p, store: s}"

	one, err := Parse([]byte(trainConfig(ok, "API: api")))
	if err != nil || one.GitHub.TokenFor(plugin.PurposeLand) != "gh" {
		t.Fatalf("one token lands too: %v", err)
	}

	text := strings.Replace(trainConfig(ok, "API: api"), "github: {repository: o/r, token: gh}", "github: {repository: o/r, "+split+"}", 1)
	if _, err := Parse([]byte(text)); err == nil || !strings.Contains(err.Error(), "github.tokens.land is missing") {
		t.Errorf("tokens by purpose and no land token: %v", err)
	}

	landing := strings.Replace(text, split, "tokens: {read: r, changes: c, report: p, store: s, land: l}", 1)

	cfg, err := Parse([]byte(landing))
	if err != nil || cfg.GitHub.TokenFor(plugin.PurposeLand) != "l" {
		t.Fatalf("the land token: %v", err)
	}

	if _, ok := cfg.GitHub.SplitTokens()[plugin.PurposeLand]; ok {
		t.Error("the land token is no pipelinegen step's but the train's")
	}
}

// A train's titles rule refuses what may not land; a rule that refuses nothing, or no pattern, is refused.
func TestATrainsTitlesRule(t *testing.T) {
	cfg, err := Parse([]byte(trainConfig(`run: main, labels: [train], green: pr, titles: {match: '^(feat|fix)(\(.+\))?!?: \S', max: 72}`, "API: api")))
	if err != nil {
		t.Fatal(err)
	}

	rule := cfg.Runs["train"].Trigger.Train.Titles

	for title, want := range map[string]string{
		"feat(train): titles":              "",
		"fix!: a break":                    "",
		"Update things":                    "doesn't match",
		"feat: " + strings.Repeat("x", 67): "73 characters, more than train.titles.max (72)",
	} {
		if got := rule.Refuses(title); want == "" && got != "" || !strings.Contains(got, want) {
			t.Errorf("%q: %q, want %q", title, got, want)
		}
	}

	if (*TrainTitles)(nil).Refuses("anything") != "" {
		t.Error("no rule refuses nothing")
	}

	for _, bad := range []string{"titles: {}", "titles: {max: -1}", "titles: {match: '('}"} {
		if _, err := Parse([]byte(trainConfig("run: main, labels: [train], green: pr, "+bad, "API: api"))); err == nil {
			t.Errorf("%s: accepted", bad)
		}
	}
}
