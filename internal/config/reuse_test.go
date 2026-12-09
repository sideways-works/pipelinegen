package config

import (
	"slices"
	"strings"
	"testing"
)

func TestReuseNamesRunsThatRunTheSuite(t *testing.T) {
	main := "  main:\n    trigger: {branch: main}\n    compare: last_passed\n    select: affected\n    suites: {e2e: {}, backend: {}}\n"

	for _, c := range []struct {
		name, run, want string
	}{
		{"from the pull requests and the nightly", main + "    reuse: {from: [pr, nightly], suites: [e2e]}\n", ""},
		{"a suite a source doesn't run", main + "    reuse: {from: [nightly], suites: [backend]}\n", "reuse of backend from nightly, which doesn't run it"},
		{"no such run", main + "    reuse: {from: [weekly], suites: [e2e]}\n", "reuse from weekly, which is no run"},
		{"itself", main + "    reuse: {from: [main], suites: [e2e]}\n", "reuse from the run itself"},
		{"a suite the run doesn't run", strings.Replace(main, "{e2e: {}, backend: {}}", "{backend: {}}", 1) + "    reuse: {from: [pr], suites: [e2e]}\n", "reuse of e2e, which the run doesn't run"},
		{"nothing named", main + "    reuse: {from: [pr]}\n", "reuse needs from (runs) and suites"},
		{"on a pull request's run", "  other:\n    trigger: {pull_requests: {base: main}}\n    compare: merged_target\n    select: affected\n    suites: {e2e: {}}\n    reuse: {from: [nightly], suites: [e2e]}\n", "reuse is for a branch's run"},
	} {
		_, err := Parse([]byte(withRuns + c.run))

		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: want %q, got %v", c.name, c.want, err)
		}
	}
}

func TestReusesIsBySuite(t *testing.T) {
	c, err := Parse([]byte(withRuns + "  main:\n    trigger: {branch: main}\n    compare: last_passed\n    select: affected\n    suites: {e2e: {}, backend: {}}\n    reuse: {from: [pr, nightly], suites: [e2e]}\n"))
	if err != nil {
		t.Fatal(err)
	}

	if got := c.Reuses("main", "e2e"); !slices.Equal(got, []string{"pr", "nightly"}) {
		t.Fatalf("e2e: %v", got)
	}

	if got := c.Reuses("main", "backend"); got != nil {
		t.Fatalf("a suite reuse leaves out: %v", got)
	}

	if got := c.Reuses("pr", "e2e"); got != nil {
		t.Fatalf("a run without reuse: %v", got)
	}
}
