package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/sideways-works/pipelinegen/internal/config"
	"github.com/sideways-works/pipelinegen/internal/runs"
)

// testedFile is where deal writes the commit the suite tests, beside its batches.
const testedFile = "tested"

// errNotTestedCommit is a checkout that can't be put at the commit the suite was dealt for.
var errNotTestedCommit = errors.New("not the tested commit")

// runTested puts a job's own checkout of a piperun change at the commit the run tests, in place: the
// head merged into the base's tip piperun names for a run that compares with the merged target, the
// head itself otherwise. It runs where the change's code runs, with no secret: the merge needs only the
// checkout, which holds the base. --expect checks the result against the commit deal wrote, so a suite
// never runs a tree other than the one its slices were selected on.
func runTested(ctx context.Context, args []string, stdout io.Writer) error {
	var (
		b      buildFlags
		expect string
	)

	fs := flag.NewFlagSet("tested", flag.ContinueOnError)
	b.register(fs)
	pathVar(fs, &expect, "expect", "", "the tested commit deal wrote (<out>/tested): fail when the checkout's isn't it", readsFile)

	if err := parse(ctx, fs, args); err != nil {
		return err
	}

	b.root = b.trigger
	b.history = true

	cfg, ch, err := b.open(ctx)
	if err != nil {
		return err
	}

	head := ch.Commit

	if cfg.Runs[ch.Run].Compare == config.CompareMergedTarget {
		if ch.BaseCommit == "" {
			return fmt.Errorf("%w: %s %s: no base to merge into: the runner names none", errNotTestedCommit, ch.Run, ch.ID)
		}

		if head, err = runs.Merge(ctx, b.trigger, ch.Commit, ch.BaseCommit); err != nil {
			return err
		}
	}

	if expect != "" {
		data, err := os.ReadFile(expect) //nolint:gosec // deal's file, named by the runner
		if err != nil {
			return fmt.Errorf("tested: %w", err)
		}

		if want := strings.TrimSpace(string(data)); want != head {
			return fmt.Errorf("%w: %s %s: the checkout makes %s, and the suite was dealt for %s", errNotTestedCommit, ch.Run, ch.ID, head, want)
		}
	}

	if head != ch.Commit {
		if err := runs.Detach(ctx, b.trigger, head); err != nil {
			return err
		}
	}

	return say(stdout, "%s %s: the checkout is at %s\n", ch.Run, ch.ID, head)
}
