// Package ws implements the device/operator WebSockets, REST handlers, and operator event hub.
package ws

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"droidmux/internal/httpx"
	"droidmux/protocol"
	"droidmux/server/internal/registry"
	"droidmux/server/internal/store"
	"droidmux/server/internal/taskqueue"
	"droidmux/server/internal/webui"
)

const (
	writeWait               = 10 * time.Second
	maxMessageSize          = 1 << 20
	operatorSendBuffer      = 64
	pingPeriod              = 25 * time.Second
	pongWait                = 60 * time.Second
	defaultHeartbeatTimeout = 90 * time.Second
	defaultTimeoutGrace     = 60 * time.Second
	defaultReplayWindow     = 5 * time.Minute
)

// Hub wires the device WebSocket, operator WebSocket, and REST API to the
// registry and task queue.
type Hub struct {
	reg      *registry.Registry
	q        *taskqueue.Queue
	hist     store.Store
	log      *slog.Logger
	now      func() time.Time
	upgrader websocket.Upgrader

	codec          *protocol.Codec
	operatorTokens map[string]string // token -> roleAdmin | roleViewer
	deviceTokens   map[string]string // device_id -> token

	heartbeatTimeout time.Duration
	timeoutGrace     time.Duration
	replayWindow     time.Duration
	replay           *protocol.ReplayGuard
	audit            *auditLog

	mu          sync.Mutex
	deviceConns map[string]*deviceConn
	operators   map[*operatorConn]struct{}
	eventSeq    uint64

	waitMu  sync.Mutex
	waiters map[string]chan taskqueue.Task

	terminalIdle time.Duration
	termMu       sync.Mutex
	termSessions map[string]*terminalSession
	deviceTerm   map[string]string
}

type HubOption func(*Hub)

func WithCodec(c *protocol.Codec) HubOption {
	return func(h *Hub) {
		if c != nil {
			h.codec = c
		}
	}
}

func WithOperatorToken(token string) HubOption {
	return func(h *Hub) {
		if token != "" {
			h.operatorTokens[token] = roleAdmin
		}
	}
}

func WithViewerToken(token string) HubOption {
	return func(h *Hub) {
		if token != "" && h.operatorTokens[token] == "" {
			h.operatorTokens[token] = roleViewer
		}
	}
}

// WithRoleTokens registers token -> role entries (admin/operator/viewer).
func WithRoleTokens(tokens map[string]string) HubOption {
	return func(h *Hub) {
		for token, role := range tokens {
			if token != "" && validRole(role) {
				h.operatorTokens[token] = role
			}
		}
	}
}

// WithReplayWindow configures anti-replay timestamp window; 0 disables it.
func WithReplayWindow(d time.Duration) HubOption {
	return func(h *Hub) {
		if d >= 0 {
			h.replayWindow = d
		}
	}
}

func WithDeviceTokens(tokens map[string]string) HubOption {
	return func(h *Hub) {
		if len(tokens) > 0 {
			h.deviceTokens = tokens
		}
	}
}

// WithTerminalIdleTimeout sets how long an idle terminal session may live
// before being closed; 0 disables the idle timeout.
func WithTerminalIdleTimeout(d time.Duration) HubOption {
	return func(h *Hub) {
		if d >= 0 {
			h.terminalIdle = d
		}
	}
}

// WithStore attaches the persistence store used for task/audit history.
func WithStore(s store.Store) HubOption {
	return func(h *Hub) {
		if s != nil {
			h.hist = s
		}
	}
}

func WithHeartbeatTimeout(d time.Duration) HubOption {
	return func(h *Hub) {
		if d > 0 {
			h.heartbeatTimeout = d
		}
	}
}

func WithTimeoutGrace(d time.Duration) HubOption {
	return func(h *Hub) {
		if d > 0 {
			h.timeoutGrace = d
		}
	}
}

func NewHub(reg *registry.Registry, q *taskqueue.Queue, logger *slog.Logger, opts ...HubOption) *Hub {
	if logger == nil {
		logger = slog.Default()
	}
	h := &Hub{
		reg:   reg,
		q:     q,
		log:   logger,
		now:   time.Now,
		codec: protocol.PlaintextCodec(),
		upgrader: websocket.Upgrader{
			ReadBufferSize:  1024,
			WriteBufferSize: 1024,
			CheckOrigin:     httpx.SameOrigin,
		},
		operatorTokens:   make(map[string]string),
		deviceTokens:     make(map[string]string),
		deviceConns:      make(map[string]*deviceConn),
		operators:        make(map[*operatorConn]struct{}),
		waiters:          make(map[string]chan taskqueue.Task),
		terminalIdle:     defaultTerminalIdleTimeout,
		termSessions:     make(map[string]*terminalSession),
		deviceTerm:       make(map[string]string),
		heartbeatTimeout: defaultHeartbeatTimeout,
		timeoutGrace:     defaultTimeoutGrace,
		replayWindow:     defaultReplayWindow,
		audit:            newAuditLog(defaultAuditLimit),
	}
	for _, opt := range opts {
		opt(h)
	}
	h.replay = protocol.NewReplayGuard(h.replayWindow, 0)
	return h
}

