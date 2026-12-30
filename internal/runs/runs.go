// Package runs knows what a build of the generated pipeline is about.
package runs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/sideways-works/pipelinegen/internal/config"
	"github.com/sideways-works/pipelinegen/internal/progress"
	"github.com/sideways-works/pipelinegen/internal/secret"
)

// Change is what a build tests.
type Change struct {
	Run    string `json:"run"`
	ID     string `json:"change"`
	Commit string `json:"commit"`
	PR     int    `json:"pr"`
	Branch string `json:"branch"`
	Base   string `json:"base,omitempty"`
	// BaseCommit is the base's tip the change is built against, where the runner names it and
	// puts it in the checkout: a proposed build then needs no token to learn it.
	BaseCommit string `json:"base_commit,omitempty"`
	Forge      string `json:"forge,omitempty"`
	// Remote is the code's remote the change is fetched from, written by
	// the trusted sweep: never read from the change's own tree.
	Remote string `json:"remote,omitempty"`
	// Doubt says why a branch's commit isn't trusted as the branch's: it
	// is no longer on it, or the checkout can't tell.
	Doubt string `json:"doubt,omitempty"`
	// Handed is when the sweep handed the change on, with a random part: read by nothing, it makes
	// a head handed on again a new resource version, which the CI system would otherwise fold.
	Handed string `json:"handed,omitempty"`
	// Train is the number of the train whose candidate the change is: pull requests merged onto the
	// base's tip, not yet on it.
	Train int `json:"train,omitempty"`
}

// Proposed tells whether the change's code is not yet trusted: a pull request, a forge's change,
// a train's candidate or a doubted commit. Such a change never writes what a trusted plan reads.
func (c Change) Proposed() bool { return c.PR != 0 || c.Forge != "" || c.Train != 0 || c.Doubt != "" }

// HandedOn tells a change a sweep hands on by its branch on the code's remote, as a run.json: a forge's
// change or a train's candidate. Its steps check it out from there, and it plans in two steps.
func (c Change) HandedOn() bool { return c.Forge != "" || c.Train != 0 }

var ErrTrigger = errors.New("trigger")

// ErrMoved is a trigger the config reads as something it isn't: a proposed change whose config says
// its run is a branch's, or the reverse.
var ErrMoved = errors.New("a change may not move where its run reads or writes")

const (
	formCheckout    = "a branch's checkout"
	formPullRequest = "a pull request's"
	formHandOff     = "a forge's hand-off"
)

// What piperun tells a step of the proposed change its build tests. piperun sets them after the
// step's own environment, so a change's config can neither set nor clear them.
const (
	envChangeNumber = "PIPERUN_CHANGE_NUMBER"
	envChangeBase   = "PIPERUN_CHANGE_BASE"
	envChangeBaseAt = "PIPERUN_CHANGE_BASE_SHA"
	envChangeHead   = "PIPERUN_CHANGE_HEAD_BRANCH"
	envChangeFork   = "PIPERUN_CHANGE_FORK"
	envCommit       = "PIPERUN_COMMIT"
)

// ErrFork is a fork's change: its build holds no secret, so nothing can read the lists to plan it.
var ErrFork = errors.New("a fork's change gets no secret, so pipelinegen can't plan it")

// triggerForm is what a trigger is. A hand-off is told first: a train's candidate that a trusted step
// proposed to piperun comes as its hand-off, in a build that is a proposed change's in every other respect.
func triggerForm(dir string) string {
	_, runFile := os.Stat(filepath.Join(dir, RunFile))
	if _, git := os.Stat(filepath.Join(dir, ".git")); runFile == nil && git != nil {
		return formHandOff
	}

	if os.Getenv(envChangeNumber) != "" {
		return formPullRequest
	}

	if _, err := os.Stat(filepath.Join(dir, ".git", "resource", "version.json")); err == nil {
		return formPullRequest
	}

	return formCheckout
}

