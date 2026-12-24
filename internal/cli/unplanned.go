package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sideways-works/pipelinegen/internal/config"
	"github.com/sideways-works/pipelinegen/internal/forgeplugin"
	"github.com/sideways-works/pipelinegen/internal/gitstore"
	"github.com/sideways-works/pipelinegen/internal/report"
	"github.com/sideways-works/pipelinegen/internal/runs"
	"github.com/sideways-works/pipelinegen/plugin"
)

// The pull requests' check can order a new head behind planned ones, unseen by planning: a head to plan
// gets a checkout in <out>/plan/<number>, one to hand off again the resource's files in <out>/handoff/.
func runUnplanned(ctx context.Context, args []string, stdout io.Writer) (err error) {
	var (
		c                      common
		run, out, cache, still string
	)

	fs := flag.NewFlagSet("unplanned", flag.ContinueOnError)
	c.register(fs)
	textVar(fs, &run, "run", "", "the pull request run, by its name in the config")
	pathVar(fs, &out, "out", "sweep", "where each head's directory goes", writes)
	pathVar(fs, &cache, "cache", defaultCache(), "where the store's scratch repository waits for the next sweep", reads|writes)
	pathVar(fs, &still, "still", "", "a directory of heads an earlier sweep listed to hand on again: judge each again, removing those no longer to hand on", reads|writes)

	if err := parse(ctx, fs, args); err != nil {
		return err
	}

	start := time.Now()

	cfg, err := c.load()
	if err != nil {
		return err
	}

	// after the store's scratch repository is back in the cache.
	defer trimAfter(ctx, cfg, c.root, cache, start)

	r, ok := cfg.Runs[run]
	if !ok || r.Trigger.PullRequests == nil {
		return fmt.Errorf("%w: -run names no pull request run of the config: %q", errUsage, run)
	}

	if still != "" {
		return stillToHandOn(ctx, cfg, run, still, cache, stdout)
	}

	return sweepHeads(ctx, cfg, run, out, cache, stdout)
}

// sweepHeads lists each open head of the run that is missed or stalled into out.
func sweepHeads(ctx context.Context, cfg *config.Config, run, out, cache string, stdout io.Writer) (err error) {
	pr := cfg.Runs[run].Trigger.PullRequests
	gh := sweepHost(cfg)

	heads, err := openHeads(ctx, cfg, gh, run, pr)
	if err != nil {
		return err
	}

	store := openStore(cfg)
	store.Seed = storeSeed(cache, store.Remote)

	defer closeStore(store, &err)

	refs, err := headRecords(ctx, store, run, heads)
	if err != nil {
		return err
	}

	marks, err := sweptMarks(ctx, store, run)
	if err != nil {
		return err
	}

	sw := sweep{
		cfg: cfg, gh: gh, store: store, refs: refs, marks: marks, out: out, stdout: stdout, now: time.Now(), wait: pr.Missed(), unplanned: pr.Unplanned(),
		planning: time.Duration(cfg.PlanningLength()) * time.Minute, byForge: cfg.ChangesFromForge(),
	}

	for _, h := range heads {
		ups, taken, err := sw.take(ctx, run, h)
		if err != nil {
			return err
		}

		if taken {
			if err := sw.keep(ctx, store, h, ups...); err != nil {
				return err
			}
		}
	}

	return writeMarks(ctx, store, run, goneMarks(run, heads, marks))
}

