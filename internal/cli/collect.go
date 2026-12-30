package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/sideways-works/pipelinegen/internal/config"
	"github.com/sideways-works/pipelinegen/internal/plugincache"
	"github.com/sideways-works/pipelinegen/internal/plugins"
	"github.com/sideways-works/pipelinegen/internal/report"
	"github.com/sideways-works/pipelinegen/plugin"
)

// Each correlator is loaded on its own: a failing collector must not keep the others from their call,
// or one that keeps an offset in a log would give this slice's part to the next one.
type batchPlugins struct {
	sets []correlatorSet
	work string
	dir  string
	// observed is where the batch keeps its correlators' answers for its end (observeAhead); empty: none.
	observed string

	// claimRoot and claimPath are the tree and the kept claims claim works from, once something asks.
	claimRoot, claimPath string
	claimed              sync.Once
}

type correlatorSet struct {
	name string
	set  *plugins.Set
	err  error
}

// describedFile keeps what the correlators said of themselves, so later steps of the batch start none
// of them only to ask.
const describedFile = "described.json"

// A correlator whose describe fails is kept with its error, which its first collect returns, so the
// slice errors and names it.
func loadCorrelators(ctx context.Context, cfg *config.Config, suite, tools, kept string) (*batchPlugins, error) {
	work, err := os.MkdirTemp("", "pipelinegen-plugins-")
	if err != nil {
		return nil, fmt.Errorf("plugins: %w", err)
	}

	// a step without the batch's tools, such as a batch's end in a task of its own, fetches the suite's
	// correlators by their pins, as planning does; one it can't find fails only the slices it must observe
	dir := filepath.Join(tools, "plugins")
	if f, err := pluginsFor(ctx, cfg, dir, defaultCache(), config.Platform(), suitePlugins(cfg, suite, true), false); err != nil {
		warnf(os.Stderr, "pipelinegen: the correlators of %s: %v\n", suite, err)
	} else {
		dir = f.dir
	}

	b := &batchPlugins{work: work, dir: dir}
	described := readDescribed(kept)
	learned := false

	// Only the correlators the suite names observe its slices, so another one's "can't tell" can't mark them.
	observing := cfg.CorrelatorsFor(suite)

	for i, p := range cfg.Plugins {
		if p.Kind != config.KindCorrelator || !slices.Contains(observing, p.Name) {
			continue
		}

		one := *cfg
		one.Plugins = []config.Plugin{p}
		// the config's narrowing levels may name the other plugins', and a collect narrows nothing
		one.Narrowings = nil

		set, err := plugins.Load(ctx, plugins.Options{
			Config: &one, Dir: dir, Described: described, Log: os.Stderr,
			Cache: filepath.Join(work, "cache"), Work: filepath.Join(work, fmt.Sprintf("work-%d", i)),
			Answers: &plugincache.Cache{Dir: filepath.Join(work, "answers")},
		})
		b.sets = append(b.sets, correlatorSet{name: p.Name, set: set, err: err})

		if _, ok := described[p.Name]; !ok && err == nil {
			maps.Copy(described, set.Descriptions())

			learned = true
		}
	}

	if learned && kept != "" {
		writeDescribed(kept, described)
	}

	return b, nil
}

const claimedFile = "claimed.json"

// claim names the tree the correlators claim their files in, and the file the claims are kept in. They
// are worked out when a collect or an observe first needs them, so a step that calls neither reads no
// tree: a batch's end usually has every slice observed already.
func (b *batchPlugins) claim(root, path string) {
	if b == nil {
		return
	}

	b.claimRoot, b.claimPath = root, path
}

// ensureClaims works the claims out, once. A batch's tree doesn't change between its steps, so the first
// step that needs them keeps them and later steps read them; claims that can't be worked out are left
// out. They take no step's deadline, as they took none when every step worked them out at its start.
func (b *batchPlugins) ensureClaims(ctx context.Context) {
	if b == nil || b.claimRoot == "" {
		return
	}

	b.claimed.Do(func() { b.workClaims(context.WithoutCancel(ctx), b.claimRoot, b.claimPath) })
}

func (b *batchPlugins) workClaims(ctx context.Context, root, path string) {
	kept := map[string][]plugin.Claim{}

	if path != "" {
		if data, err := os.ReadFile(path); err == nil { //nolint:gosec // the batch's own result directory
			if json.Unmarshal(data, &kept) != nil {
				kept = map[string][]plugin.Claim{}
			}
		}
	}

	learned := false

	for _, c := range b.sets {
		if c.err != nil {
			continue
		}

		if _, ok := kept[c.name]; !ok {
			got, err := c.set.Claims(ctx, root)
			if err != nil {
				continue
			}

			maps.Copy(kept, got)

			learned = true
		}

		c.set.SetClaimed(map[string][]plugin.Claim{c.name: kept[c.name]})
	}

	if learned && path != "" {
		if data, err := json.Marshal(kept); err == nil {
			writeKept(path, data)
		}
	}
}

