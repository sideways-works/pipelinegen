package membroker

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sideways-works/pipelinegen/internal/memory"
)

// fake is a worker whose free memory the test sets.
type fake struct{ free atomic.Int64 }

func (f *fake) read() (memory.Reading, float64, error) {
	return memory.Reading{Available: f.free.Load(), Total: 16000}, 0, nil
}

func serve(t *testing.T, f *fake, ramp time.Duration) string {
	t.Helper()

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	b := &Broker{Read: f.read, Ramp: ramp, Every: 10 * time.Millisecond}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	go func() { _ = b.Serve(ctx, l) }() //nolint:errcheck // ends with the test

	return l.Addr().String()
}

// Two batches asking at once for what only one fits: the first is granted, the second waits until the
// first's grant has ramped out and the memory it reads covers it.
func TestBatchesAskingAtOnceAreGrantedOneAfterTheOther(t *testing.T) {
	f := &fake{}
	f.free.Store(8000)
	addr := serve(t, f, 200*time.Millisecond)

	var (
		wg    sync.WaitGroup
		order []string
		mu    sync.Mutex
	)

	for _, who := range []string{"a", "b"} {
		wg.Go(func() {
			ans, err := Ask(t.Context(), addr, Request{MB: 6000, WaitSeconds: 5, Who: who})
			if err != nil || !ans.Granted {
				t.Errorf("%s: %+v %v", who, ans, err)
			}

			mu.Lock()

			order = append(order, who)

			mu.Unlock()
		})

		time.Sleep(20 * time.Millisecond)
	}

	time.Sleep(100 * time.Millisecond)

	mu.Lock()
	if len(order) != 1 {
		t.Fatalf("granted %v before the first grant ramped out", order)
	}
	mu.Unlock()

	wg.Wait()

	if strings.Join(order, " ") != "a b" {
		t.Fatalf("order %v", order)
	}
}

func TestAnAskTheMemoryNeverCoversIsRefusedWhenItsWaitEnds(t *testing.T) {
	f := &fake{}
	f.free.Store(3000)
	addr := serve(t, f, time.Minute)

	ans, err := Ask(t.Context(), addr, Request{MB: 6000, WaitSeconds: 0.2, Who: "big"})
	if err != nil || ans.Granted || !strings.Contains(ans.Why, "3000 MB free less 0 MB granted lately") {
		t.Fatalf("%+v %v", ans, err)
	}

	// one more than the worker could ever hold starts at once
	ans, err = Ask(t.Context(), addr, Request{MB: 20000, WaitSeconds: 0.2, Who: "huge"})
	if err != nil || !ans.Granted {
		t.Fatalf("huge: %+v %v", ans, err)
	}
}

func TestAnAskWaitsWhileTheFirstInLineWaits(t *testing.T) {
	f := &fake{}
	f.free.Store(5000)
	addr := serve(t, f, time.Minute)

	big := make(chan Answer, 1)

	go func() {
		ans, _ := Ask(t.Context(), addr, Request{MB: 6000, WaitSeconds: 5, Who: "big"}) //nolint:errcheck // checked by its answer
		big <- ans
	}()

	time.Sleep(50 * time.Millisecond)

	// a small ask behind a big one waits its turn, so the big one isn't starved
	small, err := Ask(t.Context(), addr, Request{MB: 1000, WaitSeconds: 0.2, Who: "small"})
	if err != nil || small.Granted {
		t.Fatalf("small went first: %+v %v", small, err)
	}

	f.free.Store(7000)

	if ans := <-big; !ans.Granted {
		t.Fatalf("big: %+v", ans)
	}
}

func TestAnUnreachableBrokerSaysSo(t *testing.T) {
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr := l.Addr().String()
	_ = l.Close() //nolint:errcheck // nothing listens there now

	if _, err := Ask(t.Context(), addr, Request{MB: 1, WaitSeconds: 1}); err == nil || !strings.Contains(err.Error(), "memory broker unreachable") {
		t.Fatal(err)
	}
}

func TestTheFirstInLineHoldsTheOthersBackOnlyForAWhile(t *testing.T) {
	f := &fake{}
	f.free.Store(5000)

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	b := &Broker{Read: f.read, Ramp: time.Minute, Every: 10 * time.Millisecond, FirstFor: 150 * time.Millisecond}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	go func() { _ = b.Serve(ctx, l) }() //nolint:errcheck // ends with the test

	addr := l.Addr().String()

	go func() {
		_, _ = Ask(t.Context(), addr, Request{MB: 15000, WaitSeconds: 5, Who: "most of it"}) //nolint:errcheck // never granted here
	}()

	time.Sleep(30 * time.Millisecond)

	start := time.Now()

	small, err := Ask(t.Context(), addr, Request{MB: 1000, WaitSeconds: 5, Who: "small"})
	if err != nil || !small.Granted {
		t.Fatalf("small: %+v %v", small, err)
	}

	if waited := time.Since(start); waited < 80*time.Millisecond {
		t.Fatalf("small went first after %s, before the first in line's while", waited)
	}
}

func TestARequestOutOfBoundsIsRefusedUnread(t *testing.T) {
	f := &fake{}
	f.free.Store(8000)
	addr := serve(t, f, time.Minute)

	for name, req := range map[string]Request{
		"a negative ask":   {MB: -1, WaitSeconds: 1},
		"a wait of a week": {MB: 1, WaitSeconds: 7 * 24 * 3600},
		"a long name":      {MB: 1, WaitSeconds: 1, Who: strings.Repeat("x", 300)},
	} {
		ans, err := Ask(t.Context(), addr, req)
		if err != nil || ans.Granted || !strings.Contains(ans.Why, "a request is one line of JSON") {
			t.Errorf("%s: %+v %v", name, ans, err)
		}
	}
}

