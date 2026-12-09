package affected

import (
	"strings"
	"testing"

	"github.com/sideways-works/pipelinegen/internal/bazel"
	"github.com/sideways-works/pipelinegen/internal/lists"
)

// A slice bound to everything because a correlator couldn't tell its last recording names that
// correlator; one that truly has no recording keeps saying so.
func TestASetAsideListNamesTheCorrelatorsThatCouldntTell(t *testing.T) {
	a := bazel.Slice{Name: "e2e/a.spec.ts", Label: "@pipelinegen_deps//slices:e2e/a.spec.ts"}
	b := bazel.Slice{Name: "e2e/b.spec.ts", Label: "@pipelinegen_deps//slices:e2e/b.spec.ts"}

	p := &Plan{
		Suites: []SuitePlan{{Suite: "e2e", Selected: []bazel.Slice{a, b}, Reasons: map[string][]Reason{
			a.Label: pathReasons(nil),
			b.Label: pathReasons(nil),
		}}},
		Lists: &lists.Source{CannotTell: lists.Marks{"e2e/e2e/a.spec.ts": {
			{Plugin: "sql", Reason: "the log looks cut"}, {Plugin: "react", Reason: "no script text"}, {Plugin: "sql", Reason: "again"},
		}}},
	}

	NameUntold(p)

	got := p.Suites[0].Reasons
	if w := got[a.Label][0].What; !strings.HasPrefix(w, "react, sql couldn't tell what it touched when it last ran") || got[a.Label][0].Kind != KindEverything {
		t.Errorf("a: %+v", got[a.Label])
	}

	if w := got[b.Label][0].What; w != noListYet {
		t.Errorf("b, which has no recording: %q", w)
	}

	NameUntold(&Plan{})
}
