// Package taskqueue implements per-device serial task queues with timeout sweeps.
package taskqueue

import (
	"encoding/json"
	"sort"
	"sync"
	"time"

	"droidmux/internal/id"
	"droidmux/protocol"
)

// Status is the lifecycle state of a task.
type Status string

const (
	StatusPending    Status = "pending"
	StatusDispatched Status = "dispatched"
	StatusCompleted  Status = "completed"
	StatusFailed     Status = "failed"
	StatusTimedOut   Status = "timed_out"
	StatusCancelled  Status = "cancelled"
)

// Terminal reports whether the task has reached a final state. Timed-out
// tasks remain attached to their device until a late result or grace release,
// so callers that persist final history should still treat StatusTimedOut as
// final once the task is no longer in flight.
func (s Status) Terminal() bool {
	switch s {
	case StatusCompleted, StatusFailed, StatusTimedOut, StatusCancelled:
		return true
	default:
		return false
	}
}

const (
	// DefaultHistoryLimit is the maximum number of task records kept in memory.
	DefaultHistoryLimit = 500
	// DefaultMaxAttempts is the maximum dispatch attempts for a task.
	DefaultMaxAttempts = 5
	// DefaultMaxTaskOutput is the maximum streamed output stored per task.
	DefaultMaxTaskOutput = 256 * 1024
)

// Task is an in-memory task record.
type Task struct {
	TaskID        string          `json:"task_id"`
	DeviceID      string          `json:"device_id"`
	TaskType      string          `json:"task_type"`
	Params        json.RawMessage `json:"params"`
	Timeout       int             `json:"timeout"`
	Status        Status          `json:"status"`
	Attempts      int             `json:"attempts,omitempty"`
	CreatedAt     time.Time       `json:"created_at"`
	DispatchedAt  time.Time       `json:"dispatched_at,omitempty"`
	CompletedAt   time.Time       `json:"completed_at,omitempty"`
	DispatchMsgID string          `json:"dispatch_msg_id,omitempty"`
	// Output accumulates streamed stdout chunks received via partial results.
	Output          string                  `json:"output,omitempty"`
	OutputTruncated bool                    `json:"output_truncated,omitempty"`
	Result          *protocol.ResultPayload `json:"result,omitempty"`
	Error           string                  `json:"error,omitempty"`
	// Seq is the history journal sequence assigned by the store; zero for
	// tasks that only exist in memory.
	Seq uint64 `json:"seq,omitempty"`
}

// Queue is an in-memory per-device FIFO task queue with at most one
// in-flight task per device. A timed-out in-flight task stays attached to the
// device until its late result arrives or the device reconnects, so a slow
// device never runs two tasks concurrently.
type Queue struct {
	mu           sync.Mutex
	tasks        map[string]*Task
	pending      map[string][]string
	inflight     map[string]string
	byMsgID      map[string]string
	historyLimit int
	maxAttempts  int
}

func New() *Queue {
	return NewWithLimits(DefaultHistoryLimit, DefaultMaxAttempts)
}

func NewWithHistoryLimit(historyLimit int) *Queue {
	return NewWithLimits(historyLimit, DefaultMaxAttempts)
}

func NewWithLimits(historyLimit, maxAttempts int) *Queue {
	if historyLimit <= 0 {
		historyLimit = DefaultHistoryLimit
	}
	if maxAttempts <= 0 {
		maxAttempts = DefaultMaxAttempts
	}
	return &Queue{
		tasks:        make(map[string]*Task),
		pending:      make(map[string][]string),
		inflight:     make(map[string]string),
		byMsgID:      make(map[string]string),
		historyLimit: historyLimit,
		maxAttempts:  maxAttempts,
	}
}

// Enqueue appends a pending task for deviceID.
func (q *Queue) Enqueue(deviceID, taskType string, params json.RawMessage, timeout int, now time.Time) Task {
	if len(params) == 0 {
		params = json.RawMessage(`{}`)
	}
	t := &Task{
		TaskID:    id.New(),
		DeviceID:  deviceID,
		TaskType:  taskType,
		Params:    append(json.RawMessage(nil), params...),
		Timeout:   timeout,
		Status:    StatusPending,
		CreatedAt: now,
	}
	q.mu.Lock()
	q.tasks[t.TaskID] = t
	q.pending[deviceID] = append(q.pending[deviceID], t.TaskID)
	q.trimLocked()
	cp := copyTask(t)
	q.mu.Unlock()
	return cp
}

