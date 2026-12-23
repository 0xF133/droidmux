package c2client

import (
	"context"
	"encoding/json"
	"sort"
	"sync"
	"time"

	"github.com/apache/fory/go/fory/optional"
	"github.com/gorilla/websocket"

	"droidmux/agent/internal/terminal"
	"droidmux/internal/id"
	"droidmux/protocol"
)

const (
	pingPeriod       = 25 * time.Second
	pongWait         = 60 * time.Second
	resultCacheLimit = 64
)

type connWriter struct {
	conn    *websocket.Conn
	codec   *protocol.Codec
	writeMu sync.Mutex
	done    chan struct{}
	once    sync.Once
}

func newConnWriter(conn *websocket.Conn, codec *protocol.Codec) *connWriter {
	return &connWriter{conn: conn, codec: codec, done: make(chan struct{})}
}

func (w *connWriter) writePayload(msgType protocol.MessageType, payload any) error {
	data, err := protocol.MarshalPayload(payload)
	if err != nil {
		return err
	}
	env := &protocol.Envelope{
		Version:   protocol.CurrentVersion,
		MsgId:     id.New(),
		Type:      msgType,
		Timestamp: time.Now().Unix(),
		Payload:   data,
	}
	frame, err := w.codec.Encode(env)
	if err != nil {
		return err
	}
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	if err := w.conn.SetWriteDeadline(time.Now().Add(writeWait)); err != nil {
		return err
	}
	return w.conn.WriteMessage(websocket.BinaryMessage, frame)
}

func (w *connWriter) close() {
	w.once.Do(func() {
		close(w.done)
		_ = w.conn.Close()
	})
}

func (w *connWriter) pingLoop() {
	ticker := time.NewTicker(pingPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-w.done:
			return
		case <-ticker.C:
			if err := w.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(writeWait)); err != nil {
				w.close()
				return
			}
		}
	}
}

type taskState struct {
	mu         sync.Mutex
	status     string
	lastTaskID string
}

func (s *taskState) setBusy() {
	s.mu.Lock()
	s.status = "busy"
	s.mu.Unlock()
}

func (s *taskState) setDone(taskID string) {
	s.mu.Lock()
	s.lastTaskID = taskID
	s.status = "online"
	s.mu.Unlock()
}

func (s *taskState) snapshot() (status, lastTaskID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status, s.lastTaskID
}

// resultCache remembers recent task results so a re-delivered task_id (after
// reconnect or server restart) returns its previous result without re-running.
type resultCache struct {
	mu      sync.Mutex
	entries map[string]protocol.ResultPayload
	order   []string
	limit   int
}

func newResultCache(limit int) *resultCache {
	if limit <= 0 {
		limit = resultCacheLimit
	}
	return &resultCache{entries: make(map[string]protocol.ResultPayload), limit: limit}
}

func (c *resultCache) get(taskID string) (protocol.ResultPayload, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	res, ok := c.entries[taskID]
	return res, ok
}

func (c *resultCache) put(taskID string, res protocol.ResultPayload) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[taskID]; !exists {
		c.order = append(c.order, taskID)
	}
	c.entries[taskID] = res
	for len(c.order) > c.limit {
		oldest := c.order[0]
		c.order = c.order[1:]
		delete(c.entries, oldest)
	}
}

