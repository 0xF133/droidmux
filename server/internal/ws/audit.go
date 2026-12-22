package ws

import (
	"net"
	"strconv"
	"sync"
	"time"
)

const defaultAuditLimit = 500

// AuditEntry is one security-relevant server action. Secrets are never stored.
type AuditEntry struct {
	Time     time.Time `json:"time"`
	Actor    string    `json:"actor"`
	Action   string    `json:"action"`
	DeviceID string    `json:"device_id,omitempty"`
	TaskID   string    `json:"task_id,omitempty"`
	Remote   string    `json:"remote,omitempty"`
	Detail   string    `json:"detail,omitempty"`
}

type auditLog struct {
	mu      sync.Mutex
	limit   int
	entries []AuditEntry
}

func newAuditLog(limit int) *auditLog {
	if limit <= 0 {
		limit = defaultAuditLimit
	}
	return &auditLog{limit: limit, entries: make([]AuditEntry, 0, limit)}
}

func (a *auditLog) add(e AuditEntry) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.entries = append(a.entries, e)
	if len(a.entries) > a.limit {
		copy(a.entries, a.entries[len(a.entries)-a.limit:])
		a.entries = a.entries[:a.limit]
	}
}

// list returns up to limit entries, newest first.
func (a *auditLog) list(limit int) []AuditEntry {
	if limit <= 0 || limit > a.limit {
		limit = min(limitOrDefault(limit), a.limit)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	n := min(limit, len(a.entries))
	out := make([]AuditEntry, 0, n)
	for i := len(a.entries) - 1; i >= 0 && len(out) < n; i-- {
		out = append(out, a.entries[i])
	}
	return out
}

func limitOrDefault(limit int) int {
	if limit <= 0 {
		return 200
	}
	return limit
}

func remoteHost(addr string) string {
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

func parseAuditLimit(raw string) int {
	if raw == "" {
		return 200
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 200
	}
	if n > 500 {
		n = 500
	}
	return n
}

func (h *Hub) recordAudit(e AuditEntry) {
	if e.Time.IsZero() {
		e.Time = h.now()
	}
	h.audit.add(e)
	h.log.Info("audit",
		"actor", e.Actor, "action", e.Action, "device_id", e.DeviceID,
		"task_id", e.TaskID, "remote", e.Remote, "detail", e.Detail)
}
