package memory

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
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
	o := &Outside{Root: root, Tasks: "/worker/tasks", Window: time.Minute}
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

// A machine whose CPU time can't be read says so, and one with no tasks counts all of it outside.
func TestTheCoresOutsideWithoutATasksGroup(t *testing.T) {
	o := &Outside{Root: t.TempDir(), Tasks: "/worker/tasks"}
	if got := o.Cores(time.Now()); got != -1 {
		t.Fatalf("no cpu.stat: %v", got)
	}

	root := t.TempDir()
	o = &Outside{Root: root, Tasks: "/none"}
	t0 := time.Now()

	write(t, root, map[string]string{"sys/fs/cgroup/cpu.stat": "usage_usec 1000000000\n"})
	o.Cores(t0)
	write(t, root, map[string]string{"sys/fs/cgroup/cpu.stat": "usage_usec 1020000000\n"})

	if got := o.Cores(t0.Add(10 * time.Second)); !near(got, 2) {
		t.Fatalf("no tasks: %v cores outside, want 2", got)
	}
}
