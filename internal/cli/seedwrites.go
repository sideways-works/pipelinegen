package cli

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/sideways-works/pipelinegen/internal/config"
	"github.com/sideways-works/pipelinegen/internal/deps"
	"github.com/sideways-works/pipelinegen/internal/plugins"
	"github.com/sideways-works/pipelinegen/plugin"
)

var errRequiredGenerates = errors.New("required generates link")

// seedWrites checks a tree's generates links against the suites' setups while seed-writes is on:
// it names the setup code that writes through SQL no plugin could read, whose rows then reach
// their readers only through the sample, and fails on a link a suite requires that is gone.
func seedWrites(cfg *config.Config, set *plugins.Set, level int, t *deps.Tree, bs []plugins.BindSlice) error {
	if !set.On(plugins.NarrowSeedWrites, level) {
		return nil
	}

	setups := setupLists(bs)

	for _, suite := range sortedKeys(setups) {
		var unread []string

		for _, id := range t.UnreadWrites {
			if setups[suite][id] {
				unread = append(unread, id)
			}
		}

		if len(unread) > 0 {
			set.Warnf("suite %s: %d units its setup runs run SQL no plugin could read, so rows they write bind their readers only through the sample: %s",
				suite, len(unread), someOf(unread, 5))
		}
	}

	return requiredGeneratesOf(cfg, t, bs, set.Warnf)
}

// someOf is the first n ids and how many more there are.
func someOf(ids []string, n int) string {
	if len(ids) <= n {
		return strings.Join(ids, ", ")
	}

	return fmt.Sprintf("%s and %d more", strings.Join(ids[:n], ", "), len(ids)-n)
}

// setupLists are the units each suite's setup list holds.
func setupLists(bs []plugins.BindSlice) map[string]map[string]bool {
	out := map[string]map[string]bool{}

	for _, sl := range bs {
		if !sl.Setup || !sl.HasList {
			continue
		}

		if out[sl.Suite] == nil {
			out[sl.Suite] = map[string]bool{}
		}

		for _, id := range sl.List {
			out[sl.Suite][id] = true
		}
	}

	return out
}

// requiredGeneratesOf fails on each generates link a suite requires that a tree lacks.
func requiredGeneratesOf(cfg *config.Config, t *deps.Tree, bs []plugins.BindSlice, warnf func(string, ...any)) error {
	// a tree whose plugins say nothing of generates links (an older pin, before the requirement
	// came) is no place to miss one
	if len(t.Generates)+len(t.GeneratesDropped)+len(t.UnreadWrites) == 0 {
		return nil
	}

	setups := setupLists(bs)

	var problems []error

	for _, suite := range cfg.SuiteNames() {
		for _, req := range cfg.Suites[suite].RequiresGenerates {
			setup, recorded := setups[suite]

			if err := requiredGenerates(t, setup, recorded, req); err != nil {
				problems = append(problems, fmt.Errorf("suite %s: %w", suite, err))
			} else if !recorded {
				warnf("suite %s: no setup list yet, so whether its setup runs %s can't be checked", suite, req.By)
			}
		}
	}

	return errors.Join(problems...)
}

func requiredGenerates(t *deps.Tree, setup map[string]bool, recorded bool, req config.RequiredGenerates) error {
	held := slices.ContainsFunc(t.Generates, func(l plugin.Link) bool { return l.From == req.Rows && l.To == req.By })

	switch {
	case slices.ContainsFunc(t.GeneratesDropped, func(l plugin.Link) bool { return l.From == req.Rows && l.To == req.By }):
		return fmt.Errorf("%w from %s to %s names a unit no plugin describes (the plugins disagree on its id)", errRequiredGenerates, req.Rows, req.By)
	case slices.Contains(t.UnreadWrites, req.By) && !held:
		return fmt.Errorf("%w from %s to %s is gone: %s writes through SQL no plugin could read", errRequiredGenerates, req.Rows, req.By, req.By)
	case !held:
		return fmt.Errorf("%w from %s to %s is gone: no plugin says %s writes those rows", errRequiredGenerates, req.Rows, req.By, req.By)
	case recorded && !setup[req.By]:
		return fmt.Errorf("%w from %s to %s holds nothing: the setup no longer runs %s", errRequiredGenerates, req.Rows, req.By, req.By)
	}

	return nil
}
