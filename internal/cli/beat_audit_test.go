package cli

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sideways-works/pipelinegen/internal/report"
)

// The beat is a task of its own beside the work, which may run on another
// worker and whose failure the work outlives: a beat gone silent says the
// beat is gone, not the work. A build whose slice is recorded running, well
// within the suite's time limit since it started, still holds the suite; the
// sweep doesn't hand the run on to a second build that runs the same slice
// beside it (and whose pass would stand over the first build's failure).
func TestAuditASilentBeatDoesntHandOnABuildWhoseSliceStillRuns(t *testing.T) {
	h := handedHead(t)
	id := reportID(h.ch)
	cfg := loadConfig(t, h.root)

	if err := report.RecordBegan(t.Context(), storeAgo(t, h.store, 30*time.Minute), id, "e2e", ""); err != nil {
		t.Fatal(err)
	}

	// b started 25 minutes ago and has no result yet
	rep := &report.Reporter{Config: cfg, ID: id, Store: storeAgo(t, h.store, 25*time.Minute), GitHub: host(cfg), Warn: io.Discard}
	if _, err := rep.Slices(t.Context(), []report.SliceEvent{
		{Suite: "e2e", Slice: "e2e/b.spec.ts", Label: "@pipelinegen_deps//slices:e2e/b.spec.ts", Running: true},
	}); err != nil {
		t.Fatal(err)
	}

	// the beat's last beat, 20 minutes ago: its task is gone, the work goes on
	if err := report.WriteBeat(t.Context(), storeAgo(t, h.store, 20*time.Minute), id, "e2e", "build-1"); err != nil {
		t.Fatal(err)
	}

	stdout, out := sweepOnce(t, h.root, t.TempDir())
	if _, err := os.Stat(filepath.Join(out, "handoff", "7")); err == nil {
		t.Fatalf("handed on while its slice runs 25 minutes into a %d-minute suite:\n%s\nthe build it starts:\n%s",
			cfg.SuiteMinutes(id.Run, "e2e"), stdout, suiteStart(t, h.trigger))
	}

	if strings.Contains(stdout, "hand it off again") {
		t.Fatalf("the sweep:\n%s", stdout)
	}
}

// A run handed on after its build was lost never deals a slice that build
// recorded running: the slice may still be running there, and a second run
// of it beside the first would let a pass stand over a failure. The build
// the hand-off starts deals only the slices with no record and those that
// didn't pass.
func TestAuditAHandOnNeverDealsASliceRecordedRunning(t *testing.T) {
	h := handedHead(t)
	id := reportID(h.ch)
	cfg := loadConfig(t, h.root)

	past := storeAgo(t, h.store, 5*time.Hour)

	if err := report.RecordBegan(t.Context(), past, id, "e2e", ""); err != nil {
		t.Fatal(err)
	}

	passed := filepath.Join(t.TempDir(), "passed.json")
	writeFile(t, passed, `{"passed": true, "tests": 1}`)

	// a passed, b began and left no result, c never started; then nothing for five hours
	rep := &report.Reporter{Config: cfg, ID: id, Store: past, GitHub: host(cfg), Warn: io.Discard}
	if _, err := rep.Slices(t.Context(), []report.SliceEvent{
		{Suite: "e2e", Slice: "e2e/a.spec.ts", Label: "@pipelinegen_deps//slices:e2e/a.spec.ts", Result: passed},
		{Suite: "e2e", Slice: "e2e/b.spec.ts", Label: "@pipelinegen_deps//slices:e2e/b.spec.ts", Running: true},
	}); err != nil {
		t.Fatal(err)
	}

	stdout, out := sweepOnce(t, h.root, t.TempDir())
	if _, err := os.Stat(filepath.Join(out, "handoff", "7")); err != nil {
		// not handed on at all: nothing dealt twice
		return
	}

	if got := suiteStart(t, h.trigger); !strings.Contains(got, "pr pr-7: 1 slices of e2e in ") {
		t.Fatalf("the hand-off deals the slice its lost build recorded running:\nsweep:\n%s\nthe build it starts:\n%s", stdout, got)
	}
}
