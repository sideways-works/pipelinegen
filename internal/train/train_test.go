package train

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/sideways-works/pipelinegen/internal/config"
	"github.com/sideways-works/pipelinegen/internal/gitstore"
	"github.com/sideways-works/pipelinegen/internal/gitstore/storetest"
	"github.com/sideways-works/pipelinegen/internal/report"
	"github.com/sideways-works/pipelinegen/internal/runs"
	"github.com/sideways-works/pipelinegen/plugin"
)

const trainConfig = `pipeline: p
github: {repository: o/r, token: gh}
suites:
  unit: {tag: slice-unit, run_slice: ci/unit-slice.yml}
runs:
  pr:
    trigger: {pull_requests: {base: main}}
    compare: merged_target
    select: affected
    suites: {unit: {}}
  main:
    trigger: {branch: main, continuous: true}
    compare: last_passed
    select: affected
    suites: {unit: {}}
  train:
    trigger: {train: {run: main, size: 2, labels: [train], green: pr}}
    compare: merged_target
    select: affected
    suites: {unit: {}}
`

// fakeHost is a forge of pull requests in a bare repository's branches pr-<n>.
type fakeHost struct {
	mu       sync.Mutex
	changes  map[string]plugin.Change
	statuses map[string]map[string]report.CommitStatus
	closed   map[string]string
	// posts counts the statuses set, by commit and context
	posts map[string]int
}

func (f *fakeHost) Changes(_ context.Context, a plugin.ChangesArgs) ([]plugin.Change, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var out []plugin.Change

	for _, c := range f.changes {
		if _, closed := f.closed[c.ID]; !closed && c.Base == a.Base {
			out = append(out, c)
		}
	}

	return out, nil
}

func (f *fakeHost) Statuses(_ context.Context, commit string) ([]report.CommitStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var out []report.CommitStatus
	for _, s := range f.statuses[commit] {
		out = append(out, s)
	}

	return out, nil
}

// errTooLong is GitHub's refusal of a description over 140 characters.
var errTooLong = errors.New("422: description is too long (maximum is 140 characters)")

func (f *fakeHost) SetStatus(_ context.Context, commit string, st report.CommitStatus) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if utf8.RuneCountInString(st.Description) > 140 {
		return fmt.Errorf("%w: %q", errTooLong, st.Description)
	}

	if f.posts == nil {
		f.posts = map[string]int{}
	}

	f.posts[commit+" "+st.Context]++

	if f.statuses[commit] == nil {
		f.statuses[commit] = map[string]report.CommitStatus{}
	}

	f.statuses[commit][st.Context] = st

	return nil
}

func (f *fakeHost) Close(_ context.Context, change, comment string) error {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.closed[change] = comment

	return nil
}

func (f *fakeHost) status(commit, context string) report.CommitStatus {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.statuses[commit][context]
}

type world struct {
	t      *testing.T
	cfg    *config.Config
	code   string
	work   string
	store  string
	host   *fakeHost
	out    string
	now    time.Time
	stdout bytes.Buffer
}

func newWorld(t *testing.T) *world {
	t.Helper()

	cfg, err := config.Parse([]byte(trainConfig))
	if err != nil {
		t.Fatal(err)
	}

	w := &world{
		t: t, cfg: cfg, code: filepath.Join(t.TempDir(), "code.git"), work: t.TempDir(), store: storetest.Bare(t),
		host: &fakeHost{changes: map[string]plugin.Change{}, statuses: map[string]map[string]report.CommitStatus{}, closed: map[string]string{}},
		now:  time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC),
	}

	w.git("", "init", "-q", "--bare", "-b", "main", w.code)
	w.git("", "clone", "-q", w.code, w.work)
	w.commit("main", map[string]string{"a.txt": "a\n", "b.txt": "b\n"}, "first")

	return w
}

func (w *world) git(dir string, args ...string) string {
	w.t.Helper()

	cmd := exec.CommandContext(w.t.Context(), "git", args...)
	cmd.Dir = dir

	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@x", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@x",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")

	out, err := cmd.CombinedOutput()
	if err != nil {
		w.t.Fatalf("git %v: %v: %s", args, err, out)
	}

	return strings.TrimSpace(string(out))
}

// commit writes files on branch, which starts from itself when it exists, else from main, and
// pushes it.
func (w *world) commit(branch string, files map[string]string, msg string) string {
	w.t.Helper()

	if out := w.git(w.work, "ls-remote", "origin", "refs/heads/"+branch); out != "" {
		w.git(w.work, "fetch", "-q", "origin", branch)
		w.git(w.work, "checkout", "-q", "-B", branch, "FETCH_HEAD")
	} else if branch != "main" {
		w.git(w.work, "fetch", "-q", "origin", "main")
		w.git(w.work, "checkout", "-q", "-B", branch, "FETCH_HEAD")
	} else {
		w.git(w.work, "checkout", "-q", "--orphan", branch)
	}

	for name, body := range files {
		if err := os.WriteFile(filepath.Join(w.work, name), []byte(body), 0o600); err != nil {
			w.t.Fatal(err)
		}
	}

	w.git(w.work, "add", "-A")
	w.git(w.work, "commit", "-q", "-m", msg)
	w.git(w.work, "push", "-q", "origin", "HEAD:refs/heads/"+branch)

	return w.git(w.work, "rev-parse", "HEAD")
}

func (w *world) tip(branch string) string {
	w.t.Helper()

	out := w.git("", "--git-dir", w.code, "rev-parse", "refs/heads/"+branch)

	return out
}

// pr opens pull request n, labelled for trains and green on its own run.
func (w *world) pr(n int, files map[string]string) string {
	w.t.Helper()

	head := w.commit(fmt.Sprintf("pr-%d", n), files, fmt.Sprintf("work %d", n))
	id := fmt.Sprintf("pr-%d", n)

	w.host.changes[id] = plugin.Change{
		ID: id, Number: n, Base: "main", Head: head, HeadBranch: id, Labels: []string{"train"}, From: plugin.FromSame,
		Title: fmt.Sprintf("feat: work %d", n), Author: &plugin.Person{Name: fmt.Sprintf("author%d", n), Email: fmt.Sprintf("author%d@x", n)},
	}
	w.host.statuses[head] = map[string]report.CommitStatus{"pipelinegen/pr": {State: "success", Context: "pipelinegen/pr"}}

	return head
}

func (w *world) trainer() *Trainer {
	w.out = w.t.TempDir()

	return &Trainer{
		Config: w.cfg, Run: "train", Store: storetest.Open(w.t, w.store), Host: w.host,
		Remote: w.code, Work: w.t.TempDir(), Out: w.out, Stdout: &w.stdout, Now: func() time.Time { return w.now },
		Everything: func(ctx context.Context, dir, base, head string) (string, error) {
			out, err := exec.CommandContext(ctx, "git", "-C", dir, "diff", "--name-only", base, head).Output()
			if err != nil {
				return "", fmt.Errorf("diff: %w", err)
			}

			if slices.Contains(strings.Fields(string(out)), "everything.txt") {
				return "everything.txt changed", nil
			}

			return "", nil
		},
	}
}

