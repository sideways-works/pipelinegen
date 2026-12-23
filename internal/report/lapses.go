package report

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/sideways-works/pipelinegen/internal/config"
	"github.com/sideways-works/pipelinegen/internal/gitstore"
)

// BeatRef is where a build of suite beats while its work runs; suite names never start with "_", so it is
// none of the suite's own records.
func (id ID) BeatRef(suite string) string { return id.Prefix() + "_beat/" + suite }

const beatFile = "beat.json"

// WriteBeat writes a beat of the build of suite named build: the build's work still runs. Each beat
// writes over the last whatever it holds.
func WriteBeat(ctx context.Context, store *gitstore.Store, id ID, suite, build string) error {
	if err := errors.Join(id.Check(), checkName("suite", suite)); err != nil {
		return err
	}

	data, err := json.Marshal(struct {
		At    time.Time `json:"at"`
		Build string    `json:"build,omitempty"`
	}{time.Now().UTC(), build})
	if err != nil {
		return fmt.Errorf("beat: %w", err)
	}

	_, err = store.Write(ctx, id.Prefix()+" "+suite+" beats",
		gitstore.Update{Ref: id.BeatRef(suite), Any: true, Files: map[string][]byte{beatFile: append(data, '\n')}})

	return err
}

// A Lapse is when the build that began a suite stops holding it if it writes nothing more.
type Lapse struct {
	// Last is the suite's newest record: its start, any slice's start or end, or the build's beat.
	Last time.Time
	At   time.Time
	// Beats: the build beats, so the suite lapses its heartbeat after the newest record. A build that
	// doesn't, as one of a runner without the beat, holds it for twice the suite's time limit: a live
	// build writes as each slice starts and ends, and a batch's wait for a worker counts against its own
	// limit, so only a build that is gone stays silent that long.
	Beats bool
}

// SuiteLapse reads the lapse of suite of id from refs at now. A beat older than the suite's start is an
// earlier build's, and one stamped after now can't be measured from: neither counts. The beat is
// written with the store's write credential, as every record is, so a beat counts for no more than
// any other record a holder of it could write.
func SuiteLapse(cfg *config.Config, refs map[string]gitstore.Ref, id ID, suite string, now time.Time) Lapse {
	began := refs[id.BeganRef(suite)].Time
	l := Lapse{Last: began}

	for name, r := range refs {
		if strings.HasPrefix(name, id.Prefix()+suite+"/") && r.Time.After(l.Last) {
			l.Last = r.Time
		}
	}

	if beat, ok := refs[id.BeatRef(suite)]; ok && !beat.Time.Before(began) && !beat.Time.After(now) {
		l.Beats = true

		if beat.Time.After(l.Last) {
			l.Last = beat.Time
		}

		l.At = l.Last.Add(cfg.Heartbeat(suite))

		return l
	}

	return unbeaten(cfg, id, suite, l)
}

func unbeaten(cfg *config.Config, id ID, suite string, l Lapse) Lapse {
	l.Beats = false
	l.At = l.Last.Add(2 * time.Duration(cfg.SuiteMinutes(id.Run, suite)) * time.Minute)

	return l
}

// HeldLapse is SuiteLapse of a build that may still run: the beat is a task of its own beside the work,
// which may die or have its writes refused while the work goes on, so a slice recorded running holds
// the suite until its start and the suite's time limit, whatever the beat says. Slice states that can't
// be read hold the suite as though the build didn't beat.
func HeldLapse(ctx context.Context, store *gitstore.Store, cfg *config.Config, refs map[string]gitstore.Ref, id ID, suite string, now time.Time) Lapse {
	l := SuiteLapse(cfg, refs, id, suite, now)
	if !l.Beats {
		return l
	}

	states, err := SliceStates(ctx, store, id)
	if err != nil {
		return unbeaten(cfg, id, suite, l)
	}

	limit := time.Duration(cfg.SuiteMinutes(id.Run, suite)) * time.Minute

	for key, state := range states {
		name, ok := strings.CutPrefix(key, suite+"/")
		if !ok || state != Running {
			continue
		}

		if until := refs[id.StateRef(suite, name)].Time.Add(limit); until.After(l.At) {
			l.At = until
		}
	}

	return l
}

// FailedOf names, sorted, the slices of states (as SliceStates keys them) that failed, each as its suite
// and its name.
func FailedOf(states map[string]State) []string {
	var failed []string

	for key, state := range states {
		if state == Failed {
			suite, slice, _ := strings.Cut(key, "/")
			failed = append(failed, suite+" "+slice)
		}
	}

	slices.Sort(failed)

	return failed
}
