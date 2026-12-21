package memory

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Outside measures the cores a machine uses outside its tasks: all its CPU time (the root cgroup's)
// less that of each child group of Tasks, the cgroup that holds one group per task. What the tasks use
// is the broker's to grant; the rest (another runner's steps, the machine's own services, the runner's
// own work beside its tasks) takes cores no grant knows of.
type Outside struct {
	// Cgroupfs is where the machine's cgroup v2 hierarchy is mounted, its root the machine's: /sys/fs/cgroup,
	// or the host's mounted into a container with its own cgroup namespace, whose /sys/fs/cgroup is only
	// the container's group.
	Cgroupfs string
	// Tasks is the cgroup v2 path whose child groups are the tasks, such as
	// /system.slice/docker-<id>.scope/garden.
	Tasks string
	// Find, when set, names Tasks while it is "": it is asked again at each reading until it does, so a
	// group the worker makes after the broker started is found.
	Find func() string
	// Window is how far back the cores are averaged, a minute when 0.
	Window time.Duration
	// Log, when set, gets one line when the CPU time or the tasks can't be read, and one when they can
	// again.
	Log io.Writer

	mu     sync.Mutex
	at     time.Time
	all    float64
	tasks  map[string]float64
	spans  []span
	failed bool
}

// span is the CPU seconds used outside the tasks over one interval between readings.
type span struct {
	end      time.Time
	seconds  float64
	interval time.Duration
}

var (
	errNoCPUTime = errors.New("no CPU time")
	errNoTasks   = errors.New("no tasks group")
)

// Cores reads the machine's CPU time at now and is the cores used outside the tasks over the window
// before it; -1 until two readings span some time, and where the CPU time or the tasks' group can't be
// read, since every task would then count as outside and its cores twice.
func (o *Outside) Cores(now time.Time) float64 {
	o.mu.Lock()
	defer o.mu.Unlock()

	all, tasks, err := o.read()
	if err != nil {
		if !o.failed && o.Log != nil {
			fmt.Fprintf(o.Log, "no cores counted busy outside the tasks: %v\n", err) //nolint:errcheck // a log line
		}

		o.failed, o.at, o.spans = true, time.Time{}, nil

		return -1
	}

	if o.failed && o.Log != nil {
		fmt.Fprintf(o.Log, "cores busy outside the tasks in %s counted again\n", o.Tasks) //nolint:errcheck // a log line
	}

	o.failed = false

	window := o.Window
	if window <= 0 {
		window = time.Minute
	}

	switch {
	case o.at.IsZero() || !now.After(o.at):
	case now.Sub(o.at) > window:
		// a reading after a long gap would bill every task that ended in it as outside: it starts
		// the count afresh
		o.spans = nil
	default:
		// a task started since the last reading counts from its start, as does one whose group was
		// made anew; one that ended since left no group to read, so what it used in its last interval
		// counts as outside: readings a few seconds apart keep that small
		inTasks := 0.0

		for name, sec := range tasks {
			if old, ok := o.tasks[name]; ok && sec >= old {
				sec -= old
			}

			inTasks += sec
		}

		o.spans = append(o.spans, span{end: now, seconds: max(all-o.all-inTasks, 0), interval: now.Sub(o.at)})
	}

	o.at, o.all, o.tasks = now, all, tasks

	for len(o.spans) > 0 && now.Sub(o.spans[0].end) >= window {
		o.spans = o.spans[1:]
	}

	var (
		seconds  float64
		interval time.Duration
	)

	for _, s := range o.spans {
		seconds += s.seconds
		interval += s.interval
	}

	if interval <= 0 {
		return -1
	}

	return seconds / interval.Seconds()
}

// read is the machine's CPU seconds and each task's, by its group's name.
func (o *Outside) read() (float64, map[string]float64, error) {
	cg := o.Cgroupfs

	if o.Tasks == "" && o.Find != nil {
		o.Tasks = o.Find()
	}

	if o.Tasks == "" {
		return 0, nil, errNoTasks
	}

	all, ok := cpuSeconds(cg)
	if !ok {
		return 0, nil, fmt.Errorf("%w in %s", errNoCPUTime, filepath.Join(cg, "cpu.stat"))
	}

	dir := filepath.Join(cg, filepath.FromSlash(o.Tasks))

	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, nil, fmt.Errorf("%w: %w", errNoTasks, err)
	}

	tasks := map[string]float64{}

	for _, e := range entries {
		if !e.IsDir() {
			continue
		}

		if sec, ok := cpuSeconds(filepath.Join(dir, e.Name())); ok {
			tasks[e.Name()] = sec
		}
	}

	return all, tasks, nil
}

