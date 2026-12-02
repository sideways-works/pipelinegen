package train

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sideways-works/pipelinegen/internal/config"
	"github.com/sideways-works/pipelinegen/internal/forgeplugin"
	"github.com/sideways-works/pipelinegen/internal/gitstore"
	"github.com/sideways-works/pipelinegen/internal/report"
	"github.com/sideways-works/pipelinegen/internal/runs"
	"github.com/sideways-works/pipelinegen/plugin"
)

// Host is the forge the pull requests live on: it lists them, tells and takes their statuses, and
// closes the ones a train landed.
type Host interface {
	Changes(ctx context.Context, a plugin.ChangesArgs) ([]plugin.Change, error)
	Statuses(ctx context.Context, commit string) ([]report.CommitStatus, error)
	SetStatus(ctx context.Context, commit string, st report.CommitStatus) error
	Close(ctx context.Context, change, comment string) error
}

// Trainer moves one train run's train a step.
type Trainer struct {
	Config *config.Config
	Run    string
	Store  *gitstore.Store
	Host   Host
	// Remote is the code's; Read fetches from it and Land pushes to it.
	Remote     string
	Read, Land runs.Auth
	// Work is the step's scratch directory, Out where its hand-offs go: <out>/plan/<change> for a
	// candidate to plan, <out>/handoff/<change> for one planned whose suites never began.
	Work, Out  string
	Everything Everything
	Stdout     io.Writer
	Now        func() time.Time
}

// The hand-offs' directories, as a pull request run's sweep writes them.
const (
	PlanDir    = "plan"
	HandOffDir = "handoff"
)

// maxTimes is how often a candidate is handed to its run before the train gives it up.
const maxTimes = 3

func (t *Trainer) train() *config.Train { return t.Config.Runs[t.Run].Trigger.Train }

func (t *Trainer) branch() string { return t.Config.TrainBranch(t.Run) }

func (t *Trainer) say(format string, args ...any) error {
	if _, err := fmt.Fprintf(t.Stdout, "train %s: "+format+"\n", append([]any{t.Run}, args...)...); err != nil {
		return fmt.Errorf("train: %w", err)
	}

	return nil
}

// ErrCandidate is a candidate the train can't build or land: the branch or its history isn't there.
var ErrCandidate = errors.New("no candidate")

// Step moves the train one step: it lands, tries again, hands on or waits for the train in flight,
// or starts the next one.
func (t *Trainer) Step(ctx context.Context) error {
	if t.train() == nil {
		return fmt.Errorf("%w: run %s is no train", config.ErrInvalid, t.Run)
	}

	st, err := readState(ctx, t.Store, t.Run)
	if err != nil {
		return err
	}

	r := &repo{dir: filepath.Join(t.Work, "repo"), remote: t.Remote, read: t.Read, land: t.Land}
	if err := r.open(ctx); err != nil {
		return err
	}

	tip, err := r.tip(ctx, t.branch())
	if err != nil {
		return err
	}

	if tip == "" {
		return fmt.Errorf("%w: %s has no branch %s", ErrCandidate, t.Remote, t.branch())
	}

	open, err := t.open(ctx)
	if err != nil {
		return err
	}

	if st.Train != nil {
		err = t.advance(ctx, r, st, tip, open)
	} else {
		err = t.start(ctx, r, st, tip, open)
	}

	if errors.Is(err, ErrMoved) {
		return t.say("%v: this step leaves it", err)
	}

	return err
}

// open are the pull requests into the branch that carry the train's labels, by change id.
func (t *Trainer) open(ctx context.Context) (map[string]plugin.Change, error) {
	tr := t.train()

	changes, err := t.Host.Changes(ctx, plugin.ChangesArgs{Base: t.branch(), Filters: plugin.ChangesFilters{Labels: tr.Labels}})
	if err != nil {
		return nil, err
	}

	out := map[string]plugin.Change{}

	for _, c := range changes {
		if c.Base == t.branch() && !c.Draft && forgeplugin.Admit(c) && hasAll(c.Labels, tr.Labels) {
			out[c.ID] = c
		}
	}

	return out, nil
}

func hasAll(have, want []string) bool {
	for _, w := range want {
		if !slices.Contains(have, w) {
			return false
		}
	}

	return true
}

// start picks the pull requests that are ready to land, oldest first, and builds the next train.
func (t *Trainer) start(ctx context.Context, r *repo, st State, tip string, open map[string]plugin.Change) error {
	var picked []Member

	for _, c := range byNumber(open) {
		if _, left := st.Left[leftKey(c.ID, c.Head)]; left {
			continue
		}

		green, why, err := t.green(ctx, c)
		if err != nil {
			return err
		}

		if !green {
			if err := t.say("%s %s: %s", c.ID, short(c.Head), why); err != nil {
				return err
			}

			continue
		}

		picked = append(picked, member(c))
	}

	if len(picked) == 0 {
		return t.say("no pull request is ready to land")
	}

	st.Train = &Candidate{N: st.Next}
	st.Next++

	return t.rebuild(ctx, r, st, tip, picked, "a new train")
}

