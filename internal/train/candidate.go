package train

import (
	"context"
	"errors"
	"fmt"
	"os/exec"

	"github.com/sideways-works/pipelinegen/internal/runs"
)

// mergeConflicts is git merge-tree's exit when the merge has conflicts; any other failure is git's.
const mergeConflicts = 1

// Everything says why a change from base to head runs every slice (an everything_on file), "" when it
// doesn't: such a pull request goes in a train of its own, so each round of everything is one commit's.
type Everything func(ctx context.Context, dir, base, head string) (string, error)

// built is a candidate as the repository made it, and the pull requests it left out and why.
type built struct {
	commit  string
	members []Member
	// later are left for a later train, each with why by change; left are left at their head.
	later    []Member
	laterWhy map[string]string
	left     map[string]string
}

// wait leaves ms for a later train, saying why.
func (b *built) wait(why string, ms ...Member) {
	for _, m := range ms {
		b.later = append(b.later, m)
		b.laterWhy[m.Change] = why
	}
}

// build squashes each pull request onto base in order, each its own commit with its title and its
// author, up to size of them. One that doesn't apply is left at its head; one that makes the run select
// everything goes alone: first, or in a later train.
func (r *repo) build(ctx context.Context, base string, prs []Member, size int, everything Everything) (built, error) {
	b := built{commit: base, left: map[string]string{}, laterWhy: map[string]string{}}

	heads := make([]string, 0, len(prs)+1)
	for _, m := range prs {
		heads = append(heads, m.Head)
	}

	if err := r.fetch(ctx, append([]string{base}, heads...)...); err != nil {
		return built{}, err
	}

	for i, m := range prs {
		if len(b.members) == size {
			b.wait(fmt.Sprintf("the train holds %d already, its size", size), prs[i:]...)

			return b, nil
		}

		commit, why, err := r.squash(ctx, b.commit, m)
		if err != nil {
			return built{}, err
		}

		if why != "" && b.commit != base {
			// it may only meet a pull request before it, which a red train may drop: it waits for a
			// later train unless it doesn't apply onto the branch either
			if _, alone, err := r.squash(ctx, base, m); err != nil || alone == "" {
				b.wait("it conflicts with a pull request before it in this train", m)

				if err != nil {
					return built{}, err
				}

				continue
			}
		}

		if why != "" {
			b.left[m.Change] = why

			continue
		}

		all, err := everything(ctx, r.dir, b.commit, commit)
		if err != nil {
			return built{}, err
		}

		if all != "" && len(b.members) > 0 {
			// it goes alone, in a later train, and the rest after it
			b.wait(fmt.Sprintf("it selects every slice (%s), so it goes alone", all), m)
			b.wait(fmt.Sprintf("#%d before it selects every slice and goes alone first", m.Number), prs[i+1:]...)

			return b, nil
		}

		m.Commit = commit
		b.commit = commit
		b.members = append(b.members, m)

		if all != "" {
			// alone: the rest wait for a later train
			b.wait(fmt.Sprintf("#%d selects every slice (%s) and goes alone", m.Number, all), prs[i+1:]...)

			return b, nil
		}
	}

	return b, nil
}

// squash makes the pull request's change one commit on onto: its title as the subject, with no body and
// no trailer, and its author. why says why it doesn't go in: it conflicts with what is before it, or
// changes nothing there.
func (r *repo) squash(ctx context.Context, onto string, m Member) (commit, why string, err error) { //nolint:nonamedreturns // the commit, or why not
	// a three-way merge from the merge bases git finds itself, made as the pull request's run made the
	// commit it tested; a file both sides changed is fetched then, the repository having none of the
	// files, so git asks the remote with the read token. No --merge-base: git 2.38's merge-tree, which
	// CI images carry, doesn't take it
	tree, err := r.git(ctx, runs.AuthEnv(r.read), "merge-tree", "--write-tree", onto, m.Head)

	var exit *exec.ExitError

	switch {
	case errors.As(err, &exit) && exit.ExitCode() == mergeConflicts:
		// a conflict leaves the pull request out, and the train goes on
		return "", fmt.Sprintf("its head %s doesn't apply onto %s: it conflicts there; merge the branch into it", short(m.Head), short(onto)), nil
	case err != nil:
		return "", "", fmt.Errorf("train: merging %s onto %s: %w", short(m.Head), short(onto), err)
	}

	tree = firstLine(tree)

	if before, err := r.git(ctx, nil, "rev-parse", onto+"^{tree}"); err == nil && before == tree {
		return "", "it changes nothing on " + short(onto), nil
	}

	env := append([]string{"GIT_AUTHOR_NAME=" + m.Author.Name, "GIT_AUTHOR_EMAIL=" + m.Author.Email}, identity...)

	commit, err = r.git(ctx, env, "commit-tree", tree, "-p", onto, "-m", m.Title)
	if err != nil {
		return "", "", err
	}

	return commit, "", nil
}

func firstLine(s string) string {
	for i := range len(s) {
		if s[i] == '\n' {
			return s[:i]
		}
	}

	return s
}

func short(commit string) string {
	if len(commit) > 12 {
		return commit[:12]
	}

	return commit
}