func (w *world) step() {
	w.t.Helper()

	if err := w.trainer().Step(w.t.Context()); err != nil {
		w.t.Fatalf("step: %v\n%s", err, w.stdout.String())
	}
}

func (w *world) state() State {
	w.t.Helper()

	st, err := readState(w.t.Context(), storetest.Open(w.t, w.store), "train")
	if err != nil {
		w.t.Fatal(err)
	}

	return st
}

// ran records the run of id as passed or not, as the run's own steps would.
func (w *world) ran(id report.ID, passed bool) {
	w.t.Helper()

	ctx := w.t.Context()
	r := &report.Reporter{Config: w.cfg, ID: id, Store: storetest.Open(w.t, w.store), GitHub: report.Nowhere{}, Throttle: -1}

	plan := `{"base": "` + strings.Repeat("0", 40) + `", "head": "` + id.Commit + `", "suites": [{"suite": "unit", "selected": [{"label": "//a:unit"}], "untouched": [], "whole_suite": []}]}`
	if id.Proposed {
		plan = `{"base": "` + strings.Repeat("0", 40) + `", "head": "` + strings.Repeat("9", 40) + `", "merged": "` + id.Commit + `", "suites": [{"suite": "unit", "selected": [{"label": "//a:unit"}], "untouched": [], "whole_suite": []}]}`
	}

	if err := report.WritePlan(ctx, r.Store, id, []byte(plan)); err != nil {
		w.t.Fatal(err)
	}

	if err := r.Start(ctx); err != nil {
		w.t.Fatal(err)
	}

	result := filepath.Join(w.t.TempDir(), "result.json")
	if err := os.WriteFile(result, fmt.Appendf(nil, `{"passed": %v}`, passed), 0o600); err != nil {
		w.t.Fatal(err)
	}

	if _, err := r.Slice(ctx, report.SliceEvent{Suite: "unit", Slice: "a.unit", Label: "//a:unit", Result: result}); err != nil {
		w.t.Fatal(err)
	}

	if _, err := r.Suite(ctx, "unit"); err != nil {
		w.t.Fatal(err)
	}

	if _, err := r.Finish(ctx); err != nil {
		w.t.Fatal(err)
	}

	state := "failure"
	if passed {
		state = "success"
	}

	// the run's own statuses, as its reporter posts them on the commit
	for _, c := range []string{"pipelinegen/" + id.Run, "pipelinegen/" + id.Run + "/unit"} {
		if err := w.host.SetStatus(ctx, id.Commit, report.CommitStatus{State: state, Context: c, Description: "1 slice"}); err != nil {
			w.t.Fatal(err)
		}
	}
}

func (w *world) mainRan(commit string) {
	w.ran(report.ID{Run: "main", Change: "main", Commit: commit}, true)
}

func (w *world) handedOff(kind string, c *Candidate) runs.Change {
	w.t.Helper()

	ch, err := runs.ReadRunFile(filepath.Join(w.out, kind, c.Change(), runs.RunFile))
	if err != nil {
		w.t.Fatalf("no %s hand-off: %v\n%s", kind, err, w.stdout.String())
	}

	return ch
}

func TestATrainLandsItsPullRequestsAsCommitsOfTheirOwn(t *testing.T) {
	w := newWorld(t)
	base := w.tip("main")
	w.mainRan(base)

	w.pr(1, map[string]string{"a.txt": "a1\n"})
	w.pr(2, map[string]string{"b.txt": "b2\n"})
	w.pr(3, map[string]string{"c.txt": "c3\n"})

	w.step()

	st := w.state()
	c := st.Train

	if c == nil || c.N != 1 || c.Try != 1 || c.Base != base || len(c.Members) != 2 || c.Members[0].Number != 1 || c.Members[1].Number != 2 {
		t.Fatalf("a train of the two oldest: %+v\n%s", c, w.stdout.String())
	}

	if !strings.Contains(w.stdout.String(), "waits for a later train: the train holds 2 already, its size\n") {
		t.Errorf("no word on why pr-3 waits:\n%s", w.stdout.String())
	}

	ch := w.handedOff(PlanDir, c)
	if ch.Run != "train" || ch.ID != "train-1" || ch.Commit != c.Commit || ch.BaseCommit != base || ch.Train != 1 || !ch.Proposed() || ch.Branch != c.Branch {
		t.Errorf("the hand-off: %+v", ch)
	}

	if got := w.tip(c.Branch); got != c.Commit {
		t.Errorf("the candidate's branch is at %s, not %s", got, c.Commit)
	}

	log := w.git("", "--git-dir", w.code, "log", "--format=%an <%ae> %s", base+".."+c.Commit)
	if want := "author2 <author2@x> feat: work 2\nauthor1 <author1@x> feat: work 1"; log != want {
		t.Errorf("the candidate's commits:\n%s\nwant\n%s", log, want)
	}

	// the title alone: no body, no trailer
	if msg := w.git("", "--git-dir", w.code, "log", "-1", "--format=%B", c.Commit); msg != "feat: work 2" {
		t.Errorf("the commit's whole message: %q", msg)
	}

	if got := w.git("", "--git-dir", w.code, "show", c.Commit+":a.txt") + w.git("", "--git-dir", w.code, "show", c.Commit+":b.txt"); got != "a1b2" {
		t.Errorf("the candidate's tree: %q", got)
	}

	// its run hasn't planned it yet
	w.step()

	if st := w.state(); st.Train == nil || st.Train.Try != 1 || !strings.Contains(w.stdout.String(), "being planned") {
		t.Fatalf("waits for its run: %+v\n%s", st.Train, w.stdout.String())
	}

	w.ran(c.ID("train"), true)
	w.step()

	if got := w.tip("main"); got != c.Commit {
		t.Fatalf("main is at %s, not the candidate %s\n%s", got, c.Commit, w.stdout.String())
	}

	st = w.state()
	if st.Train != nil || st.Next != 2 {
		t.Errorf("the train ended: %+v", st)
	}

	if state, err := report.RunState(t.Context(), storetest.Open(t, w.store), w.cfg, report.ID{Run: "main", Change: "main", Commit: c.Commit}); err != nil || state != "success" {
		t.Errorf("run main at the landed commit is the train's: %q %v", state, err)
	}

	if s := w.host.status(c.Commit, "pipelinegen/main"); s.State != "success" || !strings.HasPrefix(s.Description, "train 1: ") {
		t.Errorf("main's status on the landed commit: %+v", s)
	}

	if s := w.host.status(c.Commit, "pipelinegen/main/unit"); s.State != "success" {
		t.Errorf("main's suite status on the landed commit: %+v", s)
	}

	for _, id := range []string{"pr-1", "pr-2"} {
		if got := w.host.closed[id]; !strings.Contains(got, "Landed on main as ") || !strings.Contains(got, "by train 1") {
			t.Errorf("%s closed with %q", id, got)
		}
	}

	if _, open := w.host.closed["pr-3"]; open {
		t.Error("pr-3 waits for the next train")
	}

	if out := w.git("", "--git-dir", w.code, "branch", "--list", "pipelinegen/*"); out != "" {
		t.Errorf("the candidate's branch is gone: %q", out)
	}

	// the next train takes the third, on the landed tip
	w.step()

	if st := w.state(); st.Train == nil || st.Train.N != 2 || st.Train.Base != c.Commit || len(st.Train.Members) != 1 || st.Train.Members[0].Number != 3 {
		t.Errorf("the next train: %+v", st.Train)
	}
}

