package ws

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/apache/fory/go/fory/optional"

	"droidmux/protocol"
	"droidmux/server/internal/taskqueue"
)

func TestSubmitTaskWaitSuccessAndValidation(t *testing.T) {
	e := newTestEnv(t)
	dev := e.dial("/ws/device")
	e.registerDevice(t, dev, "dev-1", []string{"shell", "file_list"}, "14", "Pixel 8")
	e.waitDevice("dev-1")

	type outcome struct {
		task taskqueue.Task
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		task, err := e.hub.SubmitTaskWait(context.Background(), "dev-1", "file_list", json.RawMessage(`{"path":"/"}`), 10)
		done <- outcome{task, err}
	}()
	env := readEnvelope(t, dev, 2*time.Second)
	var tp protocol.TaskPayload
	if err := env.DecodePayload(&tp); err != nil {
		t.Fatal(err)
	}
	if env.Type != protocol.TypeTask || tp.TaskType != "file_list" || string(tp.Params) != `{"path":"/"}` {
		t.Fatalf("task envelope = %+v payload = %+v", env, tp)
	}
	const resultJSON = `{"path":"/","entries":[],"truncated":false}`
	e.sendResult(t, dev, protocol.ResultPayload{
		TaskId: tp.TaskId, Status: "ok", Data: []byte(resultJSON), ErrorCode: optional.Some(""),
	})
	out := <-done
	if out.err != nil || out.task.Status != taskqueue.StatusCompleted || out.task.Result == nil || string(out.task.Result.Data) != resultJSON {
		t.Fatalf("SubmitTaskWait = %+v, %v", out.task, out.err)
	}

	if _, err := e.hub.SubmitTaskWait(context.Background(), "missing", "file_list", nil, 5); !errors.Is(err, ErrDeviceNotFound) {
		t.Fatalf("missing device err = %v", err)
	}
	if _, err := e.hub.SubmitTaskWait(context.Background(), "dev-1", "file_delete", nil, 5); !errors.Is(err, ErrTaskUnsupported) {
		t.Fatalf("unsupported task err = %v", err)
	}
}

func TestSubmitTaskWaitTimeoutCancelsAndOffline(t *testing.T) {
	e := newTestEnv(t)
	dev := e.dial("/ws/device")
	e.registerDevice(t, dev, "dev-1", []string{"file_list", "cancel"}, "14", "Pixel 8")
	e.waitDevice("dev-1")

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := e.hub.SubmitTaskWait(ctx, "dev-1", "file_list", json.RawMessage(`{"path":"/"}`), 10)
	if err == nil {
		t.Fatal("SubmitTaskWait unexpectedly succeeded")
	}
	if !errors.Is(err, ErrWaitTimeout) && !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout err = %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("wait took too long: %v", time.Since(start))
	}
	// The dispatched task must have been cancelled and the waiter removed.
	env := readEnvelope(t, dev, 2*time.Second)
	var tp protocol.TaskPayload
	if err := env.DecodePayload(&tp); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.q.Get(tp.TaskId); !ok {
		t.Fatalf("task %s missing", tp.TaskId)
	}
	tsk, _ := e.q.Get(tp.TaskId)
	if tsk.Status != taskqueue.StatusCancelled {
		t.Fatalf("task status = %s, want cancelled", tsk.Status)
	}
	e.hub.waitMu.Lock()
	remaining := len(e.hub.waiters)
	e.hub.waitMu.Unlock()
	if remaining != 0 {
		t.Fatalf("waiters remaining = %d", remaining)
	}

	// Offline device fails fast.
	e.reg.SetOffline("dev-1")
	if _, err := e.hub.SubmitTaskWait(context.Background(), "dev-1", "file_list", nil, 5); !errors.Is(err, ErrDeviceOffline) {
		t.Fatalf("offline err = %v", err)
	}
}

type httpResult struct {
	status int
	header http.Header
	body   []byte
}

