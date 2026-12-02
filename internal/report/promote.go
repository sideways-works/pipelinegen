package report

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/sideways-works/pipelinegen/internal/config"
	"github.com/sideways-works/pipelinegen/internal/gitstore"
)

// ErrNotPromoted is a run that can't stand for another: it didn't pass, or the other ran on its own.
var ErrNotPromoted = errors.New("not promoted")

// Promote makes the run of from the run of to at the same commit: a train's candidate, landed as its
// branch's tip, is that branch run's round of the commit, so the branch run plans it no second time and
// later plans compare from it. The plan, without the merge a proposed change's plan names, and every
// slice's state, every suite's start and end are written under to. Only a run that passed is promoted,
// and never over a plan to made of its own; promoting again writes what is missing.
func Promote(ctx context.Context, store *gitstore.Store, cfg *config.Config, from, to ID) (int, error) {
	if err := errors.Join(from.Check(), to.Check()); err != nil {
		return 0, err
	}

	if from.Commit != to.Commit {
		return 0, fmt.Errorf("%w: run %s tested %s, not %s", ErrNotPromoted, from.Run, short(from.Commit), short(to.Commit))
	}

	state, description, err := RunStatusOf(ctx, store, cfg, from)
	if err != nil {
		return 0, err
	}

	if state != stateSuccess {
		return 0, fmt.Errorf("%w: run %s of %s at %s is %s, not passed: %s", ErrNotPromoted, from.Run, from.Change, short(from.Commit), orNone(state), description)
	}

	plan, err := promotedPlan(ctx, store, from)
	if err != nil {
		return 0, err
	}

	if err := writePromotedPlan(ctx, store, to, plan); err != nil {
		return 0, err
	}

	return copyRecords(ctx, store, from, to)
}

const stateSuccess = "success"

func orNone(state string) string {
	if state == "" {
		return "unplanned"
	}

	return state
}

// promotedPlan is from's plan as the branch run's: the commit it tested is the branch's own now.
func promotedPlan(ctx context.Context, store *gitstore.Store, from ID) ([]byte, error) {
	ref, ok, err := store.First(ctx, []string{from.PlanRef()})
	if err != nil {
		return nil, err
	}

	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNoPlan, from.PlanRef())
	}

	data, ok, err := store.File(ctx, ref.Commit, planFileName)
	if err != nil || !ok {
		return nil, errors.Join(err, fmt.Errorf("%w: %s", ErrNoPlan, from.PlanRef()))
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, fmt.Errorf("read plan: %w", err)
	}

	delete(fields, "merged")

	out, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("promote: %w", err)
	}

	return append(out, '\n'), nil
}

// writePromotedPlan writes the plan under to once; the same plan there already is an earlier
// promotion's, any other a round of to's own.
func writePromotedPlan(ctx context.Context, store *gitstore.Store, to ID, plan []byte) error {
	err := WritePlan(ctx, store, to, plan)
	if !errors.Is(err, ErrPlanned) {
		return err
	}

	ref, ok, rerr := store.First(ctx, []string{to.PlanRef()})
	if rerr != nil || !ok {
		return errors.Join(err, rerr)
	}

	have, ok, rerr := store.File(ctx, ref.Commit, planFileName)
	if rerr != nil || !ok || !bytes.Equal(have, plan) {
		return errors.Join(fmt.Errorf("%w: run %s planned %s on its own", ErrNotPromoted, to.Run, short(to.Commit)), rerr)
	}

	return nil
}

// copyRecords writes each of from's slice states and suite marks under to, the short-of-memory mark
// aside: a run that passed was short of nothing.
func copyRecords(ctx context.Context, store *gitstore.Store, from, to ID) (int, error) {
	refs, err := store.List(ctx, from.Prefix())
	if err != nil {
		return 0, err
	}

	var ups []gitstore.Update

	for _, name := range slices.Sorted(maps.Keys(refs)) {
		rest := strings.TrimPrefix(name, from.Prefix())
		if name == from.ShortRef() || rest == name {
			continue
		}

		files, err := store.Files(ctx, refs[name].Commit)
		if err != nil {
			return 0, err
		}

		ups = append(ups, gitstore.Update{Ref: to.Prefix() + rest, Any: true, Files: files})
	}

	if len(ups) == 0 {
		return 0, nil
	}

	if _, err := store.Write(ctx, "promote "+from.Prefix()+" to "+to.Prefix(), ups...); err != nil {
		return 0, err
	}

	return len(ups), nil
}
