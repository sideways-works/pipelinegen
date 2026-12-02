package train

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/sideways-works/pipelinegen/internal/runs"
	"github.com/sideways-works/pipelinegen/internal/secret"
)

var errGit = errors.New("git")

const (
	origin    = "origin"
	gitConfig = "config"
)

// repo is the train's own repository of the branch and the pull requests' heads: made by the step,
// with no config, hooks or attributes of anyone else's, so no code of a pull request runs in it.
type repo struct {
	dir    string
	remote string
	// read and land authenticate fetches and pushes.
	read, land runs.Auth
}

// identity is who makes a candidate's commits; each commit's author is its pull request's.
var identity = []string{
	"GIT_COMMITTER_NAME=pipelinegen", "GIT_COMMITTER_EMAIL=pipelinegen@invalid",
}

func (r *repo) git(ctx context.Context, env []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...) //nolint:gosec // git with the train's own arguments
	cmd.Dir = r.dir
	cmd.Env = secret.GitEnv(append([]string{"GIT_CEILING_DIRECTORIES=" + r.dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_ATTR_NOSYSTEM=1"}, env...)...)

	var out, stderr bytes.Buffer

	cmd.Stdout, cmd.Stderr = &out, &stderr

	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%w %s: %w: %s", errGit, args[0], err, secret.Redact(strings.TrimSpace(stderr.String())))
	}

	return strings.TrimSpace(out.String()), nil
}

// open makes the step's repository: empty, with the code's remote as origin.
func (r *repo) open(ctx context.Context) error {
	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		return fmt.Errorf("train: %w", err)
	}

	// origin is a promisor remote: a fetch brings commits and trees, and git fetches the few files a
	// merge needs when it needs them
	for _, args := range [][]string{
		{"init", "-q"},
		{"remote", "add", origin, r.remote},
		{gitConfig, "core.hooksPath", "/dev/null"},
		{gitConfig, "remote.origin.promisor", "true"},
		{gitConfig, "remote.origin.partialclonefilter", "blob:none"},
		{gitConfig, "extensions.partialClone", origin},
	} {
		if _, err := r.git(ctx, nil, args...); err != nil {
			return err
		}
	}

	return nil
}

// tip is the branch's tip on the remote, "" when it has none.
func (r *repo) tip(ctx context.Context, branch string) (string, error) {
	out, err := r.git(ctx, runs.AuthEnv(r.read), "ls-remote", "--", origin, "refs/heads/"+branch)
	if err != nil {
		return "", err
	}

	for line := range strings.Lines(out) {
		if sha, ref, ok := strings.Cut(strings.TrimSpace(line), "\t"); ok && ref == "refs/heads/"+branch {
			return sha, nil
		}
	}

	return "", nil
}

func (r *repo) fetch(ctx context.Context, commits ...string) error {
	_, err := r.git(ctx, runs.AuthEnv(r.read), append([]string{"fetch", "-q", "--no-tags", "--no-write-fetch-head", "--filter=blob:none", origin}, commits...)...)

	return err
}

// push sets ref on the remote to commit, only where that moves it forward or makes it.
func (r *repo) push(ctx context.Context, commit, ref string) error {
	_, err := r.git(ctx, runs.AuthEnv(r.land), "push", "-q", origin, commit+":"+ref)

	return err
}

func (r *repo) remove(ctx context.Context, ref string) error {
	_, err := r.git(ctx, runs.AuthEnv(r.land), "push", "-q", origin, ":"+ref)

	return err
}

// grows tells whether commit grows from base: base is commit or one of its ancestors.
func (r *repo) grows(ctx context.Context, base, commit string) bool {
	_, err := r.git(ctx, nil, "merge-base", "--is-ancestor", base, commit)

	return err == nil
}