// cpuSeconds is a cgroup's CPU time, cgroup v2's usage_usec, in seconds.
func cpuSeconds(dir string) (float64, bool) {
	f, err := fields(filepath.Join(dir, "cpu.stat"), " ")
	if err != nil {
		return 0, false
	}

	v, ok := f["usage_usec"]
	if !ok {
		return 0, false
	}

	return float64(atoi(v)) / 1e6, true
}

// Cores is the cores of the machine under root: those its root cgroup may run on
// (cpuset.cpus.effective), else the cpuN lines of its /proc/stat, else the Go runtime's count.
func Cores(root string) int { return CoresIn(filepath.Join(root, "sys", "fs", "cgroup"), root) }

// CoresIn is Cores with the root cgroup of the hierarchy mounted at cgroupfs.
func CoresIn(cgroupfs, root string) int {
	if data, err := os.ReadFile(filepath.Join(cgroupfs, "cpuset.cpus.effective")); err == nil { //nolint:gosec // the machine's own file
		if n := cpuList(strings.TrimSpace(string(data))); n > 0 {
			return n
		}
	}

	if data, err := os.ReadFile(filepath.Join(root, "proc", "stat")); err == nil { //nolint:gosec // the machine's own file
		n := 0

		for line := range strings.SplitSeq(string(data), "\n") {
			if rest, ok := strings.CutPrefix(line, "cpu"); ok && rest != "" && rest[0] >= '0' && rest[0] <= '9' {
				n++
			}
		}

		if n > 0 {
			return n
		}
	}

	return runtime.NumCPU()
}

// cpuList counts the CPUs of a list such as 0-7,16-23 or 3; 0 for one it can't read.
func cpuList(s string) int {
	n := 0

	for part := range strings.SplitSeq(s, ",") {
		lo, hi, ranged := strings.Cut(part, "-")

		a, err := strconv.Atoi(lo)
		if err != nil {
			return 0
		}

		b := a

		if ranged {
			if b, err = strconv.Atoi(hi); err != nil || b < a {
				return 0
			}
		}

		n += b - a + 1
	}

	return n
}

// OwnCgroup is the cgroup v2 path of the reading process, "/" inside a container's own namespace, ""
// where it can't be read.
func OwnCgroup(root string) string {
	p, ok := unifiedPath(root)
	if !ok {
		return ""
	}

	return p
}

// GroupOf is the path, in the cgroup v2 hierarchy mounted at cgroupfs, of the group whose cgroup.procs
// lists pid; "" where none does. The kernel numbers the processes of cgroup.procs in the reader's PID
// namespace, so a process in a container finds its own group in the host's hierarchy by its own PID,
// though its own /proc/self/cgroup names that group only relative to the container's cgroup namespace.
func GroupOf(cgroupfs string, pid int) string {
	want := strconv.Itoa(pid)
	found := ""

	walked := filepath.WalkDir(cgroupfs, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			// a group that can't be read holds no process the walk could find
			return filepath.SkipDir
		}

		if !d.IsDir() {
			return nil
		}

		data, err := os.ReadFile(filepath.Join(p, "cgroup.procs")) //nolint:gosec // the machine's own file
		if err == nil && slices.Contains(strings.Split(string(data), "\n"), want) {
			rel, _ := filepath.Rel(cgroupfs, p) //nolint:errcheck // p is under cgroupfs
			found = path.Clean("/" + filepath.ToSlash(rel))

			return filepath.SkipAll
		}

		return nil
	})
	if walked != nil {
		return ""
	}

	return found
}
