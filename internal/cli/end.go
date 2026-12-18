package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/sideways-works/pipelinegen/internal/affected"
	"github.com/sideways-works/pipelinegen/internal/config"
	"github.com/sideways-works/pipelinegen/internal/gitstore"
	"github.com/sideways-works/pipelinegen/internal/report"
	"github.com/sideways-works/pipelinegen/internal/runs"
)

// cmdEnd is the command that ends a run.
const cmdEnd = "end"

// endedFile records that a run was ended before its suites ended on their own, by hand or as its build
// was stopped: its suites' later steps run nothing, and a continuous run's next build no longer waits
// for it.
const endedFile = "ended.json"

func endedRef(id report.ID) string { return id.Prefix() + "_ended" }

func endedByHand(ctx context.Context, store *gitstore.Store, id report.ID) (bool, error) {
	_, ok, err := store.First(ctx, []string{endedRef(id)})

	return ok, err
}

// How a run's end says it came: by a person's hand, or as its build was stopped (end --trigger, a stopped
// build's own step). why is what the suites' slices without a result say, and the statuses with them.
type ending struct{ why, how string }

var (
	byHand       = ending{why: "the run was ended by hand (pipelinegen end)", how: "by hand"}
	buildStopped = ending{why: "the run's build was stopped before it ended", how: "as its build was stopped"}
)

// runEnd ends a run by hand: a round whose worker was lost, or a run nobody wants finished. With
// --trigger it is a stopped build's own step and ends the run of the build's commit, as plan named it.
// It posts no success for what didn't run, and takes and frees nothing.
func runEnd(ctx context.Context, args []string, stdout io.Writer) (err error) {
	var (
		c                   common
		run, change, commit string
		trigger, fetch      string
	)

	fs := flag.NewFlagSet(cmdEnd, flag.ContinueOnError)
	c.register(fs)
	textVar(fs, &run, "run", "", "the run, by its name in the config")
	textVar(fs, &change, "change", "", "the change (default: the run's branch, for a run of a branch)")
	textVar(fs, &commit, "commit", "", "the run's commit, in full or its first 12 characters")
	pathVar(fs, &trigger, flagTrigger, "", "a stopped build's step: end the run of the build's checkout here, named as plan named it, with this checkout's config; it ends nothing when nothing was recorded", reads)
	textVar(fs, &fetch, "fetch", "", "with -trigger, a step with no checkout: fetch piperun's $PIPERUN_COMMIT (and $PIPERUN_CHANGE_BASE_SHA) from this remote into -trigger first")

	if err := parse(ctx, fs, args); err != nil {
		return err
	}

	switch {
	case trigger != "" && (change != "" || commit != ""):
		return fmt.Errorf("%w: --trigger names the change and commit: leave out --change and --commit", errUsage)
	case trigger != "":
		return endStopped(ctx, buildFlags{common: c, run: run, trigger: trigger, fetch: fetch}, stdout)
	case fetch != "":
		return fmt.Errorf("%w: --fetch fetches into --trigger: give both", errUsage)
	}

	cfg, err := c.load()
	if err != nil {
		return err
	}

	r, ok := cfg.Runs[run]
	if !ok || commit == "" {
		return fmt.Errorf("%w: name a run of the config with --run, and its commit with --commit", errUsage)
	}

	if change == "" {
		if r.Proposed() {
			return fmt.Errorf("%w: run %s tests changes: name the change with --change", errUsage, run)
		}

		change = r.Trigger.Branch
	}

	store := openStore(cfg)
	defer closeStore(store, &err)

	id := report.ID{Run: run, Change: change, Commit: commit}

	ok, err = endRun(ctx, cfg, store, id, c.root, byHand, stdout)
	if err == nil && !ok {
		err = fmt.Errorf("%w: run %s has no plan of %s %s", errUsage, id.Run, id.Change, short12(id.Commit))
	}

	return err
}

// endStopped ends the run of a stopped build's commit: the build's own step, which piperun runs once its
// other steps ended. A build stopped before it recorded anything has nothing to end.
func endStopped(ctx context.Context, b buildFlags, stdout io.Writer) (err error) {
	b.root = b.trigger

	cfg, ch, err := b.open(ctx)
	if err != nil {
		return err
	}

	store := openStore(cfg)
	defer closeStore(store, &err)

	id := reportID(ch)

	ok, err := endRun(ctx, cfg, store, id, b.root, buildStopped, stdout)
	if err != nil || ok {
		return err
	}

	return say(stdout, "%s %s %s: the build recorded nothing: nothing to end\n", id.Run, id.Change, short12(id.Commit))
}

