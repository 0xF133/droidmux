package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"droidmux/internal/backoff"
)

// TestSupervisorHelperProcess is not a real test: it is re-executed as the
// child process by TestSuperviseRestartsChild when GO_WANT_SUPERVISOR_HELPER=1.
// Each run appends a line to SUPERVISOR_COUNTER; on the third run it exits
// with exitLockBusy so the supervisor stops.
func TestSupervisorHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_SUPERVISOR_HELPER") == "" {
		return
	}
	path := os.Getenv("SUPERVISOR_COUNTER")
	data, _ := os.ReadFile(path)
	lines := strings.Count(string(data), "\n")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err == nil {
		_, _ = f.WriteString("run\n")
		_ = f.Close()
	}
	if lines >= 2 {
		os.Exit(exitLockBusy)
	}
	os.Exit(1)
}

func TestSuperviseRestartsChild(t *testing.T) {
	dir := t.TempDir()
	counter := filepath.Join(dir, "counter")
	t.Setenv("GO_WANT_SUPERVISOR_HELPER", "1")
	t.Setenv("SUPERVISOR_COUNTER", counter)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := backoff.New(5*time.Millisecond, 20*time.Millisecond, 5)
	code := supervise(ctx, os.Args[0], []string{"-test.run=^TestSupervisorHelperProcess$"}, log, b)
	if code != 0 {
		t.Fatalf("supervise exit code = %d, want 0", code)
	}
	data, err := os.ReadFile(counter)
	if err != nil {
		t.Fatalf("read counter: %v", err)
	}
	if got := strings.Count(string(data), "\n"); got < 3 {
		t.Fatalf("child ran %d times, want >= 3", got)
	}
}

func TestStripSuperviseFlags(t *testing.T) {
	got := stripSuperviseFlags([]string{"-url", "ws://x", "-supervise", "-heartbeat", "1s"})
	if len(got) != 4 || got[0] != "-url" || got[2] != "-heartbeat" {
		t.Fatalf("stripSuperviseFlags = %v", got)
	}
	if got := stripSuperviseFlags([]string{"-supervise=true", "--supervise", "true", "x"}); len(got) != 1 || got[0] != "x" {
		t.Fatalf("stripSuperviseFlags bool forms = %v", got)
	}
}

func TestAcquireLockSingleInstance(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.lock")
	lock, err := acquireLock(path)
	if err != nil {
		t.Fatalf("first acquireLock: %v", err)
	}
	defer releaseLock(lock)
	if _, err := acquireLock(path); err == nil {
		t.Fatal("second acquireLock succeeded while lock held")
	} else if !os.IsExist(err) && err != errLockBusy {
		t.Fatalf("second acquireLock error = %v, want errLockBusy", err)
	}
	releaseLock(lock)
	lock2, err := acquireLock(path)
	if err != nil {
		t.Fatalf("acquireLock after release: %v", err)
	}
	releaseLock(lock2)
}
