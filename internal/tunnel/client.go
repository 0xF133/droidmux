package tunnel

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"time"

	"github.com/gorilla/websocket"

	"droidmux/internal/backoff"
)

const defaultDialTimeout = 5 * time.Second

type dialFunc func(url string) (*websocket.Conn, error)

type ClientConfig struct {
	ServerURL   string // ws://host:port/ws/tunnel
	TunnelID    string
	Token       string
	TargetAddr  string        // local target, e.g. 127.0.0.1:5555
	DialTimeout time.Duration // default 5s
	// helloVersion overrides the advertised subprotocol version (tests only).
	helloVersion int
	Backoff      *backoff.Backoff
	Logger       *slog.Logger

	dial  dialFunc
	sleep func(ctx context.Context, d time.Duration) error
}

// Client keeps an outbound tunnel session to the server and forwards public
// streams to TargetAddr.
type Client struct {
	cfg       ClientConfig
	log       *slog.Logger
	reconnect *backoff.Backoff
}

func NewClient(cfg ClientConfig) (*Client, error) {
	if cfg.ServerURL == "" {
		return nil, errors.New("tunnel: ServerURL required")
	}
	if cfg.TargetAddr == "" {
		return nil, errors.New("tunnel: TargetAddr required")
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = defaultDialTimeout
	}
	if cfg.Backoff == nil {
		cfg.Backoff = backoff.New(backoff.DefaultBase, backoff.DefaultMax, backoff.DefaultDegradedAfter)
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.dial == nil {
		cfg.dial = defaultDial
	}
	if cfg.sleep == nil {
		cfg.sleep = sleepContext
	}
	return &Client{cfg: cfg, log: cfg.Logger, reconnect: cfg.Backoff}, nil
}

// Run connects and reconnects until ctx is cancelled.
func (c *Client) Run(ctx context.Context) error {
	degradedLogged := false
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		c.reconnect.Begin()
		conn, err := c.cfg.dial(c.cfg.ServerURL)
		if err == nil {
			c.reconnect.Reset()
			degradedLogged = false
			err = c.session(ctx, conn)
			_ = conn.Close()
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}

		delay := c.reconnect.Next()
		if c.reconnect.State() == backoff.StateDegraded {
			if !degradedLogged {
				c.log.Warn("tunnel degraded; suppressing further retry logs", "err", err, "delay", delay)
				degradedLogged = true
			}
		} else {
			c.log.Warn("tunnel connection failed; retrying", "err", err, "delay", delay, "failures", c.reconnect.Failures())
		}
		if err := c.cfg.sleep(ctx, delay); err != nil {
			return err
		}
	}
}

func (c *Client) session(ctx context.Context, conn *websocket.Conn) error {
	conn.SetReadLimit(MaxFrameBytes + frameHeaderSize + 1024)
	helloVersion := c.cfg.helloVersion
	if helloVersion == 0 {
		helloVersion = Version
	}
	if err := writeJSONText(conn, Hello{
		Version: helloVersion, TunnelID: c.cfg.TunnelID, Token: c.cfg.Token,
	}); err != nil {
		return fmt.Errorf("send hello: %w", err)
	}
	var ack HelloAck
	if err := readJSONText(conn, &ack); err != nil {
		return fmt.Errorf("read hello ack: %w", err)
	}
	if !ack.OK || ack.Version < MinSupportedVersion || ack.Version > Version {
		if ack.Error != "" {
			return fmt.Errorf("tunnel rejected: %s", ack.Error)
		}
		return fmt.Errorf("tunnel rejected: version=%d ok=%v", ack.Version, ack.OK)
	}

	mux := newStreamMux(conn, ack.Version, c.log)
	sessCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	defer close(done)
	defer mux.closeAll()
	go func() {
		select {
		case <-sessCtx.Done():
			_ = conn.Close()
		case <-done:
		}
	}()
	setupReadDeadline(conn)
	go pingLoop(conn, done)

	for {
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		if msgType != websocket.BinaryMessage {
			continue
		}
		frame, err := DecodeFrame(data)
		if err != nil {
			return err
		}
		switch frame.Type {
		case FrameOpen:
			if mux.count() >= MaxStreams {
				_ = mux.writeControl(FrameClose, frame.StreamID, nil)
				continue
			}
			target, err := net.DialTimeout("tcp", c.cfg.TargetAddr, c.cfg.DialTimeout)
			if err != nil {
				c.log.Warn("tunnel target dial failed", "target", c.cfg.TargetAddr, "err", err)
				_ = mux.writeControl(FrameClose, frame.StreamID, nil)
				continue
			}
			mux.openLocal(frame.StreamID, target, false)
		case FrameData:
			mux.deliver(frame.StreamID, frame.Payload)
		case FrameClose:
			mux.closeStream(frame.StreamID, false)
		case FrameWindow:
			mux.addCredit(frame.StreamID, frame.Payload)
		}
	}
}

func defaultDial(url string) (*websocket.Conn, error) {
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	return conn, err
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
