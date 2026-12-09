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
// later plans compare from it. The plan, of the commit itself where it tested the commit merged into
// the base's tip (the caller makes sure the commit grows from that tip, so the merge is its own tree),
// and every slice's state, every suite's start and end are written under to. Only a run that passed
// is promoted, and never over a plan to made of its own; promoting again writes what is missing.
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

	if suites, all := PromotedSuites(cfg, from.Run, to.Run); !all {
		return promoteSuites(ctx, store, from, to, suites)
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

	// a proposed change's plan tested it merged into the base's tip; a candidate that grows from that
	// tip, as a train's does, merges into its own tree, so the commit itself is what was tested
	if raw, ok := fields["merged"]; ok {
		var merged string
		if err := json.Unmarshal(raw, &merged); err != nil || merged != from.Commit {
			return nil, fmt.Errorf("%w: the plan of %s tested %s merged, not %s", ErrNotPromoted, from.Change, merged, short(from.Commit))
		}

		head, err := json.Marshal(from.Commit)
		if err != nil {
			return nil, fmt.Errorf("promote: %w", err)
		}

		fields["head"] = head
		delete(fields, "merged")
	}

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

// PromotedSuites are the suites of run from that stand for run to's, and whether they are all of to's: a
// train may leave out suites of the run it lands on, which that run then runs itself.
func PromotedSuites(cfg *config.Config, from, to string) ([]string, bool) {
	suites := slices.Sorted(maps.Keys(cfg.Runs[from].Suites))

	return suites, slices.Equal(suites, slices.Sorted(maps.Keys(cfg.Runs[to].Suites)))
}

// promotedRefName records which suites of a run another run's stand for, and whose they are: the
// branch run's plan of the commit takes those suites' plans from it, and runs nothing of them.
func (id ID) promotedRefName() string { return id.Prefix() + "_promoted" }

const promotedFile = "promoted.json"

// Promotion is a run's record of the suites another run's stand for, the run that ran them by its run,
// change and commit.
type Promotion struct {
	Run    string   `json:"run"`
	Change string   `json:"change"`
	Commit string   `json:"commit"`
	Suites []string `json:"suites"`
}

func (p Promotion) of(id ID) bool {
	return p.Run == id.Run && p.Change == id.Change && p.Commit == id.Commit
}

// By is the run whose suites stand for the promoted ones, as a plan names it: "<run> <change>".
func (p Promotion) By() string { return p.Run + " " + p.Change }

// ReadPromotion is the suites of the run that another run's stand for, and whose, when there are some.
func ReadPromotion(ctx context.Context, store *gitstore.Store, id ID) (Promotion, bool, error) {
	ref, ok, err := store.First(ctx, []string{id.promotedRefName()})
	if err != nil || !ok {
		return Promotion{}, false, err
	}

	data, ok, err := store.File(ctx, ref.Commit, promotedFile)
	if err != nil || !ok {
		return Promotion{}, false, err
	}

	var p Promotion
	if err := json.Unmarshal(data, &p); err != nil {
		return Promotion{}, false, fmt.Errorf("read %s: %w", id.promotedRefName(), err)
	}

	return p, true, nil
}

// promoteSuites makes some of from's suites to's: their slices' states and their ends, and the record
// of which they are, but no plan, so the run of to plans the commit itself and runs only the rest. A
// run of to's own that planned the commit before is never written over; one that planned it after this
// promotion takes the suites again unchanged.
func promoteSuites(ctx context.Context, store *gitstore.Store, from, to ID, suites []string) (int, error) {
	if _, ok, err := store.First(ctx, []string{to.PlanRef()}); err != nil {
		return 0, err
	} else if ok {
		p, had, err := ReadPromotion(ctx, store, to)
		if err != nil {
			return 0, err
		}

		if !had || !p.of(from) {
			return 0, fmt.Errorf("%w: run %s planned %s on its own", ErrNotPromoted, to.Run, short(to.Commit))
		}
	}

	refs, err := store.List(ctx, from.Prefix())
	if err != nil {
		return 0, err
	}

	var ups []gitstore.Update

	for _, name := range slices.Sorted(maps.Keys(refs)) {
		if !ofSuites(from, name, suites) {
			continue
		}

		files, err := store.Files(ctx, refs[name].Commit)
		if err != nil {
			return 0, err
		}

		ups = append(ups, gitstore.Update{Ref: to.Prefix() + strings.TrimPrefix(name, from.Prefix()), Any: true, Files: files})
	}

	data, err := json.Marshal(Promotion{Run: from.Run, Change: from.Change, Commit: from.Commit, Suites: suites})
	if err != nil {
		return 0, fmt.Errorf("promote: %w", err)
	}

	ups = append(ups, gitstore.Update{Ref: to.promotedRefName(), Any: true, Files: map[string][]byte{promotedFile: append(data, '\n')}})

	if _, err := store.Write(ctx, "promote "+strings.Join(suites, ", ")+" of "+from.Prefix()+" to "+to.Prefix(), ups...); err != nil {
		return 0, err
	}

	return len(ups) - 1, nil
}

// ofSuites tells a slice's state or a suite's end of one of the suites; a suite's start is left out,
// as the run that takes the suites never begins them.
func ofSuites(id ID, name string, suites []string) bool {
	if suite, ok := strings.CutPrefix(name, id.EndRef("")); ok {
		return slices.Contains(suites, suite)
	}

	suite, _, isState, err := id.sliceOf(name)

	return err == nil && isState && slices.Contains(suites, suite)
}

// openBaseRefName records that the run's suites were promoted while the run at the commit the promoted
// run grew from was still running: they passed against that commit, which may yet fail.
func (id ID) openBaseRefName() string { return id.Prefix() + "_open_base" }

const openBaseFile = "base.json"

// OpenBase is the commit a promoted run grew from, whose own run was still going when it was promoted.
type OpenBase struct {
	Commit string `json:"commit"`
}

// MarkOpenBase records that id's run takes a promoted run that grew from base while base's run of the
// same run still ran. Such a run counts as passed only once base's run has passed too: its plan compared
// from base, so a failure base's run finds would otherwise be left behind it.
func MarkOpenBase(ctx context.Context, store *gitstore.Store, id ID, base string) error {
	if err := id.Check(); err != nil {
		return err
	}

	data, err := json.Marshal(OpenBase{Commit: base})
	if err != nil {
		return fmt.Errorf("open base: %w", err)
	}

	_, err = store.Write(ctx, "open base "+short(base)+" of "+id.Prefix(),
		gitstore.Update{Ref: id.openBaseRefName(), Any: true, Files: map[string][]byte{openBaseFile: append(data, '\n')}})

	return err
}

// ReadOpenBase is the commit id's run was promoted from while that commit's run still ran, "" for a run
// promoted from a base that had passed, or not promoted at all.
func ReadOpenBase(ctx context.Context, store *gitstore.Store, id ID) (string, error) {
	ref, ok, err := store.First(ctx, []string{id.openBaseRefName()})
	if err != nil || !ok {
		return "", err
	}

	data, ok, err := store.File(ctx, ref.Commit, openBaseFile)
	if err != nil || !ok {
		return "", err
	}

	var b OpenBase
	if err := json.Unmarshal(data, &b); err != nil {
		return "", fmt.Errorf("read %s: %w", id.openBaseRefName(), err)
	}

	return b.Commit, nil
}