// stillToHandOn judges again each head in dir that a sweep listed to hand on again, by the records
// as they are now, and removes the head's directory when it is no longer to hand on: a suite build
// may have begun since the sweep judged it, while the hand-off waited for a worker.
func stillToHandOn(ctx context.Context, cfg *config.Config, run, dir, cache string, stdout io.Writer) (err error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("unplanned: %w", err)
	}

	heads := make(map[string]runs.Head, len(entries))

	for _, e := range entries {
		h, err := headOfHandOff(filepath.Join(dir, e.Name()))
		if err != nil {
			return fmt.Errorf("unplanned: %s: %w", e.Name(), err)
		}

		heads[e.Name()] = h
	}

	store := openStore(cfg)
	store.Seed = storeSeed(cache, store.Remote)

	defer closeStore(store, &err)

	refs, err := headRecords(ctx, store, run, slices.Collect(maps.Values(heads)))
	if err != nil {
		return err
	}

	sw := sweep{cfg: cfg, store: store, refs: refs, now: time.Now(), wait: cfg.Runs[run].Trigger.PullRequests.Missed()}

	for _, name := range slices.Sorted(maps.Keys(heads)) {
		h := heads[name]
		if again, why, _ := sw.stalled(ctx, headID(run, h)); !again {
			if err := os.RemoveAll(filepath.Join(dir, name)); err != nil {
				return fmt.Errorf("unplanned: %w", err)
			}

			if err := say(stdout, "%s %s: %s since the sweep took it up: not handed on\n", h.Label(), short12(h.Commit), why); err != nil {
				return err
			}
		}
	}

	return nil
}

// headOfHandOff reads the head a hand-off stands for: a forge's run.json, else the pull request
// resource's version.json, as the hand-off's put leaves them.
func headOfHandOff(dir string) (runs.Head, error) {
	ch, err := runs.ReadRunFile(filepath.Join(dir, runs.RunFile))
	if err == nil {
		return runs.Head{PR: ch.PR, Change: ch.ID, Commit: ch.Commit}, nil
	}

	if !errors.Is(err, os.ErrNotExist) {
		return runs.Head{}, err
	}

	data, err := os.ReadFile(filepath.Join(dir, ".git", "resource", "version.json")) //nolint:gosec // the sweep's own hand-off
	if err != nil {
		return runs.Head{}, fmt.Errorf("hand-off: %w", err)
	}

	var v struct {
		PR     string `json:"pr"`
		Commit string `json:"commit"`
	}

	if err := json.Unmarshal(data, &v); err != nil {
		return runs.Head{}, fmt.Errorf("version.json: %w", err)
	}

	n, err := strconv.Atoi(v.PR)
	if err != nil || n <= 0 || v.Commit == "" {
		return runs.Head{}, fmt.Errorf("%w: version.json holds no pull request and commit", runs.ErrTrigger)
	}

	return runs.Head{PR: n, Commit: v.Commit}, nil
}

// sweepHost posts a head's last word with the token the sweep lists with
// when the sweep holds no report token of its own.
func sweepHost(cfg *config.Config) *gitHubHost {
	gh := newGitHubHost(cfg)
	if gh.tokens[plugin.PurposeReport] == "" {
		gh.tokens[plugin.PurposeReport] = gh.tokens[plugin.PurposeChanges]
	}

	return gh
}

// Of two sweeps taking a head up at once only the first mark written stands, and a planning build that
// began meanwhile has the head; the other sweep removes what it wrote of the head.
func (sw sweep) keep(ctx context.Context, store *gitstore.Store, h runs.Head, ups ...gitstore.Update) error {
	_, err := store.Write(ctx, "sweep "+h.Label(), ups...)

	switch {
	case errors.Is(err, gitstore.ErrStale):
		for _, kind := range []string{sweepPlanDir, sweepHandOffDir} {
			if err := os.RemoveAll(filepath.Join(sw.out, kind, headDir(h))); err != nil {
				return fmt.Errorf("unplanned: %w", err)
			}
		}

		return say(sw.stdout, "%s %s: another sweep or a planning build took it up first\n", h.Label(), short12(h.Commit))
	case err != nil:
		return fmt.Errorf("unplanned: %w", err)
	}

	return nil
}

const (
	sweepPlanDir    = "plan"
	sweepHandOffDir = "handoff"
)

func writeMarks(ctx context.Context, store *gitstore.Store, run string, ups []gitstore.Update) error {
	if len(ups) == 0 {
		return nil
	}

	if _, err := store.Write(ctx, "sweep "+run, ups...); err != nil {
		return fmt.Errorf("unplanned: %w", err)
	}

	return nil
}

