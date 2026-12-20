package cli

import (
	"os"
	"path/filepath"
	"testing"
)

// The broker counts cores outside the tasks of the cgroup named, of none for "none", and by default of the
// Concourse worker's garden under its cgroup, or under the broker's own without one, where it has one.
func TestTheBrokersTasksAreTheWorkersGardenByDefault(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sys", "fs", "cgroup", "system.slice", "docker-1.scope", "garden"), 0o750); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(root, "proc", "self"), 0o750); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(root, "proc", "self", "cgroup"), []byte("0::/system.slice/docker-1.scope\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ cgroup, named, want string }{
		{"/system.slice/docker-1.scope", "", "/system.slice/docker-1.scope/garden"},
		{"/system.slice/docker-2.scope", "", ""},
		{"", "", "/system.slice/docker-1.scope/garden"},
		{"/system.slice/docker-1.scope", "none", ""},
		{"/system.slice/docker-1.scope", "/tasks", "/tasks"},
	} {
		if got := tasksCgroup(root, tc.cgroup, tc.named); got != tc.want {
			t.Errorf("--cgroup %q --tasks-cgroup %q: %q, want %q", tc.cgroup, tc.named, got, tc.want)
		}
	}
}
