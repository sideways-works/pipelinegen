package launch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

var (
	errVersions = errors.New("versions")
	errNoTests  = errors.New("no tests")
)

// Lint checks that .tool-versions names the Go and golangci-lint that Bazel pins, runs
// golangci-lint over every package with a cache of its own, so no result of a run with another
// version or config is replayed, and then pipelinegen's own check of the checkout.
func (l *Launch) Lint(ctx context.Context) error {
	if err := l.versions(ctx); err != nil {
		return err
	}

	cache, err := os.MkdirTemp("", "pipelinegen-lint-cache-")
	if err != nil {
		return fmt.Errorf("lint: %w", err)
	}

	defer func() { _ = os.RemoveAll(cache) }() //nolint:errcheck // a scratch directory

	env := append(l.env(), "GOLANGCI_LINT_CACHE="+cache)
	if err := l.command(ctx, l.workspace, env, l.lint, "run", "./...").Run(); err != nil {
		return fmt.Errorf("lint: golangci-lint: %w", err)
	}

	code, err := l.run(ctx, l.workspace, "./cmd/pipelinegen", []string{"check"})
	if err != nil {
		return err
	}

	if code != 0 {
		return fmt.Errorf("lint: pipelinegen check exited %d", code) //nolint:err113 // its findings are above
	}

	return nil
}

func (l *Launch) versions(ctx context.Context) error {
	data, err := os.ReadFile(filepath.Join(l.workspace, ".tool-versions"))
	if err != nil {
		return fmt.Errorf("lint: %w", err)
	}

	goVersion, err := l.output(ctx, l.goTool, "env", "GOVERSION")
	if err != nil {
		return err
	}

	lintVersion, err := l.output(ctx, l.lint, "version", "--short")
	if err != nil {
		return err
	}

	return CheckVersions(string(data), map[string]string{
		"golang":        strings.TrimPrefix(goVersion, "go"),
		"golangci-lint": strings.TrimPrefix(lintVersion, "v"),
	})
}

func (l *Launch) output(ctx context.Context, name string, args ...string) (string, error) {
	var out bytes.Buffer

	cmd := l.command(ctx, l.workspace, l.env(), name, args...)
	cmd.Stdout = &out

	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("launch: %s %s: %w", filepath.Base(name), strings.Join(args, " "), err)
	}

	return strings.TrimSpace(out.String()), nil
}

// CheckVersions fails unless toolVersions (asdf's .tool-versions) names each tool at the version
// Bazel pins for it.
func CheckVersions(toolVersions string, pinned map[string]string) error {
	named := map[string]string{}

	for line := range strings.SplitSeq(toolVersions, "\n") {
		if f := strings.Fields(line); len(f) >= 2 && !strings.HasPrefix(f[0], "#") {
			named[f[0]] = f[1]
		}
	}

	var errs []error

	for _, tool := range sortedKeys(pinned) {
		if named[tool] != pinned[tool] {
			errs = append(errs, fmt.Errorf("%w: .tool-versions names %s %q, MODULE.bazel pins %s", errVersions, tool, named[tool], pinned[tool]))
		}
	}

	return errors.Join(errs...)
}

// The gate's ask of a shared worker's broker: what its tests and proof keep busy, for as long as they
// take, so the worker's batches see them and it backs off under the same CPU hold as they do.
var gateBooking = []string{"wait", "job", "gate", "--root", ".", "--mb", "8192", "--cores", "6", "--minutes", "75"}

// Gate is what a branch passes before it lands: build, vet and lint, then every test of pkgs and
// the proof with the tool built from the checkout, in work (a temporary directory when empty). With
// book, a CI task's gate first asks the worker's broker, through the tool it checks, for what it uses,
// and hands the cores back at its end.
func (l *Launch) Gate(ctx context.Context, work string, pkgs []string) error {
	if l.book {
		if err := l.stage("book", func() error { return l.booking(ctx, false) }); err != nil {
			return err
		}

		defer func() { _ = l.booking(context.WithoutCancel(ctx), true) }() //nolint:errcheck // a release that fails lets the lease run out
	}

	for _, s := range []struct {
		name string
		run  func() error
	}{
		{"build", func() error { return l.goCmd(ctx, l.Stdout, "build", "./...") }},
		{"vet", func() error { return l.goCmd(ctx, l.Stdout, "vet", "./...") }},
		{"lint", func() error { return l.Lint(ctx) }},
	} {
		if err := l.stage(s.name, s.run); err != nil {
			return err
		}
	}

	tally := &Tally{Out: l.Stdout}
	errTests := l.stage("tests", func() error { return l.tests(ctx, tally, pkgs) })

	sayf(l.Stdout, "== packages ok: %d, failed: %d\n", tally.OK, tally.Failed)

	for _, line := range tally.Failures {
		sayf(l.Stdout, "%s\n", line)
	}

	// the month runs where the gate runs the report package, in a repository that has it
	var errMonth error
	if _, err := os.Stat(filepath.Join(l.workspace, "internal", "report")); err == nil && slices.ContainsFunc(pkgs, namesReport) {
		errMonth = l.stage("month", func() error { return l.month(ctx) })
	}

	return errors.Join(errTests, errMonth, l.stage("proof", func() error { return l.proof(ctx, work) }))
}

