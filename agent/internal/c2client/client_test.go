package c2client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apache/fory/go/fory/optional"
	"github.com/gorilla/websocket"

	"droidmux/agent/internal/executor"
	"droidmux/internal/backoff"
	"droidmux/protocol"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func testConfig(url string) Config {
	return Config{
		URL:               url,
		DeviceID:          "dev-test",
		Model:             "Pixel 8",
		AndroidVersion:    "14",
		HeartbeatInterval: 20 * time.Millisecond,
		Backoff:           backoff.New(5*time.Millisecond, 20*time.Millisecond, 5),
		Executor:          executor.NewMockRegistry(),
		Logger:            discardLogger(),
	}
}

func wsURL(srv *httptest.Server) string {
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

func upgradeServer(t *testing.T, handler func(*websocket.Conn) error) (*httptest.Server, <-chan error) {
	t.Helper()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	done := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		done <- handler(conn)
	}))
	t.Cleanup(srv.Close)
	return srv, done
}

func startClient(t *testing.T, cfg Config) (context.CancelFunc, <-chan error) {
	t.Helper()
	client, err := New(cfg)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- client.Run(ctx) }()
	t.Cleanup(cancel)
	return cancel, errCh
}

func readEnv(conn *websocket.Conn, timeout time.Duration, want protocol.MessageType) (*protocol.Envelope, error) {
	deadline := time.Now().Add(timeout)
	for {
		_ = conn.SetReadDeadline(deadline)
		_, data, err := conn.ReadMessage()
		if err != nil {
			return nil, err
		}
		env, err := protocol.Decode(data)
		if err != nil {
			return nil, fmt.Errorf("decode: %w", err)
		}
		if want == 0 || env.Type == want {
			return env, nil
		}
	}
}

func writeRaw(conn *websocket.Conn, data []byte) error {
	_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	return conn.WriteMessage(websocket.BinaryMessage, data)
}

func writeEnv(conn *websocket.Conn, env *protocol.Envelope) error {
	frame, err := protocol.Encode(env)
	if err != nil {
		return err
	}
	return writeRaw(conn, frame)
}

func sendTask(conn *websocket.Conn, msgID, taskID, taskType string, params []byte) error {
	payload, err := protocol.MarshalPayload(&protocol.TaskPayload{
		TaskId:   taskID,
		TaskType: taskType,
		Params:   params,
		Timeout:  5,
	})
	if err != nil {
		return err
	}
	return writeEnv(conn, &protocol.Envelope{
		Version:   protocol.CurrentVersion,
		MsgId:     msgID,
		Type:      protocol.TypeTask,
		Timestamp: time.Now().Unix(),
		Payload:   payload,
	})
}

func TestSessionFlow(t *testing.T) {
	srv, done := upgradeServer(t, func(conn *websocket.Conn) error {
		regEnv, err := readEnv(conn, 2*time.Second, 0)
		if err != nil {
			return err
		}
		if regEnv.Type != protocol.TypeRegister {
			return fmt.Errorf("first message type = %v, want register", regEnv.Type)
		}
		var reg protocol.RegisterPayload
		if err := regEnv.DecodePayload(&reg); err != nil {
			return err
		}
		if reg.DeviceId != "dev-test" || reg.Model != "Pixel 8" || reg.AndroidVersion != "14" {
			return fmt.Errorf("register payload = %+v", reg)
		}
		if !reflect.DeepEqual(reg.Capabilities, []string{"echo", "ping"}) {
			return fmt.Errorf("capabilities = %v, want [echo ping]", reg.Capabilities)
		}

		hbEnv, err := readEnv(conn, 2*time.Second, protocol.TypeHeartbeat)
		if err != nil {
			return err
		}
		var hb protocol.HeartbeatPayload
		if err := hbEnv.DecodePayload(&hb); err != nil {
			return err
		}
		if hb.DeviceId != "dev-test" || hb.Status != "online" || hb.LastTaskId != "" {
			return fmt.Errorf("initial heartbeat = %+v", hb)
		}

		if err := sendTask(conn, "msg-1", "task-1", "ping", []byte(`{}`)); err != nil {
			return err
		}
		resEnv, err := readEnv(conn, 2*time.Second, protocol.TypeResult)
		if err != nil {
			return err
		}
		var res protocol.ResultPayload
		if err := resEnv.DecodePayload(&res); err != nil {
			return err
		}
		if res.TaskId != "task-1" || res.Status != "ok" || string(res.Data) != `{"pong":true}` || res.ErrorCode.UnwrapOr("x") != "" {
			return fmt.Errorf("ping result = %+v", res)
		}

		for {
			hbEnv, err := readEnv(conn, 2*time.Second, protocol.TypeHeartbeat)
			if err != nil {
				return err
			}
			var hb protocol.HeartbeatPayload
			if err := hbEnv.DecodePayload(&hb); err != nil {
				return err
			}
			if hb.LastTaskId == "task-1" {
				if hb.Status != "online" {
					return fmt.Errorf("heartbeat status = %q, want online", hb.Status)
				}
				break
			}
		}

		if err := sendTask(conn, "msg-2", "task-2", "echo", []byte(`{"x":1}`)); err != nil {
			return err
		}
		resEnv, err = readEnv(conn, 2*time.Second, protocol.TypeResult)
		if err != nil {
			return err
		}
		if err := resEnv.DecodePayload(&res); err != nil {
			return err
		}
		if res.TaskId != "task-2" || res.Status != "ok" || string(res.Data) != `{"x":1}` {
			return fmt.Errorf("echo result = %+v", res)
		}

		if err := sendTask(conn, "msg-3", "task-3", "missing", []byte(`{}`)); err != nil {
			return err
		}
		resEnv, err = readEnv(conn, 2*time.Second, protocol.TypeResult)
		if err != nil {
			return err
		}
		if err := resEnv.DecodePayload(&res); err != nil {
			return err
		}
		if res.TaskId != "task-3" || res.Status != "error" || res.ErrorCode.UnwrapOr("") != "E_UNKNOWN_TASK" || !json.Valid(res.Data) {
			return fmt.Errorf("unknown task result = %+v", res)
		}
		return nil
	})

	cancel, _ := startClient(t, testConfig(wsURL(srv)))
	defer cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("server flow failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for session flow")
	}
}

