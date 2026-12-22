package ws

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"

	"droidmux/server/internal/taskqueue"
)

const (
	defaultTaskHistoryLimit = 50
	maxTaskHistoryLimit     = 200
)

type taskInput struct {
	TaskType string          `json:"task_type"`
	Params   json.RawMessage `json:"params"`
	Timeout  int             `json:"timeout"`
}

type broadcastTaskRequest struct {
	DeviceIDs []string        `json:"device_ids"`
	TaskType  string          `json:"task_type"`
	Params    json.RawMessage `json:"params"`
	Timeout   int             `json:"timeout"`
}

type broadcastTaskItem struct {
	DeviceID string `json:"device_id"`
	TaskID   string `json:"task_id"`
}

type broadcastSkippedItem struct {
	DeviceID string `json:"device_id"`
	Reason   string `json:"reason"`
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(v); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return false
	}
	return true
}

// validateTask normalizes params and returns an error message when invalid.
func validateTask(taskType string, params *json.RawMessage, timeout int) string {
	if taskType == "" {
		return "task_type is required"
	}
	if timeout <= 0 {
		return "timeout must be positive"
	}
	if len(*params) == 0 || bytes.Equal(bytes.TrimSpace(*params), []byte("null")) {
		*params = json.RawMessage(`{}`)
	}
	return ""
}

func (h *Hub) handleListDevices(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"devices": h.reg.List()})
}

func (h *Hub) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	deviceID := r.PathValue("id")
	if _, ok := h.reg.Get(deviceID); !ok {
		writeJSONError(w, http.StatusNotFound, "device not found")
		return
	}
	var req taskInput
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if msg := validateTask(req.TaskType, &req.Params, req.Timeout); msg != "" {
		writeJSONError(w, http.StatusBadRequest, msg)
		return
	}
	if !h.reg.Supports(deviceID, req.TaskType) {
		writeJSONError(w, http.StatusConflict, "task_type not supported by device")
		return
	}
	t := h.q.Enqueue(deviceID, req.TaskType, req.Params, req.Timeout, h.now())
	taskCopy := t
	h.recordAudit(AuditEntry{
		Actor: roleFrom(r), Action: "task_create", DeviceID: deviceID, TaskID: t.TaskID, Remote: remoteHost(r.RemoteAddr),
		Detail: req.TaskType,
	})
	h.broadcast(OperatorEvent{Type: EventTaskQueued, DeviceID: deviceID, TaskID: t.TaskID, Task: &taskCopy})
	h.dispatchNext(deviceID)
	writeJSON(w, http.StatusCreated, map[string]string{"task_id": t.TaskID})
}

func (h *Hub) handleBroadcastTask(w http.ResponseWriter, r *http.Request) {
	var req broadcastTaskRequest
	if !decodeJSONBody(w, r, &req) {
		return
	}
	if msg := validateTask(req.TaskType, &req.Params, req.Timeout); msg != "" {
		writeJSONError(w, http.StatusBadRequest, msg)
		return
	}

	ids := req.DeviceIDs
	if len(ids) == 0 {
		for _, d := range h.reg.List() {
			ids = append(ids, d.DeviceID)
		}
	}
	seen := make(map[string]bool, len(ids))
	tasks := make([]broadcastTaskItem, 0, len(ids))
	skipped := make([]broadcastSkippedItem, 0)
	for _, deviceID := range ids {
		if seen[deviceID] {
			continue
		}
		seen[deviceID] = true
		if _, ok := h.reg.Get(deviceID); !ok {
			skipped = append(skipped, broadcastSkippedItem{DeviceID: deviceID, Reason: "unknown device"})
			continue
		}
		if !h.reg.Supports(deviceID, req.TaskType) {
			skipped = append(skipped, broadcastSkippedItem{DeviceID: deviceID, Reason: "task_type not supported"})
			continue
		}
		t := h.q.Enqueue(deviceID, req.TaskType, req.Params, req.Timeout, h.now())
		tasks = append(tasks, broadcastTaskItem{DeviceID: deviceID, TaskID: t.TaskID})
		taskCopy := t
		h.broadcast(OperatorEvent{Type: EventTaskQueued, DeviceID: deviceID, TaskID: t.TaskID, Task: &taskCopy})
		h.dispatchNext(deviceID)
	}
	h.recordAudit(AuditEntry{
		Actor: roleFrom(r), Action: "task_broadcast", Remote: remoteHost(r.RemoteAddr),
		Detail: req.TaskType + fmt.Sprintf(" created=%d skipped=%d", len(tasks), len(skipped)),
	})
	writeJSON(w, http.StatusOK, map[string]any{"tasks": tasks, "skipped": skipped})
}

func (h *Hub) handleListTasks(w http.ResponseWriter, r *http.Request) {
	deviceID := r.URL.Query().Get("device_id")
	limit := defaultTaskHistoryLimit
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = min(n, maxTaskHistoryLimit)
		}
	}
	all := h.q.List()
	tasks := make([]taskqueue.Task, 0, limit)
	for i := len(all) - 1; i >= 0 && len(tasks) < limit; i-- {
		if deviceID == "" || all[i].DeviceID == deviceID {
			tasks = append(tasks, all[i])
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": tasks})
}

// handleCancelTask cancels a pending or in-flight task. When the task is
// currently dispatched to a device, a small "cancel" task is enqueued so the
// agent can stop the running command (best effort: the agent may already be
// finishing it).
func (h *Hub) handleCancelTask(w http.ResponseWriter, r *http.Request) {
	t0, ok := h.q.Get(r.PathValue("id"))
	if !ok {
		writeJSONError(w, http.StatusNotFound, "task not found")
		return
	}
	wasActive := t0.Status == taskqueue.StatusDispatched || t0.Status == taskqueue.StatusTimedOut
	t, ok := h.q.Cancel(t0.TaskID, h.now())
	if !ok {
		writeJSONError(w, http.StatusConflict, "task is already terminal")
		return
	}
	taskCopy := t
	h.recordAudit(AuditEntry{
		Actor: roleFrom(r), Action: "task_cancel", DeviceID: t.DeviceID, TaskID: t.TaskID,
		Remote: remoteHost(r.RemoteAddr),
	})
	h.broadcast(OperatorEvent{
		Type:     EventTaskCancelled,
		DeviceID: t.DeviceID,
		TaskID:   t.TaskID,
		Task:     &taskCopy,
	})
	if wasActive {
		if h.reg.Supports(t.DeviceID, "cancel") {
			params, _ := json.Marshal(map[string]string{"target_task_id": t.TaskID})
			h.q.EnqueueFront(t.DeviceID, "cancel", params, 5, h.now())
		}
		h.dispatchNext(t.DeviceID)
	}
	writeJSON(w, http.StatusOK, taskCopy)
}

func (h *Hub) handleGetTask(w http.ResponseWriter, r *http.Request) {
	t, ok := h.q.Get(r.PathValue("id"))
	if !ok {
		writeJSONError(w, http.StatusNotFound, "task not found")
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (h *Hub) handleAudit(w http.ResponseWriter, r *http.Request) {
	limit := parseAuditLimit(r.URL.Query().Get("limit"))
	writeJSON(w, http.StatusOK, map[string]any{"entries": h.audit.list(limit)})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
