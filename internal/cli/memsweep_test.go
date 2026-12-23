package cli

import (
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sideways-works/pipelinegen/internal/report"
)

// endedShort plays a suite build that began and ended three hours ago, each slice of it in state.
func endedShort(t *testing.T, h handed, state map[string]report.State) {
	t.Helper()

	past, id := pastStore(t, h.store), reportID(h.ch)
	cfg := loadConfig(t, h.root)

	if err := report.RecordBegan(t.Context(), past, id, "e2e", ""); err != nil {
		t.Fatal(err)
	}

	rep := &report.Reporter{Config: cfg, ID: id, Store: past, GitHub: host(cfg), Warn: io.Discard}

	var evs []report.SliceEvent

	for name, st := range state {
		ev := report.SliceEvent{Suite: "e2e", Slice: name, Label: "@pipelinegen_deps//slices:" + name, Result: filepath.Join(t.TempDir(), "none.json")}

		if st == report.NotRun {
			ev.NotRun, ev.Short = true, "not run: the worker had 3120 MB free of 6600 MB needed"
		}

		if st == report.Passed {
			ev.Result = filepath.Join(t.TempDir(), "passed.json")
			writeFile(t, ev.Result, `{"passed": true, "tests": 1}`)
		}

		evs = append(evs, ev)
	}

	if _, err := rep.Slices(t.Context(), evs); err != nil {
		t.Fatal(err)
	}

	if _, err := rep.Suite(t.Context(), "e2e"); err != nil {
		t.Fatal(err)
	}
}

func TestTheSweepHandsOnARunLeftShortOfMemory(t *testing.T) { handsOnARunLeftShort(t) }

func TestTheSweepHandsOnARunLeftShortOfMemoryOnABranch(t *testing.T) {
	onBranch(t, handsOnARunLeftShort)
}

func handsOnARunLeftShort(t *testing.T) {
	t.Helper()

	h := handedHead(t)
	head := h.ch.Commit[:12]

	endedShort(t, h, map[string]report.State{"e2e/a.spec.ts": report.Passed, "e2e/b.spec.ts": report.NotRun, "e2e/c.spec.ts": report.NotRun})

	stdout, out := sweepOnce(t, h.root, t.TempDir())
	if !strings.Contains(stdout, "#7 "+head+": planned, its run ended with slices not run for want of memory or a worker: hand it off again\n") {
		t.Fatalf("the sweep:\n%s", stdout)
	}

	if _, err := os.Stat(filepath.Join(out, "handoff", "7")); err != nil {
		t.Fatalf("not handed on: %v", err)
	}

	// the suite build it starts deals only what didn't run, and from its start the run is its again
	if out := suiteStart(t, h.trigger); !strings.Contains(out, "e2e began\n") || !strings.Contains(out, "2 slices of e2e in ") {
		t.Fatalf("the build it started:\n%s", out)
	}

	if stdout, _ := sweepOnce(t, h.root, t.TempDir()); !strings.Contains(stdout, "#7 "+head+": ") || strings.Contains(stdout, "hand it off again") {
		t.Fatalf("the sweep after the build began:\n%s", stdout)
	}
}

func TestAPlanningBuildHandsOnARunLeftShortOfMemory(t *testing.T) {
	h := handedHead(t)

	endedShort(t, h, map[string]report.State{"e2e/a.spec.ts": report.NotRun, "e2e/b.spec.ts": report.NotRun, "e2e/c.spec.ts": report.NotRun})

	stdout, code, gate := secondStep(t, h.trigger, t.TempDir())
	if code != 0 || gate != gateOpen || !strings.Contains(stdout, "pr pr-7: planned, its run ended with slices not run for want of memory or a worker: hand it off again\n") {
		t.Fatalf("the planning build: %d %s %s", code, gate, stdout)
	}
}

func TestARunWithAFailureIsNotHandedOnForWantOfMemory(t *testing.T) {
	h := handedHead(t)

	endedShort(t, h, map[string]report.State{"e2e/a.spec.ts": report.Failed, "e2e/b.spec.ts": report.NotRun, "e2e/c.spec.ts": report.NotRun})

	if _, ok, err := h.store.First(t.Context(), []string{reportID(h.ch).ShortRef()}); err != nil || ok {
		t.Fatalf("marked short with a failure: %v %v", ok, err)
	}

	stdout, out := sweepOnce(t, h.root, t.TempDir())
	if !strings.Contains(stdout, "#7 "+h.ch.Commit[:12]+": planned, a suite began\n") {
		t.Fatalf("the sweep:\n%s", stdout)
	}

	if _, err := os.Stat(filepath.Join(out, "handoff", "7")); err == nil {
		t.Fatal("handed on a run whose failing test would run again unasked")
	}
}