func TestIgnorableMessagesKeepConnection(t *testing.T) {
	srv, done := upgradeServer(t, func(conn *websocket.Conn) error {
		if _, err := readEnv(conn, 2*time.Second, protocol.TypeRegister); err != nil {
			return err
		}

		unknown, err := protocol.Marshal(&protocol.Envelope{
			Version:   protocol.CurrentVersion,
			MsgId:     "u-1",
			Type:      protocol.MessageType(99),
			Timestamp: time.Now().Unix(),
		})
		if err != nil {
			return err
		}
		if err := writeRaw(conn, unknown); err != nil {
			return err
		}

		newer, err := protocol.Marshal(&protocol.Envelope{
			Version:   protocol.CurrentVersion + 1,
			MsgId:     "v-2",
			Type:      protocol.TypeHeartbeat,
			Timestamp: time.Now().Unix(),
		})
		if err != nil {
			return err
		}
		if err := writeRaw(conn, newer); err != nil {
			return err
		}

		if err := sendTask(conn, "msg-1", "task-1", "ping", []byte(`{}`)); err != nil {
			return err
		}
		resEnv, err := readEnv(conn, 2*time.Second, protocol.TypeResult)
		if err != nil {
			return err
		}
		var res protocol.ResultPayload
		if err := resEnv.DecodePayload(&res); err != nil {
			return err
		}
		if res.TaskId != "task-1" || res.Status != "ok" {
			return fmt.Errorf("result after ignorable messages = %+v", res)
		}
		return nil
	})

	startClient(t, testConfig(wsURL(srv)))
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("server flow failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out")
	}
}

func reconnectServer(t *testing.T, firstHook func(*websocket.Conn) error) (string, <-chan int, <-chan error) {
	t.Helper()
	var count atomic.Int32
	registered := make(chan int, 4)
	errs := make(chan error, 4)
	hold := make(chan struct{})
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			errs <- err
			return
		}
		defer conn.Close()
		n := int(count.Add(1))
		env, err := readEnv(conn, 2*time.Second, protocol.TypeRegister)
		if err != nil {
			errs <- fmt.Errorf("conn %d register read: %w", n, err)
			return
		}
		if env.Type != protocol.TypeRegister {
			errs <- fmt.Errorf("conn %d: unexpected message type %v", n, env.Type)
			return
		}
		registered <- n
		if n == 1 {
			if firstHook == nil {
				return
			}
			if err := firstHook(conn); err != nil {
				errs <- err
			}
			return
		}
		<-hold
	}))
	t.Cleanup(func() {
		close(hold)
		srv.Close()
	})
	return wsURL(srv), registered, errs
}

