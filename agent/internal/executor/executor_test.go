package executor

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"droidmux/protocol"
)

func TestMockRegistry(t *testing.T) {
	r := NewMockRegistry()
	if got := r.Types(); !reflect.DeepEqual(got, []string{"echo", "ping"}) {
		t.Fatalf("Types() = %v, want [echo ping]", got)
	}

	ping := r.Execute(context.Background(), protocol.TaskPayload{
		TaskId: "t-1", TaskType: "ping", Params: []byte(`{}`), Timeout: 5,
	})
	if ping.TaskId != "t-1" || ping.Status != "ok" || string(ping.Data) != `{"pong":true}` {
		t.Errorf("ping result = %+v", ping)
	}
	if ping.ErrorCode.IsNone() || ping.ErrorCode.UnwrapOr("x") != "" {
		t.Errorf("ping error_code = %+v, want Some(\"\")", ping.ErrorCode)
	}

	echo := r.Execute(context.Background(), protocol.TaskPayload{
		TaskId: "t-2", TaskType: "echo", Params: []byte(`{"x":1}`), Timeout: 5,
	})
	if echo.Status != "ok" || string(echo.Data) != `{"x":1}` {
		t.Errorf("echo result = %+v", echo)
	}
}

func TestExecuteErrors(t *testing.T) {
	reg := NewRegistry()
	if err := reg.Register("fail", HandlerFunc(func(context.Context, json.RawMessage) (json.RawMessage, error) {
		return nil, errors.New("boom")
	})); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register("timeout", HandlerFunc(func(context.Context, json.RawMessage) (json.RawMessage, error) {
		return nil, context.DeadlineExceeded
	})); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register("badjson", HandlerFunc(func(context.Context, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{`), nil
	})); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register("empty", HandlerFunc(func(context.Context, json.RawMessage) (json.RawMessage, error) {
		return nil, nil
	})); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name     string
		taskType string
		wantCode string
	}{
		{"unknown task", "missing", "E_UNKNOWN_TASK"},
		{"handler error", "fail", "E_EXEC"},
		{"deadline exceeded", "timeout", "E_TIMEOUT"},
		{"invalid json", "badjson", "E_BAD_RESULT"},
		{"empty output", "empty", "E_BAD_RESULT"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := reg.Execute(context.Background(), protocol.TaskPayload{
				TaskId: "t-1", TaskType: tt.taskType, Params: []byte(`{}`), Timeout: 5,
			})
			if res.Status != "error" {
				t.Errorf("Status = %q, want error", res.Status)
			}
			if got := res.ErrorCode.UnwrapOr(""); got != tt.wantCode {
				t.Errorf("ErrorCode = %q, want %q", got, tt.wantCode)
			}
			if !json.Valid(res.Data) {
				t.Errorf("Data is not valid json: %q", res.Data)
			}
		})
	}
}

func TestDeviceRegistryShell(t *testing.T) {
	r := NewDeviceRegistry()
	if got := r.Types(); !reflect.DeepEqual(got, []string{"cancel", "echo", "file_delete", "file_get", "file_list", "file_put", "ping", "shell"}) {
		t.Fatalf("Types() = %v, want [cancel echo file_delete file_get file_list file_put ping shell]", got)
	}

	res := r.Execute(context.Background(), protocol.TaskPayload{
		TaskId: "t-1", TaskType: "shell", Params: []byte(`{"cmd":"printf hello"}`), Timeout: 5,
	})
	if res.Status != "ok" || res.ErrorCode.UnwrapOr("x") != "" {
		t.Fatalf("shell success result = %+v", res)
	}
	var out shellResult
	if err := json.Unmarshal(res.Data, &out); err != nil {
		t.Fatalf("decode shell result: %v", err)
	}
	if out.ExitCode != 0 || out.Stdout != "hello" || out.Stderr != "" {
		t.Errorf("shell result = %+v", out)
	}

	res = r.Execute(context.Background(), protocol.TaskPayload{
		TaskId: "t-2", TaskType: "shell", Params: []byte(`{"cmd":"echo oops >&2; exit 7"}`), Timeout: 5,
	})
	if res.Status != "error" || res.ErrorCode.UnwrapOr("") != "E_EXIT" {
		t.Fatalf("shell failure result = %+v", res)
	}
	var failOut shellResult
	if err := json.Unmarshal(res.Data, &failOut); err != nil {
		t.Fatalf("decode shell failure result: %v", err)
	}
	if failOut.ExitCode != 7 || strings.TrimSpace(failOut.Stderr) != "oops" {
		t.Errorf("shell failure output = %+v", failOut)
	}

	res = r.Execute(context.Background(), protocol.TaskPayload{
		TaskId: "t-3", TaskType: "shell", Params: []byte(`{}`), Timeout: 5,
	})
	if res.Status != "error" || res.ErrorCode.UnwrapOr("") != "E_EXEC" {
		t.Errorf("invalid shell params result = %+v", res)
	}
}

func TestRegisterValidation(t *testing.T) {
	r := NewRegistry()
	h := HandlerFunc(func(context.Context, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{}`), nil
	})
	if err := r.Register("", h); err == nil {
		t.Error("Register with empty type succeeded")
	}
	if err := r.Register("x", nil); err == nil {
		t.Error("Register with nil handler succeeded")
	}
	if err := r.Register("x", h); err != nil {
		t.Fatalf("Register(x) error = %v", err)
	}
	if err := r.Register("x", h); err == nil {
		t.Error("duplicate Register succeeded")
	}

	r2 := NewRegistry()
	if err := r2.Register("z", h); err != nil {
		t.Fatal(err)
	}
	if err := r2.Register("a", h); err != nil {
		t.Fatal(err)
	}
	if err := r2.Register("m", h); err != nil {
		t.Fatal(err)
	}
	if got := r2.Types(); !reflect.DeepEqual(got, []string{"a", "m", "z"}) {
		t.Errorf("Types() = %v, want sorted", got)
	}
}

func TestShellStdinAndTruncation(t *testing.T) {
	h := shellHandler{maxOutput: 8}
	params, _ := json.Marshal(shellParams{Cmd: "cat; printf 1234567890"})
	data, err := h.Handle(context.Background(), params)
	if err != nil {
		t.Fatalf("Handle error: %v", err)
	}
	if len(params) == 0 || string(data) == "" {
		t.Fatal("empty output")
	}
	_ = data
	// Verify truncation directly through the handler with stdin.
	params2, _ := json.Marshal(shellParams{Cmd: "cat", Stdin: "hello"})
	data2, err := h.Handle(context.Background(), params2)
	if err != nil {
		t.Fatalf("Handle stdin error: %v", err)
	}
	var out shellResult
	if err := json.Unmarshal(data2, &out); err != nil {
		t.Fatal(err)
	}
	if out.Stdout != "hello" {
		t.Errorf("stdout = %q, want hello", out.Stdout)
	}

	params3, _ := json.Marshal(shellParams{Cmd: "printf 1234567890"})
	data3, err := h.Handle(context.Background(), params3)
	if err != nil {
		t.Fatalf("Handle trunc error: %v", err)
	}
	var out3 shellResult
	if err := json.Unmarshal(data3, &out3); err != nil {
		t.Fatal(err)
	}
	if out3.Stdout != "12345678" || !out3.StdoutTruncated {
		t.Errorf("truncated output = %+v, want 12345678 + truncated", out3)
	}
}

func TestShellTimeoutKillsProcessGroup(t *testing.T) {
	// `sh -c 'sleep 30 & wait'` spawns a background child; on timeout the whole
	// process group must be killed so the child does not survive and keep the
	// output pipe open.
	h := shellHandler{}
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	params, _ := json.Marshal(shellParams{Cmd: "sleep 30 & sleep 30 & wait"})
	_, err := h.Handle(ctx, params)
	elapsed := time.Since(start)
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Handle error = %v, want deadline exceeded", err)
	}
	// Without process-group kill, Wait would block until the shell's children
	// exit or WaitDelay (2s) fires; with it, Handle returns promptly.
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("Handle took %v after timeout, want prompt process-group kill", elapsed)
	}
}

func TestFilePutGetRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "data.bin")
	content := []byte("hello droidmux file channel")
	params, _ := json.Marshal(filePutParams{
		Path: path, DataB64: base64.StdEncoding.EncodeToString(content), CreateDir: true, Mode: "644",
	})
	data, err := (filePutHandler{}).Handle(context.Background(), params)
	if err != nil {
		t.Fatalf("file_put error: %v", err)
	}
	var put filePutResult
	if err := json.Unmarshal(data, &put); err != nil {
		t.Fatal(err)
	}
	if put.Size != int64(len(content)) {
		t.Fatalf("put size = %d, want %d", put.Size, len(content))
	}
	sum := sha256.Sum256(content)
	if put.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("put sha = %s", put.SHA256)
	}

	getParams, _ := json.Marshal(fileGetParams{Path: path, MaxBytes: 5})
	data, err = (fileGetHandler{}).Handle(context.Background(), getParams)
	if err != nil {
		t.Fatalf("file_get error: %v", err)
	}
	var got fileGetResult
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	decoded, _ := base64.StdEncoding.DecodeString(got.DataB64)
	if string(decoded) != "hello" || got.EOF || got.Size != int64(len(content)) {
		t.Fatalf("first chunk = %+v (%q)", got, decoded)
	}
	// Second chunk from offset 5 with a large window reaches EOF.
	getParams, _ = json.Marshal(fileGetParams{Path: path, Offset: 5, MaxBytes: 1024})
	data, err = (fileGetHandler{}).Handle(context.Background(), getParams)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	decoded2, _ := base64.StdEncoding.DecodeString(got.DataB64)
	if string(decoded2) != string(content[5:]) || !got.EOF {
		t.Fatalf("second chunk = %+v (%q)", got, decoded2)
	}

	// Append mode extends the file.
	appendParams, _ := json.Marshal(filePutParams{
		Path: path, DataB64: base64.StdEncoding.EncodeToString([]byte("!")), Append: true,
	})
	if _, err := (filePutHandler{}).Handle(context.Background(), appendParams); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if string(raw) != string(content)+"!" {
		t.Fatalf("file after append = %q", raw)
	}

	// Missing file returns E_NOT_FOUND.
	missParams, _ := json.Marshal(fileGetParams{Path: filepath.Join(dir, "missing")})
	_, err = (fileGetHandler{}).Handle(context.Background(), missParams)
	var taskErr *Error
	if !errors.As(err, &taskErr) || taskErr.Code != "E_NOT_FOUND" {
		t.Fatalf("missing file error = %v", err)
	}
}

