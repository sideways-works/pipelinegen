package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAForksChangeOnPiperunPassesUnplanned(t *testing.T) {
	root, _, states := wholeRun(t)
	before := states()["whole.reconcile"]

	t.Chdir(t.TempDir())

	if err := os.Symlink(root, "source"); err != nil {
		t.Fatal(err)
	}

	writeFile(t, "result-whole.reconcile/result.json", `{"passed": true}`)

	for k, v := range map[string]string{
		"PIPERUN_CHANGE_NUMBER": "7", "PIPERUN_CHANGE_BASE": "main", "PIPERUN_CHANGE_HEAD_BRANCH": "feature",
		"PIPERUN_CHANGE_FORK": "true", envTrigger: "source", envChange: "", envCommit: "", envPR: "",
	} {
		t.Setenv(k, v)
	}

	stdout, stderr, code := run(t, "report", "whole", "--name", "reconcile", "--result", "result-whole.reconcile", "--root", "source")
	if code != 0 || !strings.Contains(stdout, "a fork's change gets no secret, so pipelinegen can't plan it") {
		t.Fatalf("whole: %d\n%s%s", code, stdout, stderr)
	}

	if got := states()["whole.reconcile"]; got != before {
		t.Fatalf("a fork's change recorded %s over %s", got, before)
	}
}

func TestAChangeIsMergedIntoTheBaseTipItsRunnerNamedWithoutAskingTheRemote(t *testing.T) {
	root, s, trigger, ch, _ := proposedChange(t)

	abs, err := filepath.Abs(trigger)
	if err != nil {
		t.Fatal(err)
	}

	named := revParse(t, abs, ch.Commit+"^")

	// the base moves on after the runner named its tip
	git(t, abs, "commit", "-q", "--allow-empty", "-m", "the base moves on")
	git(t, abs, "push", "-q", s.Remote, "HEAD:refs/heads/main")
	git(t, abs, "checkout", "-q", ch.Commit)

	cfg := loadConfig(t, root)

	if _, base, _, err := compareWith(t.Context(), cfg, ch, s, abs); err != nil || base == named {
		t.Fatalf("without a named tip the remote's: %s, %v", base, err)
	}

	git(t, abs, "remote", "set-url", "origin", "file://"+filepath.Join(t.TempDir(), "gone"))

	ch.BaseCommit = named

	if _, base, _, err := compareWith(t.Context(), cfg, ch, s, abs); err != nil || base != named {
		t.Fatalf("the named tip %s: %s, %v", named, base, err)
	}
}

func TestAPullRequestNamedByItsVariablesIsProposed(t *testing.T) {
	for k, v := range map[string]string{
		envRun: "pr", envChange: "pr-7", envCommit: strings.Repeat("a", 40), envPR: "7",
		envRunFile: "", envTrigger: "", envAlsoTo: "",
	} {
		t.Setenv(k, v)
	}

	id, err := runIDFromEnv(t.Context(), nil)
	if err != nil || id.PR != 7 || !id.Proposed {
		t.Fatalf("a pull request's change: %+v %v", id, err)
	}

	t.Setenv(envPR, "")

	if id, err := runIDFromEnv(t.Context(), nil); err != nil || id.Proposed {
		t.Fatalf("a branch's change: %+v %v", id, err)
	}
}