// endRun ends the run id, reading its commit's tree at checkout; false when the run has neither a plan
// nor a round of the commit.
func endRun(ctx context.Context, cfg *config.Config, store *gitstore.Store, id report.ID, checkout string, e ending, stdout io.Writer) (bool, error) {
	plan, ok, err := readPlan(ctx, store, id)
	if err != nil {
		return false, err
	}

	if !ok {
		return endUnplanned(ctx, store, id, e, stdout)
	}

	id.Commit = endedCommit(plan, id.Commit)

	ends, err := report.Ends(ctx, store, cfg, id)
	if err != nil {
		return true, err
	}

	if err := writeEnded(ctx, store, id, e); err != nil {
		return true, err
	}

	// Slices that passed before the end have whole recordings, so they go into the lists.
	rep := &report.Reporter{
		Config: cfg, ID: id, Store: store, GitHub: host(cfg), Warn: os.Stderr, Stopped: e.why,
		Checkout: checkout, Attach: attachRun,
	}

	for _, sp := range plan.Suites {
		if !cfg.RunCovers(id.Run, sp.Suite) {
			continue
		}

		if err := endSuite(ctx, rep, ends, sp.Suite, e, stdout); err != nil {
			return true, err
		}
	}

	return true, nil
}

// endedCommit is the full commit a run's statuses go to, which the plan names: a proposed change's own
// (merged), as its head is a merge the forge never saw; else commit as given.
func endedCommit(plan *affected.Plan, commit string) string {
	for _, full := range []string{plan.Merged, plan.Head} {
		if full != "" && strings.HasPrefix(full, commit) {
			return full
		}
	}

	return commit
}

func endSuite(ctx context.Context, rep *report.Reporter, ends map[string]time.Time, suite string, e ending, stdout io.Writer) error {
	head := fmt.Sprintf("%s %s %s: suite %s", rep.ID.Run, rep.ID.Change, short12(rep.ID.Commit), suite)

	if at, ok := ends[suite]; ok {
		when := "before"
		if !at.IsZero() {
			when = "at " + at.UTC().Format(time.RFC3339)
		}

		return say(stdout, "%s had ended %s: left as it is\n", head, when)
	}

	// An ended suite whose slices all passed passed; the rest are errored, never passed.
	if _, err := rep.Suite(ctx, suite); err != nil {
		return err
	}

	return say(stdout, "%s ended %s\n", head, e.how)
}

// endUnplanned ends a round a build recorded and never planned, so the next build no longer waits for it;
// false when there is no such round.
func endUnplanned(ctx context.Context, store *gitstore.Store, id report.ID, e ending, stdout io.Writer) (bool, error) {
	rounds, err := report.Rounds(ctx, store, id.Run, id.Change)
	if err != nil {
		return false, err
	}

	if _, ok := rounds[short12(id.Commit)]; !ok {
		return false, nil
	}

	if err := writeEnded(ctx, store, id, e); err != nil {
		return true, err
	}

	return true, say(stdout, "%s %s %s: the round ended %s before its plan\n", id.Run, id.Change, short12(id.Commit), e.how)
}

func writeEnded(ctx context.Context, store *gitstore.Store, id report.ID, e ending) error {
	data := fmt.Appendf(nil, "{\"at\": %q}\n", time.Now().UTC().Format(time.RFC3339))
	_, err := store.Write(ctx, "end "+id.Run+" "+id.Change+" "+short12(id.Commit)+" "+e.how,
		gitstore.Update{Ref: endedRef(id), Any: true, Files: map[string][]byte{endedFile: data}})

	return err
}

func endedEarly(ctx context.Context, store *gitstore.Store, ch runs.Change, suite, gate string, stdout io.Writer) (bool, error) {
	if err := runs.WriteRunFile(gate, ch); err != nil {
		return false, err
	}

	ended, err := endedByHand(ctx, store, reportID(ch))
	if err != nil || !ended {
		return false, err
	}

	if err := writeGate(gate+"/gate.json", false); err != nil {
		return true, err
	}

	return true, say(stdout, "%s %s: ended by hand: %s runs nothing\n", ch.Run, ch.ID, suite)
}
