package tunnel

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	writeWait             = 10 * time.Second
	pingPeriod            = 30 * time.Second
	pongWait              = 60 * time.Second
	outboundControlBuffer = 64
	outboundDataBuffer    = 64
)

// ErrSessionClosed is returned when an operation targets a closed session.
var ErrSessionClosed = errors.New("tunnel: session closed")

type outFrame struct {
	typ     byte
	id      uint32
	payload []byte
}

// streamMux multiplexes TCP streams over one WebSocket. Version 2 uses
// per-stream credit windows and dedicated per-stream writers so a slow
// consumer cannot block the read loop or other streams.
type streamMux struct {
	conn    *websocket.Conn
	version int
	flow    bool
	log     *slog.Logger

	ctrlCh chan outFrame
	dataCh chan outFrame
	done   chan struct{}

	closeOnce sync.Once
	mu        sync.Mutex
	streams   map[uint32]*muxStream
}

func newStreamMux(conn *websocket.Conn, version int, log *slog.Logger) *streamMux {
	if log == nil {
		log = slog.Default()
	}
	m := &streamMux{
		conn:    conn,
		version: version,
		flow:    version >= 2,
		log:     log,
		ctrlCh:  make(chan outFrame, outboundControlBuffer),
		dataCh:  make(chan outFrame, outboundDataBuffer),
		done:    make(chan struct{}),
		streams: make(map[uint32]*muxStream),
	}
	go m.writeLoop()
	return m
}

func (m *streamMux) writeLoop() {
	for {
		// Control frames (OPEN/CLOSE/WINDOW) take priority over bulk DATA.
		select {
		case <-m.done:
			return
		case f := <-m.ctrlCh:
			if err := m.writeNow(f); err != nil {
				m.fail()
				return
			}
			continue
		default:
		}
		select {
		case <-m.done:
			return
		case f := <-m.ctrlCh:
			if err := m.writeNow(f); err != nil {
				m.fail()
				return
			}
		case f := <-m.dataCh:
			if err := m.writeNow(f); err != nil {
				m.fail()
				return
			}
		}
	}
}

func (m *streamMux) writeNow(f outFrame) error {
	if err := m.conn.SetWriteDeadline(time.Now().Add(writeWait)); err != nil {
		return err
	}
	return m.conn.WriteMessage(websocket.BinaryMessage, EncodeFrame(Frame{
		Type: f.typ, StreamID: f.id, Payload: f.payload,
	}))
}

func (m *streamMux) fail() {
	m.shutdown()
}

// send enqueues a frame without blocking the caller on socket writes.
func (m *streamMux) send(typ byte, id uint32, payload []byte, control bool) error {
	ch := m.dataCh
	if control {
		ch = m.ctrlCh
	}
	select {
	case <-m.done:
		return ErrSessionClosed
	case ch <- outFrame{typ: typ, id: id, payload: payload}:
		return nil
	}
}

func (m *streamMux) writeControl(typ byte, id uint32, payload []byte) error {
	return m.send(typ, id, payload, true)
}

func (m *streamMux) get(id uint32) *muxStream {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.streams[id]
}

func (m *streamMux) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.streams)
}

// openLocal registers a stream whose local TCP connection already exists.
// Server-side streams send OPEN to the client before any DATA frame.
func (m *streamMux) openLocal(id uint32, local net.Conn, sendOpen bool) (*muxStream, bool) {
	s := newMuxStream(m, id, local)
	m.mu.Lock()
	if _, exists := m.streams[id]; exists || len(m.streams) >= MaxStreams {
		m.mu.Unlock()
		s.finish(false)
		return nil, false
	}
	m.streams[id] = s
	m.mu.Unlock()
	if sendOpen {
		if err := m.writeControl(FrameOpen, id, nil); err != nil {
			m.closeStream(id, false)
			return nil, false
		}
	}
	s.start()
	return s, true
}

func (m *streamMux) removeStream(id uint32, s *muxStream) {
	m.mu.Lock()
	if m.streams[id] == s {
		delete(m.streams, id)
	}
	m.mu.Unlock()
}

// closeStream tears down a stream and optionally notifies the peer.
func (m *streamMux) closeStream(id uint32, notify bool) {
	s := m.get(id)
	if s == nil {
		if notify {
			_ = m.writeControl(FrameClose, id, nil)
		}
		return
	}
	s.finish(notify)
}

func (m *streamMux) deliver(id uint32, payload []byte) {
	s := m.get(id)
	if s == nil {
		return
	}
	if !s.deliver(payload) {
		m.closeStream(id, true)
	}
}