func waitRegistered(t *testing.T, registered <-chan int, errs <-chan error, want int) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case n := <-registered:
			if n == want {
				return
			}
		case err := <-errs:
			t.Fatalf("fake server error: %v", err)
		case <-deadline:
			t.Fatalf("timed out waiting for connection %d", want)
		}
	}
}

func TestMalformedMessageTriggersReconnect(t *testing.T) {
	url, registered, errs := reconnectServer(t, func(conn *websocket.Conn) error {
		return writeRaw(conn, []byte("not a fory message"))
	})
	startClient(t, testConfig(url))
	waitRegistered(t, registered, errs, 1)
	waitRegistered(t, registered, errs, 2)
}

func TestServerCloseTriggersReconnect(t *testing.T) {
	url, registered, errs := reconnectServer(t, nil)
	startClient(t, testConfig(url))
	waitRegistered(t, registered, errs, 1)
	waitRegistered(t, registered, errs, 2)
}

func TestRunStopsOnContextCancel(t *testing.T) {
	registered := make(chan struct{}, 1)
	srv, _ := upgradeServer(t, func(conn *websocket.Conn) error {
		env, err := readEnv(conn, 2*time.Second, 0)
		if err != nil {
			return err
		}
		if env.Type != protocol.TypeRegister {
			return fmt.Errorf("first message type = %v", env.Type)
		}
		registered <- struct{}{}
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return nil
			}
		}
	})
	cancel, errCh := startClient(t, testConfig(wsURL(srv)))
	select {
	case <-registered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for register")
	}
	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run() error = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not stop after context cancel")
	}
}

// countingExecutor wraps a registry and counts executions per task type.
type countingExecutor struct {
	inner Executor
	runs  atomic.Int32
	block chan struct{}
}

func (c *countingExecutor) Execute(ctx context.Context, task protocol.TaskPayload) protocol.ResultPayload {
	c.runs.Add(1)
	if c.block != nil {
		<-c.block
	}
	return c.inner.Execute(ctx, task)
}

func (c *countingExecutor) Types() []string { return c.inner.Types() }

func TestDuplicateTaskIDUsesCachedResult(t *testing.T) {
	exec := &countingExecutor{inner: executor.NewMockRegistry()}
	cfg := testConfig("")
	cfg.Executor = exec
	srv, done := upgradeServer(t, func(conn *websocket.Conn) error {
		if _, err := readEnv(conn, 2*time.Second, protocol.TypeRegister); err != nil {
			return err
		}
		if err := sendTask(conn, "msg-1", "task-dup", "ping", []byte(`{}`)); err != nil {
			return err
		}
		resEnv, err := readEnv(conn, 2*time.Second, protocol.TypeResult)
		if err != nil {
			return err
		}
		var first protocol.ResultPayload
		if err := resEnv.DecodePayload(&first); err != nil {
			return err
		}
		if first.TaskId != "task-dup" || first.Status != "ok" {
			return fmt.Errorf("first result = %+v", first)
		}
		// Re-deliver the same task_id with a new msg_id: the agent must reply
		// from its cache without executing again.
		if err := sendTask(conn, "msg-2", "task-dup", "ping", []byte(`{}`)); err != nil {
			return err
		}
		resEnv, err = readEnv(conn, 2*time.Second, protocol.TypeResult)
		if err != nil {
			return err
		}
		var second protocol.ResultPayload
		if err := resEnv.DecodePayload(&second); err != nil {
			return err
		}
		if second.TaskId != "task-dup" || second.Status != "ok" || string(second.Data) != `{"pong":true}` {
			return fmt.Errorf("cached result = %+v", second)
		}
		return nil
	})
	cfg.URL = wsURL(srv)
	startClient(t, cfg)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("server flow failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for duplicate task flow")
	}
	if got := exec.runs.Load(); got != 1 {
		t.Fatalf("executor ran %d times, want 1 (duplicate task must use cache)", got)
	}
}

