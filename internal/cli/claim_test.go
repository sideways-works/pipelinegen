package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sideways-works/pipelinegen/internal/report"
	"github.com/sideways-works/pipelinegen/internal/testrepo"
)

// A second build of a suite that starts while the first still runs it, such as one a second version of
// the head's hand-off started, runs nothing and says whose the suite is; its end ends nothing of the
// first build's. Once the first's end is recorded, a later build runs.
func TestASecondBuildOfASuiteRunsNothingWhileTheFirstHoldsIt(t *testing.T) {
	secondBuildRunsNothingWhileTheFirstHoldsIt(t)
}

func TestASecondBuildOfASuiteRunsNothingWhileTheFirstHoldsItOnABranch(t *testing.T) {
	onBranch(t, secondBuildRunsNothingWhileTheFirstHoldsIt)
}

func secondBuildRunsNothingWhileTheFirstHoldsIt(t *testing.T) {
	t.Helper()

	_, _, store := runEnv(t)

	cfg := branchConfig
	if onBranchStore {
		cfg += "store: {backend: branch}\n"
	}

	r := testrepo.New(t)
	r.Write("pipelinegen.yaml", cfg)
	commit := r.Commit("config")

	t.Setenv(envRun, "main")
	t.Setenv(envChange, "main")
	t.Setenv(envCommit, commit)

	id := report.ID{Run: "main", Change: "main", Commit: commit}
	plan := `{"head": "` + commit + `", "suites": [{"suite": "e2e", "selected": [
		{"name": "e2e/a.spec.ts", "label": "@pipelinegen_deps//slices:e2e/a.spec.ts", "sources": ["e2e/a.spec.ts"]}],
		"untouched": [], "whole_suite": []}]}`

	if err := report.WritePlan(t.Context(), store, id, []byte(plan)); err != nil {
		t.Fatal(err)
	}

	tree := func(withBatches bool) (string, string) {
		t.Helper()

		work := t.TempDir()
		args := []string{"tree", "-run", "main", "-suite", "e2e", "-trigger", r.Dir, "-out", filepath.Join(work, "source"), "-gate", filepath.Join(work, "gate")}

		if withBatches {
			args = append(args, "-batches", filepath.Join(work, "batches"))
		}

		stdout, stderr, code := run(t, args...)
		if code != 0 {
			t.Fatalf("tree: %d %s", code, stderr)
		}

		return work, stdout
	}

	first, stdout := tree(true)
	if !strings.Contains(stdout, "main main: e2e began\n") || readText(t, filepath.Join(first, "gate", "gate.json")) != "[\"1\"]\n" {
		t.Fatalf("the first build:\n%s", stdout)
	}

	second, stdout := tree(true)
	if !strings.Contains(stdout, "e2e of main "+commit[:12]+" runs in another build of https://ci/jobs/e2e, which began at ") ||
		!strings.Contains(stdout, "nothing to run") || readText(t, filepath.Join(second, "gate", "gate.json")) != "[]\n" {
		t.Fatalf("the second build:\n%s", stdout)
	}

	// the second build's end ends nothing: the first's slice stays open, the suite unended
	stdout, stderr, code := run(t, "report", "suite", "--root", r.Dir, "--batches", filepath.Join(second, "batches"))
	if code != 0 || !strings.Contains(stdout+stderr, "this build ends nothing") {
		t.Fatalf("the second build's end: %d\n%s%s", code, stdout, stderr)
	}

	if _, ok, err := store.First(t.Context(), []string{id.EndRef("e2e")}); err != nil || ok {
		t.Fatalf("the second build's end ended the suite: %v %v", ok, err)
	}

	// a step with no batches directory to say so in runs, as before
	if _, stdout := tree(false); !strings.Contains(stdout, "main main: e2e began\n") {
		t.Fatalf("a build of a runner that gives no batches directory:\n%s", stdout)
	}

	// the first build's end is recorded: a rerun runs
	if _, _, code := run(t, "report", "suite", "--root", r.Dir, "--batches", filepath.Join(first, "batches")); code == 2 {
		t.Fatal("the first build's end")
	}

	if _, ok, err := store.First(t.Context(), []string{id.EndRef("e2e")}); err != nil || !ok {
		t.Fatalf("the first build's end isn't recorded: %v %v", ok, err)
	}

	again, stdout := tree(true)
	if !strings.Contains(stdout, "main main: e2e began\n") || readText(t, filepath.Join(again, "gate", "gate.json")) != "[\"1\"]\n" {
		t.Fatalf("a rerun after the suite's end:\n%s", stdout)
	}

	if _, err := os.Stat(filepath.Join(again, "batches", claimHeldFile)); err == nil {
		t.Fatal("a build that runs says another holds the suite")
	}
}

// A build that began the suite and then wrote nothing for twice the suite's time limit is gone: a later
// build runs.
func TestASilentBuildsHoldOnASuiteLapses(t *testing.T) {
	_, _, store := runEnv(t)

	r := testrepo.New(t)
	r.Write("pipelinegen.yaml", strings.Replace(branchConfig, "    parallel: 2\n", "    parallel: 2\n    minutes: 60\n", 1))
	commit := r.Commit("config")

	id := report.ID{Run: "main", Change: "main", Commit: commit}
	plan := `{"head": "` + commit + `", "suites": [{"suite": "e2e", "selected": [
		{"name": "e2e/a.spec.ts", "label": "@pipelinegen_deps//slices:e2e/a.spec.ts", "sources": ["e2e/a.spec.ts"]}],
		"untouched": [], "whole_suite": []}]}`

	if err := report.WritePlan(t.Context(), store, id, []byte(plan)); err != nil {
		t.Fatal(err)
	}

	tree := func() string {
		t.Helper()

		work := t.TempDir()

		stdout, stderr, code := run(t, "tree", "-run", "main", "-suite", "e2e", "-trigger", r.Dir, "-out", filepath.Join(work, "source"),
			"-gate", filepath.Join(work, "gate"), "-batches", filepath.Join(work, "batches"))
		if code != 0 {
			t.Fatalf("tree: %d %s", code, stderr)
		}

		return stdout
	}

	// three hours ago, and nothing since: past twice the hour's limit
	if err := report.ClaimBegan(t.Context(), pastStore(t, store), id, "e2e", "", report.Began{JobURL: "https://ci/jobs/e2e"}); err != nil {
		t.Fatal(err)
	}

	if stdout := tree(); !strings.Contains(stdout, "main main: e2e began\n") {
		t.Fatalf("a build after a silent one's hold lapsed:\n%s", stdout)
	}

	if stdout := tree(); !strings.Contains(stdout, "nothing to run") {
		t.Fatalf("a build while the one before holds the suite:\n%s", stdout)
	}
}
