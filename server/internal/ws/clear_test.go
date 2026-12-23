package ws

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/apache/fory/go/fory/optional"

	"droidmux/protocol"
	"droidmux/server/internal/taskqueue"
)

func doAuthReq(t *testing.T, method, url, token string, body []byte) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

func TestClearTaskHistoryEndpoint(t *testing.T) {
	e := newTestEnv(t, WithRoleTokens(map[string]string{"admin": "admin", "operator": "operator"}))
	dev := e.dial("/ws/device")
	e.registerDevice(t, dev, "dev-1", []string{"shell"}, "14", "Pixel")
	eventually(t, "device online", func() bool {
		d, ok := e.reg.Get("dev-1")
		return ok && d.Online
	})
	status, body := doAuthReq(t, "POST", e.srv.URL+"/api/devices/dev-1/tasks", "operator",
		[]byte(`{"task_type":"shell","params":{"cmd":"id"},"timeout":10}`))
	if status != http.StatusCreated {
		t.Fatalf("create task = %d %s", status, body)
	}
	var created struct {
		TaskID string `json:"task_id"`
	}
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	env := readEnvelope(t, dev, 2*time.Second)
	var tp protocol.TaskPayload
	if err := env.DecodePayload(&tp); err != nil {
		t.Fatal(err)
	}
	e.sendResult(t, dev, protocol.ResultPayload{
		TaskId: tp.TaskId, Status: "ok", Data: []byte(`{}`), ErrorCode: optional.Some(""),
	})
	eventually(t, "task completed", func() bool {
		_, b := doAuthReq(t, "GET", e.srv.URL+"/api/tasks/"+created.TaskID, "admin", nil)
		var task taskqueue.Task
		if json.Unmarshal(b, &task) != nil {
			return false
		}
		return task.Status == taskqueue.StatusCompleted
	})

	if status, _ := doAuthReq(t, "DELETE", e.srv.URL+"/api/tasks?device_id=dev-1", "operator", nil); status != http.StatusForbidden {
		t.Fatalf("operator clear = %d, want 403", status)
	}
	if status, _ := doAuthReq(t, "DELETE", e.srv.URL+"/api/tasks?device_id=dev-1", "admin", nil); status != http.StatusOK {
		t.Fatalf("admin clear = %d", status)
	}
	status, body = doAuthReq(t, "GET", e.srv.URL+"/api/tasks?device_id=dev-1", "admin", nil)
	if status != http.StatusOK {
		t.Fatalf("list after clear = %d %s", status, body)
	}
	var page struct {
		Tasks []taskqueue.Task `json:"tasks"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Tasks) != 0 {
		t.Fatalf("tasks after clear = %+v", page.Tasks)
	}
	found := false
	for _, a := range e.hub.audit.list(50) {
		if a.Action == "task_history_clear" && a.DeviceID == "dev-1" {
			found = true
		}
	}
	if !found {
		t.Fatal("task_history_clear audit missing")
	}
}
