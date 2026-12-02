package runs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/sideways-works/pipelinegen/internal/testrepo"
)

// remoteOf serves the repository as a remote that hands out any commit and filters, as GitHub does.
func remoteOf(t *testing.T, r *testrepo.Repo) string {
	t.Helper()

	r.Git("config", "uploadpack.allowFilter", "true")
	r.Git("config", "uploadpack.allowAnySHA1InWant", "true")

	return "file://" + r.Dir
}

func TestAStepWithNoCheckoutFetchesTheChangeItReads(t *testing.T) {
	r := testrepo.New(t)
	ctx := t.Context()
	remote := remoteOf(t, r)

	base := r.Git("rev-parse", "HEAD")

	r.Write("base.txt", "the base moved\n")
	tip := r.Commit("the base moves")

	r.Git("checkout", "-q", "-b", "change", base)
	r.Write("change.txt", "the change\n")
	head := r.Commit("the change")

	dir := filepath.Join(t.TempDir(), "change")

	if err := FetchChange(ctx, dir, remote, []string{head, tip}, []string{"pipelinegen.yaml"}, Auth{}); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(dir, "pipelinegen.yaml")); err != nil {
		t.Fatalf("the config isn't checked out: %v", err)
	}

	if _, err := os.Stat(filepath.Join(dir, "change.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a file no step reads is checked out: %v", err)
	}

	// the merge fetches the contents it needs, and makes the commit a checkout's merge makes
	want, err := Merge(ctx, r.Dir, head, tip)
	if err != nil {
		t.Fatal(err)
	}

	if got, err := Merge(ctx, dir, head, tip); err != nil || got != want {
		t.Fatalf("merge in the fetched repository: %s %v, a checkout's %s", got, err, want)
	}

	// a later step takes the repository as it is, and more of its paths
	if err := FetchChange(ctx, dir, remote, []string{head}, []string{"change.txt"}, Auth{}); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(dir, "change.txt")); err != nil {
		t.Fatalf("a path asked for later isn't checked out: %v", err)
	}

	if err := FetchChange(ctx, dir, remote, []string{tip}, nil, Auth{}); !errors.Is(err, ErrFetched) {
		t.Fatalf("the repository of another commit: %v", err)
	}

	busy := t.TempDir()
	if err := os.WriteFile(filepath.Join(busy, "x"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := FetchChange(ctx, busy, remote, []string{head}, nil, Auth{}); !errors.Is(err, ErrFetched) {
		t.Fatalf("a directory with files in it: %v", err)
	}
}