func readDescribed(path string) map[string]plugin.Description {
	out := map[string]plugin.Description{}

	if path == "" {
		return out
	}

	data, err := os.ReadFile(path) //nolint:gosec // the batch's own result directory
	if err != nil || json.Unmarshal(data, &out) != nil {
		return map[string]plugin.Description{}
	}

	return out
}

func writeDescribed(path string, d map[string]plugin.Description) {
	data, err := json.Marshal(d)
	if err != nil {
		return
	}

	writeKept(path, data)
}

// writeKept writes whole or not at all: a failed write only costs the later steps asking again.
func writeKept(path string, data []byte) {
	if os.MkdirAll(filepath.Dir(path), 0o750) != nil {
		return
	}

	tmp := path + ".tmp"
	if os.WriteFile(tmp, data, 0o600) != nil {
		return
	}

	if os.Rename(tmp, path) != nil {
		_ = os.Remove(tmp) //nolint:errcheck // a leftover the next write replaces
	}
}

func (b *batchPlugins) close() error {
	if b == nil {
		return nil
	}

	if err := os.RemoveAll(b.work); err != nil {
		return fmt.Errorf("plugins: %w", err)
	}

	return nil
}

// collecting includes the correlators whose describe failed, as they can't be ruled out.
func (b *batchPlugins) collecting() []string {
	if b == nil {
		return nil
	}

	var out []string

	for _, c := range b.sets {
		if c.err != nil || slices.ContainsFunc(c.set.Plugins, func(l *plugins.Loaded) bool {
			return slices.Contains(l.Desc.Capabilities, plugin.CallCollect)
		}) {
			out = append(out, c.name)
		}
	}

	return out
}

func (b *batchPlugins) collectors(cfg *config.Config, suite string, deadline time.Time) []report.Collector {
	if b == nil {
		return nil
	}

	out := make([]report.Collector, 0, len(b.sets))

	for _, c := range b.sets {
		out = append(out, setCollector{b: b, c: c, stack: cfg.Suites[suite].Stack, deadline: deadline})
	}

	return out
}

// collectMargin stops a collect call this long before the batch's limit, so the batch still ends and
// writes its journal.
const collectMargin = 30 * time.Second

type setCollector struct {
	b     *batchPlugins
	c     correlatorSet
	stack bool
	// deadline is zero when unknown, as in a task file's own steps.
	deadline time.Time
}

// Collect asks the correlator to gather what ran into its own directory under dir.
func (s setCollector) Collect(ctx context.Context, action, slice, dir string) error {
	if s.c.err != nil {
		return fmt.Errorf("collect: %w", s.c.err)
	}

	s.b.ensureClaims(ctx)

	if !s.deadline.IsZero() {
		var cancel context.CancelFunc

		ctx, cancel = context.WithDeadline(ctx, s.deadline.Add(-collectMargin))
		defer cancel()
	}

	if err := s.c.set.Collect(ctx, action, slice, dir, s.stack); err != nil {
		return fmt.Errorf("collect: %w", err)
	}

	return nil
}

// Observe has every observing correlator say what a slice touched; one that couldn't be loaded, or whose
// observe failed, errors the slice.
func (b *batchPlugins) Observe(ctx context.Context, source, slice, setup string, parts []string) ([]report.Observation, error) {
	var out []report.Observation

	missing := b.missingInterpreters()

	for _, c := range b.sets {
		if obs, ok := b.kept(slice, c.name); ok {
			out = append(out, obs...)

			continue
		}

		if prog, lacks := missing[c.name]; lacks {
			return nil, fmt.Errorf("%w: %s", errInterpreter, interpreterLine(os.Getenv(envSuite), c.name, prog, batchEndCommand))
		}

		// a batch's end placed apart from the batch has no tree: what the batch left unobserved can't be told
		// there, which binds the slice wide, never to too little
		if !dirExists(source) {
			out = append(out, report.Observation{Plugin: c.name, CantTell: true, Reason: noTreeToObserve})

			continue
		}

		b.ensureClaims(ctx)

		obs, err := observeOne(ctx, c, source, slice, setup, parts)
		if err != nil {
			return nil, err
		}

		out = append(out, obs...)
	}

	return out, nil
}

var errNoCollector = errors.New("no collector")

const noTreeToObserve = "the batch left it unobserved, and its end has no tree to observe it in: the tree stays with the batch"

func dirExists(p string) bool {
	info, err := os.Stat(p)

	return p != "" && err == nil && info.IsDir()
}

// needCollector refuses a recording run of a suite with a stack when no correlator collects: its slices
// would record nothing of the stack.
func needCollector(cfg *config.Config, b *batchPlugins, suite string) error {
	if !cfg.Suites[suite].Stack || len(b.collecting()) > 0 {
		return nil
	}

	return fmt.Errorf("%w: suite %s runs a stack (stack: true), but no configured correlator collects its coverage: add one whose describe lists collect (for Go servers, the Go correlator) under plugins", errNoCollector, suite)
}