// headRecords lists only the open heads' records: a month of closed ones stays put.
func headRecords(ctx context.Context, store *gitstore.Store, run string, heads []runs.Head) (map[string]gitstore.Ref, error) {
	if len(heads) == 0 {
		return map[string]gitstore.Ref{}, nil
	}

	prefixes := make([]string, 0, 3*len(heads))
	for _, h := range heads {
		id := headID(run, h)
		prefixes = append(prefixes, report.PlansOfChange(run, id.Change), id.Prefix(), report.RoundsPrefix(run, id.Change))
	}

	refs, err := store.List(ctx, prefixes...)
	if err != nil {
		return nil, fmt.Errorf("unplanned: %w", err)
	}

	return refs, nil
}

// The next sweep leaves the head alone for missed_after, doubled each time, so a head is taken up a
// bounded number of times. commit is the mark's own, so of two sweeps at once one writes its mark.
type swept struct {
	At     time.Time `json:"at"`
	Times  int       `json:"times"`
	commit string
}

func sweptMarks(ctx context.Context, store *gitstore.Store, run string) (map[string]swept, error) {
	refs, err := store.List(ctx, report.SweptOf(run))
	if err != nil {
		return nil, fmt.Errorf("unplanned: %w", err)
	}

	marks := map[string]swept{}

	for name, ref := range refs {
		if marks[name], err = readMark(ctx, store, ref); err != nil {
			return nil, err
		}
	}

	return marks, nil
}

func headMark(ctx context.Context, store *gitstore.Store, id report.ID) (swept, error) {
	ref, ok, err := store.First(ctx, []string{report.SweptRef(id)})
	if err != nil || !ok {
		return swept{}, err
	}

	return readMark(ctx, store, ref)
}

// A mark that won't read counts as a mark of no time, which a sweep writes over.
func readMark(ctx context.Context, store *gitstore.Store, ref gitstore.Ref) (swept, error) {
	data, ok, err := store.File(ctx, ref.Commit, sweptFile)
	if err != nil {
		return swept{}, fmt.Errorf("unplanned: %w", err)
	}

	m := swept{commit: ref.Commit}
	if ok {
		if err := json.Unmarshal(data, &m); err != nil {
			m = swept{commit: ref.Commit}
		}
	}

	return m, nil
}

const sweptFile = "swept.json"

func goneMarks(run string, heads []runs.Head, marks map[string]swept) []gitstore.Update {
	open := map[string]bool{}
	for _, h := range heads {
		open[report.SweptRef(headID(run, h))] = true
	}

	var ups []gitstore.Update

	for name := range marks {
		if !open[name] {
			ups = append(ups, gitstore.Update{Ref: name, Delete: true, Any: true})
		}
	}

	return ups
}

type sweep struct {
	cfg    *config.Config
	gh     *gitHubHost
	store  *gitstore.Store
	refs   map[string]gitstore.Ref
	marks  map[string]swept
	out    string
	stdout io.Writer
	now    time.Time
	wait   time.Duration
	// unplanned is how long a head no planning build began for waits for one, from its pull request's
	// last change: a planning job can miss a head for good, so this stays short where wait can't.
	unplanned time.Duration
	// planning is how long a head whose planning began is left to that
	// build: the plan's limit and a margin.
	planning time.Duration
	// byForge heads are found through the code's forge alone, so a head with no plan is planned at
	// once, and a hand-off is a run.json.
	byForge bool
}

// After maxTakes the sweep says so once, on the head's run status, and leaves the head.
const maxTakes = 3

