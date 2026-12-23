package ws

import (
	"net/http"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"droidmux/protocol"
)

func writeSessionEnvelope(t *testing.T, conn *websocket.Conn, e *testEnv, typ protocol.MessageType, payload any) error {
	t.Helper()
	raw, err := protocol.MarshalPayload(payload)
	if err != nil {
		return err
	}
	writeEnvelope(t, conn, &protocol.Envelope{
		Version: protocol.CurrentVersion, MsgId: e.nextMsgID("sess"),
		Type: typ, Timestamp: e.clock.Now().Unix(), Payload: raw,
	})
	return nil
}

func registerTerminalDevice(t *testing.T, e *testEnv) *websocket.Conn {
	t.Helper()
	dev := e.dial("/ws/device")
	e.registerDevice(t, dev, "dev-1", []string{"shell", "terminal"}, "14", "Pixel 8")
	eventually(t, "device online", func() bool {
		d, ok := e.reg.Get("dev-1")
		return ok && d.Online
	})
	return dev
}

func dialTerminal(e *testEnv, token string) (*websocket.Conn, *http.Response, error) {
	url := e.wsURL("/ws/operator/terminal?device_id=dev-1") + "&token=" + token
	return websocket.DefaultDialer.Dial(url, nil)
}

func TestTerminalBridgeFlow(t *testing.T) {
	e := newTestEnv(t, WithRoleTokens(map[string]string{"viewer": "viewer", "operator": "operator"}))
	dev := registerTerminalDevice(t, e)

	op, _, err := dialTerminal(e, "operator")
	if err != nil {
		t.Fatalf("dial terminal: %v", err)
	}
	defer op.Close()

	// Server sends SESSION_OPEN to the device.
	env := readEnvelope(t, dev, 2*time.Second)
	if env.Type != protocol.TypeSessionOpen {
		t.Fatalf("device got type %v, want session_open", env.Type)
	}
	var open protocol.SessionOpenPayload
	if err := env.DecodePayload(&open); err != nil {
		t.Fatal(err)
	}
	if open.Kind != "shell" || open.Cols != defaultTerminalCols || open.Rows != defaultTerminalRows || open.SessionId == "" {
		t.Fatalf("session_open = %+v", open)
	}

	// Operator input reaches the device.
	if err := op.WriteMessage(websocket.BinaryMessage, []byte("echo hi\n")); err != nil {
		t.Fatal(err)
	}
	env = readEnvelope(t, dev, 2*time.Second)
	if env.Type != protocol.TypeSessionData {
		t.Fatalf("device got type %v, want session_data", env.Type)
	}
	var data protocol.SessionDataPayload
	if err := env.DecodePayload(&data); err != nil {
		t.Fatal(err)
	}
	if data.SessionId != open.SessionId || string(data.Data) != "echo hi\n" {
		t.Fatalf("session_data = %+v", data)
	}

	// Device output reaches the operator as binary.
	if err := writeSessionEnvelope(t, dev, e, protocol.TypeSessionData, &protocol.SessionDataPayload{
		SessionId: open.SessionId, Data: []byte("hi\r\n"),
	}); err != nil {
		t.Fatal(err)
	}
	_ = op.SetReadDeadline(time.Now().Add(2 * time.Second))
	msgType, got, err := op.ReadMessage()
	if err != nil {
		t.Fatalf("read operator output: %v", err)
	}
	if msgType != websocket.BinaryMessage || string(got) != "hi\r\n" {
		t.Fatalf("operator output = type %d %q", msgType, got)
	}

	// Device exit closes the operator connection and clears the session.
	if err := writeSessionEnvelope(t, dev, e, protocol.TypeSessionClose, &protocol.SessionClosePayload{
		SessionId: open.SessionId, Reason: "exit", ExitCode: 0,
	}); err != nil {
		t.Fatal(err)
	}
	_ = op.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := op.ReadMessage(); err == nil {
		t.Fatal("operator connection stayed open after session close")
	}
	eventually(t, "session removed", func() bool {
		e.hub.termMu.Lock()
		defer e.hub.termMu.Unlock()
		return len(e.hub.termSessions) == 0 && len(e.hub.deviceTerm) == 0
	})
}

