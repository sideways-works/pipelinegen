package train

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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
	Work, Out string
	// Propose, when set, is where each candidate handed on is also proposed to piperun as a change of its
	// own, which piperun builds as a pull request's with the hand-off attached (propose.json).
	Propose    string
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

	st, err = t.letGo(ctx, st, open)

	switch {
	case err != nil:
	case st.Train != nil:
		err = t.advance(ctx, r, st, tip, open)
	default:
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

// letGo forgets the heads left or refused whose pull request closed, moved on or lost a label, and
// writes that at once: a step that waits for a train in flight writes nothing, so a label taken off and
// put back while a train runs would otherwise leave the pull request out for good.
func (t *Trainer) letGo(ctx context.Context, st State, open map[string]plugin.Change) (State, error) {
	left, titles := stillOpen(st.Left, open), stillOpen(st.Titles, open)
	if len(left) == len(st.Left) && len(titles) == len(st.Titles) {
		return st, nil
	}

	var gone []string

	for key := range st.Left {
		if _, ok := left[key]; !ok {
			gone = append(gone, key)
		}
	}

	slices.Sort(gone)

	st.Left, st.Titles = left, titles

	st, err := writeState(ctx, t.Store, t.Run, st, "let go")
	if err != nil {
		return st, err
	}

	for _, key := range gone {
		if err := t.say("%s: no longer left: closed, pushed again or without its labels", key); err != nil {
			return st, err
		}
	}

	return st, nil
}

// stillOpen keeps the heads left whose pull request is open at that head: a closed one, or one pushed
// again, is no train's to leave any more.
func stillOpen(left map[string]string, open map[string]plugin.Change) map[string]string {
	out := map[string]string{}

	for _, c := range open {
		if why, ok := left[leftKey(c.ID, c.Head)]; ok {
			out[leftKey(c.ID, c.Head)] = why
		}
	}

	return out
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

	st, titled := t.titles(st, open)
	if err := t.sayTitles(ctx, titled); err != nil {
		return err
	}

	for _, c := range byNumber(open) {
		if _, left := st.Left[leftKey(c.ID, c.Head)]; left {
			continue
		}

		if _, refused := st.Titles[leftKey(c.ID, c.Head)]; refused {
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
		if len(titled) > 0 {
			if _, err := writeState(ctx, t.Store, t.Run, st, "titles"); err != nil {
				return err
			}
		}

		return t.say("no pull request is ready to land")
	}

	st.Train = &Candidate{N: st.Next}
	st.Next++

	return t.rebuild(ctx, r, st, tip, picked, "a new train")
}

// titled is a pull request whose title the train refused at its head, or took again once renamed.
type titled struct {
	change plugin.Change
	why    string
}

// titles refuses the pull requests whose titles may not land, keeping each refused title in the state,
// and takes back those renamed since: what changed is said on their heads.
func (t *Trainer) titles(st State, open map[string]plugin.Change) (State, []titled) {
	var out []titled

	rule := t.train().Titles

	for _, c := range byNumber(open) {
		key, title := leftKey(c.ID, c.Head), strings.TrimSpace(c.Title)
		if _, left := st.Left[key]; left || title == "" {
			continue
		}

		was, refused := st.Titles[key]

		switch why := rule.Refuses(title); {
		case why != "" && (!refused || was != title):
			if st.Titles == nil {
				st.Titles = map[string]string{}
			}

			st.Titles[key] = title

			out = append(out, titled{change: c, why: why + ": rename the pull request"})
		case why == "" && refused:
			delete(st.Titles, key)

			out = append(out, titled{change: c})
		}
	}

	return st, out
}

// sayTitles says on each head whether its title keeps it from a train.
func (t *Trainer) sayTitles(ctx context.Context, ts []titled) error {
	for _, ti := range ts {
		status := report.CommitStatus{State: plugin.StateFailure, Context: report.RunContext(t.Config, t.Run), Description: ti.why}
		if ti.why == "" {
			status.State, status.Description = plugin.StatePending, "its title may land: waiting for a train"
		}

		said := status.Description
		status.Description = report.FitDescription(said)

		if err := t.Host.SetStatus(ctx, ti.change.Head, status); err != nil {
			return err
		}

		if err := t.say("%s %s: %s", ti.change.ID, short(ti.change.Head), said); err != nil {
			return err
		}
	}

	return nil
}

func byNumber(open map[string]plugin.Change) []plugin.Change {
	out := slices.Collect(maps.Values(open))
	slices.SortFunc(out, func(a, b plugin.Change) int { return a.Number - b.Number })

	return out
}

func member(c plugin.Change) Member {
	m := Member{Change: c.ID, Number: c.Number, Head: c.Head, Branch: c.HeadBranch, Title: strings.TrimSpace(c.Title)}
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

	var left []Member

	for _, m := range members {
		if why, ok := b.left[m.Change]; ok {
			st = withLeft(st, m, why)
			left = append(left, m)
		}
	}

	if len(b.members) == 0 {
		st.Train = nil

		if _, err := writeState(ctx, t.Store, t.Run, st, fmt.Sprintf("train %d: nothing left to land", c.N)); err != nil {
			return err
		}

		return errors.Join(t.leaveAll(ctx, st, left), t.removeBranch(ctx, r, old), t.say("train %d: nothing left to land", c.N))
	}

	c.Try++
	c.Base, c.Commit, c.Members = tip, b.commit, b.members
	// a name of its own: two steps that build the same try at once each push their own branch, and
	// the one whose state stands keeps it
	c.Branch = fmt.Sprintf("pipelinegen/train-%d-%d-%s", c.N, c.Try, nonce())
	c.Built, c.Handed, c.Times = t.Now(), t.Now(), 1

	if err := r.push(ctx, c.Commit, "refs/heads/"+c.Branch); err != nil {
		return err
	}

	if _, err := writeState(ctx, t.Store, t.Run, st, fmt.Sprintf("train %d try %d", c.N, c.Try)); err != nil {
		return errors.Join(err, t.removeBranch(ctx, r, c.Branch))
	}

	if err := errors.Join(t.leaveAll(ctx, st, left), t.removeBranch(ctx, r, old)); err != nil {
		return err
	}

	if err := t.handOff(c, PlanDir); err != nil {
		return err
	}

	if err := t.say("train %d try %d (%s): %s at %s on %s, handed to its run", c.N, c.Try, why, numbers(c.Members), short(c.Commit), short(tip)); err != nil {
		return err
	}

	for _, m := range b.later {
		if err := t.say("#%d %s waits for a later train: %s", m.Number, short(m.Head), b.laterWhy[m.Change]); err != nil {
			return err
		}
	}

	return nil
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

// withLeft leaves the pull request at its head: no train takes it again until it is pushed again.
func withLeft(st State, m Member, why string) State {
	if st.Left == nil {
		st.Left = map[string]string{}
	}

	st.Left[leftKey(m.Change, m.Head)] = why

	return st
}

// leaveAll says on each pull request's head why no train takes it at that head, once the state that
// leaves it is written.
func (t *Trainer) leaveAll(ctx context.Context, st State, ms []Member) error {
	for _, m := range ms {
		why := st.Left[leftKey(m.Change, m.Head)]

		status := report.CommitStatus{State: plugin.StateFailure, Context: report.RunContext(t.Config, t.Run), Description: report.FitDescription(why)}
		if err := t.Host.SetStatus(ctx, m.Head, status); err != nil {
			return err
		}

		if err := t.say("%s %s: left: %s", m.Change, short(m.Head), why); err != nil {
			return err
		}
	}

	return nil
}

// nonce is a few random hex digits.
func nonce() string {
	b := make([]byte, 3)
	_, _ = rand.Read(b) // never fails on Linux; a zero part still has the try's number

	return hex.EncodeToString(b)
}

func (t *Trainer) handOff(c *Candidate, kind string) error {
	if err := runs.WriteRunFile(filepath.Join(t.Out, kind, c.Change()), runs.Change{
		Run: t.Run, ID: c.Change(), Commit: c.Commit, Branch: c.Branch, Base: t.branch(), BaseCommit: c.Base,
		Remote: t.Remote, Train: c.N, Handed: t.Now().UTC().Format(time.RFC3339Nano),
	}); err != nil {
		return err
	}

	if t.Propose == "" {
		return nil
	}

	numbers := make([]string, 0, len(c.Members))
	for _, m := range c.Members {
		numbers = append(numbers, "#"+strconv.Itoa(m.Number))
	}

	files, err := workPath(filepath.Join(t.Out, kind, c.Change()))
	if err != nil {
		return err
	}

	return propose(t.Propose, Proposal{
		ID: c.Change(), Ref: c.Branch, Commit: c.Commit, Base: t.branch(),
		Title:  proposalTitle(fmt.Sprintf("%s: %s", strings.Replace(c.Change(), "-", " ", 1), strings.Join(numbers, " "))),
		Labels: []string{ProposalLabel}, Files: files,
	})
}

// advance moves the train in flight: it finishes a landed one, tries again without pull requests that
// moved on, lands a green one, tries a red one again with fewer, and hands on one that stalled.
func (t *Trainer) advance(ctx context.Context, r *repo, st State, tip string, open map[string]plugin.Change) error {
	c := st.Train

	if c.Landed || tip != c.Base && t.holds(ctx, r, tip, c.Commit) {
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
	case plugin.StateFailure:
		return t.red(ctx, r, st, tip, description)
	case plugin.StateError:
		// slices not run, for want of memory or a worker: the train runs them again, unless a test failed
		return t.errored(ctx, r, st, tip, description, waiting(st, open))
	}

	return t.waits(ctx, r, st, tip, state, waiting(st, open))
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

// red tries a red candidate again: a lone pull request is left at its head; of more, those its failed
// slices point at are left and the rest go again, and when the failures point at none or at all of
// them, the first half goes again.
func (t *Trainer) red(ctx context.Context, r *repo, st State, tip, description string) error {
	c := st.Train

	if len(c.Members) == 1 {
		return t.leaveTrain(ctx, r, st, fmt.Sprintf("failed in train %d: %s", c.N, description))
	}

	blamed, err := t.blamed(ctx, r, c)
	if err != nil {
		return err
	}

	if len(blamed) == 0 {
		half := c.Members[:(len(c.Members)+1)/2]

		return t.rebuild(ctx, r, st, tip, half, fmt.Sprintf("try %d failed: %s; the first %d go again", c.Try, description, len(half)))
	}

	var rest, dropped []Member

	for _, m := range c.Members {
		if slices, ok := blamed[m.Change]; ok {
			st = withLeft(st, m, fmt.Sprintf("failed in train %d: %s", c.N, strings.Join(slices, ", ")))
			dropped = append(dropped, m)
		} else {
			rest = append(rest, m)
		}
	}

	if err := t.rebuild(ctx, r, st, tip, rest, fmt.Sprintf("try %d failed in what %s changed", c.Try, blameText(blamed))); err != nil {
		return err
	}

	return t.leaveAll(ctx, st, dropped)
}

// waiting names the labelled pull requests outside the train in flight that no train left or refused:
// the next train takes those that are green once this one ends.
func waiting(st State, open map[string]plugin.Change) string {
	in := map[string]bool{}
	for _, m := range st.Train.Members {
		in[m.Change] = true
	}

	var names []string

	for _, c := range byNumber(open) {
		_, left := st.Left[leftKey(c.ID, c.Head)]
		_, refused := st.Titles[leftKey(c.ID, c.Head)]

		if !in[c.ID] && !left && !refused {
			names = append(names, "#"+strconv.Itoa(c.Number))
		}
	}

	if len(names) == 0 {
		return ""
	}

	verb := " wait"
	if len(names) == 1 {
		verb = " waits"
	}

	return "; " + strings.Join(names, " ") + verb + " for it to end"
}

// waits leaves a candidate its run is on to it, and hands one whose run never began to it again.
func (t *Trainer) waits(ctx context.Context, r *repo, st State, tip, state, waiting string) error {
	c := st.Train
	since := t.Now().Sub(c.Handed)

	began, err := t.began(ctx, c)
	if err != nil {
		return err
	}

	lost, err := t.lostAfter(ctx, c)
	if err != nil {
		return err
	}

	switch {
	case began && t.Now().Before(lost):
		return t.say("train %d try %d at %s: %s, handed %s ago%s", c.N, c.Try, short(c.Commit), orPlanning(state, began), since.Round(time.Second), waiting)
	case began:
		failed, running, err := t.failed(ctx, c)
		if err != nil {
			return err
		}

		if len(failed) > 0 {
			return t.red(ctx, r, st, tip, strings.Join(failed, ", ")+" failed; its build was lost before its suites ended")
		}

		if len(running) > 0 {
			return t.red(ctx, r, st, tip, strings.Join(running, ", ")+" lost while running; its build was gone with no result of them by the suite's time limit")
		}

		return t.again(ctx, r, st, fmt.Sprintf("its suites began and never ended in %s", since.Round(time.Second)))
	case since < t.train().Missed():
		return t.say("train %d try %d at %s: %s, handed %s ago%s", c.N, c.Try, short(c.Commit), orPlanning(state, began), since.Round(time.Second), waiting)
	}

	return t.again(ctx, r, st, fmt.Sprintf("nothing began in %s", since.Round(time.Second)))
}

// lostAfter is when a build running the candidate's suites counts as lost, its worker gone before it could
// end them. A build that beats is lost when its suite lapses (report.SuiteLapse): its heartbeat after its
// last beat or record. Of one that doesn't, a suite begun since the candidate's last hand-off is its new
// build's and counts from its start: the suite's time limit and the time a suite has to begin. One begun
// before it is a lost build's, which holds the suite until its lapse, so the build the candidate went to
// runs nothing before then and the candidate waits for it. Neither comes before the time a suite has to begin
// from the hand-off. A start the train's clock puts in the future can't be measured from, nor can a run
// without starts; then the bound runs from the hand-off.
func (t *Trainer) lostAfter(ctx context.Context, c *Candidate) (time.Time, error) {
	id := c.ID(t.Run)

	refs, err := t.Store.List(ctx, id.Prefix())
	if err != nil {
		return time.Time{}, err
	}

	var lost time.Time

	for name, ref := range refs {
		suite, ok := strings.CutPrefix(name, id.BeganRef(""))
		if !ok || ref.Time.After(t.Now()) {
			continue
		}

		if end, ended := refs[id.EndRef(suite)]; ended && !end.Time.Before(ref.Time) {
			continue
		}

		lapse := report.HeldLapse(ctx, t.Store, t.Config, refs, id, suite, t.Now())

		at := ref.Time.Add(t.train().Missed() + time.Duration(t.Config.SuiteMinutes(t.Run, suite))*time.Minute)
		if lapse.Beats || ref.Time.Before(c.Handed) {
			at = lapse.At
		}

		if at.After(lost) {
			lost = at
		}
	}

	if lost.IsZero() {
		return c.Handed.Add(t.runs()), nil
	}

	if floor := c.Handed.Add(t.train().Missed()); floor.After(lost) {
		return floor, nil
	}

	return lost, nil
}

// failed names the slices of the candidate's run that failed, and those recorded running since before
// their suite's time limit. A build lost after a slice failed, or a run that errored beside a failed
// slice, is red: run again, a pass on the second try would hide the failure. So is a build lost while a
// slice ran past the limit: no build is dealt a running slice again, and a person runs it.
func (t *Trainer) failed(ctx context.Context, c *Candidate) ([]string, []string, error) {
	id := c.ID(t.Run)

	states, err := report.SliceStates(ctx, t.Store, id)
	if err != nil {
		return nil, nil, err
	}

	refs, err := t.Store.List(ctx, id.Prefix())
	if err != nil {
		return nil, nil, err
	}

	var running []string

	for key, state := range states {
		suite, name, _ := strings.Cut(key, "/")
		limit := time.Duration(t.Config.SuiteMinutes(t.Run, suite)) * time.Minute

		if state == report.Running && !t.Now().Before(refs[id.StateRef(suite, name)].Time.Add(limit)) {
			running = append(running, suite+" "+name)
		}
	}

	slices.Sort(running)

	return report.FailedOf(states), running, nil
}

// runs is how long a candidate's run may take from its hand-off: the time its suites have to begin and the
// longest a suite of the run may run. A build that began and was lost, its worker gone before it could end
// its suites, never ends them: past this the candidate is handed on again.
func (t *Trainer) runs() time.Duration {
	longest := 0

	for _, suite := range t.Config.SuiteNames() {
		if t.Config.RunCovers(t.Run, suite) {
			longest = max(longest, t.Config.SuiteMinutes(t.Run, suite))
		}
	}

	return t.train().Missed() + time.Duration(longest)*time.Minute
}

// errored hands a candidate whose run errored to its run again, once for each error: its run reads as
// errored by its suites' ends until the build it was handed to ends them again, so while that build runs,
// or until it should have begun, the train waits for it. A run that errored beside a failed slice is red.
func (t *Trainer) errored(ctx context.Context, r *repo, st State, tip, description, waiting string) error {
	c := st.Train
	since := t.Now().Sub(c.Handed)

	failed, _, err := t.failed(ctx, c)
	if err != nil {
		return err
	}

	if len(failed) > 0 {
		return t.red(ctx, r, st, tip, description)
	}

	ended, again, err := t.ends(ctx, c)
	if err != nil {
		return err
	}

	lost, err := t.lostAfter(ctx, c)
	if err != nil {
		return err
	}

	if again && t.Now().Before(lost) {
		return t.say("train %d try %d at %s: its run errored and its suites run again, handed %s ago%s", c.N, c.Try, short(c.Commit), since.Round(time.Second), waiting)
	}

	if again {
		return t.again(ctx, r, st, fmt.Sprintf("its suites began again and never ended in %s after its run errored", since.Round(time.Second)))
	}

	if !c.Errored.IsZero() && !ended.After(c.Errored) {
		if since < t.train().Missed() {
			return t.say("train %d try %d at %s: handed on again %s ago as its run errored, its suites on their way%s", c.N, c.Try, short(c.Commit), since.Round(time.Second), waiting)
		}

		return t.again(ctx, r, st, fmt.Sprintf("nothing began in %s after its run errored", since.Round(time.Second)))
	}

	c.Errored = ended

	return t.again(ctx, r, st, "its run errored: "+description)
}

// ends is when a suite of the candidate's run last ended, and whether a suite began again after its end:
// the build the candidate was handed on to runs it.
func (t *Trainer) ends(ctx context.Context, c *Candidate) (time.Time, bool, error) {
	id := c.ID(t.Run)

	refs, err := t.Store.List(ctx, id.Prefix())
	if err != nil {
		return time.Time{}, false, err
	}

	var last time.Time

	for name, ref := range refs {
		suite, ok := strings.CutPrefix(name, id.EndRef(""))
		if !ok {
			continue
		}

		if ref.Time.After(last) {
			last = ref.Time
		}

		if began, ok := refs[id.BeganRef(suite)]; ok && began.Time.After(ref.Time) {
			return last, true, nil
		}
	}

	return last, false, nil
}

// again hands the candidate to its run again: to its planning when it has no plan, else to its suites,
// which run the slices that haven't passed. After maxTimes the train leaves its pull requests.
func (t *Trainer) again(ctx context.Context, r *repo, st State, why string) error {
	c := st.Train

	if c.Times >= maxTimes {
		return t.leaveTrain(ctx, r, st, fmt.Sprintf("train %d gave up after %d hand-offs: %s", c.N, maxTimes, why))
	}

	planned, err := t.planned(ctx, c)
	if err != nil {
		return err
	}

	kind := HandOffDir
	if !planned {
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

	return t.say("train %d try %d at %s: %s: handed on again", c.N, c.Try, short(c.Commit), why)
}

// leaveTrain ends the train, leaving each of its pull requests at its head with why.
func (t *Trainer) leaveTrain(ctx context.Context, r *repo, st State, why string) error {
	c := st.Train

	for _, m := range c.Members {
		st = withLeft(st, m, why)
	}

	st.Train = nil

	if _, err := writeState(ctx, t.Store, t.Run, st, fmt.Sprintf("train %d ended", c.N)); err != nil {
		return err
	}

	return errors.Join(t.leaveAll(ctx, st, c.Members), t.removeBranch(ctx, r, c.Branch))
}

func (t *Trainer) planned(ctx context.Context, c *Candidate) (bool, error) {
	_, ok, err := t.Store.First(ctx, []string{c.ID(t.Run).PlanRef()})

	return ok, err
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