// A suite build that began a run and then wrote nothing for twice the suite's time limit is gone, as when
// its worker was lost with the steps that would have ended the suite: the sweep hands the run on again,
// and the build it starts holds the suite.
func TestTheSweepHandsOnARunWhoseSuiteBuildWasLost(t *testing.T) {
	h := handedHead(t)
	head := h.ch.Commit[:12]

	if err := report.RecordBegan(t.Context(), storeAgo(t, h.store, 5*time.Hour), reportID(h.ch), "e2e", ""); err != nil {
		t.Fatal(err)
	}

	stdout, out := sweepOnce(t, h.root, t.TempDir())
	if !strings.Contains(stdout, "#7 "+head+": planned, its build of e2e began and wrote nothing for twice the suite's time limit: hand it off again\n") {
		t.Fatalf("the sweep:\n%s", stdout)
	}

	if _, err := os.Stat(filepath.Join(out, "handoff", "7")); err != nil {
		t.Fatalf("not handed on: %v", err)
	}

	if out := suiteStart(t, h.trigger); !strings.Contains(out, "e2e began\n") {
		t.Fatalf("the build it started:\n%s", out)
	}
}

// A suite build that began a run within twice the suite's time limit still holds it: the sweep waits.
func TestTheSweepWaitsForASuiteBuildStillWithinItsTime(t *testing.T) {
	h := handedHead(t)

	if err := report.RecordBegan(t.Context(), storeAgo(t, h.store, 2*time.Hour), reportID(h.ch), "e2e", ""); err != nil {
		t.Fatal(err)
	}

	stdout, out := sweepOnce(t, h.root, t.TempDir())
	if !strings.Contains(stdout, "#7 "+h.ch.Commit[:12]+": planned, a suite began\n") {
		t.Fatalf("the sweep:\n%s", stdout)
	}

	if _, err := os.Stat(filepath.Join(out, "handoff", "7")); err == nil {
		t.Fatal("handed on a run whose suite build may still run")
	}
}

// A suite whose end found nothing recorded of some slices, their batches never taken by a worker, and every
// other slice passed, is handed on as one short of memory: the build it starts runs only those slices.
func TestTheSweepHandsOnARunWhoseBatchesNoWorkerTook(t *testing.T) {
	h := handedHead(t)
	head := h.ch.Commit[:12]

	past, id := pastStore(t, h.store), reportID(h.ch)
	cfg := loadConfig(t, h.root)

	if err := report.RecordBegan(t.Context(), past, id, "e2e", ""); err != nil {
		t.Fatal(err)
	}

	rep := &report.Reporter{Config: cfg, ID: id, Store: past, GitHub: host(cfg), Warn: io.Discard}

	result := filepath.Join(t.TempDir(), "passed.json")
	writeFile(t, result, `{"passed": true, "tests": 1}`)

	if _, err := rep.Slices(t.Context(), []report.SliceEvent{{Suite: "e2e", Slice: "e2e/a.spec.ts", Label: "@pipelinegen_deps//slices:e2e/a.spec.ts", Result: result}}); err != nil {
		t.Fatal(err)
	}

	if _, err := rep.Suite(t.Context(), "e2e"); err != nil {
		t.Fatal(err)
	}

	stdout, out := sweepOnce(t, h.root, t.TempDir())
	if !strings.Contains(stdout, "#7 "+head+": planned, its run ended with slices not run for want of memory or a worker: hand it off again\n") {
		t.Fatalf("the sweep:\n%s", stdout)
	}

	if _, err := os.Stat(filepath.Join(out, "handoff", "7")); err != nil {
		t.Fatalf("not handed on: %v", err)
	}

	if out := suiteStart(t, h.trigger); !strings.Contains(out, "e2e began\n") || !strings.Contains(out, "2 slices of e2e in ") {
		t.Fatalf("the build it started:\n%s", out)
	}
}

