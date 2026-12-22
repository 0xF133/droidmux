package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"time"

	"droidmux/internal/backoff"
)

// exitLockBusy is returned by a child when another agent instance holds the
// instance lock; the supervisor then stops instead of restarting forever.
const exitLockBusy = 3

// supervisorStableRun resets backoff after a child stayed up long enough.
const supervisorStableRun = 60 * time.Second

// sleepCtx waits for d or until ctx is cancelled.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// supervise runs path/args as a child process and restarts it with
// exponential backoff whenever it exits unexpectedly. On ctx cancellation the
// child receives SIGTERM (then SIGKILL after a grace period) and supervise
// returns the child's exit code (0 if it stopped cleanly).
func supervise(ctx context.Context, path string, args []string, log *slog.Logger, b *backoff.Backoff) int {
	if b == nil {
		b = backoff.New(time.Second, 30*time.Second, 5)
	}
	degraded := false
	for {
		if ctx.Err() != nil {
			return 0
		}
		cmd := exec.Command(path, args...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		cmd.Env = append(os.Environ(), "DROIDMUX_SUPERVISED=1")
		startedAt := time.Now()
		if err := cmd.Start(); err != nil {
			log.Error("supervisor start failed", "err", err)
			if !sleepCtx(ctx, b.Next()) {
				return 0
			}
			continue
		}
		waitCh := make(chan error, 1)
		go func() { waitCh <- cmd.Wait() }()
		select {
		case <-ctx.Done():
			_ = cmd.Process.Signal(sigterm())
			select {
			case <-waitCh:
			case <-time.After(5 * time.Second):
				_ = cmd.Process.Kill()
				<-waitCh
			}
			return 0
		case err := <-waitCh:
			if time.Since(startedAt) >= supervisorStableRun {
				b.Reset()
				degraded = false
			}
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && exitErr.ExitCode() == exitLockBusy {
				log.Info("another agent instance is running; supervisor exiting")
				return 0
			}
			delay := b.Next()
			if b.State() == backoff.StateDegraded {
				if !degraded {
					log.Warn("agent keeps exiting; suppressing restart logs", "delay", delay)
					degraded = true
				}
			} else {
				log.Warn("agent exited; restarting", "err", err, "delay", delay)
			}
			if !sleepCtx(ctx, delay) {
				return 0
			}
		}
	}
}

// stripSuperviseFlags removes -supervise forms from args so the child runs
// without entering supervise mode again.
func stripSuperviseFlags(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-supervise" || a == "--supervise" {
			// Drop an explicit following bool value ("true"/"false") too if present.
			if i+1 < len(args) && (args[i+1] == "true" || args[i+1] == "false") {
				i++
			}
			continue
		}
		if strings.HasPrefix(a, "-supervise=") || strings.HasPrefix(a, "--supervise=") {
			continue
		}
		out = append(out, a)
	}
	return out
}