func (m *streamMux) addCredit(id uint32, payload []byte) {
	if !m.flow {
		return
	}
	n, err := DecodeWindow(payload)
	if err != nil {
		m.closeStream(id, true)
		return
	}
	if s := m.get(id); s != nil {
		s.addCredit(n)
	}
}

func (m *streamMux) shutdown() {
	m.closeOnce.Do(func() {
		close(m.done)
		_ = m.conn.Close()
		m.mu.Lock()
		streams := m.streams
		m.streams = make(map[uint32]*muxStream)
		m.mu.Unlock()
		for _, s := range streams {
			s.finish(false)
		}
	})
}

func (m *streamMux) closeAll() {
	m.shutdown()
}

type muxStream struct {
	mux   *streamMux
	id    uint32
	local net.Conn
	done  chan struct{}
	once  sync.Once

	mu         sync.Mutex
	cond       *sync.Cond
	closed     bool
	sendWindow int64
	inChunks   [][]byte
	inBytes    int
}

func newMuxStream(m *streamMux, id uint32, local net.Conn) *muxStream {
	s := &muxStream{
		mux: m, id: id, local: local, done: make(chan struct{}),
		sendWindow: DefaultWindow,
	}
	s.cond = sync.NewCond(&s.mu)
	return s
}

func (s *muxStream) start() {
	go s.pumpLocal()
	go s.localWriter()
}

// waitCredit waits until the peer has granted send credit and returns how
// many bytes may be read and sent in one chunk.
func (s *muxStream) waitCredit() (int, bool) {
	if !s.mux.flow {
		s.mu.Lock()
		defer s.mu.Unlock()
		return MaxDataChunk, !s.closed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for !s.closed && s.sendWindow <= 0 {
		s.cond.Wait()
	}
	if s.closed {
		return 0, false
	}
	n := int64(MaxDataChunk)
	if s.sendWindow < n {
		n = s.sendWindow
	}
	return int(n), true
}

func (s *muxStream) consumeCredit(n int) {
	if !s.mux.flow {
		return
	}
	s.mu.Lock()
	s.sendWindow -= int64(n)
	if s.sendWindow < 0 {
		s.sendWindow = 0
	}
	s.mu.Unlock()
}

func (s *muxStream) addCredit(n int) {
	s.mu.Lock()
	s.sendWindow += int64(n)
	s.cond.Broadcast()
	s.mu.Unlock()
}

func (s *muxStream) pumpLocal() {
	buf := make([]byte, MaxDataChunk)
	for {
		want, ok := s.waitCredit()
		if !ok {
			return
		}
		if want > len(buf) {
			want = len(buf)
		}
		n, err := s.local.Read(buf[:want])
		if n > 0 {
			s.consumeCredit(n)
			payload := append([]byte(nil), buf[:n]...)
			if err := s.mux.send(FrameData, s.id, payload, false); err != nil {
				return
			}
		}
		if err != nil {
			s.finish(true)
			return
		}
	}
}

// deliver queues inbound data for the stream writer. In v2 the queued bytes
// are bounded by the advertised window; a peer exceeding it is disconnected
// from that stream.
func (s *muxStream) deliver(payload []byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return true
	}
	if s.mux.flow && s.inBytes+len(payload) > DefaultWindow {
		return false
	}
	if len(payload) == 0 {
		return true
	}
	s.inChunks = append(s.inChunks, append([]byte(nil), payload...))
	s.inBytes += len(payload)
	s.cond.Signal()
	return true
}

func (s *muxStream) nextChunk() ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for !s.closed && len(s.inChunks) == 0 {
		s.cond.Wait()
	}
	if s.closed {
		return nil, false
	}
	chunk := s.inChunks[0]
	s.inChunks = s.inChunks[1:]
	s.inBytes -= len(chunk)
	return chunk, true
}

func (s *muxStream) localWriter() {
	for {
		chunk, ok := s.nextChunk()
		if !ok {
			return
		}
		total := len(chunk)
		for len(chunk) > 0 {
			n, err := s.local.Write(chunk)
			if err != nil {
				s.finish(true)
				return
			}
			if n == 0 {
				s.finish(true)
				return
			}
			chunk = chunk[n:]
		}
		if s.mux.flow {
			if err := s.mux.writeControl(FrameWindow, s.id, EncodeWindow(total)); err != nil {
				return
			}
		}
	}
}

func (s *muxStream) finish(notify bool) {
	s.once.Do(func() {
		s.mu.Lock()
		s.closed = true
		s.inChunks = nil
		s.inBytes = 0
		s.cond.Broadcast()
		s.mu.Unlock()
		close(s.done)
		_ = s.local.Close()
		s.mux.removeStream(s.id, s)
		if notify {
			_ = s.mux.writeControl(FrameClose, s.id, nil)
		}
	})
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
