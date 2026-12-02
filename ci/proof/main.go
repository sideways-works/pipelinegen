// Command proof plans changes to a small fixture repository through the released Go plugins and
// prints what each plan selected; docs/proof.md describes it, its flags and its variables.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/sideways-works/pipelinegen/internal/proof"
)

const usage = "usage: bazel run //ci/proof -- [--book] [--newest | --source] <work dir>"

// proofBooking is what a proof asks the worker's broker for: its planning servers' memory and cores,
// for about the minutes a proof takes.
var proofBooking = []string{"wait", "job", "proof", "--root", ".", "--mb", "8192", "--cores", "6", "--minutes", "30"}

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	o := proof.Options{
		Tool: os.Getenv("PIPELINEGEN"), Plugins: os.Getenv("PLUGINS"), BazelDiff: os.Getenv("BAZEL_DIFF"),
		Heap: os.Getenv("PROOF_BAZEL_HEAP"), Token: os.Getenv("GITHUB_TOKEN"),
		Stdout: os.Stdout, Stderr: os.Stderr,
	}

	var book bool

	args = modeFlags(&o, &book, args)
	if len(args) != 1 || (o.Newest && o.Source) {
		fmt.Fprintln(os.Stderr, usage)

		return 2
	}

	if err := o.ModeFromEnv(os.Getenv("PROOF_NEWEST"), os.Getenv("PROOF_TOOL")); err != nil {
		fmt.Fprintln(os.Stderr, err)

		return 2
	}

	o.Work = args[0]

	workers, ok := proofWorkers()
	if !ok {
		return 2
	}

	o.Workers = workers

	root, err := checkout()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)

		return 2
	}

	o.Root = root

	// a stopped run exits, and stops the servers it started on the way
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer stop()

	if book {
		if err := booking(ctx, root, false); err != nil {
			fmt.Fprintln(os.Stderr, err)

			return 1
		}

		defer func() { _ = booking(context.WithoutCancel(ctx), root, true) }() //nolint:errcheck // a release that fails lets the lease run out
	}

	err = proof.Run(ctx, o)

	switch {
	case ctx.Err() != nil:
		return 143
	case errors.Is(err, proof.ErrUsage):
		fmt.Fprintln(os.Stderr, err)

		return 2
	case errors.Is(err, proof.ErrDiffers):
		return 1
	case err != nil:
		fmt.Fprintln(os.Stderr, err)

		return 1
	}

	return 0
}

// proofWorkers is PROOF_WORKERS, 0 when empty: the proof's own default.
func proofWorkers() (int, bool) {
	w := os.Getenv("PROOF_WORKERS")
	if w == "" {
		return 0, true
	}

	n, err := strconv.Atoi(w)
	if err != nil || n < 1 {
		fmt.Fprintln(os.Stderr, "PROOF_WORKERS is no number of workers:", w)

		return 0, false
	}

	return n, true
}

func modeFlags(o *proof.Options, book *bool, args []string) []string {
	for len(args) > 0 {
		switch args[0] {
		case "--book":
			*book = true
		case "--newest":
			o.Newest = true
		case "--source":
			o.Source = true
		default:
			return args
		}

		args = args[1:]
	}

	return args
}

// booking asks the worker's broker, through the checkout's tool, for what the proof uses, or with
// release hands it back: a proof in a CI task on a shared worker.
func booking(ctx context.Context, root string, release bool) error {
	args := append([]string{"run", "./cmd/pipelinegen"}, proofBooking...)
	if release {
		args = append(args, "--release")
	}

	cmd := exec.CommandContext(ctx, "go", args...) //nolint:gosec // the checkout's own tool
	cmd.Dir, cmd.Stdout, cmd.Stderr = root, os.Stdout, os.Stderr

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("book: pipelinegen %s: %w", strings.Join(proofBooking, " "), err)
	}

	return nil
}

func checkout() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("checkout: %w", err)
	}

	for {
		if _, err := os.Stat(filepath.Join(dir, "ci", "proof", "pins")); err == nil {
			return dir, nil
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("run it in pipelinegen's checkout: no ci/proof/pins above here") //nolint:err113 // said once, to the person
		}

		dir = parent
	}
}