func TestTerminalOperatorCloseAndAudit(t *testing.T) {
	e := newTestEnv(t)
	dev := registerTerminalDevice(t, e)
	op, _, err := dialTerminal(e, "")
	if err != nil {
		t.Fatal(err)
	}
	env := readEnvelope(t, dev, 2*time.Second)
	var open protocol.SessionOpenPayload
	if err := env.DecodePayload(&open); err != nil {
		t.Fatal(err)
	}
	// Second terminal session on the same device is rejected before upgrade.
	_, resp, err := dialTerminal(e, "")
	if err == nil {
		t.Fatal("second terminal session unexpectedly succeeded")
	}
	if resp == nil || resp.StatusCode != http.StatusConflict {
		t.Fatalf("second session response = %v, %v", resp, err)
	}
	_ = op.WriteMessage(websocket.BinaryMessage, []byte("x"))
	if env := readEnvelope(t, dev, 2*time.Second); env.Type != protocol.TypeSessionData {
		t.Fatalf("input frame type = %v", env.Type)
	}
	_ = op.Close()
	env = readEnvelope(t, dev, 2*time.Second)
	if env.Type != protocol.TypeSessionClose {
		t.Fatalf("device got %v, want session_close", env.Type)
	}
	var closePayload protocol.SessionClosePayload
	if err := env.DecodePayload(&closePayload); err != nil {
		t.Fatal(err)
	}
	if closePayload.SessionId != open.SessionId {
		t.Fatalf("close session = %q, want %q", closePayload.SessionId, open.SessionId)
	}
	eventually(t, "terminal_close audit", func() bool {
		for _, a := range e.hub.audit.list(50) {
			if a.Action == "terminal_close" && a.DeviceID == "dev-1" {
				return true
			}
		}
		return false
	})
}

func TestTerminalRBACAndCapabilityChecks(t *testing.T) {
	e := newTestEnv(t, WithRoleTokens(map[string]string{"viewer": "viewer", "operator": "operator"}))
	dev := registerTerminalDevice(t, e)

	// viewer is forbidden.
	_, resp, err := dialTerminal(e, "viewer")
	if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("viewer dial = resp %v err %v, want 403", resp, err)
	}
	// unknown device -> 404.
	_, resp, err = websocket.DefaultDialer.Dial(e.wsURL("/ws/operator/terminal?device_id=missing&token=operator"), nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("missing device = resp %v err %v, want 404", resp, err)
	}

	// Device without terminal capability -> 409.
	e2 := newTestEnv(t)
	dev2 := e2.dial("/ws/device")
	e2.registerDevice(t, dev2, "dev-1", []string{"shell"}, "14", "Pixel")
	eventually(t, "device2 online", func() bool {
		d, ok := e2.reg.Get("dev-1")
		return ok && d.Online
	})
	_, resp, err = websocket.DefaultDialer.Dial(e2.wsURL("/ws/operator/terminal?device_id=dev-1"), nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusConflict {
		t.Fatalf("unsupported device = resp %v err %v, want 409", resp, err)
	}
	_ = dev
}

func TestTerminalIdleTimeout(t *testing.T) {
	e := newTestEnv(t, WithTerminalIdleTimeout(80*time.Millisecond))
	dev := registerTerminalDevice(t, e)
	op, _, err := dialTerminal(e, "")
	if err != nil {
		t.Fatal(err)
	}
	defer op.Close()
	readEnvelope(t, dev, 2*time.Second) // session_open
	// Both operator and device observe closure after the idle deadline.
	_ = op.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := op.ReadMessage(); err == nil {
		t.Fatal("idle session stayed open")
	}
	env := readEnvelope(t, dev, 3*time.Second)
	if env.Type != protocol.TypeSessionClose {
		t.Fatalf("device got %v, want session_close", env.Type)
	}
	var p protocol.SessionClosePayload
	if err := env.DecodePayload(&p); err != nil {
		t.Fatal(err)
	}
	if p.Reason != "idle timeout" {
		t.Fatalf("close reason = %q", p.Reason)
	}
}