// A slice that began and left no result is no batch a worker never took: its run is not handed on.
func TestARunWithASliceThatBeganAndLeftNothingIsNotHandedOn(t *testing.T) {
	h := handedHead(t)

	past, id := pastStore(t, h.store), reportID(h.ch)
	cfg := loadConfig(t, h.root)

	if err := report.RecordBegan(t.Context(), past, id, "e2e", ""); err != nil {
		t.Fatal(err)
	}

	rep := &report.Reporter{Config: cfg, ID: id, Store: past, GitHub: host(cfg), Warn: io.Discard}

	result := filepath.Join(t.TempDir(), "passed.json")
	writeFile(t, result, `{"passed": true, "tests": 1}`)

	evs := []report.SliceEvent{
		{Suite: "e2e", Slice: "e2e/a.spec.ts", Label: "@pipelinegen_deps//slices:e2e/a.spec.ts", Result: result},
		{Suite: "e2e", Slice: "e2e/b.spec.ts", Label: "@pipelinegen_deps//slices:e2e/b.spec.ts", Running: true},
		{Suite: "e2e", Slice: "e2e/c.spec.ts", Label: "@pipelinegen_deps//slices:e2e/c.spec.ts", Result: result},
	}
	if _, err := rep.Slices(t.Context(), evs); err != nil {
		t.Fatal(err)
	}

	if _, err := rep.Suite(t.Context(), "e2e"); err != nil {
		t.Fatal(err)
	}

	if _, ok, err := h.store.First(t.Context(), []string{id.ShortRef()}); err != nil || ok {
		t.Fatalf("marked for a hand-on with a slice that began and left nothing: %v %v", ok, err)
	}
}

// A suite build lost after a slice failed leaves a failure for a person: the sweep doesn't hand the run on,
// where a pass on the second try would hide it, and records the suite's end, so the run's statuses turn
// red instead of pending for good.
func TestTheSweepEndsARunWhoseLostBuildLeftAFailedSlice(t *testing.T) {
	h := handedHead(t)
	head := h.ch.Commit[:12]

	past, id := storeAgo(t, h.store, 5*time.Hour), reportID(h.ch)
	cfg := loadConfig(t, h.root)

	if err := report.RecordBegan(t.Context(), past, id, "e2e", ""); err != nil {
		t.Fatal(err)
	}

	rep := &report.Reporter{Config: cfg, ID: id, Store: past, GitHub: host(cfg), Warn: io.Discard}

	failed := filepath.Join(t.TempDir(), "failed.json")
	writeFile(t, failed, `{"passed": false, "tests": 1}`)

	if _, err := rep.Slices(t.Context(), []report.SliceEvent{{Suite: "e2e", Slice: "e2e/b.spec.ts", Label: "@pipelinegen_deps//slices:e2e/b.spec.ts", Result: failed}}); err != nil {
		t.Fatal(err)
	}

	cache := t.TempDir()

	stdout, out := sweepOnce(t, h.root, cache)
	if !strings.Contains(stdout, "#7 "+head+": planned, its build of e2e was lost after e2e e2e/b.spec.ts failed: its end is recorded with the failure, and it isn't handed on\n") {
		t.Fatalf("the sweep:\n%s", stdout)
	}

	if _, err := os.Stat(filepath.Join(out, "handoff", "7")); err == nil {
		t.Fatal("handed on a run whose failing test would run again unasked")
	}

	state, description, err := report.RunStatusOf(t.Context(), h.store, cfg, id)
	if err != nil || state != "error" {
		t.Fatalf("the run's status after the sweep: %q %q %v", state, description, err)
	}

	states, err := report.States(t.Context(), h.store, id, "e2e")
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]report.State{"e2e/a.spec.ts": report.Errored, "e2e/b.spec.ts": report.Failed, "e2e/c.spec.ts": report.Errored}
	if !maps.Equal(states, want) {
		t.Fatalf("the suite's slices after its end: %v", states)
	}

	stdout, _ = sweepOnce(t, h.root, cache)
	if !strings.Contains(stdout, "#7 "+head+": planned, a suite began\n") {
		t.Fatalf("the next sweep:\n%s", stdout)
	}
}

// A suite build that beats is lost once its beat has been silent for the suite's heartbeat, long before
// twice the suite's time limit: the sweep hands the run on. One beating lately holds the suite.
func TestTheSweepHandsOnARunWhoseBuildStoppedBeating(t *testing.T) {
	for name, tc := range map[string]struct {
		ago  time.Duration
		says string
	}{
		"silent":  {20 * time.Minute, "planned, its build of e2e stopped beating and wrote nothing for the suite's heartbeat: hand it off again\n"},
		"beating": {5 * time.Minute, "planned, a suite began\n"},
	} {
		t.Run(name, func(t *testing.T) {
			h := handedHead(t)
			id := reportID(h.ch)

			if err := report.RecordBegan(t.Context(), storeAgo(t, h.store, time.Hour), id, "e2e", ""); err != nil {
				t.Fatal(err)
			}

			if err := report.WriteBeat(t.Context(), storeAgo(t, h.store, tc.ago), id, "e2e", "build-1"); err != nil {
				t.Fatal(err)
			}

			stdout, out := sweepOnce(t, h.root, t.TempDir())
			if !strings.Contains(stdout, "#7 "+h.ch.Commit[:12]+": "+tc.says) {
				t.Fatalf("the sweep:\n%s", stdout)
			}

			_, err := os.Stat(filepath.Join(out, "handoff", "7"))
			if handed := err == nil; handed != (name == "silent") {
				t.Fatalf("handed on: %v", handed)
			}
		})
	}
}

