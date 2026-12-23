package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/sideways-works/pipelinegen/internal/config"
	"github.com/sideways-works/pipelinegen/internal/gitstore"
	"github.com/sideways-works/pipelinegen/internal/report"
)

// A suite build's beat runs beside its work and writes the suite's beat every few minutes, so a build that
// is gone, its worker lost with the steps that would have ended the suite, counts as lost within the suite's
// heartbeat_minutes instead of twice its time limit. It can't run until the suite's end, which the build
// records after its work: it ends once every slice and whole-suite check of the suite has a result, or the
// suite ended, or at the suite's time limit, which bounds a beat whose own worker outlives a batch's.

// beatEvery is what the beat waits between beats, beatLook between its looks at whether the work is done:
// the build's end waits for the beat, so it looks more often than it beats. beatMinute is what it counts
// the suite's limit in.
var (
	beatEvery  = config.BeatEveryMinutes * time.Minute
	beatLook   = 20 * time.Second
	beatMinute = time.Minute
)

func runBeat(ctx context.Context, args []string, stdout io.Writer) (err error) {
	var b buildFlags

	fs := flag.NewFlagSet("beat", flag.ContinueOnError)
	b.register(fs)

	if err := parse(ctx, fs, args); err != nil {
		return err
	}

	cfg, ch, err := b.open(ctx)
	if err != nil {
		return err
	}

	if _, ok := cfg.Suites[b.suite]; !ok {
		return fmt.Errorf("%w: no suite %q", errUsage, b.suite)
	}

	store := openStore(cfg)
	defer closeStore(store, &err)

	return beat(ctx, cfg, store, reportID(ch), b.suite, os.Getenv(envJobURL), stdout)
}

// beat writes the beat of suite until the suite's work is done, or its time limit has passed. A beat
// that can't be read or written is said and the beat goes on: it never fails the build.
func beat(ctx context.Context, cfg *config.Config, store *gitstore.Store, id report.ID, suite, build string, stdout io.Writer) error {
	head := fmt.Sprintf("%s %s: %s", id.Run, id.Change, suite)
	deadline := time.Now().Add(time.Duration(cfg.SuiteMinutes(id.Run, suite)) * beatMinute)

	var beat time.Time

	for {
		done, err := workDone(ctx, store, id, suite)
		if err != nil {
			warnf(os.Stderr, "pipelinegen beat: %s: whether its work is done isn't read, so it beats on: %v\n", head, err)
		}

		if done {
			return say(stdout, "%s: every slice has a result or the suite ended: the beat ends\n", head)
		}

		if time.Since(beat) >= beatEvery {
			if err := report.WriteBeat(ctx, store, id, suite, build); err != nil {
				warnf(os.Stderr, "pipelinegen beat: %s: the beat isn't written: %v\n", head, err)
			}

			beat = time.Now()
		}

		wait := min(beatLook, time.Until(deadline))
		if wait <= 0 {
			return say(stdout, "%s: the suite's time limit passed: the beat ends\n", head)
		}

		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
}

// workDone tells whether this build's work on suite is done: the suite ended after its start, or every
// whole-suite check and every slice it was dealt has a result since then. A slice that had passed before
// was dealt to no build; one that failed before runs again.
func workDone(ctx context.Context, store *gitstore.Store, id report.ID, suite string) (bool, error) {
	refs, err := store.List(ctx, id.Prefix())
	if err != nil {
		return false, err
	}

	began := refs[id.BeganRef(suite)].Time
	if end, ok := refs[id.EndRef(suite)]; ok && !end.Time.Before(began) {
		return true, nil
	}

	plan, ok, err := readPlan(ctx, store, id)
	if err != nil || !ok {
		return false, err
	}

	sp, _ := suitePlan(plan, suite)

	whole := map[string]bool{}
	for _, w := range sp.WholeSuite {
		whole[report.WholeName(w)] = true
	}

	states, err := report.States(ctx, store, id, suite)
	if err != nil {
		return false, err
	}

	for name, s := range states {
		fresh := !refs[id.StateRef(suite, name)].Time.Before(began)

		switch {
		case s == report.Pending || s == report.Running:
			return false, nil
		case whole[name] && !fresh, s != report.Passed && !fresh:
			return false, nil
		}
	}

	return true, nil
}