func (sw sweep) take(ctx context.Context, run string, h runs.Head) ([]gitstore.Update, bool, error) {
	id := headID(run, h)
	dir := headDir(h)
	markRef := report.SweptRef(id)
	mark := sw.marks[markRef]
	_, planned := sw.refs[id.PlanRef()]

	// a head with no plan whose pull request changed since it was last taken up, such as one marked ready
	// again, is taken up afresh: what kept it out may be gone, and no plan of its own comes for a commit
	// its build has seen
	afresh := !planned && !mark.At.IsZero() && h.Updated.After(mark.At)
	if afresh {
		// counted from nothing, written over the mark as read
		mark = swept{commit: mark.commit}
	}

	began, planning := sw.refs[id.RoundRef(report.RoundStarted)]

	// a head whose plan is on its way, however slow, is its build's: only
	// once the plan's limit has passed does it count as missed. Said before
	// the mark's wait, so a head an earlier sweep is planning reads as such.
	if since := sw.now.Sub(began.Time); !planned && planning && since < sw.planning {
		return nil, false, say(sw.stdout, "%s %s: its planning began %s ago: left to its build\n", h.Label(), short12(h.Commit), since.Round(time.Second))
	}

	if held, why := sw.held(mark); held {
		return nil, false, say(sw.stdout, "%s %s: %s\n", h.Label(), short12(h.Commit), why)
	}

	if mark.Times == maxTakes && (!planned || !begun(sw.refs, id)) {
		return []gitstore.Update{sw.marked(markRef, mark)}, true, sw.giveUp(ctx, id, h, planned)
	}

	var err error

	switch {
	case !planned && !sw.byForge && !afresh && sw.now.Sub(h.Updated) < sw.unplanned:
		return nil, false, say(sw.stdout, "%s %s: waits for its own plan\n", h.Label(), short12(h.Commit))
	case !planned && sw.byForge:
		if err = handOff(sw.cfg, id, h, filepath.Join(sw.out, sweepPlanDir, dir)); err == nil {
			err = say(sw.stdout, "%s %s: no plan: plan it\n", h.Label(), short12(h.Commit))
		}
	case !planned:
		var admitted bool
		if admitted, err = sw.planHead(ctx, id, h, filepath.Join(sw.out, sweepPlanDir, dir)); err != nil || !admitted {
			// a head the run leaves out is marked too: Admit asks GitHub
			// a lot, and its answer rarely changes within missed_after.
			return []gitstore.Update{sw.marked(markRef, mark)}, err == nil, err
		}
	default:
		var handed bool
		if handed, err = sw.handOnPlanned(ctx, id, h, dir); !handed {
			return nil, false, err
		}
	}

	ups := []gitstore.Update{sw.marked(markRef, mark)}

	// the head this sweep plans: its planning began now, over a record of
	// planning that ended without a plan.
	if err == nil && !planned {
		var round gitstore.Update
		if round, err = report.RoundUpdate(id, report.RoundStarted, report.By{}, began.Commit); err == nil {
			ups = append(ups, round)
		}
	}

	return ups, err == nil, err
}

func (sw sweep) held(mark swept) (bool, string) {
	if mark.Times > maxTakes {
		return true, fmt.Sprintf("given up after %d times", maxTakes)
	}

	return sw.lately(mark)
}

func (sw sweep) lately(mark swept) (bool, string) {
	if !mark.At.IsZero() && sw.now.Sub(mark.At) < sw.wait<<min(mark.Times, maxTakes) {
		return true, fmt.Sprintf("taken up %d times, the last at %s: waits", mark.Times, mark.At.UTC().Format(time.RFC3339))
	}

	return false, ""
}

// handOnPlanned hands a planned head that stalled to its suites again, into the sweep's hand-off directory;
// false when the head is left as it is, and nothing is to be marked.
func (sw sweep) handOnPlanned(ctx context.Context, id report.ID, h runs.Head, dir string) (bool, error) {
	again, why, end := sw.stalled(ctx, id)
	if end != nil {
		return false, sw.endLost(ctx, id, h, end, why)
	}

	if !again {
		return false, say(sw.stdout, "%s %s: %s\n", h.Label(), short12(h.Commit), why)
	}

	var err error
	if sw.byForge {
		err = handOff(sw.cfg, id, h, filepath.Join(sw.out, sweepHandOffDir, dir))
	} else {
		err = h.Files(filepath.Join(sw.out, sweepHandOffDir, dir))
	}

	if err == nil {
		err = say(sw.stdout, "%s %s: %s\n", h.Label(), short12(h.Commit), why)
	}

	return true, err
}

// A lostEnd is what the sweep ends of a run whose lost build it doesn't hand on: the lost suites, and what
// their slices without a result say.
type lostEnd struct {
	suites  []string
	stopped string
}