func TestATaskAsksOnceAtATimeAndHoldsOneGrant(t *testing.T) {
	f := &fake{}
	f.free.Store(9000)

	b := &Broker{Read: f.read, Ramp: time.Minute, Every: 10 * time.Millisecond}

	running(t, b)

	// a first ask from the task waits for room
	waiting := make(chan Answer, 1)

	go func() { waiting <- b.ask(t.Context(), Request{MB: 12000, WaitSeconds: 0.3}, "10.80.0.7") }()

	time.Sleep(50 * time.Millisecond)

	if ans := b.ask(t.Context(), Request{MB: 1000, WaitSeconds: 1}, "10.80.0.7"); ans.Granted || ans.Why != busy {
		t.Fatalf("a second ask at once: %+v", ans)
	}

	<-waiting

	// granted twice in a row, the task holds its last grant alone
	for range 2 {
		if ans := b.ask(t.Context(), Request{MB: 4000, WaitSeconds: 1}, "10.80.0.7"); !ans.Granted {
			t.Fatalf("%+v", ans)
		}
	}

	if ans := b.ask(t.Context(), Request{MB: 5000, WaitSeconds: 1}, "10.80.0.8"); !ans.Granted || ans.HeldMB != 9000 {
		t.Fatalf("another task: %+v", ans)
	}
}

func TestAGrantCountsAtMostTheCap(t *testing.T) {
	f := &fake{}
	f.free.Store(9000)

	b := &Broker{Read: f.read, Ramp: time.Minute, Every: 10 * time.Millisecond, MaxGrant: 8000}

	running(t, b)

	if ans := b.Ask(t.Context(), Request{MB: 12000, WaitSeconds: 1}); !ans.Granted || ans.HeldMB != 8000 {
		t.Fatalf("%+v", ans)
	}
}

// cpuBroker runs a broker of 8000 MB free, with cores and a CPU pressure the test sets.
// running runs b until the test ends, and the test ends only once b has stopped: a reading in flight
// would otherwise still write into the test's temporary directory while it is removed.
func running(t *testing.T, b *Broker) {
	t.Helper()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() {
		defer close(done)

		b.Run(ctx)
	}()

	t.Cleanup(func() {
		cancel()
		<-done
	})
}

func cpuBroker(t *testing.T, cpus, hold float64) (*Broker, *atomic.Int64) {
	t.Helper()

	f := &fake{}
	f.free.Store(8000)

	var psi atomic.Int64

	b := &Broker{Read: f.read, Ramp: time.Minute, Every: 10 * time.Millisecond, CPUs: cpus, CPUHold: hold, ReadCPU: func() float64 { return float64(psi.Load()) }}

	running(t, b)

	return b, &psi
}

func TestCoresHeldBlockASecondAskUntilTheFirstsLeaseEndsOrItReleases(t *testing.T) {
	for _, tc := range []struct {
		name string
		// end ends the first grant's cores: its lease runs out, or its batch releases them
		lease float64
		end   func(b *Broker)
	}{
		{"the lease ends", 0.2, func(*Broker) {}},
		{"the first releases", 60, func(b *Broker) { b.drop(Request{Release: true, Who: "first"}, "10.80.0.7") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, _ := cpuBroker(t, 4, 0)

			first := b.ask(t.Context(), Request{MB: 100, WaitSeconds: 1, Who: "first", CPU: true, Cores: 3, LeaseSeconds: tc.lease}, "10.80.0.7")
			if !first.Granted || first.HeldCores != 3 || first.FreeCores != 4 {
				t.Fatalf("first: %+v", first)
			}

			// 3 of 4 cores held: 2 more wait, and are refused when their wait ends first
			if ans := b.ask(t.Context(), Request{MB: 100, WaitSeconds: 0.05, Who: "second", CPU: true, Cores: 2}, "10.80.0.8"); ans.Granted ||
				!strings.Contains(ans.Why, "3.0 of 4.0 cores granted lately, CPU pressure 0.0%, for 2.0 cores asked") {
				t.Fatalf("second while the first holds its cores: %+v", ans)
			}

			tc.end(b)

			if ans := b.ask(t.Context(), Request{MB: 100, WaitSeconds: 1, Who: "second", CPU: true, Cores: 2}, "10.80.0.8"); !ans.Granted || ans.HeldCores != 2 {
				t.Fatalf("second once the first's cores ended: %+v", ans)
			}
		})
	}
}

// A batch's ask for many cores, first in line past FirstFor, keeps its cores: a smaller batch's ask the
// free cores cover no longer takes them ahead of it, a step's still does, and it starts once the cores
// held have ended.
func TestAnAskWaitingPastFirstForKeepsItsCores(t *testing.T) {
	b, _ := cpuBroker(t, 8, 0)
	b.FirstFor = 100 * time.Millisecond

	if ans := b.ask(t.Context(), Request{MB: 100, WaitSeconds: 1, Who: "running", CPU: true, Cores: 4, LeaseSeconds: 60}, "10.80.0.7"); !ans.Granted {
		t.Fatalf("running: %+v", ans)
	}

	big := make(chan Answer, 1)

	go func() {
		big <- b.ask(t.Context(), Request{MB: 100, WaitSeconds: 5, Who: "big", CPU: true, Cores: 6}, "10.80.0.8")
	}()

	time.Sleep(150 * time.Millisecond)

	// 4 of 8 cores held cover 2 more, but big keeps 6
	if ans := b.ask(t.Context(), Request{MB: 100, WaitSeconds: 0.1, Who: "small", CPU: true, Cores: 2}, "10.80.0.9"); ans.Granted ||
		!strings.Contains(ans.Why, `4.0 of 8.0 cores granted lately, CPU pressure 0.0%, for 2.0 cores asked, 6.0 kept for "big", waiting`) {
		t.Fatalf("small behind big: %+v", ans)
	}

	if ans := b.ask(t.Context(), Request{MB: 100, WaitSeconds: 1, Who: "report batch-end", Step: true, CPU: true, Cores: 1, LeaseSeconds: 60}, "10.80.0.10"); !ans.Granted {
		t.Fatalf("a step behind big: %+v", ans)
	}

	b.drop(Request{Release: true, Who: "running"}, "10.80.0.7")

	// beside the step's 1
	if ans := <-big; !ans.Granted || ans.HeldCores != 7 {
		t.Fatalf("big once the cores held ended: %+v", ans)
	}

	if ans := b.ask(t.Context(), Request{MB: 100, WaitSeconds: 1, Who: "small", CPU: true, Cores: 1}, "10.80.0.9"); !ans.Granted || ans.HeldCores != 8 {
		t.Fatalf("small after big: %+v", ans)
	}
}