func byNumber(open map[string]plugin.Change) []plugin.Change {
	out := slices.Collect(maps.Values(open))
	slices.SortFunc(out, func(a, b plugin.Change) int { return a.Number - b.Number })

	return out
}

func member(c plugin.Change) Member {
	m := Member{Change: c.ID, Number: c.Number, Head: c.Head, Title: strings.TrimSpace(c.Title)}
	if c.Author != nil {
		m.Author = *c.Author
	}

	return m
}

// green tells whether the pull request passed its own run at its head, and why not.
func (t *Trainer) green(ctx context.Context, c plugin.Change) (bool, string, error) {
	if c.Title == "" || c.Author == nil || c.Author.Email == "" {
		return false, "the forge tells no title or author for it: update the forge plugin", nil
	}

	want := report.RunContext(t.Config, t.train().Green)

	statuses, err := t.Host.Statuses(ctx, c.Head)
	if err != nil {
		return false, "", err
	}

	for _, s := range statuses {
		if s.Context == want {
			if s.State == plugin.StateSuccess {
				return true, "", nil
			}

			return false, fmt.Sprintf("%s is %s at its head", want, s.State), nil
		}
	}

	return false, want + " hasn't run at its head", nil
}

// rebuild builds the train's next try of members on tip, and hands it to the run; a train none of whose
// pull requests goes in ends.
func (t *Trainer) rebuild(ctx context.Context, r *repo, st State, tip string, members []Member, why string) error {
	c := st.Train
	old := c.Branch

	b, err := r.build(ctx, tip, members, t.train().SizeOrDefault(), t.Everything)
	if err != nil {
		return err
	}

	if st.Left == nil {
		st.Left = map[string]string{}
	}

	for _, m := range members {
		if left, ok := b.left[m.Change]; ok {
			st.Left[leftKey(m.Change, m.Head)] = left

			if err := t.leave(ctx, m, left); err != nil {
				return err
			}
		}
	}

	if len(b.members) == 0 {
		st.Train = nil

		if _, err := writeState(ctx, t.Store, t.Run, st, fmt.Sprintf("train %d: nothing left to land", c.N)); err != nil {
			return err
		}

		return errors.Join(t.removeBranch(ctx, r, old), t.say("train %d: nothing left to land", c.N))
	}

	c.Try++
	c.Base, c.Commit, c.Members = tip, b.commit, b.members
	c.Branch = fmt.Sprintf("pipelinegen/train-%d-%d", c.N, c.Try)
	c.Built, c.Handed, c.Times = t.Now(), t.Now(), 1

	if err := r.push(ctx, c.Commit, "refs/heads/"+c.Branch); err != nil {
		return err
	}

	if _, err := writeState(ctx, t.Store, t.Run, st, fmt.Sprintf("train %d try %d", c.N, c.Try)); err != nil {
		return errors.Join(err, t.removeBranch(ctx, r, c.Branch))
	}

	if err := t.removeBranch(ctx, r, old); err != nil {
		return err
	}

	if err := t.handOff(c, PlanDir); err != nil {
		return err
	}

	return t.say("train %d try %d (%s): %s at %s on %s, handed to its run", c.N, c.Try, why, numbers(c.Members), short(c.Commit), short(tip))
}

func numbers(ms []Member) string {
	parts := make([]string, 0, len(ms))
	for _, m := range ms {
		parts = append(parts, "#"+strconv.Itoa(m.Number))
	}

	return strings.Join(parts, " ")
}

func (t *Trainer) removeBranch(ctx context.Context, r *repo, branch string) error {
	if branch == "" {
		return nil
	}

	if err := r.remove(ctx, "refs/heads/"+branch); err != nil {
		return t.say("the old candidate's branch %s stays: %v", branch, err)
	}

	return nil
}

// leave says on the pull request's head why no train takes it at that head.
func (t *Trainer) leave(ctx context.Context, m Member, why string) error {
	st := report.CommitStatus{State: plugin.StateFailure, Context: report.RunContext(t.Config, t.Run), Description: why}
	if err := t.Host.SetStatus(ctx, m.Head, st); err != nil {
		return err
	}

	return t.say("%s %s: left: %s", m.Change, short(m.Head), why)
}

