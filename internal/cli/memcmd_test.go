package cli

import (
	"os"
	"path/filepath"
	"testing"
)

// The broker counts cores outside the tasks of the cgroup named, of none for "none", and by default of the
// Concourse worker's garden under its cgroup, or the nearest at or above the broker's own without one.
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
		if got := tasksCgroup(root, filepath.Join(root, "sys", "fs", "cgroup"), tc.cgroup, tc.named, false, 1).find(); got != tc.want {
			t.Errorf("--cgroup %q --tasks-cgroup %q: %q, want %q", tc.cgroup, tc.named, got, tc.want)
		}
	}
}

// writeFiles writes each file under root, by its slash path.
func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()

	for p, body := range files {
		p = filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// A broker started in the worker's container, in a cgroup namespace of its own, sits in a group below the
// container's root, beside the garden: it finds that garden above its own group.
func TestABrokerInTheWorkersContainerFindsTheGardenAboveItsGroup(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFiles(t, root, map[string]string{"proc/self/cgroup": "0::/init\n", "sys/fs/cgroup/garden/task-1/cpu.stat": "usage_usec 1\n"})

	if got := tasksCgroup(root, filepath.Join(root, "sys", "fs", "cgroup"), "", "", false, 1).find(); got != "/garden" {
		t.Fatalf("tasks %q, want /garden", got)
	}
}

// With the host's hierarchy mounted for it, a broker in the worker's container finds its own group there by
// its PID and counts the tasks of the garden above it, whatever --cgroup names in its own namespace.
func TestABrokerReadingTheHostsHierarchyFindsItsGardenThere(t *testing.T) {
	t.Parallel()

	root, host := t.TempDir(), t.TempDir()
	writeFiles(t, root, map[string]string{"proc/self/cgroup": "0::/init\n", "sys/fs/cgroup/garden/task-1/cpu.stat": "usage_usec 1\n"})
	writeFiles(t, host, map[string]string{
		"cgroup.procs":                                       "1\n",
		"system.slice/sshd.service/cgroup.procs":             "0\n0\n",
		"system.slice/docker-9.scope/init/cgroup.procs":      "1\n42\n",
		"system.slice/docker-9.scope/garden/task-1/cpu.stat": "usage_usec 1\n",
		"system.slice/docker-8.scope/garden/task-2/cpu.stat": "usage_usec 1\n",
		"system.slice/docker-8.scope/init/cgroup.procs":      "0\n",
	})

	for _, tc := range []struct {
		cgroup string
		pid    int
		want   string
	}{
		{"/", 42, "/system.slice/docker-9.scope/garden"},
		{"", 42, "/system.slice/docker-9.scope/garden"},
		{"/", 7, ""},
	} {
		if got := tasksCgroup(root, host, tc.cgroup, "", true, tc.pid).find(); got != tc.want {
			t.Errorf("--cgroup %q, pid %d: tasks %q, want %q", tc.cgroup, tc.pid, got, tc.want)
		}
	}

	if got := tasksCgroup(root, host, "/", "/system.slice/docker-8.scope/garden", true, 42).find(); got != "/system.slice/docker-8.scope/garden" {
		t.Errorf("named: tasks %q", got)
	}
}

// In the host's hierarchy the search for the garden stops at the root of the broker's container: a garden
// above it is another worker's, whose tasks would count as this worker's busy cores outside its own.
func TestABrokerReadingTheHostsHierarchyLooksNoHigherThanItsContainer(t *testing.T) {
	t.Parallel()

	root, host := t.TempDir(), t.TempDir()
	writeFiles(t, root, map[string]string{"proc/self/cgroup": "0::/init\n"})
	writeFiles(t, host, map[string]string{
		"system.slice/docker-9.scope/init/cgroup.procs": "42\n",
		"system.slice/garden/task-1/cpu.stat":           "usage_usec 1\n",
		"garden/task-2/cpu.stat":                        "usage_usec 1\n",
	})

	if got := tasksCgroup(root, host, "/", "", true, 42).find(); got != "" {
		t.Fatalf("tasks %q above the container, want none", got)
	}

	writeFiles(t, host, map[string]string{"system.slice/docker-9.scope/garden/task-3/cpu.stat": "usage_usec 1\n"})

	if got := tasksCgroup(root, host, "/", "", true, 42).find(); got != "/system.slice/docker-9.scope/garden" {
		t.Fatalf("tasks %q, want the container's garden", got)
	}
}

// A worker that makes its garden after the broker started has it found at the broker's next look, the
// broker searching each time until it is there.
func TestAGardenMadeAfterTheBrokerStartedIsFound(t *testing.T) {
	t.Parallel()

	root, host := t.TempDir(), t.TempDir()
	writeFiles(t, root, map[string]string{"proc/self/cgroup": "0::/init\n"})
	writeFiles(t, host, map[string]string{"system.slice/docker-9.scope/init/cgroup.procs": "42\n"})

	search := tasksCgroup(root, host, "/", "", true, 42)
	if search == (gardenSearch{}) {
		t.Fatal("no search")
	}

	if got := search.find(); got != "" {
		t.Fatalf("tasks %q before the garden", got)
	}

	writeFiles(t, host, map[string]string{"system.slice/docker-9.scope/garden/task-1/cpu.stat": "usage_usec 1\n"})

	if got := search.find(); got != "/system.slice/docker-9.scope/garden" {
		t.Fatalf("tasks %q after the garden was made", got)
	}
}

// A broker that shares the host's cgroup namespace looks for the garden no higher than the systemd unit it
// starts from: the garden of a group above that unit is another runner's.
func TestABrokerSharingTheHostsNamespaceLooksNoHigherThanItsUnit(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	cgroupfs := filepath.Join(root, "sys", "fs", "cgroup")
	writeFiles(t, root, map[string]string{
		"proc/self/cgroup": "0::/system.slice/docker-9.scope/init\n",
		"sys/fs/cgroup/system.slice/docker-9.scope/init/cgroup.procs": "42\n",
		"sys/fs/cgroup/system.slice/garden/task-1/cpu.stat":           "usage_usec 1\n",
	})

	for _, host := range []bool{false, true} {
		if got := tasksCgroup(root, cgroupfs, "", "", host, 42).find(); got != "" {
			t.Errorf("host %v: tasks %q above the unit, want none", host, got)
		}
	}

	writeFiles(t, root, map[string]string{"sys/fs/cgroup/system.slice/docker-9.scope/garden/task-2/cpu.stat": "usage_usec 1\n"})

	for _, host := range []bool{false, true} {
		if got := tasksCgroup(root, cgroupfs, "", "", host, 42).find(); got != "/system.slice/docker-9.scope/garden" {
			t.Errorf("host %v: tasks %q, want the unit's garden", host, got)
		}
	}
}