func (c *Client) session(ctx context.Context, conn *websocket.Conn) error {
	conn.SetReadLimit(maxMessageSize)
	wait := c.cfg.pongWait
	_ = conn.SetReadDeadline(time.Now().Add(wait))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(wait))
	})
	w := newConnWriter(conn, c.cfg.Codec)
	go w.pingLoop()
	defer w.close()
	var sessions *terminal.Manager
	if c.cfg.EnableTerminal {
		sessions = terminal.NewManager(terminal.Callbacks{
			OnData: func(sessionID string, data []byte) {
				_ = w.writePayload(protocol.TypeSessionData, &protocol.SessionDataPayload{
					SessionId: sessionID, Data: append([]byte(nil), data...),
				})
			},
			OnClose: func(sessionID, reason string, exitCode int32) {
				_ = w.writePayload(protocol.TypeSessionClose, &protocol.SessionClosePayload{
					SessionId: sessionID, Reason: reason, ExitCode: exitCode,
				})
			},
		}, terminal.Config{
			Shell: c.cfg.TerminalShell, MaxSessions: c.cfg.TerminalMaxSessions, Logger: c.log,
		})
		defer sessions.CloseAll("disconnect")
	}
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		// Unblock ReadMessage when the run context is cancelled.
		select {
		case <-ctx.Done():
			w.close()
		case <-stopWatch:
		}
	}()

	caps := append([]string{}, c.cfg.ExtraCapabilities...)
	caps = append(caps, c.cfg.Executor.Types()...)
	if sessions != nil {
		caps = append(caps, "terminal")
	}
	if err := w.writePayload(protocol.TypeRegister, &protocol.RegisterPayload{
		DeviceId:       c.cfg.DeviceID,
		Capabilities:   caps,
		AndroidVersion: c.cfg.AndroidVersion,
		Model:          c.cfg.Model,
		DeviceToken:    c.cfg.DeviceToken,
	}); err != nil {
		return err
	}
	c.flushPending(w)

	sessCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	state := &taskState{status: "online"}
	cache := c.cache
	hbDone := make(chan struct{})
	go func() {
		defer close(hbDone)
		c.heartbeatLoop(sessCtx, w, state)
	}()
	defer func() {
		cancel()
		<-hbDone
	}()

	for {
		msgType, data, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		// Any inbound frame (task, error, pong) proves the connection is alive.
		_ = conn.SetReadDeadline(time.Now().Add(wait))
		if msgType != websocket.BinaryMessage && msgType != websocket.TextMessage {
			continue
		}
		env, err := c.cfg.Codec.Decode(data)
		if err != nil {
			if protocol.IsIgnorable(err) {
				c.log.Warn("ignoring c2 message", "err", err)
				continue
			}
			return err
		}
		if err := c.replay.Check(env.MsgId, time.Unix(env.Timestamp, 0), time.Now()); err != nil {
			c.log.Warn("ignoring replayed or stale c2 message", "type", env.Type, "err", err)
			continue
		}
		switch env.Type {
		case protocol.TypeTask:
			var task protocol.TaskPayload
			if err := env.DecodePayload(&task); err != nil {
				c.log.Warn("invalid task payload", "err", err)
				continue
			}
			if cached, ok := cache.get(task.TaskId); ok {
				state.setDone(task.TaskId)
				_ = w.writePayload(protocol.TypeResult, &cached)
				continue
			}
			state.setBusy()
			go c.handleTask(sessCtx, w, state, cache, task)
		case protocol.TypeError:
			var p protocol.ErrorPayload
			if err := env.DecodePayload(&p); err != nil {
				c.log.Warn("invalid error payload", "err", err)
				continue
			}
			c.log.Warn("c2 server error", "code", p.Code, "message", p.MessageText, "related_msg_id", p.RelatedMsgId)
		case protocol.TypeSessionOpen:
			var p protocol.SessionOpenPayload
			if err := env.DecodePayload(&p); err != nil {
				c.log.Warn("invalid session_open payload", "err", err)
				continue
			}
			if sessions == nil {
				_ = w.writePayload(protocol.TypeSessionClose, &protocol.SessionClosePayload{
					SessionId: p.SessionId, Reason: "terminal disabled", ExitCode: -1,
				})
				continue
			}
			if err := sessions.Open(p.SessionId, p.Kind, int(p.Cols), int(p.Rows)); err != nil {
				c.log.Warn("terminal open failed", "session_id", p.SessionId, "err", err)
				_ = w.writePayload(protocol.TypeSessionClose, &protocol.SessionClosePayload{
					SessionId: p.SessionId, Reason: err.Error(), ExitCode: -1,
				})
			}
		case protocol.TypeSessionData:
			var p protocol.SessionDataPayload
			if err := env.DecodePayload(&p); err != nil {
				c.log.Warn("invalid session_data payload", "err", err)
				continue
			}
			if sessions != nil {
				sessions.Input(p.SessionId, p.Data)
			}
		case protocol.TypeSessionClose:
			var p protocol.SessionClosePayload
			if err := env.DecodePayload(&p); err != nil {
				c.log.Warn("invalid session_close payload", "err", err)
				continue
			}
			if sessions != nil {
				sessions.Close(p.SessionId, p.Reason)
			}
		default:
			c.log.Warn("ignoring unexpected c2 message", "type", env.Type)
		}
	}
}