// splitTests are the packages, by directory, whose tests take too long for one test binary's timeout: the
// gate runs each in so many shards of its tests by name, each a binary of its own, side by side with the
// other packages. Each shard counts as a package in the tally.
var splitTests = map[string]int{"internal/cli": 3}

func testArgs(more ...string) []string { return append([]string{"test", "-timeout", "60m"}, more...) }

// tests runs every test of pkgs, those of a package in splitTests in its shards.
func (l *Launch) tests(ctx context.Context, out io.Writer, pkgs []string) error {
	split, rest, err := l.splitPackages(ctx, pkgs)
	if err != nil {
		return err
	}

	if len(split) == 0 {
		return l.goCmd(ctx, out, testArgs(pkgs...)...)
	}

	var runs [][]string
	if len(rest) > 0 {
		runs = append(runs, testArgs(rest...))
	}

	for _, pkg := range slices.Sorted(maps.Keys(split)) {
		names, err := l.testNames(ctx, pkg)
		if err != nil {
			return err
		}

		// a list that comes back empty would run nothing and pass
		if len(names) == 0 {
			return fmt.Errorf("%w: go test -list of %s names no test to shard", errNoTests, pkg)
		}

		for _, shard := range shards(names, split[pkg]) {
			runs = append(runs, testArgs("-run", "^("+strings.Join(shard, "|")+")$", pkg))
		}
	}

	// stdout and stderr may be one writer, as a terminal is
	var mu sync.Mutex

	lines, errLines := &lineMux{mu: &mu, out: out}, &lineMux{mu: &mu, out: l.Stderr}
	errs := make([]error, len(runs))

	var wg sync.WaitGroup

	for i, args := range runs {
		wg.Go(func() {
			w, ew := lines.writer(), errLines.writer()

			cmd := l.command(ctx, l.workspace, l.env(), l.goTool, args...)
			cmd.Stdout, cmd.Stderr = w, ew
			errs[i] = cmd.Run()

			w.flush()
			ew.flush()
		})
	}

	wg.Wait()

	return errors.Join(errs...)
}

// splitPackages lists pkgs as go does, apart: the import paths of those splitTests names, with their shard
// counts, and the rest.
func (l *Launch) splitPackages(ctx context.Context, pkgs []string) (map[string]int, []string, error) {
	listed, err := l.output(ctx, l.goTool, append([]string{"list", "-f", "{{.ImportPath}} {{.Dir}}"}, pkgs...)...)
	if err != nil {
		return nil, nil, err
	}

	split := map[string]int{}

	var rest []string

	for line := range strings.SplitSeq(listed, "\n") {
		path, dir, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}

		rel, err := filepath.Rel(l.workspace, dir)
		if n := splitTests[filepath.ToSlash(rel)]; err == nil && n > 1 {
			split[path] = n
		} else {
			rest = append(rest, path)
		}
	}

	return split, rest, nil
}

// testNames are the tests, examples and fuzz tests of pkg, as go test lists them.
func (l *Launch) testNames(ctx context.Context, pkg string) ([]string, error) {
	listed, err := l.output(ctx, l.goTool, "test", "-list", ".", pkg)
	if err != nil {
		return nil, err
	}

	var names []string

	for line := range strings.SplitSeq(listed, "\n") {
		if testName.MatchString(line) {
			names = append(names, line)
		}
	}

	return names, nil
}

var testName = regexp.MustCompile(`^(Test|Example|Fuzz)[A-Za-z0-9_]*$`)

// shards deals names, sorted, into n shards in turn, leaving out empty ones.
func shards(names []string, n int) [][]string {
	sorted := slices.Sorted(slices.Values(names))
	out := make([][]string, n)

	for i, name := range sorted {
		out[i%n] = append(out[i%n], name)
	}

	return slices.DeleteFunc(out, func(s []string) bool { return len(s) == 0 })
}

// lineMux passes the output of commands running side by side on to out, a whole line at a time, so the
// tally reads every line of each.
type lineMux struct {
	mu  *sync.Mutex
	out io.Writer
}

func (m *lineMux) writer() *muxLines { return &muxLines{mux: m} }

