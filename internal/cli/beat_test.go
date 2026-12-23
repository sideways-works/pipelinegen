package cli

import (
	"bytes"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sideways-works/pipelinegen/internal/gitstore"
	"github.com/sideways-works/pipelinegen/internal/report"
)

// beatFast shortens the beat's wait and its minute for a test.
func beatFast(t *testing.T, every, minute time.Duration) {
	t.Helper()

	was, wasLook, wasMinute := beatEvery, beatLook, beatMinute
	beatEvery, beatLook, beatMinute = every, every/2, minute

	t.Cleanup(func() { beatEvery, beatLook, beatMinute = was, wasLook, wasMinute })
}

func beatOn(t *testing.T, h handed) (<-chan error, *bytes.Buffer) {
	t.Helper()

	var out bytes.Buffer

	done := make(chan error, 1)

	go func() {
		done <- beat(t.Context(), loadConfig(t, h.root), h.store, reportID(h.ch), "e2e", "build-1", &out)
	}()

	return done, &out
}

func beatEnds(t *testing.T, done <-chan error, within time.Duration) {
	t.Helper()

	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(within):
		t.Fatalf("the beat went on past %s", within)
	}
}

// A suite build's beat writes the suite's beat while its slices run, holding the suite for its heartbeat,
// and ends once every slice has a result: the build's end comes after it.
func TestABeatHoldsTheSuiteUntilEverySliceHasAResult(t *testing.T) {
	beatFast(t, 20*time.Millisecond, time.Second)

	h := handedHead(t)
	id, cfg := reportID(h.ch), loadConfig(t, h.root)

	if err := report.RecordBegan(t.Context(), h.store, id, "e2e", ""); err != nil {
		t.Fatal(err)
	}

	done, out := beatOn(t, h)

	refs := waitForRef(t, h, id.BeatRef("e2e"))
	if lapse := report.SuiteLapse(cfg, refs, id, "e2e", time.Now()); !lapse.Beats || lapse.At.After(time.Now().Add(16*time.Minute)) {
		t.Fatalf("the suite's lapse while it beats: %+v", lapse)
	}

	select {
	case <-done:
		t.Fatalf("the beat ended with no slice run:\n%s", out)
	case <-time.After(200 * time.Millisecond):
	}

	rep := &report.Reporter{Config: cfg, ID: id, Store: h.store, GitHub: host(cfg), Warn: io.Discard}

	passed := filepath.Join(t.TempDir(), "passed.json")
	writeFile(t, passed, `{"passed": true, "tests": 1}`)

	var evs []report.SliceEvent
	for _, n := range []string{"a", "b", "c"} {
		evs = append(evs, report.SliceEvent{Suite: "e2e", Slice: "e2e/" + n + ".spec.ts", Label: "@pipelinegen_deps//slices:e2e/" + n + ".spec.ts", Result: passed})
	}

	if _, err := rep.Slices(t.Context(), evs); err != nil {
		t.Fatal(err)
	}

	beatEnds(t, done, 30*time.Second)

	if !strings.Contains(out.String(), "every slice has a result or the suite ended: the beat ends") {
		t.Errorf("the beat said:\n%s", out)
	}
}

// A beat whose worker outlives a batch's, the batch's slice running for good, ends at the suite's time
// limit: the suite then lapses its heartbeat after that last beat, so the hold stays bounded by the
// suite's limit and its heartbeat from the build's start.
func TestABeatOutlivingABatchEndsAtTheSuitesLimit(t *testing.T) {
	beatFast(t, 20*time.Millisecond, 10*time.Millisecond)

	h := handedHead(t)
	id, cfg := reportID(h.ch), loadConfig(t, h.root)

	if err := report.RecordBegan(t.Context(), h.store, id, "e2e", ""); err != nil {
		t.Fatal(err)
	}

	started := time.Now()

	rep := &report.Reporter{Config: cfg, ID: id, Store: h.store, GitHub: host(cfg), Warn: io.Discard}
	if _, err := rep.Slices(t.Context(), []report.SliceEvent{{Suite: "e2e", Slice: "e2e/b.spec.ts", Label: "@pipelinegen_deps//slices:e2e/b.spec.ts", Running: true}}); err != nil {
		t.Fatal(err)
	}

	done, out := beatOn(t, h)

	// the suite's 90 minutes, a hundredth of a second each
	beatEnds(t, done, 30*time.Second)

	if !strings.Contains(out.String(), "the suite's time limit passed: the beat ends") {
		t.Fatalf("the beat said:\n%s", out)
	}

	refs, err := h.store.List(t.Context(), id.Prefix())
	if err != nil {
		t.Fatal(err)
	}

	lapse := report.SuiteLapse(cfg, refs, id, "e2e", time.Now())
	if !lapse.Beats || lapse.At.After(time.Now().Add(cfg.Heartbeat("e2e"))) || lapse.At.Before(started) {
		t.Fatalf("the suite's lapse after the beat ended: %+v", lapse)
	}
}

// A beat of a suite that already ended beats no more.
func TestABeatOfAnEndedSuiteEndsAtOnce(t *testing.T) {
	beatFast(t, 20*time.Millisecond, time.Second)

	h := handedHead(t)
	id, cfg := reportID(h.ch), loadConfig(t, h.root)

	if err := report.RecordBegan(t.Context(), h.store, id, "e2e", ""); err != nil {
		t.Fatal(err)
	}

	time.Sleep(1100 * time.Millisecond)

	rep := &report.Reporter{Config: cfg, ID: id, Store: h.store, GitHub: host(cfg), Warn: io.Discard}
	if _, err := rep.Suite(t.Context(), "e2e"); err != nil {
		t.Fatal(err)
	}

	done, out := beatOn(t, h)
	beatEnds(t, done, 30*time.Second)

	if _, ok, err := h.store.First(t.Context(), []string{id.BeatRef("e2e")}); err != nil || ok {
		t.Errorf("beat after the suite's end: %v %v\n%s", ok, err, out)
	}
}

func waitForRef(t *testing.T, h handed, ref string) map[string]gitstore.Ref {
	t.Helper()

	for range 300 {
		refs, err := h.store.List(t.Context(), reportID(h.ch).Prefix())
		if err != nil {
			t.Fatal(err)
		}

		if _, ok := refs[ref]; ok {
			return refs
		}

		time.Sleep(20 * time.Millisecond)
	}

	t.Fatalf("no %s", ref)

	return nil
}
