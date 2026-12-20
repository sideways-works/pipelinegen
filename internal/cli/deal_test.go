package cli

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"testing"

	"github.com/sideways-works/pipelinegen/internal/bazel"
	"github.com/sideways-works/pipelinegen/internal/config"
	"github.com/sideways-works/pipelinegen/internal/report"
)

func TestSlicesAreDealtIntoTheSuitesBatches(t *testing.T) {
	todo := make([]bazel.Slice, 0, 10)
	for i := range 10 {
		todo = append(todo, bazel.Slice{Name: fmt.Sprintf("s%d.spec.ts", i)})
	}

	for _, c := range []struct {
		suite config.Suite
		want  int
	}{
		{config.Suite{Parallel: 2}, 2},
		{config.Suite{Parallel: 2, Batches: 5}, 5},
		{config.Suite{}, config.DefaultParallel},
	} {
		dealt := deal(c.suite, todo, nil)
		if len(dealt) != c.want {
			t.Errorf("%+v: %d batches, want %d", c.suite, len(dealt), c.want)
		}

		n := 0
		for _, b := range dealt {
			n += len(b)
		}

		if n != len(todo) {
			t.Errorf("%+v: dealt %d of %d slices", c.suite, n, len(todo))
		}
	}
}

func TestBatchMinutesDealsAChangeSideBySide(t *testing.T) {
	todo := func(n int) []bazel.Slice {
		out := make([]bazel.Slice, n)
		for i := range out {
			out[i] = bazel.Slice{Name: fmt.Sprintf("e2e/s%03d.spec.ts", i)}
		}

		return out
	}

	s := config.Suite{BatchMinutes: 18, Parallel: 2}
	if got := deal(s, todo(5), nil); len(got) != 2 {
		t.Fatalf("five slices: %d batches", len(got))
	}

	s.Batches = 3
	if got := deal(s, todo(5), nil); len(got) != 2 {
		t.Fatalf("five slices under batches 3: %d batches", len(got))
	}
}

// A slice's time is what it took lately in the trusted runs' records, the dealing run's own first, and
// only without any the durations file's; a slice with neither counts as the median.
func TestASlicesTimeIsItsRecentRecordedTimeBeforeTheDurationsFile(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "d.json"), []byte(`{"version": 1, "files": {"e2e/a.spec.ts": 10, "e2e/b.spec.ts": 20, "e2e/c.spec.ts": 30}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	todo := []bazel.Slice{
		{Name: "e2e/a.spec.ts", Sources: []string{"e2e/a.spec.ts"}},
		{Name: "e2e/b.spec.ts", Sources: []string{"e2e/b.spec.ts"}},
		{Name: "e2e/c.spec.ts", Sources: []string{"e2e/c.spec.ts"}},
		{Name: "e2e/d.spec.ts", Sources: []string{"e2e/d.spec.ts"}},
	}
	recorded := map[string][]report.Timed{
		"e2e/a.spec.ts": {{Run: "main", Seconds: 100}, {Run: "everything", Seconds: 900}},
		"e2e/b.spec.ts": {{Run: "everything", Seconds: 400}},
	}

	got := sliceTimes(root, config.Suite{Durations: "d.json"}, todo, recorded, "main")
	want := map[string]float64{"e2e/a.spec.ts": 100, "e2e/b.spec.ts": 400, "e2e/c.spec.ts": 30}

	if !maps.Equal(got, want) {
		t.Fatalf("times %v, want %v", got, want)
	}

	if secs := batchSeconds(todo, [][]string{{"e2e/a.spec.ts", "e2e/d.spec.ts"}}, got); len(secs) != 1 || secs[0] != 100+100 {
		t.Fatalf("a batch with an unrecorded slice at the median: %v", secs)
	}
}

// A batch limit raises the batches past `batches`, so each slice's recorded time fills at most a third of
// a batch's limit.
func TestABatchLimitDealsMoreThanBatchesSays(t *testing.T) {
	todo := make([]bazel.Slice, 40)
	times := map[string]float64{}

	for i := range todo {
		todo[i] = bazel.Slice{Name: fmt.Sprintf("e2e/s%02d.spec.ts", i)}
		times[todo[i].Name] = 180
	}

	// 120 minutes of slices: 24 batches would be five minutes each; a 9-minute limit asks for 40
	s := config.Suite{Parallel: 3, BatchMinutes: 6, Batches: 24}
	if got := deal(s, todo, times); len(got) != 20 {
		t.Fatalf("without a limit: %d batches, want 20", len(got))
	}

	s.BatchLimit = 9
	if got := deal(s, todo, times); len(got) != 40 {
		t.Fatalf("under a 9-minute limit: %d batches, want 40", len(got))
	}
}