type muxLines struct {
	mux     *lineMux
	partial []byte
}

func (w *muxLines) Write(p []byte) (int, error) {
	w.partial = append(w.partial, p...)

	if i := bytes.LastIndexByte(w.partial, '\n'); i >= 0 {
		w.mux.mu.Lock()
		_, err := w.mux.out.Write(w.partial[:i+1])
		w.mux.mu.Unlock()

		w.partial = slices.Clone(w.partial[i+1:])

		if err != nil {
			return 0, err //nolint:wrapcheck // a writer passing on
		}
	}

	return len(p), nil
}

// flush passes on what is left after the command's last line.
func (w *muxLines) flush() {
	if len(w.partial) == 0 {
		return
	}

	w.mux.mu.Lock()
	_, _ = w.mux.out.Write(append(w.partial, '\n')) //nolint:errcheck // the command's own error names it
	w.mux.mu.Unlock()
}

// monthTest simulates a month of runs against the refs store and checks that it stays bounded; it takes
// minutes, so the package's tests skip it and the gate runs it here, at its small size, with its day by
// day numbers in the log.
const monthTest = "^TestAMonthOfRunsStaysBounded$"

func namesReport(pkg string) bool {
	switch strings.TrimSuffix(pkg, "/") {
	case "./...", "./internal/...", "./internal/report", "./internal/report/...":
		return true
	}

	return false
}

func (l *Launch) month(ctx context.Context) error {
	cmd := l.command(ctx, l.workspace, append(l.env(), "PIPELINEGEN_TEST_MONTH=small"), l.goTool,
		"test", "-v", "-run", monthTest, "-timeout", "30m", "./internal/report/")
	cmd.Stdout = l.Stdout

	return cmd.Run() //nolint:wrapcheck // the stage names it
}

// booking asks the worker's broker for the gate's memory and cores, or with release hands them back. A
// broker it can't reach leaves the gate to its own reading of the worker, and never fails it.
func (l *Launch) booking(ctx context.Context, release bool) error {
	args := gateBooking
	if release {
		args = append(slices.Clone(args), "--release")
	}

	code, err := l.run(ctx, l.workspace, "./cmd/pipelinegen", args)
	if err != nil {
		return err
	}

	if code != 0 {
		return fmt.Errorf("gate: pipelinegen %s exited %d", strings.Join(args, " "), code) //nolint:err113 // its words are above
	}

	return nil
}

func (l *Launch) stage(name string, run func() error) error {
	start := time.Now()
	err := run()
	took := time.Since(start).Round(time.Second)

	if err != nil {
		sayf(l.Stdout, "== %s FAILED after %s\n", name, took)

		return fmt.Errorf("gate: %s: %w", name, err)
	}

	sayf(l.Stdout, "== %s ok (%s)\n", name, took)

	return nil
}

func (l *Launch) goCmd(ctx context.Context, stdout io.Writer, args ...string) error {
	cmd := l.command(ctx, l.workspace, l.env(), l.goTool, args...)
	cmd.Stdout = stdout

	return cmd.Run() //nolint:wrapcheck // the stage names it
}

func (l *Launch) proof(ctx context.Context, work string) error {
	keep := work != ""

	if !keep {
		var err error
		if work, err = os.MkdirTemp("", "pipelinegen-gate-proof-"); err != nil {
			return fmt.Errorf("proof: %w", err)
		}
	}

	code, err := l.run(ctx, l.workspace, "./ci/proof", []string{"--source", work})
	if err == nil && code != 0 {
		err = fmt.Errorf("exited %d; its work directory %s stays", code, work) //nolint:err113 // its output is above
	}

	if err == nil && !keep {
		_ = os.RemoveAll(work) //nolint:errcheck // a scratch directory
	}

	return err
}

var failure = regexp.MustCompile(`^(FAIL|--- *FAIL|panic:)`)

// Tally passes go test's output on and counts its packages that passed and failed, keeping the
// first lines that name a failure.
type Tally struct {
	Out        io.Writer
	OK, Failed int
	Failures   []string

	partial []byte
}

func (t *Tally) Write(p []byte) (int, error) {
	t.partial = append(t.partial, p...)

	for {
		i := bytes.IndexByte(t.partial, '\n')
		if i < 0 {
			break
		}

		line := string(t.partial[:i])
		t.partial = t.partial[i+1:]

		switch {
		case strings.HasPrefix(line, "ok  "):
			t.OK++
		case strings.HasPrefix(line, "FAIL\t"):
			t.Failed++
		}

		if failure.MatchString(line) && len(t.Failures) < 40 {
			t.Failures = append(t.Failures, line)
		}
	}

	return t.Out.Write(p) //nolint:wrapcheck // a writer passing on
}
