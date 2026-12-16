package main

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestStateReadRefusesWhatTheShellWritersNeverWrite pins read's contract: the
// shell writers create short regular files, so a symlink, a FIFO or an
// oversized file at a state name reads as absent, and the FIFO read returns
// at once instead of stalling the scrape.
func TestStateReadRefusesWhatTheShellWritersNeverWrite(t *testing.T) {
	dir := t.TempDir()
	s := wrapperState{dir: dir, proc: "/proc"}

	writeState(t, dir, driverRestartsFile, " 7 ")
	if v, info, ok := s.read(driverRestartsFile); !ok || v != "7" || info == nil {
		t.Fatalf("regular file: read = %q, %v, %v; want \"7\", info, true", v, info, ok)
	}

	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(target, []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, poweroffPathFile)); err != nil {
		t.Fatal(err)
	}
	if v, _, ok := s.read(poweroffPathFile); ok {
		t.Errorf("symlink: read = %q, true; want absent", v)
	}

	fifo := filepath.Join(dir, upsmonPIDFile)
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	done := make(chan bool, 1)
	go func() {
		_, _, ok := s.read(upsmonPIDFile)
		done <- ok
	}()
	select {
	case ok := <-done:
		if ok {
			t.Error("FIFO: read reports a value; want absent")
		}
	case <-time.After(5 * time.Second):
		// Open the write end so a read blocked in open returns and the
		// goroutine ends before the test does.
		if w, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = w.Close()
		}
		<-done
		t.Fatal("FIFO: read blocked")
	}

	// readyz reads any regular drain marker, an empty one included, as teardown.
	if err := os.WriteFile(filepath.Join(dir, drainFile), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if !s.draining() {
		t.Error("empty drain marker: draining() = false; want true")
	}

	writeState(t, dir, drainFile, strings.Repeat("x", maxStateBytes))
	if v, _, ok := s.read(drainFile); ok {
		t.Errorf("file over maxStateBytes: read = %q, true; want absent", v)
	}
	if err := os.WriteFile(filepath.Join(dir, drainFile), []byte(strings.Repeat("x", maxStateBytes)), 0o644); err != nil {
		t.Fatal(err)
	}
	if v, _, ok := s.read(drainFile); !ok || len(v) != maxStateBytes {
		t.Errorf("file of exactly maxStateBytes: read = %d bytes, %v; want %d, true", len(v), ok, maxStateBytes)
	}
}