func (t *Trainer) handOff(c *Candidate, kind string) error {
	return runs.WriteRunFile(filepath.Join(t.Out, kind, c.Change()), runs.Change{
		Run: t.Run, ID: c.Change(), Commit: c.Commit, Branch: c.Branch, Base: t.branch(), BaseCommit: c.Base,
		Remote: t.Remote, Train: c.N, Handed: t.Now().UTC().Format(time.RFC3339Nano),
	})
}

// advance moves the train in flight: it finishes a landed one, tries again without pull requests that
// moved on, lands a green one, tries a red one again with fewer, and hands on one that stalled.
func (t *Trainer) advance(ctx context.Context, r *repo, st State, tip string, open map[string]plugin.Change) error {
	c := st.Train

	if c.Landed || t.holds(ctx, r, tip, c.Commit) {
		return t.finish(ctx, r, st)
	}

	var kept []Member

	for _, m := range c.Members {
		if o, ok := open[m.Change]; ok && o.Head == m.Head {
			kept = append(kept, m)
		}
	}

	if len(kept) < len(c.Members) {
		return t.rebuild(ctx, r, st, tip, kept, "pull requests moved on, closed or lost their labels")
	}

	state, description, err := report.RunStatusOf(ctx, t.Store, t.Config, c.ID(t.Run))
	if err != nil {
		return err
	}

	switch state {
	case plugin.StateSuccess:
		if tip != c.Base {
			return t.rebuild(ctx, r, st, tip, c.Members, "the branch moved to "+short(tip))
		}

		return t.land(ctx, r, st)
	case plugin.StateFailure, plugin.StateError:
		return t.red(ctx, r, st, tip, description)
	}

	return t.waits(ctx, st, state)
}

// holds tells whether the branch's tip is the candidate or grows from it: an earlier step landed it.
func (t *Trainer) holds(ctx context.Context, r *repo, tip, commit string) bool {
	if tip == commit {
		return true
	}

	if r.fetch(ctx, tip) != nil {
		return false
	}

	return r.fetch(ctx, commit) == nil && r.grows(ctx, commit, tip)
}

// red tries a red candidate again: a lone pull request is left at its head, more go again in half.
func (t *Trainer) red(ctx context.Context, r *repo, st State, tip, description string) error {
	c := st.Train

	if len(c.Members) == 1 {
		m := c.Members[0]
		why := fmt.Sprintf("failed in train %d: %s", c.N, description)

		if st.Left == nil {
			st.Left = map[string]string{}
		}

		st.Left[leftKey(m.Change, m.Head)] = why
		st.Train = nil

		if _, err := writeState(ctx, t.Store, t.Run, st, fmt.Sprintf("train %d failed", c.N)); err != nil {
			return err
		}

		return errors.Join(t.leave(ctx, m, why), t.removeBranch(ctx, r, c.Branch))
	}

	half := c.Members[:(len(c.Members)+1)/2]

	return t.rebuild(ctx, r, st, tip, half, fmt.Sprintf("try %d failed: %s; the first %d go again", c.Try, description, len(half)))
}

// waits leaves a candidate its run is on to it, and hands one whose run never began to it again.
func (t *Trainer) waits(ctx context.Context, st State, state string) error {
	c := st.Train
	since := t.Now().Sub(c.Handed)

	began, err := t.began(ctx, c)
	if err != nil {
		return err
	}

	if began || since < t.train().Missed() {
		return t.say("train %d try %d at %s: %s, handed %s ago", c.N, c.Try, short(c.Commit), orPlanning(state, began), since.Round(time.Second))
	}

	if c.Times >= maxTimes {
		st.Train = nil

		if _, err := writeState(ctx, t.Store, t.Run, st, fmt.Sprintf("train %d given up", c.N)); err != nil {
			return err
		}

		return t.say("train %d: given up after %d hand-offs that its run never took up: see the train run's jobs", c.N, maxTimes)
	}

	kind := HandOffDir
	if state == "" {
		kind = PlanDir
	}

	c.Times++
	c.Handed = t.Now()

	if _, err := writeState(ctx, t.Store, t.Run, st, fmt.Sprintf("train %d handed on again", c.N)); err != nil {
		return err
	}

	if err := t.handOff(c, kind); err != nil {
		return err
	}

	return t.say("train %d try %d at %s: nothing began in %s: handed on again", c.N, c.Try, short(c.Commit), since.Round(time.Second))
}

func orPlanning(state string, began bool) string {
	switch {
	case began:
		return "its suites run"
	case state == "":
		return "being planned"
	}

	return "planned, its suites on their way"
}

// began tells whether a suite of the candidate's run began.
func (t *Trainer) began(ctx context.Context, c *Candidate) (bool, error) {
	refs, err := t.Store.List(ctx, c.ID(t.Run).Prefix())
	if err != nil {
		return false, err
	}

	return len(refs) > 0, nil
}