func TestPendingResultFlushedAfterReconnect(t *testing.T) {
	if testing.Short() {
		t.Skip("short mode: relies on wait-for-pong fallback timing")
	}
	// The first connection delivers a task, then a slow executor finishes only
	// after the connection is already gone. The result must be flushed on the
	// next connection without re-executing the task.
	exec := &countingExecutor{inner: executor.NewMockRegistry()}
	release := make(chan struct{})
	exec.block = release
	cfg := testConfig("")
	cfg.Executor = exec
	cfg.HeartbeatInterval = 50 * time.Millisecond
	var count atomic.Int32
	gotPending := make(chan protocol.ResultPayload, 1)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		n := int(count.Add(1))
		if _, err := readEnv(conn, 2*time.Second, protocol.TypeRegister); err != nil {
			return
		}
		if n == 1 {
			// Deliver the task, then close as soon as the executor is running.
			_ = sendTask(conn, "msg-1", "task-pending", "ping", []byte(`{}`))
			for exec.runs.Load() == 0 {
				time.Sleep(time.Millisecond)
			}
			return
		}
		// Second connection: the flushed result should arrive.
		env, err := readEnv(conn, 3*time.Second, protocol.TypeResult)
		if err != nil {
			return
		}
		var res protocol.ResultPayload
		if err := env.DecodePayload(&res); err != nil {
			return
		}
		gotPending <- res
		<-time.After(200 * time.Millisecond)
	}))
	t.Cleanup(srv.Close)
	cfg.URL = wsURL(srv)
	startClient(t, cfg)

	// Wait until the first connection has dropped and execution is in progress.
	for exec.runs.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	close(release)

	select {
	case res := <-gotPending:
		if res.TaskId != "task-pending" || res.Status != "ok" {
			t.Fatalf("flushed result = %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("pending result was not flushed after reconnect (runs=%d, conns=%d)", exec.runs.Load(), count.Load())
	}
	if got := exec.runs.Load(); got != 1 {
		t.Fatalf("executor ran %d times, want 1", got)
	}
}

func TestReadDeadlineTriggersReconnect(t *testing.T) {
	// The server accepts the connection but never sends a pong or any data.
	// The client's read deadline (pongWait) must expire and trigger a reconnect;
	// in short/CI runs we verify the same path by dropping the connection.
	url, registered, errs := reconnectServer(t, func(conn *websocket.Conn) error {
		// Hang silently: no ping/pong or data frames reach the client, so its
		// read deadline expires and Run reconnects.
		<-time.After(5 * time.Second)
		return nil
	})
	cfg := testConfig(url)
	cfg.pongWait = 100 * time.Millisecond
	startClient(t, cfg)
	waitRegistered(t, registered, errs, 1)
	waitRegistered(t, registered, errs, 2)
}

func TestStreamExecutorEmitsPartialResults(t *testing.T) {
	// Use the real device registry so shell streaming is exercised end to end.
	cfg := testConfig("")
	cfg.Executor = executor.NewDeviceRegistry()
	srv, done := upgradeServer(t, func(conn *websocket.Conn) error {
		if _, err := readEnv(conn, 2*time.Second, protocol.TypeRegister); err != nil {
			return err
		}
		payload, err := protocol.MarshalPayload(&protocol.TaskPayload{
			TaskId: "task-stream", TaskType: "shell", Timeout: 5,
			Params: []byte(`{"cmd":"printf one; sleep 0.2; printf two","stream":true}`),
		})
		if err != nil {
			return err
		}
		if err := writeEnv(conn, &protocol.Envelope{
			Version: protocol.CurrentVersion, MsgId: "msg-stream", Type: protocol.TypeTask,
			Timestamp: time.Now().Unix(), Payload: payload,
		}); err != nil {
			return err
		}
		var partials int
		for {
			resEnv, err := readEnv(conn, 3*time.Second, protocol.TypeResult)
			if err != nil {
				return err
			}
			var res protocol.ResultPayload
			if err := resEnv.DecodePayload(&res); err != nil {
				return err
			}
			if res.Status == "partial" {
				partials++
				continue
			}
			if res.Status != "ok" {
				return fmt.Errorf("final result = %+v", res)
			}
			if partials == 0 {
				return fmt.Errorf("no partial results emitted before final result")
			}
			return nil
		}
	})
	cfg.URL = wsURL(srv)
	startClient(t, cfg)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("stream flow failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for stream flow")
	}
}

func TestFlushPendingPreservesAllOnWriteFailure(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		_ = conn.Close()
	}))
	defer srv.Close()
	conn, _, err := websocket.DefaultDialer.Dial(wsURL(srv), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	_ = conn.Close()

	client := &Client{pending: map[string]protocol.ResultPayload{
		"t1": {TaskId: "t1", Status: "ok", Data: []byte(`{}`), ErrorCode: optional.Some("")},
		"t2": {TaskId: "t2", Status: "ok", Data: []byte(`{}`), ErrorCode: optional.Some("")},
	}}
	w := newConnWriter(conn, protocol.PlaintextCodec())
	client.flushPending(w)

	client.pendingMu.Lock()
	got := len(client.pending)
	client.pendingMu.Unlock()
	if got != 2 {
		t.Fatalf("pending after failed flush = %d, want 2", got)
	}
}