func TestAnAskForMoreCoresThanTheWorkerHasStartsAtOnce(t *testing.T) {
	b, _ := cpuBroker(t, 4, 0)

	if ans := b.ask(t.Context(), Request{MB: 100, WaitSeconds: 1, CPU: true, Cores: 3}, "10.80.0.7"); !ans.Granted {
		t.Fatalf("%+v", ans)
	}

	// it holds all 4 cores, not 6
	if ans := b.ask(t.Context(), Request{MB: 100, WaitSeconds: 0.5, CPU: true, Cores: 6}, "10.80.0.8"); !ans.Granted || ans.HeldCores != 7 {
		t.Fatalf("more than the worker has: %+v", ans)
	}

	// an ask of no cores waits for the pressure alone, though the cores are overbooked
	if ans := b.ask(t.Context(), Request{MB: 100, WaitSeconds: 0.5, CPU: true}, "10.80.0.9"); !ans.Granted {
		t.Fatalf("no cores: %+v", ans)
	}
}

func TestCPUPressureHoldsBackAsksThatWaitForCPUAlone(t *testing.T) {
	b, psi := cpuBroker(t, 0, 40)
	psi.Store(55)

	if ans := b.ask(t.Context(), Request{MB: 100, WaitSeconds: 0.05, CPU: true}, "10.80.0.7"); ans.Granted || !strings.Contains(ans.Why, "CPU pressure 55.0%") {
		t.Fatalf("under CPU pressure: %+v", ans)
	}

	if ans := b.ask(t.Context(), Request{MB: 100, WaitSeconds: 1}, "10.80.0.8"); !ans.Granted || strings.Contains(ans.Why, "cores") {
		t.Fatalf("an ask that doesn't wait for CPU: %+v", ans)
	}

	// an unreadable pressure holds nothing back
	psi.Store(-1)

	if ans := b.ask(t.Context(), Request{MB: 100, WaitSeconds: 1, CPU: true}, "10.80.0.7"); !ans.Granted {
		t.Fatalf("an unreadable pressure: %+v", ans)
	}
}

func TestAReleaseDropsItsSourcesCoresAndKeepsItsMemory(t *testing.T) {
	b, _ := cpuBroker(t, 8, 0)

	for _, from := range []string{"10.80.0.7", "10.80.0.8"} {
		if ans := b.ask(t.Context(), Request{MB: 1000, WaitSeconds: 1, Who: from, CPU: true, Cores: 2, LeaseSeconds: 60}, from); !ans.Granted {
			t.Fatalf("%s: %+v", from, ans)
		}
	}

	if ans := b.drop(Request{Release: true, Who: "any name"}, "10.80.0.7"); !ans.Granted || ans.HeldCores != 2 || ans.FreeCores != 6 {
		t.Fatalf("release: %+v", ans)
	}

	// the worker's host itself is no source: its release names its grant
	if ans := b.ask(t.Context(), Request{MB: 1000, WaitSeconds: 1, Who: "host batch", CPU: true, Cores: 3, LeaseSeconds: 60}, ""); !ans.Granted || ans.HeldCores != 5 {
		t.Fatalf("host: %+v", ans)
	}

	if ans := b.drop(Request{Release: true, Who: "another"}, ""); ans.HeldCores != 5 {
		t.Fatalf("a release of another name: %+v", ans)
	}

	if ans := b.drop(Request{Release: true, Who: "host batch"}, ""); ans.HeldCores != 2 {
		t.Fatalf("the host batch's release: %+v", ans)
	}

	b.mu.Lock()
	mb, cores := b.held(time.Now())
	b.mu.Unlock()

	if mb != 3000 || cores != 2 {
		t.Fatalf("held %d MB, %v cores: the released grants' memory still ramps", mb, cores)
	}
}

func TestAReleaseOverTheNetworkNeverWaits(t *testing.T) {
	f := &fake{}
	f.free.Store(100)
	addr := serve(t, f, time.Minute)

	// the memory covers no ask now, and a release still answers at once
	start := time.Now()
	if err := Release(t.Context(), addr, "e2e batch 1"); err != nil || time.Since(start) > time.Second {
		t.Fatalf("%v after %s", err, time.Since(start))
	}

	if ans, err := Ask(t.Context(), addr, Request{MB: 1, WaitSeconds: 1, Cores: -1}); err != nil || ans.Granted {
		t.Fatalf("negative cores: %+v %v", ans, err)
	}
}

