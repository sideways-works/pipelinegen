package train

import (
	"testing"
	"time"

	"github.com/sideways-works/pipelinegen/internal/gitstore/storetest"
	"github.com/sideways-works/pipelinegen/internal/report"
)

// A candidate handed on again for its errored run whose new build began a
// suite and then died (its worker lost, nothing left to write the suite's
// end) is not waited for forever: the train hands it on again, or leaves
// it, once that build has had far longer than any suite runs.
func TestAuditAnErroredRunWhoseNewBuildDiedDoesntHoldTheTrainForever(t *testing.T) {
	w := newWorld(t)
	w.mainRan(w.tip("main"))
	w.pr(1, map[string]string{"c.txt": "one\n"})

	w.step()

	c := w.state().Train
	w.erred(c)
	w.step()

	if got := w.state().Train; got == nil || got.Times != 2 {
		t.Fatalf("setup: not handed on for its error: %+v\n%s", got, w.stdout.String())
	}

	// the build it went to began the suite, then its worker was lost
	time.Sleep(1100 * time.Millisecond)

	if err := report.ClaimBegan(t.Context(), storetest.Open(t, w.store), c.ID("train"), "unit", report.AnyBegan, report.Began{}); err != nil {
		t.Fatal(err)
	}

	w.now = w.now.Add(7 * 24 * time.Hour)
	w.step()

	if got := w.state().Train; got != nil && got.N == c.N && got.Times == 2 {
		t.Fatalf("a week on, the train still waits for a build that began and never ended: %+v\n%s", got, w.stdout.String())
	}
}
