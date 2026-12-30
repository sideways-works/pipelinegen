package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/sideways-works/pipelinegen/internal/config"
	"github.com/sideways-works/pipelinegen/internal/testenv"
)

// A batch's end in a task of its own has none of the batch's tools: it fetches the suite's correlators
// by their pins, and describes them from there.
func TestABatchsEndWithoutToolsFetchesItsCorrelators(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	script := []byte("#!/bin/sh\n# " + t.Name() + "\nFAKE_PLUGIN=arrows exec '" + exe + "' \"$@\"\n")
	serveRelease("o/arrows", "v1", "arrows-"+config.Platform(), script)

	cfg := &config.Config{
		Suites: map[string]config.Suite{"e2e": {}},
		Plugins: []config.Plugin{{
			Name: "arrows", Kind: config.KindCorrelator, Repository: "o/arrows",
			Release: &config.Release{Version: "v1", SHA256: sumOf(script)}, Include: []string{"texts/*.txt"},
		}},
	}

	tools := t.TempDir()

	b, err := loadCorrelators(t.Context(), cfg, "e2e", tools, "")
	if err != nil {
		t.Fatal(err)
	}

	if len(b.sets) != 1 || b.sets[0].err != nil {
		t.Fatalf("the correlator: %+v", b.sets)
	}

	if _, err := os.Stat(filepath.Join(tools, "plugins", "arrows")); err == nil {
		t.Error("fetched into the batch's tools, not the cache")
	}

	// the batch's own copy, where it has one, is the one that runs
	own := t.TempDir()
	if err := os.MkdirAll(filepath.Join(own, "plugins"), 0o750); err != nil {
		t.Fatal(err)
	}

	if err := testenv.WriteExecutable(t.Context(), filepath.Join(own, "plugins", "arrows"), script); err != nil {
		t.Fatal(err)
	}

	if b, err := loadCorrelators(t.Context(), cfg, "e2e", own, ""); err != nil || b.dir != filepath.Join(own, "plugins") || b.sets[0].err != nil {
		t.Fatalf("with the batch's tools: %+v %v", b, err)
	}
}
