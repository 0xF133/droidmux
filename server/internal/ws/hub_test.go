package ws

import (
	"bytes"
	"encoding/json"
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

	"droidmux/protocol"
	"droidmux/server/internal/registry"
	"droidmux/server/internal/taskqueue"
)

const baseUnix = 1700000000

type fakeClock struct {
	nanos atomic.Int64
}

func newFakeClock(t time.Time) *fakeClock {
	c := &fakeClock{}
	c.nanos.Store(t.UnixNano())
	return c
}

func (c *fakeClock) Now() time.Time          { return time.Unix(0, c.nanos.Load()) }
func (c *fakeClock) Advance(d time.Duration) { c.nanos.Add(int64(d)) }

type testEnv struct {
	t       *testing.T
	srv     *httptest.Server
	hub     *Hub
	reg     *registry.Registry
	q       *taskqueue.Queue
	clock   *fakeClock
	seq     atomic.Int64
	devConn *websocket.Conn
}

func (e *testEnv) nextMsgID(prefix string) string {
	return fmt.Sprintf("%s-%d", prefix, e.seq.Add(1))
}

func newTestEnv(t *testing.T, opts ...HubOption) *testEnv {
	t.Helper()
	reg := registry.New()
	q := taskqueue.New()
	hub := NewHub(reg, q, slog.New(slog.NewTextHandler(io.Discard, nil)), opts...)
	clock := newFakeClock(time.Unix(baseUnix, 0))
	hub.now = clock.Now
	srv := httptest.NewServer(hub.Handler())
	t.Cleanup(srv.Close)
	return &testEnv{t: t, srv: srv, hub: hub, reg: reg, q: q, clock: clock}
}

func (e *testEnv) wsURL(path string) string {
	return "ws" + strings.TrimPrefix(e.srv.URL, "http") + path
}

func (e *testEnv) dial(path string) *websocket.Conn {
	e.t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(e.wsURL(path), nil)
	if err != nil {
		e.t.Fatalf("dial %s: %v", path, err)
	}
	e.t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func writeEnvelope(t *testing.T, conn *websocket.Conn, env *protocol.Envelope) {
	t.Helper()
	data, err := protocol.Encode(env)
	if err != nil {
		t.Fatalf("encode envelope: %v", err)
	}
	writeRaw(t, conn, data)
}

func writeRaw(t *testing.T, conn *websocket.Conn, data []byte) {
	t.Helper()
	_ = conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	if err := conn.WriteMessage(websocket.BinaryMessage, data); err != nil {
		t.Fatalf("write message: %v", err)
	}
}

func readEnvelope(t *testing.T, conn *websocket.Conn, timeout time.Duration) *protocol.Envelope {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	_, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read envelope: %v", err)
	}
	env, err := protocol.Decode(data)
	if err != nil {
		t.Fatalf("decode envelope: %v (data=%s)", err, data)
	}
	return env
}

func readEvent(t *testing.T, conn *websocket.Conn) OperatorEvent {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read operator event: %v", err)
	}
	var ev OperatorEvent
	if err := json.Unmarshal(data, &ev); err != nil {
		t.Fatalf("decode operator event: %v (data=%s)", err, data)
	}
	return ev
}

func waitForEvent(t *testing.T, conn *websocket.Conn, wantType string) OperatorEvent {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		_ = conn.SetReadDeadline(deadline)
		_, data, err := conn.ReadMessage()
		if err != nil {
			t.Fatalf("waiting for operator event %q: %v", wantType, err)
		}
		var ev OperatorEvent
		if err := json.Unmarshal(data, &ev); err != nil {
			t.Fatalf("decode operator event: %v (data=%s)", err, data)
		}
		if ev.Type == wantType {
			return ev
		}
	}
}

func (e *testEnv) registerDevice(t *testing.T, conn *websocket.Conn, deviceID string, caps []string, androidVersion, model string) {
	t.Helper()
	now := e.clock.Now()
	payload, err := protocol.MarshalPayload(&protocol.RegisterPayload{
		DeviceId:       deviceID,
		Capabilities:   caps,
		AndroidVersion: androidVersion,
		Model:          model,
	})
	if err != nil {
		t.Fatalf("marshal register payload: %v", err)
	}
	writeEnvelope(t, conn, &protocol.Envelope{
		Version:   protocol.CurrentVersion,
		MsgId:     e.nextMsgID("reg-" + deviceID),
		Type:      protocol.TypeRegister,
		Timestamp: now.Unix(),
		Payload:   payload,
	})
}

func (e *testEnv) sendHeartbeat(t *testing.T, conn *websocket.Conn, deviceID, status, lastTaskID string) {
	t.Helper()
	payload, err := protocol.MarshalPayload(&protocol.HeartbeatPayload{
		DeviceId:   deviceID,
		Status:     status,
		LastTaskId: lastTaskID,
	})
	if err != nil {
		t.Fatalf("marshal heartbeat payload: %v", err)
	}
	writeEnvelope(t, conn, &protocol.Envelope{
		Version:   protocol.CurrentVersion,
		MsgId:     e.nextMsgID("hb-" + deviceID),
		Type:      protocol.TypeHeartbeat,
		Timestamp: e.clock.Now().Unix(),
		Payload:   payload,
	})
}

func (e *testEnv) sendResult(t *testing.T, conn *websocket.Conn, p protocol.ResultPayload) {
	t.Helper()
	payload, err := protocol.MarshalPayload(&p)
	if err != nil {
		t.Fatalf("marshal result payload: %v", err)
	}
	writeEnvelope(t, conn, &protocol.Envelope{
		Version:   protocol.CurrentVersion,
		MsgId:     e.nextMsgID("res-" + p.TaskId),
		Type:      protocol.TypeResult,
		Timestamp: e.clock.Now().Unix(),
		Payload:   payload,
	})
}

