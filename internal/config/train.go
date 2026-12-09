package config

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"time"
	"unicode/utf8"
)

// validateTrain checks a train run against the branch run it lands on: the candidate's run stands for
// the branch run's at the commit it lands, so it tests suites of the branch run's with the same selection.
func (c *Config) validateTrain(where string, r Run, bad func(string, ...any)) {
	tr := r.Trigger.Train

	if r.Trigger.Branch != "" {
		bad("%s: a train runs on the branch of the run it lands on: train.run names it, not branch", where)
	}

	target, ok := c.Runs[tr.Run]

	switch {
	case tr.Run == "":
		bad("%s: train needs run, the branch run it lands on", where)
	case !ok:
		bad("%s: train.run names no run: %q", where, tr.Run)
	case !branchRun(target):
		bad("%s: train.run %s is no branch run: a train lands on a run triggered by its branch alone", where, tr.Run)
	default:
		c.validateTrainTarget(where, r, target, bad)
	}

	if tr.Size < 0 || tr.Size > maxTrainSize {
		bad("%s: train.size is from 1 to %d", where, maxTrainSize)
	}

	if len(tr.Labels) == 0 || slices.Contains(tr.Labels, "") {
		bad("%s: train needs labels: a pull request joins a train only when it carries them", where)
	}

	if d, ok := tr.Every.Duration(); tr.Every != "" && (!ok || d < time.Minute) {
		bad("%s: train.every needs a period of a minute or more, such as 5m", where)
	}

	if d, ok := tr.MissedAfter.Duration(); tr.MissedAfter != "" && (!ok || d <= 0) {
		bad("%s: train.missed_after needs a period such as 10m", where)
	}

	if ti := tr.Titles; ti != nil {
		if _, err := regexp.Compile(ti.Match); err != nil {
			bad("%s: train.titles.match is no regular expression: %v", where, err)
		}

		if ti.Max < 0 || ti.Match == "" && ti.Max == 0 {
			bad("%s: train.titles needs match, a regular expression, or max, the most characters, 1 or more", where)
		}
	}
}

// Refuses is why a title may not land, "" when it may: it doesn't match, or it is too long.
func (t *TrainTitles) Refuses(title string) string {
	if t == nil {
		return ""
	}

	if n := utf8.RuneCountInString(title); t.Max > 0 && n > t.Max {
		return fmt.Sprintf("its title has %d characters, more than train.titles.max (%d)", n, t.Max)
	}

	if t.Match != "" {
		if re, err := regexp.Compile(t.Match); err != nil || !re.MatchString(title) {
			return "its title doesn't match train.titles.match"
		}
	}

	return ""
}

func (c *Config) validateTrainTarget(where string, r, target Run, bad func(string, ...any)) {
	tr := r.Trigger.Train

	green, ok := c.Runs[tr.Green]

	switch {
	case tr.Green == "":
		bad("%s: train needs green, the pull request run each pull request must have passed", where)
	case !ok || green.Trigger.PullRequests == nil:
		bad("%s: train.green %q is no pull_requests run", where, tr.Green)
	case green.Trigger.PullRequests.Base != target.Trigger.Branch:
		bad("%s: train.green %s takes pull requests into %s, and the train lands on %s", where, tr.Green, green.Trigger.PullRequests.Base, target.Trigger.Branch)
	}

	// a train may leave out suites, such as those that need secrets a pull request's code must not
	// hold: the run it lands on runs them on the landed commit
	if len(r.Suites) == 0 {
		bad("%s: a train runs suites of the run it lands on, %s: %v", where, tr.Run, slices.Sorted(maps.Keys(target.Suites)))
	}

	for _, s := range slices.Sorted(maps.Keys(r.Suites)) {
		if _, ok := target.Suites[s]; !ok {
			bad("%s: suite %s isn't the run %s's: a train runs only suites of the run it lands on, %v", where, s, tr.Run, slices.Sorted(maps.Keys(target.Suites)))
		}
	}

	if r.Select != target.Select {
		bad("%s: a train selects as the run it lands on does: select %s", where, target.Select)
	}
}

// branchRun tells a run its branch's commits trigger, and nothing else.
func branchRun(r Run) bool {
	t := r.Trigger

	return t.Branch != "" && t.PullRequests == nil && t.Timer == nil && !t.Manual && t.Train == nil
}

// EveryOrDefault is how often a train is looked at.
func (t *Train) EveryOrDefault() time.Duration {
	if d, ok := t.Every.Duration(); ok {
		return d
	}

	d, _ := Period(DefaultTrainEvery).Duration()

	return d
}

// TrainBranch is the branch a train run lands on, "" for any other run.
func (c *Config) TrainBranch(run string) string {
	tr := c.Runs[run].Trigger.Train
	if tr == nil {
		return ""
	}

	return c.Runs[tr.Run].Trigger.Branch
}

// UntilRunLabels are the labels of run's labels_without that a train joins by while it waits for run to
// have passed: a pull request labelled for that train before run ever ran at its head would otherwise be
// run by neither. Run still runs such a pull request once, when it has no run since it was last marked
// ready.
func (c *Config) UntilRunLabels(run string) []string {
	pr := c.Runs[run].Trigger.PullRequests
	if pr == nil {
		return nil
	}

	var out []string

	for _, name := range slices.Sorted(maps.Keys(c.Runs)) {
		tr := c.Runs[name].Trigger.Train
		if tr == nil || tr.Green != run {
			continue
		}

		for _, l := range tr.Labels {
			if slices.Contains(pr.LabelsWithout, l) && !slices.Contains(out, l) {
				out = append(out, l)
			}
		}
	}

	return out
}
