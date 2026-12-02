package cli

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sideways-works/pipelinegen/internal/runs"
)

// TestAWriteWithNoCheckoutFetchesTheChangeItWrites is piperun's pinned write: no checkout, only the
// plan another job made, and the change's commits fetched from the remote the runner names.
func TestAWriteWithNoCheckoutFetchesTheChangeItWrites(t *testing.T) {
	root, api, s := runEnv(t)
	remote := strings.TrimPrefix(s.Remote, "file://")
	work := t.TempDir()

	config, err := os.ReadFile(filepath.Join(root, "pipelinegen.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	commit := func(file string) string {
		t.Helper()
		writeFile(t, filepath.Join(work, file), file+"\n")
		git(t, work, "add", file)
		git(t, work, "commit", "-q", "-m", file)

		return revParse(t, work, "HEAD")
	}

	git(t, work, "init", "-q", "-b", "main")
	writeFile(t, filepath.Join(work, "pipelinegen.yaml"), string(config))
	git(t, work, "add", "pipelinegen.yaml")

	base := commit("base.txt")

	git(t, work, "checkout", "-q", "-b", "topic-7")

	head := commit("change.txt")

	git(t, work, "checkout", "-q", "main")

	tip := commit("moved.txt")

	git(t, work, "push", "-q", remote, "main:refs/heads/main", "topic-7:refs/pull/7/head")

	if base == tip {
		t.Fatal("the base didn't move")
	}

	merged, err := runs.Merge(t.Context(), work, head, tip)
	if err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(prAndStatuses{pulls: openPulls{openPull(7, head, time.Now(), false, "o/r")}, api: api})
	t.Cleanup(srv.Close)

	for k, v := range map[string]string{
		envAPIURL: srv.URL, "PIPERUN_CHANGE_NUMBER": "7", "PIPERUN_CHANGE_BASE": "main",
		"PIPERUN_CHANGE_HEAD_BRANCH": "topic-7", "PIPERUN_CHANGE_FORK": "false",
		envPiperunBaseAt: tip, envPiperunCommit: head,
	} {
		t.Setenv(k, v)
	}

	own := t.TempDir()
	writeFile(t, filepath.Join(own, planOutFile), fmt.Sprintf(`{"base": %q, "head": %q, "all": false, "reason": "", "suites": [{"suite": "e2e", "all": false, "reason": "", "selected": [{"label": "//e2e:a", "sources": []}], "untouched": [], "whole_suite": []}]}`, tip, merged))

	work2 := t.TempDir()
	t.Chdir(work2)

	stdout, stderr, code := run(t, "plan", "--run", "pr", "--trigger", "change", "--fetch", s.Remote,
		"--from", own, "--gate", "handoff", "--cache", filepath.Join(work2, "cache"))
	if code != 0 {
		t.Fatalf("the write: %d\n%s%s", code, stdout, stderr)
	}

	if got, err := os.ReadFile("handoff/gate.json"); err != nil || !strings.Contains(string(got), `"1"`) {
		t.Fatalf("the gate: %s %v", got, err)
	}

	ch := runs.Change{Run: "pr", ID: "pr-7", Commit: head, PR: 7, Branch: "topic-7", Base: "main"}
	if got, ok, err := readPlan(t.Context(), s, reportID(ch)); err != nil || !ok || got.Head != merged {
		t.Fatalf("the plan written: %+v %v %v", got, ok, err)
	}

	if _, err := os.Stat("change/pipelinegen.yaml"); err != nil {
		t.Fatalf("the config isn't checked out: %v", err)
	}

	if _, err := os.Stat("change/change.txt"); err == nil {
		t.Fatal("the write checked out a file it never reads")
	}

	// the same job's next step deals the suite from the same repository, and hands its end the config
	stdout, stderr, code = run(t, "deal", "--run", "pr", "--suite", "e2e", "--trigger", "change", "--fetch", s.Remote,
		"--out", "dealt/e2e", "--handoff", "handoff/gate.json", "--most", "4")
	if code != 0 {
		t.Fatalf("the deal: %d\n%s%s", code, stdout, stderr)
	}

	for _, f := range []string{"gate/gate.json", "batches/batches.json", "batches/run.json", "batches/0/slices.json", "pipelinegen.yaml"} {
		if _, err := os.Stat(filepath.Join("dealt/e2e", f)); err != nil {
			t.Errorf("the deal wrote no %s: %v", f, err)
		}
	}

	if got, err := os.ReadFile("dealt/e2e/gate/gate.json"); err != nil || !strings.Contains(string(got), `"1"`) {
		t.Fatalf("the suite's gate: %s %v", got, err)
	}

	if !strings.Contains(stdout, "e2e began") || !strings.Contains(stdout, "e2e at "+merged) {
		t.Errorf("the deal neither recorded the start nor checked the merge:\n%s", stdout)
	}

	if got, err := os.ReadFile("dealt/e2e/tested"); err != nil || strings.TrimSpace(string(got)) != merged {
		t.Fatalf("the tested commit the deal wrote: %s %v", got, err)
	}

	// a suite's job holds piperun's checkout of the head, with the base's tip beside it, and no secret
	git(t, work2, "clone", "-q", "--no-checkout", remote, "co")
	git(t, filepath.Join(work2, "co"), "checkout", "-q", "--detach", head)

	stdout, stderr, code = run(t, "tested", "--run", "pr", "--trigger", "co", "--expect", "dealt/e2e/tested")
	if code != 0 {
		t.Fatalf("tested: %d\n%s%s", code, stdout, stderr)
	}

	if got := revParse(t, filepath.Join(work2, "co"), "HEAD"); got != merged {
		t.Fatalf("the suite's checkout is at %s, not the tested %s", got, merged)
	}

	git(t, filepath.Join(work2, "co"), "checkout", "-q", "--detach", head)
	writeFile(t, "other/tested", base+"\n")

	if _, _, code := run(t, "tested", "--run", "pr", "--trigger", "co", "--expect", "other/tested"); code == 0 {
		t.Fatal("a checkout that makes another commit than the dealt one passed")
	}

	// a build that handed the commit on to no suite deals nothing
	writeFile(t, "shut/gate.json", "[]\n")

	stdout, stderr, code = run(t, "deal", "--run", "pr", "--suite", "e2e", "--trigger", "change", "--fetch", s.Remote,
		"--out", "dealt/shut", "--handoff", "shut/gate.json")
	if code != 0 || !strings.Contains(stdout, "runs nothing") {
		t.Fatalf("a deal handed nothing: %d\n%s%s", code, stdout, stderr)
	}

	if got, err := os.ReadFile("dealt/shut/batches/batches.json"); err != nil || strings.TrimSpace(string(got)) != "[]" {
		t.Fatalf("a deal handed nothing dealt: %s %v", got, err)
	}
}
