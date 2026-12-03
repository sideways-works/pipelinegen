package cli

import (
	"encoding/json"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sideways-works/pipelinegen/internal/config"
	"github.com/sideways-works/pipelinegen/internal/gitstore"
	"github.com/sideways-works/pipelinegen/internal/gitstore/storetest"
	"github.com/sideways-works/pipelinegen/internal/report"
	"github.com/sideways-works/pipelinegen/internal/runs"
	"github.com/sideways-works/pipelinegen/internal/spec"
	"github.com/sideways-works/pipelinegen/plugin"
)

const continuousConfig = `
pipeline: shop
suites:
  e2e:
    tag: slice-e2e
    run_slice: ci/tasks/e2e-slice.yml
git: {remote: "REMOTE"}
concourse: {url: "https://ci", repository: {uri: x}, planner: {image: {repository: p}, digest: "sha256:x", bootstrap: {release: {version: v1, sha256: 0000000000000000000000000000000000000000000000000000000000000000}, bazelisk: {version: v1, sha256: 0000000000000000000000000000000000000000000000000000000000000000}}}}
runs:
  full:
    trigger: {branch: main, continuous: true}
    compare: none
    select: all
    record: true
    suites: {e2e: {}}
`

type continuousWorld struct {
	root, trigger string
	first         string
	cfg           *config.Config
	store         *gitstore.Store
	push          func() string
}

func newContinuousWorld(t *testing.T) *continuousWorld {
	t.Helper()

	old := roundPoll
	roundPoll = 50 * time.Millisecond

	t.Cleanup(func() { roundPoll = old })

	remote := storetest.Bare(t)

	cfgText := strings.Replace(continuousConfig, "REMOTE", remote, 1)
	if onBranchStore {
		cfgText += "store: {backend: branch}\n"
	}

	w := &continuousWorld{root: t.TempDir(), trigger: filepath.Join(t.TempDir(), "trigger")}
	writeFile(t, filepath.Join(w.root, config.FileName), cfgText)

	work := t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()

		out, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.test"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}

		return strings.TrimSpace(string(out))
	}

	git(work, "init", "-q", "-b", "main")

	w.push = func() string {
		t.Helper()

		git(work, "commit", "-q", "--allow-empty", "-m", "next")
		git(work, "push", "-q", "--force", remote, "HEAD:refs/heads/main")

		return git(work, "rev-parse", "HEAD")
	}

	w.first = w.push()

	if out, err := exec.CommandContext(t.Context(), "git", "clone", "-q", remote, w.trigger).CombinedOutput(); err != nil {
		t.Fatalf("clone: %v: %s", err, out)
	}

	cfg, err := config.Parse([]byte(cfgText))
	if err != nil {
		t.Fatal(err)
	}

	w.cfg = cfg
	w.store = openStore(cfg)

	t.Cleanup(func() {
		if err := w.store.Close(); err != nil {
			t.Error(err)
		}
	})

	for k, v := range map[string]string{envGitURL: "", envToken: "", envJobURL: "", envPR: "", envAPIURL: "", serialPlanEnv: ""} {
		t.Setenv(k, v)
	}

	return w
}

// serialPlanEnv is what a planning job written for serial builds still sets
// on its plan step; the step reads it no more.
const serialPlanEnv = "PIPELINEGEN_SERIAL_PLAN"

func (w *continuousWorld) change(commit string) runs.Change {
	return runs.Change{Run: "full", ID: "main", Commit: commit, Branch: "main"}
}

func TestAContinuousTriggerIsABranchsOwn(t *testing.T) {
	base := strings.Replace(continuousConfig, "REMOTE", "file:///nowhere", 1)

	for why, text := range map[string]string{
		"with a timer":           strings.Replace(base, "{branch: main, continuous: true}", "{branch: main, continuous: true, timer: {start: 1:00 AM, stop: 2:00 AM}}", 1),
		"manual":                 strings.Replace(base, "{branch: main, continuous: true}", "{branch: main, continuous: true, manual: true}", 1),
		"without a branch":       strings.Replace(base, "{branch: main, continuous: true}", "{continuous: true}", 1),
		"idle_minutes elsewhere": strings.Replace(base, "{branch: main, continuous: true}", "{branch: main}\n    idle_minutes: 30", 1),
		"idle_minutes below one": strings.Replace(base, "    record: true\n", "    record: true\n    idle_minutes: -1\n", 1),
	} {
		if _, err := config.Parse([]byte(text)); err == nil {
			t.Errorf("%s: accepted", why)
		}
	}

	cfg, err := config.Parse([]byte(strings.Replace(base, "    record: true\n", "    record: true\n    idle_minutes: 45\n    turn_minutes: 20\n", 1)))
	if err != nil || cfg.IdleLength("full") != 45 || !strings.Contains(strings.Join(cfg.Notices, "\n"), "turn_minutes is no longer read") || len(cfg.Warnings) != 0 {
		t.Fatalf("idle_minutes: %v %v %v", err, cfg.Notices, cfg.Warnings)
	}

	// Without it, the idle bound is the start step, the prepare and one batch.
	if plain, err := config.Parse([]byte(base)); err != nil || plain.IdleLength("full") != config.DefaultStepMinutes+2*config.DefaultSuiteMinutes+10 {
		t.Fatalf("the default idle bound: %v %d", err, plain.IdleLength("full"))
	}

	sp, err := spec.From(cfg)
	if err != nil || len(sp.Runs) != 1 || sp.Runs[0].Trigger.Kind != plugin.TriggerContinuous || sp.Runs[0].Trigger.Branch != "main" {
		t.Fatalf("the runner's spec: %+v %v", sp, err)
	}

	if err := runnerRunsContinuous(cfg, "concourse", plugin.Description{Version: "v1"}); err == nil || !strings.Contains(err.Error(), "can't build a continuous run") {
		t.Fatalf("a runner without the capability: %v", err)
	}

	if err := runnerRunsContinuous(cfg, "concourse", plugin.Description{Capabilities: []string{plugin.CapContinuous}}); err != nil {
		t.Fatalf("a runner of continuous runs: %v", err)
	}

	// a runner that still says it runs a job's builds one at a time is asked
	// for nothing of the kind
	old := plugin.Description{Capabilities: []string{plugin.CapContinuous, "serial_jobs"}}
	if err := runnerRunsContinuous(cfg, "concourse", old); err != nil {
		t.Fatal(err)
	}

	data, err := json.Marshal(sp)
	if err != nil || strings.Contains(string(data), "serial") {
		t.Fatalf("the spec asks for a serial job: %s %v", data, err)
	}
}