const (
	lostAfterFailure = "its build was lost before the suite ended"
	lostWhileRunning = "lost while running: its build was gone with no result of it by the suite's time limit"
)

// The sweep and a planning build that finds its head planned both decide by stalled, so a head is
// handed on again by one rule. A run whose lost build left a failed slice isn't handed on, as a pass on
// the second try would hide the failure, nor one that left a slice running past the suite's limit, which
// no hand-on deals again: stalled names what the sweep ends instead.
func (sw sweep) stalled(ctx context.Context, id report.ID) (bool, string, *lostEnd) {
	switch {
	case begun(sw.refs, id):
		if lost := lostSuites(ctx, sw.store, sw.cfg, sw.refs, id, sw.now); len(lost) > 0 {
			gone := "planned, its build of " + strings.Join(lost, " and ")

			states, err := report.SliceStates(ctx, sw.store, id)
			if err != nil {
				return false, gone + " was lost, and whether a slice failed can't be read: not handed on (" + err.Error() + ")", nil
			}

			if failed := report.FailedOf(states); len(failed) > 0 {
				return false, gone + " was lost after " + strings.Join(failed, ", ") + " failed: its end is recorded with the failure, and it isn't handed on", &lostEnd{lost, lostAfterFailure}
			}

			if running := sw.runningPast(id, states); len(running) > 0 {
				return false, gone + " was lost while " + strings.Join(running, ", ") + " ran: its end is recorded with them errored, and it isn't handed on", &lostEnd{lost, lostWhileRunning}
			}

			if report.SuiteLapse(sw.cfg, sw.refs, id, lost[0], sw.now).Beats {
				return true, gone + " stopped beating and wrote nothing for the suite's heartbeat: hand it off again", nil
			}

			return true, gone + " began and wrote nothing for twice the suite's time limit: hand it off again", nil
		}

		short, ok := shortOfMemory(sw.refs, id)
		if !ok {
			return false, "planned, a suite began", nil
		}

		if sw.now.Sub(short) < sw.wait {
			return false, "planned, its run ended with slices not run for want of memory or a worker: waits for the workers", nil
		}

		return true, "planned, its run ended with slices not run for want of memory or a worker: hand it off again", nil
	case sw.now.Sub(sw.refs[id.PlanRef()].Time) < sw.wait:
		return false, "planned, its suites on their way", nil
	}

	return true, "planned, no suite began: hand it off again", nil
}

// endLost records the end of each suite a lost build left after a slice failed or while one ran, so the
// run's statuses turn red instead of pending for good, and a person runs it again.
func (sw sweep) endLost(ctx context.Context, id report.ID, h runs.Head, end *lostEnd, why string) error {
	var gh report.GitHub = sw.gh
	if sw.byForge {
		gh = host(sw.cfg)
	}

	rep := &report.Reporter{Config: sw.cfg, ID: id, Store: sw.store, GitHub: gh, Warn: os.Stderr, Stopped: end.stopped}

	for _, suite := range end.suites {
		if _, err := rep.Suite(ctx, suite); err != nil {
			return fmt.Errorf("unplanned: %s: %w", h.Label(), err)
		}
	}

	return say(sw.stdout, "%s %s: %s\n", h.Label(), short12(h.Commit), why)
}

// giveUp says once, on the head's run status, that the sweep leaves it, so a head that can never start
// isn't retried in silence. A head the run doesn't take in says why, such as how to start a new run.
func (sw sweep) giveUp(ctx context.Context, id report.ID, h runs.Head, planned bool) error {
	run := id.Run
	why := fmt.Sprintf("no plan after %d tries of the sweep: see the sweep job", maxTakes)

	switch {
	case planned:
		why = fmt.Sprintf("planned, but no suite began after %d hand-offs: see the suite jobs", maxTakes)
	case !sw.byForge:
		if admitted, not, err := sw.admit(ctx, id, h); err == nil && !admitted {
			why = "no plan: " + not
		}
	}

	var gh report.GitHub = sw.gh
	if sw.byForge {
		// a plain git server has no status to post: the line below and
		// `pipelinegen status` say it.
		gh = host(sw.cfg)
	}

	if err := gh.SetStatus(ctx, h.Commit, report.CommitStatus{State: "error", Context: report.RunContext(sw.cfg, run), Description: why}); err != nil {
		return fmt.Errorf("unplanned: %s: %w", h.Label(), err)
	}

	return say(sw.stdout, "%s %s: given up: %s\n", h.Label(), short12(h.Commit), why)
}

