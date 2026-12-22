package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const (
	maxShellOutput   = 64 * 1024
	defaultShellWait = 2 * time.Second
	streamChunkSize  = 4 * 1024
	defaultMaxBytes  = 512 * 1024
)

type shellHandler struct {
	maxOutput int
}

type shellParams struct {
	Cmd    string `json:"cmd"`
	Stdin  string `json:"stdin,omitempty"`
	Stream bool   `json:"stream,omitempty"`
}

type shellResult struct {
	ExitCode        int    `json:"exit_code"`
	Stdout          string `json:"stdout"`
	Stderr          string `json:"stderr"`
	StdoutTruncated bool   `json:"stdout_truncated,omitempty"`
	StderrTruncated bool   `json:"stderr_truncated,omitempty"`
}

type shellChunk struct {
	Stream string `json:"stream"`
	Chunk  string `json:"chunk"`
}

// boundedOutput keeps at most limit bytes and optionally forwards accepted
// bytes to emit. Write always reports len(p) so a chatty child is drained and
// never blocks on a full pipe.
type boundedOutput struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
	onData    func([]byte)
}

func (w *boundedOutput) Write(p []byte) (int, error) {
	if w.limit <= 0 {
		w.limit = maxShellOutput
	}
	var accepted []byte
	var onData func([]byte)
	w.mu.Lock()
	onData = w.onData
	remaining := w.limit - w.buf.Len()
	if remaining > 0 {
		keep := p
		if len(keep) > remaining {
			keep = p[:remaining]
			w.truncated = true
		}
		w.buf.Write(keep)
		if onData != nil {
			accepted = append([]byte(nil), keep...)
		}
	} else if len(p) > 0 {
		w.truncated = true
	}
	w.mu.Unlock()

	for len(accepted) > 0 {
		n := min(len(accepted), streamChunkSize)
		onData(accepted[:n])
		accepted = accepted[n:]
	}
	return len(p), nil
}

func (w *boundedOutput) result() (string, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String(), w.truncated
}

func (h shellHandler) Handle(ctx context.Context, params json.RawMessage) (json.RawMessage, error) {
	return h.HandleStream(ctx, params, nil)
}

func (h shellHandler) HandleStream(ctx context.Context, params json.RawMessage, emit func(json.RawMessage)) (json.RawMessage, error) {
	var p shellParams
	if err := json.Unmarshal(params, &p); err != nil || strings.TrimSpace(p.Cmd) == "" {
		return nil, errors.New(`invalid params: {"cmd":"..."} required`)
	}
	limit := h.maxOutput
	if limit <= 0 {
		limit = maxShellOutput
	}

	cmd := exec.CommandContext(ctx, shellBinary(), "-c", p.Cmd)
	if p.Stdin != "" {
		cmd.Stdin = strings.NewReader(p.Stdin)
	}
	stdout := &boundedOutput{limit: limit}
	if p.Stream && emit != nil {
		stdout.onData = func(chunk []byte) {
			if data, err := json.Marshal(shellChunk{Stream: "stdout", Chunk: string(chunk)}); err == nil {
				emit(data)
			}
		}
	}
	stderr := &boundedOutput{limit: limit}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	setProcessGroup(cmd)
	cmd.WaitDelay = defaultShellWait
	cmd.Cancel = func() error {
		return killProcessGroup(cmd)
	}

	runErr := cmd.Run()
	stdoutText, stdoutTruncated := stdout.result()
	stderrText, stderrTruncated := stderr.result()
	return h.finish(ctx, runErr, stdoutText, stdoutTruncated, stderrText, stderrTruncated)
}

func (h shellHandler) finish(ctx context.Context, runErr error, stdoutText string, stdoutTruncated bool, stderrText string, stderrTruncated bool) (json.RawMessage, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	exitCode := 0
	if runErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(runErr, &exitErr) {
			return nil, runErr
		}
		exitCode = exitErr.ExitCode()
	}
	data, err := json.Marshal(shellResult{
		ExitCode:        exitCode,
		Stdout:          stdoutText,
		Stderr:          stderrText,
		StdoutTruncated: stdoutTruncated,
		StderrTruncated: stderrTruncated,
	})
	if err != nil {
		return nil, err
	}
	if exitCode != 0 {
		return data, &Error{Code: "E_EXIT", Message: fmt.Sprintf("shell exited with %d", exitCode), Data: data}
	}
	return data, nil
}

func shellBinary() string {
	if _, err := os.Stat("/system/bin/sh"); err == nil {
		return "/system/bin/sh"
	}
	return "sh"
}
