package ws

import (
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

type operatorConn struct {
	conn      *websocket.Conn
	send      chan []byte
	done      chan struct{}
	closeOnce sync.Once
}

func newOperatorConn(conn *websocket.Conn) *operatorConn {
	oc := &operatorConn{
		conn: conn,
		send: make(chan []byte, operatorSendBuffer),
		done: make(chan struct{}),
	}
	go oc.writeLoop()
	return oc
}

func (oc *operatorConn) writeLoop() {
	defer func() { _ = oc.conn.Close() }()
	ping := time.NewTicker(pingPeriod)
	defer ping.Stop()
	for {
		select {
		case <-oc.done:
			return
		case msg := <-oc.send:
			_ = oc.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := oc.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-ping.C:
			if err := oc.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(writeWait)); err != nil {
				return
			}
		}
	}
}

func (oc *operatorConn) trySend(data []byte) bool {
	select {
	case oc.send <- data:
		return true
	default:
		return false
	}
}

func (oc *operatorConn) close() {
	oc.closeOnce.Do(func() {
		close(oc.done)
		_ = oc.conn.Close()
	})
}

func (h *Hub) handleOperator(w http.ResponseWriter, r *http.Request) {
	role, ok := h.operatorRole(r, true)
	if !ok {
		h.recordAudit(AuditEntry{
			Actor: "anonymous", Action: "auth_failed", Remote: remoteHost(r.RemoteAddr), Detail: "GET /ws/operator",
		})
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	remote := remoteHost(r.RemoteAddr)
	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		h.log.Warn("operator upgrade failed", "err", err)
		return
	}
	conn.SetReadLimit(maxMessageSize)
	_ = conn.SetReadDeadline(time.Now().Add(pongWait))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(pongWait))
	})
	oc := newOperatorConn(conn)

	h.mu.Lock()
	h.operators[oc] = struct{}{}
	ev := OperatorEvent{Seq: h.eventSeq, Type: EventSnapshot, Devices: h.reg.List()}
	if data, err := json.Marshal(ev); err == nil {
		oc.trySend(data)
	}
	h.mu.Unlock()

	h.recordAudit(AuditEntry{Actor: role, Action: "operator_connect", Remote: remote})
	defer func() {
		h.mu.Lock()
		delete(h.operators, oc)
		h.mu.Unlock()
		oc.close()
		h.recordAudit(AuditEntry{Actor: role, Action: "operator_disconnect", Remote: remote})
	}()

	for {
		// Operator input is not used yet; consume frames to detect close.
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
	}
}

func (h *Hub) broadcast(ev OperatorEvent) {
	h.mu.Lock()
	h.eventSeq++
	ev.Seq = h.eventSeq
	data, err := json.Marshal(ev)
	if err != nil {
		h.mu.Unlock()
		h.log.Error("marshal operator event", "err", err)
		return
	}
	var slow []*operatorConn
	for oc := range h.operators {
		if !oc.trySend(data) {
			delete(h.operators, oc)
			slow = append(slow, oc)
		}
	}
	h.mu.Unlock()
	for _, oc := range slow {
		h.log.Warn("dropping slow operator connection")
		oc.close()
	}
}
