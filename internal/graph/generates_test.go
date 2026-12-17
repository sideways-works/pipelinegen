package graph

import (
	"context"
	"maps"
	"strings"
	"testing"

	"github.com/sideways-works/pipelinegen/internal/deps"
	"github.com/sideways-works/pipelinegen/internal/plugins"
	"github.com/sideways-works/pipelinegen/plugin"
)

const (
	rows     = "pg:data:public.articles"
	relation = "pg:relation:public.articles"
	content  = "go:help#var:content"
	shipped  = "go:help#func:Shipped"
	seed     = "go:help#func:Seed"
)

func generatesLink(from, to string) plugin.Link {
	return plugin.Link{From: from, To: to, Kind: plugin.LinkGenerates, Narrowing: plugins.NarrowSeedWrites, While: plugin.WhileOn}
}

func typed(from, to, kind string) plugin.Link {
	return plugin.Link{From: from, To: to, Kind: kind, Ref: true}
}

// seedTree is a setup that writes rows through Seed, which calls Shipped,
// which reads content; d is content's digest, and more are units and links
// a test adds.
func seedTree(d string, more map[string]string, links ...plugin.Link) *deps.Tree {
	units := map[string]string{rows: "1", relation: "1", content: d, shipped: "1", seed: "1", "go:api#func:List": "1", "go:api#func:Orders": "1"}
	maps.Copy(units, more)

	t := tree(units)
	t.Typed = []plugin.Link{typed(shipped, content, plugin.LinkFollow), typed(seed, shipped, plugin.LinkDependentsOnly)}

	for _, ln := range links {
		if ln.Kind == plugin.LinkGenerates {
			t.Generates = append(t.Generates, ln)
		} else {
			t.Typed = append(t.Typed, ln)
		}
	}

	return t
}

func seedSlices(setup ...string) []plugins.BindSlice {
	return []plugins.BindSlice{
		{Suite: "e2e", Name: "_setup", Setup: true, HasList: true, List: append([]string{seed, shipped, relation, rows}, setup...)},
		{Suite: "e2e", Name: "reader", HasList: true, List: []string{rows, "go:api#func:List"}},
		{Suite: "e2e", Name: "other", HasList: true, List: []string{"go:api#func:Orders"}},
		{Suite: "unit", Name: "_setup", Setup: true, HasList: true, List: []string{relation}},
		{Suite: "unit", Name: "unit-reader", HasList: true, List: []string{rows}},
	}
}

func selectSeed(t *testing.T, b, h *deps.Tree, ss []plugins.BindSlice) *Selection {
	t.Helper()

	sel, err := Select(context.Background(), b, h, ss, []string{Executed}, Options{})
	if err != nil {
		t.Fatal(err)
	}

	return sel
}

func TestRowsTheSetupWroteBindTheirReadersToWhatTheWritingCodeReads(t *testing.T) {
	g := generatesLink(rows, seed)
	sel := selectSeed(t, seedTree("1", nil, g), seedTree("2", nil, g), seedSlices())

	paths, ok := sel.Selected[Key{Suite: "e2e", Name: "reader", Width: Executed}]
	if !ok {
		t.Fatal("a reader of the rows wasn't selected by what the code that wrote them reads")
	}

	var kinds []string
	for _, st := range paths[0].Steps {
		kinds = append(kinds, st.From+" "+st.Kind+" "+st.To)
	}

	want := rows + " generates " + seed + ", " + seed + " dependents-only " + shipped + ", " + shipped + " follow " + content
	if got := strings.Join(kinds, ", "); paths[0].Listed != rows || got != want {
		t.Errorf("path from %s: %s, want from %s: %s", paths[0].Listed, got, rows, want)
	}

	if _, ok := sel.Selected[Key{Suite: "e2e", Name: "other", Width: Executed}]; ok {
		t.Error("a slice that didn't read the rows was selected")
	}

	if _, ok := sel.Selected[Key{Suite: "e2e", Name: "_setup", Width: Executed}]; !ok {
		t.Error("the setup slice wasn't selected")
	}

	if _, ok := sel.Selected[Key{Suite: "unit", Name: "unit-reader", Width: Executed}]; ok {
		t.Error("rows one suite's setup wrote bound a reader in a suite whose setup never ran that code")
	}
}

func TestWithoutGeneratesLinksTheReaderIsLeftToTheSetup(t *testing.T) {
	sel := selectSeed(t, seedTree("1", nil), seedTree("2", nil), seedSlices())

	if _, ok := sel.Selected[Key{Suite: "e2e", Name: "reader", Width: Executed}]; ok {
		t.Error("a reader was selected with no generates link")
	}
}

func TestAGeneratesLinkToCodeNoSetupRanHoldsNothing(t *testing.T) {
	handler := "go:api#func:Save"
	g := generatesLink(rows, handler)
	sel := selectSeed(t, seedTree("1", map[string]string{handler: "1"}, g), seedTree("1", map[string]string{handler: "2"}, g), seedSlices())

	if _, ok := sel.Selected[Key{Suite: "e2e", Name: "reader", Width: Executed}]; ok {
		t.Error("code that writes while slices run bound every reader of its table")
	}

	got, err := Changed(seedTree("1", nil), seedTree("1", nil, g), seedSlices(), Executed, Options{})
	if err != nil {
		t.Fatal(err)
	}

	for _, c := range got {
		if c.ID == rows {
			t.Errorf("a generates link to code no setup ran changed the rows: %+v", c)
		}
	}
}

func TestTheClosureFollowsCallsTheSetupRanAndNoOthers(t *testing.T) {
	helper, notRun, other := "go:help#func:helper", "go:help#func:notRun", "go:help#var:other"
	more := map[string]string{helper: "1", notRun: "1"}
	links := []plugin.Link{
		generatesLink(rows, seed),
		typed(seed, helper, plugin.LinkDependentsOnly),
		typed(helper, shipped, plugin.LinkDependentsOnly),
		typed(seed, notRun, plugin.LinkDependentsOnly),
		typed(notRun, other, plugin.LinkFollow),
	}

	ss := seedSlices(helper)

	run := func(changed string) bool {
		b, h := map[string]string{other: "1"}, map[string]string{other: "1"}
		for id, d := range more {
			b[id], h[id] = d, d
		}

		cb, ch := "1", "1"

		switch changed {
		case content:
			ch = "2"
		default:
			h[changed] = "2"
		}

		sel := selectSeed(t, seedTree(cb, b, links...), seedTree(ch, h, links...), ss)
		_, ok := sel.Selected[Key{Suite: "e2e", Name: "reader", Width: Executed}]

		return ok
	}

	if !run(content) {
		t.Error("a change three calls down the setup's run didn't reach the reader")
	}

	if !run(helper) {
		t.Error("a change to a function the setup's closure holds didn't reach the reader")
	}

	if run(other) {
		t.Error("the closure went through a call the setup never ran")
	}
}

func TestTheClosurePassesAJunctionToCodeTheSetupRan(t *testing.T) {
	impl, junction := "go:store#method:Store.Write", "node:go:impl:Write()"
	links := []plugin.Link{
		generatesLink(rows, seed),
		typed(seed, junction, plugin.LinkDependentsOnly),
		typed(junction, impl, plugin.LinkDependentsOnly),
	}

	sel := selectSeed(t, seedTree("1", map[string]string{impl: "1"}, links...), seedTree("1", map[string]string{impl: "2"}, links...), seedSlices(impl))

	if _, ok := sel.Selected[Key{Suite: "e2e", Name: "reader", Width: Executed}]; !ok {
		t.Error("an implementation the setup ran through an interface didn't reach the reader")
	}
}
