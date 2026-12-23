package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sideways-works/pipelinegen/internal/affected"
	"github.com/sideways-works/pipelinegen/internal/config"
	"github.com/sideways-works/pipelinegen/internal/gitstore"
	"github.com/sideways-works/pipelinegen/internal/report"
	"github.com/sideways-works/pipelinegen/internal/runs"
)

// A build of a suite that starts while another build of that suite of the same head still runs, such
// as one a second version of the head's hand-off started, runs nothing: two builds running the same
// slices at once double the work, and the first to end would end the suite while the other's slices
// are still open. The other build holds the suite from its start record until the suite's end is
// recorded after it, or until it has written nothing for twice the suite's time limit: a live build
// writes as each slice starts and ends, and a batch's wait for a worker's broker counts against its
// own limit, so only a build that is gone stays silent that long.

// claimHeldFile is where a build that runs nothing because another holds the suite says so, in the
// directory its suite's end reads (--batches), so that end ends nothing of the other build's.
const claimHeldFile = "held.json"

// suiteClaim is a suite's start record of a head as a starting build finds it.
type suiteClaim struct {
	// over is the record's version, for this build's record to write over: empty, none yet.
	over string
	// held: another build began the suite and holds it.
	held  bool
	began report.Began
	// last is the suite's newest record of the head: its start, any slice's start or end.
	last, lapses time.Time
}

// claimOf reads who holds suite of id. A build's own attempts and retries are told apart only where
// the CI system names the build (piperun's build key); elsewhere every other build is another.
func claimOf(ctx context.Context, cfg *config.Config, store *gitstore.Store, id report.ID, suite string, now time.Time) (suiteClaim, error) {
	refs, err := store.List(ctx, id.Prefix())
	if err != nil {
		return suiteClaim{}, err
	}

	ref, ok := refs[id.BeganRef(suite)]
	if !ok {
		return suiteClaim{}, nil
	}

	c := suiteClaim{over: ref.Commit}

	// a suite ended after its start is free: a rerun runs
	if end, ended := refs[id.EndRef(suite)]; ended && !end.Time.Before(ref.Time) {
		return c, nil
	}

	b, err := report.ReadBegan(ctx, store, ref)
	if err != nil {
		return suiteClaim{}, err
	}

	if own := os.Getenv(envPiperunBuild); own != "" && b.Build == own {
		return c, nil
	}

	if b.At.IsZero() {
		b.At = ref.Time
	}

	c.began = b
	c.last, c.lapses = suiteLapses(cfg, refs, id, suite)
	c.held = now.Before(c.lapses)

	return c, nil
}

// suiteLapses is the newest record of suite of id, its start or any slice's start or end, and when the
// build that began the suite stops holding it if it writes nothing more: twice the suite's time limit later.
func suiteLapses(cfg *config.Config, refs map[string]gitstore.Ref, id report.ID, suite string) (time.Time, time.Time) {
	last := refs[id.BeganRef(suite)].Time

	for name, r := range refs {
		if strings.HasPrefix(name, id.Prefix()+suite+"/") && r.Time.After(last) {
			last = r.Time
		}
	}

	return last, last.Add(2 * time.Duration(cfg.SuiteMinutes(id.Run, suite)) * time.Minute)
}

