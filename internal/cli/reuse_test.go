package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/sideways-works/pipelinegen/internal/report"
	"github.com/sideways-works/pipelinegen/internal/testrepo"
)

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
