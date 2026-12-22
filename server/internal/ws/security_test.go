package ws

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"droidmux/protocol"
)

func doRequest(t *testing.T, e *testEnv, method, path, token, body string) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = bytes.NewReader([]byte(body))
	}
	req, err := http.NewRequest(method, e.srv.URL+path, rd)
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

func TestReplayProtection(t *testing.T) {
	e := newTestEnv(t)
	dev := e.dial("/ws/device")
	e.registerDevice(t, dev, "dev-1", []string{"shell"}, "14", "Pixel 8")
	e.waitDevice("dev-1")

	heartbeat := func(msgID, status string, ts int64) error {
		payload, err := protocol.MarshalPayload(&protocol.HeartbeatPayload{
			DeviceId: "dev-1", Status: status,
		})
		if err != nil {
			return err
		}
		frame, err := protocol.Encode(&protocol.Envelope{
			Version: protocol.CurrentVersion, MsgId: msgID,
			Type: protocol.TypeHeartbeat, Timestamp: ts, Payload: payload,
		})
		if err != nil {
			return err
		}
		writeRaw(t, dev, frame)
		return nil
	}

	now := e.clock.Now()
	if err := heartbeat("stale-1", "stale", now.Add(-10*time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	eventually(t, "stale audit", func() bool {
		for _, a := range e.hub.audit.list(100) {
			if a.Action == "message_stale" {
				return true
			}
		}
		return false
	})

	if err := heartbeat("dup-1", "hb-first", now.Unix()); err != nil {
		t.Fatal(err)
	}
	eventually(t, "first heartbeat", func() bool {
		d, ok := e.reg.Get("dev-1")
		return ok && d.Status == "hb-first"
	})
	if err := heartbeat("dup-1", "hb-replayed", now.Add(time.Second).Unix()); err != nil {
		t.Fatal(err)
	}
	eventually(t, "replay audit", func() bool {
		for _, a := range e.hub.audit.list(100) {
			if a.Action == "message_replayed" {
				return true
			}
		}
		return false
	})
	d, _ := e.reg.Get("dev-1")
	if d.Status != "hb-first" {
		t.Fatalf("replayed heartbeat changed status to %q", d.Status)
	}
}

func TestRBACRolesAndAudit(t *testing.T) {
	e := newTestEnv(t, WithRoleTokens(map[string]string{
		"admin-tok": "admin", "op-tok": "operator", "view-tok": "viewer",
	}))
	dev := e.dial("/ws/device")
	e.registerDevice(t, dev, "dev-1", []string{"shell", "ping"}, "14", "Pixel 8")
	eventually(t, "device registered", func() bool {
		d, ok := e.reg.Get("dev-1")
		return ok && d.Online
	})

	if code, _ := doRequest(t, e, "GET", "/api/devices", "", ""); code != http.StatusUnauthorized {
		t.Fatalf("anonymous GET = %d, want 401", code)
	}
	if code, _ := doRequest(t, e, "GET", "/api/devices", "view-tok", ""); code != http.StatusOK {
		t.Fatalf("viewer GET = %d, want 200", code)
	}
	body := `{"task_type":"ping","params":{},"timeout":5}`
	if code, _ := doRequest(t, e, "POST", "/api/devices/dev-1/tasks", "view-tok", body); code != http.StatusForbidden {
		t.Fatalf("viewer create task = %d, want 403", code)
	}
	if code, _ := doRequest(t, e, "POST", "/api/devices/dev-1/tasks", "op-tok", body); code != http.StatusCreated {
		t.Fatalf("operator create task = %d, want 201", code)
	}
	if code, _ := doRequest(t, e, "POST", "/api/tasks/broadcast", "op-tok", body); code != http.StatusForbidden {
		t.Fatalf("operator broadcast = %d, want 403", code)
	}
	if code, _ := doRequest(t, e, "GET", "/api/audit", "op-tok", ""); code != http.StatusForbidden {
		t.Fatalf("operator audit = %d, want 403", code)
	}
	if code, _ := doRequest(t, e, "POST", "/api/tasks/broadcast", "admin-tok", body); code != http.StatusOK {
		t.Fatalf("admin broadcast = %d, want 200", code)
	}
	code, data := doRequest(t, e, "GET", "/api/audit?limit=50", "admin-tok", "")
	if code != http.StatusOK {
		t.Fatalf("admin audit = %d, want 200", code)
	}
	var out struct {
		Entries []AuditEntry `json:"entries"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	actions := make(map[string]bool)
	for _, a := range out.Entries {
		actions[a.Action] = true
	}
	for _, want := range []string{"auth_failed", "auth_forbidden", "task_create", "task_broadcast", "device_register"} {
		if !actions[want] {
			t.Errorf("audit entries missing action %q: %+v", want, out.Entries)
		}
	}
}

func TestDeviceTokenAuthFailureAudited(t *testing.T) {
	e := newTestEnv(t, WithDeviceTokens(map[string]string{"dev-1": "tok-1"}))
	bad := e.dial("/ws/device")
	payload, err := protocol.MarshalPayload(&protocol.RegisterPayload{
		DeviceId: "dev-3", Capabilities: []string{"shell"}, AndroidVersion: "14", Model: "M", DeviceToken: "wrong",
	})
	if err != nil {
		t.Fatal(err)
	}
	writeEnvelope(t, bad, &protocol.Envelope{
		Version: protocol.CurrentVersion, MsgId: "reg-bad-audit", Type: protocol.TypeRegister,
		Timestamp: e.clock.Now().Unix(), Payload: payload,
	})
	_ = bad.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := bad.ReadMessage(); err != nil {
		t.Fatalf("expected auth error envelope: %v", err)
	}
	found := false
	for _, a := range e.hub.audit.list(50) {
		if a.Action == "device_auth_failed" && a.DeviceID == "dev-3" {
			found = true
		}
	}
	if !found {
		t.Fatal("device auth failure not audited")
	}
}
