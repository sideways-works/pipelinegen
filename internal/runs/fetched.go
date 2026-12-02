package runs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// ErrFetched is a directory FetchChange can't make its own: something else is there.
var ErrFetched = errors.New("not a repository of the change's own")

// fetchedMark is the file that marks a repository FetchChange made, holding the remote it fetches from.
const fetchedMark = "pipelinegen-fetched"

// fetched are the repositories FetchChange made in this process, by directory, with the environment
// every git command in one runs with: the read token, so a command that needs a file's contents
// fetches them, and no repository above it.
var fetched sync.Map

// envOf is the environment a git command in dir runs with, before its own.
func envOf(dir string) []string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil
	}

	if env, ok := fetched.Load(abs); ok {
		if e, ok := env.([]string); ok {
			return e
		}
	}

	return nil
}

// FetchChange makes dir a repository of the change a step with no checkout reads: the commits with their
// history and trees, fetched from remote without the files' contents, and the paths alone checked out at
// the first commit. A later git command in dir fetches the contents it needs, as a merge does. The
// repository is the tool's own, with no config but what the tool wrote, so nothing the change holds runs
// in it. A directory FetchChange made before, at the same commit, is taken as it is.
func FetchChange(ctx context.Context, dir, remote string, commits, paths []string, auth Auth) error {
	if len(commits) == 0 || commits[0] == "" {
		return fmt.Errorf("%w: no commit to fetch", ErrTrigger)
	}

	abs, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("fetch: %w", err)
	}

	env := append(tokenEnv(auth), "GIT_CEILING_DIRECTORIES="+filepath.Dir(abs))

	made, err := madeBefore(abs, remote)
	if err != nil {
		return err
	}

	fetched.Store(abs, env)

	if made {
		head, err := git(ctx, abs, "rev-parse", "HEAD")
		if err != nil || head != commits[0] {
			return fmt.Errorf("%w: %s holds %s, and the build is of %s", ErrFetched, dir, head, commits[0])
		}

		return Materialize(ctx, abs, paths)
	}

	// origin is a promisor remote, from which git fetches the contents a command needs
	settings := [][2]string{
		{"remote.origin.promisor", "1"},
		{"remote.origin.partialclonefilter", "blob:none"},
		{"extensions.partialClone", origin},
	}

	steps := [][]string{
		append([]string{"fetch", "-q", "--no-tags", "--no-write-fetch-head", "--filter=blob:none", origin}, nonEmpty(commits)...),
		{"sparse-checkout", "set", "--no-cone", "--skip-checks", "/" + fetchedMark},
		{"checkout", "-q", "--detach", commits[0]},
	}

	if err := os.MkdirAll(abs, 0o750); err != nil {
		return fmt.Errorf("fetch: %w", err)
	}

	if err := initWithOrigin(ctx, abs, remote); err != nil {
		return err
	}

	for _, kv := range settings {
		if _, err := git(ctx, abs, "config", kv[0], kv[1]); err != nil {
			return err
		}
	}

	for _, args := range steps {
		if _, err := git(ctx, abs, args...); err != nil {
			return err
		}
	}

	if err := os.WriteFile(filepath.Join(abs, ".git", fetchedMark), []byte(remote+"\n"), 0o600); err != nil {
		return fmt.Errorf("fetch: %w", err)
	}

	return Materialize(ctx, abs, paths)
}

// madeBefore tells a repository FetchChange made from remote from an empty or missing directory, and
// refuses anything else.
func madeBefore(dir, remote string) (bool, error) {
	if mark, err := os.ReadFile(filepath.Join(dir, ".git", fetchedMark)); err == nil { //nolint:gosec // the step's own directory
		if strings.TrimSpace(string(mark)) != remote {
			return false, fmt.Errorf("%w: %s fetches from another remote", ErrFetched, dir)
		}

		return true, nil
	}

	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("fetch: %w", err)
	}

	if len(entries) > 0 {
		return false, fmt.Errorf("%w: %s holds files already", ErrFetched, dir)
	}

	return false, nil
}

// Materialize checks out the paths, relative to the repository's root, in a repository FetchChange made,
// fetching their contents; a path the commit doesn't hold is left out.
func Materialize(ctx context.Context, dir string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}

	patterns := make([]string, 0, len(paths))
	for _, p := range paths {
		patterns = append(patterns, "/"+strings.TrimPrefix(filepath.ToSlash(filepath.Clean(p)), "/"))
	}

	_, err := git(ctx, dir, append([]string{"sparse-checkout", "add", "--skip-checks"}, patterns...)...)

	return err
}

func nonEmpty(s []string) []string {
	var out []string

	for _, v := range s {
		if v != "" {
			out = append(out, v)
		}
	}

	return out
}
