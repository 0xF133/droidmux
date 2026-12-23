package tunnel

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"droidmux/internal/backoff"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func startEchoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(conn)
		}
	}()
	return ln.Addr().String()
}

type testTunnel struct {
	srv     *Server
	httpSrv *httptest.Server
}

func (tt *testTunnel) wsURL() string {
	return "ws" + strings.TrimPrefix(tt.httpSrv.URL, "http") + HandshakePath
}

func startTunnelServer(t *testing.T, cfg ServerConfig) *testTunnel {
	t.Helper()
	if cfg.PublicAddr == "" {
		cfg.PublicAddr = "127.0.0.1:0"
	}
	if cfg.Logger == nil {
		cfg.Logger = discardLogger()
	}
	srv, err := NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	runErr := make(chan error, 1)
	go func() { runErr <- srv.Run(ctx) }()
	httpSrv := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		cancel()
		httpSrv.Close()
		_ = srv.Close()
		select {
		case <-runErr:
		case <-time.After(2 * time.Second):
		}
	})
	return &testTunnel{srv: srv, httpSrv: httpSrv}
}

func startTunnelClient(t *testing.T, cfg ClientConfig) <-chan error {
	t.Helper()
	if cfg.Logger == nil {
		cfg.Logger = discardLogger()
	}
	if cfg.Backoff == nil {
		cfg.Backoff = backoff.New(5*time.Millisecond, 20*time.Millisecond, 5)
	}
	client, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- client.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-errCh:
		case <-time.After(2 * time.Second):
		}
	})
	return errCh
}

func echoRoundTrip(addr string, payload []byte) error {
	conn, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Write(payload); err != nil {
		return err
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, got); err != nil {
		return err
	}
	if !bytes.Equal(got, payload) {
		return errors.New("echo mismatch")
	}
	return nil
}

