package train

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/sideways-works/pipelinegen/internal/affected"
	"github.com/sideways-works/pipelinegen/internal/report"
)

// blamed are the members of a red candidate its failed slices point at: those whose own commit changed
// what the plan gave as a failed slice's reasons, with the slices each is blamed for. A failure that
// points at none, or at all of them, blames nobody: the train then tries fewer by halves.
func (t *Trainer) blamed(ctx context.Context, r *repo, c *Candidate) (map[string][]string, error) {
	id := c.ID(t.Run)

	states, err := report.SliceStates(ctx, t.Store, id)
	if err != nil {
		return nil, err
	}

	plan, err := t.planOf(ctx, id)
	if err != nil {
		return nil, err
	}

	changed, err := t.changedBy(ctx, r, c)
	if err != nil {
		return nil, err
	}

	out := map[string][]string{}

	for _, sp := range plan.Suites {
		for _, sl := range sp.Selected {
			name := sl.Name
			if name == "" {
				name = report.SliceName(sl.Label)
			}

			if states[sp.Suite+"/"+name] != report.Failed {
				continue
			}

			for _, m := range c.Members {
				if touches(changed[m.Change], sp.Reasons[sl.Label]) {
					// the suite, then the slice: a slice's name often starts with its suite's
					out[m.Change] = append(out[m.Change], sp.Suite+" "+name)
				}
			}
		}
	}

	if len(out) == len(c.Members) {
		return map[string][]string{}, nil
	}

	return out, nil
}

func (t *Trainer) planOf(ctx context.Context, id report.ID) (affected.Plan, error) {
	var plan affected.Plan

	ref, ok, err := t.Store.First(ctx, []string{id.PlanRef()})
	if err != nil || !ok {
		return plan, err
	}

	data, ok, err := t.Store.File(ctx, ref.Commit, "plan.json")
	if err != nil || !ok {
		return plan, err
	}

	if err := json.Unmarshal(data, &plan); err != nil {
		return plan, fmt.Errorf("train: the plan of %s: %w", id.Change, err)
	}

	return plan, nil
}

// changedBy is each member's files, as its own commit of the candidate changes them.
func (t *Trainer) changedBy(ctx context.Context, r *repo, c *Candidate) (map[string][]string, error) {
	if err := r.fetch(ctx, c.Commit); err != nil {
		return nil, err
	}

	out := map[string][]string{}

	for _, m := range c.Members {
		names, err := r.git(ctx, nil, "diff", "--name-only", "--no-renames", m.Commit+"^", m.Commit, "--")
		if err != nil {
			return nil, err
		}

		out[m.Change] = strings.Fields(names)
	}

	return out, nil
}

// touches tells whether any changed file is what a reason names: a file, or a Bazel label's file or
// package.
func touches(changed []string, reasons []affected.Reason) bool {
	var named []string

	for _, rs := range reasons {
		named = append(named, rs.What)
		named = append(named, rs.Through...)

		for _, h := range rs.Hops {
			named = append(named, h.File, h.Label)
		}
	}

	for _, n := range named {
		file, pkg := pathOf(n)
		if file == "" && pkg == "" {
			continue
		}

		for _, f := range changed {
			if f == file || pkg != "" && strings.HasPrefix(f, pkg+"/") {
				return true
			}
		}
	}

	return false
}

// pathOf is the file a name stands for and, for a Bazel label, its package: //a/b:c.go is the file
// a/b/c.go of the package a/b.
func pathOf(name string) (file, pkg string) { //nolint:nonamedreturns // two paths, said apart
	label, ok := strings.CutPrefix(name, "//")
	if !ok {
		return strings.TrimPrefix(name, "./"), ""
	}

	pkg, target, _ := strings.Cut(label, ":")
	if target == "" {
		return "", pkg
	}

	if pkg == "" {
		return target, ""
	}

	return pkg + "/" + target, pkg
}

func blameText(blamed map[string][]string) string {
	parts := make([]string, 0, len(blamed))

	for _, change := range slices.Sorted(maps.Keys(blamed)) {
		parts = append(parts, change+": "+strings.Join(blamed[change], ", "))
	}

	return strings.Join(parts, "; ")
}