// A batch that waited before its setup never releases its cores: they end once its task is gone on two
// probes in a row, while a task that answers keeps them.
func TestAGoneTasksCoresEndOnTheSecondProbeThatMissesIt(t *testing.T) {
	b, _ := cpuBroker(t, 8, 0)

	var gone sync.Map

	b.Gone = func(_ context.Context, from string) bool {
		_, ok := gone.Load(from)

		return ok
	}

	for _, from := range []string{"10.80.0.7", "10.80.0.8"} {
		if ans := b.ask(t.Context(), Request{MB: 1000, WaitSeconds: 1, Who: from, CPU: true, Cores: 3, LeaseSeconds: 600}, from); !ans.Granted {
			t.Fatalf("%s: %+v", from, ans)
		}
	}

	cores := func() float64 {
		b.mu.Lock()
		defer b.mu.Unlock()

		_, c := b.held(time.Now())

		return c
	}

	gone.Store("10.80.0.7", true)
	b.probe(t.Context())

	if c := cores(); c != 6 {
		t.Fatalf("after one probe missing a task: %v cores, want 6", c)
	}

	// a task that answers again starts over
	gone.Delete("10.80.0.7")
	b.probe(t.Context())
	gone.Store("10.80.0.7", true)
	b.probe(t.Context())

	if c := cores(); c != 6 {
		t.Fatalf("after a probe between that found it: %v cores, want 6", c)
	}

	b.probe(t.Context())

	if c := cores(); c != 3 {
		t.Fatalf("after two probes in a row missing it: %v cores, want 3", c)
	}

	b.mu.Lock()
	mb, _ := b.held(time.Now())
	b.mu.Unlock()

	if mb != 2000 {
		t.Fatalf("held %d MB: the gone task's memory still ramps", mb)
	}
}

func TestTasksGoneAfterTheirMemoryRampedEndTogether(t *testing.T) {
	b, _ := cpuBroker(t, 8, 0)
	b.Gone = func(context.Context, string) bool { return true }

	for _, from := range []string{"10.80.0.7", "10.80.0.8", "10.80.0.9"} {
		if ans := b.ask(t.Context(), Request{MB: 1000, WaitSeconds: 1, Who: from, CPU: true, Cores: 2, LeaseSeconds: 600}, from); !ans.Granted {
			t.Fatalf("%s: %+v", from, ans)
		}
	}

	// their memory no longer ramps, so a grant whose cores end leaves the broker
	b.mu.Lock()
	for i := range b.granted {
		b.granted[i].until = time.Now().Add(-time.Minute)
	}
	b.mu.Unlock()

	b.probe(t.Context())
	b.probe(t.Context())

	b.mu.Lock()
	_, cores := b.held(time.Now())
	left := len(b.granted)
	b.mu.Unlock()

	if cores != 0 || left != 0 {
		t.Fatalf("after two probes missing all three tasks: %v cores in %d grants, want none", cores, left)
	}
}

func TestATaskIsGoneOnlyWhenNoRouteLeadsToIt(t *testing.T) {
	// nothing listens on port 1 here: the host refuses at once
	if TaskGone(t.Context(), "127.0.0.1") {
		t.Error("a host that refuses reads as gone")
	}

	for _, tc := range []struct {
		err  error
		gone bool
	}{
		{nil, false},
		{&net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}, false},
		{&net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.EHOSTUNREACH)}, true},
		{&net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ENETUNREACH)}, true},
		// a firewall that drops the refusal leaves the probe to time out: no proof the task is gone
		{context.DeadlineExceeded, false},
	} {
		if got := goneBy(tc.err); got != tc.gone {
			t.Errorf("%v: gone %v, want %v", tc.err, got, tc.gone)
		}
	}
}

// Asks for cores that fit at once still start one after the other, the settle time apart: the pressure
// each reads has to show the batch granted before it.
func TestAsksForCoresAreGrantedTheSettleTimeApart(t *testing.T) {
	b, _ := cpuBroker(t, 16, 0)
	b.mu.Lock()
	b.CPUSettle = 300 * time.Millisecond
	b.mu.Unlock()

	start := time.Now()
	at := make(chan time.Duration, 3)

	for _, from := range []string{"10.80.0.7", "10.80.0.8", "10.80.0.9"} {
		go func() {
			if ans := b.ask(t.Context(), Request{MB: 100, WaitSeconds: 10, Who: from, CPU: true, Cores: 2, LeaseSeconds: 60}, from); ans.Granted {
				at <- time.Since(start)
			}
		}()
	}

	var got []time.Duration
	for range 3 {
		got = append(got, <-at)
	}

	slices.Sort(got)

	if got[0] > 200*time.Millisecond || got[1] < 300*time.Millisecond || got[2] < 600*time.Millisecond {
		t.Fatalf("granted after %v: want the first at once and each next 300ms on", got)
	}

	// an ask that waits for the pressure alone isn't held back by the settle time
	if ans := b.ask(t.Context(), Request{MB: 100, WaitSeconds: 1, Who: "step", CPU: true}, "10.80.0.10"); !ans.Granted {
		t.Fatalf("a step's ask: %+v", ans)
	}
}

// A step of the pipeline's own starts anyway once its wait ends: the broker grants it then, its memory and
// cores counted and leased, so the asks after it see what it holds. A batch's ask is refused as before, and
// a step gone before its wait ended takes nothing.
func TestAStepsAskIsGrantedAnywayWhenItsWaitEnds(t *testing.T) {
	b, psi := cpuBroker(t, 4, 40)
	psi.Store(70)

	step := Request{MB: 1000, WaitSeconds: 0.05, Who: "plan pr", CPU: true, Cores: 3, LeaseSeconds: 60, Step: true, Anyway: true}

	ans := b.ask(t.Context(), step, "10.80.0.7")
	if !ans.Granted || !ans.Anyway || ans.HeldCores != 3 || ans.HeldMB != 1000 || !strings.Contains(ans.Why, "CPU pressure 70.0%, for 3.0 cores asked") {
		t.Fatalf("a step under CPU pressure: %+v", ans)
	}

	// a batch's ask is refused when its wait ends
	batch := Request{MB: 1000, WaitSeconds: 0.05, Who: "e2e batch 1", CPU: true, Cores: 2, LeaseSeconds: 60}
	if ans := b.ask(t.Context(), batch, "10.80.0.8"); ans.Granted || ans.Anyway {
		t.Fatalf("a batch under CPU pressure: %+v", ans)
	}

	// the pressure gone, the step's cores still count: 3 of 4 held leave no room for 2
	psi.Store(0)

	if ans := b.ask(t.Context(), batch, "10.80.0.8"); ans.Granted || !strings.Contains(ans.Why, "3.0 of 4.0 cores granted lately") {
		t.Fatalf("a batch beside the step's cores: %+v", ans)
	}

	// released, they count no longer
	b.drop(Request{Release: true, Who: "plan pr"}, "10.80.0.7")

	if ans := b.ask(t.Context(), batch, "10.80.0.8"); !ans.Granted || ans.Anyway {
		t.Fatalf("a batch once the step released its cores: %+v", ans)
	}

	// a step whose task went before its wait ended is granted nothing
	psi.Store(70)

	gone, cancel := context.WithCancel(t.Context())
	cancel()

	if ans := b.ask(gone, Request{MB: 1000, WaitSeconds: 5, Who: "report suite pr e2e", CPU: true, Cores: 1, Step: true, Anyway: true}, "10.80.0.9"); ans.Granted {
		t.Fatalf("a step gone: %+v", ans)
	}

	b.mu.Lock()
	_, cores := b.held(time.Now())
	b.mu.Unlock()

	if cores != 2 {
		t.Fatalf("%v cores held, want the batch's 2 alone", cores)
	}
}

