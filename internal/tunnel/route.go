package tunnel

import (
	"context"
	"crypto/subtle"
	"errors"
	"net"
	"sync"
)

// TunnelConfig describes one public TCP listener routed to a tunnel client.
type TunnelConfig struct {
	TunnelID   string
	PublicAddr string
	Token      string
}

type tunnelRoute struct {
	tunnelID string
	token    string
	ln       net.Listener

	mu         sync.Mutex
	active     *serverSession
	nextStream uint32
}

func (s *Server) PublicAddrFor(tunnelID string) (net.Addr, bool) {
	rt := s.routeFor(tunnelID)
	if rt == nil {
		return nil, false
	}
	return rt.ln.Addr(), true
}

func (s *Server) routeFor(tunnelID string) *tunnelRoute {
	if rt := s.byID[tunnelID]; rt != nil {
		return rt
	}
	if len(s.routes) == 1 && s.routes[0].tunnelID == "" {
		return s.routes[0]
	}
	return nil
}

func (s *Server) acceptLoop(ctx context.Context, rt *tunnelRoute) error {
	for {
		conn, err := rt.ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}

		rt.mu.Lock()
		sess := rt.active
		var id uint32
		if sess != nil {
			rt.nextStream++
			id = rt.nextStream
			sess.mux.add(id, conn)
		}
		rt.mu.Unlock()

		if sess == nil {
			_ = conn.Close()
			continue
		}
		if err := sess.mux.writeFrame(FrameOpen, id, nil); err != nil {
			sess.mux.closeStream(id)
			continue
		}
		go sess.mux.pump(id, conn, sess.done)
	}
}

func (rt *tunnelRoute) validateHello(h Hello) string {
	if h.Version != Version {
		return "unsupported version"
	}
	if rt.tunnelID != "" && h.TunnelID != rt.tunnelID {
		return "tunnel_id mismatch"
	}
	if rt.token != "" && subtle.ConstantTimeCompare([]byte(h.Token), []byte(rt.token)) != 1 {
		return "unauthorized"
	}
	return ""
}
