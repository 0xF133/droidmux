package tunnel

import (
	"encoding/json"
	"net"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	writeWait       = 10 * time.Second
	pingPeriod      = 30 * time.Second
	pongWait        = 60 * time.Second
	readBufferBytes = 32 * 1024
)

type streamMux struct {
	conn *websocket.Conn

	writeMu sync.Mutex
	mu      sync.Mutex
	streams map[uint32]net.Conn
}

func newStreamMux(conn *websocket.Conn) *streamMux {
	return &streamMux{conn: conn, streams: make(map[uint32]net.Conn)}
}

func (m *streamMux) writeFrame(typ byte, id uint32, payload []byte) error {
	frame := EncodeFrame(Frame{Type: typ, StreamID: id, Payload: payload})
	m.writeMu.Lock()
	defer m.writeMu.Unlock()
	if err := m.conn.SetWriteDeadline(time.Now().Add(writeWait)); err != nil {
		return err
	}
	return m.conn.WriteMessage(websocket.BinaryMessage, frame)
}

func (m *streamMux) add(id uint32, conn net.Conn) {
	m.mu.Lock()
	old := m.streams[id]
	m.streams[id] = conn
	m.mu.Unlock()
	if old != nil && old != conn {
		_ = old.Close()
	}
}

func (m *streamMux) get(id uint32) net.Conn {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.streams[id]
}

func (m *streamMux) closeStream(id uint32) {
	m.mu.Lock()
	conn := m.streams[id]
	delete(m.streams, id)
	m.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

func (m *streamMux) closeAll() {
	m.mu.Lock()
	streams := m.streams
	m.streams = make(map[uint32]net.Conn)
	m.mu.Unlock()
	for _, conn := range streams {
		_ = conn.Close()
	}
}

// pump forwards bytes read from local to tunnel DATA frames until local
// closes or fails, then emits CLOSE.
func (m *streamMux) pump(id uint32, local net.Conn, done <-chan struct{}) {
	buf := make([]byte, readBufferBytes)
	for {
		n, err := local.Read(buf)
		if n > 0 {
			if werr := m.writeFrame(FrameData, id, buf[:n]); werr != nil {
				m.closeStream(id)
				return
			}
		}
		if err != nil {
			_ = m.writeFrame(FrameClose, id, nil)
			m.closeStream(id)
			return
		}
		select {
		case <-done:
			m.closeStream(id)
			return
		default:
		}
	}
}

func setupReadDeadline(conn *websocket.Conn) {
	_ = conn.SetReadDeadline(time.Now().Add(pongWait))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(pongWait))
	})
}

func pingLoop(conn *websocket.Conn, done <-chan struct{}) {
	ticker := time.NewTicker(pingPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			if err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(writeWait)); err != nil {
				_ = conn.Close()
				return
			}
		}
	}
}

func writeJSONText(conn *websocket.Conn, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err := conn.SetWriteDeadline(time.Now().Add(writeWait)); err != nil {
		return err
	}
	return conn.WriteMessage(websocket.TextMessage, data)
}

func readJSONText(conn *websocket.Conn, v any) error {
	if err := conn.SetReadDeadline(time.Now().Add(writeWait)); err != nil {
		return err
	}
	msgType, data, err := conn.ReadMessage()
	if err != nil {
		return err
	}
	if msgType != websocket.TextMessage {
		return ErrInvalidFrame
	}
	return json.Unmarshal(data, v)
}
