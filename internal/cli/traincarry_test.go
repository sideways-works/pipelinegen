package cli

import (
	"encoding/json"
	"maps"
	"slices"
	"strconv"
	"testing"

	"github.com/sideways-works/pipelinegen/internal/affected"
	"github.com/sideways-works/pipelinegen/internal/gitstore"
	"github.com/sideways-works/pipelinegen/internal/runs"
	"github.com/sideways-works/pipelinegen/internal/train"
)

// newTrainRounds is prRounds with a train landing pull requests green in pr on main.
func newTrainRounds(t *testing.T) *prRounds {
	t.Helper()

	return newPRRoundsWith(t, 0, `  main:
    trigger: {branch: main}
    compare: last_passed
    select: affected
    suites: {e2e: {}, backend: {}}
  train:
    trigger: {train: {run: main, size: 3, labels: [train], green: pr}}
    compare: merged_target
    select: affected
    suites: {e2e: {}, backend: {}}
`)
}

func prChangeOf(n int, branch, head string) runs.Change {
	return runs.Change{Run: "pr", ID: "pr-" + strconv.Itoa(n), Commit: head, PR: n, Branch: branch, Base: "main"}
}

func trainChange(n int, commit, base string) runs.Change {
	return runs.Change{
		Run: "train", ID: "train-" + strconv.Itoa(n), Commit: commit, Branch: "pipelinegen/train-" + strconv.Itoa(n),
		Base: "main", BaseCommit: base, Train: n,
	}
}

// branch commits an edit of each path on a new branch from base and pushes it, returning its head.
func (w *prRounds) branch(t *testing.T, name, base string, paths ...string) string {
	t.Helper()
	w.r.Git("checkout", "-q", "-b", name, base)

	head := w.edit(t, name, paths...)
	w.r.Git("push", "-q", "--force", w.remote, head+":refs/heads/"+name)

	return head
}

// candidate squashes each head in order onto base, as a train builds its candidate, and pushes it as
// branch.
func (w *prRounds) candidate(t *testing.T, base, branch string, heads ...string) string {
	t.Helper()
	w.r.Git("checkout", "-q", "--detach", base)

	for _, h := range heads {
		w.r.Git("merge", "-q", "--squash", h)
		w.r.Git("commit", "-q", "-m", "squash "+h[:12])
	}

	c := revParse(t, w.r.Dir, "HEAD")
	w.r.Git("push", "-q", "--force", w.remote, c+":refs/heads/"+branch)

	return c
}

// inFlight writes the train run's state with train n's try at commit in flight, of the pull requests
// members names by change and the head the train took.
func (w *prRounds) inFlight(t *testing.T, n, try int, commit, base string, members map[string]string) {
	t.Helper()

	c := &train.Candidate{N: n, Try: try, Base: base, Commit: commit, Branch: "pipelinegen/train-" + strconv.Itoa(n)}

	for _, change := range slices.Sorted(maps.Keys(members)) {
		number, err := strconv.Atoi(change[len("pr-"):])
		if err != nil {
			t.Fatal(err)
		}

		c.Members = append(c.Members, train.Member{Change: change, Number: number, Head: members[change], Commit: commit})
	}

	data, err := json.Marshal(train.State{Next: n + 1, Train: c})
	if err != nil {
		t.Fatal(err)
	}

	store := openStore(loadConfig(t, w.r.Dir))

	t.Cleanup(func() { _ = store.Close() }) //nolint:errcheck // a scratch repository

	if _, err := store.Write(t.Context(), "train", gitstore.Update{Ref: train.StateRef("train"), Any: true, Files: map[string][]byte{"train.json": data}}); err != nil {
		t.Fatal(err)
	}
}

// wantCarried checks what the plan runs and, by slice, the build each carried slice came from.
func wantCarried(t *testing.T, round string, p *affected.Plan, ran []string, carried map[string]string) {
	t.Helper()

	gotRan, got := []string{}, map[string]string{}

	for _, sp := range p.Suites {
		for _, sl := range sp.Selected {
			gotRan = append(gotRan, sl.Name)
		}

		for _, n := range sp.Narrowed {
			for _, name := range n.Dropped {
				if n.CarriedFrom != "" {
					got[name] = n.CarriedFrom
				}
			}
		}
	}

	slices.Sort(gotRan)
	slices.Sort(ran)

	if !slices.Equal(gotRan, ran) || !maps.Equal(got, carried) {
		t.Fatalf("%s: runs %v and carries over %v; want %v and %v\n%q", round, gotRan, got, ran, carried, p.Warnings)
	}
}

