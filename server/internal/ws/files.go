package ws

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"droidmux/server/internal/taskqueue"
)

const (
	maxFileTransferBytes   = 512 << 10
	fileTaskTimeoutSeconds = 15
	defaultFileListLimit   = 200
	maxFileListLimit       = 500
)

func parseBoolQuery(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func noStore(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
}

// runFileTask executes a file task synchronously and maps task/agent errors to
// HTTP status codes.
func (h *Hub) runFileTask(r *http.Request, deviceID, taskType string, params any, timeout int) (json.RawMessage, int, string) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, http.StatusInternalServerError, "encode task params"
	}
	t, err := h.SubmitTaskWait(r.Context(), deviceID, taskType, raw, timeout)
	if err != nil {
		switch {
		case errors.Is(err, ErrDeviceNotFound):
			return nil, http.StatusNotFound, "device not found"
		case errors.Is(err, ErrDeviceOffline):
			return nil, http.StatusConflict, "device offline"
		case errors.Is(err, ErrTaskUnsupported):
			return nil, http.StatusConflict, "device does not support " + taskType
		case errors.Is(err, ErrWaitTimeout), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			return nil, http.StatusGatewayTimeout, "device busy or task wait timeout"
		default:
			return nil, http.StatusInternalServerError, "task failed"
		}
	}
	switch t.Status {
	case taskqueue.StatusCompleted:
		if t.Result == nil || len(t.Result.Data) == 0 {
			return nil, http.StatusBadGateway, "empty task result"
		}
		return t.Result.Data, http.StatusOK, ""
	case taskqueue.StatusTimedOut:
		return nil, http.StatusGatewayTimeout, "task timed out"
	case taskqueue.StatusCancelled:
		return nil, http.StatusConflict, "task cancelled"
	}
	code := t.Error
	if i := strings.IndexByte(code, ':'); i >= 0 {
		code = code[:i]
	}
	msg := t.Error
	if t.Result != nil && len(t.Result.Data) > 0 {
		var payload struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(t.Result.Data, &payload) == nil && payload.Error != "" {
			msg = payload.Error
		}
	}
	if msg == "" {
		msg = "task failed"
	}
	switch code {
	case "E_NOT_FOUND":
		return nil, http.StatusNotFound, msg
	case "E_NOT_DIR", "E_INVALID":
		return nil, http.StatusBadRequest, msg
	case "E_NOT_EMPTY":
		return nil, http.StatusConflict, msg
	case "E_TOO_LARGE":
		return nil, http.StatusRequestEntityTooLarge, msg
	case "E_TIMEOUT":
		return nil, http.StatusGatewayTimeout, msg
	case "E_IO":
		return nil, http.StatusBadGateway, msg
	default:
		return nil, http.StatusInternalServerError, msg
	}
}

