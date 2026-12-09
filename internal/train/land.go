package train

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sideways-works/pipelinegen/internal/gitstore"
	"github.com/sideways-works/pipelinegen/internal/report"
)

// land pushes a green candidate as the branch's tip. It is promoted to the branch run first, so the
// branch run's build of the commit, which the push starts, finds it run; a candidate that never lands
// leaves records and statuses of a commit no branch holds, which nothing reads. The push only moves the
// branch forward, so a branch that moved since the step read it refuses it, and the next step builds
// again on the new tip.
func (t *Trainer) land(ctx context.Context, r *repo, st State) error {
	c := st.Train

	if err := r.fetch(ctx, c.Base, c.Commit); err != nil {
		return err
	}

	if !r.grows(ctx, c.Base, c.Commit) {
		return fmt.Errorf("%w: train %d: the candidate %s doesn't grow from %s", ErrCandidate, c.N, short(c.Commit), short(c.Base))
	}

	if err := t.promote(ctx, c); err != nil {
		return err
	}

	if err := t.covered(ctx, c); err != nil {
		return err
	}

	if err := r.push(ctx, c.Commit, "refs/heads/"+t.branch()); err != nil {
		if tip, terr := r.tip(ctx, t.branch()); terr == nil && tip != c.Base {
			return t.say("train %d: %s moved to %s while it landed: the next step builds again on it", c.N, t.branch(), short(tip))
		}

		return err
	}

	c.Landed = true

	st, err := writeState(ctx, t.Store, t.Run, st, fmt.Sprintf("train %d landed", c.N))
	if err != nil && !errors.Is(err, ErrMoved) {
		return err
	}

	if err := t.say("train %d landed: %s is at %s (%s)", c.N, t.branch(), short(c.Commit), numbers(c.Members)); err != nil {
		return err
	}

	if errors.Is(err, ErrMoved) {
		// the step that moved the state finishes it
		return nil
	}

	return t.finish(ctx, r, st)
}

// finish makes sure the landed candidate's run is the branch run's, closes its pull requests, removes
// their head branches and ends the train. Each part may run again: a step that stopped halfway is
// finished by the next.
func (t *Trainer) finish(ctx context.Context, r *repo, st State) error {
	c := st.Train

	if err := t.promote(ctx, c); err != nil {
		return err
	}

	for _, m := range c.Members {
		comment := fmt.Sprintf("Landed on %s as %s by train %d, tested with %s.", t.branch(), m.Commit, c.N, numbers(c.Members))
		if err := t.Host.Close(ctx, m.Change, comment); err != nil {
			if err := t.say("%s: not closed: %v", m.Change, err); err != nil {
				return err
			}

			continue
		}

		// a closed pull request's branch goes, as a merged one's would
		if m.Branch != "" && m.Branch != t.branch() {
			if err := r.remove(ctx, "refs/heads/"+m.Branch); err != nil {
				if err := t.say("%s: its branch %s stays: %v", m.Change, m.Branch, err); err != nil {
					return err
				}
			}
		}
	}

	st.Train = nil

	if _, err := writeState(ctx, t.Store, t.Run, st, fmt.Sprintf("train %d finished", c.N)); err != nil {
		return err
	}

	return errors.Join(t.removeBranch(ctx, r, c.Branch), t.say("train %d finished", c.N))
}