// A planning build hands a commit on only when it wrote the commit's plan: a build of a commit planned
// before, a rerun by hand say, hands nothing on, so the suite jobs that ran it never wait on it again.
func TestAPlanningBuildOfACommitPlannedBeforeHandsNothingOn(t *testing.T) {
	w := newContinuousWorld(t)
	ch := w.change(w.first)

	writePlan := func() error {
		return report.WritePlan(t.Context(), w.store, reportID(ch), []byte(`{"head": "`+w.first+`", "suites": []}`))
	}

	first := filepath.Join(t.TempDir(), "handoff")
	if err := planGated(t.Context(), first, ch, w.store, io.Discard, writePlan); err != nil {
		t.Fatal(err)
	}

	if got := readFile(t, filepath.Join(first, "gate.json")); got != "[\"1\"]\n" {
		t.Fatalf("the build that planned: gate %q", got)
	}

	if got := readFile(t, filepath.Join(first, "version")); got != "full "+w.first+"\n" {
		t.Fatalf("the hand-off's version: %q", got)
	}

	// planning a commit planned before writes nothing, and says so
	again := filepath.Join(t.TempDir(), "handoff")
	if err := planGated(t.Context(), again, ch, w.store, io.Discard, func() error { return nil }); err != nil {
		t.Fatal(err)
	}

	if got := readFile(t, filepath.Join(again, "gate.json")); got != "[]\n" {
		t.Fatalf("a build of a commit planned before: gate %q", got)
	}
}

// The build that planned a commit, tried again before any suite of it began, hands its plan on again
// and plans nothing; another build of the commit, or the same once a suite began, hands nothing on.
func TestABuildTriedAgainBeforeItsSuitesBeganHandsItsPlanOnAgain(t *testing.T) {
	w := newContinuousWorld(t)
	ch := w.change(w.first)
	id := reportID(ch)

	if _, err := report.RecordRound(t.Context(), w.store, id, report.RoundPlanning, report.By{Build: "piperun/main/commit.1"}, ""); err != nil {
		t.Fatal(err)
	}

	if err := report.WritePlan(t.Context(), w.store, id, []byte(`{"head": "`+w.first+`", "suites": [{"suite": "e2e"}]}`)); err != nil {
		t.Fatal(err)
	}

	// the first attempt's failure ended the suite, long before the build was tried again
	if _, err := pastStore(t, w.store).Write(t.Context(), "end", gitstore.Update{Ref: id.EndRef("e2e"), Any: true, Files: map[string][]byte{"end.json": []byte("{}\n")}}); err != nil {
		t.Fatal(err)
	}

	if r, ok, err := newestRound(t.Context(), w.store, w.cfg, ch); err != nil || !ok || !r.ended {
		t.Fatalf("the failed attempt's round: %+v %v %v", r, ok, err)
	}

	// a build that doesn't hand the plan on again plans, and planning finds the plan there
	var planned int

	gate := func(build string) string {
		t.Helper()
		t.Setenv(envPiperunBuild, build)

		dir := filepath.Join(t.TempDir(), "handoff")
		if err := planGated(t.Context(), dir, ch, w.store, io.Discard, func() error { planned++; return nil }); err != nil {
			t.Fatal(err)
		}

		return readFile(t, filepath.Join(dir, "gate.json"))
	}

	if got := gate("piperun/main/commit.1"); got != "[\"1\"]\n" || planned != 0 {
		t.Errorf("the same build, tried again: gate %q, planned %d times", got, planned)
	}

	if got := gate("piperun/main/manual.2"); got != "[]\n" {
		t.Errorf("another build of the commit: gate %q", got)
	}

	if err := report.RecordBegan(t.Context(), w.store, id, "e2e", ""); err != nil {
		t.Fatal(err)
	}

	// a suite that began after its end runs: the round goes on
	if r, ok, err := newestRound(t.Context(), w.store, w.cfg, ch); err != nil || !ok || r.ended {
		t.Fatalf("the round of the attempt tried again: %+v %v %v", r, ok, err)
	}

	if got := gate("piperun/main/commit.1"); got != "[]\n" {
		t.Errorf("the same build once a suite began: gate %q", got)
	}
}
