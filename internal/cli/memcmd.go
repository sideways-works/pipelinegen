package cli

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/sideways-works/pipelinegen/internal/membroker"
	"github.com/sideways-works/pipelinegen/internal/memory"
)

// The broker's defaults: where it listens, how long a grant counts against the worker's memory, and how
// long the first ask in line holds back the others, so a proposed change's batch asking for most of the
// worker delays them at most that long.
const (
	brokerListen   = ":7480"
	brokerRamp     = 5 * time.Minute
	brokerFirstFor = 10 * time.Minute
	// one grant counts at most this, in MB: above the heaviest batch a worker runs, below half a worker.
	brokerMaxGrant = 16384
	// the cores the grants may hold, per core of the host: a batch's slices wait on more than their
	// cores alone, on disk and network, so a little more than the host's cores keeps them busy.
	brokerCPUFactor = 1.25
	// the CPU pressure, in percent, at or above which no ask that waits for CPU is granted.
	brokerCPUPressure = 40
	// the I/O pressure, in percent, at or above which no ask that waits for I/O is granted.
	brokerIOPressure = 40
	// how long after a grant of cores the next waits: avg10 shows a started batch within seconds.
	brokerCPUSettle = 15 * time.Second
	// how often the broker probes the tasks holding cores: a batch that waited before its setup never
	// releases its own.
	brokerProbeEvery = 30 * time.Second
	// brokerStateFile is the file in systemd's STATE_DIRECTORY the broker keeps its grants in.
	brokerStateFile = "grants.json"
)

func runMemory(ctx context.Context, args []string, stdout io.Writer) error {
	return subcommands(ctx, args, []sub{
		{"serve", "hand out a worker's memory and cores to the batches that start on it, in the order they ask: [--listen :7480] [--ramp 5m]", func(ctx context.Context, args []string) error {
			return memoryServe(ctx, args, stdout)
		}},
		{"sample", "measure the peak memory of a sample of a suite's slices on this machine and record it as their peaks: --suite <suite> [--slices <n>]", func(ctx context.Context, args []string) error {
			return memorySampleRun(ctx, args, stdout)
		}},
	})
}

// memoryServe runs the broker of the worker it runs on: beside the Concourse worker, in its container,
// so the memory it reads is what the worker's tasks may use.
func memoryServe(ctx context.Context, args []string, stdout io.Writer) error {
	var (
		listen, root, cgroup, state, name string
		tasks, hostfs                     string
		ramp, firstFor, probe, settle     time.Duration
		maxGrant                          int64
		cpuFactor, cpuHold, ioHold        float64
	)

	fs := flag.NewFlagSet("memory serve", flag.ContinueOnError)
	textVar(fs, &listen, "listen", brokerListen, "the address the broker listens on")
	fs.DurationVar(&ramp, "ramp", brokerRamp, "how long a grant counts against the worker's free memory, by when the batch's own use shows in it")
	fs.DurationVar(&firstFor, "first-for", brokerFirstFor, "how long the first ask in line holds back later ones the memory covers")
	fs.Int64Var(&maxGrant, "max-grant", brokerMaxGrant, "the most one grant counts against the free memory, in MB; 0 is no cap")
	fs.Float64Var(&cpuFactor, "cpu-factor", brokerCPUFactor, "the cores the grants of batches that wait for CPU may hold at once, per core of this machine; 0 counts no cores")
	fs.Float64Var(&cpuHold, "cpu-pressure", brokerCPUPressure, "the CPU pressure (PSI some avg10, percent) at or above which no batch that waits for CPU is granted; 0 holds none back")
	fs.Float64Var(&ioHold, "io-pressure", brokerIOPressure, "the I/O pressure (PSI some, the larger of avg10 and avg60, percent) at or above which no batch or step that waits for I/O is granted; 0 holds none back")
	textVar(fs, &name, "name", workerName(), "the worker's name, at the start of every line of the log (default $CONCOURSE_NAME, else the host's name)")
	fs.DurationVar(&settle, "cpu-settle", brokerCPUSettle, "how long after a grant of cores the next ask for cores waits, so the CPU pressure it reads shows the batch granted before it; 0 waits none")
	fs.DurationVar(&probe, "probe-every", brokerProbeEvery, "how often the broker asks whether the tasks holding cores are still there, ending the cores of one gone twice in a row; 0 asks never")
	textVar(fs, &state, "state", brokerState(), "the file the broker keeps its grants in, so a restart forgets none; \"\" keeps none (default grants.json in systemd's STATE_DIRECTORY, else none)")
	textVar(fs, &root, "root", "/", "where the machine's /proc and /sys are")
	textVar(fs, &cgroup, "cgroup", "", "the cgroup v2 path whose limit holds the worker's tasks, for a broker outside it: the first line of /proc/<the worker's pid>/cgroup less its 0::, such as /system.slice/docker-<id>.scope (default the broker's own)")
	textVar(fs, &tasks, "tasks-cgroup", "", "the cgroup v2 path with a child group per task of the worker; the cores the machine keeps busy outside them hold cores as grants do; \"none\" counts none (default the Concourse worker's garden under --cgroup, else the nearest at or above the broker's own cgroup, where there is one)")
	textVar(fs, &hostfs, "host-cgroupfs", "", "the host's cgroup v2 hierarchy as mounted for a broker in a container with its own cgroup namespace, such as /host/sys/fs/cgroup; only the cores busy outside the tasks are read from it, and --tasks-cgroup names a path in it (default the garden nearest at or above the broker's own group in it); memory and pressure are still read under --root and --cgroup")

	if err := parse(ctx, fs, args); err != nil {
		return err
	}

	if cpuFactor < 0 || cpuHold < 0 || cpuHold > 100 || ioHold < 0 || ioHold > 100 || probe < 0 || settle < 0 {
		return fmt.Errorf("%w: --cpu-factor, --cpu-settle and --probe-every are at least 0, and --cpu-pressure and --io-pressure percentages", errUsage)
	}

	l, err := (&net.ListenConfig{}).Listen(ctx, "tcp", listen)
	if err != nil {
		return fmt.Errorf("memory serve: %w", err)
	}

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM, os.Interrupt)
	defer stop()

	b := &membroker.Broker{
		Read: func() (memory.Reading, float64, error) {
			read := memory.Read
			if cgroup != "" {
				read = func(root string) (memory.Reading, error) { return memory.ReadAt(root, cgroup) }
			}

			r, err := read(root)

			return r, memory.Pressure(root), err
		},
		Ramp:     ramp,
		FirstFor: firstFor,
		MaxGrant: maxGrant,
		Log:      stdout,
		// the broker runs on the worker's host, whose cores its tasks share
		CPUs:      float64(memory.Cores(root)) * cpuFactor,
		CPUHold:   cpuHold,
		ReadCPU:   func() float64 { return memory.CPUPressure(root) },
		IOHold:    ioHold,
		ReadIO:    func() float64 { return memory.IOPressure(root) },
		CPUSettle: settle,
		State:     state,
		Name:      name,
	}

	if probe > 0 {
		b.Gone, b.ProbeEvery = membroker.TaskGone, probe
	}

	outside := countOutside(b, root, cgroup, tasks, hostfs, stdout)

	if err := say(stdout, "memory broker of %s on %s, grants counting %s, %.1f cores%s, holding back at %.0f%% CPU and %.0f%% I/O pressure\n",
		cmp.Or(name, "this worker"), l.Addr(), ramp, b.CPUs, outside, cpuHold, ioHold); err != nil {
		return err
	}

	return b.Serve(ctx, l)
}

