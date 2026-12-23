package ws

import (
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"droidmux/internal/id"
	"droidmux/protocol"
)

const (
	defaultTerminalIdleTimeout = 10 * time.Minute
	defaultTerminalCols        = 120
	defaultTerminalRows        = 40
	maxTerminalCols            = 300
	maxTerminalRows            = 100
	terminalMaxInputBytes      = 64 << 10
	terminalSendBuffer         = 64
)

type terminalSession struct {
	h        *Hub
	id       string
	deviceID string
	actor    string
	remote   string
	dc       *deviceConn
	conn     *websocket.Conn
	send     chan []byte
	done     chan struct{}
	once     sync.Once

	bytesIn  atomic.Int64
	bytesOut atomic.Int64

	idle      time.Duration
	idleMu    sync.Mutex
	idleTimer *time.Timer
}

func terminalSize(r *http.Request) (int, int) {
	cols := defaultTerminalCols
	rows := defaultTerminalRows
	if v, err := strconv.Atoi(r.URL.Query().Get("cols")); err == nil && v > 0 {
		cols = v
	}
	if v, err := strconv.Atoi(r.URL.Query().Get("rows")); err == nil && v > 0 {
		rows = v
	}
	if cols < 20 {
		cols = 20
	}
	if cols > maxTerminalCols {
		cols = maxTerminalCols
	}
	if rows < 5 {
		rows = 5
	}
	if rows > maxTerminalRows {
		rows = maxTerminalRows
	}
	return cols, rows
}

func (h *Hub) handleOperatorTerminal(w http.ResponseWriter, r *http.Request) {
	role, ok := h.operatorRole(r, true)
	if !ok {
		h.recordAudit(AuditEntry{
			Actor: "anonymous", Action: "auth_failed", Remote: remoteHost(r.RemoteAddr),
			Detail: "GET /ws/operator/terminal",
		})
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !h.hasPermission(role, permTerminal) {
		h.recordAudit(AuditEntry{
			Actor: role, Action: "auth_forbidden", Remote: remoteHost(r.RemoteAddr),
			Detail: "GET /ws/operator/terminal",
		})
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	deviceID := r.URL.Query().Get("device_id")
	if deviceID == "" {
		writeJSONError(w, http.StatusBadRequest, "device_id is required")
		return
	}
	if _, ok := h.reg.Get(deviceID); !ok {
		writeJSONError(w, http.StatusNotFound, "device not found")
		return
	}
	d, _ := h.reg.Get(deviceID)
	if !d.Online {
		writeJSONError(w, http.StatusConflict, "device offline")
		return
	}
	if !h.reg.Supports(deviceID, "terminal") {
		writeJSONError(w, http.StatusConflict, "device does not support terminal")
		return
	}
	dc := h.deviceConnFor(deviceID)
	if dc == nil {
		writeJSONError(w, http.StatusConflict, "device not connected")
		return
	}
	h.termMu.Lock()
	_, busy := h.deviceTerm[deviceID]
	h.termMu.Unlock()
	if busy {
		writeJSONError(w, http.StatusConflict, "device already has an active terminal session")
		return
	}

	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		h.log.Warn("terminal upgrade failed", "err", err)
		return
	}
	conn.SetReadLimit(terminalMaxInputBytes + 1024)
	_ = conn.SetReadDeadline(time.Now().Add(pongWait))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(pongWait))
	})

	cols, rows := terminalSize(r)
	sessionID := id.New()
	ts := &terminalSession{
		h: h, id: sessionID, deviceID: deviceID, actor: role, remote: remoteHost(r.RemoteAddr),
		dc: dc, conn: conn, send: make(chan []byte, terminalSendBuffer), done: make(chan struct{}),
		idle: h.terminalIdle,
	}
	h.termMu.Lock()
	if _, exists := h.deviceTerm[deviceID]; exists {
		h.termMu.Unlock()
		_ = conn.Close()
		return
	}
	h.termSessions[sessionID] = ts
	h.deviceTerm[deviceID] = sessionID
	h.termMu.Unlock()

	ts.start()
	if err := h.writeDeviceSession(dc, protocol.TypeSessionOpen, &protocol.SessionOpenPayload{
		SessionId: sessionID, Kind: "shell", Cols: int32(cols), Rows: int32(rows),
	}); err != nil {
		h.log.Warn("terminal session_open send failed", "device_id", deviceID, "err", err)
		ts.close("device write failed", false)
		return
	}
	h.recordAudit(AuditEntry{
		Actor: role, Action: "terminal_open", DeviceID: deviceID, Remote: remoteHost(r.RemoteAddr),
		Detail: "session=" + sessionID,
	})

	for {
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			ts.close("operator closed", true)
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(pongWait))
		if msgType != websocket.BinaryMessage {
			continue
		}
		if len(data) == 0 {
			continue
		}
		if len(data) > terminalMaxInputBytes {
			ts.close("input too large", true)
			return
		}
		ts.touch()
		if err := h.writeDeviceSession(ts.dc, protocol.TypeSessionData, &protocol.SessionDataPayload{
			SessionId: sessionID, Data: data,
		}); err != nil {
			ts.close("device write failed", true)
			return
		}
		ts.bytesIn.Add(int64(len(data)))
	}
}