// The first in line holds the batches behind it back, but not a step's ask the worker has room for: a step
// waits a short while and the batches it serves wait on it.
func TestAStepGoesAheadOfTheFirstInLine(t *testing.T) {
	f := &fake{}
	f.free.Store(5000)

	b := &Broker{Read: f.read, Ramp: time.Minute, Every: 10 * time.Millisecond, FirstFor: time.Minute}

	running(t, b)

	go func() {
		_ = b.ask(t.Context(), Request{MB: 15000, WaitSeconds: 5, Who: "most of it"}, "10.80.0.7")
	}()

	time.Sleep(30 * time.Millisecond)

	if ans := b.ask(t.Context(), Request{MB: 1000, WaitSeconds: 0.1, Who: "e2e batch 2"}, "10.80.0.8"); ans.Granted {
		t.Fatalf("a batch behind the first in line: %+v", ans)
	}

	start := time.Now()

	if ans := b.ask(t.Context(), Request{MB: 1000, WaitSeconds: 5, Who: "report batch-end pr e2e", Step: true}, "10.80.0.9"); !ans.Granted || time.Since(start) > time.Second {
		t.Fatalf("a step behind the first in line: %+v after %s", ans, time.Since(start))
	}

	// a step the worker has no room for waits as any ask
	if ans := b.ask(t.Context(), Request{MB: 6000, WaitSeconds: 0.1, Who: "plan pr", Step: true}, "10.80.0.10"); ans.Granted {
		t.Fatalf("a step without room: %+v", ans)
	}
}

// A spare ask waits while any other ask waits, and holds none of them back: the room that frees goes to
// the others first, then to it.
func TestASpareAskTakesOnlyRoomNoOtherWaitsFor(t *testing.T) {
	f := &fake{}
	f.free.Store(500)

	b := &Broker{Read: f.read, Ramp: 10 * time.Millisecond, Every: 10 * time.Millisecond, FirstFor: time.Minute}

	running(t, b)

	spare := make(chan Answer, 1)

	go func() {
		spare <- b.ask(t.Context(), Request{MB: 1000, WaitSeconds: 5, Who: "everything e2e batch 1", Spare: true}, "10.80.0.7")
	}()

	time.Sleep(30 * time.Millisecond)

	other := make(chan Answer, 1)

	go func() {
		other <- b.ask(t.Context(), Request{MB: 1000, WaitSeconds: 5, Who: "pr e2e batch 1"}, "10.80.0.8")
	}()

	time.Sleep(30 * time.Millisecond)

	// room for one: the other ask, though it came second
	f.free.Store(1500)

	select {
	case ans := <-other:
		if !ans.Granted {
			t.Fatalf("the other ask: %+v", ans)
		}
	case ans := <-spare:
		t.Fatalf("the spare ask went first: %+v", ans)
	case <-time.After(3 * time.Second):
		t.Fatal("nothing granted")
	}

	// the other granted, its memory ramped out of the reading: the spare ask takes what is left
	f.free.Store(1000)

	select {
	case ans := <-spare:
		if !ans.Granted {
			t.Fatalf("the spare ask once no other waits: %+v", ans)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the spare ask never granted")
	}
}

// A step's grant of cores starts no settle time: its few cores for a short while leave the pressure the
// next batch reads as it was.
func TestAStepsCoresStartNoSettleTime(t *testing.T) {
	b, _ := cpuBroker(t, 16, 0)
	b.mu.Lock()
	b.CPUSettle = time.Minute
	b.mu.Unlock()

	if ans := b.ask(t.Context(), Request{MB: 100, WaitSeconds: 1, Who: "tree pr e2e", CPU: true, Cores: 0.5, LeaseSeconds: 60, Step: true}, "10.80.0.7"); !ans.Granted {
		t.Fatalf("the step: %+v", ans)
	}

	if ans := b.ask(t.Context(), Request{MB: 100, WaitSeconds: 1, Who: "e2e batch 1", CPU: true, Cores: 2, LeaseSeconds: 60}, "10.80.0.8"); !ans.Granted {
		t.Fatalf("a batch after the step: %+v", ans)
	}

	// a batch's grant does start one, for steps as for batches
	if ans := b.ask(t.Context(), Request{MB: 100, WaitSeconds: 0.1, Who: "report batch-end pr e2e", CPU: true, Cores: 0.5, Step: true}, "10.80.0.9"); ans.Granted {
		t.Fatalf("a step within the batch's settle time: %+v", ans)
	}
}

// An ask for more cores than the broker counts starts at once and holds them all, no more: the asks
// after it wait for its release, not for cores no worker has.
func TestAnAskForMoreThanAllTheCoresHoldsThemAll(t *testing.T) {
	b, _ := cpuBroker(t, 8, 0)

	if ans := b.ask(t.Context(), Request{MB: 100, WaitSeconds: 1, Who: "big", CPU: true, Cores: 60, LeaseSeconds: 60}, "10.80.0.7"); !ans.Granted || ans.HeldCores != 8 {
		t.Fatalf("big: %+v", ans)
	}

	b.mu.Lock()
	_, cores := b.held(time.Now())
	b.mu.Unlock()

	if cores != 8 {
		t.Fatalf("held %v cores, want 8", cores)
	}
}

// A broker that restarts while an ask waits forgets it: the asker asks again within its wait, and only a
// broker that keeps going away until the wait ends leaves it to its own reading.
func TestAnAskTheBrokerDroppedIsAskedAgain(t *testing.T) {
	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = l.Close() }) //nolint:errcheck // the test's own listener

	// the broker answers from its answerFrom'th ask on, and drops those before
	var asks, answerFrom atomic.Int64

	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}

			n := asks.Add(1)

			_, _ = bufio.NewReader(c).ReadBytes('\n') //nolint:errcheck // the ask's content doesn't matter
			if n >= answerFrom.Load() {
				_, _ = c.Write([]byte(`{"granted":true}` + "\n")) //nolint:errcheck // the asker reads it
			}

			_ = c.Close() //nolint:errcheck // a dropped ask is the point
		}
	}()

	answerFrom.Store(100)

	if _, err := AskAgain(t.Context(), l.Addr().String(), Request{MB: 1, WaitSeconds: 4}); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("a broker that drops every ask within the wait: %v, want ErrUnreachable", err)
	}

	if n := asks.Swap(0); n != 2 {
		t.Fatalf("asked %d times within a 4s wait, want 2", n)
	}

	answerFrom.Store(2)

	ans, err := AskAgain(t.Context(), l.Addr().String(), Request{MB: 1, WaitSeconds: 30})
	if err != nil || !ans.Granted {
		t.Fatalf("a broker back after dropping the first ask: %+v %v", ans, err)
	}

	if n := asks.Load(); n != 2 {
		t.Fatalf("asked %d times, want 2", n)
	}
}

