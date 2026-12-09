package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The profile is on disk while the command still runs, so a kill leaves one, and again at the end.
func TestTheHeapProfileIsWrittenWhileTheCommandRuns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "heap.pprof")

	var said bytes.Buffer

	stop := heapProfile(path, 10*time.Millisecond, &said)

	deadline := time.Now().Add(10 * time.Second)
	for !gzipped(path) {
		if time.Now().After(deadline) {
			stop()
			t.Fatalf("no profile while running; said %q", said.String())
		}

		time.Sleep(10 * time.Millisecond)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	stop()

	if !gzipped(path) {
		t.Errorf("no profile at the end")
	}

	if said.Len() > 0 {
		t.Errorf("said %q", said.String())
	}
}

func TestAHeapProfileThatCantBeWrittenIsToldOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "heap.pprof")

	var said bytes.Buffer

	stop := heapProfile(path, time.Millisecond, &said)
	time.Sleep(50 * time.Millisecond)
	stop()

	if n := strings.Count(said.String(), "no heap profile"); n != 1 {
		t.Errorf("told %d times: %q", n, said.String())
	}
}

func TestNoHeapProfileWithoutAPath(_ *testing.T) {
	heapProfile("", time.Millisecond, nil)()
}

// gzipped tells a whole profile: pprof writes it gzip-compressed.
func gzipped(path string) bool {
	b, err := os.ReadFile(path)

	return err == nil && len(b) > 2 && b[0] == 0x1f && b[1] == 0x8b
}
