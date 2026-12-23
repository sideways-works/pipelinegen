package train

import (
	"testing"
	"time"

	"github.com/sideways-works/pipelinegen/internal/gitstore/storetest"
	"github.com/sideways-works/pipelinegen/internal/report"
)

// A candidate handed on again because its suite's build was lost gets its
// new hand-off's time: the lost build's start doesn't make every later step
// hand it on once more, so the train doesn't give its pull requests up a
// few minutes later, while the new build still waits for the lost one's
// hold on the suite to lapse (twice the suite's limit from its last record).
func TestAuditACandidateHandedOnForALostBuildIsNotHandedOnAtEveryStep(t *testing.T) {
	w := newWorld(t)
	w.mainRan(w.tip("main"))
	w.pr(1, map[string]string{"c.txt": "one\n"})

	w.step()

	c := w.state().Train
	handed := w.now

	store := storetest.Open(t, w.store)
	store.Clock = func() time.Time { return w.now }

	// the suite begins five minutes after the hand-off; then its worker is lost
	w.now = handed.Add(5 * time.Minute)

	if err := report.ClaimBegan(t.Context(), store, c.ID("train"), "unit", report.AnyBegan, report.Began{}); err != nil {
		t.Fatal(err)
	}

	// past the suite's limit and the time to begin from its start: handed on
	w.now = handed.Add(140 * time.Minute)
	w.step()

	if got := w.state().Train; got == nil || got.Times != 2 {
		t.Fatalf("setup: not handed on for the lost build: %+v\n%s", got, w.stdout.String())
	}

	// a minute and two minutes later
	for _, at := range []time.Duration{141 * time.Minute, 142 * time.Minute} {
		w.now = handed.Add(at)
		w.step()
	}

	if got := w.state().Train; got == nil || got.N != c.N || got.Times != 2 {
		t.Fatalf("two minutes after the hand-on for the lost build, handed on again or given up: %+v\n%s", got, w.stdout.String())
	}
}
