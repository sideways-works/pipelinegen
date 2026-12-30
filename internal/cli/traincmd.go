package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/sideways-works/pipelinegen/internal/affected"
	"github.com/sideways-works/pipelinegen/internal/gitx"
	"github.com/sideways-works/pipelinegen/internal/runs"
	"github.com/sideways-works/pipelinegen/internal/train"
	"github.com/sideways-works/pipelinegen/plugin"
)

// runTrain moves a train run's train one step: it builds the next candidate of the pull requests ready to
// land, lands a green one on the branch, tries a red one again with fewer, or hands one on whose run
// never began. A candidate to plan goes to <out>/plan/<change>, one to hand to its suites again to
// <out>/handoff/<change>, each a run.json as a forge's sweep writes it. It runs where the config is
// trusted and holds the land token, which pushes; it runs no pull request's code.
func runTrain(ctx context.Context, args []string, stdout io.Writer) (err error) {
	var (
		c                       common
		run, out, work, propose string
	)

	fs := flag.NewFlagSet("train", flag.ContinueOnError)
	c.register(fs)
	textVar(fs, &run, "run", "", "the train run, by its name in the config")
	pathVar(fs, &out, "out", "train", "where the hand-offs go: plan/<change> to plan, handoff/<change> to hand to the suites again", writes)
	pathVar(fs, &propose, "propose", "", "on piperun: also propose each candidate handed on as a change, in this propose.json ($PIPERUN_EMIT/propose.json), its files the hand-off's directory, relative to the working directory, so --out must lie under it", writes)
	pathVar(fs, &work, "work", "", "the step's scratch directory, for the train's repository (default: a temporary one)", writes)

	if err := parse(ctx, fs, args); err != nil {
		return err
	}

	cfg, err := c.load()
	if err != nil {
		return err
	}

	r, ok := cfg.Runs[run]
	if !ok || r.Trigger.Train == nil {
		return fmt.Errorf("%w: -run names no train run of the config: %q", errUsage, run)
	}

	if !cfg.Reports() {
		return fmt.Errorf("%w: run %s is a train, which needs a host that lists pull requests and closes them: the github section", errUsage, run)
	}

	if work == "" {
		if work, err = os.MkdirTemp("", "pipelinegen-train-*"); err != nil {
			return fmt.Errorf("train: %w", err)
		}

		defer os.RemoveAll(work) //nolint:errcheck // scratch
	}

	gh := newGitHubHost(cfg)

	h, err := gh.open(ctx)
	if err != nil {
		return err
	}

	if err := canLand(h); err != nil {
		return err
	}

	store := openStore(cfg)
	defer closeStore(store, &err)

	remote := codeRemote(cfg)
	scope := httpsScope(remote)

	t := &train.Trainer{
		Config: cfg, Run: run, Store: store, Host: gh, Remote: remote,
		Read: runs.Auth{Scope: scope, Token: tokenFor(cfg, plugin.PurposeRead), Env: sshEnv(cfg, plugin.PurposeRead)},
		Land: runs.Auth{Scope: scope, Token: tokenFor(cfg, plugin.PurposeLand)},
		Work: work, Out: out, Propose: propose, Stdout: stdout, Now: time.Now,
		Everything: func(ctx context.Context, dir, base, head string) (string, error) {
			return affected.Everything(ctx, affected.Options{Config: cfg, Repo: gitx.Repo{Dir: dir}, Base: base, Head: head})
		},
	}

	return t.Step(ctx)
}