func (e *testEnv) plainRequest(method, path string, token string) httpResult {
	e.t.Helper()
	req, err := http.NewRequest(method, e.srv.URL+path, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return httpResult{status: resp.StatusCode, header: resp.Header, body: data}
}

func (e *testEnv) fileRequest(method, path string, body []byte, token string, resultData string, resultStatus string, resultErr string) httpResult {
	e.t.Helper()
	req, err := http.NewRequest(method, e.srv.URL+path, bytes.NewReader(body))
	if err != nil {
		e.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	done := make(chan httpResult, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- httpResult{status: 0}
			return
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		done <- httpResult{status: resp.StatusCode, header: resp.Header, body: data}
	}()
	env := readEnvelope(e.t, e.devConn, 2*time.Second)
	var tp protocol.TaskPayload
	if err := env.DecodePayload(&tp); err != nil {
		e.t.Fatal(err)
	}
	if resultStatus == "" {
		resultStatus = "ok"
	}
	e.sendResult(e.t, e.devConn, protocol.ResultPayload{
		TaskId: tp.TaskId, Status: resultStatus, Data: []byte(resultData), ErrorCode: optional.Some(resultErr),
	})
	select {
	case res := <-done:
		return res
	case <-time.After(2 * time.Second):
		e.t.Fatal("http file request did not complete")
	}
	return httpResult{}
}

func TestFileEndpointsAndRBAC(t *testing.T) {
	e := newTestEnv(t, WithRoleTokens(map[string]string{"viewer": "viewer", "operator": "operator"}))
	dev := e.dial("/ws/device")
	e.registerDevice(t, dev, "dev-1", []string{"file_list", "file_get", "file_put", "file_delete"}, "14", "Pixel 8")
	eventually(t, "device online", func() bool {
		d, ok := e.reg.Get("dev-1")
		return ok && d.Online
	})
	e.devConn = dev

	listJSON := `{"path":"/data","entries":[{"name":"a.txt","kind":"file","size":1,"mode":"0644","mtime":1}],"truncated":false}`
	res := e.fileRequest("GET", "/api/devices/dev-1/files?path=/data", nil, "viewer", listJSON, "", "")
	if res.status != http.StatusOK || string(res.body) != listJSON {
		t.Fatalf("list = %d %s", res.status, res.body)
	}
	if res.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("cache-control = %q", res.header.Get("Cache-Control"))
	}

	// viewer cannot delete
	res = e.plainRequest("DELETE", "/api/devices/dev-1/files?path=/data/a.txt", "viewer")
	if res.status != http.StatusForbidden {
		t.Fatalf("viewer delete = %d", res.status)
	}
	// operator can delete
	res = e.fileRequest("DELETE", "/api/devices/dev-1/files?path=/data/a.txt", nil, "operator", `{"path":"/data/a.txt","deleted":true}`, "", "")
	if res.status != http.StatusOK {
		t.Fatalf("operator delete = %d %s", res.status, res.body)
	}

	// missing path rejected before touching device
	res = e.plainRequest("GET", "/api/devices/dev-1/files", "viewer")
	if res.status != http.StatusBadRequest {
		t.Fatalf("missing path status = %d", res.status)
	}
}

func TestFileUploadDownloadAndErrorMapping(t *testing.T) {
	e := newTestEnv(t)
	dev := e.dial("/ws/device")
	e.registerDevice(t, dev, "dev-1", []string{"file_list", "file_get", "file_put", "file_delete"}, "14", "Pixel 8")
	e.waitDevice("dev-1")
	e.devConn = dev

	// Upload raw bytes: verify the device receives base64 params.
	uploadBody := []byte("hello")
	done := make(chan httpResult, 1)
	go func() {
		req, _ := http.NewRequest("PUT", e.srv.URL+"/api/devices/dev-1/files/content?path=/tmp/x&append=1&mode=640&create_dir=1", bytes.NewReader(uploadBody))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			done <- httpResult{status: 0}
			return
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		done <- httpResult{status: resp.StatusCode, body: data}
	}()
	env := readEnvelope(t, dev, 2*time.Second)
	var tp protocol.TaskPayload
	if err := env.DecodePayload(&tp); err != nil {
		t.Fatal(err)
	}
	if tp.TaskType != "file_put" {
		t.Fatalf("task type = %q", tp.TaskType)
	}
	var putParams map[string]any
	if err := json.Unmarshal(tp.Params, &putParams); err != nil {
		t.Fatal(err)
	}
	if putParams["path"] != "/tmp/x" || putParams["data_b64"] != base64.StdEncoding.EncodeToString(uploadBody) ||
		putParams["append"] != true || putParams["mode"] != "640" || putParams["create_dir"] != true {
		t.Fatalf("put params = %+v", putParams)
	}
	putResult := `{"path":"/tmp/x","size":5,"offset":0,"sha256":"abc"}`
	e.sendResult(t, dev, protocol.ResultPayload{TaskId: tp.TaskId, Status: "ok", Data: []byte(putResult), ErrorCode: optional.Some("")})
	ur := <-done
	if ur.status != http.StatusOK || string(ur.body) != putResult {
		t.Fatalf("upload = %d %s", ur.status, ur.body)
	}

	// Download returns raw bytes and headers.
	getResult := `{"path":"/tmp/x","offset":0,"size":5,"data_b64":"aGVsbG8=","eof":true,"sha256":"abc"}`
	gr := e.fileRequest("GET", "/api/devices/dev-1/files/content?path=/tmp/x&offset=0&limit=1048576", nil, "", getResult, "", "")
	if gr.status != http.StatusOK || string(gr.body) != "hello" {
		t.Fatalf("download = %d %q", gr.status, gr.body)
	}
	if gr.header.Get("X-DroidMux-EOF") != "true" || gr.header.Get("X-DroidMux-Size") != "5" ||
		gr.header.Get("X-DroidMux-SHA256") != "abc" || gr.header.Get("X-DroidMux-Offset") != "0" {
		t.Fatalf("download headers = %v", gr.header)
	}

	// Agent E_NOT_FOUND maps to 404.
	er := e.fileRequest("GET", "/api/devices/dev-1/files/content?path=/missing", nil, "", `{"error":"no such file"}`, "error", "E_NOT_FOUND")
	if er.status != http.StatusNotFound || !strings.Contains(string(er.body), "no such file") {
		t.Fatalf("not found mapping = %d %s", er.status, er.body)
	}
	// Agent E_NOT_EMPTY maps to 409.
	er = e.fileRequest("DELETE", "/api/devices/dev-1/files?path=/data", nil, "", `{"error":"directory is not empty"}`, "error", "E_NOT_EMPTY")
	if er.status != http.StatusConflict {
		t.Fatalf("not empty mapping = %d %s", er.status, er.body)
	}

	// Audit trail records file actions for the admin default actor.
	entries := e.hub.audit.list(50)
	actions := map[string]bool{}
	for _, a := range entries {
		actions[a.Action] = true
	}
	if !actions["file_upload"] || !actions["file_download"] || !actions["file_delete"] {
		t.Fatalf("audit actions = %v", actions)
	}
}