func TestARedTrainTriesFewerAndLeavesALoneFailure(t *testing.T) {
	w := newWorld(t)
	w.mainRan(w.tip("main"))

	head1 := w.pr(1, map[string]string{"a.txt": "a1\n"})
	w.pr(2, map[string]string{"b.txt": "b2\n"})

	w.step()
	first := w.state().Train
	w.ran(first.ID("train"), false)

	w.step()

	second := w.state().Train
	if second == nil || second.N != 1 || second.Try != 2 || len(second.Members) != 1 || second.Members[0].Number != 1 {
		t.Fatalf("a red train of two tries the first again: %+v\n%s", second, w.stdout.String())
	}

	if w.handedOff(PlanDir, second).Commit != second.Commit {
		t.Error("the second try is handed to the run")
	}

	w.ran(second.ID("train"), false)
	w.step()

	st := w.state()
	if st.Train != nil || st.Left[leftKey("pr-1", head1)] == "" {
		t.Fatalf("a lone failure is left at its head: %+v\n%s", st, w.stdout.String())
	}

	if s := w.host.status(head1, "pipelinegen/train"); s.State != "failure" || !strings.Contains(s.Description, "failed in train 1") {
		t.Errorf("the left pull request's status: %+v", s)
	}

	// the next train takes the second; the first stays left until it is pushed again
	w.step()

	if st := w.state(); st.Train == nil || len(st.Train.Members) != 1 || st.Train.Members[0].Number != 2 {
		t.Errorf("the next train: %+v\n%s", st.Train, w.stdout.String())
	}
}

func TestATrainLeavesWhatDoesntApplyAndRunsEverythingAlone(t *testing.T) {
	w := newWorld(t)
	w.mainRan(w.tip("main"))

	w.commit("main", map[string]string{"a.txt": "main moved\n"}, "moved")
	w.mainRan(w.tip("main"))

	conflict := w.git(w.work, "rev-parse", "HEAD~1")
	w.git(w.work, "checkout", "-q", "-B", "pr-1", conflict)
	w.git(w.work, "push", "-q", "origin", "pr-1")
	head1 := w.pr(1, map[string]string{"a.txt": "a1\n"})

	w.pr(2, map[string]string{"everything.txt": "x\n"})
	w.pr(3, map[string]string{"c.txt": "c3\n"})

	w.step()

	st := w.state()
	if why := st.Left[leftKey("pr-1", head1)]; !strings.Contains(why, "doesn't apply") {
		t.Errorf("a pull request that conflicts is left: %q\n%s", why, w.stdout.String())
	}

	if c := st.Train; c == nil || len(c.Members) != 1 || c.Members[0].Number != 2 {
		t.Fatalf("one that runs everything goes alone: %+v", c)
	}

	if !regexp.MustCompile(`train: #3 [0-9a-f]{12} waits for a later train: #2 selects every slice \(.+\) and goes alone\n`).MatchString(w.stdout.String()) {
		t.Errorf("no word on why pr-3 waits:\n%s", w.stdout.String())
	}

	// while the train is in flight, each step names who waits for it
	w.step()

	if !strings.Contains(w.stdout.String(), "; #3 waits for it to end\n") {
		t.Errorf("the train in flight doesn't name pr-3:\n%s", w.stdout.String())
	}

	w.ran(st.Train.ID("train"), true)
	w.step()

	// landed and promoted: main passed at the new tip, and the next train grows from it
	w.step()

	if c := w.state().Train; c == nil || len(c.Members) != 1 || c.Members[0].Number != 3 {
		t.Errorf("the rest in the next train: %+v\n%s", c, w.stdout.String())
	}
}

func TestATrainBuildsAgainWhenItsPullRequestsOrTheBranchMove(t *testing.T) {
	w := newWorld(t)
	w.mainRan(w.tip("main"))

	w.pr(1, map[string]string{"a.txt": "a1\n"})
	w.pr(2, map[string]string{"b.txt": "b2\n"})

	w.step()

	// pr-2 is pushed again: the train goes on without it
	w.pr(2, map[string]string{"b.txt": "b2 again\n"})
	w.step()

	c := w.state().Train
	if c == nil || c.Try != 2 || len(c.Members) != 1 || c.Members[0].Number != 1 {
		t.Fatalf("a pull request that moved on leaves the train: %+v\n%s", c, w.stdout.String())
	}

	// the branch moves while the candidate runs: a green one is built again on it
	w.ran(c.ID("train"), true)
	w.commit("main", map[string]string{"z.txt": "z\n"}, "elsewhere")
	tip := w.tip("main")

	w.step()

	again := w.state().Train
	if again == nil || again.Try != 3 || again.Base != tip || w.tip("main") != tip {
		t.Fatalf("a green candidate of an old tip is built again: %+v\n%s", again, w.stdout.String())
	}

	// the branch run never passed at the new tip: the train lands, and main plans the commit itself
	w.ran(again.ID("train"), true)
	w.step()

	if w.tip("main") != again.Commit {
		t.Fatalf("landed: %s\n%s", w.tip("main"), w.stdout.String())
	}

	if state, err := report.RunState(t.Context(), storetest.Open(t, w.store), w.cfg, report.ID{Run: "main", Change: "main", Commit: again.Commit}); err != nil || state != "" {
		t.Errorf("run main didn't pass at the base, so it plans the landed commit itself: %q %v", state, err)
	}

	if want := fmt.Sprintf("train 1: run main never ran at %s, so it plans %s itself\n", short(tip), short(again.Commit)); !strings.Contains(w.stdout.String(), want) {
		t.Errorf("want %q:\n%s", want, w.stdout.String())
	}
}

