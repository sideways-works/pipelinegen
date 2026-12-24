package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sideways-works/pipelinegen/internal/affected"
	"github.com/sideways-works/pipelinegen/internal/bazel"
	"github.com/sideways-works/pipelinegen/internal/config"
	"github.com/sideways-works/pipelinegen/internal/gitstore"
	"github.com/sideways-works/pipelinegen/internal/gitx"
	"github.com/sideways-works/pipelinegen/internal/progress"
	"github.com/sideways-works/pipelinegen/internal/report"
	"github.com/sideways-works/pipelinegen/internal/runs"
	"github.com/sideways-works/pipelinegen/internal/train"
)

var errNotTested = errors.New("the tree it tested can't be made again")

// carriedOver compares a pull request's slices from the tree its last build tested: a slice that
// passed there, or that build carried over, and that nothing from that tree to the head reaches,
// stays passed. A train's candidate compares them from its own last try first, then from each of its
// pull requests' builds at the heads the train took, in the train's green run. Anything it can't tell
// runs, with a note for the plan's warnings. passedSinceBase found the narrowing on, off from offAt.
func carriedOver(ctx context.Context, cfg *config.Config, ch runs.Change, store *gitstore.Store, trigger, base, head, cache, bdPath string, offAt int) (*affected.Rebase, []string) {
	if ch.ID == "" {
		return nil, nil
	}

	if everything, err := affected.Everything(ctx, affected.Options{Config: cfg, Repo: gitx.Repo{Dir: trigger}, Base: base, Head: head}); err != nil || everything != "" {
		return nil, nil
	}

	progress.Stage(ctx, "the slices the pull request's last build passed")

	b, ok, err := report.LastBuild(ctx, store, ch.Run, ch.ID, ch.Commit)
	if err != nil {
		return nil, []string{fmt.Sprintf("nothing is carried over from the last build of %s: %v", ch.ID, err)}
	}

	var sources []carrySource

	if ok && len(b.Passes) > 0 {
		src, usable, note := carryFrom(ctx, cfg, store, trigger, ch.Run, head, cache, bdPath, b, "the last build of "+ch.ID)
		if !usable {
			return nil, notesOf(note)
		}

		sources = append(sources, src)
	}

	var notes []string

	if ch.Train != 0 {
		members, memberNotes := membersCarry(ctx, cfg, ch, store, trigger, head, cache, bdPath)
		sources, notes = append(sources, members...), memberNotes
	}

	if len(sources) == 0 {
		return nil, notes
	}

	since := func(suite string, sl bazel.Slice) (affected.Since, bool) {
		// what the candidate's own last try ended unpassed runs again, whatever its pull requests passed
		if b.Failed[suite+"/"+sl.Name] {
			return affected.Since{}, false
		}

		for _, src := range sources {
			if s, ok := src.since(suite, sl); ok {
				return s, true
			}
		}

		return affected.Since{}, false
	}

	return &affected.Rebase{OffAt: offAt, Since: since}, notes
}

func notesOf(note string) []string {
	if note == "" {
		return nil
	}

	return []string{note}
}

// carrySource is a build whose passed slices a plan carries over: those that nothing from the tree it
// tested to the head reaches, of the suites it stands for.
type carrySource struct {
	build report.Build
	// from is the change's commit the build tested, why the reason every slice carried from it gives.
	from, why string
	reaches   map[string]reached
	// suites, when set, are the only suites the build stands for.
	suites func(suite string) bool
}

func (c carrySource) since(suite string, sl bazel.Slice) (affected.Since, bool) {
	if c.suites != nil && !c.suites(suite) {
		return affected.Since{}, false
	}

	p, ok := c.build.Passes[suite+"/"+sl.Name]
	if !ok || !passedAs(p.Label, sl) {
		return affected.Since{}, false
	}

	r, ok := c.reaches[suite]
	if !ok || r.all || r.slices[sl.Name] {
		return affected.Since{}, false
	}

	return affected.Since{Why: c.why, Sampled: r.sampled, CarriedFrom: c.from}, true
}