// A broker that restarts keeps its grants: the batches it granted run on, and their memory and cores still
// count against the next ask; a released grant's cores stay released.
// A broker that ends drops the asks still waiting instead of refusing them, so each asks the broker that
// starts after it, though it is not back at once and the ask had waited longer than redialFor.
func TestAnAskWaitingWhileTheBrokerEndsAsksTheNextOne(t *testing.T) {
	redial, again := redialFor, askAgainAfter
	redialFor, askAgainAfter = 300*time.Millisecond, 50*time.Millisecond

	t.Cleanup(func() { redialFor, askAgainAfter = redial, again })

	l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	addr := l.Addr().String()
	f := &fake{}
	ctx, cancel := context.WithCancel(context.Background())

	ended := make(chan struct{})

	go func() {
		defer close(ended)

		_ = (&Broker{Read: f.read, Ramp: time.Minute, Every: 10 * time.Millisecond}).Serve(ctx, l) //nolint:errcheck // ends with cancel
	}()

	got := make(chan Answer, 1)

	go func() {
		ans, err := AskAgain(t.Context(), addr, Request{MB: 1000, WaitSeconds: 20, Who: "waiting"})
		if err != nil {
			t.Errorf("the ask across the restart: %v", err)
		}

		got <- ans
	}()

	time.Sleep(500 * time.Millisecond)
	cancel()
	<-ended

	// the next broker starts a while later: the ask's dials meanwhile are refused
	time.Sleep(150 * time.Millisecond)
	f.free.Store(5000)

	next, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatal(err)
	}

	serving, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)

	go func() {
		_ = (&Broker{Read: f.read, Ramp: time.Minute, Every: 10 * time.Millisecond}).Serve(serving, next) //nolint:errcheck // ends with the test
	}()

	if ans := <-got; !ans.Granted {
		t.Fatalf("an ask waiting as its broker ended: %+v", ans)
	}
}

func TestARestartedBrokerKeepsItsGrants(t *testing.T) {
	state := filepath.Join(t.TempDir(), "grants.json")

	start := func() (string, context.CancelFunc) {
		f := &fake{}
		f.free.Store(8000)

		l, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}

		b := &Broker{Read: f.read, Ramp: time.Minute, Every: 10 * time.Millisecond, CPUs: 8, State: state}

		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)

		done := make(chan struct{})

		go func() {
			defer close(done)

			_ = b.Serve(ctx, l) //nolint:errcheck // ends with cancel
		}()

		return l.Addr().String(), func() { cancel(); <-done }
	}

	addr, stop := start()

	for _, who := range []string{"a", "b"} {
		if ans, err := Ask(t.Context(), addr, Request{MB: 3000, WaitSeconds: 1, Who: who, CPU: true, Cores: 3, LeaseSeconds: 600}); err != nil || !ans.Granted {
			t.Fatalf("%s: %+v %v", who, ans, err)
		}
	}

	if err := Release(t.Context(), addr, "b"); err != nil {
		t.Fatal(err)
	}

	stop()

	addr, stop = start()
	defer stop()

	// a's 3 cores still count and b's don't: 5 more fit, 6 don't
	if ans, err := Ask(t.Context(), addr, Request{MB: 1, WaitSeconds: 0.3, Who: "c", CPU: true, Cores: 6, LeaseSeconds: 600}); err != nil || ans.Granted {
		t.Fatalf("6 cores beside the kept grant's 3 of 8: %+v %v", ans, err)
	}

	ans, err := Ask(t.Context(), addr, Request{MB: 1, WaitSeconds: 1, Who: "d", CPU: true, Cores: 5, LeaseSeconds: 600})
	if err != nil || !ans.Granted || ans.HeldMB != 6001 {
		t.Fatalf("5 cores beside the kept grant's 3 of 8, both grants' memory still ramping: %+v %v", ans, err)
	}
}

