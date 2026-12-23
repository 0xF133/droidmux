package ws

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"time"

	"droidmux/server/internal/store"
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

func parseLimit(raw string, def, max int) int {
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return def
	}
	if n > max {
		return max
	}
	return n
}

func parseTimeRange(r *http.Request) (time.Time, time.Time, error) {
	parse := func(raw string) (time.Time, error) {
		if raw == "" {
			return time.Time{}, nil
		}
		if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
			return t, nil
		}
		if sec, err := strconv.ParseInt(raw, 10, 64); err == nil {
			return time.Unix(sec, 0), nil
		}
		return time.Time{}, errors.New("invalid time parameter")
	}
	from, err := parse(r.URL.Query().Get("from"))
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	to, err := parse(r.URL.Query().Get("to"))
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	return from, to, nil
}

func (h *Hub) handleListTasks(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	from, to, err := parseTimeRange(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	query := store.TaskQuery{
		DeviceID: q.Get("device_id"),
		TaskType: q.Get("task_type"),
		Status:   q.Get("status"),
		From:     from,
		To:       to,
		Cursor:   q.Get("cursor"),
		Limit:    parseLimit(q.Get("limit"), store.DefaultTaskLimit, store.MaxTaskLimit),
	}
	if h.hist == nil {
		// No persistence configured: serve the in-memory task window.
		all := h.q.List()
		tasks := make([]taskqueue.Task, 0, query.Limit)
		for i := len(all) - 1; i >= 0 && len(tasks) < query.Limit; i-- {
			if store.MatchTask(all[i], query) {
				tasks = append(tasks, all[i])
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"tasks": tasks, "next_cursor": "", "has_more": false})
		return
	}
	page, err := h.hist.QueryTasks(query)
	if err != nil {
		if errors.Is(err, store.ErrInvalidCursor) {
			writeJSONError(w, http.StatusBadRequest, "invalid cursor")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "history query failed")
		return
	}
	tasks := page.Tasks
	if query.Cursor == "" {
		// Active (non-terminal) tasks live in memory; show them first on the
		// first page, then continue with persisted history.
		active := make([]taskqueue.Task, 0)
		for _, t := range h.q.ActiveTasks() {
			if store.MatchTask(t, query) {
				active = append(active, t)
			}
		}
		sort.Slice(active, func(i, j int) bool {
			ti, tj := store.TaskTime(active[i]), store.TaskTime(active[j])
			if !ti.Equal(tj) {
				return ti.After(tj)
			}
			return active[i].TaskID > active[j].TaskID
		})
		tasks = append(active, page.Tasks...)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tasks": tasks, "next_cursor": page.NextCursor, "has_more": page.HasMore,
	})
}

// handleCancelTask cancels a pending or in-flight task. When the task is
// currently dispatched to a device, a small "cancel" task is enqueued so the
// agent can stop the running command (best effort: the agent may already be
// finishing it).
func (h *Hub) handleCancelTask(w http.ResponseWriter, r *http.Request) {
	t0, ok := h.q.Get(r.PathValue("id"))
	if !ok {
		if h.hist != nil {
			if page, err := h.hist.QueryTasks(store.TaskQuery{TaskID: r.PathValue("id"), Limit: 1}); err == nil && len(page.Tasks) > 0 {
				writeJSONError(w, http.StatusConflict, "task is already terminal")
				return
			}
		}
		writeJSONError(w, http.StatusNotFound, "task not found")
		return
	}
	_ = t0
	t, ok := h.cancelTaskInternal(r.PathValue("id"))
	if !ok {
		writeJSONError(w, http.StatusConflict, "task is already terminal")
		return
	}
	h.recordAudit(AuditEntry{
		Actor: roleFrom(r), Action: "task_cancel", DeviceID: t.DeviceID, TaskID: t.TaskID,
		Remote: remoteHost(r.RemoteAddr),
	})
	writeJSON(w, http.StatusOK, t)
}

// cancelTaskInternal cancels a pending or in-flight task, records it, and
// notifies the device when the task was active. It returns the cancelled task.
func (h *Hub) cancelTaskInternal(taskID string) (taskqueue.Task, bool) {
	t0, ok := h.q.Get(taskID)
	if !ok {
		return taskqueue.Task{}, false
	}
	wasActive := t0.Status == taskqueue.StatusDispatched || t0.Status == taskqueue.StatusTimedOut
	t, ok := h.q.Cancel(t0.TaskID, h.now())
	if !ok {
		return taskqueue.Task{}, false
	}
	h.recordTask(t)
	taskCopy := t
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
	return taskCopy, true
}

func (h *Hub) handleClearTasks(w http.ResponseWriter, r *http.Request) {
	deviceID := r.URL.Query().Get("device_id")
	if h.hist != nil {
		if err := h.hist.ClearTasks(deviceID); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "clear task history failed")
			return
		}
	}
	h.q.ClearTerminal(deviceID)
	h.recordAudit(AuditEntry{
		Actor: roleFrom(r), Action: "task_history_clear", DeviceID: deviceID,
		Remote: remoteHost(r.RemoteAddr),
	})
	h.broadcast(OperatorEvent{Type: EventTaskHistoryCleared, DeviceID: deviceID})
	writeJSON(w, http.StatusOK, map[string]any{"cleared": true, "device_id": deviceID})
}

func (h *Hub) handleGetTask(w http.ResponseWriter, r *http.Request) {
	t, ok := h.q.Get(r.PathValue("id"))
	if !ok && h.hist != nil {
		if page, err := h.hist.QueryTasks(store.TaskQuery{TaskID: r.PathValue("id"), Limit: 1}); err == nil && len(page.Tasks) > 0 {
			writeJSON(w, http.StatusOK, page.Tasks[0])
			return
		}
	}
	if !ok {
		writeJSONError(w, http.StatusNotFound, "task not found")
		return
	}
	writeJSON(w, http.StatusOK, t)
}

func (h *Hub) handleAudit(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	from, to, err := parseTimeRange(r)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	limit := parseLimit(q.Get("limit"), 200, 500)
	query := store.AuditQuery{
		Actor:    q.Get("actor"),
		Action:   q.Get("action"),
		DeviceID: q.Get("device_id"),
		From:     from,
		To:       to,
		Cursor:   q.Get("cursor"),
		Limit:    limit,
	}
	if h.hist == nil {
		entries := h.audit.list(limit)
		filtered := make([]store.AuditRecord, 0, len(entries))
		for _, e := range entries {
			if store.MatchAudit(e, query) {
				filtered = append(filtered, e)
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"entries": filtered, "next_cursor": "", "has_more": false})
		return
	}
	page, err := h.hist.QueryAudit(query)
	if err != nil {
		if errors.Is(err, store.ErrInvalidCursor) {
			writeJSONError(w, http.StatusBadRequest, "invalid cursor")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "audit query failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"entries": page.Entries, "next_cursor": page.NextCursor, "has_more": page.HasMore,
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