func (sw sweep) marked(ref string, last swept) gitstore.Update {
	data := fmt.Appendf(nil, "{\"at\": %q, \"times\": %d}\n", sw.now.UTC().Format(time.RFC3339Nano), last.Times+1)

	return gitstore.Update{Ref: ref, Old: last.commit, Files: map[string][]byte{sweptFile: data}}
}

func openHeads(ctx context.Context, cfg *config.Config, gh runs.Changes, run string, pr *config.PullRequests) ([]runs.Head, error) {
	if !cfg.ChangesFromForge() {
		return runs.OpenHeads(ctx, gh, pr, cfg.UntilRunLabels(run))
	}

	cc := cfg.CodeForge()
	remote := forgeRemote(cfg)

	// listing a plain git server's branches is reading it: git does, with
	// the read credential, and the forge picks the changes among them.
	env := runs.AuthEnv(runs.Auth{Scope: httpsScope(remote), Token: tokenFor(cfg, plugin.PurposeRead), Env: sshEnv(cfg, plugin.PurposeRead)})

	branches, err := runs.Branches(ctx, remote, env)
	if err != nil {
		return nil, err
	}

	host, err := openForge(ctx, cfg, config.ForgeGit, forgeplugin.Options{
		Config: map[string]any{"branches": cc.Changes.Branches, "heads": branches, "links": cc.Links}, Remote: remote,
	})
	if err != nil {
		return nil, err
	}

	changes, err := host.Changes(ctx, plugin.ChangesArgs{Base: pr.Base, Filters: plugin.ChangesFilters{Head: pr.Head}})
	if err != nil {
		return nil, err
	}

	var heads []runs.Head

	for _, c := range changes {
		// a change runs only at a branch git listed, at the commit git saw
		if !forgeplugin.Admit(c) || c.HeadBranch == pr.Base || branches[c.HeadBranch] != c.Head {
			continue
		}

		if pr.Head != "" {
			if ok, err := path.Match(pr.Head, c.HeadBranch); err != nil || !ok {
				continue
			}
		}

		heads = append(heads, runs.Head{Change: cc.Name + "/" + c.ID, Commit: c.Head, Branch: c.HeadBranch})
	}

	return heads, nil
}

// httpsScope is an https remote without a user, the scope its token goes
// to; "" for any other remote.
func httpsScope(remote string) string {
	u, err := url.Parse(remote)
	if err != nil || u.Scheme != schemeHTTPS || u.Host == "" {
		return ""
	}

	u.User = nil

	return u.String()
}

func handOff(cfg *config.Config, id report.ID, h runs.Head, dir string) error {
	return runs.WriteRunFile(dir, runs.Change{
		Run: id.Run, ID: id.Change, Commit: h.Commit, Branch: h.Branch, Base: cfg.Runs[id.Run].Trigger.PullRequests.Base,
		// where the change is fetched from, as the trusted config says:
		// the steps after this one read the change's own config.
		Forge: cfg.CodeForge().Name, Remote: forgeRemote(cfg),
		Handed: handedNow(),
	})
}

// handedNow is a hand-off's time, with a random part so that two in the
// same instant differ too.
func handedNow() string {
	nonce := make([]byte, 8)
	_, _ = rand.Read(nonce) // never fails on Linux; a zero part still has the time

	return time.Now().UTC().Format(time.RFC3339Nano) + "-" + hex.EncodeToString(nonce)
}

func forgeRemote(cfg *config.Config) string {
	if r := cfg.CodeForge().Remote; r != "" {
		return r
	}

	return codeRemote(cfg)
}

func headDir(h runs.Head) string {
	if h.Change != "" {
		return report.RefPart(h.Change)
	}

	return strconv.Itoa(h.PR)
}

