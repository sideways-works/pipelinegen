package cli

import (
	"testing"

	"github.com/sideways-works/pipelinegen/internal/config"
	"github.com/sideways-works/pipelinegen/internal/deps"
	"github.com/sideways-works/pipelinegen/internal/plugins"
)

// A suite's required generates link is checked against the plan's own plugins, which come from the
// same config that requires it. When those plugins give no generates link at all (a pin moved back
// to a correlator without them, or one whose links came back empty), the rows' readers bind their
// writer only through the sample, so the plan must fail as it does when the one link is gone.
func TestAuditARequiredGeneratesLinkFailsThePlanWhenThePluginsGiveNoneAtAll(t *testing.T) {
	const rows, seed = "pg:data:public.help_articles", "go:backend/internal/help#func:Seed"

	cfg := &config.Config{Suites: map[string]config.Suite{"e2e": {RequiresGenerates: []config.RequiredGenerates{{Rows: rows, By: seed}}}}}
	bs := []plugins.BindSlice{{Suite: "e2e", Name: "_setup", Setup: true, HasList: true, List: []string{seed}}}

	if err := requiredGeneratesOf(cfg, &deps.Tree{}, bs, t.Logf); err == nil {
		t.Errorf("the plan passed while no plugin links %s to %s", rows, seed)
	}
}
