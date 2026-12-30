package train

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// On piperun a candidate handed on is also proposed as a change of its own, its hand-off's directory
// the files piperun attaches, relative to the step's working directory.
func TestACandidateHandedOnIsProposedToPiperun(t *testing.T) {
	w := newWorld(t)
	w.mainRan(w.tip("main"))
	w.pr(1, map[string]string{"a.txt": "a1\n"})
	w.pr(2, map[string]string{"b.txt": "b2\n"})

	work := t.TempDir()
	t.Chdir(work)

	tr := w.trainer()
	tr.Out, tr.Propose = filepath.Join(work, "out"), filepath.Join(t.TempDir(), "emit", "propose.json")

	if err := tr.Step(t.Context()); err != nil {
		t.Fatalf("step: %v\n%s", err, w.stdout.String())
	}

	c := w.state().Train

	data, err := os.ReadFile(tr.Propose)
	if err != nil {
		t.Fatal(err)
	}

	var got proposals
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}

	want := Proposal{ID: "train-1", Ref: c.Branch, Commit: c.Commit, Base: "main", Title: "train 1: #1 #2", Labels: []string{ProposalLabel}, Files: "out/plan/train-1"}
	if len(got.Proposals) != 1 || got.Proposals[0].ID != want.ID || got.Proposals[0].Ref != want.Ref || got.Proposals[0].Commit != want.Commit ||
		got.Proposals[0].Title != want.Title || got.Proposals[0].Files != want.Files || got.Proposals[0].Base != want.Base || got.Proposals[0].Labels[0] != ProposalLabel {
		t.Fatalf("proposed %+v, want %+v", got.Proposals, want)
	}

	if _, err := os.Stat(filepath.Join(work, want.Files, "run.json")); err != nil {
		t.Fatalf("the files hold no hand-off: %v", err)
	}

	// a proposal of the same train replaces the earlier one
	if err := propose(tr.Propose, Proposal{ID: "train-1", Ref: "pipelinegen/train-1-2-x", Commit: strings.Repeat("a", 40)}); err != nil {
		t.Fatal(err)
	}

	data, _ = os.ReadFile(tr.Propose) //nolint:errcheck // read just above
	if err := json.Unmarshal(data, &got); err != nil || len(got.Proposals) != 1 || got.Proposals[0].Ref != "pipelinegen/train-1-2-x" {
		t.Fatalf("after a second proposal: %+v %v", got, err)
	}
}

func TestAnOutOutsideTheWorkingDirectoryCantBeProposed(t *testing.T) {
	t.Chdir(t.TempDir())

	if _, err := workPath(filepath.Join(t.TempDir(), "out")); err == nil || !strings.Contains(err.Error(), "outside the step's working directory") {
		t.Fatalf("%v", err)
	}

	if long := proposalTitle("train 1: " + strings.Repeat("#123 ", 60)); len(long) > maxTitle || !strings.HasSuffix(long, " ...") {
		t.Fatalf("%d %q", len(long), long)
	}
}
