// Package executor maps task types to handlers and converts results/errors into protocol payloads.
package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/apache/fory/go/fory/optional"

	"droidmux/protocol"
)

// Error lets a handler return a structured error code together with valid JSON result data.
type Error struct {
	Code    string
	Message string
	Data    json.RawMessage
}

func (e *Error) Error() string { return e.Message }

// Handler executes one task type.
type Handler interface {
	Handle(ctx context.Context, params json.RawMessage) (json.RawMessage, error)
}

// HandlerFunc adapts a function to Handler.
type HandlerFunc func(ctx context.Context, params json.RawMessage) (json.RawMessage, error)

func (f HandlerFunc) Handle(ctx context.Context, params json.RawMessage) (json.RawMessage, error) {
	return f(ctx, params)
}

// StreamHandler is an optional extension implemented by handlers that can
// report incremental output. emit receives a partial JSON chunk (for shell,
// {"stream":"stdout","chunk":"..."}); the final result is returned normally.
type StreamHandler interface {
	HandleStream(ctx context.Context, params json.RawMessage, emit func(json.RawMessage)) (json.RawMessage, error)
}

// Registry maps task types to handlers and tracks running tasks so they can
// be cancelled by another task.
type Registry struct {
	handlers map[string]Handler
	mu       sync.Mutex
	running  map[string]context.CancelFunc
}

func NewRegistry() *Registry {
	return &Registry{handlers: make(map[string]Handler), running: make(map[string]context.CancelFunc)}
}

// cancelRunning cancels the context of a currently running task, if any.
func (r *Registry) cancelRunning(taskID string) bool {
	r.mu.Lock()
	cancel := r.running[taskID]
	r.mu.Unlock()
	if cancel == nil {
		return false
	}
	cancel()
	return true
}

// Register adds a handler for taskType. Duplicate or empty names are rejected.
func (r *Registry) Register(taskType string, h Handler) error {
	if taskType == "" {
		return errors.New("executor: empty task type")
	}
	if h == nil {
		return errors.New("executor: nil handler")
	}
	if _, exists := r.handlers[taskType]; exists {
		return fmt.Errorf("executor: task type %q already registered", taskType)
	}
	r.handlers[taskType] = h
	return nil
}

// Types returns registered task types in sorted order (for capabilities).
func (r *Registry) Types() []string {
	types := make([]string, 0, len(r.handlers))
	for taskType := range r.handlers {
		types = append(types, taskType)
	}
	sort.Strings(types)
	return types
}

// Execute runs the task and converts any error into a valid ResultPayload.
func (r *Registry) Execute(ctx context.Context, task protocol.TaskPayload) protocol.ResultPayload {
	return r.execute(ctx, task, nil)
}

// ExecuteStream runs the task and forwards incremental chunks to emit when
// the handler implements StreamHandler. emit may be nil.
func (r *Registry) ExecuteStream(ctx context.Context, task protocol.TaskPayload, emit func(json.RawMessage)) protocol.ResultPayload {
	return r.execute(ctx, task, emit)
}

func (r *Registry) execute(ctx context.Context, task protocol.TaskPayload, emit func(json.RawMessage)) protocol.ResultPayload {
	handler, ok := r.handlers[task.TaskType]
	if !ok {
		return failure(task.TaskId, "E_UNKNOWN_TASK", "unsupported task type: "+task.TaskType)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if task.Timeout > 0 {
		var timeoutCancel context.CancelFunc
		ctx, timeoutCancel = context.WithTimeout(ctx, time.Duration(task.Timeout)*time.Second)
		defer timeoutCancel()
	}
	r.mu.Lock()
	r.running[task.TaskId] = cancel
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.running, task.TaskId)
		r.mu.Unlock()
	}()

	var data json.RawMessage
	var err error
	if sh, ok := handler.(StreamHandler); ok && emit != nil {
		data, err = sh.HandleStream(ctx, json.RawMessage(task.Params), emit)
	} else {
		data, err = handler.Handle(ctx, json.RawMessage(task.Params))
	}
	if err != nil {
		code := "E_EXEC"
		if errors.Is(err, context.DeadlineExceeded) {
			code = "E_TIMEOUT"
		}
		var taskErr *Error
		if errors.As(err, &taskErr) {
			if taskErr.Code != "" {
				code = taskErr.Code
			}
			if len(taskErr.Data) > 0 && json.Valid(taskErr.Data) {
				return protocol.ResultPayload{
					TaskId:    task.TaskId,
					Status:    "error",
					Data:      taskErr.Data,
					ErrorCode: optional.Some(code),
				}
			}
		}
		return failure(task.TaskId, code, err.Error())
	}
	if len(data) == 0 || !json.Valid(data) {
		return failure(task.TaskId, "E_BAD_RESULT", "handler returned invalid json")
	}
	return protocol.ResultPayload{
		TaskId:    task.TaskId,
		Status:    "ok",
		Data:      data,
		ErrorCode: optional.Some(""),
	}
}

func failure(taskID, code, msg string) protocol.ResultPayload {
	data, _ := json.Marshal(map[string]string{"error": msg})
	return protocol.ResultPayload{
		TaskId:    taskID,
		Status:    "error",
		Data:      data,
		ErrorCode: optional.Some(code),
	}
}

// NewMockRegistry returns a registry with ping and echo mock handlers.
func NewMockRegistry() *Registry {
	r := NewRegistry()
	_ = r.Register("ping", HandlerFunc(func(context.Context, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"pong":true}`), nil
	}))
	_ = r.Register("echo", HandlerFunc(func(_ context.Context, params json.RawMessage) (json.RawMessage, error) {
		if len(params) == 0 {
			return json.RawMessage(`{}`), nil
		}
		return params, nil
	}))
	return r
}

// cancelHandler stops a running task by target_task_id.
type cancelHandler struct{ reg *Registry }

func (c cancelHandler) Handle(_ context.Context, params json.RawMessage) (json.RawMessage, error) {
	var p struct {
		TargetTaskID string `json:"target_task_id"`
	}
	if err := json.Unmarshal(params, &p); err != nil || p.TargetTaskID == "" {
		return nil, errors.New(`invalid params: {"target_task_id":"..."} required`)
	}
	c.reg.cancelRunning(p.TargetTaskID)
	return json.Marshal(map[string]any{"cancelled": true, "target_task_id": p.TargetTaskID})
}

// NewDeviceRegistry returns a registry with mock handlers plus the real shell,
// file and cancel executors.
func NewDeviceRegistry() *Registry {
	r := NewMockRegistry()
	_ = r.Register("shell", shellHandler{})
	_ = r.Register("file_get", fileGetHandler{})
	_ = r.Register("file_put", filePutHandler{})
	_ = r.Register("file_list", fileListHandler{})
	_ = r.Register("file_delete", fileDeleteHandler{})
	_ = r.Register("cancel", cancelHandler{reg: r})
	return r
}