// FromTrigger reads what a build's trigger stands for: a pull request's head, a forge's hand-off
// or a branch's checkout. Its form decides, never the config, which may be the proposed change's own.
func FromTrigger(ctx context.Context, cfg *config.Config, run, dir string) (Change, error) {
	r, ok := cfg.Runs[run]
	if !ok {
		return Change{}, fmt.Errorf("%w: no run %q in the config", ErrTrigger, run)
	}

	pr := r.Trigger.PullRequests
	form := triggerForm(dir)

	want := formCheckout

	switch {
	case r.Trigger.Train != nil, pr != nil && cfg.ChangesFromForge():
		// a train's candidate comes from the train's step, as a forge's change from the sweep
		want = formHandOff
	case pr != nil:
		want = formPullRequest
	}

	if form != want {
		return Change{}, fmt.Errorf("%w: the trigger is %s, and run %s of this config takes %s", ErrMoved, form, run, takes(want))
	}

	switch form {
	case formHandOff:
		return fromHandOff(run, dir)
	case formPullRequest:
		if os.Getenv(envChangeNumber) != "" {
			return fromChangeEnv(ctx, run, pr.Base, dir)
		}

		return fromPullRequest(run, pr.Base, dir)
	}

	commit, err := git(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return Change{}, fmt.Errorf("%w: %w", ErrTrigger, err)
	}

	commit = strings.TrimSpace(commit)

	return Change{
		Run: run, ID: r.Trigger.Branch, Commit: commit, Branch: r.Trigger.Branch,
		Doubt: onBranch(ctx, dir, r.Trigger.Branch, commit),
	}, nil
}

func takes(form string) string {
	switch form {
	case formPullRequest:
		return "pull requests"
	case formHandOff:
		return "a forge's changes"
	}

	return "a branch's commits"
}

// onBranch says why a branch's checkout of commit can't be trusted as the branch's ("" when it can):
// the commit left the branch, or the checkout can't tell; such a run is planned as proposed.
func onBranch(ctx context.Context, dir, branch, commit string) string {
	if checkBranch(ctx, branch) != nil {
		return fmt.Sprintf("can't tell whether this commit is on %q", branch)
	}

	for _, ref := range []string{"refs/heads/" + branch, "refs/remotes/origin/" + branch} {
		if _, err := git(ctx, dir, "rev-parse", "--verify", "-q", "--end-of-options", ref+"^{commit}"); err != nil {
			continue
		}

		if _, err := git(ctx, dir, "merge-base", "--is-ancestor", commit, ref); err != nil {
			if shallow, _ := git(ctx, dir, "rev-parse", "--is-shallow-repository"); strings.TrimSpace(shallow) == "true" { //nolint:errcheck // unknown is not shallow
				return "can't tell whether this commit is on " + branch + ": the trigger's checkout is too shallow to relate them"
			}

			return "this commit is no longer on " + branch
		}

		return ""
	}

	return "can't tell whether this commit is on " + branch + ": the trigger's checkout holds no " + branch
}

func fromHandOff(run, dir string) (Change, error) {
	p := filepath.Join(dir, RunFile)

	ch, err := ReadRunFile(p)
	if err != nil {
		return Change{}, fmt.Errorf("%w: %w", ErrTrigger, err)
	}

	if ch.Run != run {
		return Change{}, fmt.Errorf("%w: %s is for run %q, not %q", ErrTrigger, p, ch.Run, run)
	}

	// a build that tests another commit than the hand-off names would plan one and run the other
	if at := os.Getenv(envCommit); at != "" && at != ch.Commit {
		return Change{}, fmt.Errorf("%w: %s names commit %s, and the build tests %s", ErrTrigger, p, ch.Commit, at)
	}

	return ch, nil
}

// fromPullRequest reads the files the pull request resource leaves in
// .git/resource: version.json ({"pr", "commit"}) and head_name.
func fromPullRequest(run, base, dir string) (Change, error) {
	res := filepath.Join(dir, ".git", "resource")

	data, err := os.ReadFile(filepath.Join(res, "version.json")) //nolint:gosec // the trigger's own files
	if err != nil {
		return Change{}, fmt.Errorf("%w: %w", ErrTrigger, err)
	}

	var v struct {
		PR     string `json:"pr"`
		Commit string `json:"commit"`
	}

	if err := json.Unmarshal(data, &v); err != nil {
		return Change{}, fmt.Errorf("%w: version.json: %w", ErrTrigger, err)
	}

	n, err := strconv.Atoi(v.PR)
	if err != nil || n <= 0 || v.Commit == "" {
		return Change{}, fmt.Errorf("%w: version.json holds no pull request and commit", ErrTrigger)
	}

	head, err := os.ReadFile(filepath.Join(res, "head_name")) //nolint:gosec // the trigger's own files
	if err != nil {
		return Change{}, fmt.Errorf("%w: %w", ErrTrigger, err)
	}

	return Change{
		Run: run, ID: "pr-" + v.PR, Commit: v.Commit, PR: n,
		Branch: strings.TrimSpace(string(head)), Base: base,
	}, nil
}

