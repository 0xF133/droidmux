// Package store defines persistence interfaces for hot state snapshots and
// append-only task/audit history.
package store

import (
	"encoding/base64"
	"errors"
	"strconv"
	"time"

	"droidmux/server/internal/registry"
	"droidmux/server/internal/taskqueue"
)

const (
	// HistoryVersion is the current snapshot schema version.
	HistoryVersion = 2

	DefaultTaskLimit  = 50
	MaxTaskLimit      = 200
	DefaultAuditLimit = 200
	MaxAuditLimit     = 500

	DefaultMaxBytes int64 = 8 << 20
	DefaultKeep           = 5
)

// ErrInvalidCursor is returned when a pagination cursor cannot be decoded.
var ErrInvalidCursor = errors.New("store: invalid cursor")

// Snapshot is the hot state persisted atomically (devices plus tasks that are
// still pending, dispatched, or in-flight/timed-out).
type Snapshot struct {
	Version int               `json:"version"`
	Devices []registry.Device `json:"devices"`
	Tasks   []taskqueue.Task  `json:"tasks"`
}

// AuditRecord is one persisted security-relevant action. Seq, PrevHash and
// Hash are assigned by the store's hash chain.
type AuditRecord struct {
	Seq      uint64    `json:"seq,omitempty"`
	Time     time.Time `json:"time"`
	Actor    string    `json:"actor"`
	Action   string    `json:"action"`
	DeviceID string    `json:"device_id,omitempty"`
	TaskID   string    `json:"task_id,omitempty"`
	Remote   string    `json:"remote,omitempty"`
	Detail   string    `json:"detail,omitempty"`
	PrevHash string    `json:"prev_hash,omitempty"`
	Hash     string    `json:"hash,omitempty"`
}

// TaskQuery filters task history. Ordering is newest journal sequence first.
type TaskQuery struct {
	TaskID   string
	DeviceID string
	TaskType string
	Status   string
	From     time.Time
	To       time.Time
	Cursor   string
	Limit    int
}

// AuditQuery filters audit history. Ordering is newest sequence first.
type AuditQuery struct {
	Actor    string
	Action   string
	DeviceID string
	From     time.Time
	To       time.Time
	Cursor   string
	Limit    int
}

type TaskPage struct {
	Tasks      []taskqueue.Task
	NextCursor string
	HasMore    bool
}

type AuditPage struct {
	Entries    []AuditRecord
	NextCursor string
	HasMore    bool
}

// Store is the persistence boundary used by the C2 controller.
type Store interface {
	LoadSnapshot() (Snapshot, error)
	SaveSnapshot(Snapshot) error
	AppendTask(taskqueue.Task) error
	AppendAudit(AuditRecord) error
	QueryTasks(TaskQuery) (TaskPage, error)
	ClearTasks(deviceID string) error
	QueryAudit(AuditQuery) (AuditPage, error)
	Close() error
}

// EncodeCursor encodes a journal sequence into an opaque cursor.
func EncodeCursor(seq uint64) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatUint(seq, 10)))
}

// DecodeCursor decodes a cursor produced by EncodeCursor.
func DecodeCursor(cursor string) (uint64, error) {
	if cursor == "" {
		return 0, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return 0, ErrInvalidCursor
	}
	n, err := strconv.ParseUint(string(raw), 10, 64)
	if err != nil {
		return 0, ErrInvalidCursor
	}
	return n, nil
}

func TaskTime(t taskqueue.Task) time.Time {
	if !t.CompletedAt.IsZero() {
		return t.CompletedAt
	}
	return t.CreatedAt
}

func MatchTask(t taskqueue.Task, q TaskQuery) bool {
	if q.TaskID != "" && t.TaskID != q.TaskID {
		return false
	}
	if q.DeviceID != "" && t.DeviceID != q.DeviceID {
		return false
	}
	if q.TaskType != "" && t.TaskType != q.TaskType {
		return false
	}
	if q.Status != "" && string(t.Status) != q.Status {
		return false
	}
	if !q.From.IsZero() || !q.To.IsZero() {
		ts := TaskTime(t)
		if !q.From.IsZero() && ts.Before(q.From) {
			return false
		}
		if !q.To.IsZero() && ts.After(q.To) {
			return false
		}
	}
	return true
}

func MatchAudit(a AuditRecord, q AuditQuery) bool {
	if q.Actor != "" && a.Actor != q.Actor {
		return false
	}
	if q.Action != "" && a.Action != q.Action {
		return false
	}
	if q.DeviceID != "" && a.DeviceID != q.DeviceID {
		return false
	}
	if !q.From.IsZero() && a.Time.Before(q.From) {
		return false
	}
	if !q.To.IsZero() && a.Time.After(q.To) {
		return false
	}
	return true
}

func clampLimit(limit, def, max int) int {
	if limit <= 0 {
		return def
	}
	if limit > max {
		return max
	}
	return limit
}
