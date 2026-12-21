package memory

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// cpuAt writes the machine's CPU seconds and each task's, by its group's name; a task left out has ended.
func cpuAt(t *testing.T, root string, all float64, tasks map[string]float64) {
	t.Helper()

	dir := filepath.Join(root, "sys", "fs", "cgroup", "worker", "tasks")
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}

	files := map[string]string{"sys/fs/cgroup/cpu.stat": fmt.Sprintf("usage_usec %d\nuser_usec 0\n", int64(all*1e6))}
	for name, sec := range tasks {
		files["sys/fs/cgroup/worker/tasks/"+name+"/cpu.stat"] = fmt.Sprintf("usage_usec %d\n", int64(sec*1e6))
	}

	write(t, root, files)
}

func near(a, b float64) bool { return math.Abs(a-b) < 0.01 }

// The cores outside the tasks are the machine's CPU time less the tasks' over the window: a task that
// starts counts from its start, and the readings before the window count no longer.
func TestTheCoresOutsideTheTasksLeaveTheTasksOut(t *testing.T) {
	root := t.TempDir()
	o := &Outside{Cgroupfs: filepath.Join(root, "sys", "fs", "cgroup"), Tasks: "/worker/tasks", Window: time.Minute}
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	cpuAt(t, root, 1000, map[string]float64{"a": 100})

	if got := o.Cores(t0); got != -1 {
		t.Fatalf("one reading: %v, want -1", got)
	}

	// 10 s: the machine used 60 core-seconds, task a 40 of them and the new task b 15: 5 outside
	cpuAt(t, root, 1060, map[string]float64{"a": 140, "b": 15})

	if got := o.Cores(t0.Add(10 * time.Second)); !near(got, 0.5) {
		t.Fatalf("after 10 s: %v cores outside, want 0.5", got)
	}

	// the next 10 s: 80 more, all of it the tasks': the average over both is 0.25
	cpuAt(t, root, 1140, map[string]float64{"a": 190, "b": 45})

	if got := o.Cores(t0.Add(20 * time.Second)); !near(got, 0.25) {
		t.Fatalf("after 20 s: %v cores outside, want 0.25", got)
	}

	// 50 s on, 150 core-seconds outside the tasks: the first interval left the window, the second's
	// none and these 150 average 2.5 over the minute
	cpuAt(t, root, 1140+150+200, map[string]float64{"a": 190 + 200})

	if got := o.Cores(t0.Add(70 * time.Second)); !near(got, 2.5) {
		t.Fatalf("a minute on: %v cores outside, want 2.5", got)
	}
}

// A machine whose CPU time can't be read, or whose tasks' group is gone, counts nothing outside (-1)
// rather than every task as outside, and says so once.
func TestNoTasksGroupCountsNothingOutside(t *testing.T) {
	var log bytes.Buffer

	o := &Outside{Cgroupfs: t.TempDir(), Tasks: "/worker/tasks", Log: &log}
	if got := o.Cores(time.Now()); got != -1 {
		t.Fatalf("no cpu.stat: %v", got)
	}

	root := t.TempDir()
	o = &Outside{Cgroupfs: filepath.Join(root, "sys", "fs", "cgroup"), Tasks: "/none", Log: &log}
	t0 := time.Now()

	write(t, root, map[string]string{"sys/fs/cgroup/cpu.stat": "usage_usec 1000000000\n"})
	o.Cores(t0)
	write(t, root, map[string]string{"sys/fs/cgroup/cpu.stat": "usage_usec 1020000000\n"})

	if got := o.Cores(t0.Add(10 * time.Second)); got != -1 {
		t.Fatalf("no tasks group: %v cores outside, want -1", got)
	}

	if n := strings.Count(log.String(), "no cores counted busy outside the tasks"); n != 2 {
		t.Fatalf("said %d times for two Outsides, want once each:\n%s", n, log.String())
	}
}

// A reading after a gap longer than the window starts the count afresh: the tasks that ended in the gap
// would otherwise count as outside.
func TestAReadingAfterALongGapIsANewStart(t *testing.T) {
	root := t.TempDir()
	o := &Outside{Cgroupfs: filepath.Join(root, "sys", "fs", "cgroup"), Tasks: "/worker/tasks", Window: time.Minute}
	t0 := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	cpuAt(t, root, 1000, map[string]float64{"a": 100})
	o.Cores(t0)

	// ten minutes on, task a gone after using 3000 core-seconds: none of it is outside
	cpuAt(t, root, 4000, map[string]float64{"b": 10})

	if got := o.Cores(t0.Add(10 * time.Minute)); got != -1 {
		t.Fatalf("after the gap: %v, want -1 (a new start)", got)
	}

	cpuAt(t, root, 4010, map[string]float64{"b": 20})

	if got := o.Cores(t0.Add(10*time.Minute + 10*time.Second)); !near(got, 0) {
		t.Fatalf("the next reading: %v cores outside, want 0", got)
	}
}

