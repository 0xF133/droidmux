package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"droidmux/server/internal/registry"
	"droidmux/server/internal/taskqueue"
)

func openTest(t *testing.T, dir string, maxBytes int64, keep int) *FileStore {
	t.Helper()
	fs, err := Open(FileConfig{
		SnapshotPath: filepath.Join(dir, "state.json"),
		HistoryDir:   dir,
		MaxBytes:     maxBytes,
		Keep:         keep,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = fs.Close() })
	return fs
}

func mkTask(id, device, typ string, status taskqueue.Status, at time.Time) taskqueue.Task {
	return taskqueue.Task{
		TaskID: id, DeviceID: device, TaskType: typ, Status: status,
		CreatedAt: at, CompletedAt: at.Add(time.Second),
		Params: json.RawMessage(`{}`),
	}
}

func TestTaskHistoryPaginationAndFilters(t *testing.T) {
	dir := t.TempDir()
	fs := openTest(t, dir, DefaultMaxBytes, DefaultKeep)
	base := time.Unix(1700000000, 0)
	tasks := []taskqueue.Task{
		mkTask("t1", "d1", "shell", taskqueue.StatusCompleted, base),
		mkTask("t2", "d2", "shell", taskqueue.StatusFailed, base.Add(time.Second)),
		mkTask("t3", "d1", "ping", taskqueue.StatusCancelled, base.Add(2*time.Second)),
		mkTask("t4", "d1", "shell", taskqueue.StatusCompleted, base.Add(3*time.Second)),
		mkTask("t5", "d2", "shell", taskqueue.StatusCompleted, base.Add(4*time.Second)),
	}
	for _, task := range tasks {
		if err := fs.AppendTask(task); err != nil {
			t.Fatalf("AppendTask(%s): %v", task.TaskID, err)
		}
	}
	first, err := fs.QueryTasks(TaskQuery{Limit: 2})
	if err != nil {
		t.Fatalf("QueryTasks: %v", err)
	}
	if len(first.Tasks) != 2 || first.Tasks[0].TaskID != "t5" || first.Tasks[1].TaskID != "t4" || !first.HasMore {
		t.Fatalf("first page = %+v", first)
	}
	if first.Tasks[0].Seq == 0 {
		t.Fatal("task seq not assigned")
	}
	second, err := fs.QueryTasks(TaskQuery{Limit: 2, Cursor: first.NextCursor})
	if err != nil {
		t.Fatalf("QueryTasks page 2: %v", err)
	}
	if len(second.Tasks) != 2 || second.Tasks[0].TaskID != "t3" || second.Tasks[1].TaskID != "t2" || !second.HasMore {
		t.Fatalf("second page = %+v", second)
	}
	third, err := fs.QueryTasks(TaskQuery{Limit: 2, Cursor: second.NextCursor})
	if err != nil {
		t.Fatalf("QueryTasks page 3: %v", err)
	}
	if len(third.Tasks) != 1 || third.Tasks[0].TaskID != "t1" || third.HasMore {
		t.Fatalf("third page = %+v", third)
	}

	filtered, err := fs.QueryTasks(TaskQuery{DeviceID: "d1", TaskType: "shell", Status: "completed", Limit: 10})
	if err != nil {
		t.Fatalf("QueryTasks filtered: %v", err)
	}
	if len(filtered.Tasks) != 2 || filtered.Tasks[0].TaskID != "t4" || filtered.Tasks[1].TaskID != "t1" {
		t.Fatalf("filtered = %+v", filtered)
	}
	byTime, err := fs.QueryTasks(TaskQuery{From: base.Add(2 * time.Second), To: base.Add(3 * time.Second), Limit: 10})
	if err != nil {
		t.Fatalf("QueryTasks by time: %v", err)
	}
	if len(byTime.Tasks) != 2 || byTime.Tasks[0].TaskID != "t3" || byTime.Tasks[1].TaskID != "t2" {
		t.Fatalf("byTime = %+v", byTime)
	}
	byID, err := fs.QueryTasks(TaskQuery{TaskID: "t2", Limit: 1})
	if err != nil || len(byID.Tasks) != 1 || byID.Tasks[0].TaskID != "t2" {
		t.Fatalf("byID = %+v, %v", byID, err)
	}
	if _, err := fs.QueryTasks(TaskQuery{Cursor: "!!!"}); err != ErrInvalidCursor {
		t.Fatalf("invalid cursor err = %v", err)
	}
}