func headID(run string, h runs.Head) report.ID {
	return report.ID{Run: run, Change: h.ID(), Commit: h.Commit, PR: h.PR}
}

// admit tells whether the run takes the head of a pull request in, and why not.
func (sw sweep) admit(ctx context.Context, id report.ID, h runs.Head) (bool, string, error) {
	ch := runs.Change{Run: id.Run, ID: id.Change, Commit: h.Commit, PR: h.PR, Branch: h.Branch, Base: sw.cfg.Runs[id.Run].Trigger.PullRequests.Base}

	return runs.Admit(ctx, sw.gh, sw.cfg, ch, plannedSince(sw.refs, id))
}

func (sw sweep) planHead(ctx context.Context, id report.ID, h runs.Head, dir string) (bool, error) {
	cfg, stdout := sw.cfg, sw.stdout

	admitted, why, err := sw.admit(ctx, id, h)
	if err != nil {
		return false, err
	}

	if !admitted {
		return false, say(stdout, "%s %s: no plan, and none to make: %s\n", h.Label(), short12(h.Commit), why)
	}

	if err := runs.CheckoutHead(ctx, dir, codeRemote(cfg), h, runs.Auth{Scope: runs.GitHubScope, Token: tokenFor(cfg, plugin.PurposeRead), Env: sshEnv(cfg, plugin.PurposeRead)}); err != nil {
		return false, err
	}

	return true, say(stdout, "%s %s: no plan: plan it\n", h.Label(), short12(h.Commit))
}

// shortOfMemory tells a run whose last word is its short-of-memory mark (no suite build began or ended
// after it, all have ended, none by hand), and when the mark was written.
func shortOfMemory(refs map[string]gitstore.Ref, id report.ID) (time.Time, bool) {
	short, ok := refs[id.ShortRef()]
	if _, ended := refs[endedRef(id)]; !ok || ended {
		return time.Time{}, false
	}

	for name, ref := range refs {
		suite, began := strings.CutPrefix(name, id.BeganRef(""))
		if !began && !strings.HasPrefix(name, id.EndRef("")) {
			continue
		}

		if short.Time.Before(ref.Time) {
			return time.Time{}, false
		}

		if end, ok := refs[id.EndRef(suite)]; began && (!ok || end.Time.Before(ref.Time)) {
			return time.Time{}, false
		}
	}

	return short.Time, true
}

// runningPast names, sorted, the slices of id recorded running since before the suite's time limit: no
// build runs them again on its own, so they end errored.
func (sw sweep) runningPast(id report.ID, states map[string]report.State) []string {
	var past []string

	for key, state := range states {
		suite, name, _ := strings.Cut(key, "/")
		limit := time.Duration(sw.cfg.SuiteMinutes(id.Run, suite)) * time.Minute

		if state == report.Running && !sw.now.Before(sw.refs[id.StateRef(suite, name)].Time.Add(limit)) {
			past = append(past, suite+" "+name)
		}
	}

	slices.Sort(past)

	return past
}

// lostSuites names, sorted, the suites of id whose build began them and is gone: the suite has no end
// after its start, and its build has written nothing for so long that it holds the suite no longer, as
// when its worker was lost with the steps that would have ended it.
func lostSuites(ctx context.Context, store *gitstore.Store, cfg *config.Config, refs map[string]gitstore.Ref, id report.ID, now time.Time) []string {
	var lost []string

	for name, ref := range refs {
		suite, ok := strings.CutPrefix(name, id.BeganRef(""))
		if !ok {
			continue
		}

		if end, ended := refs[id.EndRef(suite)]; ended && !end.Time.Before(ref.Time) {
			continue
		}

		if !now.Before(report.HeldLapse(ctx, store, cfg, refs, id, suite, now).At) {
			lost = append(lost, suite)
		}
	}

	slices.Sort(lost)

	return lost
}

func begun(refs map[string]gitstore.Ref, id report.ID) bool {
	for name := range refs {
		if strings.HasPrefix(name, id.Prefix()) {
			return true
		}
	}

	return false
}