// EnqueueFront inserts a pending task at the front of the device's queue so
// it runs before previously queued tasks.
func (q *Queue) EnqueueFront(deviceID, taskType string, params json.RawMessage, timeout int, now time.Time) Task {
	if len(params) == 0 {
		params = json.RawMessage(`{}`)
	}
	t := &Task{
		TaskID:    id.New(),
		DeviceID:  deviceID,
		TaskType:  taskType,
		Params:    append(json.RawMessage(nil), params...),
		Timeout:   timeout,
		Status:    StatusPending,
		CreatedAt: now,
	}
	q.mu.Lock()
	q.tasks[t.TaskID] = t
	q.pending[deviceID] = append([]string{t.TaskID}, q.pending[deviceID]...)
	q.trimLocked()
	cp := copyTask(t)
	q.mu.Unlock()
	return cp
}

// ClaimNext claims the first pending task for deviceID that canRun accepts,
// provided no task is currently in flight for that device.
func (q *Queue) ClaimNext(deviceID, msgID string, now time.Time, canRun func(taskType string) bool) (Task, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.inflight[deviceID] != "" {
		return Task{}, false
	}
	ids := q.pending[deviceID]
	for i := 0; i < len(ids); {
		taskID := ids[i]
		t := q.tasks[taskID]
		if t == nil {
			ids = append(ids[:i], ids[i+1:]...)
			continue
		}
		if canRun != nil && !canRun(t.TaskType) {
			i++
			continue
		}
		if t.Attempts >= q.maxAttempts {
			ids = append(ids[:i], ids[i+1:]...)
			t.Status = StatusFailed
			t.CompletedAt = now
			t.Error = "max dispatch attempts exceeded"
			continue
		}
		ids = append(ids[:i:i], ids[i+1:]...)
		t.Attempts++
		t.Status = StatusDispatched
		t.DispatchedAt = now
		t.DispatchMsgID = msgID
		q.pending[deviceID] = ids
		q.inflight[deviceID] = t.TaskID
		q.byMsgID[msgID] = t.TaskID
		return copyTask(t), true
	}
	q.pending[deviceID] = ids
	return Task{}, false
}

// FailDispatch puts a task whose dispatch write failed back to pending so it
// can be retried on a healthy connection, or marks it failed after too many
// attempts.
func (q *Queue) FailDispatch(taskID, code, message string, now time.Time) (Task, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	t, ok := q.tasks[taskID]
	if !ok || t.Status != StatusDispatched {
		return Task{}, false
	}
	q.releaseLocked(t)
	if t.Attempts >= q.maxAttempts {
		t.Status = StatusFailed
		t.CompletedAt = now
		t.Error = joinError(code, message)
		return copyTask(t), true
	}
	t.Status = StatusPending
	t.DispatchedAt = time.Time{}
	t.DispatchMsgID = ""
	q.pending[t.DeviceID] = append([]string{t.TaskID}, q.pending[t.DeviceID]...)
	return copyTask(t), true
}

// RequeueInFlight releases the in-flight task for deviceID (typically when the
// device disconnects): a dispatched task is re-queued at the front of the
// pending list, while a timed-out task stays timed_out and stops poisoning the
// device. It reports whether an in-flight task was released.
// It returns the released task copy (if any).
func (q *Queue) RequeueInFlight(deviceID string, now time.Time) (Task, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	taskID := q.inflight[deviceID]
	if taskID == "" {
		return Task{}, false
	}
	t := q.tasks[taskID]
	if t == nil {
		delete(q.inflight, deviceID)
		return Task{}, true
	}
	q.releaseLocked(t)
	if t.Status == StatusDispatched {
		t.Status = StatusPending
		t.DispatchedAt = time.Time{}
		t.DispatchMsgID = ""
		q.pending[deviceID] = append([]string{t.TaskID}, q.pending[deviceID]...)
	}
	return copyTask(t), true
}

// AppendPartial accumulates a streamed stdout chunk for an in-flight task
// without releasing the device slot. It returns the updated task and whether
// the task accepted the chunk.
func (q *Queue) AppendPartial(p protocol.ResultPayload, now time.Time) (Task, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	t, ok := q.tasks[p.TaskId]
	if !ok {
		return Task{}, false
	}
	if q.inflight[t.DeviceID] != t.TaskID {
		return Task{}, false
	}
	if t.Status != StatusDispatched && t.Status != StatusTimedOut {
		return Task{}, false
	}
	var chunk struct {
		Chunk string `json:"chunk"`
	}
	if err := json.Unmarshal(p.Data, &chunk); err != nil {
		return Task{}, false
	}
	if chunk.Chunk != "" {
		remaining := DefaultMaxTaskOutput - len(t.Output)
		if remaining <= 0 {
			t.OutputTruncated = true
		} else if len(chunk.Chunk) > remaining {
			t.Output += chunk.Chunk[:remaining]
			t.OutputTruncated = true
		} else {
			t.Output += chunk.Chunk
		}
	}
	return copyTask(t), true
}

