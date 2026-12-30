package runs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sideways-works/pipelinegen/internal/config"
)

const handOffCommit = "0123456789abcdef0123456789abcdef01234567"

func changesRun(forges ...config.Forge) *config.Config {
	return &config.Config{
		Forges: forges,
		Runs:   map[string]config.Run{"review": {Trigger: config.Trigger{PullRequests: &config.PullRequests{Base: "main"}}}},
	}
}

func TestAChangeFromAForgeComesAsAHandOff(t *testing.T) {
	cfg := changesRun(config.Forge{Name: "git", Plugin: config.ForgeGit})
	want := Change{Run: "review", ID: "git/branch-review%2Fcart", Commit: handOffCommit, Branch: "review/cart", Base: "main"}

	dir := t.TempDir()
	if err := WriteRunFile(dir, want); err != nil {
		t.Fatal(err)
	}

	if got, err := FromTrigger(t.Context(), cfg, "review", dir); err != nil || got != want {
		t.Fatalf("%+v %v", got, err)
	}

	other := t.TempDir()
	if err := WriteRunFile(other, Change{Run: "nightly", ID: "main", Commit: handOffCommit}); err != nil {
		t.Fatal(err)
	}

	if _, err := FromTrigger(t.Context(), cfg, "review", other); err == nil || !strings.Contains(err.Error(), `is for run "nightly", not "review"`) {
		t.Errorf("another run's: %v", err)
	}

	if err := (Head{PR: 7, Commit: handOffCommit, Branch: "b"}).Files(dir); err != nil {
		t.Fatal(err)
	}

	if _, err := FromTrigger(t.Context(), cfg, "review", dir); !errors.Is(err, ErrMoved) {
		t.Errorf("both: %v", err)
	}

	if _, err := FromTrigger(t.Context(), cfg, "review", t.TempDir()); err == nil {
		t.Error("no run.json read as something")
	}
}

func TestARepositorysOwnRunJSONIsNoHandOff(t *testing.T) {
	dir := t.TempDir()

	if err := (Head{PR: 7, Commit: handOffCommit, Branch: "feature"}).Files(dir); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, RunFile), []byte(`{"run": "review", "change": "x", "commit": "y"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := FromTrigger(t.Context(), changesRun(), "review", dir)
	if err != nil || got != (Change{Run: "review", ID: "pr-7", Commit: handOffCommit, PR: 7, Branch: "feature", Base: "main"}) {
		t.Fatalf("%+v %v", got, err)
	}
}

// piperun builds a train's candidate as a proposed change whose hand-off a trusted step attached: its
// change variables are set, and the hand-off still names the change, at the commit the build tests.
func TestATrainsCandidateProposedToPiperunComesAsItsHandOff(t *testing.T) {
	cfg := &config.Config{Runs: map[string]config.Run{"train": {Trigger: config.Trigger{Train: &config.Train{Run: "main", Labels: []string{"train"}, Green: "pr"}}}}}
	want := Change{Run: "train", ID: "train-3", Commit: handOffCommit, Branch: "pipelinegen/train-3-1-ab12cd", Base: "main"}

	dir := t.TempDir()
	if err := WriteRunFile(dir, want); err != nil {
		t.Fatal(err)
	}

	t.Setenv(envChangeNumber, "train/train/train-3")
	t.Setenv(envChangeHead, want.Branch)
	t.Setenv(envCommit, handOffCommit)

	if got, err := FromTrigger(t.Context(), cfg, "train", dir); err != nil || got != want {
		t.Fatalf("%+v %v", got, err)
	}

	t.Setenv(envCommit, strings.Repeat("f", 40))

	if _, err := FromTrigger(t.Context(), cfg, "train", dir); !errors.Is(err, ErrTrigger) || !strings.Contains(err.Error(), "the build tests "+strings.Repeat("f", 40)) {
		t.Fatalf("another commit's build: %v", err)
	}

	// a pull request's run takes no hand-off, whatever piperun proposed
	t.Setenv(envCommit, handOffCommit)

	if _, err := FromTrigger(t.Context(), changesRun(), "review", dir); !errors.Is(err, ErrMoved) {
		t.Fatalf("a pull request's run: %v", err)
	}
}