func TestIOPressureHoldsBackAsksThatWaitForIO(t *testing.T) {
	f := &fake{}
	f.free.Store(8000)

	var psi atomic.Int64

	psi.Store(55)

	var log strings.Builder

	var mu sync.Mutex

	b := &Broker{Read: f.read, Ramp: time.Minute, Every: 10 * time.Millisecond, IOHold: 40, ReadIO: func() float64 { return float64(psi.Load()) },
		Name: "sw-ci-worker-4", Log: lockedWriter{&mu, &log}}

	running(t, b)

	if ans := b.ask(t.Context(), Request{MB: 100, WaitSeconds: 0.05, Who: "held", IO: true}, "10.80.0.7"); ans.Granted || !strings.Contains(ans.Why, "I/O pressure 55.0%") {
		t.Fatalf("under I/O pressure: %+v", ans)
	}

	if ans := b.ask(t.Context(), Request{MB: 100, WaitSeconds: 1, Who: "free"}, "10.80.0.8"); !ans.Granted {
		t.Fatalf("an ask that doesn't wait for I/O: %+v", ans)
	}

	psi.Store(-1)

	if ans := b.ask(t.Context(), Request{MB: 100, WaitSeconds: 1, Who: "unread", IO: true}, "10.80.0.7"); !ans.Granted {
		t.Fatalf("an unreadable pressure: %+v", ans)
	}

	mu.Lock()
	defer mu.Unlock()

	for line := range strings.SplitSeq(strings.TrimSpace(log.String()), "\n") {
		if !strings.Contains(line, " sw-ci-worker-4: ") {
			t.Errorf("a line without the worker's name: %q", line)
		}
	}

	if !strings.Contains(log.String(), `refused "held"`) || !strings.Contains(log.String(), `granted "free"`) {
		t.Errorf("%s", log.String())
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	return l.w.Write(p) //nolint:wrapcheck // a test's log
}

// Cores the machine keeps busy outside its tasks, another runner's steps say, hold cores as grants do:
// on 16 cores counted as 24, with one batch's 2 held, 14.5 busy outside (half a core of it the machine's
// own) leave no room for 4, and 2 busy outside do.
func TestCoresBusyOutsideTheTasksHoldAnAskBack(t *testing.T) {
	var outside atomic.Int64

	b, _ := cpuBroker(t, 24, 0)

	b.mu.Lock()
	b.Machine, b.ReadOutside = 16, func(time.Time) float64 { return float64(outside.Load()) / 10 }
	b.mu.Unlock()

	if ans := b.ask(t.Context(), Request{MB: 1000, WaitSeconds: 0.1, Who: "e2e batch 0", CPU: true, Cores: 2, LeaseSeconds: 60}, "10.80.0.6"); !ans.Granted {
		t.Fatalf("the first batch: %+v", ans)
	}

	outside.Store(145)

	batch := Request{MB: 1000, WaitSeconds: 0.1, Who: "e2e batch 1", CPU: true, Cores: 4, LeaseSeconds: 60}
	if ans := b.ask(t.Context(), batch, "10.80.0.7"); ans.Granted || !strings.Contains(ans.Why, "2.0 of 24.0 cores granted lately and 21.0 busy outside the tasks") {
		t.Fatalf("beside 14 cores busy outside: %+v", ans)
	}

	outside.Store(20)

	if ans := b.ask(t.Context(), batch, "10.80.0.7"); !ans.Granted || ans.HeldCores != 6 || ans.FreeCores != 19.75 {
		t.Fatalf("beside 2 cores busy outside: %+v", ans)
	}
}

// A load outside the tasks that never ends doesn't hold the first in line back for good: while no grant
// holds cores, an ask is granted whatever is busy outside.
func TestAnAskStartsBesideAnyLoadOutsideWhileNoGrantHoldsCores(t *testing.T) {
	b, _ := cpuBroker(t, 24, 0)

	b.mu.Lock()
	b.Machine, b.ReadOutside = 16, func(time.Time) float64 { return 16 }
	b.mu.Unlock()

	batch := Request{MB: 1000, WaitSeconds: 0.5, Who: "e2e batch 1", CPU: true, Cores: 4, LeaseSeconds: 60}
	if ans := b.ask(t.Context(), batch, "10.80.0.7"); !ans.Granted {
		t.Fatalf("the only ask, beside a full machine outside the tasks: %+v", ans)
	}

	batch.Who, batch.WaitSeconds = "e2e batch 2", 0.1
	if ans := b.ask(t.Context(), batch, "10.80.0.8"); ans.Granted {
		t.Fatalf("a second ask beside the first's cores and the load outside: %+v", ans)
	}
}

// A worker busy with granted work alone, at the most its grants may hold, grants the next ask as soon as
// a batch ends: the batches' own use is in their tasks, so the machine's busy cores count once, as the
// grants they hold, and never again as cores used outside the tasks.
func TestAWorkerFullOfGrantedWorkGrantsTheNextAskOnceABatchEnds(t *testing.T) {
	root := t.TempDir()
	o := &memory.Outside{Cgroupfs: filepath.Join(root, "sys", "fs", "cgroup"), Tasks: "/worker/tasks"}

	var (
		mu    sync.Mutex
		used  float64
		start = time.Now()
	)

	// every core of the machine busy in the tasks' own groups, as six batches that fill it use them
	busy := func(now time.Time) float64 {
		mu.Lock()
		defer mu.Unlock()

		used = now.Sub(start).Seconds() * 16

		files := map[string]string{"sys/fs/cgroup/cpu.stat": fmt.Sprintf("usage_usec %d\n", int64(used*1e6))}
		for i := range 6 {
			files[fmt.Sprintf("sys/fs/cgroup/worker/tasks/batch-%d/cpu.stat", i)] = fmt.Sprintf("usage_usec %d\n", int64(used/6*1e6))
		}

		for p, body := range files {
			p = filepath.Join(root, filepath.FromSlash(p))
			if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
				t.Error(err)
			}

			if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
				t.Error(err)
			}
		}

		return o.Cores(now)
	}

	b, _ := cpuBroker(t, 24, 0)

	b.mu.Lock()
	b.Machine, b.ReadOutside = 16, busy
	b.mu.Unlock()

	for i := range 6 {
		batch := Request{MB: 100, WaitSeconds: 1, Who: fmt.Sprintf("e2e batch %d", i), CPU: true, Cores: 4, LeaseSeconds: 60}
		if ans := b.ask(t.Context(), batch, fmt.Sprintf("10.80.0.%d", 10+i)); !ans.Granted {
			t.Fatalf("batch %d: %+v", i, ans)
		}
	}

	time.Sleep(50 * time.Millisecond)

	next := Request{MB: 100, WaitSeconds: 0.1, Who: "e2e batch 6", CPU: true, Cores: 4, LeaseSeconds: 60}
	if ans := b.ask(t.Context(), next, "10.80.0.16"); ans.Granted || !strings.Contains(ans.Why, "24.0 of 24.0 cores granted lately, CPU") {
		t.Fatalf("a seventh batch beside six that fill the worker: %+v", ans)
	}

	b.drop(Request{Release: true, Who: "e2e batch 0"}, "10.80.0.10")

	next.WaitSeconds = 0.5

	if ans := b.ask(t.Context(), next, "10.80.0.16"); !ans.Granted || ans.HeldCores != 24 {
		t.Fatalf("the seventh once a batch ended: %+v", ans)
	}
}