// Cancel marks a pending or in-flight task as cancelled and frees its device
// slot. Terminal tasks are left unchanged and reported as false.
func (q *Queue) Cancel(taskID string, now time.Time) (Task, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	t, ok := q.tasks[taskID]
	if !ok {
		return Task{}, false
	}
	switch t.Status {
	case StatusPending:
		ids := q.pending[t.DeviceID]
		for i, id := range ids {
			if id == taskID {
				q.pending[t.DeviceID] = append(ids[:i], ids[i+1:]...)
				break
			}
		}
	case StatusDispatched, StatusTimedOut:
		q.releaseLocked(t)
	default:
		return Task{}, false
	}
	t.Status = StatusCancelled
	t.CompletedAt = now
	t.Error = "cancelled"
	t.DispatchMsgID = ""
	q.trimLocked()
	return copyTask(t), true
}

// Complete records a result for an in-flight task, including a late result
// for a task that already timed out (still attached to the device).
func (q *Queue) Complete(p protocol.ResultPayload, now time.Time) (Task, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	t, ok := q.tasks[p.TaskId]
	if !ok {
		return Task{}, false
	}
	switch t.Status {
	case StatusDispatched:
	case StatusTimedOut:
		if q.inflight[t.DeviceID] != t.TaskID {
			return Task{}, false
		}
	default:
		return Task{}, false
	}
	res := p
	if p.Data != nil {
		res.Data = append([]byte(nil), p.Data...)
	}
	t.Result = &res
	t.CompletedAt = now
	if t.Status == StatusDispatched {
		if code := p.ErrorCode.UnwrapOr(""); code != "" {
			t.Status = StatusFailed
			t.Error = code
		} else {
			t.Status = StatusCompleted
		}
	}
	q.releaseLocked(t)
	return copyTask(t), true
}

// FailByMsgID marks the task dispatched with msgID as failed.
func (q *Queue) FailByMsgID(msgID, code, message string, now time.Time) (Task, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	taskID, ok := q.byMsgID[msgID]
	if !ok {
		return Task{}, false
	}
	t, ok := q.tasks[taskID]
	if !ok || (t.Status != StatusDispatched && t.Status != StatusTimedOut) {
		return Task{}, false
	}
	if t.Status == StatusDispatched {
		t.Status = StatusFailed
		t.CompletedAt = now
		t.Error = joinError(code, message)
	}
	q.releaseLocked(t)
	return copyTask(t), true
}

func joinError(code, message string) string {
	if message != "" {
		return code + ": " + message
	}
	return code
}

// ReleaseStaleInFlight releases timed-out in-flight tasks that have stayed
// attached longer than grace, so a hung device does not block its queue
// forever. Late results for released tasks are ignored by Complete.
func (q *Queue) ReleaseStaleInFlight(now time.Time, grace time.Duration) []Task {
	q.mu.Lock()
	defer q.mu.Unlock()
	var released []Task
	for deviceID, taskID := range q.inflight {
		t := q.tasks[taskID]
		if t == nil {
			delete(q.inflight, deviceID)
			continue
		}
		if t.Status != StatusTimedOut || grace <= 0 {
			continue
		}
		if now.Before(t.CompletedAt.Add(grace)) {
			continue
		}
		q.releaseLocked(t)
		released = append(released, copyTask(t))
	}
	sort.Slice(released, func(i, j int) bool { return released[i].TaskID < released[j].TaskID })
	return released
}

// SweepExpired marks dispatched tasks whose timeout elapsed as timed_out. The
// timed-out task remains the device's in-flight task until its late result
// arrives, the device reconnects, or ReleaseStaleInFlight releases it.
func (q *Queue) SweepExpired(now time.Time) []Task {
	q.mu.Lock()
	defer q.mu.Unlock()
	var expired []Task
	for _, t := range q.tasks {
		if t.Status != StatusDispatched {
			continue
		}
		deadline := t.DispatchedAt.Add(time.Duration(t.Timeout) * time.Second)
		if now.Before(deadline) {
			continue
		}
		t.Status = StatusTimedOut
		t.CompletedAt = now
		t.Error = "task timed out"
		expired = append(expired, copyTask(t))
	}
	sort.Slice(expired, func(i, j int) bool {
		if !expired[i].DispatchedAt.Equal(expired[j].DispatchedAt) {
			return expired[i].DispatchedAt.Before(expired[j].DispatchedAt)
		}
		return expired[i].TaskID < expired[j].TaskID
	})
	return expired
}