// mainStarted plans run main at a commit and starts its round, which runs on.
func (w *world) mainStarted(commit string) {
	w.t.Helper()

	ctx := w.t.Context()
	id := report.ID{Run: "main", Change: "main", Commit: commit}
	r := &report.Reporter{Config: w.cfg, ID: id, Store: storetest.Open(w.t, w.store), GitHub: report.Nowhere{}, Throttle: -1}

	plan := `{"base": "` + strings.Repeat("0", 40) + `", "head": "` + commit + `", "suites": [{"suite": "unit", "selected": [{"label": "//a:unit"}], "untouched": [], "whole_suite": []}]}`
	if err := report.WritePlan(ctx, r.Store, id, []byte(plan)); err != nil {
		w.t.Fatal(err)
	}

	if err := r.Start(ctx); err != nil {
		w.t.Fatal(err)
	}
}

// A train that lands on a base whose run still goes is the branch run's at once, so the branch run runs
// it no second time; the landed commit is marked to count as passed only once the base has passed.
func TestATrainOnABaseStillRunningPromotesAndMarksItsBase(t *testing.T) {
	w := newWorld(t)
	base := w.tip("main")
	w.mainStarted(base)

	w.pr(1, map[string]string{"a.txt": "a1\n"})
	w.step()

	c := w.state().Train
	if c == nil || c.Base != base {
		t.Fatalf("a train on the tip whose run is still going: %+v\n%s", c, w.stdout.String())
	}

	w.ran(c.ID("train"), true)
	w.step()

	if w.tip("main") != c.Commit {
		t.Fatalf("landed: %s\n%s", w.tip("main"), w.stdout.String())
	}

	want := fmt.Sprintf("train 1: run main is still running at %s: %s takes the train's run now, and counts as passed once %s has\n",
		short(base), short(c.Commit), short(base))
	if got := w.stdout.String(); strings.Count(got, want) != 1 {
		t.Errorf("said once that the base still runs, want %q:\n%s", want, got)
	}

	store := storetest.Open(t, w.store)
	tip := report.ID{Run: "main", Change: "main", Commit: c.Commit}

	if state, err := report.RunState(t.Context(), store, w.cfg, tip); err != nil || state != "success" {
		t.Errorf("the landed commit is the train's run: %q %v", state, err)
	}

	if marked, err := report.ReadOpenBase(t.Context(), store, tip); err != nil || marked != base {
		t.Errorf("the landed commit's open base: %q %v, want %s", marked, err, short(base))
	}
}

