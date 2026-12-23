package report

import (
	"slices"
	"strings"
	"time"

	"github.com/sideways-works/pipelinegen/internal/config"
	"github.com/sideways-works/pipelinegen/internal/gitstore"
)

// SuiteLapses is the newest record of suite of id among refs, its start or any slice's start or end, and
// when the build that began the suite stops holding it if it writes nothing more: twice the suite's time
// limit later. A live build writes as each slice starts and ends, and a batch's wait for a worker counts
// against its own limit, so only a build that is gone stays silent that long.
func SuiteLapses(cfg *config.Config, refs map[string]gitstore.Ref, id ID, suite string) (time.Time, time.Time) {
	last := refs[id.BeganRef(suite)].Time

	for name, r := range refs {
		if strings.HasPrefix(name, id.Prefix()+suite+"/") && r.Time.After(last) {
			last = r.Time
		}
	}

	return last, last.Add(2 * time.Duration(cfg.SuiteMinutes(id.Run, suite)) * time.Minute)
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
