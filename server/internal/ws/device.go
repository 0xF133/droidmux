package ws

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"droidmux/internal/id"
	"droidmux/protocol"
	"droidmux/server/internal/taskqueue"
)

type deviceConn struct {
	conn      *websocket.Conn
	codec     *protocol.Codec
	remote    string
	writeMu   sync.Mutex
	done      chan struct{}
	closeOnce sync.Once
}

func newDeviceConn(conn *websocket.Conn, codec *protocol.Codec) *deviceConn {
	return &deviceConn{conn: conn, codec: codec, done: make(chan struct{})}
}

func (dc *deviceConn) writeEnvelope(env *protocol.Envelope) error {
	codec := dc.codec
	if codec == nil {
		codec = protocol.PlaintextCodec()
	}
	data, err := codec.Encode(env)
	if err != nil {
		return err
	}
	dc.writeMu.Lock()
	defer dc.writeMu.Unlock()
	if err := dc.conn.SetWriteDeadline(time.Now().Add(writeWait)); err != nil {
		return err
	}
	return dc.conn.WriteMessage(websocket.BinaryMessage, data)
}

func (dc *deviceConn) sendError(relatedMsgID, code, message string, now time.Time) {
	payload, err := protocol.MarshalPayload(&protocol.ErrorPayload{
		Code:         code,
		MessageText:  message,
		RelatedMsgId: relatedMsgID,
	})
	if err != nil {
		return
	}
	_ = dc.writeEnvelope(&protocol.Envelope{
		Version:   protocol.CurrentVersion,
		MsgId:     id.New(),
		Type:      protocol.TypeError,
		Timestamp: now.Unix(),
		Payload:   payload,
	})
}

func (dc *deviceConn) close() {
	dc.closeOnce.Do(func() {
		close(dc.done)
		_ = dc.conn.Close()
	})
}

func (dc *deviceConn) isClosed() bool {
	select {
	case <-dc.done:
		return true
	default:
		return false
	}
}

// pingLoop keeps the WebSocket alive and detects half-open connections.
func (dc *deviceConn) pingLoop() {
	ticker := time.NewTicker(pingPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-dc.done:
			return
		case <-ticker.C:
			if err := dc.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(writeWait)); err != nil {
				dc.close()
				return
			}
		}
	}
}

func (h *Hub) handleDevice(w http.ResponseWriter, r *http.Request) {
	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		h.log.Warn("device upgrade failed", "err", err)
		return
	}
	conn.SetReadLimit(maxMessageSize)
	_ = conn.SetReadDeadline(time.Now().Add(pongWait))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(pongWait))
	})
	dc := newDeviceConn(conn, h.codec)
	dc.remote = remoteHost(r.RemoteAddr)
	go dc.pingLoop()

	var deviceID string
	defer h.cleanupDevice(dc, &deviceID)

	for {
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if dc.isClosed() {
			return
		}
		if msgType != websocket.TextMessage && msgType != websocket.BinaryMessage {
			continue
		}

		env, err := h.codec.Decode(data)
		if err != nil {
			if protocol.IsIgnorable(err) {
				h.log.Warn("ignoring device message", "device_id", deviceID, "err", err)
				continue
			}
			h.log.Warn("invalid device message, closing connection", "device_id", deviceID, "err", err)
			_ = conn.WriteControl(
				websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseProtocolError, "invalid message"),
				time.Now().Add(writeWait),
			)
			return
		}

		if err := h.replay.Check(env.MsgId, time.Unix(env.Timestamp, 0), h.now()); err != nil {
			action := "message_replayed"
			if errors.Is(err, protocol.ErrStale) {
				action = "message_stale"
			}
			h.log.Warn("rejected device message", "device_id", deviceID, "type", env.Type, "err", err)
			h.recordAudit(AuditEntry{
				Actor: "device", Action: action, DeviceID: deviceID, Remote: dc.remote, Detail: err.Error(),
			})
			continue
		}

		switch env.Type {
		case protocol.TypeRegister:
			if !h.handleRegister(dc, &deviceID, env) {
				return
			}
		case protocol.TypeHeartbeat:
			h.handleHeartbeat(dc, deviceID, env)
		case protocol.TypeResult:
			h.handleResult(dc, deviceID, env)
		case protocol.TypeError:
			h.handleErrorMessage(env)
		case protocol.TypeSessionData:
			var p protocol.SessionDataPayload
			if err := env.DecodePayload(&p); err != nil {
				h.log.Warn("invalid session_data payload", "err", err)
				continue
			}
			h.handleDeviceSessionData(deviceID, p)
		case protocol.TypeSessionClose:
			var p protocol.SessionClosePayload
			if err := env.DecodePayload(&p); err != nil {
				h.log.Warn("invalid session_close payload", "err", err)
				continue
			}
			h.handleDeviceSessionClose(deviceID, p)
		default:
			h.log.Warn("ignoring unexpected device message type", "device_id", deviceID, "type", env.Type)
		}
	}
}

