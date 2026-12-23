package ws

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/apache/fory/go/fory/optional"

	"droidmux/protocol"
	"droidmux/server/internal/store"
	"droidmux/server/internal/taskqueue"
)

func openHubStore(t *testing.T) *store.FileStore {
	t.Helper()
	dir := t.TempDir()
	fs, err := store.Open(store.FileConfig{
		SnapshotPath: filepath.Join(dir, "state.json"),
		HistoryDir:   dir,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = fs.Close() })
	return fs
}

func TestOperatorEventSequenceMonotonic(t *testing.T) {
	e := newTestEnv(t)
	op := e.dial("/ws/operator")
	snap := readEvent(t, op)
	if snap.Type != EventSnapshot {
		t.Fatalf("first event = %+v", snap)
	}
	dev := e.dial("/ws/device")
	e.registerDevice(t, dev, "dev-1", []string{"shell"}, "14", "Pixel 8")
	online := waitForEvent(t, op, EventDeviceOnline)
	if online.Seq != snap.Seq+1 {
		t.Fatalf("device_online seq = %d, want %d", online.Seq, snap.Seq+1)
	}
	e.sendHeartbeat(t, dev, "dev-1", "idle", "")
	hb := waitForEvent(t, op, EventHeartbeat)
	if hb.Seq <= online.Seq {
		t.Fatalf("heartbeat seq = %d, want > %d", hb.Seq, online.Seq)
	}
	// A new operator snapshot reports the latest sequence.
	op2 := e.dial("/ws/operator")
	snap2 := readEvent(t, op2)
	if snap2.Seq != hb.Seq {
		t.Fatalf("second snapshot seq = %d, want %d", snap2.Seq, hb.Seq)
	}
}

func TestTaskHistoryAndAuditServedFromStore(t *testing.T) {
	fs := openHubStore(t)
	e := newTestEnv(t, WithStore(fs))
	dev := e.dial("/ws/device")
	e.registerDevice(t, dev, "dev-1", []string{"shell"}, "14", "Pixel 8")
	e.waitDevice("dev-1")
	status, taskID := e.createTask("dev-1", "shell", json.RawMessage(`{"cmd":"id"}`), 30)
	if status != http.StatusCreated {
		t.Fatalf("createTask status = %d", status)
	}
	readEnvelope(t, dev, 2*time.Second)
	e.sendResult(t, dev, protocol.ResultPayload{
		TaskId: taskID, Status: "ok", Data: []byte(`{"uid":2000}`), ErrorCode: optional.Some(""),
	})
	eventually(t, "task completed", func() bool {
		_, task := e.getTask(taskID)
		return task.Status == taskqueue.StatusCompleted
	})

	// A fresh hub over the same store (simulating restart) can still serve
	// the finalized task and the audit trail.
	e2 := newTestEnv(t, WithStore(fs))
	resp, err := http.Get(e2.srv.URL + "/api/tasks?device_id=dev-1&status=completed&limit=10")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var page struct {
		Tasks      []taskqueue.Task `json:"tasks"`
		NextCursor string           `json:"next_cursor"`
		HasMore    bool             `json:"has_more"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&page); err != nil {
		t.Fatal(err)
	}
	if len(page.Tasks) != 1 || page.Tasks[0].TaskID != taskID || page.Tasks[0].Seq == 0 {
		t.Fatalf("persisted history page = %+v", page)
	}
	if page.HasMore || page.NextCursor != "" {
		t.Fatalf("unexpected pagination fields: %+v", page)
	}

	st, got := e2.getTask(taskID)
	if st != http.StatusOK || got.TaskID != taskID || got.Result == nil {
		t.Fatalf("get historical task = %d, %+v", st, got)
	}

	// Terminal historical tasks cannot be cancelled again.
	cancelResp, err := http.Post(e2.srv.URL+"/api/tasks/"+taskID+"/cancel", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = cancelResp.Body.Close()
	if cancelResp.StatusCode != http.StatusConflict {
		t.Fatalf("cancel historical task status = %d, want 409", cancelResp.StatusCode)
	}

	resp2, err := http.Get(e2.srv.URL + "/api/audit?action=task_create&limit=10")
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	var audit struct {
		Entries    []store.AuditRecord `json:"entries"`
		NextCursor string              `json:"next_cursor"`
		HasMore    bool                `json:"has_more"`
	}
	if err := json.NewDecoder(resp2.Body).Decode(&audit); err != nil {
		t.Fatal(err)
	}
	if len(audit.Entries) != 1 || audit.Entries[0].Action != "task_create" || audit.Entries[0].Hash == "" || audit.Entries[0].Seq == 0 {
		t.Fatalf("persisted audit = %+v", audit)
	}
}
