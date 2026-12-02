package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/sideways-works/pipelinegen/internal/affected"
	"github.com/sideways-works/pipelinegen/internal/config"
)

// errTooManyBatches is a suite dealt more batches than its runner runs: the slices of the others would
// never run.
var errTooManyBatches = errors.New("more batches than the runner runs")

// runDeal is a suite's start in one step, for a runner whose step runs no shell: piperun's pinned job.
// What the Concourse runner's start task does around tree and batches, it does itself: a build that
// handed the commit on to no suite deals nothing, tree's gate is written and, when it opens, the start
// recorded, the tested commit checked (no tree is checked out: the suite's own jobs hold the change)
// and the batches dealt. The config is copied beside them, for the suite's later steps that have no
// checkout either.
func runDeal(ctx context.Context, args []string, stdout io.Writer) (err error) {
	var (
		b        buildFlags
		out, hof string
		most     int
	)

	fs := flag.NewFlagSet("deal", flag.ContinueOnError)
	b.register(fs)
	pathVar(fs, &out, "out", "dealt", "where the suite's gate (gate/), batches (batches/) and config go", writes)
	pathVar(fs, &hof, "handoff", "", "the plan step's gate.json: when it doesn't hand the commit on, the suite deals nothing", readsFile)
	fs.IntVar(&most, "most", 0, "the most batches the runner runs for the suite: dealing more fails, as the others' slices would never run")

	if err := parse(ctx, fs, args); err != nil {
		return err
	}

	gate, batches := filepath.Join(out, "gate"), filepath.Join(out, "batches")

	for _, d := range []string{gate, batches} {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return fmt.Errorf("deal: %w", err)
		}
	}

	if hof != "" {
		data, err := os.ReadFile(hof) //nolint:gosec // the plan step's gate, named by the runner
		if err != nil {
			return fmt.Errorf("deal: %w", err)
		}

		if !strings.Contains(string(data), `"1"`) {
			if err := dealNothing(gate, batches); err != nil {
				return err
			}

			return say(stdout, "this build handed the commit on to no suite: %s runs nothing\n", b.suite)
		}
	}

	if err := dealSuite(ctx, b, out, stdout); err != nil {
		return err
	}

	if most > 0 {
		if _, err := os.Stat(filepath.Join(batches, strconv.Itoa(most))); err == nil {
			return fmt.Errorf("%w: pipelinegen dealt %s more batches than the %d its parallel runs: give the suite no batches or batch_minutes above its parallel", errTooManyBatches, b.suite, most)
		}
	}

	// the suite's end reports a shut gate too
	return copyConfig(b.trigger, out)
}

// dealSuite writes the suite's gate and, when it opens, records the start, checks the tested commit and
// deals the batches.
func dealSuite(ctx context.Context, b buildFlags, out string, stdout io.Writer) (err error) {
	gate, batches := filepath.Join(out, "gate"), filepath.Join(out, "batches")
	b.root = b.trigger
	b.history = true

	cfg, ch, err := b.open(ctx)
	if closed, cerr := closeEarly(gate, b.run, err, stdout); closed {
		return errors.Join(cerr, writeNoBatches(batches))
	}

	if err != nil {
		return err
	}

	s, ok := cfg.Suites[b.suite]
	if !ok {
		return fmt.Errorf("%w: no suite %q", errUsage, b.suite)
	}

	store := openStore(cfg)
	defer closeStore(store, &err)

	if ended, err := endedEarly(ctx, store, ch, b.suite, gate, stdout); ended || err != nil {
		return errors.Join(err, writeNoBatches(batches))
	}

	plan, ok, err := readPlan(ctx, store, reportID(ch))
	if err != nil {
		return err
	}

	sp, inPlan := suitePlanOf(plan, ok, b.suite)
	run := inPlan && (len(sp.Selected) > 0 || len(sp.WholeSuite) > 0)

	if err := writeGates(gate, s, sp, run); err != nil {
		return err
	}

	if !run {
		if err := writeNoBatches(batches); err != nil {
			return err
		}

		return say(stdout, "%s %s: nothing to run for %s\n", ch.Run, ch.ID, b.suite)
	}

	if err := recordBegan(ctx, store, reportID(ch), b.suite, stdout); err != nil {
		return err
	}

	head, err := testedCommit(ctx, cfg, ch, plan, b.trigger)
	if err != nil {
		return err
	}

	// the suite's jobs put their checkout at it (pipelinegen tested --expect)
	if err := os.WriteFile(filepath.Join(out, testedFile), []byte(head+"\n"), 0o600); err != nil {
		return fmt.Errorf("deal: %w", err)
	}

	if err := say(stdout, "%s %s: %s at %s\n", ch.Run, ch.ID, b.suite, head); err != nil {
		return err
	}

	defer buildMemory(cfg, ch, store, "batches", b.suite).during(ctx, os.Stderr)()

	return dealPlanned(ctx, store, ch, plan, s, b.suite, b.root, batches, stdout)
}

func dealNothing(gate, batches string) error {
	if err := writeGate(filepath.Join(gate, "gate.json"), false); err != nil {
		return err
	}

	return writeNoBatches(batches)
}

func writeNoBatches(dir string) error {
	if err := os.WriteFile(filepath.Join(dir, "batches.json"), []byte("[]\n"), 0o600); err != nil {
		return fmt.Errorf("deal: %w", err)
	}

	return nil
}

// copyConfig puts the tree's config beside what was dealt, the root of the suite's steps that have no
// checkout; a tree with no config left its gate shut and has none to copy.
func copyConfig(root, out string) error {
	data, err := os.ReadFile(filepath.Join(root, config.FileName)) //nolint:gosec // the trigger's config
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("deal: %w", err)
	}

	if err := os.WriteFile(filepath.Join(out, config.FileName), data, 0o600); err != nil { //nolint:gosec // --out, the runner's
		return fmt.Errorf("deal: %w", err)
	}

	return nil
}

// suitePlanOf is the suite's part of the plan, when there is a plan.
func suitePlanOf(plan *affected.Plan, ok bool, suite string) (affected.SuitePlan, bool) {
	if !ok {
		return affected.SuitePlan{}, false
	}

	return suitePlan(plan, suite)
}