// A base that failed after its train was promoted leaves the promotion as it is: the step that finishes
// the train says the landed commit doesn't count as passed.
func TestABaseThatFailsAfterItsTrainLandedIsSaid(t *testing.T) {
	w := newWorld(t)
	base := w.tip("main")
	w.mainStarted(base)

	w.pr(1, map[string]string{"a.txt": "a1\n"})
	w.step()

	c := w.state().Train
	w.ran(c.ID("train"), true)

	tr := w.trainer()
	if err := tr.promote(t.Context(), c); err != nil {
		t.Fatal(err)
	}

	// the base's run, started before the train, ends failed
	r := &report.Reporter{Config: w.cfg, ID: report.ID{Run: "main", Change: "main", Commit: base}, Store: storetest.Open(t, w.store), GitHub: report.Nowhere{}, Throttle: -1}

	result := filepath.Join(t.TempDir(), "result.json")
	if err := os.WriteFile(result, []byte(`{"passed": false}`), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := r.Slice(t.Context(), report.SliceEvent{Suite: "unit", Slice: "a.unit", Label: "//a:unit", Result: result}); err != nil {
		t.Fatal(err)
	}

	if _, err := r.Suite(t.Context(), "unit"); err != nil {
		t.Fatal(err)
	}

	if _, err := r.Finish(t.Context()); err != nil {
		t.Fatal(err)
	}

	if err := tr.promote(t.Context(), c); err != nil {
		t.Fatal(err)
	}

	want := fmt.Sprintf("train 1: run main failed at %s after %s took the train's run, so %s doesn't count as passed\n", short(base), short(c.Commit), short(c.Commit))
	if !strings.Contains(w.stdout.String(), want) {
		t.Errorf("want %q:\n%s", want, w.stdout.String())
	}
}

func TestTwoStepsAtOnceMoveTheTrainOnce(t *testing.T) {
	w := newWorld(t)
	w.mainRan(w.tip("main"))
	w.pr(1, map[string]string{"a.txt": "a1\n"})

	a, b := w.trainer(), w.trainer()
	errs := make([]error, 2)

	var wg sync.WaitGroup

	for i, tr := range []*Trainer{a, b} {
		wg.Go(func() { errs[i] = tr.Step(t.Context()) })
	}

	wg.Wait()

	for _, err := range errs {
		if err != nil {
			t.Fatalf("step: %v\n%s", err, w.stdout.String())
		}
	}

	c := w.state().Train
	if c == nil || c.Try != 1 {
		t.Fatalf("one train, one try: %+v\n%s", c, w.stdout.String())
	}

	branches := strings.Fields(w.git("", "--git-dir", w.code, "for-each-ref", "--format=%(refname:short)", "refs/heads/pipelinegen/"))
	if len(branches) != 1 || branches[0] != c.Branch {
		t.Errorf("one candidate branch, the state's %s: %v", c.Branch, branches)
	}
}

func TestAnErroredRunGoesAgainAndAPullRequestThatMeetsAnotherWaits(t *testing.T) {
	w := newWorld(t)
	w.mainRan(w.tip("main"))

	w.pr(1, map[string]string{"c.txt": "one\n"})
	w.pr(2, map[string]string{"c.txt": "two\n"})
	w.pr(3, map[string]string{"d.txt": "d3\n"})

	w.step()

	c := w.state().Train
	if c == nil || len(c.Members) != 2 || c.Members[0].Number != 1 || c.Members[1].Number != 3 {
		t.Fatalf("pr-2 meets pr-1 alone, and waits: %+v\n%s", c, w.stdout.String())
	}

	if !strings.Contains(w.stdout.String(), "waits for a later train: it conflicts with a pull request before it in this train\n") {
		t.Errorf("no word on why pr-2 waits:\n%s", w.stdout.String())
	}

	if left := w.state().Left; len(left) != 0 {
		t.Errorf("nothing left at its head: %v", left)
	}

	// the run errs: no test failed, so the same candidate goes to its suites again
	id := c.ID("train")
	r := &report.Reporter{Config: w.cfg, ID: id, Store: storetest.Open(t, w.store), GitHub: report.Nowhere{}, Throttle: -1}

	plan := `{"head": "` + strings.Repeat("9", 40) + `", "merged": "` + id.Commit + `", "suites": [{"suite": "unit", "selected": [{"label": "//a:unit"}], "untouched": [], "whole_suite": []}]}`
	if err := report.WritePlan(t.Context(), r.Store, id, []byte(plan)); err != nil {
		t.Fatal(err)
	}

	if err := r.Start(t.Context()); err != nil {
		t.Fatal(err)
	}

	if _, err := r.Suite(t.Context(), "unit"); err != nil {
		t.Fatal(err)
	}

	if _, err := r.Finish(t.Context()); err != nil {
		t.Fatal(err)
	}

	if state, err := report.RunState(t.Context(), r.Store, w.cfg, id); err != nil || state != "error" {
		t.Fatalf("a run whose slice never ran: %q %v", state, err)
	}

	w.step()

	again := w.state().Train
	if again == nil || again.Try != 1 || again.Times != 2 || again.Commit != c.Commit {
		t.Fatalf("handed on again, not tried with fewer: %+v\n%s", again, w.stdout.String())
	}

	if w.handedOff(HandOffDir, again).Commit != c.Commit {
		t.Error("handed to its suites again")
	}
}

// erred records the candidate's run as erred: its suite ended with its slice never run, as a build that
// was stopped ends it.
func (w *world) erred(c *Candidate) {
	w.t.Helper()

	id := c.ID("train")
	r := &report.Reporter{Config: w.cfg, ID: id, Store: storetest.Open(w.t, w.store), GitHub: report.Nowhere{}, Throttle: -1}

	plan := `{"head": "` + strings.Repeat("9", 40) + `", "merged": "` + id.Commit + `", "suites": [{"suite": "unit", "selected": [{"label": "//a:unit"}], "untouched": [], "whole_suite": []}]}`
	if err := report.WritePlan(w.t.Context(), r.Store, id, []byte(plan)); err != nil {
		w.t.Fatal(err)
	}

	if err := r.Start(w.t.Context()); err != nil {
		w.t.Fatal(err)
	}

	// the store's records are stamped by the second: an end in a later one than the start before it
	time.Sleep(1100 * time.Millisecond)

	if _, err := r.Suite(w.t.Context(), "unit"); err != nil {
		w.t.Fatal(err)
	}
}

// An errored run is handed on again once for its error: until the build it went to ends its suites again,
// the run still reads as errored, and every step handing it on once more would start builds that find
// the suites held and leave the train after a few hand-offs that never ran.
func TestAnErroredRunIsHandedOnOnceForItsError(t *testing.T) {
	w := newWorld(t)
	w.mainRan(w.tip("main"))
	w.pr(1, map[string]string{"c.txt": "one\n"})

	w.step()

	c := w.state().Train
	w.erred(c)

	w.step()

	if got := w.state().Train; got == nil || got.Times != 2 || got.Errored.IsZero() {
		t.Fatalf("handed on again for its error: %+v\n%s", got, w.stdout.String())
	}

	// a step before the build it went to began
	w.now = w.now.Add(time.Minute)
	w.step()

	if got := w.state().Train; got == nil || got.Times != 2 {
		t.Fatalf("handed on a second time while its build is on its way: %+v\n%s", got, w.stdout.String())
	}

	// that build began the suite, and runs past the time a build has to begin
	time.Sleep(1100 * time.Millisecond)

	id := c.ID("train")
	if err := report.ClaimBegan(t.Context(), storetest.Open(t, w.store), id, "unit", report.AnyBegan, report.Began{}); err != nil {
		t.Fatal(err)
	}

	w.now = w.now.Add(time.Hour)
	w.step()

	if got := w.state().Train; got == nil || got.Times != 2 {
		t.Fatalf("handed on again while its suites run again: %+v\n%s", got, w.stdout.String())
	}

	if !strings.Contains(w.stdout.String(), "its run errored and its suites run again") {
		t.Errorf("no word that its suites run again:\n%s", w.stdout.String())
	}

	// that build errs too: a new error, handed on again
	time.Sleep(1100 * time.Millisecond)

	r := &report.Reporter{Config: w.cfg, ID: id, Store: storetest.Open(t, w.store), GitHub: report.Nowhere{}, Throttle: -1}
	if _, err := r.Suite(t.Context(), "unit"); err != nil {
		t.Fatal(err)
	}

	w.step()

	if got := w.state().Train; got == nil || got.Times != 3 {
		t.Fatalf("not handed on for its new error: %+v\n%s", got, w.stdout.String())
	}
}

// A candidate handed on again for its errored run whose build never began is handed on once more after
// the time a build has to begin.
func TestAnErroredRunWhoseBuildNeverBeganIsHandedOnAgain(t *testing.T) {
	w := newWorld(t)
	w.mainRan(w.tip("main"))
	w.pr(1, map[string]string{"c.txt": "one\n"})

	w.step()
	w.erred(w.state().Train)
	w.step()

	w.now = w.now.Add(time.Hour)
	w.step()

	if got := w.state().Train; got == nil || got.Times != 3 || !strings.Contains(w.stdout.String(), "nothing began in 1h0m0s after its run errored") {
		t.Fatalf("not handed on once more: %+v\n%s", got, w.stdout.String())
	}
}

// A build that began the candidate's suite late, long after its hand-off, has the suite's own time from
// its start: the train hands the candidate on only once that start is further back than the suite's
// limit and the time a suite has to begin.
func TestALateStartedBuildHasItsSuitesTimeFromItsStart(t *testing.T) {
	w := newWorld(t)
	w.mainRan(w.tip("main"))
	w.pr(1, map[string]string{"c.txt": "one\n"})

	w.step()

	c := w.state().Train
	handed := w.now

	// the build began the suite three hours after the hand-off, by the same clock as the train's
	w.now = handed.Add(3 * time.Hour)

	store := storetest.Open(t, w.store)
	store.Clock = func() time.Time { return w.now }

	if err := report.ClaimBegan(t.Context(), store, c.ID("train"), "unit", report.AnyBegan, report.Began{}); err != nil {
		t.Fatal(err)
	}

	w.now = handed.Add(4 * time.Hour)
	w.step()

	if got := w.state().Train; got == nil || got.Times != 1 {
		t.Fatalf("handed on an hour into a suite of two: %+v\n%s", got, w.stdout.String())
	}

	w.now = handed.Add(3*time.Hour + 131*time.Minute)
	w.step()

	if got := w.state().Train; got == nil || got.Times != 2 || !strings.Contains(w.stdout.String(), "its suites began and never ended") {
		t.Fatalf("not handed on past the suite's limit from its start: %+v\n%s", got, w.stdout.String())
	}
}

// A build that beats holds the candidate past its suite's limit from its start while it beats, and is
// lost once its beat has been silent for the suite's heartbeat.
func TestABeatingBuildIsLostOnlyOnceItsBeatGoesSilent(t *testing.T) {
	w := newWorld(t)
	w.mainRan(w.tip("main"))
	w.pr(1, map[string]string{"c.txt": "one\n"})

	w.step()

	c := w.state().Train
	handed := w.now

	store := storetest.Open(t, w.store)
	store.Clock = func() time.Time { return w.now }

	w.now = handed.Add(5 * time.Minute)

	if err := report.ClaimBegan(t.Context(), store, c.ID("train"), "unit", report.AnyBegan, report.Began{}); err != nil {
		t.Fatal(err)
	}

	// still beating well past the suite's limit and the time to begin from its start
	w.now = handed.Add(200 * time.Minute)

	if err := report.WriteBeat(t.Context(), store, c.ID("train"), "unit", "build-1"); err != nil {
		t.Fatal(err)
	}

	w.step()

	if got := w.state().Train; got == nil || got.Times != 1 {
		t.Fatalf("handed on while its build beats: %+v\n%s", got, w.stdout.String())
	}

	// its beat silent for the suite's heartbeat
	w.now = handed.Add(216 * time.Minute)
	w.step()

	if got := w.state().Train; got == nil || got.Times != 2 || !strings.Contains(w.stdout.String(), "its suites began and never ended") {
		t.Fatalf("not handed on once its beat went silent: %+v\n%s", got, w.stdout.String())
	}
}

// ranSlices records the candidate's run of two slices, a.unit and b.unit, the second selected for b.txt,
// each passed or not.
func (w *world) ranSlices(id report.ID, results map[string]bool) {
	w.t.Helper()

	r := w.slicesRan(id, storetest.Open(w.t, w.store), results)

	if _, err := r.Suite(w.t.Context(), "unit"); err != nil {
		w.t.Fatal(err)
	}

	if _, err := r.Finish(w.t.Context()); err != nil {
		w.t.Fatal(err)
	}
}

// slicesRan records what ranSlices does short of the suite's end: the slices of results, each passed or
// not, as a build leaves them that was lost before it ended the suite.
func (w *world) slicesRan(id report.ID, store *gitstore.Store, results map[string]bool) *report.Reporter {
	w.t.Helper()

	ctx := w.t.Context()
	r := &report.Reporter{Config: w.cfg, ID: id, Store: store, GitHub: report.Nowhere{}, Throttle: -1}

	plan := `{"head": "` + strings.Repeat("9", 40) + `", "merged": "` + id.Commit + `", "suites": [{"suite": "unit", ` +
		`"selected": [{"name": "a.unit", "label": "//a:unit"}, {"name": "b.unit", "label": "//b:unit"}], ` +
		`"reasons": {"//a:unit": [{"kind": "target", "what": "//:a.txt"}], "//b:unit": [{"kind": "target", "what": "//:b.txt"}]}, ` +
		`"untouched": [], "whole_suite": []}]}`
	if err := report.WritePlan(ctx, r.Store, id, []byte(plan)); err != nil {
		w.t.Fatal(err)
	}

	if err := r.Start(ctx); err != nil {
		w.t.Fatal(err)
	}

	for _, slice := range slices.Sorted(maps.Keys(results)) {
		result := filepath.Join(w.t.TempDir(), "result.json")
		if err := os.WriteFile(result, fmt.Appendf(nil, `{"passed": %v}`, results[slice]), 0o600); err != nil {
			w.t.Fatal(err)
		}

		if _, err := r.Slice(ctx, report.SliceEvent{Suite: "unit", Slice: slice, Label: "//" + slice[:1] + ":unit", Result: result}); err != nil {
			w.t.Fatal(err)
		}
	}

	return r
}

// A build lost after a slice of the candidate's run failed leaves a failure: the train counts the try
// red and leaves the pull request, where handing it on would run the failing test again and a pass on
// the second try would land it.
func TestALostBuildWithAFailedSliceIsARedTry(t *testing.T) {
	w := newWorld(t)
	w.mainRan(w.tip("main"))
	head := w.pr(1, map[string]string{"b.txt": "b1\n"})

	w.step()

	c := w.state().Train
	handed := w.now

	store := storetest.Open(t, w.store)
	store.Clock = func() time.Time { return w.now }

	// the build begins the suite and b.unit fails; then its worker is lost before a.unit ends
	w.now = handed.Add(5 * time.Minute)

	if err := report.ClaimBegan(t.Context(), store, c.ID("train"), "unit", report.AnyBegan, report.Began{}); err != nil {
		t.Fatal(err)
	}

	w.slicesRan(c.ID("train"), store, map[string]bool{"b.unit": false})

	w.now = handed.Add(140 * time.Minute)
	w.step()

	st := w.state()
	if st.Train != nil && st.Train.Times > 1 {
		t.Fatalf("handed on again, its failed slice to run again: %+v\n%s", st.Train, w.stdout.String())
	}

	if why := st.Left[leftKey("pr-1", head)]; !strings.Contains(why, "unit b.unit failed; its build was lost before its suites ended") {
		t.Fatalf("not left for its failed slice: %q\n%s", why, w.stdout.String())
	}
}

// A build lost while a slice of the candidate's run ran past its suite's time limit leaves it to a
// person: no build is dealt a running slice again, so the train counts the try red and leaves the pull
// request, never running it on its own.
func TestALostBuildWithASliceRunningPastItsLimitIsARedTry(t *testing.T) {
	w := newWorld(t)
	w.mainRan(w.tip("main"))
	head := w.pr(1, map[string]string{"b.txt": "b1\n"})

	w.step()

	c := w.state().Train
	handed := w.now

	store := storetest.Open(t, w.store)
	store.Clock = func() time.Time { return w.now }

	// the build begins the suite and b.unit starts; then its worker is lost
	w.now = handed.Add(5 * time.Minute)

	if err := report.ClaimBegan(t.Context(), store, c.ID("train"), "unit", report.AnyBegan, report.Began{}); err != nil {
		t.Fatal(err)
	}

	r := w.slicesRan(c.ID("train"), store, nil)
	if _, err := r.Slice(t.Context(), report.SliceEvent{Suite: "unit", Slice: "b.unit", Label: "//b:unit", Running: true}); err != nil {
		t.Fatal(err)
	}

	w.now = handed.Add(140 * time.Minute)
	w.step()

	st := w.state()
	if st.Train != nil && st.Train.Times > 1 {
		t.Fatalf("handed on again, its running slice to no build: %+v\n%s", st.Train, w.stdout.String())
	}

	if why := st.Left[leftKey("pr-1", head)]; !strings.Contains(why, "unit b.unit lost while running") {
		t.Fatalf("not left for its slice lost while running: %q\n%s", why, w.stdout.String())
	}
}

// A run that errored beside a failed slice is red: its slices without a result are run again only with
// the failing one, and a pass on the second try would land it.
func TestAnErroredRunWithAFailedSliceIsARedTry(t *testing.T) {
	w := newWorld(t)
	w.mainRan(w.tip("main"))
	head := w.pr(1, map[string]string{"b.txt": "b1\n"})

	w.step()

	c := w.state().Train

	// b.unit fails and a.unit never says how it ended: the suite's end reads errored
	r := w.slicesRan(c.ID("train"), storetest.Open(t, w.store), map[string]bool{"b.unit": false})

	time.Sleep(1100 * time.Millisecond)

	if _, err := r.Suite(t.Context(), "unit"); err != nil {
		t.Fatal(err)
	}

	w.step()

	st := w.state()
	if st.Train != nil && st.Train.Times > 1 {
		t.Fatalf("handed on again for its error, its failed slice to run again: %+v\n%s", st.Train, w.stdout.String())
	}

	if why := st.Left[leftKey("pr-1", head)]; !strings.Contains(why, "failed in train") {
		t.Fatalf("not left for its failed slice: %q\n%s", why, w.stdout.String())
	}
}

func TestARedTrainLeavesThePullRequestItsFailuresPointAt(t *testing.T) {
	w := newWorld(t)
	w.mainRan(w.tip("main"))

	w.pr(1, map[string]string{"a.txt": "a1\n"})
	head2 := w.pr(2, map[string]string{"b.txt": "b2\n"})

	w.step()

	c := w.state().Train
	w.ranSlices(c.ID("train"), map[string]bool{"a.unit": true, "b.unit": false})

	w.step()

	st := w.state()
	if st.Train == nil || st.Train.Try != 2 || len(st.Train.Members) != 1 || st.Train.Members[0].Number != 1 {
		t.Fatalf("the rest go again: %+v\n%s", st.Train, w.stdout.String())
	}

	if why := st.Left[leftKey("pr-2", head2)]; !strings.Contains(why, "failed in train 1: unit b.unit") {
		t.Errorf("the pull request whose change the failed slice was selected for is left: %q", why)
	}

	if s := w.host.status(head2, "pipelinegen/train"); s.State != "failure" || !strings.Contains(s.Description, "unit b.unit") {
		t.Errorf("its status: %+v", s)
	}
}

// A left pull request whose label comes off while a train runs is let go at once, so putting the label
// back before that train ends brings it into the next one.
func TestALeftPullRequestRelabelledDuringATrainJoinsTheNext(t *testing.T) {
	w := newWorld(t)
	w.mainRan(w.tip("main"))

	w.pr(1, map[string]string{"a.txt": "a1\n"})
	head2 := w.pr(2, map[string]string{"b.txt": "b2\n"})

	w.step()
	w.ranSlices(w.state().Train.ID("train"), map[string]bool{"a.unit": true, "b.unit": false})
	w.step()

	if _, left := w.state().Left[leftKey("pr-2", head2)]; !left {
		t.Fatalf("the failing pull request is left: %+v\n%s", w.state(), w.stdout.String())
	}

	labelled := w.host.changes["pr-2"]
	unlabelled := labelled
	unlabelled.Labels = nil
	w.host.changes["pr-2"] = unlabelled

	w.step()

	if st := w.state(); st.Train == nil || st.Train.Try != 2 {
		t.Fatalf("the second try still runs: %+v\n%s", st.Train, w.stdout.String())
	} else if _, left := st.Left[leftKey("pr-2", head2)]; left {
		t.Fatalf("a step while the train runs lets the unlabelled pull request go: %+v\n%s", st.Left, w.stdout.String())
	}

	w.host.changes["pr-2"] = labelled

	second := w.state().Train
	w.ran(second.ID("train"), true)
	w.step()
	w.step()

	if st := w.state(); st.Train == nil || st.Train.N != 2 || len(st.Train.Members) != 1 || st.Train.Members[0].Number != 2 {
		t.Errorf("the relabelled pull request joins the next train: %+v\n%s", st.Train, w.stdout.String())
	}
}

// A pull request whose title may not land joins no train and is told so once; renamed, it joins.
func TestATitleThatMayNotLandKeepsItsPullRequestOut(t *testing.T) {
	w := newWorld(t)
	w.mainRan(w.tip("main"))
	w.cfg.Runs["train"].Trigger.Train.Titles = &config.TrainTitles{Match: `^(feat|fix)(\(.+\))?: \S`, Max: 30}

	w.pr(1, map[string]string{"a.txt": "a1\n"})
	head := w.pr(2, map[string]string{"b.txt": "b2\n"})
	w.pr(3, map[string]string{"c.txt": "c3\n"})

	long := w.host.changes["pr-3"]
	long.Title = "feat: a title far longer than thirty characters"
	w.host.changes["pr-3"] = long

	bad := w.host.changes["pr-2"]
	bad.Title = "Work two"
	w.host.changes["pr-2"] = bad

	w.step()

	c := w.state().Train
	if c == nil || len(c.Members) != 1 || c.Members[0].Number != 1 {
		t.Fatalf("a train of #1 alone: %+v\n%s", c, w.stdout.String())
	}

	if s := w.host.status(head, "pipelinegen/train"); s.State != plugin.StateFailure || !strings.Contains(s.Description, "doesn't match train.titles.match") {
		t.Errorf("#2's status: %+v", s)
	}

	if s := w.host.status(long.Head, "pipelinegen/train"); s.State != plugin.StateFailure || !strings.Contains(s.Description, "47 characters, more than train.titles.max (30)") {
		t.Errorf("#3's status: %+v", s)
	}

	// the train in flight lands; the next step starts another, and says nothing again
	w.ran(c.ID("train"), true)
	w.step()
	w.step()

	if n := strings.Count(w.stdout.String(), "rename the pull request"); n != 2 {
		t.Errorf("refusals said %d times, not once each:\n%s", n, w.stdout.String())
	}

	if st := w.state(); st.Train != nil {
		t.Fatalf("no train without a title that may land: %+v", st.Train)
	}

	bad.Title = "fix: work two"
	w.host.changes["pr-2"] = bad

	w.step()

	if c := w.state().Train; c == nil || len(c.Members) != 1 || c.Members[0].Number != 2 || c.Members[0].Title != "fix: work two" {
		t.Fatalf("renamed, #2 joins: %+v\n%s", c, w.stdout.String())
	}

	if s := w.host.status(head, "pipelinegen/train"); s.State != plugin.StatePending {
		t.Errorf("#2's status once renamed: %+v", s)
	}

	if st := w.state(); len(st.Titles) != 1 {
		t.Errorf("titles kept: %v", st.Titles)
	}
}

// A train that leaves out a suite of the run it lands on posts only its suites' statuses on the landed
// commit as that run's: the run's own status waits for the suite the train left out.
func TestATrainWithFewerSuitesLandsWithoutTheRunsStatus(t *testing.T) {
	w := newWorld(t)

	text := strings.Replace(trainConfig, "unit: {tag: slice-unit, run_slice: ci/unit-slice.yml}", "unit: {tag: slice-unit, run_slice: ci/unit-slice.yml}\n  stripe: {tag: slice-stripe, run_slice: ci/stripe-slice.yml}", 1)
	text = strings.Replace(text, "select: affected\n    suites: {unit: {}}\n  train:", "select: affected\n    suites: {unit: {}, stripe: {}}\n  train:", 1)

	cfg, err := config.Parse([]byte(text))
	if err != nil {
		t.Fatal(err)
	}

	w.cfg = cfg

	base := w.tip("main")
	w.mainRan(base)
	w.pr(1, map[string]string{"a.txt": "a1\n"})

	w.step()

	c := w.state().Train
	if c == nil {
		t.Fatalf("no train:\n%s", w.stdout.String())
	}

	w.ran(c.ID("train"), true)
	w.step()

	if got := w.tip("main"); got != c.Commit {
		t.Fatalf("main is at %s, not the candidate %s\n%s", got, c.Commit, w.stdout.String())
	}

	if !strings.Contains(w.stdout.String(), "run main at "+c.Commit[:12]+" takes the train's unit (") {
		t.Errorf("the train's log:\n%s", w.stdout.String())
	}

	if state, err := report.RunState(t.Context(), storetest.Open(t, w.store), w.cfg, report.ID{Run: "main", Change: "main", Commit: c.Commit}); err != nil || state != "" {
		t.Errorf("run main plans the landed commit itself: %q %v", state, err)
	}

	if s := w.host.status(c.Commit, "pipelinegen/main"); s.State != "" {
		t.Errorf("main's status on the landed commit before stripe ran: %+v", s)
	}

	if s := w.host.status(c.Commit, "pipelinegen/main/unit"); s.State != "success" || !strings.HasPrefix(s.Description, "train 1: ") {
		t.Errorf("main's unit status on the landed commit: %+v", s)
	}

	if got := w.host.closed["pr-1"]; !strings.Contains(got, "by train 1") {
		t.Errorf("pr-1 closed with %q", got)
	}
}

// A pull request that changes a file the branch changed too since it left it, without a conflict, goes
// in as the three-way merge its run tested. The step's repository holds no files, so the merge fetches
// both sides' copies from the remote, with the read token as every fetch has it.
func TestAPullRequestTouchingAFileTheBranchChangedGoesInAsAMerge(t *testing.T) {
	w := newWorld(t)

	// the remote serves the files a merge asks for later
	w.git("", "--git-dir", w.code, "config", "uploadpack.allowFilter", "true")
	w.git("", "--git-dir", w.code, "config", "uploadpack.allowAnySHA1InWant", "true")

	w.commit("main", map[string]string{"a.txt": "one\ntwo\nthree\nfour\nfive\n"}, "lines")
	w.mainRan(w.tip("main"))

	head := w.pr(1, map[string]string{"a.txt": "ONE\ntwo\nthree\nfour\nfive\n"})

	w.commit("main", map[string]string{"a.txt": "one\ntwo\nthree\nfour\nFIVE\n"}, "main moved")
	w.mainRan(w.tip("main"))

	// the remote answers only with the read token's environment, as an https remote with a token does
	const remote = "https://code.invalid/code.git"

	auth := runs.Auth{Env: []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=url." + w.code + ".insteadOf", "GIT_CONFIG_VALUE_0=" + remote}}

	tr := w.trainer()
	tr.Remote, tr.Read, tr.Land = remote, auth, auth

	// the step runs in CI images whose git may be as old as 2.38: merge-tree there knows --write-tree
	// and not --merge-base (2.40), and refuses it with exit 129
	oldGit(t, "--merge-base")

	if err := tr.Step(t.Context()); err != nil {
		t.Fatalf("step: %v\n%s", err, w.stdout.String())
	}

	st := w.state()
	if why, left := st.Left[leftKey("pr-1", head)]; left {
		t.Fatalf("a pull request that merges cleanly is left: %q\n%s", why, w.stdout.String())
	}

	c := st.Train
	if c == nil || len(c.Members) != 1 || c.Members[0].Number != 1 {
		t.Fatalf("the train: %+v\n%s", c, w.stdout.String())
	}

	w.git(w.work, "fetch", "-q", "origin", c.Members[0].Commit)

	if got := w.git(w.work, "show", c.Members[0].Commit+":a.txt"); got != "ONE\ntwo\nthree\nfour\nFIVE" {
		t.Errorf("the candidate's a.txt: %q", got)
	}
}

// oldGit puts a git first on PATH that refuses the merge-tree options an older git doesn't know, as that
// git does, and runs the real one otherwise.
func oldGit(t *testing.T, refused ...string) {
	t.Helper()

	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}

	var script strings.Builder

	script.WriteString("#!/bin/sh\nif [ \"$1\" = merge-tree ]; then\n  for a in \"$@\"; do\n    case \"$a\" in\n")

	for _, o := range refused {
		fmt.Fprintf(&script, "      %s|%s=*) echo \"error: unknown option \\`%s'\" >&2; exit 129 ;;\n", o, o, strings.TrimPrefix(o, "--"))
	}

	fmt.Fprintf(&script, "    esac\n  done\nfi\nexec %s \"$@\"\n", git)

	dir := t.TempDir()

	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script.String()), 0o700); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// A landing train copies its run's statuses to the branch run's with its number in front, which a
