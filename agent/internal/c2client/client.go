// Package c2client maintains the agent's authenticated WebSocket session with the C2 server.
package c2client

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"droidmux/internal/backoff"
	"droidmux/protocol"
)

const (
	writeWait                = 10 * time.Second
	maxMessageSize           = 1 << 20
	defaultHeartbeatInterval = 30 * time.Second
	defaultReplayWindow      = 5 * time.Minute
)

// Executor executes tasks dispatched by the C2 server.
type Executor interface {
	Execute(ctx context.Context, task protocol.TaskPayload) protocol.ResultPayload
	Types() []string
}

type dialFunc func(url string) (*websocket.Conn, error)

// Config configures a Client.
type Config struct {
	URL               string
	DeviceID          string
	DeviceToken       string
	Model             string
	AndroidVersion    string
	HeartbeatInterval time.Duration
	// ReplayWindow rejects stale/duplicate server messages; 0 uses the 5m
	// default, negative disables replay protection.
	ReplayWindow time.Duration
	Backoff      *backoff.Backoff
	Executor     Executor
	Codec        *protocol.Codec
	Logger       *slog.Logger
	// ExtraCapabilities are appended to executor task types on register.
	ExtraCapabilities []string
	// EnableTerminal enables interactive session support and advertises the
	// "terminal" capability.
	EnableTerminal      bool
	TerminalShell       string
	TerminalMaxSessions int

	dial     dialFunc
	sleep    func(ctx context.Context, d time.Duration) error
	pongWait time.Duration
}

// Client maintains a device session with the C2 server and reconnects with
// exponential backoff.
type Client struct {
	cfg     Config
	log     *slog.Logger
	backoff *backoff.Backoff
	cache   *resultCache
	replay  *protocol.ReplayGuard

	mu  sync.Mutex
	ctx context.Context

	pendingMu sync.Mutex
	pending   map[string]protocol.ResultPayload
}

func New(cfg Config) (*Client, error) {
	if cfg.URL == "" {
		return nil, errors.New("c2client: URL required")
	}
	if cfg.DeviceID == "" {
		return nil, errors.New("c2client: DeviceID required")
	}
	if cfg.Executor == nil {
		return nil, errors.New("c2client: Executor required")
	}
	if cfg.Codec == nil {
		cfg.Codec = protocol.PlaintextCodec()
	}
	if cfg.HeartbeatInterval <= 0 {
		cfg.HeartbeatInterval = defaultHeartbeatInterval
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
	if cfg.pongWait <= 0 {
		cfg.pongWait = pongWait
	}
	window := defaultReplayWindow
	if cfg.ReplayWindow < 0 {
		window = 0
	} else if cfg.ReplayWindow > 0 {
		window = cfg.ReplayWindow
	}
	return &Client{
		cfg:     cfg,
		log:     cfg.Logger,
		backoff: cfg.Backoff,
		cache:   newResultCache(resultCacheLimit),
		replay:  protocol.NewReplayGuard(window, 0),
		pending: make(map[string]protocol.ResultPayload),
	}, nil
}

func (c *Client) runContext() context.Context {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ctx
}

// Run connects, serves tasks, and reconnects until ctx is cancelled.
func (c *Client) Run(ctx context.Context) error {
	c.mu.Lock()
	c.ctx = ctx
	c.mu.Unlock()
	degradedLogged := false
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.backoff.Begin()
		conn, err := c.cfg.dial(c.cfg.URL)
		if err == nil {
			c.backoff.Reset()
			degradedLogged = false
			err = c.session(ctx, conn)
			_ = conn.Close()
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}

		delay := c.backoff.Next()
		if c.backoff.State() == backoff.StateDegraded {
			if !degradedLogged {
				c.log.Warn("c2 connection degraded; suppressing further retry logs", "err", err, "delay", delay)
				degradedLogged = true
			}
		} else {
			c.log.Warn("c2 connection failed; retrying", "err", err, "delay", delay, "failures", c.backoff.Failures())
		}
		if err := c.cfg.sleep(ctx, delay); err != nil {
			return err
		}
	}
}