// Steps granted anyway can hold more cores than the worker's: while they do, no batch's ask is granted,
// and one is once enough of them have ended to leave room for it.
func TestStepsGrantedAnywayOverTheWorkersCoresHoldTheBatchesBack(t *testing.T) {
	b, psi := cpuBroker(t, 4, 40)
	psi.Store(70)

	for i, who := range []string{"plan pr", "plan train"} {
		step := Request{MB: 100, WaitSeconds: 0.05, Who: who, CPU: true, Cores: 3, LeaseSeconds: 60, Step: true, Anyway: true}
		if ans := b.ask(t.Context(), step, fmt.Sprintf("10.80.0.%d", 7+i)); !ans.Granted || !ans.Anyway {
			t.Fatalf("%s: %+v", who, ans)
		}
	}

	psi.Store(0)

	batch := Request{MB: 100, WaitSeconds: 0.1, Who: "e2e batch 1", CPU: true, Cores: 1, LeaseSeconds: 60}
	if ans := b.ask(t.Context(), batch, "10.80.0.9"); ans.Granted || !strings.Contains(ans.Why, "6.0 of 4.0 cores granted lately") {
		t.Fatalf("a batch beside 6 of 4 cores held: %+v", ans)
	}

	// one step ended: 3 of 4 held leave room for 1
	b.drop(Request{Release: true, Who: "plan pr"}, "10.80.0.7")

	if ans := b.ask(t.Context(), batch, "10.80.0.9"); !ans.Granted || ans.HeldCores != 4 {
		t.Fatalf("a batch once a step ended: %+v", ans)
	}
}

type addrConn struct {
	net.Conn

	local, remote net.Addr
}

func (c addrConn) LocalAddr() net.Addr  { return c.local }
func (c addrConn) RemoteAddr() net.Addr { return c.remote }

// A rootless container runtime's steps reach a forwarded port from the host's own address: they are the
// host's asks, told apart by who, never one task whose first ask refuses every other.
func TestTheHostsOwnAddressIsNoTask(t *testing.T) {
	at := func(ip string) *net.TCPAddr { return &net.TCPAddr{IP: net.ParseIP(ip), Port: 7480} }

	for name, c := range map[string]struct {
		conn addrConn
		want string
	}{
		"loopback":                   {addrConn{local: at("127.0.0.1"), remote: at("127.0.0.1")}, ""},
		"the address it came in on":  {addrConn{local: at("10.80.0.1"), remote: at("10.80.0.1")}, ""},
		"a task's own address":       {addrConn{local: at("10.80.0.1"), remote: at("10.80.0.7")}, "10.80.0.7"},
		"a task's IPv6 address":      {addrConn{local: at("fd00::1"), remote: at("fd00::7")}, "fd00::7"},
		"the host's address on IPv6": {addrConn{local: at("fd00::1"), remote: at("fd00::1")}, ""},
	} {
		if got := source(c.conn); got != c.want {
			t.Errorf("%s: source %q, want %q", name, got, c.want)
		}
	}

	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}

	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() {
			if got := source(addrConn{local: at("10.255.255.254"), remote: &net.TCPAddr{IP: n.IP, Port: 40000}}); got != "" {
				t.Errorf("the interface address %s is a task: %q", n.IP, got)
			}
		}
	}

	// two asks from the host wait side by side, where one task's second would be refused at once
	f := &fake{}
	f.free.Store(9000)

	b := &Broker{Read: f.read, Ramp: time.Minute, Every: 10 * time.Millisecond}

	running(t, b)

	waiting := make(chan Answer, 1)

	go func() { waiting <- b.ask(t.Context(), Request{MB: 12000, WaitSeconds: 0.3, Who: "main go 0"}, "") }()

	time.Sleep(50 * time.Millisecond)

	if ans := b.ask(t.Context(), Request{MB: 1000, WaitSeconds: 1, Who: "main go 1"}, ""); ans.Why == busy {
		t.Fatalf("a second step's ask: %+v", ans)
	}

	<-waiting
}
