package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/sideways-works/pipelinegen/internal/gitstore"
	"github.com/sideways-works/pipelinegen/internal/report"
)

// runReplan forgets a proposed change's run at one head, its plan and every record of it, so the next
// planning build or sweep plans the head afresh. A head is planned once, so a run that broke on the
// workers, not on its tests, could only run again at a new head. Only a run whose suites have all
// ended is forgotten: a batch still running would write into the new run's records.
func runReplan(ctx context.Context, args []string, stdout io.Writer) (err error) {
	var (
		c                   common
		run, change, commit string
	)

	fs := flag.NewFlagSet("replan", flag.ContinueOnError)
	c.register(fs)
	textVar(fs, &run, "run", "", "the run, by its name in the config: one that tests proposed changes")
	textVar(fs, &change, "change", "", "the change, such as pr-42")
	textVar(fs, &commit, "commit", "", "the head, in full or its first 12 characters")

	if err := parse(ctx, fs, args); err != nil {
		return err
	}

	cfg, err := c.load()
	if err != nil {
		return err
	}

	r, ok := cfg.Runs[run]
	if !ok || !r.Proposed() || change == "" || len(commit) < 12 {
		return fmt.Errorf("%w: name a run that tests proposed changes with --run, the change with --change and its head with --commit", errUsage)
	}

	store := openStore(cfg)
	defer closeStore(store, &err)

	id := report.ID{Run: run, Change: change, Commit: commit}
	if err := id.Check(); err != nil {
		return err
	}

	head := fmt.Sprintf("%s %s %s", run, change, short12(commit))

	refs, err := store.List(ctx, id.Prefix(), report.RoundsPrefix(run, change)+short12(commit)+"/")
	if err != nil {
		return err
	}

	for _, name := range []string{id.PlanRef(), report.SweptRef(id)} {
		ref, ok, err := store.First(ctx, []string{name})
		if err != nil {
			return err
		}

		if ok {
			refs[ref.Name] = ref
		}
	}

	if len(refs) == 0 {
		return say(stdout, "%s: no plan and no records: nothing to forget, the next planning build plans it\n", head)
	}

	if running := stillRunning(id, refs); len(running) > 0 {
		return fmt.Errorf("%w: %s: suite %s began and hasn't ended; end the run first: pipelinegen end --run %s --change %s --commit %s",
			errUsage, head, strings.Join(running, ", "), run, change, short12(commit))
	}

	if err := forget(ctx, store, id, "replan "+head, refs); err != nil {
		return err
	}

	return say(stdout, "%s: %d records forgotten; the next planning build or sweep plans the head afresh\n", head, len(refs))
}

// forget deletes refs. The store writes a run's records apart from other refs (its rounds' marks, the
// sweep's): the records go first, so a head never keeps records without the marks that say it was
// planned.
func forget(ctx context.Context, store *gitstore.Store, id report.ID, message string, refs map[string]gitstore.Ref) error {
	var records, others []gitstore.Update

	for _, name := range slices.Sorted(maps.Keys(refs)) {
		u := gitstore.Update{Ref: name, Old: refs[name].Commit, Delete: true}
		if strings.HasPrefix(name, id.Prefix()) || name == id.PlanRef() {
			records = append(records, u)
		} else {
			others = append(others, u)
		}
	}

	for _, ups := range [][]gitstore.Update{records, others} {
		if len(ups) == 0 {
			continue
		}

		if _, err := store.Write(ctx, message, ups...); err != nil {
			return err
		}
	}

	return nil
}

// stillRunning are the suites of the run at id that began and have no end, and so may still write.
func stillRunning(id report.ID, refs map[string]gitstore.Ref) []string {
	if _, ended := refs[endedRef(id)]; ended {
		return nil
	}

	var out []string

	for name := range refs {
		suite, ok := strings.CutPrefix(name, id.BeganRef(""))
		if !ok || strings.Contains(suite, "/") {
			continue
		}

		if _, ended := refs[id.EndRef(suite)]; !ended {
			out = append(out, suite)
		}
	}

	slices.Sort(out)

	return out
}