// description already at the limit has no room for: the copy is shortened to fit. A step that runs
// the copy again posts nothing that is already there.
func TestATrainCopiesAStatusAtTheLimitShortenedAndOnlyOnce(t *testing.T) {
	w := newWorld(t)
	base := w.tip("main")
	w.mainRan(base)
	w.pr(1, map[string]string{"a.txt": "a1\n"})

	w.step()

	c := w.state().Train
	if c == nil {
		t.Fatalf("no train:\n%s", w.stdout.String())
	}

	w.ran(c.ID("train"), true)

	long := strings.Repeat("slices left out ", 9)[:140]
	if err := w.host.SetStatus(t.Context(), c.Commit, report.CommitStatus{State: "success", Context: "pipelinegen/train/unit", Description: long}); err != nil {
		t.Fatal(err)
	}

	w.step()

	if got := w.tip("main"); got != c.Commit {
		t.Fatalf("main is at %s, not the candidate %s\n%s", got, c.Commit, w.stdout.String())
	}

	s := w.host.status(c.Commit, "pipelinegen/main/unit")
	if n := utf8.RuneCountInString(s.Description); s.State != "success" || n > 140 || !strings.HasPrefix(s.Description, "train 1: slices left out") || !strings.HasSuffix(s.Description, "…") {
		t.Errorf("main's unit status, %d characters: %+v", n, s)
	}

	before := maps.Clone(w.host.posts)

	if err := w.trainer().statuses(t.Context(), c, "main", true); err != nil {
		t.Fatal(err)
	}

	if !maps.Equal(before, w.host.posts) {
		t.Errorf("posted again what the commit already has:\nbefore %v\nafter  %v", before, w.host.posts)
	}
}