// claim writes this build's start record of suite over the one it read, or tells the suite another
// build holds: one that began it meanwhile, between the read and the write. A store that can't be
// written otherwise costs a warning, as the start record always has, and the build runs.
func claim(ctx context.Context, cfg *config.Config, store *gitstore.Store, id report.ID, suite string, stdout io.Writer) (suiteClaim, error) {
	c, err := claimOf(ctx, cfg, store, id, suite, time.Now())
	if err != nil {
		warnf(os.Stderr, "pipelinegen tree: %s %s: the start record of %s isn't read, so this build runs whether another runs it or not: %v\n", id.Run, id.Change, suite, err)

		return suiteClaim{}, recordBegan(ctx, store, id, suite, stdout)
	}

	if c.held {
		return c, nil
	}

	mine := report.Began{JobURL: os.Getenv(envJobURL), Build: os.Getenv(envPiperunBuild)}

	err = report.ClaimBegan(ctx, store, id, suite, c.over, mine)
	if errors.Is(err, report.ErrBeganMeanwhile) {
		if c, err = claimOf(ctx, cfg, store, id, suite, time.Now()); err != nil || c.held {
			return c, err
		}

		// free, yet its record didn't take a write over the version read: a run's records move into
		// the run's own ref once every suite has ended, so a rerun's record is written whatever it holds
		err = report.ClaimBegan(ctx, store, id, suite, report.AnyBegan, mine)
	}

	if err != nil {
		warnf(os.Stderr, "pipelinegen tree: %s %s: the start record of %s isn't written, so the run's sweep may hand the head on again: %v\n", id.Run, id.Change, suite, err)

		return c, nil
	}

	return c, say(stdout, "%s %s: %s began\n", id.Run, id.Change, suite)
}

// heldElsewhere is what a build that runs nothing because another holds the suite says, and leaves for
// its suite's end in batches.
func heldElsewhere(c suiteClaim, id report.ID, suite, batches string, stdout io.Writer) error {
	whose := "another build"
	if c.began.JobURL != "" {
		whose += " of " + c.began.JobURL
	}

	held := fmt.Sprintf("%s of %s %s runs in %s, which began at %s and last wrote at %s: nothing to run; it holds the suite until its end is recorded, or until %s if it writes nothing more, and a rerun then runs",
		suite, id.Change, short12(id.Commit), whose, stamp(c.began.At), stamp(c.last), stamp(c.lapses))

	data, err := json.Marshal(heldNote{Held: held})
	if err != nil {
		return fmt.Errorf("tree: %w", err)
	}

	if err := os.MkdirAll(batches, 0o750); err != nil {
		return fmt.Errorf("tree: %w", err)
	}

	if err := os.WriteFile(filepath.Join(batches, claimHeldFile), append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("tree: %w", err)
	}

	return say(stdout, "%s %s: %s\n", id.Run, id.Change, held)
}

// heldNote is held.json: what the build that ran nothing said.
type heldNote struct {
	Held string `json:"held"`
}

// heldBy tells a suite's end of a build that ran nothing because another held the suite: that end
// ends nothing.
func heldBy(batches string) (string, bool) {
	if batches == "" {
		return "", false
	}

	data, err := os.ReadFile(filepath.Join(batches, claimHeldFile)) //nolint:gosec // the start step's own note beside the batches
	if err != nil {
		return "", false
	}

	var held heldNote

	if json.Unmarshal(data, &held) != nil || held.Held == "" {
		return "another build held the suite", true
	}

	return held.Held, true
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// treeDirs are what a tree step that runs nothing writes into.
type treeDirs struct {
	suite              config.Suite
	plan               affected.SuitePlan
	out, gate, batches string
}

// treeClaim records the start of suite, before the build waits for its memory and cores, and with a
// batches directory claims the suite for this build, or, when another build holds it, writes the gates shut, an
// empty tree and the note its suite's end reads, and says whose the suite is.
func treeClaim(ctx context.Context, cfg *config.Config, store *gitstore.Store, ch runs.Change, d treeDirs, suite string, stdout io.Writer) (bool, error) {
	// only an end that reads the batches directory can be told to end nothing of another build's
	if d.batches == "" {
		return false, recordBegan(ctx, store, reportID(ch), suite, stdout)
	}

	c, err := claim(ctx, cfg, store, reportID(ch), suite, stdout)
	if err != nil || !c.held {
		return false, err
	}

	if err := writeGates(d.gate, d.suite, d.plan, false); err != nil {
		return true, err
	}

	if err := os.MkdirAll(d.out, 0o750); err != nil {
		return true, fmt.Errorf("tree: %w", err)
	}

	return true, heldElsewhere(c, reportID(ch), suite, d.batches, stdout)
}
