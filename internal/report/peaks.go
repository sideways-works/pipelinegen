package report

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/sideways-works/pipelinegen/internal/gitstore"
)

// A suite's recent memory peaks and cores, by slice, in one ref the trusted runs' suite ends keep:
// `batches` predicts each batch's peak and cores from it, and a batch waits for them before it starts.
const (
	peaksFile   = "peaks.json"
	PeaksKept   = 10
	peakRetries = 3
)

func PeaksRef(suite string) string { return refRoot + "peaks/" + suite }

// StepPeaksRef keeps the recent peaks, cores and seconds of the pipeline's own steps, by step: such a step
// waits for the memory and the cores they predict before its heavy part, and holds its cores for about as
// long as it took.
const StepPeaksRef = refRoot + "step-peaks"

type peakSample struct {
	MB     int64  `json:"mb"`
	Commit string `json:"commit"`
	// Cores is the slice's CPU seconds over its seconds: the cores it kept busy on average.
	Cores float64 `json:"cores,omitempty"`
	// Seconds is how long a step of the pipeline's own took from its start, or a slice its own parts, as
	// its batch's journal timed them; the batch's other slices' time is not in it.
	Seconds float64 `json:"seconds,omitempty"`
	// Run is the run that measured it: the same slice takes longer in a run of more parameter sets.
	Run string `json:"run,omitempty"`
}

// Peak is what a slice or a step used at one commit in Run: the most memory, in MB, its cores and its
// seconds, each 0 when unmeasured.
type Peak struct {
	MB      int64
	Cores   float64
	Seconds float64
	Run     string
}

type peaksDoc struct {
	Slices map[string][]peakSample `json:"slices"`
}

func readPeaks(ctx context.Context, store *gitstore.Store, at string) (peaksDoc, string, error) {
	doc := peaksDoc{Slices: map[string][]peakSample{}}

	ref, ok, err := store.First(ctx, []string{at})
	if err != nil || !ok {
		return doc, "", err
	}

	data, ok, err := store.File(ctx, ref.Commit, peaksFile)
	if err != nil {
		return doc, "", err
	}

	// a file that won't read is written anew
	if ok && json.Unmarshal(data, &doc) != nil || doc.Slices == nil {
		doc.Slices = map[string][]peakSample{}
	}

	return doc, ref.Commit, nil
}

// Peaks reads a suite's recent peaks, oldest first, in MB, by slice.
func Peaks(ctx context.Context, store *gitstore.Store, suite string) (map[string][]int64, error) {
	out, err := peaksAt(ctx, store, PeaksRef(suite))
	if err != nil {
		return nil, fmt.Errorf("peaks of %s: %w", suite, err)
	}

	return out, nil
}

// StepUse is what a step of the pipeline's own used at its recent commits, oldest first: its peaks in MB,
// its cores and its seconds, each only where measured.
type StepUse struct {
	MB      []int64
	Cores   []float64
	Seconds []float64
}

// StepUses reads the recent use of the pipeline's own steps, by step.
func StepUses(ctx context.Context, store *gitstore.Store) (map[string]StepUse, error) {
	doc, _, err := readPeaks(ctx, store, StepPeaksRef)
	if err != nil {
		return nil, fmt.Errorf("the steps' peaks: %w", err)
	}

	out := map[string]StepUse{}

	for name, samples := range doc.Slices {
		var u StepUse

		for _, s := range samples {
			if s.MB > 0 {
				u.MB = append(u.MB, s.MB)
			}

			if s.Cores > 0 {
				u.Cores = append(u.Cores, s.Cores)
			}

			if s.Seconds > 0 {
				u.Seconds = append(u.Seconds, s.Seconds)
			}
		}

		out[name] = u
	}

	return out, nil
}

func peaksAt(ctx context.Context, store *gitstore.Store, at string) (map[string][]int64, error) {
	doc, _, err := readPeaks(ctx, store, at)
	if err != nil {
		return nil, err
	}

	out := map[string][]int64{}

	for name, samples := range doc.Slices {
		for _, s := range samples {
			// a slice's cores may be recorded without its peak
			if s.MB > 0 {
				out[name] = append(out[name], s.MB)
			}
		}
	}

	return out, nil
}

// Cores reads a suite's recent cores, oldest first, by slice: each the CPU seconds a slice used over
// its seconds.
func Cores(ctx context.Context, store *gitstore.Store, suite string) (map[string][]float64, error) {
	doc, _, err := readPeaks(ctx, store, PeaksRef(suite))
	if err != nil {
		return nil, fmt.Errorf("cores of %s: %w", suite, err)
	}

	out := map[string][]float64{}

	for name, samples := range doc.Slices {
		for _, s := range samples {
			if s.Cores > 0 {
				out[name] = append(out[name], s.Cores)
			}
		}
	}

	return out, nil
}