func (h *Hub) handleFileList(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	deviceID := r.PathValue("id")
	q := r.URL.Query()
	path := strings.TrimSpace(q.Get("path"))
	if path == "" {
		writeJSONError(w, http.StatusBadRequest, "path is required")
		return
	}
	limit := parseLimit(q.Get("limit"), defaultFileListLimit, maxFileListLimit)
	data, status, msg := h.runFileTask(r, deviceID, "file_list", map[string]any{
		"path": path, "limit": limit,
	}, fileTaskTimeoutSeconds)
	h.recordAudit(AuditEntry{
		Actor: roleFrom(r), Action: "file_list", DeviceID: deviceID,
		Remote: remoteHost(r.RemoteAddr), Detail: path,
	})
	if status != http.StatusOK {
		writeJSONError(w, status, msg)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

func (h *Hub) handleFileDownload(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	deviceID := r.PathValue("id")
	q := r.URL.Query()
	path := strings.TrimSpace(q.Get("path"))
	if path == "" {
		writeJSONError(w, http.StatusBadRequest, "path is required")
		return
	}
	offset := int64(0)
	if raw := q.Get("offset"); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 0 {
			writeJSONError(w, http.StatusBadRequest, "offset must be a non-negative integer")
			return
		}
		offset = v
	}
	limit := parseLimit(q.Get("limit"), maxFileTransferBytes, maxFileTransferBytes)

	data, status, msg := h.runFileTask(r, deviceID, "file_get", map[string]any{
		"path": path, "offset": offset, "max_bytes": limit,
	}, fileTaskTimeoutSeconds)
	if status != http.StatusOK {
		h.recordAudit(AuditEntry{
			Actor: roleFrom(r), Action: "file_download", DeviceID: deviceID,
			Remote: remoteHost(r.RemoteAddr),
			Detail: fmt.Sprintf("%s offset=%d limit=%d failed", path, offset, limit),
		})
		writeJSONError(w, status, msg)
		return
	}
	var res struct {
		Offset  int64  `json:"offset"`
		Size    int64  `json:"size"`
		DataB64 string `json:"data_b64"`
		EOF     bool   `json:"eof"`
		SHA256  string `json:"sha256"`
	}
	if err := json.Unmarshal(data, &res); err != nil {
		writeJSONError(w, http.StatusBadGateway, "invalid file_get result")
		return
	}
	content, err := base64.StdEncoding.DecodeString(res.DataB64)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "invalid file_get payload")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(content)))
	w.Header().Set("X-DroidMux-Size", strconv.FormatInt(res.Size, 10))
	w.Header().Set("X-DroidMux-Offset", strconv.FormatInt(res.Offset, 10))
	w.Header().Set("X-DroidMux-EOF", strconv.FormatBool(res.EOF))
	w.Header().Set("X-DroidMux-SHA256", res.SHA256)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(content)
	h.recordAudit(AuditEntry{
		Actor: roleFrom(r), Action: "file_download", DeviceID: deviceID,
		Remote: remoteHost(r.RemoteAddr),
		Detail: fmt.Sprintf("%s offset=%d bytes=%d", path, res.Offset, len(content)),
	})
}

func (h *Hub) handleFileUpload(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	deviceID := r.PathValue("id")
	q := r.URL.Query()
	path := strings.TrimSpace(q.Get("path"))
	if path == "" {
		writeJSONError(w, http.StatusBadRequest, "path is required")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxFileTransferBytes)
	content, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "chunk exceeds 512 KiB")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	params := map[string]any{
		"path":       path,
		"data_b64":   base64.StdEncoding.EncodeToString(content),
		"append":     parseBoolQuery(q.Get("append")),
		"mode":       q.Get("mode"),
		"create_dir": parseBoolQuery(q.Get("create_dir")),
	}
	data, status, msg := h.runFileTask(r, deviceID, "file_put", params, fileTaskTimeoutSeconds)
	h.recordAudit(AuditEntry{
		Actor: roleFrom(r), Action: "file_upload", DeviceID: deviceID,
		Remote: remoteHost(r.RemoteAddr),
		Detail: fmt.Sprintf("%s bytes=%d", path, len(content)),
	})
	if status != http.StatusOK {
		writeJSONError(w, status, msg)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

func (h *Hub) handleFileDelete(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	deviceID := r.PathValue("id")
	q := r.URL.Query()
	path := strings.TrimSpace(q.Get("path"))
	if path == "" {
		writeJSONError(w, http.StatusBadRequest, "path is required")
		return
	}
	recursive := parseBoolQuery(q.Get("recursive"))
	data, status, msg := h.runFileTask(r, deviceID, "file_delete", map[string]any{
		"path": path, "recursive": recursive,
	}, fileTaskTimeoutSeconds)
	detail := path
	if recursive {
		detail += " recursive"
	}
	h.recordAudit(AuditEntry{
		Actor: roleFrom(r), Action: "file_delete", DeviceID: deviceID,
		Remote: remoteHost(r.RemoteAddr), Detail: detail,
	})
	if status != http.StatusOK {
		writeJSONError(w, status, msg)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}