func (h *Hub) cleanupDevice(dc *deviceConn, deviceID *string) {
	h.mu.Lock()
	current := *deviceID != "" && h.deviceConns[*deviceID] == dc
	if current {
		delete(h.deviceConns, *deviceID)
	}
	h.mu.Unlock()

	h.closeTerminalsForConn(dc, "device disconnected")
	dc.close()
	if current {
		if released, ok := h.q.RequeueInFlight(*deviceID, h.now()); ok {
			h.log.Info("requeued in-flight task after disconnect", "device_id", *deviceID)
			if released.Status == taskqueue.StatusTimedOut {
				h.recordTask(released)
			}
		}
		if d, ok := h.reg.SetOfflineIfOnline(*deviceID); ok {
			h.recordAudit(AuditEntry{Actor: "device", Action: "device_offline", DeviceID: d.DeviceID, Remote: dc.remote, Detail: "disconnect"})
			h.broadcast(OperatorEvent{Type: EventDeviceOffline, DeviceID: d.DeviceID, Device: &d})
		}
	}
}

// handleRegister returns false when the connection must be closed.
func (h *Hub) handleRegister(dc *deviceConn, deviceID *string, env *protocol.Envelope) bool {
	var p protocol.RegisterPayload
	if err := env.DecodePayload(&p); err != nil {
		h.log.Warn("invalid register payload", "err", err)
		return true
	}
	if len(h.deviceTokens) > 0 {
		expected, ok := h.deviceTokens[p.DeviceId]
		if !ok || subtle.ConstantTimeCompare([]byte(p.DeviceToken), []byte(expected)) != 1 {
			h.recordAudit(AuditEntry{
				Actor: "device", Action: "device_auth_failed", DeviceID: p.DeviceId,
				Remote: dc.remote, Detail: "invalid device_token",
			})
			dc.sendError(env.MsgId, "E_UNAUTHORIZED", "invalid device_token", h.now())
			return false
		}
	}
	if *deviceID != "" {
		dc.sendError(env.MsgId, "E_ALREADY_REGISTERED", "device already registered on this connection", h.now())
		return true
	}
	*deviceID = p.DeviceId
	h.attachDevice(*deviceID, dc)
	// A reconnecting device might have an in-flight task from its previous
	// connection; put it back to pending so this connection can run it.
	if released, ok := h.q.RequeueInFlight(*deviceID, h.now()); ok && released.Status == taskqueue.StatusTimedOut {
		h.recordTask(released)
	}
	d := h.reg.Register(p, h.now())
	h.log.Info("device registered", "device_id", d.DeviceID, "model", d.Model)
	h.recordAudit(AuditEntry{
		Actor: "device", Action: "device_register", DeviceID: d.DeviceID,
		Remote: dc.remote, Detail: d.Model + " android " + d.AndroidVersion,
	})
	h.broadcast(OperatorEvent{Type: EventDeviceOnline, DeviceID: d.DeviceID, Device: &d})
	h.dispatchNext(*deviceID)
	return true
}

func (h *Hub) handleHeartbeat(dc *deviceConn, deviceID string, env *protocol.Envelope) {
	if dc.isClosed() {
		return
	}
	var p protocol.HeartbeatPayload
	if err := env.DecodePayload(&p); err != nil {
		h.log.Warn("invalid heartbeat payload", "err", err)
		return
	}
	if deviceID == "" || p.DeviceId != deviceID {
		dc.sendError(env.MsgId, "E_NOT_REGISTERED", "device must register first", h.now())
		return
	}
	// Any valid message proves the peer is alive; keep the ping/pong timeout
	// from firing during long client-side scheduling delays.
	_ = dc.conn.SetReadDeadline(time.Now().Add(pongWait))
	d, ok := h.reg.Heartbeat(p, h.now())
	if !ok {
		dc.sendError(env.MsgId, "E_NOT_REGISTERED", "unknown device", h.now())
		return
	}
	h.broadcast(OperatorEvent{Type: EventHeartbeat, DeviceID: d.DeviceID, Device: &d})
	h.dispatchNext(deviceID)
}