// carryFrom makes b, which what names, a source for run's plan of head. False when nothing can be
// carried from it, with a note unless the change from its tree reaches every slice.
func carryFrom(ctx context.Context, cfg *config.Config, store *gitstore.Store, trigger, run, head, cache, bdPath string, b report.Build, what string) (carrySource, bool, string) {
	from := b.Merged
	if from == "" {
		from = b.Commit
	}

	tested, err := testedTree(ctx, cfg, trigger, b)
	if err != nil {
		return carrySource{}, false, fmt.Sprintf("nothing is carried over from %s, %s: %v", short12(from), what, err)
	}

	reaches, err := reachFrom(ctx, cfg, store, trigger, run, tested, head, cache, bdPath, true)
	if errors.Is(err, errReachesAll) {
		return carrySource{}, false, ""
	}

	if err != nil {
		return carrySource{}, false, fmt.Sprintf("nothing is carried over from %s, %s: what changed since could not be planned: %v", short12(from), what, err)
	}

	why := fmt.Sprintf("carried over from %s, %s, where it passed: nothing from the tree that build tested (%s) to this one reaches it",
		short12(from), what, short12(tested))

	return carrySource{build: b, from: from, why: why, reaches: reaches}, true, ""
}

// membersCarry is a source for each pull request of a train's candidate: its build in the train's green
// run at the head the train took, which passed for the train to take it. Each stands only for the
// suites the green run runs with the train run's params.
func membersCarry(ctx context.Context, cfg *config.Config, ch runs.Change, store *gitstore.Store, trigger, head, cache, bdPath string) ([]carrySource, []string) {
	tr := cfg.Runs[ch.Run].Trigger.Train
	if tr == nil || tr.Green == "" {
		return nil, nil
	}

	members, ok, err := train.Members(ctx, store, ch.Run, ch.Train, ch.Commit)
	if err != nil {
		return nil, []string{fmt.Sprintf("nothing is carried over from the pull requests of train %d: %v", ch.Train, err)}
	}

	if !ok {
		return nil, []string{fmt.Sprintf("nothing is carried over from the pull requests of train %d: the train in flight is no longer at %s", ch.Train, short12(ch.Commit))}
	}

	same := func(suite string) bool { return sameSuiteRun(cfg, ch.Run, tr.Green, suite) }

	// the candidate's own plan keeps at least half of what limits.plan leaves
	sub, cancel := ctx, func() {}
	if deadline, ok := ctx.Deadline(); ok {
		sub, cancel = context.WithTimeout(ctx, time.Until(deadline)/2)
	}

	defer cancel()

	var (
		out   []carrySource
		notes []string
		cut   int
	)

	for i, m := range members {
		if sub.Err() != nil {
			cut = len(members) - i

			break
		}

		what := fmt.Sprintf("the build of %s at its head in run %s", m.Change, tr.Green)

		b, ok, err := report.BuildAt(sub, store, tr.Green, m.Change, m.Head)
		if err != nil {
			notes = append(notes, fmt.Sprintf("nothing is carried over from %s: %v", what, err))

			continue
		}

		if !ok || len(b.Passes) == 0 {
			continue
		}

		src, usable, note := carryFrom(sub, cfg, store, trigger, ch.Run, head, cache, bdPath, b, what)
		if !usable && sub.Err() != nil {
			cut = len(members) - i

			break
		}

		notes = append(notes, notesOf(note)...)

		if usable {
			src.suites = same
			out = append(out, src)
		}
	}

	if cut > 0 && ctx.Err() == nil {
		notes = append(notes, fmt.Sprintf("nothing is carried over from the builds of %d of train %d's pull requests: the ones before took half of what limits.plan left", cut, ch.Train))
	}

	return out, notes
}

// testedTree makes again the commit the build tested, its change merged into the target's tip it
// recorded, and holds it only when it is the very commit its plan tested.
func testedTree(ctx context.Context, cfg *config.Config, trigger string, b report.Build) (string, error) {
	if b.Merged == "" || !strings.HasPrefix(b.Merged, b.Commit) || !fullCommit.MatchString(b.Merged) || !fullCommit.MatchString(b.Base) || !fullCommit.MatchString(b.Head) {
		return "", fmt.Errorf("%w: its plan doesn't record the change's commit it merged", errNotTested)
	}

	auth := readAuth(ctx, cfg, trigger)

	for _, c := range []string{b.Merged, b.Base} {
		if err := runs.FetchCommit(ctx, trigger, c, auth); err != nil {
			return "", fmt.Errorf("%w: %s can't be fetched: %w", errNotTested, short12(c), err)
		}
	}

	merged, err := runs.MergeAgain(ctx, trigger, b.Merged, b.Base)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errNotTested, err)
	}

	if merged != b.Head {
		return "", fmt.Errorf("%w: merging %s into %s gives %s, not the %s it tested", errNotTested, short12(b.Merged), short12(b.Base), short12(merged), short12(b.Head))
	}

	return merged, nil
}
