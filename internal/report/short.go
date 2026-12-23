package report

import (
	"context"
	"time"

	"github.com/sideways-works/pipelinegen/internal/gitstore"
)

// shortFile is a suite end's record that the run's only gap is slices short of memory or of a worker: newer than
// every suite build's start and end, it is the run's last word, and the sweep hands it on again.
const shortFile = "short.json"

// ShortRef marks a run left with only slices not run for want of memory or of a worker.
func (id ID) ShortRef() string { return id.Prefix() + "_short" }

// ShortOnly tells a run whose slices all ended and passed but at least one never started for want of
// memory, or never started at all as when no worker took its batch; a failed slice keeps it from being
// handed on, so no failing test runs again unasked.
func ShortOnly(run Run) bool {
	short := false

	for _, s := range run.Suites {
		for _, sl := range s.Slices {
			switch {
			case sl.ShortOfMemory() || sl.NeverStarted || len(sl.Failures) > 0 && sl.Failures[0].Test == OOMTest:
				short = true
			case sl.State != Passed:
				return false
			}
		}
	}

	return short
}

// markShort writes the run's mark when ShortOnly holds; a write that fails only warns, as the states
// already say what didn't run.
func (r *Reporter) markShort(ctx context.Context, run Run) {
	if !ShortOnly(run) {
		return
	}

	data, err := encode(struct {
		At time.Time `json:"at"`
	}{r.now()})
	if err == nil {
		_, err = r.Store.Write(ctx, r.ID.Prefix()+" short of memory", gitstore.Update{Ref: r.ID.ShortRef(), Any: true, Files: map[string][]byte{shortFile: data}})
	}

	if err != nil {
		r.warnf("marking the run's slices not run for want of memory or a worker, for the sweep: %v", err)
	}
}
