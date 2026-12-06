package report

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/sideways-works/pipelinegen/internal/gitstore"
)

// A commit a branch run runs no round of, because a later commit's run covers it: a continuous run's
// commit a newer one overtook, or a commit a train landed below its candidate's tip, which the train
// tested together with the rest.
const (
	SupersededPrefix = refRoot + "superseded/"
	SupersededFile   = "superseded.json"
)

// SupersededRef is where run's record of commit's being covered lives.
func SupersededRef(run, commit string) string { return SupersededPrefix + run + "/" + short(commit) }

// Superseded says which later commit's run covers a commit, and why.
type Superseded struct {
	Change string    `json:"change"`
	Commit string    `json:"commit"`
	Tip    string    `json:"tip"`
	At     time.Time `json:"at"`
	JobURL string    `json:"job_url,omitempty"`
	// Why is what the commit's run says instead of running; empty, a newer commit overtook it.
	Why string `json:"why,omitempty"`
}

// Said is the line a step and the run's status say of the commit.
func (s Superseded) Said() string {
	if s.Why != "" {
		return s.Why
	}

	return "superseded by " + short(s.Tip) + ": not run, the newer commit's run covers it"
}

// SupersededUpdate is the write of run's record that s's commit is covered, for a writer that writes it
// with others in one write.
func SupersededUpdate(run string, s Superseded) (gitstore.Update, error) {
	data, err := json.Marshal(s)
	if err != nil {
		return gitstore.Update{}, fmt.Errorf("superseded: %w", err)
	}

	return gitstore.Update{Ref: SupersededRef(run, s.Commit), Any: true, Files: map[string][]byte{SupersededFile: append(data, '\n')}}, nil
}

// ReadSuperseded reads run's record of commit's being covered, if it has one.
func ReadSuperseded(ctx context.Context, store *gitstore.Store, run, commit string) (Superseded, bool, error) {
	ref, ok, err := store.First(ctx, []string{SupersededRef(run, commit)})
	if err != nil || !ok {
		return Superseded{}, false, err
	}

	data, ok, err := store.File(ctx, ref.Commit, SupersededFile)
	if err != nil || !ok {
		return Superseded{}, false, err
	}

	var s Superseded
	if err := json.Unmarshal(data, &s); err != nil {
		return Superseded{}, false, fmt.Errorf("%s: %w", ref.Name, err)
	}

	return s, true, nil
}
