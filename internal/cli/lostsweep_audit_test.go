package cli

import (
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sideways-works/pipelinegen/internal/report"
)

// A suite build that recorded a failed slice and was then lost (its worker
// gone before the suite's end) leaves a failure for a person, as a run with a
// failed slice is: the hand-off for the lost build doesn't run the failing
// test again unasked, where a pass on the second try would hide it.
func TestAuditALostBuildsFailedSliceIsNotRunAgainUnasked(t *testing.T) {
	h := handedHead(t)

	past, id := storeAgo(t, h.store, 5*time.Hour), reportID(h.ch)
	cfg := loadConfig(t, h.root)

	if err := report.RecordBegan(t.Context(), past, id, "e2e", ""); err != nil {
		t.Fatal(err)
	}

	rep := &report.Reporter{Config: cfg, ID: id, Store: past, GitHub: host(cfg), Warn: io.Discard}

	passed, failed := filepath.Join(t.TempDir(), "passed.json"), filepath.Join(t.TempDir(), "failed.json")
	writeFile(t, passed, `{"passed": true, "tests": 1}`)
	writeFile(t, failed, `{"passed": false, "tests": 1}`)

	// a passed, b failed, c never started; then the worker was lost
	evs := []report.SliceEvent{
		{Suite: "e2e", Slice: "e2e/a.spec.ts", Label: "@pipelinegen_deps//slices:e2e/a.spec.ts", Result: passed},
		{Suite: "e2e", Slice: "e2e/b.spec.ts", Label: "@pipelinegen_deps//slices:e2e/b.spec.ts", Result: failed},
	}
	if _, err := rep.Slices(t.Context(), evs); err != nil {
		t.Fatal(err)
	}

	stdout, _ := sweepOnce(t, h.root, t.TempDir())

	out := suiteStart(t, h.trigger)
	if strings.Contains(stdout, "hand it off again") && strings.Contains(out, "2 slices of e2e in ") {
		t.Fatalf("the lost build's failed slice runs again unasked:\nsweep:\n%s\nthe build it started:\n%s", stdout, out)
	}
}