// Timed is a slice's own time in one run, in seconds.
type Timed struct {
	Run     string
	Seconds float64
}

// SliceSeconds reads a suite's recent times, oldest first, by slice: each slice's own time in a trusted
// run, as its batch's journal timed it.
func SliceSeconds(ctx context.Context, store *gitstore.Store, suite string) (map[string][]Timed, error) {
	doc, _, err := readPeaks(ctx, store, PeaksRef(suite))
	if err != nil {
		return nil, fmt.Errorf("times of %s: %w", suite, err)
	}

	out := map[string][]Timed{}

	for name, samples := range doc.Slices {
		for _, s := range samples {
			if s.Seconds > 0 {
				out[name] = append(out[name], Timed{Run: s.Run, Seconds: s.Seconds})
			}
		}
	}

	return out, nil
}

// recordPeaks adds a trusted run's peaks, one per slice and commit, so a suite's end told again adds
// nothing; a proposed change's run never writes them, and a failed write only warns.
func (r *Reporter) recordPeaks(ctx context.Context, run Run, suite string) {
	if r.ID.Proposed || r.Store.Proposed {
		return
	}

	measured := map[string]Peak{}

	for _, s := range run.Suites {
		if s.Name != suite {
			continue
		}

		for _, sl := range s.Slices {
			// a slice stopped before its end ran only part of its time
			secs := sl.Seconds
			if sl.State != Passed {
				secs = 0
			}

			if sl.PeakMB > 0 || sl.Cores > 0 || secs > 0 {
				measured[sl.display()] = Peak{MB: sl.PeakMB, Cores: sl.Cores, Seconds: secs, Run: r.ID.Run}
			}
		}
	}

	if len(measured) == 0 {
		return
	}

	if err := AddPeaks(ctx, r.Store, suite, r.ID.Commit, measured); err != nil {
		r.warnf("keeping %s's memory peaks: %v", suite, err)
	}
}

// AddPeaks adds a peak, cores and seconds per slice measured at commit to a suite's peaks, the last
// PeaksKept of each; one already there of the same commit gives way to it.
func AddPeaks(ctx context.Context, store *gitstore.Store, suite, commit string, measured map[string]Peak) error {
	return addPeaksAt(ctx, store, PeaksRef(suite), "peaks of "+suite, commit, measured)
}

// AddStepPeak adds what a step of the pipeline's own used at commit, its peak, cores and seconds, to the
// steps' peaks, the last PeaksKept of each step; one already there of the same commit gives way to it.
func AddStepPeak(ctx context.Context, store *gitstore.Store, step, commit string, used Peak) error {
	return addPeaksAt(ctx, store, StepPeaksRef, "peak of "+step, commit, map[string]Peak{step: used})
}

func addPeaksAt(ctx context.Context, store *gitstore.Store, at, what, commit string, measured map[string]Peak) error {
	var err error

	for range peakRetries {
		if err = addPeaks(ctx, store, at, what, commit, measured); !errors.Is(err, gitstore.ErrStale) {
			break
		}
	}

	return err
}

func addPeaks(ctx context.Context, store *gitstore.Store, at, what, full string, measured map[string]Peak) error {
	doc, old, err := readPeaks(ctx, store, at)
	if err != nil {
		return err
	}

	commit, added := short(full), false

	for _, name := range slices.Sorted(maps.Keys(measured)) {
		// a commit counts once, as the run that measured it last saw it: a commit run twice weighs no
		// more, and the same end told again changes nothing
		m := measured[name]
		sample := peakSample{MB: m.MB, Commit: commit, Cores: m.Cores, Seconds: m.Seconds, Run: m.Run}

		if slices.Contains(doc.Slices[name], sample) {
			continue
		}

		samples := slices.DeleteFunc(doc.Slices[name], func(s peakSample) bool { return s.Commit == commit })
		samples = append(samples, sample)
		doc.Slices[name], added = samples[max(len(samples)-PeaksKept, 0):], true
	}

	if !added {
		return nil
	}

	data, err := encode(doc)
	if err != nil {
		return err
	}

	_, err = store.Write(ctx, what, gitstore.Update{Ref: at, Old: old, Files: map[string][]byte{peaksFile: data}})

	return err
}