// Restore loads persisted tasks. Pending tasks and tasks that were dispatched
// at shutdown are re-queued in creation order so a reconnecting device can
// run them again.
func (q *Queue) Restore(tasks []Task, now time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.tasks = make(map[string]*Task, len(tasks))
	q.pending = make(map[string][]string)
	q.inflight = make(map[string]string)
	q.byMsgID = make(map[string]string)
	sort.SliceStable(tasks, func(i, j int) bool {
		if !tasks[i].CreatedAt.Equal(tasks[j].CreatedAt) {
			return tasks[i].CreatedAt.Before(tasks[j].CreatedAt)
		}
		return tasks[i].TaskID < tasks[j].TaskID
	})
	for i := range tasks {
		t := copyTask(&tasks[i])
		if t.Status == StatusDispatched {
			t.Status = StatusPending
			t.DispatchedAt = time.Time{}
			t.DispatchMsgID = ""
		}
		if t.Status == StatusTimedOut {
			t.CompletedAt = now
		}
		stored := t
		q.tasks[stored.TaskID] = &stored
		if stored.Status == StatusPending {
			q.pending[stored.DeviceID] = append(q.pending[stored.DeviceID], stored.TaskID)
		}
	}
	q.trimLocked()
}

// ClearTerminal drops terminal task records for deviceID (or all devices when
// deviceID is empty) while keeping active/in-flight tasks. It returns the
// number of removed records.
func (q *Queue) ClearTerminal(deviceID string) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	inflight := make(map[string]bool, len(q.inflight))
	for _, id := range q.inflight {
		inflight[id] = true
	}
	removed := 0
	for id, t := range q.tasks {
		if deviceID != "" && t.DeviceID != deviceID {
			continue
		}
		if inflight[t.TaskID] || !t.Status.Terminal() {
			continue
		}
		delete(q.tasks, id)
		if t.DispatchMsgID != "" && q.byMsgID[t.DispatchMsgID] == id {
			delete(q.byMsgID, t.DispatchMsgID)
		}
		removed++
	}
	return removed
}

// Get returns a copy of a task record.
func (q *Queue) Get(taskID string) (Task, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	t, ok := q.tasks[taskID]
	if !ok {
		return Task{}, false
	}
	return copyTask(t), true
}

// List returns copies of all tasks sorted by CreatedAt then TaskID.
func (q *Queue) List() []Task {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]Task, 0, len(q.tasks))
	for _, t := range q.tasks {
		out = append(out, copyTask(t))
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].TaskID < out[j].TaskID
	})
	return out
}

// ActiveTasks returns pending tasks, dispatched tasks, and in-flight
// timed-out tasks (the subset that must survive a snapshot).
func (q *Queue) ActiveTasks() []Task {
	q.mu.Lock()
	defer q.mu.Unlock()
	inflight := make(map[string]bool, len(q.inflight))
	for _, id := range q.inflight {
		inflight[id] = true
	}
	out := make([]Task, 0)
	for _, t := range q.tasks {
		switch t.Status {
		case StatusPending, StatusDispatched:
			out = append(out, copyTask(t))
		case StatusTimedOut:
			if inflight[t.TaskID] {
				out = append(out, copyTask(t))
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].TaskID < out[j].TaskID
	})
	return out
}

func (q *Queue) releaseLocked(t *Task) {
	if q.inflight[t.DeviceID] == t.TaskID {
		delete(q.inflight, t.DeviceID)
	}
	if t.DispatchMsgID != "" {
		if q.byMsgID[t.DispatchMsgID] == t.TaskID {
			delete(q.byMsgID, t.DispatchMsgID)
		}
	}
}

// trimLocked drops the oldest terminal tasks until the queue is under its
// history limit. In-flight tasks (including timed-out ones) are never trimmed.
func (q *Queue) trimLocked() {
	if len(q.tasks) <= q.historyLimit {
		return
	}
	inflight := make(map[string]bool, len(q.inflight))
	for _, id := range q.inflight {
		inflight[id] = true
	}
	var terminal []*Task
	for _, t := range q.tasks {
		if inflight[t.TaskID] {
			continue
		}
		switch t.Status {
		case StatusCompleted, StatusFailed, StatusTimedOut, StatusCancelled:
			terminal = append(terminal, t)
		}
	}
	sort.Slice(terminal, func(i, j int) bool {
		if !terminal[i].CreatedAt.Equal(terminal[j].CreatedAt) {
			return terminal[i].CreatedAt.Before(terminal[j].CreatedAt)
		}
		return terminal[i].TaskID < terminal[j].TaskID
	})
	for _, t := range terminal {
		if len(q.tasks) <= q.historyLimit {
			return
		}
		delete(q.tasks, t.TaskID)
		if t.DispatchMsgID != "" && q.byMsgID[t.DispatchMsgID] == t.TaskID {
			delete(q.byMsgID, t.DispatchMsgID)
		}
	}
}

func copyTask(t *Task) Task {
	c := *t
	if t.Params != nil {
		c.Params = append(json.RawMessage(nil), t.Params...)
	}
	if t.Result != nil {
		res := *t.Result
		if res.Data != nil {
			res.Data = append([]byte(nil), res.Data...)
		}
		c.Result = &res
	}
	return c
}