// promote makes the candidate's run the branch run's at the landed commit, so the branch run plans it
// no second time, when the branch run passed at the tip the candidate grew from, or still runs there:
// its plan compared from there. A train that leaves out some of the branch run's suites promotes the ones
// it ran, and the branch run plans the commit and runs the rest. Otherwise the branch run plans the commit
// itself, from where it last passed.
func (t *Trainer) promote(ctx context.Context, c *Candidate) error {
	target := t.train().Run
	change := t.Config.Runs[target].Trigger.Branch

	base, err := report.RunState(ctx, t.Store, t.Config, report.ID{Run: target, Change: change, Commit: c.Base})
	if err != nil {
		return err
	}

	to := report.ID{Run: target, Change: change, Commit: c.Commit}

	marked, err := report.ReadOpenBase(ctx, t.Store, to)
	if err != nil {
		return err
	}

	switch {
	case base == stateSuccess:
	case base == "":
		return t.say("train %d: run %s never ran at %s, so it plans %s itself", c.N, target, short(c.Base), short(c.Commit))
	case marked == c.Base && base != statePending:
		// promoted while the base still ran, which has failed since: the step that finishes the train
		// changes nothing, and the landed commit never counts as passed
		return t.say("train %d: run %s failed at %s after %s took the train's run, so %s doesn't count as passed",
			c.N, target, short(c.Base), short(c.Commit), short(c.Commit))
	case base == statePending:
		// the train compared from the base only, so the landed commit counts as passed only once the base
		// has passed too: a base that fails after sends the branch run's next plan back past both, and
		// none of its failures is left behind. Marked before the promotion, which a stop may cut short;
		// the step that finishes the train promotes again and finds it marked.
		if marked != c.Base {
			if err := report.MarkOpenBase(ctx, t.Store, to, c.Base); err != nil {
				return err
			}

			if err := t.say("train %d: run %s is still running at %s: %s takes the train's run now, and counts as passed once %s has",
				c.N, target, short(c.Base), short(c.Commit), short(c.Base)); err != nil {
				return err
			}
		}
	default:
		return t.say("train %d: run %s didn't pass at %s (%s), so it plans %s itself", c.N, target, short(c.Base), base, short(c.Commit))
	}

	n, err := report.Promote(ctx, t.Store, t.Config, c.ID(t.Run), to)
	if errors.Is(err, report.ErrNotPromoted) {
		return t.say("train %d: %v: run %s plans %s itself", c.N, err, target, short(c.Commit))
	}

	if err != nil {
		return err
	}

	suites, all := report.PromotedSuites(t.Config, t.Run, target)

	if err := t.statuses(ctx, c, target, all); err != nil {
		return err
	}

	if !all {
		return t.say("train %d: run %s at %s takes the train's %s (%d records) and runs the rest itself", c.N, target, short(c.Commit), strings.Join(suites, ", "), n)
	}

	return t.say("train %d: run %s at %s is the train's run (%d records)", c.N, target, short(c.Commit), n)
}

const (
	stateSuccess = "success"
	statePending = "pending"
)

// statuses posts the train run's statuses of the landed commit as the branch run's: the run's own only
// when the train ran all of the branch run's suites, as the branch run's other suites are still to run.
func (t *Trainer) statuses(ctx context.Context, c *Candidate, target string, all bool) error {
	from, to := report.RunContext(t.Config, t.Run), report.RunContext(t.Config, target)

	have, err := t.Host.Statuses(ctx, c.Commit)
	if err != nil {
		return err
	}

	posted := map[string]report.CommitStatus{}
	for _, s := range have {
		posted[s.Context] = s
	}

	for _, s := range have {
		rest, ok := strings.CutPrefix(s.Context, from)
		if !ok || rest != "" && !strings.HasPrefix(rest, "/") || rest == "" && !all {
			continue
		}

		s.Context = to + rest
		s.Description = report.FitDescription(fmt.Sprintf("train %d: %s", c.N, s.Description))
		s.UpdatedAt = nil

		// a step that stopped after posting some posts them again: a forge keeps every post and
		// caps how many a commit may hold per context
		if old, ok := posted[s.Context]; ok && old.State == s.State && old.Description == s.Description && old.TargetURL == s.TargetURL {
			continue
		}

		if err := t.Host.SetStatus(ctx, c.Commit, s); err != nil {
			return err
		}
	}

	return nil
}

// covered records, before the push, that the branch run's round of each commit the candidate lands
// below its tip runs nothing: the train tested them together, and the tip's run covers them. The push
// starts a build of each commit, and one of a commit below the tip would test it again on its own.
func (t *Trainer) covered(ctx context.Context, c *Candidate) error {
	target := t.train().Run
	change := t.Config.Runs[target].Trigger.Branch

	var ups []gitstore.Update

	for _, m := range c.Members {
		if m.Commit == "" || m.Commit == c.Commit {
			continue
		}

		up, err := report.SupersededUpdate(target, report.Superseded{
			Change: change, Commit: m.Commit, Tip: c.Commit, At: t.Now().UTC().Truncate(time.Second),
			Why: fmt.Sprintf("landed in train %d with %s: not run, %s's run covers it", c.N, short(c.Commit), short(c.Commit)),
		})
		if err != nil {
			return err
		}

		ups = append(ups, up)
	}

	if len(ups) == 0 {
		return nil
	}

	_, err := t.Store.Write(ctx, fmt.Sprintf("train %d: %d commits below its tip", c.N, len(ups)), ups...)

	return err
}
