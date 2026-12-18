package cli

import (
	"strings"
	"testing"

	"github.com/sideways-works/pipelinegen/internal/config"
	"github.com/sideways-works/pipelinegen/internal/deps"
	"github.com/sideways-works/pipelinegen/internal/plugins"
	"github.com/sideways-works/pipelinegen/plugin"
)

func TestARequiredGeneratesLinkFailsThePlanWhenItIsGone(t *testing.T) {
	const rows, seed = "pg:data:public.articles", "go:help#func:Seed"

	req := config.RequiredGenerates{Rows: rows, By: seed}
	held := []plugin.Link{{From: rows, To: seed, Kind: plugin.LinkGenerates}}
	setup := map[string]bool{seed: true}

	for _, c := range []struct {
		name     string
		t        deps.Tree
		setup    map[string]bool
		recorded bool
		want     string
	}{
		{"held", deps.Tree{Generates: held}, setup, true, ""},
		{"held, no setup list yet", deps.Tree{Generates: held}, nil, false, ""},
		{"SQL no longer constant", deps.Tree{UnreadWrites: []string{seed}}, setup, true, "no plugin could read"},
		{"plugins disagree on the id", deps.Tree{GeneratesDropped: held}, setup, true, "no plugin describes"},
		{"no link at all", deps.Tree{Generates: []plugin.Link{{From: "pg:data:public.other", To: seed}}}, setup, true, "no plugin says"},
		{"the setup stopped running it", deps.Tree{Generates: held}, map[string]bool{}, true, "no longer runs"},
	} {
		err := requiredGenerates(&c.t, c.setup, c.recorded, req)

		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: %v, want an error saying %q", c.name, err, c.want)
		}
	}
}

func TestARequiredLinkFailsATreeWhosePluginsGiveNoGeneratesLinks(t *testing.T) {
	cfg := &config.Config{Suites: map[string]config.Suite{"e2e": {RequiresGenerates: []config.RequiredGenerates{{Rows: "pg:data:public.a", By: "go:a#func:Seed"}}}}}
	bs := []plugins.BindSlice{{Suite: "e2e", Name: "_setup", Setup: true, HasList: true, List: []string{"go:a#func:Seed"}}}

	if err := requiredGeneratesOf(cfg, &deps.Tree{}, bs, t.Logf); err == nil {
		t.Error("a tree whose plugins give no generates links passed the requirement")
	}

	if err := requiredGeneratesOf(cfg, &deps.Tree{UnreadWrites: []string{"go:b#func:Other"}}, bs, t.Logf); err == nil {
		t.Error("a tree whose plugins give generates links passed without the required one")
	}

	if err := requiredGeneratesOf(&config.Config{}, &deps.Tree{}, bs, t.Logf); err != nil {
		t.Errorf("a config that requires nothing failed: %v", err)
	}
}

func TestSomeOfNamesAFewAndCountsTheRest(t *testing.T) {
	if got := someOf([]string{"a", "b", "c"}, 2); got != "a, b and 1 more" {
		t.Errorf("got %q", got)
	}

	if got := someOf([]string{"a"}, 2); got != "a" {
		t.Errorf("got %q", got)
	}
}
