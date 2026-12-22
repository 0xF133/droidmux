package state

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/apache/fory/go/fory/optional"

	"droidmux/protocol"
	"droidmux/server/internal/registry"
	"droidmux/server/internal/taskqueue"
)

func TestSaveLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	now := time.Unix(1700000000, 0)

	reg := registry.New()
	reg.Register(protocol.RegisterPayload{
		DeviceId: "dev-1", Capabilities: []string{"shell"}, AndroidVersion: "14", Model: "M",
	}, now)
	q := taskqueue.New()
	task := q.Enqueue("dev-1", "shell", json.RawMessage(`{"cmd":"id"}`), 10, now)
	if _, ok := q.ClaimNext("dev-1", "msg-1", now.Add(time.Second), nil); !ok {
		t.Fatal("ClaimNext failed")
	}
	if _, ok := q.Complete(protocol.ResultPayload{
		TaskId: task.TaskID, Status: "ok", Data: []byte(`{"uid":2000}`), ErrorCode: optional.Some(""),
	}, now.Add(2*time.Second)); !ok {
		t.Fatal("Complete failed")
	}

	if err := Save(path, reg, q); err != nil {
		t.Fatalf("Save error = %v", err)
	}
	reg2 := registry.New()
	q2 := taskqueue.New()
	if err := Load(path, reg2, q2); err != nil {
		t.Fatalf("Load error = %v", err)
	}
	if d, ok := reg2.Get("dev-1"); !ok || d.Online || d.Model != "M" {
		t.Errorf("restored device = %+v, ok=%v", d, ok)
	}
	got, ok := q2.Get(task.TaskID)
	if !ok || got.Status != taskqueue.StatusCompleted || got.Result == nil || string(got.Result.Data) != `{"uid":2000}` {
		t.Errorf("restored task = %+v, ok=%v", got, ok)
	}

	if err := Load(filepath.Join(dir, "missing.json"), registry.New(), taskqueue.New()); err != nil {
		t.Errorf("Load missing file error = %v", err)
	}
}