func (ts *terminalSession) start() {
	if ts.idle > 0 {
		ts.idleMu.Lock()
		ts.idleTimer = time.AfterFunc(ts.idle, func() { ts.close("idle timeout", true) })
		ts.idleMu.Unlock()
	}
	go ts.writeLoop()
}

func (ts *terminalSession) touch() {
	if ts.idle <= 0 {
		return
	}
	ts.idleMu.Lock()
	if ts.idleTimer != nil {
		ts.idleTimer.Reset(ts.idle)
	}
	ts.idleMu.Unlock()
}

func (ts *terminalSession) writeLoop() {
	ping := time.NewTicker(pingPeriod)
	defer ping.Stop()
	for {
		select {
		case <-ts.done:
			return
		case data := <-ts.send:
			_ = ts.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := ts.conn.WriteMessage(websocket.BinaryMessage, data); err != nil {
				ts.close("operator write failed", true)
				return
			}
		case <-ping.C:
			if err := ts.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(writeWait)); err != nil {
				ts.close("operator ping failed", true)
				return
			}
		}
	}
}

func (ts *terminalSession) deliver(data []byte) {
	if len(data) == 0 {
		return
	}
	cp := append([]byte(nil), data...)
	select {
	case <-ts.done:
		return
	case ts.send <- cp:
		ts.bytesOut.Add(int64(len(cp)))
		ts.touch()
	default:
		ts.close("operator too slow", true)
	}
}

// close tears down the session, optionally notifying the device, and records
// the terminal_close audit event.
func (ts *terminalSession) close(reason string, notifyDevice bool) {
	ts.once.Do(func() {
		ts.idleMu.Lock()
		if ts.idleTimer != nil {
			ts.idleTimer.Stop()
		}
		ts.idleMu.Unlock()
		close(ts.done)
		_ = ts.conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
			time.Now().Add(writeWait))
		_ = ts.conn.Close()
		if notifyDevice {
			_ = ts.h.writeDeviceSession(ts.dc, protocol.TypeSessionClose, &protocol.SessionClosePayload{
				SessionId: ts.id, Reason: reason,
			})
		}
		ts.h.removeTerminal(ts)
		ts.h.recordAudit(AuditEntry{
			Actor: ts.actor, Action: "terminal_close", DeviceID: ts.deviceID, Remote: ts.remote,
			Detail: fmt.Sprintf("session=%s reason=%s in=%d out=%d", ts.id, reason, ts.bytesIn.Load(), ts.bytesOut.Load()),
		})
	})
}

func (h *Hub) removeTerminal(ts *terminalSession) {
	h.termMu.Lock()
	if h.termSessions[ts.id] == ts {
		delete(h.termSessions, ts.id)
	}
	if h.deviceTerm[ts.deviceID] == ts.id {
		delete(h.deviceTerm, ts.deviceID)
	}
	h.termMu.Unlock()
}

func (h *Hub) terminalByID(sessionID string) *terminalSession {
	h.termMu.Lock()
	defer h.termMu.Unlock()
	return h.termSessions[sessionID]
}

func (h *Hub) handleDeviceSessionData(deviceID string, p protocol.SessionDataPayload) {
	ts := h.terminalByID(p.SessionId)
	if ts == nil || ts.deviceID != deviceID {
		return
	}
	ts.deliver(p.Data)
}

func (h *Hub) handleDeviceSessionClose(deviceID string, p protocol.SessionClosePayload) {
	ts := h.terminalByID(p.SessionId)
	if ts == nil || ts.deviceID != deviceID {
		return
	}
	ts.close(fmt.Sprintf("device closed: %s (exit=%d)", p.Reason, p.ExitCode), false)
}

func (h *Hub) closeTerminalsForConn(dc *deviceConn, reason string) {
	h.termMu.Lock()
	var matches []*terminalSession
	for _, ts := range h.termSessions {
		if ts.dc == dc {
			matches = append(matches, ts)
		}
	}
	h.termMu.Unlock()
	for _, ts := range matches {
		ts.close(reason, false)
	}
}

func (h *Hub) writeDeviceSession(dc *deviceConn, msgType protocol.MessageType, payload any) error {
	raw, err := protocol.MarshalPayload(payload)
	if err != nil {
		return err
	}
	return dc.writeEnvelope(&protocol.Envelope{
		Version:   protocol.CurrentVersion,
		MsgId:     id.New(),
		Type:      msgType,
		Timestamp: h.now().Unix(),
		Payload:   raw,
	})
}
