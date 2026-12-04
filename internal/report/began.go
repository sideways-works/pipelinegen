package report

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/sideways-works/pipelinegen/internal/gitstore"
)

// A suite build's start record is written once the plan selected something of the suite, before its
// first batch, so whatever asks whether a suite began sees the build from its start.
const (
	beganDir  = "_began/"
	beganFile = "began.json"
)

func (id ID) BeganRef(suite string) string { return id.Prefix() + beganDir + suite }

type Began struct {
	Suite  string    `json:"suite"`
	At     time.Time `json:"at"`
	JobURL string    `json:"job_url,omitempty"`
	// Build is the build that began the suite, the same across its attempts, where the CI system tells
	// a build apart (piperun's build key); empty where it doesn't.
	Build string `json:"build,omitempty"`
}

// RecordBegan writes the start record of a build of suite in the run of
// id, over the one before.
func RecordBegan(ctx context.Context, store *gitstore.Store, id ID, suite, jobURL string) error {
	if err := errors.Join(id.Check(), checkName("suite", suite)); err != nil {
		return err
	}

	data, err := json.Marshal(Began{Suite: suite, At: time.Now().UTC(), JobURL: jobURL})
	if err != nil {
		return fmt.Errorf("start record: %w", err)
	}

	_, err = store.Write(ctx, id.Prefix()+" "+suite+" began",
		gitstore.Update{Ref: id.BeganRef(suite), Any: true, Files: map[string][]byte{beganFile: append(data, '\n')}})

	return err
}

// ErrBeganMeanwhile is a suite another build began between this build's read of its start record and
// its write of its own.
var ErrBeganMeanwhile = errors.New("another build began the suite meanwhile")

// AnyBegan, as ClaimBegan's over, writes the start record whatever it holds.
const AnyBegan = "any"

// ClaimBegan writes the start record of a build of suite over the version over, the record's commit
// as the build read it (empty: no record yet), so of two builds that start together one writes it and
// the other gets ErrBeganMeanwhile.
func ClaimBegan(ctx context.Context, store *gitstore.Store, id ID, suite, over string, b Began) error {
	if err := errors.Join(id.Check(), checkName("suite", suite)); err != nil {
		return err
	}

	b.Suite, b.At = suite, time.Now().UTC()

	data, err := json.Marshal(b)
	if err != nil {
		return fmt.Errorf("start record: %w", err)
	}

	_, err = store.Write(ctx, id.Prefix()+" "+suite+" began",
		gitstore.Update{Ref: id.BeganRef(suite), Old: over, Any: over == AnyBegan, Files: map[string][]byte{beganFile: append(data, '\n')}})
	if errors.Is(err, gitstore.ErrStale) {
		return fmt.Errorf("%w: %s", ErrBeganMeanwhile, suite)
	}

	return err
}

// ReadBegan reads a suite's start record at its version; a record that won't read is one of no build.
func ReadBegan(ctx context.Context, store *gitstore.Store, ref gitstore.Ref) (Began, error) {
	data, ok, err := store.File(ctx, ref.Commit, beganFile)
	if err != nil || !ok {
		return Began{}, err
	}

	var b Began
	if err := json.Unmarshal(data, &b); err != nil {
		return Began{}, nil //nolint:nilerr // a record that won't read names no build
	}

	return b, nil
}
