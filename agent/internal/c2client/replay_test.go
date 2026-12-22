package c2client

import (
	"fmt"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"droidmux/agent/internal/executor"
	"droidmux/protocol"
)

func TestReplayAndStaleMessagesIgnored(t *testing.T) {
	exec := &countingExecutor{inner: executor.NewMockRegistry()}
	srv, done := upgradeServer(t, func(conn *websocket.Conn) error {
		if _, err := readEnv(conn, 2*time.Second, protocol.TypeRegister); err != nil {
			return err
		}
		if err := sendTask(conn, "dup-1", "task-1", "ping", []byte(`{}`)); err != nil {
			return err
		}
		res, err := readEnv(conn, 2*time.Second, protocol.TypeResult)
		if err != nil {
			return err
		}
		var p protocol.ResultPayload
		if err := res.DecodePayload(&p); err != nil {
			return err
		}
		if p.TaskId != "task-1" {
			return fmt.Errorf("first result task = %q", p.TaskId)
		}

		// Same msg_id with a different task must be dropped as replay.
		if err := sendTask(conn, "dup-1", "task-2", "ping", []byte(`{}`)); err != nil {
			return err
		}
		// Stale timestamp must be dropped too.
		payload, err := protocol.MarshalPayload(&protocol.TaskPayload{
			TaskId: "task-3", TaskType: "ping", Params: []byte(`{}`), Timeout: 5,
		})
		if err != nil {
			return err
		}
		if err := writeEnv(conn, &protocol.Envelope{
			Version: protocol.CurrentVersion, MsgId: "stale-1", Type: protocol.TypeTask,
			Timestamp: time.Now().Add(-10 * time.Minute).Unix(), Payload: payload,
		}); err != nil {
			return err
		}

		if err := sendTask(conn, "msg-next", "task-4", "ping", []byte(`{}`)); err != nil {
			return err
		}
		res, err = readEnv(conn, 2*time.Second, protocol.TypeResult)
		if err != nil {
			return err
		}
		if err := res.DecodePayload(&p); err != nil {
			return err
		}
		if p.TaskId != "task-4" {
			return fmt.Errorf("result after replay = %q, want task-4", p.TaskId)
		}
		return nil
	})
	cfg := testConfig(wsURL(srv))
	cfg.Executor = exec
	startClient(t, cfg)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("server flow failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for replay test flow")
	}
	if got := exec.runs.Load(); got != 2 {
		t.Fatalf("executor ran %d times, want 2", got)
	}
}
