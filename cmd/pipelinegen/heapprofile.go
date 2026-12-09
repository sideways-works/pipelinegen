package main

import (
	"fmt"
	"io"
	"os"
	"runtime/pprof"
	"time"
)

// envHeapProfile names a file the command keeps a heap profile of itself in. It is written again every
// heapEvery, so a command the kernel kills for its memory, which writes nothing at exit, still leaves
// one from shortly before.
const envHeapProfile = "PIPELINEGEN_HEAP_PROFILE"

const heapEvery = 2 * time.Second

func heapProfile(path string, every time.Duration, log io.Writer) func() {
	if path == "" {
		return func() {}
	}

	done, ended := make(chan struct{}), make(chan struct{})

	go func() {
		defer close(ended)

		t := time.NewTicker(every)
		defer t.Stop()

		failed := false
		write := func() {
			// only the first failure is told: the next ones would repeat it every tick
			if err := writeHeap(path); err != nil && !failed {
				failed = true

				if _, err := fmt.Fprintf(log, "pipelinegen: no heap profile: %v\n", err); err != nil {
					return
				}
			}
		}

		write()

		for {
			select {
			case <-done:
				write()

				return
			case <-t.C:
				write()
			}
		}
	}()

	return func() {
		close(done)
		<-ended
	}
}

// writeHeap replaces the profile whole, so a kill in the middle of a write leaves the one before.
func writeHeap(path string) error {
	tmp := path + ".tmp"

	f, err := os.Create(tmp) //nolint:gosec // the path the person running it named
	if err != nil {
		return fmt.Errorf("heap profile: %w", err)
	}

	if err := pprof.Lookup("heap").WriteTo(f, 0); err != nil {
		_ = f.Close() //nolint:errcheck // the write failed already

		return fmt.Errorf("heap profile: %w", err)
	}

	if err := f.Close(); err != nil {
		return fmt.Errorf("heap profile: %w", err)
	}

	if err := os.Rename(tmp, path); err != nil { //nolint:gosec // the path the person running it named
		return fmt.Errorf("heap profile: %w", err)
	}

	return nil
}