func TestCancelStopsRunningShell(t *testing.T) {
	r := NewDeviceRegistry()
	ctx := context.Background()
	resultCh := make(chan protocol.ResultPayload, 1)
	go func() {
		resultCh <- r.Execute(ctx, protocol.TaskPayload{
			TaskId: "task-long", TaskType: "shell", Params: []byte(`{"cmd":"sleep 30"}`), Timeout: 60,
		})
	}()
	// Wait for the task to be registered as running.
	deadline := time.Now().Add(2 * time.Second)
	for {
		r.mu.Lock()
		_, running := r.running["task-long"]
		r.mu.Unlock()
		if running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("task never registered as running")
		}
		time.Sleep(5 * time.Millisecond)
	}
	params, _ := json.Marshal(map[string]string{"target_task_id": "task-long"})
	cancelRes := r.Execute(ctx, protocol.TaskPayload{
		TaskId: "task-cancel", TaskType: "cancel", Params: params, Timeout: 5,
	})
	if cancelRes.Status != "ok" {
		t.Fatalf("cancel task result = %+v", cancelRes)
	}
	select {
	case res := <-resultCh:
		if res.TaskId != "task-long" || res.Status != "error" {
			t.Fatalf("cancelled shell result = %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled shell did not return promptly")
	}
}