// A task's group made anew under the same name reads less than before: it counts from its start, never
// as a negative that would hide cores used outside.
func TestATaskGroupMadeAnewCountsFromItsStart(t *testing.T) {
	root := t.TempDir()
	o := &Outside{Cgroupfs: filepath.Join(root, "sys", "fs", "cgroup"), Tasks: "/worker/tasks"}
	t0 := time.Now()

	cpuAt(t, root, 1000, map[string]float64{"a": 500})
	o.Cores(t0)

	// a made anew has used 20 of the 50 core-seconds; 30 were outside
	cpuAt(t, root, 1050, map[string]float64{"a": 20})

	if got := o.Cores(t0.Add(10 * time.Second)); !near(got, 3) {
		t.Fatalf("%v cores outside, want 3", got)
	}
}

// The machine's cores are those its root cgroup may run on, else the CPUs its /proc/stat lists.
func TestTheMachinesCoresFromItsRoot(t *testing.T) {
	root := t.TempDir()
	write(t, root, map[string]string{"sys/fs/cgroup/cpuset.cpus.effective": "0-7,16-23\n", "proc/stat": "cpu  1 2 3\ncpu0 1\ncpu1 1\n"})

	if got := Cores(root); got != 16 {
		t.Fatalf("cpuset: %d cores, want 16", got)
	}

	root = t.TempDir()
	write(t, root, map[string]string{"proc/stat": "cpu  1 2 3\ncpu0 1\ncpu1 1\ncpu2 1\nintr 5\n"})

	if got := Cores(root); got != 3 {
		t.Fatalf("proc/stat: %d cores, want 3", got)
	}
}

// With the host's hierarchy mounted elsewhere, the machine's cores are those of its root, not of the
// container's own /sys/fs/cgroup.
func TestTheMachinesCoresFromTheHostsHierarchy(t *testing.T) {
	root, host := t.TempDir(), t.TempDir()
	write(t, root, map[string]string{"sys/fs/cgroup/cpuset.cpus.effective": "0-3\n"})
	write(t, host, map[string]string{"cpuset.cpus.effective": "0-15\n"})

	if got := CoresIn(host, root); got != 16 {
		t.Fatalf("%d cores, want 16", got)
	}
}

// A process finds its own group in a hierarchy by its PID in the group's cgroup.procs, and none where no
// group lists it.
func TestAProcessFindsItsGroupByItsPID(t *testing.T) {
	host := t.TempDir()
	write(t, host, map[string]string{
		"cgroup.procs":                                  "1\n",
		"system.slice/a.service/cgroup.procs":           "0\n420\n",
		"system.slice/docker-9.scope/init/cgroup.procs": "42\n",
	})

	if got := GroupOf(host, 42); got != "/system.slice/docker-9.scope/init" {
		t.Fatalf("group %q", got)
	}

	if got := GroupOf(host, 7); got != "" {
		t.Fatalf("group %q for a PID no group lists", got)
	}
}

// Without its tasks' group the count is none, and Find is asked again at each reading: once it names the
// group, the count starts from there.
func TestTheTasksGroupIsLookedForUntilFound(t *testing.T) {
	root := t.TempDir()
	cpuAt(t, root, 100, map[string]float64{})

	var (
		log  bytes.Buffer
		asks int
		made bool
	)

	o := &Outside{Cgroupfs: filepath.Join(root, "sys", "fs", "cgroup"), Log: &log, Find: func() string {
		asks++

		if made {
			return "/worker/tasks"
		}

		return ""
	}}

	t0 := time.Now()
	if got := o.Cores(t0); got != -1 {
		t.Fatalf("%v cores without the tasks' group, want -1", got)
	}

	if got := o.Cores(t0.Add(10 * time.Second)); got != -1 || asks != 2 {
		t.Fatalf("%v cores, %d asks, want -1 and 2", got, asks)
	}

	made = true

	cpuAt(t, root, 110, map[string]float64{"a": 4})
	o.Cores(t0.Add(20 * time.Second))
	cpuAt(t, root, 130, map[string]float64{"a": 14})

	if got := o.Cores(t0.Add(30 * time.Second)); !near(got, 1) || o.Tasks != "/worker/tasks" {
		t.Fatalf("%v cores in %q, want 1 in /worker/tasks", got, o.Tasks)
	}

	if !strings.Contains(log.String(), "counted again") {
		t.Fatalf("log %q", log.String())
	}
}
