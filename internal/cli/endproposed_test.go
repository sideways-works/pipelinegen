package cli

import (
	"strings"
	"testing"

	"github.com/sideways-works/pipelinegen/internal/gitstore"
	"github.com/sideways-works/pipelinegen/internal/report"
)

// Ending a pull request's run by hand posts its statuses to the change's own commit, never to the merge
// its plan tested, which GitHub never saw.
func TestEndingAPullRequestsRunPostsToItsOwnCommit(t *testing.T) {
	root, api, s := runEnv(t)

	head := pushHead(t, strings.TrimPrefix(s.Remote, "file://"), 9)
	merge := strings.Repeat("e", 40)
	id := report.ID{Run: "pr", Change: "pr-9", Commit: head, PR: 9}

	plan := `{"head": "` + merge + `", "merged": "` + head + `", "suites": [{"suite": "e2e", "selected": [], "untouched": [], "whole_suite": []}]}`
	if err := report.WritePlan(t.Context(), s, id, []byte(plan)); err != nil {
		t.Fatal(err)
	}

	began := gitstore.Update{Ref: id.BeganRef("e2e"), Any: true, Files: map[string][]byte{"began.json": []byte("{}\n")}}
	if _, err := s.Write(t.Context(), "began", began); err != nil {
		t.Fatal(err)
	}

	if stdout, stderr, code := run(t, "end", "-root", root, "--run", "pr", "--change", "pr-9", "--commit", head[:12]); code != 0 {
		t.Fatalf("end: %d %s %s", code, stdout, stderr)
	}

	if !api.shas[head] || api.shas[merge] || len(api.shas) != 1 {
		t.Fatalf("statuses went to %v, not only to %s", api.shas, head)
	}
}