func TestShellStreamTruncation(t *testing.T) {
	h := shellHandler{maxOutput: 8}
	var emitted string
	params, _ := json.Marshal(shellParams{Cmd: "printf 1234567890", Stream: true})
	data, err := h.HandleStream(context.Background(), params, func(raw json.RawMessage) {
		var chunk struct {
			Chunk string `json:"chunk"`
		}
		if err := json.Unmarshal(raw, &chunk); err != nil {
			t.Fatalf("decode chunk: %v", err)
		}
		emitted += chunk.Chunk
	})
	if err != nil {
		t.Fatalf("HandleStream error: %v", err)
	}
	var out shellResult
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	if out.Stdout != "12345678" || !out.StdoutTruncated {
		t.Errorf("stream result = %+v, want truncated 12345678", out)
	}
	if emitted != "12345678" {
		t.Errorf("emitted chunks = %q, want %q", emitted, "12345678")
	}
}

func TestShellStreamDoesNotDropTail(t *testing.T) {
	var emitted int
	params, _ := json.Marshal(shellParams{
		Cmd:    `i=0; while [ $i -lt 2000 ]; do printf 1234567890; i=$((i+1)); done`,
		Stream: true,
	})
	data, err := shellHandler{}.HandleStream(context.Background(), params, func(raw json.RawMessage) {
		var chunk struct {
			Chunk string `json:"chunk"`
		}
		if json.Unmarshal(raw, &chunk) == nil {
			emitted += len(chunk.Chunk)
		}
	})
	if err != nil {
		t.Fatalf("HandleStream error: %v", err)
	}
	var out shellResult
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Stdout) != 20000 || emitted != 20000 {
		t.Errorf("stdout len=%d emitted=%d, want 20000", len(out.Stdout), emitted)
	}
}

func TestFileChunkLimitAndTooLarge(t *testing.T) {
	if got := clampFileChunk(1 << 30); got != maxFileChunkBytes {
		t.Errorf("clampFileChunk(1<<30) = %d, want %d", got, maxFileChunkBytes)
	}
	if got := clampFileChunk(-1); got != defaultMaxBytes {
		t.Errorf("clampFileChunk(-1) = %d, want %d", got, defaultMaxBytes)
	}
	huge := strings.Repeat("a", maxFilePutBytes+1)
	params, _ := json.Marshal(filePutParams{
		Path: filepath.Join(t.TempDir(), "huge.bin"), DataB64: base64.StdEncoding.EncodeToString([]byte(huge)),
	})
	_, err := (filePutHandler{}).Handle(context.Background(), params)
	var taskErr *Error
	if !errors.As(err, &taskErr) || taskErr.Code != "E_TOO_LARGE" {
		t.Fatalf("oversized file_put error = %v, want E_TOO_LARGE", err)
	}
}

func TestFileGetOffsetBeyondEOF(t *testing.T) {
	path := filepath.Join(t.TempDir(), "short.txt")
	if err := os.WriteFile(path, []byte("abc"), 0o600); err != nil {
		t.Fatal(err)
	}
	params, _ := json.Marshal(fileGetParams{Path: path, Offset: 99, MaxBytes: 1024})
	data, err := (fileGetHandler{}).Handle(context.Background(), params)
	if err != nil {
		t.Fatalf("file_get beyond EOF: %v", err)
	}
	var got fileGetResult
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.DataB64 != "" || !got.EOF || got.Offset != 99 || got.Size != 3 {
		t.Fatalf("beyond EOF result = %+v", got)
	}
}
