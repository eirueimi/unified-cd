package shim

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// TestWriteFileAtomicConcurrentWriters guards the supervisor-pid race: the
// launcher and the supervisor write the same file at once, and a reader must
// never observe an empty or partial file.
func TestWriteFileAtomicConcurrentWriters(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("renaming over a file that a reader has open fails on Windows; the shim only runs on linux")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "supervisor")
	const writers, rounds = 8, 200

	var stop atomic.Bool
	readerDone := make(chan error, 1)
	go func() {
		for !stop.Load() {
			if _, _, err := readIntFile(path); err != nil {
				readerDone <- err
				return
			}
		}
		readerDone <- nil
	}()

	var wg sync.WaitGroup
	for w := 1; w <= writers; w++ {
		wg.Add(1)
		go func(v int) {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				if err := writeFileAtomic(path, strconv.Itoa(v)); err != nil {
					t.Errorf("writeFileAtomic: %v", err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	stop.Store(true)
	if err := <-readerDone; err != nil {
		t.Fatalf("reader saw a torn file: %v", err)
	}

	n, ok, err := readIntFile(path)
	if err != nil || !ok || n < 1 || n > writers {
		t.Fatalf("final value = %d ok=%v err=%v, want one of 1..%d", n, ok, err, writers)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Errorf("leftover temp file %q", e.Name())
		}
	}
}

func TestReadIntFileEmptyIsNotYetWritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pid")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if n, ok, err := readIntFile(path); err != nil || ok {
		t.Fatalf("empty file: n=%d ok=%v err=%v, want ok=false err=nil", n, ok, err)
	}
}
