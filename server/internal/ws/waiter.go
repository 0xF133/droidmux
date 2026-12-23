package ws

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"droidmux/server/internal/taskqueue"
)

const defaultWaitTimeout = 30 * time.Second

var (
	// ErrDeviceNotFound means the requested device is unknown.
	ErrDeviceNotFound = errors.New("device not found")
	// ErrDeviceOffline means the device has no active connection.
	ErrDeviceOffline = errors.New("device offline")
	// ErrTaskUnsupported means the device did not declare the task type.
	ErrTaskUnsupported = errors.New("task type not supported")
	// ErrWaitTimeout means the caller's wait deadline elapsed.
	ErrWaitTimeout = errors.New("task wait timeout")
)

// SubmitTaskWait enqueues a task and waits for it to reach a terminal state.
// If ctx ends first, the task is cancelled (if still active) and the waiter is
// removed; the task remains visible in task history.
func (h *Hub) SubmitTaskWait(ctx context.Context, deviceID, taskType string, params json.RawMessage, timeout int) (taskqueue.Task, error) {
	if timeout <= 0 {
		timeout = 30
	}
	d, ok := h.reg.Get(deviceID)
	if !ok {
		return taskqueue.Task{}, ErrDeviceNotFound
	}
	if !d.Online {
		return taskqueue.Task{}, ErrDeviceOffline
	}
	if !h.reg.Supports(deviceID, taskType) {
		return taskqueue.Task{}, ErrTaskUnsupported
	}
	if len(params) == 0 {
		params = json.RawMessage(`{}`)
	}
	t := h.q.Enqueue(deviceID, taskType, params, timeout, h.now())
	waiter := make(chan taskqueue.Task, 1)
	h.waitMu.Lock()
	h.waiters[t.TaskID] = waiter
	h.waitMu.Unlock()

	taskCopy := t
	h.broadcast(OperatorEvent{Type: EventTaskQueued, DeviceID: deviceID, TaskID: t.TaskID, Task: &taskCopy})
	h.dispatchNext(deviceID)

	waitCtx, cancel := context.WithTimeout(ctx, defaultWaitTimeout)
	defer cancel()
	select {
	case done := <-waiter:
		return done, nil
	case <-waitCtx.Done():
		h.removeWaiter(t.TaskID, waiter)
		// A result may have raced with the deadline; prefer the result.
		select {
		case done := <-waiter:
			return done, nil
		default:
		}
		h.cancelTaskInternal(t.TaskID)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
			return taskqueue.Task{}, ErrWaitTimeout
		}
		if ctx.Err() != nil {
			return taskqueue.Task{}, ctx.Err()
		}
		return taskqueue.Task{}, ErrWaitTimeout
	}
}

func (h *Hub) removeWaiter(taskID string, waiter chan taskqueue.Task) {
	h.waitMu.Lock()
	if h.waiters[taskID] == waiter {
		delete(h.waiters, taskID)
	}
	h.waitMu.Unlock()
}

// notifyWaiter wakes a synchronous caller waiting on the task, if any.
func (h *Hub) notifyWaiter(t taskqueue.Task) {
	h.waitMu.Lock()
	waiter := h.waiters[t.TaskID]
	delete(h.waiters, t.TaskID)
	h.waitMu.Unlock()
	if waiter != nil {
		select {
		case waiter <- t:
		default:
		}
	}
}
