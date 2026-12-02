package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sideways-works/pipelinegen/internal/report"
	"github.com/sideways-works/pipelinegen/internal/testrepo"
)

// A branch's deal reads the checkout it runs in: no plan shuts the gate, a plan deals the batches with
// the start recorded and the config and tested commit beside them, and more batches than the runner runs fail.
func TestABranchsDealStartsTheSuiteFromItsCheckout(t *testing.T) {
	_, _, store := runEnv(t)

	r := testrepo.New(t)
	r.Write("pipelinegen.yaml", branchConfig)
	commit := r.Commit("config")

	t.Chdir(t.TempDir())
	writeFile(t, "handoff/gate.json", "[\"1\"]\n")

	deal := func(out string, more ...string) (string, string, int) {
		t.Helper()

		return run(t, append([]string{"deal", "--run", "main", "--suite", "e2e", "--trigger", r.Dir, "--out", out}, more...)...)
	}

	// a timer's run, which follows no hand-off, before the plan is written
	if stdout, stderr, code := deal("none"); code != 0 || !strings.Contains(stdout, "nothing to run for e2e") {
		t.Fatalf("a deal without a plan: %d\n%s%s", code, stdout, stderr)
	}

	for file, want := range map[string]string{"none/gate/gate.json": "[]\n", "none/batches/batches.json": "[]\n", "none/pipelinegen.yaml": branchConfig} {
		if got := readText(t, file); got != want {
			t.Errorf("%s: %q", file, got)
		}
	}

	id := report.ID{Run: "main", Change: "main", Commit: commit}
	plan := `{"head": "` + commit + `", "suites": [{"suite": "e2e", "selected": [
		{"name": "e2e/a.spec.ts", "label": "@pipelinegen_deps//slices:e2e/a.spec.ts", "sources": ["e2e/a.spec.ts"]},
		{"name": "e2e/b.spec.ts", "label": "@pipelinegen_deps//slices:e2e/b.spec.ts", "sources": ["e2e/b.spec.ts"]},
		{"name": "e2e/c.spec.ts", "label": "@pipelinegen_deps//slices:e2e/c.spec.ts", "sources": ["e2e/c.spec.ts"]}],
		"untouched": [], "whole_suite": ["reconcile"]}]}`

	if err := report.WritePlan(t.Context(), store, id, []byte(plan)); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code := deal("dealt", "--handoff", "handoff/gate.json", "--most", "2")
	if code != 0 || !strings.Contains(stdout, "e2e began") {
		t.Fatalf("the deal: %d\n%s%s", code, stdout, stderr)
	}

	var index []string
	if err := json.Unmarshal([]byte(readText(t, "dealt/batches/batches.json")), &index); err != nil || len(index) != 2 {
		t.Fatalf("batches.json: %v %v", index, err)
	}

	for file, want := range map[string]string{
		"dealt/gate/gate.json": "[\"1\"]\n", "dealt/gate/whole-reconcile.json": "[\"1\"]\n",
		"dealt/tested": commit + "\n", "dealt/pipelinegen.yaml": branchConfig,
	} {
		if got := readText(t, file); got != want {
			t.Errorf("%s: %q", file, got)
		}
	}

	for _, f := range []string{"dealt/gate/run.json", "dealt/batches/run.json", "dealt/batches/0/slices.json", "dealt/batches/1/slices.json"} {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}

	// the runner runs one batch of the suite: the second's slices would never run
	if stdout, stderr, code := deal("one", "--most", "1"); code == 0 || !strings.Contains(stderr, "more batches than the 1 its parallel runs") {
		t.Fatalf("a deal past --most: %d\n%s%s", code, stdout, stderr)
	}

	// a build that handed the commit on to no suite deals nothing, however the plan reads
	writeFile(t, "shut/gate.json", "[]\n")

	if stdout, stderr, code := deal("shut", "--handoff", "shut/gate.json"); code != 0 || !strings.Contains(stdout, "runs nothing") {
		t.Fatalf("a deal handed nothing: %d\n%s%s", code, stdout, stderr)
	}

	if got := readText(t, filepath.Join("shut", "batches", "batches.json")); got != "[]\n" {
		t.Errorf("a deal handed nothing dealt %q", got)
	}
}
