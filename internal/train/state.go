// Package train lands pull requests on a branch a few at a time. Each call of Step looks at the
// train in flight and moves it one step: a candidate built and handed to the train run's suites, a
// green one pushed as the branch's tip and promoted to the branch run, a red one tried again with
// fewer pull requests. The train's state lives in the store, written only over the state the step
// read, so two steps at once never both act: the second finds the state moved and does nothing.
package train

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/sideways-works/pipelinegen/internal/gitstore"
	"github.com/sideways-works/pipelinegen/internal/report"
	"github.com/sideways-works/pipelinegen/plugin"
)

// State is a train run's trains: the one in flight and the pull requests no train takes again at
// their head.
type State struct {
	// Next is the number the next train takes.
	Next int `json:"next"`
	// Train is the train in flight, nil between trains.
	Train *Candidate `json:"train,omitempty"`
	// Left are the heads no train takes again, by "<change>@<head>": a push makes a new head.
	Left map[string]string `json:"left,omitempty"`
	// Titles are the titles refused at each head, by "<change>@<head>": a pull request whose title is
	// refused is said so once, and joins a train once it is renamed.
	Titles map[string]string `json:"titles,omitempty"`
	// commit is the store's commit of the state read, which a write must find unchanged.
	commit string
}

// Candidate is a train's current try: its pull requests squashed in order onto Base.
type Candidate struct {
	N int `json:"n"`
	// Try counts the candidates of this train: a red or outdated one is built again.
	Try     int       `json:"try"`
	Base    string    `json:"base"`
	Commit  string    `json:"commit"`
	Branch  string    `json:"branch"`
	Members []Member  `json:"members"`
	Built   time.Time `json:"built"`
	// Handed is when the candidate was last handed to the run, Times how often.
	Handed time.Time `json:"handed"`
	Times  int       `json:"times"`
	// Errored is the newest suite end of the errored run it was last handed on again for: the run reads
	// as errored by those ends until the build it was handed to ends its suites again.
	Errored time.Time `json:"errored,omitzero"`
	// Landed is set once the branch holds the candidate: what follows (promotion, closing) is
	// finished by whichever step comes next.
	Landed bool `json:"landed,omitempty"`
}

// Member is one pull request of a candidate and the commit it is in it.
type Member struct {
	Change string        `json:"change"`
	Number int           `json:"number"`
	Head   string        `json:"head"`
	Branch string        `json:"branch,omitempty"`
	Title  string        `json:"title"`
	Author plugin.Person `json:"author"`
	Commit string        `json:"commit"`
}

// ID is the candidate's run of run, as its records name it.
func (c *Candidate) ID(run string) report.ID {
	return report.ID{Run: run, Change: c.Change(), Commit: c.Commit, Proposed: true}
}

// Change is the train's change id: one for all its tries, so a try carries over what passed in the one
// before it.
func (c *Candidate) Change() string { return "train-" + strconv.Itoa(c.N) }

const stateFile = "train.json"

// StateRef is where a train run keeps its trains.
func StateRef(run string) string { return "refs/pipelinegen/trains/" + run }

// ErrMoved is a state another step wrote since this one read it.
var ErrMoved = errors.New("another train step moved the train first")

func readState(ctx context.Context, store *gitstore.Store, run string) (State, error) {
	ref, ok, err := store.First(ctx, []string{StateRef(run)})
	if err != nil || !ok {
		return State{Next: 1}, err
	}

	data, ok, err := store.File(ctx, ref.Commit, stateFile)
	if err != nil {
		return State{}, fmt.Errorf("train: %w", err)
	}

	st := State{Next: 1}
	if ok {
		if err := json.Unmarshal(data, &st); err != nil {
			return State{}, fmt.Errorf("train: %s: %w", StateRef(run), err)
		}
	}

	st.commit = ref.Commit

	return st, nil
}

// Members are the pull requests of the train in flight when it is train n's try at commit; false when
// the train in flight is another, or another try.
func Members(ctx context.Context, store *gitstore.Store, run string, n int, commit string) ([]Member, bool, error) {
	st, err := readState(ctx, store, run)
	if err != nil {
		return nil, false, err
	}

	if st.Train == nil || st.Train.N != n || st.Train.Commit != commit {
		return nil, false, nil
	}

	return st.Train.Members, true, nil
}

func writeState(ctx context.Context, store *gitstore.Store, run string, st State, why string) (State, error) {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return st, fmt.Errorf("train: %w", err)
	}

	written, err := store.Write(ctx, "train "+run+": "+why, gitstore.Update{
		Ref: StateRef(run), Old: st.commit, Files: map[string][]byte{stateFile: append(data, '\n')},
	})
	if errors.Is(err, gitstore.ErrStale) {
		return st, ErrMoved
	}

	if err != nil {
		return st, fmt.Errorf("train: %w", err)
	}

	st.commit = written[StateRef(run)]

	return st, nil
}

func leftKey(change, head string) string { return change + "@" + head }