// countOutside has the broker count the cores busy outside the worker's tasks where it finds them, and
// is how the broker's first line says so.
func countOutside(b *membroker.Broker, root, cgroup, named, hostfs string, log io.Writer) string {
	cgroupfs := filepath.Join(root, "sys", "fs", "cgroup")
	if hostfs != "" {
		cgroupfs = hostfs
	}

	tasks := tasksCgroup(root, cgroupfs, cgroup, named, hostfs != "", os.Getpid())
	if tasks == "" {
		return ", no cores counted busy outside the tasks"
	}

	outside := &memory.Outside{Cgroupfs: cgroupfs, Tasks: tasks, Log: log}
	b.ReadOutside, b.Machine = outside.Cores, float64(memory.CoresIn(cgroupfs, root))

	if hostfs != "" {
		return ", cores busy outside the tasks in " + tasks + " of " + hostfs + " counted"
	}

	return ", cores busy outside the tasks in " + tasks + " counted"
}

// tasksCgroup is the cgroup, in the hierarchy mounted at cgroupfs, whose child groups are the worker's
// tasks: the one named, none for "none", else the garden the Concourse worker keeps its containers in.
// That is under cgroup where one is given and cgroupfs is the broker's own hierarchy; else the nearest
// garden at or above the broker's own group (pid's in the host's hierarchy), since a broker started
// beside the worker in its container sits in a group of its own below the worker's root.
func tasksCgroup(root, cgroupfs, cgroup, named string, host bool, pid int) string {
	switch named {
	case "none":
		return ""
	case "":
	default:
		return named
	}

	if cgroup != "" && !host {
		return gardenIn(cgroupfs, path.Join(cgroup, "garden"))
	}

	own := memory.OwnCgroup(root)
	if host {
		own = memory.GroupOf(cgroupfs, pid)
	}

	if own == "" {
		return ""
	}

	for p := own; ; p = path.Dir(p) {
		if g := gardenIn(cgroupfs, path.Join(p, "garden")); g != "" {
			return g
		}

		if p == "/" {
			return ""
		}
	}
}

// gardenIn is p where it is a group in the hierarchy mounted at cgroupfs, else "".
func gardenIn(cgroupfs, p string) string {
	if fi, err := os.Stat(filepath.Join(cgroupfs, filepath.FromSlash(p))); err != nil || !fi.IsDir() {
		return ""
	}

	return p
}

// workerName is the broker's worker by default: the Concourse worker's name where the broker runs
// beside it in its container, else the host's.
func workerName() string {
	if n := os.Getenv("CONCOURSE_NAME"); n != "" {
		return n
	}

	n, err := os.Hostname()
	if err != nil {
		return ""
	}

	return n
}

// brokerState is where the broker keeps its grants by default: in the state directory systemd gives its
// unit (StateDirectory=), and nowhere without one.
func brokerState() string {
	dir := os.Getenv("STATE_DIRECTORY")
	if dir == "" {
		return ""
	}

	// systemd lists one directory per StateDirectory= entry
	dir, _, _ = strings.Cut(dir, ":")

	return filepath.Join(dir, brokerStateFile)
}
