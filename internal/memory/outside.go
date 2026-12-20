package memory

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Outside measures the cores a machine uses outside its tasks: all its CPU time (the root cgroup's)
// less that of each child group of Tasks, the cgroup that holds one group per task. What the tasks use
// is the broker's to grant; the rest (another runner's steps, the machine's own services, the runner's
// own work beside its tasks) takes cores no grant knows of.
type Outside struct {
	// Root is where the machine's /sys is.
	Root string
	// Tasks is the cgroup v2 path whose child groups are the tasks, such as
	// /system.slice/docker-<id>.scope/garden.
	Tasks string
	// Window is how far back the cores are averaged, a minute when 0.
	Window time.Duration

	mu    sync.Mutex
	at    time.Time
	all   float64
	tasks map[string]float64
	spans []span
}

// span is the CPU seconds used outside the tasks over one interval between readings.
type span struct {
	end      time.Time
	seconds  float64
	interval time.Duration
}

var errNoCPUTime = errors.New("no CPU time")

// Cores reads the machine's CPU time at now and is the cores used outside the tasks over the window
// before it, -1 until two readings span some time, or where the CPU time can't be read.
func (o *Outside) Cores(now time.Time) float64 {
	o.mu.Lock()
	defer o.mu.Unlock()

	all, tasks, err := o.read()
	if err != nil {
		return -1
	}

	if !o.at.IsZero() && now.After(o.at) {
		// a task started since the last reading counts from its start; one that ended since left no
		// group to read, so what it used in its last interval counts as outside: readings a few
		// seconds apart keep that small
		inTasks := 0.0

		for name, sec := range tasks {
			inTasks += sec - o.tasks[name]
		}

		o.spans = append(o.spans, span{end: now, seconds: max(all-o.all-inTasks, 0), interval: now.Sub(o.at)})
	}

	o.at, o.all, o.tasks = now, all, tasks

	window := o.Window
	if window <= 0 {
		window = time.Minute
	}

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
	cg := filepath.Join(o.Root, "sys", "fs", "cgroup")

	all, ok := cpuSeconds(cg)
	if !ok {
		return 0, nil, errNoCPUTime
	}

	tasks := map[string]float64{}

	dir := filepath.Join(cg, filepath.FromSlash(o.Tasks))

	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return 0, nil, err //nolint:wrapcheck // the caller reads it as unknown
	}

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