func (h *Hub) handleResult(dc *deviceConn, deviceID string, env *protocol.Envelope) {
	var p protocol.ResultPayload
	if err := env.DecodePayload(&p); err != nil {
		h.log.Warn("invalid result payload", "err", err)
		return
	}
	if deviceID == "" {
		dc.sendError(env.MsgId, "E_NOT_REGISTERED", "device must register first", h.now())
		return
	}
	t0, ok := h.q.Get(p.TaskId)
	if !ok || t0.DeviceID != deviceID {
		dc.sendError(env.MsgId, "E_UNKNOWN_TASK", "unknown task for device", h.now())
		return
	}
	if p.Status == "partial" {
		if t, ok := h.q.AppendPartial(p, h.now()); ok {
			taskCopy := t
			h.broadcast(OperatorEvent{
				Type:     EventTaskPartial,
				DeviceID: t.DeviceID,
				TaskID:   t.TaskID,
				Task:     &taskCopy,
			})
		}
		return
	}
	t, ok := h.q.Complete(p, h.now())
	if ok && t.Status.Terminal() {
		h.recordTask(t)
	}
	if !ok {
		// Duplicate or late result for a terminal task: acknowledge idempotently.
		switch t0.Status {
		case taskqueue.StatusCompleted, taskqueue.StatusFailed, taskqueue.StatusTimedOut, taskqueue.StatusCancelled:
			return
		}
		dc.sendError(env.MsgId, "E_UNKNOWN_TASK", "task not in flight", h.now())
		return
	}
	taskCopy := t
	var resCopy *protocol.ResultPayload
	if t.Result != nil {
		res := *t.Result
		resCopy = &res
	}
	h.broadcast(OperatorEvent{
		Type:     EventTaskResult,
		DeviceID: t.DeviceID,
		TaskID:   t.TaskID,
		Task:     &taskCopy,
		Result:   resCopy,
	})
	h.dispatchNext(t.DeviceID)
}

func (h *Hub) handleErrorMessage(env *protocol.Envelope) {
	var p protocol.ErrorPayload
	if err := env.DecodePayload(&p); err != nil {
		h.log.Warn("invalid error payload", "err", err)
		return
	}
	if t, ok := h.q.FailByMsgID(p.RelatedMsgId, p.Code, p.MessageText, h.now()); ok {
		if t.Status.Terminal() {
			h.recordTask(t)
		}
		h.dispatchNext(t.DeviceID)
	}
}

func (h *Hub) attachDevice(deviceID string, dc *deviceConn) *deviceConn {
	h.mu.Lock()
	old := h.deviceConns[deviceID]
	h.deviceConns[deviceID] = dc
	h.mu.Unlock()
	if old != nil && old != dc {
		old.close()
	}
	return old
}

func (h *Hub) deviceConnFor(deviceID string) *deviceConn {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.deviceConns[deviceID]
}

func (h *Hub) dispatchNext(deviceID string) {
	dc := h.deviceConnFor(deviceID)
	if dc == nil {
		return
	}
	canRun := func(taskType string) bool { return h.reg.Supports(deviceID, taskType) }
	msgID := id.New()
	now := h.now()
	task, ok := h.q.ClaimNext(deviceID, msgID, now, canRun)
	if !ok {
		return
	}
	payload, err := protocol.MarshalPayload(&protocol.TaskPayload{
		TaskId:   task.TaskID,
		TaskType: task.TaskType,
		Params:   []byte(task.Params),
		Timeout:  int32(task.Timeout),
	})
	if err != nil {
		h.log.Error("marshal task payload", "task_id", task.TaskID, "err", err)
		if failed, ok := h.q.FailDispatch(task.TaskID, "E_MARSHAL", err.Error(), now); ok && failed.Status.Terminal() {
			h.recordTask(failed)
		}
		return
	}
	env := &protocol.Envelope{
		Version:   protocol.CurrentVersion,
		MsgId:     msgID,
		Type:      protocol.TypeTask,
		Timestamp: now.Unix(),
		Payload:   payload,
	}
	if err := dc.writeEnvelope(env); err != nil {
		h.log.Warn("dispatch write failed", "device_id", deviceID, "task_id", task.TaskID, "err", err)
		if failed, ok := h.q.FailDispatch(task.TaskID, "E_DISPATCH", err.Error(), now); ok && failed.Status.Terminal() {
			h.recordTask(failed)
		}
		dc.close()
		return
	}
	taskCopy := task
	h.broadcast(OperatorEvent{
		Type:     EventTaskDispatched,
		DeviceID: deviceID,
		TaskID:   task.TaskID,
		Task:     &taskCopy,
	})
}