func TestAuditPersistsAcrossRestartWithChain(t *testing.T) {
	dir := t.TempDir()
	fs, err := Open(FileConfig{SnapshotPath: filepath.Join(dir, "state.json"), HistoryDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0)
	for i, action := range []string{"task_create", "task_cancel", "task_create"} {
		if err := fs.AppendAudit(AuditRecord{
			Time: now.Add(time.Duration(i) * time.Second), Actor: "admin", Action: action, DeviceID: "d1",
		}); err != nil {
			t.Fatalf("AppendAudit: %v", err)
		}
	}
	if err := fs.Close(); err != nil {
		t.Fatal(err)
	}
	fs, err = Open(FileConfig{SnapshotPath: filepath.Join(dir, "state.json"), HistoryDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	page, err := fs.QueryAudit(AuditQuery{Limit: 2})
	if err != nil {
		t.Fatalf("QueryAudit: %v", err)
	}
	if len(page.Entries) != 2 || page.Entries[0].Seq != 3 || page.Entries[1].Seq != 2 || !page.HasMore {
		t.Fatalf("audit page = %+v", page)
	}
	if page.Entries[0].Hash == "" || page.Entries[1].Hash == "" {
		t.Fatal("audit hash missing")
	}
	page2, err := fs.QueryAudit(AuditQuery{Limit: 10, Cursor: page.NextCursor})
	if err != nil || len(page2.Entries) != 1 || page2.Entries[0].Action != "task_create" {
		t.Fatalf("audit page2 = %+v, %v", page2, err)
	}
	if err := fs.AppendAudit(AuditRecord{Time: now.Add(10 * time.Second), Actor: "device", Action: "device_register"}); err != nil {
		t.Fatalf("AppendAudit after restart: %v", err)
	}
	all, err := fs.QueryAudit(AuditQuery{Limit: 10})
	if err != nil || len(all.Entries) != 4 || all.Entries[0].Seq != 4 {
		t.Fatalf("audit after restart = %+v, %v", all, err)
	}
	// Verify the full hash chain on disk.
	data, err := os.ReadFile(filepath.Join(dir, "audit-000001.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	prev := ""
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		var env envelope
		if err := json.Unmarshal([]byte(line), &env); err != nil {
			t.Fatal(err)
		}
		var rec AuditRecord
		if err := json.Unmarshal(env.Data, &rec); err != nil {
			t.Fatal(err)
		}
		if rec.PrevHash != prev || rec.Hash != auditHash(prev, rec) {
			t.Fatalf("broken chain at seq %d", env.Seq)
		}
		prev = rec.Hash
	}
	filtered, err := fs.QueryAudit(AuditQuery{Action: "task_cancel", Limit: 10})
	if err != nil || len(filtered.Entries) != 1 || filtered.Entries[0].Seq != 2 {
		t.Fatalf("audit filtered = %+v, %v", filtered, err)
	}
}

func TestRotationRetentionAndTruncatedTail(t *testing.T) {
	dir := t.TempDir()
	fs, err := Open(FileConfig{
		SnapshotPath: filepath.Join(dir, "state.json"), HistoryDir: dir, MaxBytes: 200, Keep: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	base := time.Unix(1700000000, 0)
	for i := 0; i < 20; i++ {
		id := "task-" + pad6(i)
		if err := fs.AppendTask(mkTask(id, "d1", "shell", taskqueue.StatusCompleted, base.Add(time.Duration(i)*time.Second))); err != nil {
			t.Fatalf("AppendTask: %v", err)
		}
	}
	if err := fs.Close(); err != nil {
		t.Fatal(err)
	}
	segs, _ := filepath.Glob(filepath.Join(dir, "tasks-*.jsonl"))
	if len(segs) != 2 {
		t.Fatalf("segments = %d, want 2", len(segs))
	}
	// Append a partial line to the newest segment to simulate a crash.
	last := segs[len(segs)-1]
	f, err := os.OpenFile(last, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"seq":999,"ts":"2023-11-14T22:13:20Z","data":{"task_id":"brok`); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	fs, err = Open(FileConfig{
		SnapshotPath: filepath.Join(dir, "state.json"), HistoryDir: dir, MaxBytes: 200, Keep: 2,
	})
	if err != nil {
		t.Fatalf("Open after crash: %v", err)
	}
	defer fs.Close()
	if err := fs.AppendTask(mkTask("task-after", "d1", "shell", taskqueue.StatusCompleted, base.Add(100*time.Second))); err != nil {
		t.Fatalf("AppendTask after crash: %v", err)
	}
	page, err := fs.QueryTasks(TaskQuery{Limit: 10})
	if err != nil {
		t.Fatalf("QueryTasks: %v", err)
	}
	if len(page.Tasks) == 0 || page.Tasks[0].TaskID != "task-after" {
		t.Fatalf("newest after crash = %+v", page.Tasks)
	}
	data, err := os.ReadFile(last)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `"brok`) {
		t.Fatal("partial tail was not truncated")
	}
}

func TestSnapshotMigrationAndRoundTrip(t *testing.T) {
	dir := t.TempDir()
	snapPath := filepath.Join(dir, "state.json")
	legacy := Snapshot{
		Devices: []registry.Device{{DeviceID: "d1", Model: "m"}},
		Tasks: []taskqueue.Task{
			mkTask("old-done", "d1", "shell", taskqueue.StatusCompleted, time.Unix(1700000000, 0)),
			mkTask("old-timeout", "d1", "shell", taskqueue.StatusTimedOut, time.Unix(1700000001, 0)),
			{
				TaskID: "active", DeviceID: "d1", TaskType: "shell", Status: taskqueue.StatusPending,
				CreatedAt: time.Unix(1700000002, 0), Params: json.RawMessage(`{}`),
			},
		},
	}
	data, _ := json.Marshal(legacy)
	if err := os.WriteFile(snapPath, data, 0o600); err != nil {
		t.Fatal(err)
	}
	fs, err := Open(FileConfig{SnapshotPath: snapPath, HistoryDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	snap, err := fs.LoadSnapshot()
	if err != nil {
		t.Fatalf("LoadSnapshot: %v", err)
	}
	if snap.Version != HistoryVersion || len(snap.Devices) != 1 || len(snap.Tasks) != 1 || snap.Tasks[0].TaskID != "active" {
		t.Fatalf("normalized snapshot = %+v", snap)
	}
	hist, err := fs.QueryTasks(TaskQuery{Limit: 10})
	if err != nil || len(hist.Tasks) != 2 {
		t.Fatalf("migrated history = %+v, %v", hist, err)
	}
	var onDisk Snapshot
	raw, _ := os.ReadFile(snapPath)
	if err := json.Unmarshal(raw, &onDisk); err != nil {
		t.Fatal(err)
	}
	if onDisk.Version != HistoryVersion || len(onDisk.Tasks) != 1 {
		t.Fatalf("snapshot on disk = %+v", onDisk)
	}
	// Second load must not duplicate migrated records.
	snap2, err := fs.LoadSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	_ = snap2
	hist2, _ := fs.QueryTasks(TaskQuery{Limit: 10})
	if len(hist2.Tasks) != 2 {
		t.Fatalf("history duplicated after second load: %d", len(hist2.Tasks))
	}
}

func TestStaleSnapshotTaskDroppedWhenAlreadyInHistory(t *testing.T) {
	dir := t.TempDir()
	fs, err := Open(FileConfig{SnapshotPath: filepath.Join(dir, "state.json"), HistoryDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0)
	done := mkTask("done-task", "d1", "shell", taskqueue.StatusCompleted, now)
	if err := fs.AppendTask(done); err != nil {
		t.Fatal(err)
	}
	stale := taskqueue.Task{
		TaskID: "done-task", DeviceID: "d1", TaskType: "shell",
		Status: taskqueue.StatusPending, CreatedAt: now, Params: json.RawMessage(`{}`),
	}
	active := taskqueue.Task{
		TaskID: "active-task", DeviceID: "d1", TaskType: "shell",
		Status: taskqueue.StatusPending, CreatedAt: now.Add(time.Second), Params: json.RawMessage(`{}`),
	}
	if err := fs.SaveSnapshot(Snapshot{Tasks: []taskqueue.Task{stale, active}}); err != nil {
		t.Fatal(err)
	}
	if err := fs.Close(); err != nil {
		t.Fatal(err)
	}
	fs, err = Open(FileConfig{SnapshotPath: filepath.Join(dir, "state.json"), HistoryDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer fs.Close()
	snap, err := fs.LoadSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Tasks) != 1 || snap.Tasks[0].TaskID != "active-task" {
		t.Fatalf("normalized active tasks = %+v", snap.Tasks)
	}
}

func TestClearTasksByDeviceAndAll(t *testing.T) {
	dir := t.TempDir()
	fs := openTest(t, dir, DefaultMaxBytes, DefaultKeep)
	base := time.Unix(1700000000, 0)
	for i := 0; i < 6; i++ {
		dev := "d1"
		if i%2 == 1 {
			dev = "d2"
		}
		if err := fs.AppendTask(mkTask(fmt.Sprintf("t%d", i), dev, "shell", taskqueue.StatusCompleted, base.Add(time.Duration(i)*time.Second))); err != nil {
			t.Fatal(err)
		}
	}
	if err := fs.ClearTasks("d1"); err != nil {
		t.Fatalf("ClearTasks(d1): %v", err)
	}
	d1, err := fs.QueryTasks(TaskQuery{DeviceID: "d1", Limit: 10})
	if err != nil || len(d1.Tasks) != 0 {
		t.Fatalf("d1 after clear = %+v, %v", d1, err)
	}
	all, err := fs.QueryTasks(TaskQuery{Limit: 10})
	if err != nil || len(all.Tasks) != 3 {
		t.Fatalf("remaining = %+v, %v", all, err)
	}
	for _, task := range all.Tasks {
		if task.DeviceID != "d2" {
			t.Fatalf("unexpected task after clear: %+v", task)
		}
	}
	if err := fs.AppendTask(mkTask("t-new", "d1", "shell", taskqueue.StatusCompleted, base.Add(10*time.Second))); err != nil {
		t.Fatal(err)
	}
	d1, _ = fs.QueryTasks(TaskQuery{DeviceID: "d1", Limit: 10})
	if len(d1.Tasks) != 1 || d1.Tasks[0].TaskID != "t-new" || d1.Tasks[0].Seq <= all.Tasks[0].Seq {
		t.Fatalf("new task after clear = %+v", d1)
	}
	if err := fs.ClearTasks(""); err != nil {
		t.Fatal(err)
	}
	all, _ = fs.QueryTasks(TaskQuery{Limit: 10})
	if len(all.Tasks) != 0 {
		t.Fatalf("all after clear = %+v", all)
	}
}