// recordTask persists a finalized task record when history storage is enabled
// and wakes any synchronous waiter.
func (h *Hub) recordTask(t taskqueue.Task) {
	h.notifyWaiter(t)
	if h.hist == nil {
		return
	}
	if err := h.hist.AppendTask(t); err != nil {
		h.log.Warn("persist task history", "task_id", t.TaskID, "err", err)
	}
}

// Handler returns the HTTP handler with all WebSocket and REST routes.
func (h *Hub) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /ws/device", h.handleDevice)
	mux.HandleFunc("GET /ws/operator", h.handleOperator)
	mux.HandleFunc("GET /ws/operator/terminal", h.handleOperatorTerminal)
	mux.HandleFunc("GET /api/devices", h.requirePermission(permRead, h.handleListDevices))
	mux.HandleFunc("GET /api/tasks", h.requirePermission(permRead, h.handleListTasks))
	mux.HandleFunc("DELETE /api/tasks", h.requirePermission(permHistoryDelete, h.handleClearTasks))
	mux.HandleFunc("POST /api/tasks/broadcast", h.requirePermission(permBroadcast, h.handleBroadcastTask))
	mux.HandleFunc("POST /api/devices/{id}/tasks", h.requirePermission(permTask, h.handleCreateTask))
	mux.HandleFunc("GET /api/tasks/{id}", h.requirePermission(permRead, h.handleGetTask))
	mux.HandleFunc("POST /api/tasks/{id}/cancel", h.requirePermission(permTask, h.handleCancelTask))
	mux.HandleFunc("GET /api/devices/{id}/files", h.requirePermission(permRead, h.handleFileList))
	mux.HandleFunc("GET /api/devices/{id}/files/content", h.requirePermission(permRead, h.handleFileDownload))
	mux.HandleFunc("PUT /api/devices/{id}/files/content", h.requirePermission(permTask, h.handleFileUpload))
	mux.HandleFunc("DELETE /api/devices/{id}/files", h.requirePermission(permTask, h.handleFileDelete))
	mux.HandleFunc("GET /api/audit", h.requirePermission(permAudit, h.handleAudit))
	mux.Handle("GET /", webui.Handler())
	return mux
}

// Run periodically sweeps expired tasks until ctx is cancelled.
func (h *Hub) Run(ctx context.Context, sweepInterval time.Duration) {
	if sweepInterval <= 0 {
		sweepInterval = time.Second
	}
	ticker := time.NewTicker(sweepInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			h.sweep()
			h.checkHeartbeats()
		}
	}
}

func (h *Hub) sweep() {
	for _, t := range h.q.SweepExpired(h.now()) {
		h.log.Warn("task timed out", "task_id", t.TaskID, "device_id", t.DeviceID)
		h.notifyWaiter(t)
		taskCopy := t
		h.broadcast(OperatorEvent{
			Type:     EventTaskTimeout,
			DeviceID: t.DeviceID,
			TaskID:   t.TaskID,
			Task:     &taskCopy,
		})
	}
	for _, t := range h.q.ReleaseStaleInFlight(h.now(), h.timeoutGrace) {
		h.log.Warn("releasing stale timed-out task", "task_id", t.TaskID, "device_id", t.DeviceID)
		h.recordTask(t)
		h.dispatchNext(t.DeviceID)
	}
}

func (h *Hub) checkHeartbeats() {
	// Snapshot connections before expiring so a reconnect that races with the
	// expiration cannot be closed by stale state.
	h.mu.Lock()
	conns := make(map[string]*deviceConn, len(h.deviceConns))
	for id, dc := range h.deviceConns {
		conns[id] = dc
	}
	h.mu.Unlock()

	for _, d := range h.reg.ExpireOffline(h.now(), h.heartbeatTimeout) {
		h.log.Warn("device heartbeat timed out", "device_id", d.DeviceID)
		deviceCopy := d
		remote := ""
		if dc := conns[d.DeviceID]; dc != nil {
			remote = dc.remote
		}
		h.recordAudit(AuditEntry{Actor: "device", Action: "device_timeout", DeviceID: d.DeviceID, Remote: remote, Detail: "heartbeat timeout"})
		h.broadcast(OperatorEvent{Type: EventDeviceOffline, DeviceID: d.DeviceID, Device: &deviceCopy})
		if dc := conns[d.DeviceID]; dc != nil {
			if h.deviceConnFor(d.DeviceID) == dc {
				// Closing runs cleanupDevice, which requeues the in-flight task
				// and skips the duplicate offline broadcast.
				dc.close()
			}
		} else if released, ok := h.q.RequeueInFlight(d.DeviceID, h.now()); ok && released.Status == taskqueue.StatusTimedOut {
			h.recordTask(released)
		}
	}
}
