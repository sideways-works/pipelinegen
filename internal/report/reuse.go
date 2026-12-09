package report

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/sideways-works/pipelinegen/internal/gitstore"
)

// allTrees holds a mark for each planned run under the tree its plan tested:
// trees/<tree>/<run>/<change>/<commit>. Runs that test one tree run the same code, so one may take
// another's passed slices as its own.
const allTrees = refRoot + "trees/"

const treeMarkFile = "run.json"

var treeID = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

func treeMarkRef(tree string, id ID) string {
	return allTrees + tree + "/" + id.Run + "/" + RefPart(id.Change) + "/" + short(id.Commit)
}

type treeMark struct {
	Run    string `json:"run"`
	Change string `json:"change"`
	Commit string `json:"commit"`
}

// MarkTree records that the run of id tests tree. A plan without a tree leaves no mark.
func MarkTree(ctx context.Context, store *gitstore.Store, id ID, tree string) error {
	if tree == "" {
		return nil
	}

	if err := id.Check(); err != nil {
		return err
	}

	if !treeID.MatchString(tree) {
		return fmt.Errorf("%w: tree %q", ErrID, tree)
	}

	data, err := json.Marshal(treeMark{Run: id.Run, Change: id.Change, Commit: id.Commit})
	if err != nil {
		return fmt.Errorf("mark tree: %w", err)
	}

	_, err = store.Write(ctx, "mark the tree of "+id.Run+" "+short(id.Commit), gitstore.Update{
		Ref: treeMarkRef(tree, id), Any: true, Files: map[string][]byte{treeMarkFile: data},
	})

	return err
}

// RunsAtTree is the runs named in runs whose plans tested tree, in a stable order.
func RunsAtTree(ctx context.Context, store *gitstore.Store, tree string, runs []string) ([]ID, error) {
	if !treeID.MatchString(tree) || len(runs) == 0 {
		return nil, nil
	}

	refs, err := store.List(ctx, allTrees+tree+"/")
	if err != nil {
		return nil, err
	}

	var out []ID

	for _, name := range slices.Sorted(maps.Keys(refs)) {
		data, ok, err := store.File(ctx, refs[name].Commit, treeMarkFile)
		if err != nil {
			return nil, err
		}

		var m treeMark
		if !ok || json.Unmarshal(data, &m) != nil || !slices.Contains(runs, m.Run) {
			continue
		}

		id := ID{Run: m.Run, Change: m.Change, Commit: m.Commit}
		if id.Check() == nil {
			out = append(out, id)
		}
	}

	return out, nil
}

// Source is a run at the same tree, and the slices whose pass there stands for this run's: those it
// tested as this run would, whole or with every test this run selects.
type Source struct {
	ID     ID
	Slices []string
}

// Reuse makes each slice that id's suite holds no state of yet id's own as passed, where one of
// from passed it: its state, marked with whose it is, so the run deals it no second time. Each source
// stands only for the slices it names. It returns how many it took from each run ("<run> <change>").
func Reuse(ctx context.Context, store *gitstore.Store, id ID, suite string, from []Source) (map[string]int, error) {
	if err := errors.Join(id.Check(), checkName("suite", suite)); err != nil {
		return nil, err
	}

	have, err := store.List(ctx, id.Prefix()+suite+"/")
	if err != nil {
		return nil, err
	}

	taken := map[string]bool{}

	var ups []gitstore.Update

	took := map[string]int{}

	for _, f := range from {
		src := f.ID
		if src.Run == id.Run && src.Change == id.Change && short(src.Commit) == short(id.Commit) {
			continue
		}

		want := map[string]bool{}

		for _, n := range f.Slices {
			if _, ok := have[id.StateRef(suite, n)]; !ok && !taken[n] {
				want[n] = true
			}
		}

		if len(want) == 0 {
			continue
		}

		passed, err := passedStates(ctx, store, src, suite, want)
		if err != nil {
			return nil, err
		}

		by := src.Run + " " + src.Change

		taking, err := reusedStates(id, suite, by, passed)
		if err != nil {
			return nil, err
		}

		if len(taking) == 0 {
			continue
		}

		ups = append(ups, taking...)
		took[by] += len(taking)

		for n := range passed {
			taken[n] = true
		}
	}

	if len(ups) == 0 {
		return took, nil
	}

	if _, err := store.Write(ctx, fmt.Sprintf("reuse %d slices of %s", len(ups), suite), ups...); err != nil {
		return nil, err
	}

	return took, nil
}

// reusedStates are the writes that make each of passed, by's slices, id's own: the state as by wrote
// it, marked by whose it is, with no recording of id's.
func reusedStates(id ID, suite, by string, passed map[string]map[string][]byte) ([]gitstore.Update, error) {
	var ups []gitstore.Update

	for _, n := range slices.Sorted(maps.Keys(passed)) {
		files := passed[n]

		var sf StateFile
		if err := json.Unmarshal(files[stateFile], &sf); err != nil {
			continue
		}

		sf.Reused = by
		sf.Recorded = false
		sf.CannotTell = nil

		data, err := json.Marshal(sf)
		if err != nil {
			return nil, fmt.Errorf("reuse: %w", err)
		}

		files[stateFile] = data
		ups = append(ups, gitstore.Update{Ref: id.StateRef(suite, n), Files: files})
	}

	return ups, nil
}

// passedStates is the files of each slice of want that src's suite passed, by name.
func passedStates(ctx context.Context, store *gitstore.Store, src ID, suite string, want map[string]bool) (map[string]map[string][]byte, error) {
	refs, err := store.List(ctx, src.Prefix()+suite+"/")
	if err != nil {
		return nil, err
	}

	out := map[string]map[string][]byte{}

	for _, name := range slices.Sorted(maps.Keys(refs)) {
		s, slice, isState, err := src.sliceOf(name)
		if err != nil || !isState || s != suite || !want[slice] {
			continue
		}

		files, err := store.Files(ctx, refs[name].Commit)
		if err != nil {
			return nil, err
		}

		var sf StateFile
		if json.Unmarshal(files[stateFile], &sf) != nil || sf.State != Passed || sf.Reused != "" {
			continue
		}

		out[slice] = files
	}

	return out, nil
}

// takeTrees moves the tree marks out of refs.
func takeTrees(refs map[string]gitstore.Ref) []gitstore.Ref {
	var trees []gitstore.Ref

	for name, ref := range refs {
		if strings.HasPrefix(name, allTrees) {
			trees = append(trees, ref)

			delete(refs, name)
		}
	}

	return trees
}

// orphanTrees is each tree mark whose run has no records left, or is about to lose them.
func orphanTrees(trees []gitstore.Ref, runs map[runKey]*sweptRun, doomed []*sweptRun) []gitstore.Ref {
	gone := map[runKey]bool{}
	for _, r := range doomed {
		gone[r.key] = true
	}

	var out []gitstore.Ref

	for _, ref := range trees {
		parts := strings.Split(strings.TrimPrefix(ref.Name, allTrees), "/")
		if len(parts) != 4 {
			out = append(out, ref)

			continue
		}

		k := runKey{parts[1], parts[2], parts[3]}
		if _, ok := runs[k]; !ok || gone[k] {
			out = append(out, ref)
		}
	}

	return out
}