func waitForward(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var lastErr error
	for {
		if err := echoRoundTrip(addr, []byte("ping")); err == nil {
			return
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			t.Fatalf("tunnel not forwarding: %v", lastErr)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestFrameCodec(t *testing.T) {
	for _, typ := range []byte{FrameOpen, FrameData, FrameClose} {
		payload := []byte("hello")
		if typ == FrameOpen {
			payload = nil
		}
		want := Frame{Type: typ, StreamID: 42, Payload: payload}
		got, err := DecodeFrame(EncodeFrame(want))
		if err != nil {
			t.Fatalf("DecodeFrame(type %d) error = %v", typ, err)
		}
		if got.Type != want.Type || got.StreamID != want.StreamID || !bytes.Equal(got.Payload, want.Payload) {
			t.Errorf("frame = %+v, want %+v", got, want)
		}
	}

	if _, err := DecodeFrame([]byte{1, 2}); !errors.Is(err, ErrInvalidFrame) {
		t.Errorf("short frame error = %v, want ErrInvalidFrame", err)
	}
	if _, err := DecodeFrame(EncodeFrame(Frame{Type: 9, StreamID: 1})); !errors.Is(err, ErrInvalidFrame) {
		t.Errorf("unknown type error = %v, want ErrInvalidFrame", err)
	}
	tooLarge := make([]byte, frameHeaderSize+MaxFrameBytes+1)
	tooLarge[0] = FrameData
	if _, err := DecodeFrame(tooLarge); !errors.Is(err, ErrInvalidFrame) {
		t.Errorf("oversized frame error = %v, want ErrInvalidFrame", err)
	}
}

func TestHandshake(t *testing.T) {
	tt := startTunnelServer(t, ServerConfig{Token: "secret", TunnelID: "adb-1"})
	tests := []struct {
		name    string
		hello   Hello
		wantOK  bool
		wantErr string
	}{
		{"bad token", Hello{Version: Version, TunnelID: "adb-1", Token: "wrong"}, false, "unauthorized"},
		{"bad version", Hello{Version: Version + 1, TunnelID: "adb-1", Token: "secret"}, false, "unsupported version"},
		{"bad tunnel id", Hello{Version: Version, TunnelID: "adb-2", Token: "secret"}, false, "tunnel_id mismatch"},
		{"ok", Hello{Version: Version, TunnelID: "adb-1", Token: "secret"}, true, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			conn, _, err := websocket.DefaultDialer.Dial(tt.wsURL(), nil)
			if err != nil {
				t.Fatalf("dial error = %v", err)
			}
			defer conn.Close()
			if err := writeJSONText(conn, tc.hello); err != nil {
				t.Fatalf("write hello error = %v", err)
			}
			var ack HelloAck
			if err := readJSONText(conn, &ack); err != nil {
				t.Fatalf("read ack error = %v", err)
			}
			if ack.OK != tc.wantOK || ack.Version != Version || ack.Error != tc.wantErr {
				t.Errorf("ack = %+v, want ok=%v err=%q", ack, tc.wantOK, tc.wantErr)
			}
		})
	}
}

func TestNoActiveTunnelClosesPublicConnection(t *testing.T) {
	tt := startTunnelServer(t, ServerConfig{})
	conn, err := net.DialTimeout("tcp", tt.srv.PublicAddr().String(), time.Second)
	if err != nil {
		t.Fatalf("dial public error = %v", err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected public connection to be closed without active tunnel")
	}
}

func TestForwardingConcurrentAndLarge(t *testing.T) {
	echoAddr := startEchoServer(t)
	tt := startTunnelServer(t, ServerConfig{Token: "secret", TunnelID: "adb-1"})
	startTunnelClient(t, ClientConfig{
		ServerURL:  tt.wsURL(),
		TunnelID:   "adb-1",
		Token:      "secret",
		TargetAddr: echoAddr,
	})
	public := tt.srv.PublicAddr().String()
	waitForward(t, public)

	large := bytes.Repeat([]byte("0123456789abcdef"), 16*1024) // 256 KiB
	if err := echoRoundTrip(public, large); err != nil {
		t.Fatalf("large echo error = %v", err)
	}

	const conns = 8
	var wg sync.WaitGroup
	errCh := make(chan error, conns)
	for i := 0; i < conns; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			payload := bytes.Repeat([]byte(fmt.Sprintf("stream-%02d|", i)), 512)
			if err := echoRoundTrip(public, payload); err != nil {
				errCh <- fmt.Errorf("stream %d: %w", i, err)
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}
}

func TestReconnectAfterSessionClosed(t *testing.T) {
	echoAddr := startEchoServer(t)
	tt := startTunnelServer(t, ServerConfig{Token: "secret"})
	startTunnelClient(t, ClientConfig{
		ServerURL:  tt.wsURL(),
		TunnelID:   "adb-1",
		Token:      "secret",
		TargetAddr: echoAddr,
	})
	public := tt.srv.PublicAddr().String()
	waitForward(t, public)

	oldConn, err := net.DialTimeout("tcp", public, time.Second)
	if err != nil {
		t.Fatalf("dial public error = %v", err)
	}
	defer oldConn.Close()
	_ = oldConn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := oldConn.Write([]byte("x")); err != nil {
		t.Fatalf("write old conn error = %v", err)
	}
	if _, err := io.ReadFull(oldConn, make([]byte, 1)); err != nil {
		t.Fatalf("echo before drop error = %v", err)
	}

	rt := tt.srv.routes[0]
	rt.mu.Lock()
	sess := rt.active
	rt.mu.Unlock()
	if sess == nil {
		t.Fatal("no active tunnel session")
	}
	sess.close()

	_ = oldConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := oldConn.Read(make([]byte, 1)); err == nil {
		t.Fatal("expected old public connection to close on tunnel drop")
	}

	waitForward(t, public)
}

func TestClientRunStopsOnContextCancel(t *testing.T) {
	echoAddr := startEchoServer(t)
	tt := startTunnelServer(t, ServerConfig{})
	client, err := NewClient(ClientConfig{
		ServerURL:  tt.wsURL(),
		TunnelID:   "adb-1",
		TargetAddr: echoAddr,
		Logger:     discardLogger(),
		Backoff:    backoff.New(5*time.Millisecond, 20*time.Millisecond, 5),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- client.Run(ctx) }()
	waitForward(t, tt.srv.PublicAddr().String())

	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run() error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("client Run did not stop after context cancel")
	}
}

func TestServerRunStopsOnContextCancel(t *testing.T) {
	srv, err := NewServer(ServerConfig{PublicAddr: "127.0.0.1:0", Logger: discardLogger()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- srv.Run(ctx) }()
	time.Sleep(10 * time.Millisecond)
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Run() error = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("server Run did not stop after context cancel")
	}
}

func TestHandshakeRejectsCrossOrigin(t *testing.T) {
	tt := startTunnelServer(t, ServerConfig{})
	dialer := websocket.Dialer{}
	conn, resp, err := dialer.Dial(tt.wsURL(), http.Header{"Origin": []string{"http://evil.example"}})
	if err == nil {
		_ = conn.Close()
		t.Fatal("cross-origin tunnel dial succeeded")
	}
	if resp != nil {
		_ = resp.Body.Close()
	}
}

func startReplyServer(t *testing.T, reply string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 1024)
				_, _ = c.Read(buf)
				_, _ = c.Write([]byte(reply))
			}(conn)
		}
	}()
	return ln.Addr().String()
}

