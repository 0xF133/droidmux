package tunnel

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"

	"github.com/gorilla/websocket"

	"droidmux/internal/httpx"
)

type ServerConfig struct {
	PublicAddr string // legacy single-route shorthand
	TunnelID   string
	Token      string
	Tunnels    []TunnelConfig
	Logger     *slog.Logger
}

type serverSession struct {
	mux       *streamMux
	done      chan struct{}
	closeOnce sync.Once
}

func newServerSession(conn *websocket.Conn, version int, log *slog.Logger) *serverSession {
	return &serverSession{mux: newStreamMux(conn, version, log), done: make(chan struct{})}
}

func (s *serverSession) close() {
	s.closeOnce.Do(func() {
		close(s.done)
		s.mux.closeAll()
		_ = s.mux.conn.Close()
	})
}

// Server exposes one or more public TCP listeners and forwards accepted
// connections to the matching tunnel client.
type Server struct {
	cfg       ServerConfig
	log       *slog.Logger
	upgrader  websocket.Upgrader
	closeOnce sync.Once

	routes []*tunnelRoute
	byID   map[string]*tunnelRoute
}

func NewServer(cfg ServerConfig) (*Server, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	specs := cfg.Tunnels
	if len(specs) == 0 {
		specs = []TunnelConfig{{TunnelID: cfg.TunnelID, PublicAddr: cfg.PublicAddr, Token: cfg.Token}}
	}
	s := &Server{
		cfg:      cfg,
		log:      cfg.Logger,
		upgrader: websocket.Upgrader{CheckOrigin: httpx.SameOrigin},
		byID:     make(map[string]*tunnelRoute),
	}
	for _, spec := range specs {
		tid := spec.TunnelID
		if tid == "" && len(specs) > 1 {
			s.closeRoutes()
			return nil, errors.New("tunnel: every route needs a non-empty tunnel_id")
		}
		if tid != "" {
			if _, exists := s.byID[tid]; exists {
				s.closeRoutes()
				return nil, fmt.Errorf("tunnel: duplicate tunnel_id %q", tid)
			}
		}
		publicAddr := spec.PublicAddr
		if publicAddr == "" {
			publicAddr = "127.0.0.1:0"
		}
		token := spec.Token
		if token == "" {
			token = cfg.Token
		}
		ln, err := net.Listen("tcp", publicAddr)
		if err != nil {
			s.closeRoutes()
			return nil, err
		}
		rt := &tunnelRoute{tunnelID: tid, token: token, ln: ln}
		s.routes = append(s.routes, rt)
		if tid != "" {
			s.byID[tid] = rt
		}
	}
	return s, nil
}

func (s *Server) closeRoutes() {
	for _, rt := range s.routes {
		_ = rt.ln.Close()
	}
}

func (s *Server) PublicAddr() net.Addr {
	if len(s.routes) == 0 {
		return nil
	}
	return s.routes[0].ln.Addr()
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+HandshakePath, s.handleWS)
	return mux
}

// Run accepts public TCP connections on all routes until ctx is cancelled or Close is called.
func (s *Server) Run(ctx context.Context) error {
	go func() {
		<-ctx.Done()
		_ = s.Close()
	}()
	var wg sync.WaitGroup
	errCh := make(chan error, len(s.routes))
	for _, rt := range s.routes {
		wg.Add(1)
		go func(route *tunnelRoute) {
			defer wg.Done()
			errCh <- s.acceptLoop(ctx, route)
		}(rt)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) Close() error {
	s.closeOnce.Do(func() {
		s.closeRoutes()
		var active []*serverSession
		for _, rt := range s.routes {
			rt.mu.Lock()
			if rt.active != nil {
				active = append(active, rt.active)
				rt.active = nil
			}
			rt.mu.Unlock()
		}
		for _, sess := range active {
			sess.close()
		}
	})
	return nil
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.log.Warn("tunnel upgrade failed", "err", err)
		return
	}
	conn.SetReadLimit(MaxFrameBytes + frameHeaderSize + 1024)

	var hello Hello
	if err := readJSONText(conn, &hello); err != nil {
		s.log.Warn("tunnel handshake read failed", "err", err)
		_ = conn.Close()
		return
	}
	route := s.routeFor(hello.TunnelID)
	if route == nil && len(s.routes) == 1 {
		route = s.routes[0]
	}
	negotiated := NegotiateVersion(hello.Version)
	ackVersion := negotiated
	if ackVersion == 0 {
		ackVersion = Version
	}
	if route == nil {
		_ = writeJSONText(conn, HelloAck{Version: ackVersion, OK: false, Error: "unknown tunnel_id"})
		_ = conn.Close()
		return
	}
	if reason := route.validateHello(hello); reason != "" {
		_ = writeJSONText(conn, HelloAck{Version: ackVersion, OK: false, Error: reason})
		_ = conn.Close()
		return
	}
	if err := writeJSONText(conn, HelloAck{Version: negotiated, OK: true}); err != nil {
		_ = conn.Close()
		return
	}

	sess := newServerSession(conn, negotiated, s.log)
	route.mu.Lock()
	old := route.active
	route.active = sess
	route.nextStream = 0
	route.mu.Unlock()
	if old != nil {
		old.close()
	}
	s.log.Info("tunnel registered", "tunnel_id", hello.TunnelID)

	setupReadDeadline(conn)
	go pingLoop(conn, sess.done)

	for {
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			break
		}
		if msgType != websocket.BinaryMessage {
			continue
		}
		frame, err := DecodeFrame(data)
		if err != nil {
			s.log.Warn("invalid tunnel frame", "err", err)
			break
		}
		switch frame.Type {
		case FrameData:
			sess.mux.deliver(frame.StreamID, frame.Payload)
		case FrameClose:
			sess.mux.closeStream(frame.StreamID, false)
		case FrameWindow:
			sess.mux.addCredit(frame.StreamID, frame.Payload)
		case FrameOpen:
			s.log.Warn("ignoring OPEN frame from tunnel client")
		}
	}

	sess.close()
	route.mu.Lock()
	if route.active == sess {
		route.active = nil
	}
	route.mu.Unlock()
}