func TestAOneMemberTrainOnAnUnmovedMainCarriesWhatItsPullRequestPassed(t *testing.T) {
	t.Parallel()

	w := newTrainRounds(t)
	main0 := revParse(t, w.r.Dir, "HEAD")

	h := w.branch(t, "feature", main0, "web/app.ts", "backendtests/money_test.go")
	pr := prChangeOf(7, "feature", h)
	wantCarried(t, "the pull request", w.roundOf(t, pr), []string{moneySlice, checkoutSlice, ordersSlice}, map[string]string{})
	w.resultsOf(t, pr, map[string]string{checkoutSlice: "passed", ordersSlice: "passed", moneySlice: "passed"})

	// the candidate is the tree the pull request's build tested: nothing runs a second time
	c1 := w.candidate(t, main0, "pipelinegen/train-1", h)
	w.inFlight(t, 1, 1, c1, main0, map[string]string{"pr-7": h})

	try1 := trainChange(1, c1, main0)
	wantCarried(t, "the train", w.roundOf(t, try1), []string{}, map[string]string{moneySlice: h, checkoutSlice: h, ordersSlice: h})

	// checkout ends failed in that try: the next try at the same tree runs it again, though the pull
	// request passed it, and carries the rest over from the try before
	w.resultsOf(t, try1, map[string]string{checkoutSlice: "failed"})
	w.r.Git("commit", "-q", "--amend", "-m", "squash again")
	c2 := revParse(t, w.r.Dir, "HEAD")
	w.r.Git("push", "-q", w.remote, c2+":refs/heads/pipelinegen/train-1-2")
	w.inFlight(t, 1, 2, c2, main0, map[string]string{"pr-7": h})

	wantCarried(t, "the next try", w.roundOf(t, trainChange(1, c2, main0)), []string{checkoutSlice}, map[string]string{moneySlice: c1, ordersSlice: c1})

	// a candidate the train in flight is not at carries nothing from the pull requests, and says so
	old := trainChange(1, c1, main0)
	trigger := w.trigger(t, c1)
	cfg := loadConfig(t, trigger)
	store := planStore(cfg, old, w.cache)

	t.Cleanup(func() { _ = store.Close() }) //nolint:errcheck // a scratch repository

	p, err := planChange(t.Context(), cfg, old, store, trigger, w.cache, w.bazelDiff)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Contains(p.Warnings, "nothing is carried over from the pull requests of train 1: the train in flight is no longer at "+c1[:12]) {
		t.Fatalf("an outdated try's warnings: %q", p.Warnings)
	}
}

func TestATwoMemberTrainRunsOnlyWhatTheOtherMemberReaches(t *testing.T) {
	t.Parallel()

	w := newTrainRounds(t)
	main0 := revParse(t, w.r.Dir, "HEAD")

	// money reaches checkout and money_test, web checkout and orders
	h7 := w.branch(t, "money", main0, "api/money/money.go")
	pr7 := prChangeOf(7, "money", h7)
	wantCarried(t, "pull request 7", w.roundOf(t, pr7), []string{moneySlice, checkoutSlice}, map[string]string{})
	w.resultsOf(t, pr7, map[string]string{checkoutSlice: "passed", moneySlice: "passed"})

	h8 := w.branch(t, "web", main0, "web/app.ts")
	pr8 := prChangeOf(8, "web", h8)
	wantCarried(t, "pull request 8", w.roundOf(t, pr8), []string{checkoutSlice, ordersSlice}, map[string]string{})
	w.resultsOf(t, pr8, map[string]string{checkoutSlice: "passed", ordersSlice: "passed"})

	// checkout, which each reaches, runs; money_test carries from 7 and orders from 8, what the other
	// pull request changes reaching neither
	c := w.candidate(t, main0, "pipelinegen/train-1", h7, h8)
	w.inFlight(t, 1, 1, c, main0, map[string]string{"pr-7": h7, "pr-8": h8})

	wantCarried(t, "the train", w.roundOf(t, trainChange(1, c, main0)), []string{checkoutSlice}, map[string]string{moneySlice: h7, ordersSlice: h8})
}
