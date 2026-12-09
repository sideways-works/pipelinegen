package cli

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/sideways-works/pipelinegen/internal/report"
	"github.com/sideways-works/pipelinegen/internal/testrepo"
)

// A run that tested only some of a slice's tests (its plan narrowed the
// slice to them) passed only those. A branch run at the same tree that
// selects the whole slice takes no pass from it: it runs the slice itself.
func TestAuditANarrowedPassIsNoPassForTheWholeSlice(t *testing.T) {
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

	// the other run tested only one test of a; this run selects a whole
	narrowed := `"selected": [
		{"name": "e2e/a.spec.ts", "label": "@pipelinegen_deps//slices:e2e/a.spec.ts", "sources": ["e2e/a.spec.ts"],
			"tests": ["the one test the other run's change reached"]}]`
	whole := `"selected": [
		{"name": "e2e/a.spec.ts", "label": "@pipelinegen_deps//slices:e2e/a.spec.ts", "sources": ["e2e/a.spec.ts"]}]`

	other := report.ID{Run: "everything", Change: "main", Commit: strings.Repeat("a", 40)}
	if err := report.WritePlan(t.Context(), store, other, []byte(`{"head": "`+other.Commit+`", "tree": "`+tree+`", "suites": [{"suite": "e2e", `+narrowed+`, "untouched": [], "whole_suite": []}]}`)); err != nil {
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

	writeFile(t, "results/a.json", `{"passed": true}`)

	if _, err := rep.Slice(t.Context(), report.SliceEvent{Suite: "e2e", Slice: "e2e/a.spec.ts", Label: "@pipelinegen_deps//slices:e2e/a.spec.ts",
		Result: "results/a.json"}); err != nil {
		t.Fatal(err)
	}

	id := report.ID{Run: "main", Change: "main", Commit: commit}
	if err := report.WritePlan(t.Context(), store, id, []byte(`{"head": "`+commit+`", "tree": "`+tree+`", "suites": [{"suite": "e2e", `+whole+`, "untouched": [], "whole_suite": []}]}`)); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code := run(t, "deal", "--run", "main", "--suite", "e2e", "--trigger", r.Dir, "--out", "dealt", "--handoff", "handoff/gate.json")
	if code != 0 {
		t.Fatalf("the deal: %d\n%s%s", code, stdout, stderr)
	}

	var dealt []string

	var index []string
	if err := json.Unmarshal([]byte(readText(t, "dealt/batches/batches.json")), &index); err != nil {
		t.Fatal(err)
	}

	for _, b := range index {
		var sl []struct {
			Name string `json:"name"`
		}

		if err := json.Unmarshal([]byte(readText(t, "dealt/batches/"+b+"/slices.json")), &sl); err != nil {
			t.Fatal(err)
		}

		for _, s := range sl {
			dealt = append(dealt, s.Name)
		}
	}

	if !slices.Contains(dealt, "e2e/a.spec.ts") {
		states, err := report.States(t.Context(), store, id, "e2e")
		if err != nil {
			t.Fatalf("main's states: %v", err)
		}

		t.Fatalf("main counts a as passed (%v) from a run that tested one of its tests; dealt %v\n%s", states, dealt, stdout)
	}
}