func waitReply(t *testing.T, addr, send, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var lastErr error
	for {
		conn, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
		if err == nil {
			_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
			_, werr := conn.Write([]byte(send))
			buf := make([]byte, 64)
			n, rerr := conn.Read(buf)
			_ = conn.Close()
			if werr == nil && rerr == nil && string(buf[:n]) == want {
				return
			}
			lastErr = fmt.Errorf("write=%v read=%v got=%q", werr, rerr, buf[:n])
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			t.Fatalf("route %s not forwarding: %v", addr, lastErr)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestMultiRouteForwarding(t *testing.T) {
	replyA := startReplyServer(t, "REPLY-A")
	replyB := startReplyServer(t, "REPLY-B")
	tt := startTunnelServer(t, ServerConfig{
		Tunnels: []TunnelConfig{
			{TunnelID: "route-a", PublicAddr: "127.0.0.1:0", Token: "token-a"},
			{TunnelID: "route-b", PublicAddr: "127.0.0.1:0", Token: "token-b"},
		},
	})
	startTunnelClient(t, ClientConfig{ServerURL: tt.wsURL(), TunnelID: "route-a", Token: "token-a", TargetAddr: replyA})
	startTunnelClient(t, ClientConfig{ServerURL: tt.wsURL(), TunnelID: "route-b", Token: "token-b", TargetAddr: replyB})

	addrA, ok := tt.srv.PublicAddrFor("route-a")
	if !ok {
		t.Fatal("route-a has no public address")
	}
	addrB, ok := tt.srv.PublicAddrFor("route-b")
	if !ok {
		t.Fatal("route-b has no public address")
	}
	if addrA.String() == addrB.String() {
		t.Fatal("routes share the same public address")
	}
	waitReply(t, addrA.String(), "hello", "REPLY-A")
	waitReply(t, addrB.String(), "hello", "REPLY-B")

	conn, _, err := websocket.DefaultDialer.Dial(tt.wsURL(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := writeJSONText(conn, Hello{Version: Version, TunnelID: "route-a", Token: "token-b"}); err != nil {
		t.Fatal(err)
	}
	var ack HelloAck
	if err := readJSONText(conn, &ack); err != nil {
		t.Fatal(err)
	}
	if ack.OK || ack.Error != "unauthorized" {
		t.Errorf("wrong-route token ack = %+v, want unauthorized", ack)
	}

	conn2, _, err := websocket.DefaultDialer.Dial(tt.wsURL(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn2.Close()
	if err := writeJSONText(conn2, Hello{Version: Version, TunnelID: "unknown", Token: "token-a"}); err != nil {
		t.Fatal(err)
	}
	var ack2 HelloAck
	if err := readJSONText(conn2, &ack2); err != nil {
		t.Fatal(err)
	}
	if ack2.OK || ack2.Error != "unknown tunnel_id" {
		t.Errorf("unknown route ack = %+v, want unknown tunnel_id", ack2)
	}
}

func TestWindowCodec(t *testing.T) {
	buf := EncodeWindow(123456)
	got, err := DecodeWindow(buf)
	if err != nil || got != 123456 {
		t.Fatalf("DecodeWindow = %d, %v", got, err)
	}
	if _, err := DecodeWindow([]byte{1, 2}); !errors.Is(err, ErrInvalidFrame) {
		t.Fatalf("short window err = %v", err)
	}
	if _, err := DecodeWindow(EncodeWindow(0)); !errors.Is(err, ErrInvalidFrame) {
		t.Fatalf("zero window err = %v", err)
	}
	if NegotiateVersion(1) != 1 || NegotiateVersion(2) != 2 || NegotiateVersion(0) != 0 || NegotiateVersion(3) != 0 {
		t.Fatal("NegotiateVersion mismatch")
	}
}

func TestLegacyV1ClientForwarding(t *testing.T) {
	echoAddr := startEchoServer(t)
	tt := startTunnelServer(t, ServerConfig{Token: "secret", TunnelID: "adb-1"})
	startTunnelClient(t, ClientConfig{
		ServerURL: tt.wsURL(), TunnelID: "adb-1", Token: "secret",
		TargetAddr: echoAddr, helloVersion: 1,
	})
	public := tt.srv.PublicAddr().String()
	waitForward(t, public)
	payload := bytes.Repeat([]byte("legacy"), 64*1024) // 384 KiB
	if err := echoRoundTrip(public, payload); err != nil {
		t.Fatalf("v1 echo: %v", err)
	}
}

func TestFlowControlLargeRoundTrip(t *testing.T) {
	echoAddr := startEchoServer(t)
	tt := startTunnelServer(t, ServerConfig{Token: "secret", TunnelID: "adb-1"})
	startTunnelClient(t, ClientConfig{
		ServerURL: tt.wsURL(), TunnelID: "adb-1", Token: "secret", TargetAddr: echoAddr,
	})
	public := tt.srv.PublicAddr().String()
	waitForward(t, public)
	payload := bytes.Repeat([]byte("0123456789abcdef"), 64*1024) // 1 MiB > window
	if err := echoRoundTrip(public, payload); err != nil {
		t.Fatalf("large echo: %v", err)
	}
}

func TestSlowConsumerDoesNotBlockOtherStreams(t *testing.T) {
	echoAddr := startEchoServer(t)
	tt := startTunnelServer(t, ServerConfig{Token: "secret", TunnelID: "adb-1"})
	startTunnelClient(t, ClientConfig{
		ServerURL: tt.wsURL(), TunnelID: "adb-1", Token: "secret", TargetAddr: echoAddr,
	})
	public := tt.srv.PublicAddr().String()
	waitForward(t, public)

	slow, err := net.DialTimeout("tcp", public, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer slow.Close()
	go func() {
		_ = slow.SetWriteDeadline(time.Now().Add(10 * time.Second))
		_, _ = slow.Write(bytes.Repeat([]byte("s"), 4<<20))
	}()
	time.Sleep(200 * time.Millisecond)

	done := make(chan error, 1)
	go func() { done <- echoRoundTrip(public, []byte("fast-stream")) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("fast stream blocked by slow consumer: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("fast stream did not complete while slow stream was blocked")
	}
	_ = slow.Close()
	if err := echoRoundTrip(public, []byte("after-close")); err != nil {
		t.Fatalf("forwarding after slow close: %v", err)
	}
}