func (e *testEnv) getDevices() []registry.Device {
	e.t.Helper()
	resp, err := http.Get(e.srv.URL + "/api/devices")
	if err != nil {
		e.t.Fatalf("GET /api/devices: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		e.t.Fatalf("GET /api/devices status = %d", resp.StatusCode)
	}
	var body struct {
		Devices []registry.Device `json:"devices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		e.t.Fatalf("decode devices: %v", err)
	}
	return body.Devices
}

func (e *testEnv) createTask(deviceID, taskType string, params json.RawMessage, timeout int) (int, string) {
	e.t.Helper()
	body, err := json.Marshal(map[string]any{
		"task_type": taskType,
		"params":    params,
		"timeout":   timeout,
	})
	if err != nil {
		e.t.Fatalf("marshal task request: %v", err)
	}
	resp, err := http.Post(e.srv.URL+"/api/devices/"+deviceID+"/tasks", "application/json", bytes.NewReader(body))
	if err != nil {
		e.t.Fatalf("POST task: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return resp.StatusCode, ""
	}
	var out struct {
		TaskID string `json:"task_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		e.t.Fatalf("decode create task response: %v", err)
	}
	return resp.StatusCode, out.TaskID
}

func (e *testEnv) getTask(taskID string) (int, taskqueue.Task) {
	e.t.Helper()
	resp, err := http.Get(e.srv.URL + "/api/tasks/" + taskID)
	if err != nil {
		e.t.Fatalf("GET task: %v", err)
	}
	defer resp.Body.Close()
	var task taskqueue.Task
	if resp.StatusCode == http.StatusOK {
		if err := json.NewDecoder(resp.Body).Decode(&task); err != nil {
			e.t.Fatalf("decode task: %v", err)
		}
	}
	return resp.StatusCode, task
}

func (e *testEnv) waitDevice(deviceID string) registry.Device {
	e.t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		for _, d := range e.getDevices() {
			if d.DeviceID == deviceID {
				return d
			}
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("device %s did not register", deviceID)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func eventually(t *testing.T, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", desc)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestOperatorSnapshot(t *testing.T) {
	e := newTestEnv(t)
	e.reg.Register(protocol.RegisterPayload{
		DeviceId: "dev-1", Capabilities: []string{"shell"}, AndroidVersion: "14", Model: "Pixel 8",
	}, e.clock.Now())

	op := e.dial("/ws/operator")
	snap := readEvent(t, op)
	if snap.Type != EventSnapshot {
		t.Fatalf("first event type = %q, want %q", snap.Type, EventSnapshot)
	}
	if len(snap.Devices) != 1 || snap.Devices[0].DeviceID != "dev-1" {
		t.Fatalf("snapshot devices = %+v", snap.Devices)
	}
}

func TestDeviceRegisterAndHeartbeat(t *testing.T) {
	e := newTestEnv(t)
	op := e.dial("/ws/operator")
	if snap := readEvent(t, op); snap.Type != EventSnapshot {
		t.Fatalf("first event type = %q, want snapshot", snap.Type)
	}

	dev := e.dial("/ws/device")
	e.registerDevice(t, dev, "dev-1", []string{"shell", "camera"}, "14", "Pixel 8")

	d := e.waitDevice("dev-1")
	if !d.Online || d.Status != "online" || d.Model != "Pixel 8" || d.AndroidVersion != "14" {
		t.Errorf("registered device = %+v", d)
	}
	if !reflect.DeepEqual(d.Capabilities, []string{"shell", "camera"}) {
		t.Errorf("capabilities = %+v", d.Capabilities)
	}

	ev := waitForEvent(t, op, EventDeviceOnline)
	if ev.DeviceID != "dev-1" || ev.Device == nil || ev.Device.Model != "Pixel 8" || !ev.Device.Online {
		t.Errorf("device_online event = %+v", ev)
	}

	e.sendHeartbeat(t, dev, "dev-1", "busy", "task-prev")
	hbEv := waitForEvent(t, op, EventHeartbeat)
	if hbEv.DeviceID != "dev-1" || hbEv.Device == nil || hbEv.Device.Status != "busy" || hbEv.Device.LastTaskID != "task-prev" {
		t.Errorf("heartbeat event = %+v", hbEv)
	}
	eventually(t, "heartbeat state", func() bool {
		d, ok := e.reg.Get("dev-1")
		return ok && d.Status == "busy" && d.LastTaskID == "task-prev" && d.LastHeartbeat.Equal(e.clock.Now())
	})
}

func TestTaskLifecycle(t *testing.T) {
	e := newTestEnv(t)
	op := e.dial("/ws/operator")
	readEvent(t, op) // snapshot

	dev := e.dial("/ws/device")
	e.registerDevice(t, dev, "dev-1", []string{"shell"}, "14", "Pixel 8")
	e.waitDevice("dev-1")

	status, taskID := e.createTask("dev-1", "shell", json.RawMessage(`{"cmd":"id"}`), 30)
	if status != http.StatusCreated || taskID == "" {
		t.Fatalf("createTask = %d, %q", status, taskID)
	}

	env := readEnvelope(t, dev, 2*time.Second)
	if env.Type != protocol.TypeTask || env.Version != protocol.CurrentVersion || env.MsgId == "" || env.Timestamp != baseUnix {
		t.Errorf("task envelope = %+v", env)
	}
	var tp protocol.TaskPayload
	if err := env.DecodePayload(&tp); err != nil {
		t.Fatalf("decode task payload: %v", err)
	}
	if tp.TaskId != taskID || tp.TaskType != "shell" || tp.Timeout != 30 || string(tp.Params) != `{"cmd":"id"}` {
		t.Errorf("task payload = %+v", tp)
	}

	// Second task stays pending while the first is in flight.
	status2, taskID2 := e.createTask("dev-1", "shell", json.RawMessage(`{"cmd":"ls"}`), 30)
	if status2 != http.StatusCreated || taskID2 == "" {
		t.Fatalf("second createTask = %d, %q", status2, taskID2)
	}
	if _, queued := e.getTask(taskID2); queued.Status != taskqueue.StatusPending {
		t.Fatalf("second task status = %q, want pending", queued.Status)
	}

	e.sendResult(t, dev, protocol.ResultPayload{
		TaskId: taskID, Status: "ok", Data: []byte(`{"uid":2000}`), ErrorCode: optional.Some(""),
	})

	env2 := readEnvelope(t, dev, 2*time.Second)
	var tp2 protocol.TaskPayload
	if err := env2.DecodePayload(&tp2); err != nil {
		t.Fatalf("decode second task payload: %v", err)
	}
	if tp2.TaskId != taskID2 {
		t.Errorf("second dispatched task = %q, want %q", tp2.TaskId, taskID2)
	}

	st, task1 := e.getTask(taskID)
	if st != http.StatusOK || task1.Status != taskqueue.StatusCompleted {
		t.Fatalf("first task = %d, %+v", st, task1)
	}
	if task1.Result == nil || string(task1.Result.Data) != `{"uid":2000}` {
		t.Errorf("first task result = %+v", task1.Result)
	}

	ev := waitForEvent(t, op, EventTaskResult)
	if ev.TaskID != taskID || ev.Result == nil || string(ev.Result.Data) != `{"uid":2000}` {
		t.Errorf("task_result event = %+v", ev)
	}

	e.sendResult(t, dev, protocol.ResultPayload{
		TaskId: taskID2, Status: "error", Data: []byte(`{}`), ErrorCode: optional.Some("E_FAIL"),
	})
	eventually(t, "second task failed", func() bool {
		_, task2 := e.getTask(taskID2)
		return task2.Status == taskqueue.StatusFailed && task2.Error == "E_FAIL"
	})
}

func TestCreateTaskValidation(t *testing.T) {
	e := newTestEnv(t)
	dev := e.dial("/ws/device")
	e.registerDevice(t, dev, "dev-1", []string{"shell"}, "14", "Pixel 8")
	e.waitDevice("dev-1")

	if status, _ := e.createTask("dev-1", "camera", json.RawMessage(`{}`), 10); status != http.StatusConflict {
		t.Errorf("unsupported capability status = %d, want 409", status)
	}
	if status, _ := e.createTask("missing", "shell", json.RawMessage(`{}`), 10); status != http.StatusNotFound {
		t.Errorf("unknown device status = %d, want 404", status)
	}
	if status, _ := e.createTask("dev-1", "shell", json.RawMessage(`{}`), 0); status != http.StatusBadRequest {
		t.Errorf("zero timeout status = %d, want 400", status)
	}
	if status, _ := e.createTask("dev-1", "", json.RawMessage(`{}`), 10); status != http.StatusBadRequest {
		t.Errorf("empty task_type status = %d, want 400", status)
	}
	if status, _ := e.getTask("missing-task"); status != http.StatusNotFound {
		t.Errorf("unknown task status = %d, want 404", status)
	}
	if tasks := e.q.List(); len(tasks) != 0 {
		t.Errorf("tasks enqueued on rejected requests: %+v", tasks)
	}
}

func TestIgnorableMessagesKeepConnection(t *testing.T) {
	e := newTestEnv(t)
	dev := e.dial("/ws/device")
	e.registerDevice(t, dev, "dev-1", []string{"shell"}, "14", "Pixel 8")
	e.waitDevice("dev-1")

	// Unknown type and newer version must be ignored without closing.
	unknownRaw, err := protocol.Marshal(&protocol.Envelope{
		Version:   protocol.CurrentVersion,
		MsgId:     "m-unknown",
		Type:      protocol.MessageType(99),
		Timestamp: baseUnix,
	})
	if err != nil {
		t.Fatalf("marshal unknown-type envelope: %v", err)
	}
	writeRaw(t, dev, unknownRaw)
	newerRaw, err := protocol.Marshal(&protocol.Envelope{
		Version:   protocol.CurrentVersion + 1,
		MsgId:     "m-v2",
		Type:      protocol.TypeHeartbeat,
		Timestamp: baseUnix,
	})
	if err != nil {
		t.Fatalf("marshal newer-version envelope: %v", err)
	}
	writeRaw(t, dev, newerRaw)

	e.sendHeartbeat(t, dev, "dev-1", "ok", "after-ignore")
	eventually(t, "heartbeat after ignored messages", func() bool {
		d, ok := e.reg.Get("dev-1")
		return ok && d.Status == "ok" && d.LastTaskID == "after-ignore"
	})
}

func TestInvalidMessageClosesConnection(t *testing.T) {
	e := newTestEnv(t)
	dev := e.dial("/ws/device")
	e.registerDevice(t, dev, "dev-1", []string{"shell"}, "14", "Pixel 8")
	e.waitDevice("dev-1")

	writeRaw(t, dev, []byte("not a fory message"))

	_ = dev.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := dev.ReadMessage(); err == nil {
		t.Fatal("expected server to close connection after invalid message")
	}
	eventually(t, "device offline after invalid message", func() bool {
		d, ok := e.reg.Get("dev-1")
		return ok && !d.Online
	})
}

func TestDeviceDisconnectMarksOffline(t *testing.T) {
	e := newTestEnv(t)
	op := e.dial("/ws/operator")
	readEvent(t, op) // snapshot

	dev := e.dial("/ws/device")
	e.registerDevice(t, dev, "dev-1", []string{"shell"}, "14", "Pixel 8")
	e.waitDevice("dev-1")

	_ = dev.Close()
	eventually(t, "device offline", func() bool {
		d, ok := e.reg.Get("dev-1")
		return ok && !d.Online && d.Status == "offline"
	})
	ev := waitForEvent(t, op, EventDeviceOffline)
	if ev.DeviceID != "dev-1" {
		t.Errorf("device_offline DeviceID = %q", ev.DeviceID)
	}
}

func TestMultiDeviceRouting(t *testing.T) {
	e := newTestEnv(t)
	d1 := e.dial("/ws/device")
	d2 := e.dial("/ws/device")
	e.registerDevice(t, d1, "dev-1", []string{"shell"}, "14", "Pixel 8")
	e.registerDevice(t, d2, "dev-2", []string{"shell"}, "13", "Pixel 6")
	e.waitDevice("dev-1")
	e.waitDevice("dev-2")

	_, t1 := e.createTask("dev-1", "shell", json.RawMessage(`{"n":1}`), 10)
	_, t2 := e.createTask("dev-2", "shell", json.RawMessage(`{"n":2}`), 10)

	env1 := readEnvelope(t, d1, 2*time.Second)
	var p1 protocol.TaskPayload
	if err := env1.DecodePayload(&p1); err != nil {
		t.Fatalf("decode dev-1 task: %v", err)
	}
	if p1.TaskId != t1 {
		t.Errorf("dev-1 received task %q, want %q", p1.TaskId, t1)
	}

	env2 := readEnvelope(t, d2, 2*time.Second)
	var p2 protocol.TaskPayload
	if err := env2.DecodePayload(&p2); err != nil {
		t.Fatalf("decode dev-2 task: %v", err)
	}
	if p2.TaskId != t2 {
		t.Errorf("dev-2 received task %q, want %q", p2.TaskId, t2)
	}
}

func TestTimeoutSweepDispatchesNext(t *testing.T) {
	e := newTestEnv(t)
	op := e.dial("/ws/operator")
	readEvent(t, op) // snapshot

	dev := e.dial("/ws/device")
	e.registerDevice(t, dev, "dev-1", []string{"shell"}, "14", "Pixel 8")
	e.waitDevice("dev-1")

	_, t1 := e.createTask("dev-1", "shell", json.RawMessage(`{}`), 10)
	readEnvelope(t, dev, 2*time.Second) // consume dispatch of t1
	_, t2 := e.createTask("dev-1", "shell", json.RawMessage(`{}`), 10)
	if _, task2 := e.getTask(t2); task2.Status != taskqueue.StatusPending {
		t.Fatalf("t2 status = %q, want pending", task2.Status)
	}

	e.clock.Advance(11 * time.Second)
	e.hub.sweep()

	_, task1 := e.getTask(t1)
	if task1.Status != taskqueue.StatusTimedOut {
		t.Fatalf("t1 status = %q, want timed_out", task1.Status)
	}
	ev := waitForEvent(t, op, EventTaskTimeout)
	if ev.TaskID != t1 {
		t.Errorf("task_timeout event TaskID = %q, want %q", ev.TaskID, t1)
	}

	// The timed-out task keeps the device slot until its late result arrives,
	// so t2 must still be pending (no new dispatch).
	time.Sleep(50 * time.Millisecond)
	if _, task2 := e.getTask(t2); task2.Status != taskqueue.StatusPending {
		t.Fatalf("t2 status = %q while t1 timed-out in flight, want pending", task2.Status)
	}

	// Late result for t1 completes it and releases the slot for t2.
	e.sendResult(t, dev, protocol.ResultPayload{
		TaskId: t1, Status: "ok", Data: []byte(`{"late":true}`), ErrorCode: optional.Some(""),
	})
	env2 := readEnvelope(t, dev, 2*time.Second)
	var p2 protocol.TaskPayload
	if err := env2.DecodePayload(&p2); err != nil {
		t.Fatalf("decode t2 payload: %v", err)
	}
	if p2.TaskId != t2 {
		t.Errorf("dispatched after late result = %q, want %q", p2.TaskId, t2)
	}
}

func TestReconnectReplacesConnection(t *testing.T) {
	e := newTestEnv(t)
	dev1 := e.dial("/ws/device")
	e.registerDevice(t, dev1, "dev-1", []string{"shell"}, "14", "Pixel 8")
	e.waitDevice("dev-1")

	dev2 := e.dial("/ws/device")
	e.registerDevice(t, dev2, "dev-1", []string{"shell"}, "14", "Pixel 9")
	eventually(t, "re-registration", func() bool {
		d, ok := e.reg.Get("dev-1")
		return ok && d.Model == "Pixel 9" && d.Online
	})

	_ = dev1.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := dev1.ReadMessage(); err == nil {
		t.Fatal("old device connection was not closed on reconnect")
	}

	_, taskID := e.createTask("dev-1", "shell", json.RawMessage(`{}`), 10)
	env := readEnvelope(t, dev2, 2*time.Second)
	var tp protocol.TaskPayload
	if err := env.DecodePayload(&tp); err != nil {
		t.Fatalf("decode task payload: %v", err)
	}
	if tp.TaskId != taskID {
		t.Errorf("new connection received task %q, want %q", tp.TaskId, taskID)
	}
}

func TestServesWebUI(t *testing.T) {
	e := newTestEnv(t)

	resp, err := http.Get(e.srv.URL + "/")
	if err != nil {
		t.Fatalf("GET / error = %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get("Content-Type"), "text/html") {
		t.Fatalf("GET / = %d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	if !strings.Contains(string(body), `id="app"`) {
		t.Errorf("index body missing #app: %s", body)
	}

	apiResp, err := http.Get(e.srv.URL + "/api/devices")
	if err != nil {
		t.Fatalf("GET /api/devices error = %v", err)
	}
	apiResp.Body.Close()
	if apiResp.StatusCode != http.StatusOK || !strings.Contains(apiResp.Header.Get("Content-Type"), "application/json") {
		t.Errorf("GET /api/devices = %d %q", apiResp.StatusCode, apiResp.Header.Get("Content-Type"))
	}
}

func TestOperatorRejectsCrossOrigin(t *testing.T) {
	e := newTestEnv(t)
	dialer := websocket.Dialer{}

	conn, resp, err := dialer.Dial(e.wsURL("/ws/operator"), http.Header{"Origin": []string{"http://evil.example"}})
	if err == nil {
		_ = conn.Close()
		t.Fatal("cross-origin operator dial succeeded")
	}
	if resp != nil {
		_ = resp.Body.Close()
	}

	conn, _, err = dialer.Dial(e.wsURL("/ws/operator"), http.Header{"Origin": []string{e.srv.URL}})
	if err != nil {
		t.Fatalf("same-origin operator dial failed: %v", err)
	}
	_ = conn.Close()
}

func TestOperatorTokenAuth(t *testing.T) {
	e := newTestEnv(t, WithOperatorToken("secret"))

	resp, err := http.Get(e.srv.URL + "/api/devices")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("GET /api/devices without token = %d, want 401", resp.StatusCode)
	}

	req, _ := http.NewRequest(http.MethodGet, e.srv.URL+"/api/devices", nil)
	req.Header.Set("Authorization", "Bearer secret")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET /api/devices with bearer = %d, want 200", resp.StatusCode)
	}

	dialer := websocket.Dialer{}
	conn, resp, err := dialer.Dial(e.wsURL("/ws/operator"), nil)
	if err == nil {
		_ = conn.Close()
		t.Fatal("operator dial without token succeeded")
	}
	if resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("operator dial without token resp = %v, err = %v", resp, err)
	}
	_ = resp.Body.Close()

	conn, _, err = dialer.Dial(e.wsURL("/ws/operator")+"?token=secret", nil)
	if err != nil {
		t.Fatalf("operator dial with token error = %v", err)
	}
	defer conn.Close()
	if ev := readEvent(t, conn); ev.Type != EventSnapshot {
		t.Errorf("first event = %q, want snapshot", ev.Type)
	}

	uiResp, err := http.Get(e.srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	uiResp.Body.Close()
	if uiResp.StatusCode != http.StatusOK {
		t.Errorf("GET / = %d, want 200 (UI public)", uiResp.StatusCode)
	}
}

func TestEncryptedDeviceRegister(t *testing.T) {
	codec := protocol.NewCodec("secret")
	e := newTestEnv(t, WithCodec(codec))

	plain := e.dial("/ws/device")
	e.registerDevice(t, plain, "plain-dev", []string{"shell"}, "14", "Pixel")
	_ = plain.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := plain.ReadMessage(); err == nil {
		t.Fatal("encrypted hub accepted plaintext device register")
	}

	dev := e.dial("/ws/device")
	payload, err := protocol.MarshalPayload(&protocol.RegisterPayload{
		DeviceId: "enc-dev", Capabilities: []string{"shell"}, AndroidVersion: "14", Model: "Pixel",
	})
	if err != nil {
		t.Fatal(err)
	}
	frame, err := codec.Encode(&protocol.Envelope{
		Version:   protocol.CurrentVersion,
		MsgId:     "reg-enc",
		Type:      protocol.TypeRegister,
		Timestamp: e.clock.Now().Unix(),
		Payload:   payload,
	})
	if err != nil {
		t.Fatal(err)
	}
	writeRaw(t, dev, frame)
	d := e.waitDevice("enc-dev")
	if !d.Online {
		t.Errorf("encrypted device = %+v, want online", d)
	}
}

func TestDeviceTokenAuth(t *testing.T) {
	e := newTestEnv(t, WithDeviceTokens(map[string]string{"dev-1": "tok-1"}))

	bad := e.dial("/ws/device")
	payload, err := protocol.MarshalPayload(&protocol.RegisterPayload{
		DeviceId: "dev-1", Capabilities: []string{"shell"}, AndroidVersion: "14", Model: "M", DeviceToken: "wrong",
	})
	if err != nil {
		t.Fatal(err)
	}
	writeEnvelope(t, bad, &protocol.Envelope{
		Version: protocol.CurrentVersion, MsgId: "reg-bad", Type: protocol.TypeRegister,
		Timestamp: e.clock.Now().Unix(), Payload: payload,
	})
	errEnv := readEnvelope(t, bad, 2*time.Second)
	var ep protocol.ErrorPayload
	if err := errEnv.DecodePayload(&ep); err != nil {
		t.Fatalf("decode error payload: %v", err)
	}
	if errEnv.Type != protocol.TypeError || ep.Code != "E_UNAUTHORIZED" {
		t.Errorf("bad token response = %+v", ep)
	}
	if _, ok := e.reg.Get("dev-1"); ok {
		t.Fatal("device registered with wrong token")
	}

	good := e.dial("/ws/device")
	payload, err = protocol.MarshalPayload(&protocol.RegisterPayload{
		DeviceId: "dev-1", Capabilities: []string{"shell"}, AndroidVersion: "14", Model: "M", DeviceToken: "tok-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	writeEnvelope(t, good, &protocol.Envelope{
		Version: protocol.CurrentVersion, MsgId: "reg-good", Type: protocol.TypeRegister,
		Timestamp: e.clock.Now().Unix(), Payload: payload,
	})
	if d := e.waitDevice("dev-1"); !d.Online {
		t.Errorf("device with valid token = %+v", d)
	}
}

func TestOperatorViewerToken(t *testing.T) {
	e := newTestEnv(t, WithOperatorToken("admin"), WithViewerToken("viewer"))

	do := func(method, path, token, body string) int {
		t.Helper()
		var rd io.Reader
		if body != "" {
			rd = strings.NewReader(body)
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
		resp.Body.Close()
		return resp.StatusCode
	}

	if got := do("GET", "/api/devices", "viewer", ""); got != http.StatusOK {
		t.Errorf("viewer GET /api/devices = %d, want 200", got)
	}
	if got := do("GET", "/api/tasks", "viewer", ""); got != http.StatusOK {
		t.Errorf("viewer GET /api/tasks = %d, want 200", got)
	}
	if got := do("POST", "/api/devices/dev-1/tasks", "viewer", `{"task_type":"shell","params":{},"timeout":5}`); got != http.StatusForbidden {
		t.Errorf("viewer POST task = %d, want 403", got)
	}
	if got := do("POST", "/api/tasks/broadcast", "viewer", `{"task_type":"shell","params":{},"timeout":5}`); got != http.StatusForbidden {
		t.Errorf("viewer POST broadcast = %d, want 403", got)
	}
	if got := do("POST", "/api/tasks/broadcast", "admin", `{"task_type":"shell","params":{},"timeout":5}`); got != http.StatusOK {
		t.Errorf("admin POST broadcast = %d, want 200", got)
	}
	if got := do("GET", "/api/devices", "", ""); got != http.StatusUnauthorized {
		t.Errorf("no token GET = %d, want 401", got)
	}
}

func TestBroadcastTaskAndList(t *testing.T) {
	e := newTestEnv(t)
	dev1 := e.dial("/ws/device")
	dev2 := e.dial("/ws/device")
	e.registerDevice(t, dev1, "dev-1", []string{"shell"}, "14", "M")
	e.registerDevice(t, dev2, "dev-2", []string{"camera"}, "14", "M")
	e.waitDevice("dev-1")
	e.waitDevice("dev-2")

	postBroadcast := func(body string) (int, struct {
		Tasks []struct {
			DeviceID string `json:"device_id"`
			TaskID   string `json:"task_id"`
		} `json:"tasks"`
		Skipped []struct {
			DeviceID string `json:"device_id"`
			Reason   string `json:"reason"`
		} `json:"skipped"`
	}) {
		t.Helper()
		resp, err := http.Post(e.srv.URL+"/api/tasks/broadcast", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct {
			Tasks []struct {
				DeviceID string `json:"device_id"`
				TaskID   string `json:"task_id"`
			} `json:"tasks"`
			Skipped []struct {
				DeviceID string `json:"device_id"`
				Reason   string `json:"reason"`
			} `json:"skipped"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, out
	}

	status, out := postBroadcast(`{"task_type":"shell","params":{"cmd":"id"},"timeout":5}`)
	if status != http.StatusOK || len(out.Tasks) != 1 || out.Tasks[0].DeviceID != "dev-1" {
		t.Fatalf("broadcast = %d, %+v", status, out)
	}
	if len(out.Skipped) != 1 || out.Skipped[0].DeviceID != "dev-2" || out.Skipped[0].Reason != "task_type not supported" {
		t.Errorf("broadcast skipped = %+v", out.Skipped)
	}
	firstTaskID := out.Tasks[0].TaskID
	taskID := firstTaskID

	env := readEnvelope(t, dev1, 2*time.Second)
	var tp protocol.TaskPayload
	if err := env.DecodePayload(&tp); err != nil {
		t.Fatalf("decode task: %v", err)
	}
	if tp.TaskId != taskID || tp.TaskType != "shell" || string(tp.Params) != `{"cmd":"id"}` {
		t.Errorf("broadcast task payload = %+v", tp)
	}

	status, out = postBroadcast(`{"device_ids":["dev-1","missing"],"task_type":"shell","params":{},"timeout":5}`)
	if status != http.StatusOK || len(out.Tasks) != 1 || len(out.Skipped) != 1 || out.Skipped[0].Reason != "unknown device" {
		t.Errorf("explicit broadcast = %d, %+v", status, out)
	}

	resp, err := http.Get(e.srv.URL + "/api/tasks?device_id=dev-1")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var list struct {
		Tasks []taskqueue.Task `json:"tasks"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	if len(list.Tasks) != 2 {
		t.Fatalf("history tasks len = %d, want 2: %+v", len(list.Tasks), list.Tasks)
	}
	ids := map[string]bool{}
	for _, t := range list.Tasks {
		ids[t.TaskID] = true
	}
	secondTaskID := out.Tasks[0].TaskID
	if !ids[firstTaskID] || !ids[secondTaskID] {
		t.Errorf("history ids = %v, want %s and %s", ids, firstTaskID, secondTaskID)
	}
}

func TestHeartbeatTimeoutMarksOfflineAndCloses(t *testing.T) {
	e := newTestEnv(t, WithHeartbeatTimeout(10*time.Second))
	op := e.dial("/ws/operator")
	readEvent(t, op) // snapshot

	dev := e.dial("/ws/device")
	e.registerDevice(t, dev, "dev-1", []string{"shell"}, "14", "Pixel 8")
	e.waitDevice("dev-1")
	// Consume initial dispatch-less state; heartbeat then advances time.
	e.sendHeartbeat(t, dev, "dev-1", "busy", "hb-1")
	eventually(t, "heartbeat recorded", func() bool {
		d, ok := e.reg.Get("dev-1")
		return ok && d.LastHeartbeat.Equal(e.clock.Now()) && d.Status == "busy" && d.LastTaskID == "hb-1"
	})

	// Still within timeout: no expiry.
	e.clock.Advance(5 * time.Second)
	e.hub.checkHeartbeats()
	if d, _ := e.reg.Get("dev-1"); !d.Online {
		t.Fatal("device marked offline before heartbeat timeout")
	}

	// Cross the timeout: device goes offline, event is broadcast, conn closes.
	e.clock.Advance(6 * time.Second)
	e.hub.checkHeartbeats()
	eventually(t, "device expired", func() bool {
		d, ok := e.reg.Get("dev-1")
		return ok && !d.Online && d.Status == "offline"
	})
	ev := waitForEvent(t, op, EventDeviceOffline)
	if ev.DeviceID != "dev-1" {
		t.Errorf("device_offline DeviceID = %q", ev.DeviceID)
	}
	eventually(t, "connection cleanup", func() bool {
		return e.hub.deviceConnFor("dev-1") == nil
	})
	_ = op.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	for {
		_, data, err := op.ReadMessage()
		if err != nil {
			break
		}
		var extra OperatorEvent
		if json.Unmarshal(data, &extra) == nil && extra.Type == EventDeviceOffline {
			t.Fatalf("duplicate device_offline event: %s", data)
		}
	}
	_ = dev.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := dev.ReadMessage(); err == nil {
		t.Fatal("expected heartbeat-expired connection to be closed")
	}

	// A fresh connection can re-register and come back online.
	dev2 := e.dial("/ws/device")
	e.registerDevice(t, dev2, "dev-1", []string{"shell"}, "14", "Pixel 8")
	eventually(t, "device re-online", func() bool {
		d, ok := e.reg.Get("dev-1")
		return ok && d.Online
	})
}

func TestDisconnectRequeuesInFlightAndLateResultIgnored(t *testing.T) {
	e := newTestEnv(t)
	op := e.dial("/ws/operator")
	readEvent(t, op) // snapshot

	dev := e.dial("/ws/device")
	e.registerDevice(t, dev, "dev-1", []string{"shell"}, "14", "Pixel 8")
	e.waitDevice("dev-1")

	_, t1 := e.createTask("dev-1", "shell", json.RawMessage(`{"cmd":"id"}`), 30)
	first := readEnvelope(t, dev, 2*time.Second)
	var tp1 protocol.TaskPayload
	if err := first.DecodePayload(&tp1); err != nil {
		t.Fatalf("decode first dispatch: %v", err)
	}
	if tp1.TaskId != t1 {
		t.Fatalf("first dispatched task = %q, want %q", tp1.TaskId, t1)
	}

	// Disconnect while the task is in flight; the task must return to pending.
	_ = dev.Close()
	eventually(t, "in-flight task requeued", func() bool {
		_, task := e.getTask(t1)
		return task.Status == taskqueue.StatusPending
	})

	// Reconnect: the same task_id is delivered again with a new msg_id.
	dev2 := e.dial("/ws/device")
	e.registerDevice(t, dev2, "dev-1", []string{"shell"}, "14", "Pixel 8")
	eventually(t, "device online again", func() bool {
		d, ok := e.reg.Get("dev-1")
		return ok && d.Online
	})
	second := readEnvelope(t, dev2, 2*time.Second)
	var tp2 protocol.TaskPayload
	if err := second.DecodePayload(&tp2); err != nil {
		t.Fatalf("decode redispatch: %v", err)
	}
	if tp2.TaskId != t1 {
		t.Fatalf("redelivered task = %q, want %q", tp2.TaskId, t1)
	}
	if second.MsgId == first.MsgId {
		t.Errorf("redelivery reused msg_id %q", second.MsgId)
	}
	_, task := e.getTask(t1)
	if task.Status != taskqueue.StatusDispatched || task.Attempts != 2 {
		t.Errorf("redelivered task record = %+v, want dispatched attempt 2", task)
	}

	e.sendResult(t, dev2, protocol.ResultPayload{
		TaskId: t1, Status: "ok", Data: []byte(`{"redelivered":true}`), ErrorCode: optional.Some(""),
	})
	eventually(t, "redelivered task completed", func() bool {
		_, task := e.getTask(t1)
		return task.Status == taskqueue.StatusCompleted
	})
	// A duplicate result is acknowledged idempotently without an error frame
	// or a new dispatch.
	e.sendResult(t, dev2, protocol.ResultPayload{
		TaskId: t1, Status: "ok", Data: []byte(`{"dup":true}`), ErrorCode: optional.Some(""),
	})
	ev := waitForEvent(t, op, EventTaskResult)
	if ev.TaskID != t1 {
		t.Errorf("task_result TaskID = %q", ev.TaskID)
	}
	_, after := e.getTask(t1)
	if after.Result == nil || string(after.Result.Data) != `{"redelivered":true}` {
		t.Errorf("duplicate result overwrote stored result: %+v", after.Result)
	}
}

func TestStaleTimedOutTaskReleasesDeviceSlot(t *testing.T) {
	e := newTestEnv(t, WithTimeoutGrace(5*time.Second))
	dev := e.dial("/ws/device")
	e.registerDevice(t, dev, "dev-1", []string{"shell"}, "14", "Pixel 8")
	e.waitDevice("dev-1")

	_, t1 := e.createTask("dev-1", "shell", json.RawMessage(`{}`), 10)
	readEnvelope(t, dev, 2*time.Second)
	_, t2 := e.createTask("dev-1", "shell", json.RawMessage(`{}`), 10)
	if _, task2 := e.getTask(t2); task2.Status != taskqueue.StatusPending {
		t.Fatalf("t2 status = %q, want pending", task2.Status)
	}

	e.clock.Advance(11 * time.Second)
	e.hub.sweep()
	if _, task1 := e.getTask(t1); task1.Status != taskqueue.StatusTimedOut {
		t.Fatalf("t1 status = %q, want timed_out", task1.Status)
	}
	if _, task2 := e.getTask(t2); task2.Status != taskqueue.StatusPending {
		t.Fatalf("t2 status = %q, want pending while t1 poisons slot", task2.Status)
	}

	// After the grace period the stale timed-out task is released and the next
	// task is dispatched without ever receiving a late result.
	e.clock.Advance(5 * time.Second)
	e.hub.sweep()
	env := readEnvelope(t, dev, 2*time.Second)
	var tp protocol.TaskPayload
	if err := env.DecodePayload(&tp); err != nil {
		t.Fatalf("decode t2 dispatch: %v", err)
	}
	if tp.TaskId != t2 {
		t.Fatalf("dispatched after grace = %q, want %q", tp.TaskId, t2)
	}
}

func TestDispatchWriteFailureRollsBack(t *testing.T) {
	e := newTestEnv(t)

	// Build a device connection whose underlying websocket is already closed so
	// writing the dispatch frame is guaranteed to fail.
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	serverConn := make(chan *websocket.Conn, 1)
	aux := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		serverConn <- conn
	}))
	defer aux.Close()
	clientConn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(aux.URL, "http"), nil)
	if err != nil {
		t.Fatalf("aux dial: %v", err)
	}
	defer clientConn.Close()
	conn := <-serverConn
	_ = conn.Close()

	e.reg.Register(protocol.RegisterPayload{DeviceId: "dev-1", Capabilities: []string{"shell"}, Model: "M"}, e.clock.Now())
	e.hub.mu.Lock()
	e.hub.deviceConns["dev-1"] = newDeviceConn(conn, nil)
	e.hub.mu.Unlock()

	_, tid := e.createTask("dev-1", "shell", json.RawMessage(`{}`), 10)
	_, task := e.getTask(tid)
	if task.Status != taskqueue.StatusPending || task.Attempts != 1 || task.DispatchMsgID != "" {
		t.Fatalf("task after write failure = %+v, want pending attempt 1", task)
	}

	// A healthy connection takes over and receives the same task again.
	dev2 := e.dial("/ws/device")
	e.registerDevice(t, dev2, "dev-1", []string{"shell"}, "14", "Pixel 8")
	env := readEnvelope(t, dev2, 2*time.Second)
	var tp protocol.TaskPayload
	if err := env.DecodePayload(&tp); err != nil {
		t.Fatalf("decode redispatch: %v", err)
	}
	if tp.TaskId != tid {
		t.Fatalf("redelivered after write failure = %q, want %q", tp.TaskId, tid)
	}
}

func TestPartialResultDoesNotFreeSlot(t *testing.T) {
	e := newTestEnv(t)
	op := e.dial("/ws/operator")
	readEvent(t, op) // snapshot

	dev := e.dial("/ws/device")
	e.registerDevice(t, dev, "dev-1", []string{"shell"}, "14", "Pixel 8")
	e.waitDevice("dev-1")

	_, t1 := e.createTask("dev-1", "shell", json.RawMessage(`{}`), 30)
	readEnvelope(t, dev, 2*time.Second)
	_, t2 := e.createTask("dev-1", "shell", json.RawMessage(`{}`), 30)

	partial := func(chunk string) {
		t.Helper()
		e.sendResult(t, dev, protocol.ResultPayload{
			TaskId: t1, Status: "partial", Data: []byte(`{"stream":"stdout","chunk":"` + chunk + `"}`),
			ErrorCode: optional.Some(""),
		})
	}
	partial("a")
	ev := waitForEvent(t, op, EventTaskPartial)
	if ev.TaskID != t1 || ev.Task == nil || ev.Task.Output != "a" {
		t.Fatalf("task_partial event = %+v", ev)
	}
	partial("b")
	eventually(t, "output accumulated", func() bool {
		_, task := e.getTask(t1)
		return task.Output == "ab" && task.Status == taskqueue.StatusDispatched
	})
	if _, task2 := e.getTask(t2); task2.Status != taskqueue.StatusPending {
		t.Fatalf("t2 status = %q, want pending while t1 in flight", task2.Status)
	}

	e.sendResult(t, dev, protocol.ResultPayload{
		TaskId: t1, Status: "ok", Data: []byte(`{"exit_code":0}`), ErrorCode: optional.Some(""),
	})
	env2 := readEnvelope(t, dev, 2*time.Second)
	var tp protocol.TaskPayload
	if err := env2.DecodePayload(&tp); err != nil {
		t.Fatalf("decode t2: %v", err)
	}
	if tp.TaskId != t2 {
		t.Fatalf("dispatched after completion = %q, want %q", tp.TaskId, t2)
	}
	_, task1 := e.getTask(t1)
	if task1.Status != taskqueue.StatusCompleted || task1.Output != "ab" {
		t.Fatalf("t1 = %+v", task1)
	}
}

func TestCancelTaskEndpoint(t *testing.T) {
	e := newTestEnv(t)
	op := e.dial("/ws/operator")
	readEvent(t, op) // snapshot

	dev := e.dial("/ws/device")
	e.registerDevice(t, dev, "dev-1", []string{"shell", "cancel"}, "14", "Pixel 8")
	e.waitDevice("dev-1")

	postCancel := func(id string) int {
		t.Helper()
		resp, err := http.Post(e.srv.URL+"/api/tasks/"+id+"/cancel", "application/json", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	// Pending task: cancelled, never dispatched.
	_, t1 := e.createTask("dev-1", "shell", json.RawMessage(`{}`), 30)
	readEnvelope(t, dev, 2*time.Second) // t1 dispatched
	_, t2 := e.createTask("dev-1", "shell", json.RawMessage(`{}`), 30)
	if status := postCancel(t2); status != http.StatusOK {
		t.Fatalf("cancel pending status = %d", status)
	}
	_, task2 := e.getTask(t2)
	if task2.Status != taskqueue.StatusCancelled {
		t.Fatalf("t2 = %+v, want cancelled", task2)
	}
	ev := waitForEvent(t, op, EventTaskCancelled)
	if ev.TaskID != t2 {
		t.Errorf("task_cancelled event TaskID = %q", ev.TaskID)
	}
	if status := postCancel(t2); status != http.StatusConflict {
		t.Fatalf("second cancel status = %d, want 409", status)
	}

	// Dispatched task: cancelled, slot freed, cancel task delivered, next task runs.
	_, t3 := e.createTask("dev-1", "shell", json.RawMessage(`{}`), 30)
	if status := postCancel(t1); status != http.StatusOK {
		t.Fatalf("cancel dispatched status = %d", status)
	}
	_, task1 := e.getTask(t1)
	if task1.Status != taskqueue.StatusCancelled {
		t.Fatalf("t1 = %+v, want cancelled", task1)
	}
	env := readEnvelope(t, dev, 2*time.Second)
	var tp protocol.TaskPayload
	if err := env.DecodePayload(&tp); err != nil {
		t.Fatalf("decode dispatch: %v", err)
	}
	if tp.TaskType != "cancel" || !strings.Contains(string(tp.Params), t1) {
		t.Fatalf("expected cancel task for %s, got %+v", t1, tp)
	}
	// Complete the cancel task; then t3 is dispatched.
	e.sendResult(t, dev, protocol.ResultPayload{
		TaskId: tp.TaskId, Status: "ok", Data: []byte(`{"cancelled":true}`), ErrorCode: optional.Some(""),
	})
	env2 := readEnvelope(t, dev, 2*time.Second)
	var tp2 protocol.TaskPayload
	if err := env2.DecodePayload(&tp2); err != nil {
		t.Fatalf("decode next dispatch: %v", err)
	}
	if tp2.TaskId != t3 {
		t.Fatalf("dispatched after cancel = %q, want %q", tp2.TaskId, t3)
	}

	// A late result for the cancelled task is acknowledged idempotently.
	e.sendResult(t, dev, protocol.ResultPayload{
		TaskId: t1, Status: "ok", Data: []byte(`{"late":true}`), ErrorCode: optional.Some(""),
	})
	eventually(t, "late result idempotent", func() bool {
		_, task := e.getTask(t1)
		return task.Status == taskqueue.StatusCancelled && task.Result == nil
	})

	if status := postCancel("missing"); status != http.StatusNotFound {
		t.Fatalf("cancel missing status = %d, want 404", status)
	}
}

func TestCancelTimedOutTask(t *testing.T) {
	e := newTestEnv(t)
	dev := e.dial("/ws/device")
	e.registerDevice(t, dev, "dev-1", []string{"shell", "cancel"}, "14", "Pixel")
	e.waitDevice("dev-1")

	_, t1 := e.createTask("dev-1", "shell", json.RawMessage(`{}`), 10)
	readEnvelope(t, dev, 2*time.Second) // t1 dispatched
	_, t2 := e.createTask("dev-1", "shell", json.RawMessage(`{}`), 10)

	e.clock.Advance(11 * time.Second)
	e.hub.sweep()
	if _, task1 := e.getTask(t1); task1.Status != taskqueue.StatusTimedOut {
		t.Fatalf("t1 status = %q, want timed_out", task1.Status)
	}
	if _, task2 := e.getTask(t2); task2.Status != taskqueue.StatusPending {
		t.Fatalf("t2 status = %q, want pending", task2.Status)
	}

	resp, err := http.Post(e.srv.URL+"/api/tasks/"+t1+"/cancel", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cancel timed_out status = %d, want 200", resp.StatusCode)
	}
	if _, task1 := e.getTask(t1); task1.Status != taskqueue.StatusCancelled {
		t.Fatalf("t1 status = %q, want cancelled", task1.Status)
	}

	env := readEnvelope(t, dev, 2*time.Second)
	var tp protocol.TaskPayload
	if err := env.DecodePayload(&tp); err != nil {
		t.Fatal(err)
	}
	if tp.TaskType != "cancel" || !strings.Contains(string(tp.Params), t1) {
		t.Fatalf("expected cancel task for timed-out task %s, got %+v", t1, tp)
	}
	e.sendResult(t, dev, protocol.ResultPayload{
		TaskId: tp.TaskId, Status: "ok", Data: []byte(`{"cancelled":true}`), ErrorCode: optional.Some(""),
	})
	env2 := readEnvelope(t, dev, 2*time.Second)
	var tp2 protocol.TaskPayload
	if err := env2.DecodePayload(&tp2); err != nil {
		t.Fatal(err)
	}
	if tp2.TaskId != t2 {
		t.Fatalf("dispatched after cancel = %q, want %q", tp2.TaskId, t2)
	}
}