// fromChangeEnv reads a proposed change from what piperun tells its build's steps; the checkout
// is the change's head.
func fromChangeEnv(ctx context.Context, run, base, dir string) (Change, error) {
	if os.Getenv(envChangeFork) == "true" {
		return Change{}, ErrFork
	}

	n, err := strconv.Atoi(os.Getenv(envChangeNumber))
	if err != nil || n <= 0 {
		return Change{}, fmt.Errorf("%w: %s holds no change number", ErrTrigger, envChangeNumber)
	}

	if got := os.Getenv(envChangeBase); got != base {
		return Change{}, fmt.Errorf("%w: the change is against %q, and run %s takes changes against %q", ErrMoved, got, run, base)
	}

	commit, err := changeHead(ctx, dir)
	if err != nil {
		return Change{}, err
	}

	return Change{
		Run: run, ID: "pr-" + strconv.Itoa(n), Commit: commit, PR: n,
		Branch: os.Getenv(envChangeHead), Base: base, BaseCommit: os.Getenv(envChangeBaseAt),
	}, nil
}

// changeHead is the head commit piperun builds. A step with no checkout has it from piperun alone; a
// checkout must stand at it, so a step never reports on a commit other than the one it read.
func changeHead(ctx context.Context, dir string) (string, error) {
	named := os.Getenv(envCommit)

	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		if named == "" {
			return "", fmt.Errorf("%w: no checkout in %s, and %s names no commit", ErrTrigger, dir, envCommit)
		}

		return named, nil
	}

	out, err := git(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrTrigger, err)
	}

	head := strings.TrimSpace(out)
	if named != "" && named != head {
		return "", fmt.Errorf("%w: the checkout is at %s, and the build is of %s", ErrTrigger, head, named)
	}

	return head, nil
}

// RunFile is the name of the file that tells the steps after the tree step
// which run and change the build is about.
const RunFile = "run.json"

func WriteRunFile(dir string, ch Change) error {
	data, err := json.MarshalIndent(ch, "", "  ")
	if err != nil {
		return fmt.Errorf("run file: %w", err)
	}

	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("run file: %w", err)
	}

	if err := os.WriteFile(filepath.Join(dir, RunFile), append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("run file: %w", err)
	}

	return nil
}

func ReadRunFile(path string) (Change, error) {
	data, err := os.ReadFile(path) //nolint:gosec // a file the pipeline's own steps wrote
	if err != nil {
		return Change{}, fmt.Errorf("run file: %w", err)
	}

	var ch Change
	if err := json.Unmarshal(data, &ch); err != nil {
		return Change{}, fmt.Errorf("run file %s: %w", path, err)
	}

	if ch.Run == "" || ch.ID == "" || ch.Commit == "" {
		return Change{}, fmt.Errorf("%w: %s: no run, change or commit", errRunFile, path)
	}

	return ch, nil
}

var (
	errGit     = errors.New("git")
	errRunFile = errors.New("run file")
)

func gitEnv(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	defer progress.Git(ctx, args)()

	cmd := exec.CommandContext(ctx, "git", args...) //nolint:gosec // git with pipelinegen's own arguments
	cmd.Dir = dir

	// a repository FetchChange made carries its own environment; the command's comes after it
	cmd.Env = secret.GitEnv(append(envOf(dir), env...)...)

	var stdout, stderr bytes.Buffer

	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%w %s: %w: %s", errGit, strings.Join(args, " "), err, secret.Redact(strings.TrimSpace(stderr.String())))
	}

	return strings.TrimSpace(stdout.String()), nil
}

// origin is the remote a repository of the tool's own fetches from.
const origin = "origin"

// initWithOrigin makes dir an empty repository that fetches from remote as origin.
func initWithOrigin(ctx context.Context, dir, remote string) error {
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", origin, remote}} {
		if _, err := git(ctx, dir, args...); err != nil {
			return err
		}
	}

	return nil
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	return gitEnv(ctx, dir, nil, args...)
}
