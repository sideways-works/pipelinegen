package cli

import (
	"os"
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