// A lost build that left a slice recorded running past the suite's time limit leaves it to no other
// build, since no hand-on deals a running slice again: the sweep records the suite's end, the slice
// errored as lost while running, so the run's statuses turn red and a person runs it again.
func TestTheSweepEndsARunWhoseLostBuildLeftASliceRunning(t *testing.T) {
	h := handedHead(t)
	head := h.ch.Commit[:12]

	past, id := storeAgo(t, h.store, 5*time.Hour), reportID(h.ch)
	cfg := loadConfig(t, h.root)

	if err := report.RecordBegan(t.Context(), past, id, "e2e", ""); err != nil {
		t.Fatal(err)
	}

	passed := filepath.Join(t.TempDir(), "passed.json")
	writeFile(t, passed, `{"passed": true, "tests": 1}`)

	rep := &report.Reporter{Config: cfg, ID: id, Store: past, GitHub: host(cfg), Warn: io.Discard}
	if _, err := rep.Slices(t.Context(), []report.SliceEvent{
		{Suite: "e2e", Slice: "e2e/a.spec.ts", Label: "@pipelinegen_deps//slices:e2e/a.spec.ts", Result: passed},
		{Suite: "e2e", Slice: "e2e/b.spec.ts", Label: "@pipelinegen_deps//slices:e2e/b.spec.ts", Running: true},
	}); err != nil {
		t.Fatal(err)
	}

	cache := t.TempDir()

	stdout, out := sweepOnce(t, h.root, cache)
	if !strings.Contains(stdout, "#7 "+head+": planned, its build of e2e was lost while e2e e2e/b.spec.ts ran: its end is recorded with them errored, and it isn't handed on\n") {
		t.Fatalf("the sweep:\n%s", stdout)
	}

	if _, err := os.Stat(filepath.Join(out, "handoff", "7")); err == nil {
		t.Fatal("handed on a run whose running slice no build would run")
	}

	if state, description, err := report.RunStatusOf(t.Context(), h.store, cfg, id); err != nil || state != "error" {
		t.Fatalf("the run's status after the sweep: %q %q %v", state, description, err)
	}

	states, err := report.States(t.Context(), h.store, id, "e2e")
	if err != nil {
		t.Fatal(err)
	}

	want := map[string]report.State{"e2e/a.spec.ts": report.Passed, "e2e/b.spec.ts": report.Errored, "e2e/c.spec.ts": report.Errored}
	if !maps.Equal(states, want) {
		t.Fatalf("the suite's slices after its end: %v", states)
	}

	if stdout, _ = sweepOnce(t, h.root, cache); !strings.Contains(stdout, "#7 "+head+": planned, a suite began\n") {
		t.Fatalf("the next sweep:\n%s", stdout)
	}
}

// A build the CI system retries under its own key deals again the slices its earlier attempt recorded
// running, as that attempt is gone; those another build recorded running stay that build's.
func TestARetriedBuildDealsAgainWhatItsEarlierAttemptLeftRunning(t *testing.T) {
	for by, dealt := range map[string]string{"build-1": "2 slices of e2e in ", "build-0": "1 slices of e2e in "} {
		t.Run(by, func(t *testing.T) {
			h := handedHead(t)
			id, cfg := reportID(h.ch), loadConfig(t, h.root)

			t.Setenv(envPiperunBuild, "build-1")

			passed := filepath.Join(t.TempDir(), "passed.json")
			writeFile(t, passed, `{"passed": true, "tests": 1}`)

			rep := &report.Reporter{Config: cfg, ID: id, Store: pastStore(t, h.store), GitHub: host(cfg), Warn: io.Discard, Build: by}
			if _, err := rep.Slices(t.Context(), []report.SliceEvent{
				{Suite: "e2e", Slice: "e2e/a.spec.ts", Label: "@pipelinegen_deps//slices:e2e/a.spec.ts", Result: passed},
				{Suite: "e2e", Slice: "e2e/b.spec.ts", Label: "@pipelinegen_deps//slices:e2e/b.spec.ts", Running: true},
			}); err != nil {
				t.Fatal(err)
			}

			if got := suiteStart(t, h.trigger); !strings.Contains(got, "pr pr-7: "+dealt) {
				t.Fatalf("b recorded running by %s: the build dealt\n%s", by, got)
			}
		})
	}
}