func (c *Client) heartbeatLoop(ctx context.Context, w *connWriter, state *taskState) {
	if err := c.sendHeartbeat(w, state); err != nil {
		w.close()
		return
	}
	ticker := time.NewTicker(c.cfg.HeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := c.sendHeartbeat(w, state); err != nil {
				w.close()
				return
			}
		}
	}
}

func (c *Client) sendHeartbeat(w *connWriter, state *taskState) error {
	status, lastTaskID := state.snapshot()
	return w.writePayload(protocol.TypeHeartbeat, &protocol.HeartbeatPayload{
		DeviceId:   c.cfg.DeviceID,
		Status:     status,
		LastTaskId: lastTaskID,
	})
}

// streamExecutor is implemented by executors that can emit partial output.
type streamExecutor interface {
	ExecuteStream(ctx context.Context, task protocol.TaskPayload, emit func(json.RawMessage)) protocol.ResultPayload
}

func (c *Client) handleTask(ctx context.Context, w *connWriter, state *taskState, cache *resultCache, task protocol.TaskPayload) {
	var result protocol.ResultPayload
	if se, ok := c.cfg.Executor.(streamExecutor); ok {
		result = se.ExecuteStream(ctx, task, func(chunk json.RawMessage) {
			_ = w.writePayload(protocol.TypeResult, &protocol.ResultPayload{
				TaskId:    task.TaskId,
				Status:    "partial",
				Data:      chunk,
				ErrorCode: optional.Some(""),
			})
		})
	} else {
		result = c.cfg.Executor.Execute(ctx, task)
	}
	if runCtx := c.runContext(); runCtx != nil && runCtx.Err() != nil {
		return
	}
	state.setDone(task.TaskId)
	cache.put(task.TaskId, result)
	if err := w.writePayload(protocol.TypeResult, &result); err != nil {
		c.log.Warn("send task result failed", "task_id", task.TaskId, "err", err)
		c.addPending(result)
		w.close()
	}
}

func (c *Client) addPending(res protocol.ResultPayload) {
	c.pendingMu.Lock()
	if c.pending == nil {
		c.pending = make(map[string]protocol.ResultPayload)
	}
	c.pending[res.TaskId] = res
	c.pendingMu.Unlock()
}

func (c *Client) addPendingBatch(items []protocol.ResultPayload) {
	c.pendingMu.Lock()
	if c.pending == nil {
		c.pending = make(map[string]protocol.ResultPayload)
	}
	for _, res := range items {
		c.pending[res.TaskId] = res
	}
	c.pendingMu.Unlock()
}

// flushPending retries results whose connection died before delivery.
func (c *Client) flushPending(w *connWriter) {
	c.pendingMu.Lock()
	pending := c.pending
	c.pending = make(map[string]protocol.ResultPayload)
	c.pendingMu.Unlock()

	items := make([]protocol.ResultPayload, 0, len(pending))
	for _, res := range pending {
		items = append(items, res)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].TaskId < items[j].TaskId })
	for i, res := range items {
		if err := w.writePayload(protocol.TypeResult, &res); err != nil {
			c.addPendingBatch(items[i:])
			return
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
