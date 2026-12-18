package cli

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sideways-works/pipelinegen/internal/config"
	"github.com/sideways-works/pipelinegen/internal/report"
)

// endStoppedIn is a stopped build's step: end of the run of the build's checkout, the trigger at the
// world's first commit, with the world's config.
func (w *continuousWorld) endStoppedIn(t *testing.T) (string, string, int) {
	t.Helper()

	if out, err := exec.CommandContext(t.Context(), "git", "-C", w.trigger, "checkout", "-q", "-B", "main", w.first).CombinedOutput(); err != nil {
		t.Fatalf("checkout: %v: %s", err, out)
	}

	return run(t, "end", "--run", "full", "--trigger", w.trigger, "--config", filepath.Join(w.root, config.FileName))
}

// A stopped build's step ends the round its plan wrote, under the name plan gave it, so the next build
// stops waiting for it; the slices it never ran say the build was stopped, and a second end, as a step
// taken over by another worker, leaves the round as it is.
func TestAStoppedBuildEndsItsRound(t *testing.T) {
	w := newContinuousWorld(t)
	first := w.first
	w.startRound(t, first)

	second := w.push()
	done, said := w.decideSaying(t, second)

	within(t, said, "the build's wait for the round in progress")

	stdout, stderr, code := w.endStoppedIn(t)
	if code != 0 || stdout != "full main "+first[:12]+": suite e2e ended as its build was stopped\n" {
		t.Fatalf("end: %d %q %s", code, stdout, stderr)
	}

	if got := <-done; got.err != nil || !got.run {
		t.Fatalf("the build waiting for a round its build's stop ended: %+v", got)
	}

	id := reportID(w.change(first))

	ref, ok, err := w.store.First(t.Context(), []string{id.EndRef("e2e")})
	if err != nil || !ok {
		t.Fatalf("no end mark: %v %v", ok, err)
	}

	mark, _, err := w.store.File(t.Context(), ref.Commit, "end.json")
	if err != nil || !strings.Contains(string(mark), buildStopped.why) {
		t.Fatalf("the end mark doesn't say the build was stopped: %s %v", mark, err)
	}

	stdout, stderr, code = w.endStoppedIn(t)
	if code != 0 || !strings.HasPrefix(stdout, "full main "+first[:12]+": suite e2e had ended at ") || !strings.HasSuffix(stdout, ": left as it is\n") {
		t.Fatalf("a second end: %d %q %s", code, stdout, stderr)
	}
}

// A build stopped after its round began and before its plan ends the round all the same.
func TestABuildStoppedBeforeItsPlanEndsItsRound(t *testing.T) {
	w := newContinuousWorld(t)

	id := reportID(w.change(w.first))
	if _, err := report.RecordRound(t.Context(), w.store, id, report.RoundStarted, report.By{}, ""); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code := w.endStoppedIn(t)
	if code != 0 || stdout != "full main "+w.first[:12]+": the round ended as its build was stopped before its plan\n" {
		t.Fatalf("end: %d %q %s", code, stdout, stderr)
	}

	if ended, err := endedByHand(t.Context(), w.store, id); err != nil || !ended {
		t.Fatalf("the round isn't ended: %v %v", ended, err)
	}
}

// A build stopped before it recorded anything has nothing to end: its step passes and writes nothing.
func TestABuildStoppedBeforeItRecordedAnythingEndsNothing(t *testing.T) {
	w := newContinuousWorld(t)

	stdout, stderr, code := w.endStoppedIn(t)
	if code != 0 || stdout != "full main "+w.first[:12]+": the build recorded nothing: nothing to end\n" {
		t.Fatalf("end: %d %q %s", code, stdout, stderr)
	}

	if ended, err := endedByHand(t.Context(), w.store, reportID(w.change(w.first))); err != nil || ended {
		t.Fatalf("a run nothing recorded was marked ended: %v %v", ended, err)
	}
}

func TestEndTakesTheChangeByHandOrFromTheTrigger(t *testing.T) {
	w := newContinuousWorld(t)
	cfg := filepath.Join(w.root, config.FileName)

	for why, args := range map[string][]string{
		"--trigger and --commit": {"--trigger", w.trigger, "--commit", w.first[:12]},
		"--trigger and --change": {"--trigger", w.trigger, "--change", "main"},
		"--fetch alone":          {"--fetch", "https://example.test/r.git", "--commit", w.first[:12]},
	} {
		if _, _, code := run(t, append([]string{"end", "--run", "full", "--config", cfg}, args...)...); code != 2 {
			t.Errorf("%s: exit %d, not 2", why, code)
		}
	}
}
