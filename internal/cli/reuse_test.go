package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sideways-works/pipelinegen/internal/affected"
	"github.com/sideways-works/pipelinegen/internal/bazel"
	"github.com/sideways-works/pipelinegen/internal/config"
	"github.com/sideways-works/pipelinegen/internal/report"
	"github.com/sideways-works/pipelinegen/internal/testrepo"
)

func TestAPassStandsOnlyForWhatItTested(t *testing.T) {
	a := bazel.Slice{Name: "e2e/a.spec.ts", Label: "@pipelinegen_deps//slices:e2e/a.spec.ts"}
	narrowed := func(tests ...string) bazel.Slice {
		s := a
		s.Tests = tests

		return s
	}

	for _, c := range []struct {
		name         string
		tested, want bazel.Slice
		stands       bool
	}{
		{"whole for whole", a, a, true},
		{"whole for some tests", a, narrowed("x"), true},
		{"some tests for whole", narrowed("x"), a, false},
		{"more tests for fewer", narrowed("x", "y"), narrowed("y"), true},
		{"other tests", narrowed("x"), narrowed("y"), false},
		{"another target", bazel.Slice{Name: a.Name, Label: "//e2e:a"}, a, false},
		{"another kind", bazel.Slice{Name: a.Name, Label: a.Label, Kind: "sh_test"}, a, false},
	} {
		if got := covers(c.tested, c.want); got != c.stands {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

func TestOnlyARunOfTheSameParamsStandsForAnother(t *testing.T) {
	two := map[string]string{"PROJECTS": "two"}
	cfg := &config.Config{Runs: map[string]config.Run{
		"main":       {Suites: map[string]config.RunSuite{"e2e": {Params: two}, "backend": {}}},
		"same":       {Suites: map[string]config.RunSuite{"e2e": {Params: map[string]string{"PROJECTS": "two"}}, "backend": {Params: map[string]string{}}}},
		"wider":      {Suites: map[string]config.RunSuite{"e2e": {Params: map[string]string{"PROJECTS": "all"}}}},
		"keyed":      {Suites: map[string]config.RunSuite{"e2e": {Params: two, Secrets: config.Secrets{Batch: map[string]string{"KEY": "key"}}}}},
		"other-only": {Suites: map[string]config.RunSuite{"backend": {}}},
	}}

	for run, want := range map[string]bool{"same": true, "wider": false, "keyed": true, "other-only": false} {
		if got := sameSuiteRun(cfg, "main", run, "e2e"); got != want {
			t.Errorf("%s: %v", run, got)
		}
	}

	if !sameSuiteRun(cfg, "main", "same", "backend") {
		t.Error("no params and empty params are the same")
	}

	if !sampledSuite(affected.SuitePlan{Narrowed: []affected.Narrowed{{Kind: affected.NarrowedSampled}}}) || sampledSuite(affected.SuitePlan{}) {
		t.Error("a sampled suite")
	}
}

// A branch run's deal takes the slices a run its reuse names passed at the plan's tree, and deals
// only the rest.
func TestABranchsDealSkipsWhatAnotherRunPassedAtItsTree(t *testing.T) {
	_, _, store := runEnv(t)

	config := branchConfig + `  everything:
    trigger: {branch: main, timer: {start: "1:00", stop: "2:00"}}
    compare: none
    select: all
    suites: {e2e: {}}
`
	config = strings.Replace(config, "    suites: {e2e: {}}\n", "    suites: {e2e: {}}\n    reuse: {from: [everything], suites: [e2e]}\n", 1)

	r := testrepo.New(t)
	r.Write("pipelinegen.yaml", config)
	commit := r.Commit("config")
	tree := headTree(t.Context(), r.Dir, commit)

	t.Chdir(t.TempDir())
	writeFile(t, "handoff/gate.json", "[\"1\"]\n")

	selected := `"selected": [
		{"name": "e2e/a.spec.ts", "label": "@pipelinegen_deps//slices:e2e/a.spec.ts", "sources": ["e2e/a.spec.ts"]},
		{"name": "e2e/b.spec.ts", "label": "@pipelinegen_deps//slices:e2e/b.spec.ts", "sources": ["e2e/b.spec.ts"]},
		{"name": "e2e/c.spec.ts", "label": "@pipelinegen_deps//slices:e2e/c.spec.ts", "sources": ["e2e/c.spec.ts"]}]`

	// the run of everything passed a and failed b at an earlier commit with the same tree
	other := report.ID{Run: "everything", Change: "main", Commit: strings.Repeat("a", 40)}
	if err := report.WritePlan(t.Context(), store, other, []byte(`{"head": "`+other.Commit+`", "tree": "`+tree+`", "suites": [{"suite": "e2e", `+selected+`, "untouched": [], "whole_suite": []}]}`)); err != nil {
		t.Fatal(err)
	}

	if err := report.MarkTree(t.Context(), store, other, tree); err != nil {
		t.Fatal(err)
	}

	cfg := loadConfig(t, r.Dir)
	rep := &report.Reporter{Config: cfg, ID: other, Store: store, GitHub: report.Nowhere{}, Throttle: -1}

	if err := rep.Start(t.Context()); err != nil {
		t.Fatal(err)
	}

	for slice, passed := range map[string]string{"e2e/a.spec.ts": "true", "e2e/b.spec.ts": "false"} {
		result := "results/" + slice + ".json"
		writeFile(t, result, `{"passed": `+passed+`}`)

		if _, err := rep.Slice(t.Context(), report.SliceEvent{Suite: "e2e", Slice: slice, Label: "@pipelinegen_deps//slices:" + slice, Result: result}); err != nil {
			t.Fatal(err)
		}
	}

	id := report.ID{Run: "main", Change: "main", Commit: commit}
	if err := report.WritePlan(t.Context(), store, id, []byte(`{"head": "`+commit+`", "tree": "`+tree+`", "suites": [{"suite": "e2e", `+selected+`, "untouched": [], "whole_suite": []}]}`)); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code := run(t, "deal", "--run", "main", "--suite", "e2e", "--trigger", r.Dir, "--out", "dealt", "--handoff", "handoff/gate.json")
	if code != 0 || !strings.Contains(stdout, "1 slices of e2e passed in everything main at this tree") {
		t.Fatalf("the deal: %d\n%s%s", code, stdout, stderr)
	}

	var dealt []string

	var index []string
	if err := json.Unmarshal([]byte(readText(t, "dealt/batches/batches.json")), &index); err != nil {
		t.Fatal(err)
	}

	for _, b := range index {
		var slices []struct {
			Name string `json:"name"`
		}

		if err := json.Unmarshal([]byte(readText(t, "dealt/batches/"+b+"/slices.json")), &slices); err != nil {
			t.Fatal(err)
		}

		for _, s := range slices {
			dealt = append(dealt, s.Name)
		}
	}

	if strings.Join(dealt, " ") != "e2e/b.spec.ts e2e/c.spec.ts" && strings.Join(dealt, " ") != "e2e/c.spec.ts e2e/b.spec.ts" {
		t.Fatalf("dealt %v: b failed in the other run and c never ran there", dealt)
	}

	states, err := report.States(t.Context(), store, id, "e2e")
	if err != nil || states["e2e/a.spec.ts"] != report.Passed {
		t.Fatalf("a is main's pass now: %v %v", states, err)
	}
}
