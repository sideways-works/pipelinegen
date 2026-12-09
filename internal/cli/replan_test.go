package cli

import (
	"strings"
	"testing"

	"github.com/sideways-works/pipelinegen/internal/gitstore"
	"github.com/sideways-works/pipelinegen/internal/report"
)

// A pull request's run whose suites ended is forgotten whole, plan and records alike, so the head can be
// planned again; one whose suite still runs is refused, naming the end command; a branch's run is no
// proposed change's.
func TestReplanForgetsAnEndedRunOfAPullRequestsHead(t *testing.T) {
	root, _, s := runEnv(t)

	head := pushHead(t, strings.TrimPrefix(s.Remote, "file://"), 9)
	id := report.ID{Run: "pr", Change: "pr-9", Commit: head, PR: 9}

	if err := report.WritePlan(t.Context(), s, id, []byte(`{"suites": [{"suite": "e2e", "selected": [], "untouched": [], "whole_suite": []}]}`)); err != nil {
		t.Fatal(err)
	}

	began := gitstore.Update{Ref: id.BeganRef("e2e"), Any: true, Files: map[string][]byte{"began.json": []byte("{}\n")}}
	if _, err := s.Write(t.Context(), "began", began); err != nil {
		t.Fatal(err)
	}

	args := []string{"replan", "-root", root, "--run", "pr", "--change", "pr-9", "--commit", head[:12]}

	if _, stderr, code := run(t, args...); code != 2 || !strings.Contains(stderr, "suite e2e began and hasn't ended") ||
		!strings.Contains(stderr, "pipelinegen end --run pr --change pr-9 --commit "+head[:12]) {
		t.Fatalf("a suite still running: %d %s", code, stderr)
	}

	ended := gitstore.Update{Ref: id.EndRef("e2e"), Any: true, Files: map[string][]byte{"end.json": []byte("{}\n")}}
	if _, err := s.Write(t.Context(), "end", ended); err != nil {
		t.Fatal(err)
	}

	// the planning build's mark of its round, a ref the store writes apart from the run's records
	started := report.RoundsPrefix("pr", "pr-9") + head[:12] + "/started"
	if _, err := s.Write(t.Context(), "round", gitstore.Update{Ref: started, Any: true, Files: map[string][]byte{"round.json": []byte("{}\n")}}); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code := run(t, args...)
	if code != 0 || !strings.Contains(stdout, "pr pr-9 "+head[:12]+": 4 records forgotten") {
		t.Fatalf("an ended run: %d %s %s", code, stdout, stderr)
	}

	if _, kept, err := s.First(t.Context(), []string{started}); err != nil || kept {
		t.Fatalf("the round's mark is left after replan: %v %v", kept, err)
	}

	left, err := s.List(t.Context(), id.Prefix())
	if err != nil || len(left) != 0 {
		t.Fatalf("records left after replan: %v %v", left, err)
	}

	if _, planned, err := s.First(t.Context(), []string{id.PlanRef()}); err != nil || planned {
		t.Fatalf("the plan is left after replan: %v %v", planned, err)
	}

	if err := report.WritePlan(t.Context(), s, id, []byte(`{"suites": []}`)); err != nil {
		t.Errorf("the head can't be planned again: %v", err)
	}

	if _, stderr, code := run(t, "replan", "-root", root, "--run", "main", "--change", "main", "--commit", head[:12]); code != 2 {
		t.Errorf("a branch's run: %d %s", code, stderr)
	}
}
