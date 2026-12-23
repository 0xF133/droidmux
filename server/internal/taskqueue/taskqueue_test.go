package taskqueue

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/apache/fory/go/fory/optional"

	"droidmux/protocol"
)

func TestEnqueueAndClaimFIFO(t *testing.T) {
	q := New()
	now := time.Unix(1700000000, 0)
	t1 := q.Enqueue("dev-1", "shell", json.RawMessage(`{"cmd":"id"}`), 30, now)
	t2 := q.Enqueue("dev-1", "shell", json.RawMessage(`{"cmd":"ls"}`), 30, now)
	if t1.TaskID == "" || t1.TaskID == t2.TaskID {
		t.Fatalf("task ids not unique: %q, %q", t1.TaskID, t2.TaskID)
	}
	if t1.Status != StatusPending || t2.Status != StatusPending {
		t.Fatalf("new tasks status = %q, %q; want pending", t1.Status, t2.Status)
	}

	got, ok := q.ClaimNext("dev-1", "msg-1", now, nil)
	if !ok || got.TaskID != t1.TaskID {
		t.Fatalf("ClaimNext = %+v, %v; want first task", got, ok)
	}
	if got.Status != StatusDispatched || got.DispatchMsgID != "msg-1" || !got.DispatchedAt.Equal(now) {
		t.Errorf("claimed task = %+v", got)
	}

	// Only one in-flight task per device.
	if _, ok := q.ClaimNext("dev-1", "msg-x", now, nil); ok {
		t.Fatal("ClaimNext succeeded while a task was in flight")
	}

	done, ok := q.Complete(protocol.ResultPayload{
		TaskId: t1.TaskID, Status: "ok", Data: []byte(`{"uid":2000}`), ErrorCode: optional.Some(""),
	}, now.Add(time.Second))
	if !ok || done.Status != StatusCompleted || done.Result == nil {
		t.Fatalf("Complete = %+v, %v", done, ok)
	}
	if !done.CompletedAt.Equal(now.Add(time.Second)) {
		t.Errorf("CompletedAt = %v", done.CompletedAt)
	}

	got2, ok := q.ClaimNext("dev-1", "msg-2", now, nil)
	if !ok || got2.TaskID != t2.TaskID {
		t.Fatalf("second ClaimNext = %+v, %v; want second task", got2, ok)
	}
}

func TestClaimNextSkipsUnsupported(t *testing.T) {
	q := New()
	now := time.Unix(1700000000, 0)
	cam := q.Enqueue("dev-1", "camera", json.RawMessage(`{}`), 10, now)
	shell := q.Enqueue("dev-1", "shell", json.RawMessage(`{}`), 10, now)

	got, ok := q.ClaimNext("dev-1", "msg-1", now, func(taskType string) bool {
		return taskType == "shell"
	})
	if !ok || got.TaskID != shell.TaskID {
		t.Fatalf("ClaimNext = %+v, %v; want shell task", got, ok)
	}

	if _, ok := q.ClaimNext("dev-1", "msg-2", now, func(taskType string) bool {
		return taskType == "shell"
	}); ok {
		t.Fatal("ClaimNext should skip unsupported camera task")
	}

	listed := q.List()
	if len(listed) != 2 {
		t.Fatalf("List len = %d, want 2", len(listed))
	}
	for _, task := range listed {
		if task.TaskID == cam.TaskID && task.Status != StatusPending {
			t.Errorf("camera task status = %q, want pending", task.Status)
		}
	}
}

func TestCompleteFailureAndUnknown(t *testing.T) {
	q := New()
	now := time.Unix(1700000000, 0)
	task := q.Enqueue("dev-1", "shell", json.RawMessage(`{}`), 10, now)

	if _, ok := q.Complete(protocol.ResultPayload{TaskId: task.TaskID, Status: "ok", Data: []byte(`{}`), ErrorCode: optional.Some("")}, now); ok {
		t.Fatal("Complete succeeded for pending task")
	}
	if _, ok := q.Complete(protocol.ResultPayload{TaskId: "missing", Status: "ok", Data: []byte(`{}`), ErrorCode: optional.Some("")}, now); ok {
		t.Fatal("Complete succeeded for unknown task")
	}

	if _, ok := q.ClaimNext("dev-1", "msg-1", now, nil); !ok {
		t.Fatal("ClaimNext failed")
	}
	failed, ok := q.Complete(protocol.ResultPayload{
		TaskId: task.TaskID, Status: "error", Data: []byte(`{}`), ErrorCode: optional.Some("E_BOOM"),
	}, now)
	if !ok || failed.Status != StatusFailed || failed.Error != "E_BOOM" {
		t.Fatalf("failed task = %+v, %v", failed, ok)
	}
	// Device is free again after failure.
	if _, ok := q.ClaimNext("dev-1", "msg-2", now, nil); ok {
		t.Fatal("ClaimNext succeeded with no pending tasks")
	}
}

func TestFailByMsgID(t *testing.T) {
	q := New()
	now := time.Unix(1700000000, 0)
	task := q.Enqueue("dev-1", "shell", json.RawMessage(`{}`), 10, now)
	if _, ok := q.ClaimNext("dev-1", "msg-1", now, nil); !ok {
		t.Fatal("ClaimNext failed")
	}

	failed, ok := q.FailByMsgID("msg-1", "E_TASK", "boom", now.Add(time.Second))
	if !ok || failed.TaskID != task.TaskID || failed.Status != StatusFailed || failed.Error != "E_TASK: boom" {
		t.Fatalf("FailByMsgID = %+v, %v", failed, ok)
	}
	if _, ok := q.FailByMsgID("msg-1", "E_TASK", "again", now); ok {
		t.Fatal("FailByMsgID succeeded twice for same msg_id")
	}
	if _, ok := q.FailByMsgID("unknown", "E", "m", now); ok {
		t.Fatal("FailByMsgID succeeded for unknown msg_id")
	}
}

func TestSweepExpired(t *testing.T) {
	q := New()
	now := time.Unix(1700000000, 0)
	task := q.Enqueue("dev-1", "shell", json.RawMessage(`{}`), 5, now)
	if _, ok := q.ClaimNext("dev-1", "msg-1", now, nil); !ok {
		t.Fatal("ClaimNext failed")
	}
	next := q.Enqueue("dev-1", "ping", json.RawMessage(`{}`), 5, now)

	if expired := q.SweepExpired(now.Add(4 * time.Second)); len(expired) != 0 {
		t.Fatalf("SweepExpired before deadline = %+v, want none", expired)
	}
	expired := q.SweepExpired(now.Add(5 * time.Second))
	if len(expired) != 1 || expired[0].TaskID != task.TaskID || expired[0].Status != StatusTimedOut {
		t.Fatalf("SweepExpired = %+v, want timed out first task", expired)
	}
	// A timed-out task poisons the device until its late result arrives.
	if _, ok := q.ClaimNext("dev-1", "msg-2", now.Add(5*time.Second), nil); ok {
		t.Fatal("ClaimNext succeeded while timed-out task was in flight")
	}
	late, ok := q.Complete(protocol.ResultPayload{
		TaskId: task.TaskID, Status: "ok", Data: []byte(`{"late":true}`), ErrorCode: optional.Some(""),
	}, now.Add(6*time.Second))
	if !ok || late.Status != StatusTimedOut || late.Result == nil {
		t.Fatalf("Complete late result = %+v, %v", late, ok)
	}
	got, ok := q.ClaimNext("dev-1", "msg-3", now.Add(6*time.Second), nil)
	if !ok || got.TaskID != next.TaskID {
		t.Fatalf("ClaimNext after late result = %+v, %v", got, ok)
	}
}

func TestDevicesAreIndependent(t *testing.T) {
	q := New()
	now := time.Unix(1700000000, 0)
	t1 := q.Enqueue("dev-1", "shell", nil, 10, now)
	t2 := q.Enqueue("dev-2", "shell", nil, 10, now)
	// Params default to {} when nil.
	if string(t1.Params) != "{}" {
		t.Errorf("default params = %q, want {}", t1.Params)
	}

	g1, ok := q.ClaimNext("dev-1", "msg-1", now, nil)
	if !ok || g1.TaskID != t1.TaskID {
		t.Fatalf("dev-1 claim = %+v, %v", g1, ok)
	}
	g2, ok := q.ClaimNext("dev-2", "msg-2", now, nil)
	if !ok || g2.TaskID != t2.TaskID {
		t.Fatalf("dev-2 claim = %+v, %v", g2, ok)
	}
}

func TestListSortedCopies(t *testing.T) {
	q := New()
	base := time.Unix(1700000000, 0)
	t1 := q.Enqueue("dev-1", "a", json.RawMessage(`{"x":1}`), 10, base)
	t2 := q.Enqueue("dev-2", "b", nil, 10, base.Add(time.Second))

	list := q.List()
	if len(list) != 2 || list[0].TaskID != t1.TaskID || list[1].TaskID != t2.TaskID {
		t.Fatalf("List = %+v, want [t1, t2]", list)
	}
	list[0].Params[0] = 'X'
	got, _ := q.Get(t1.TaskID)
	if string(got.Params) != `{"x":1}` {
		t.Errorf("Params mutated through list copy: %s", got.Params)
	}
}

func TestRestore(t *testing.T) {
	q := New()
	now := time.Unix(1700000000, 0)
	dispatched := q.Enqueue("dev-1", "shell", json.RawMessage(`{"cmd":"id"}`), 10, now)
	pending := q.Enqueue("dev-1", "ping", json.RawMessage(`{}`), 10, now.Add(time.Second))
	if _, ok := q.ClaimNext("dev-1", "msg-1", now.Add(2*time.Second), nil); !ok {
		t.Fatal("ClaimNext failed")
	}

	restored := New()
	restored.Restore(q.List(), now.Add(3*time.Second))

	d1, _ := restored.Get(dispatched.TaskID)
	if d1.Status != StatusPending || d1.DispatchMsgID != "" {
		t.Errorf("dispatched task after restore = %+v, want pending", d1)
	}
	p2, _ := restored.Get(pending.TaskID)
	if p2.Status != StatusPending {
		t.Errorf("pending task after restore = %+v, want pending", p2)
	}
	// Dispatched tasks are re-queued ahead of newer pending tasks.
	got, ok := restored.ClaimNext("dev-1", "msg-2", now.Add(4*time.Second), nil)
	if !ok || got.TaskID != dispatched.TaskID {
		t.Errorf("ClaimNext after restore = %+v, %v", got, ok)
	}
}

func TestFailDispatchRequeuesAndFailsAtMaxAttempts(t *testing.T) {
	q := NewWithLimits(100, 2)
	now := time.Unix(1700000000, 0)
	task := q.Enqueue("dev-1", "shell", nil, 10, now)
	other := q.Enqueue("dev-1", "shell", nil, 10, now)

	if _, ok := q.ClaimNext("dev-1", "msg-1", now, nil); !ok {
		t.Fatal("ClaimNext failed")
	}
	// Failed write puts the task back at the front with its msg mapping cleared.
	retried, ok := q.FailDispatch(task.TaskID, "E_DISPATCH", "write failed", now)
	if !ok || retried.Status != StatusPending || retried.Attempts != 1 || retried.DispatchMsgID != "" {
		t.Fatalf("FailDispatch = %+v, %v", retried, ok)
	}
	if _, ok := q.FailByMsgID("msg-1", "E", "m", now); ok {
		t.Fatal("old dispatch msg_id still mapped after FailDispatch")
	}
	got, ok := q.ClaimNext("dev-1", "msg-2", now, nil)
	if !ok || got.TaskID != task.TaskID || got.Attempts != 2 {
		t.Fatalf("ClaimNext after FailDispatch = %+v, %v", got, ok)
	}

	// Second failure reaches maxAttempts and fails the task.
	failed, ok := q.FailDispatch(task.TaskID, "E_DISPATCH", "still broken", now)
	if !ok || failed.Status != StatusFailed || failed.Error != "E_DISPATCH: still broken" {
		t.Fatalf("FailDispatch at max attempts = %+v, %v", failed, ok)
	}
	next, ok := q.ClaimNext("dev-1", "msg-3", now, nil)
	if !ok || next.TaskID != other.TaskID {
		t.Fatalf("ClaimNext after terminal failure = %+v, %v", next, ok)
	}
	if _, ok := q.FailDispatch("missing", "E", "m", now); ok {
		t.Fatal("FailDispatch succeeded for missing task")
	}
}

func TestRequeueInFlight(t *testing.T) {
	q := New()
	now := time.Unix(1700000000, 0)
	t1 := q.Enqueue("dev-1", "shell", nil, 10, now)
	t2 := q.Enqueue("dev-1", "shell", nil, 10, now)
	if _, ok := q.ClaimNext("dev-1", "msg-1", now, nil); !ok {
		t.Fatal("ClaimNext failed")
	}
	if _, ok := q.RequeueInFlight("dev-1", now.Add(time.Second)); !ok {
		t.Fatal("RequeueInFlight = false, want true")
	}
	got, _ := q.Get(t1.TaskID)
	if got.Status != StatusPending || got.DispatchMsgID != "" || got.Attempts != 1 {
		t.Fatalf("requeued task = %+v", got)
	}
	if _, ok := q.FailByMsgID("msg-1", "E", "m", now); ok {
		t.Fatal("old msg_id still mapped after requeue")
	}
	// Requeued task runs before the newer pending one, with the same TaskID.
	next, ok := q.ClaimNext("dev-1", "msg-2", now, nil)
	if !ok || next.TaskID != t1.TaskID || next.Attempts != 2 {
		t.Fatalf("ClaimNext after requeue = %+v, %v", next, ok)
	}
	if _, ok := q.ClaimNext("dev-1", "msg-3", now, nil); ok {
		t.Fatal("ClaimNext succeeded with a task in flight")
	}

	// A timed-out in-flight task stops poisoning the device when released.
	if expired := q.SweepExpired(now.Add(20 * time.Second)); len(expired) != 1 || expired[0].TaskID != t1.TaskID {
		t.Fatalf("SweepExpired = %+v", expired)
	}
	if _, ok := q.RequeueInFlight("dev-1", now.Add(21*time.Second)); !ok {
		t.Fatal("RequeueInFlight after timeout = false")
	}
	next, ok = q.ClaimNext("dev-1", "msg-4", now.Add(21*time.Second), nil)
	if !ok || next.TaskID != t2.TaskID {
		t.Fatalf("ClaimNext after releasing timed-out task = %+v, %v", next, ok)
	}
	if _, ok := q.RequeueInFlight("dev-unknown", now); ok {
		t.Fatal("RequeueInFlight(unknown) = true")
	}
}

func TestReleaseStaleInFlight(t *testing.T) {
	q := New()
	now := time.Unix(1700000000, 0)
	task := q.Enqueue("dev-1", "shell", nil, 5, now)
	next := q.Enqueue("dev-1", "shell", nil, 5, now)
	if _, ok := q.ClaimNext("dev-1", "msg-1", now, nil); !ok {
		t.Fatal("ClaimNext failed")
	}
	if expired := q.SweepExpired(now.Add(5 * time.Second)); len(expired) != 1 {
		t.Fatalf("SweepExpired = %+v", expired)
	}
	if released := q.ReleaseStaleInFlight(now.Add(6*time.Second), 10*time.Second); len(released) != 0 {
		t.Fatalf("released before grace = %+v", released)
	}
	released := q.ReleaseStaleInFlight(now.Add(15*time.Second), 10*time.Second)
	if len(released) != 1 || released[0].TaskID != task.TaskID || released[0].Status != StatusTimedOut {
		t.Fatalf("released = %+v", released)
	}
	// A late result after release is no longer accepted.
	if _, ok := q.Complete(protocol.ResultPayload{TaskId: task.TaskID, Status: "ok", Data: []byte(`{}`), ErrorCode: optional.Some("")}, now.Add(16*time.Second)); ok {
		t.Fatal("late Complete succeeded after stale release")
	}
	got, ok := q.ClaimNext("dev-1", "msg-2", now.Add(16*time.Second), nil)
	if !ok || got.TaskID != next.TaskID {
		t.Fatalf("ClaimNext after stale release = %+v, %v", got, ok)
	}
}

func TestHistoryLimitTrimsOnlyTerminal(t *testing.T) {
	q := NewWithHistoryLimit(3)
	now := time.Unix(1700000000, 0)
	var done []Task
	for i := 0; i < 3; i++ {
		tk := q.Enqueue("dev-1", "shell", nil, 10, now.Add(time.Duration(i)*time.Second))
		if _, ok := q.ClaimNext("dev-1", "msg-"+tk.TaskID, now.Add(time.Duration(i)*time.Second), nil); !ok {
			t.Fatal("ClaimNext failed")
		}
		d, ok := q.Complete(protocol.ResultPayload{TaskId: tk.TaskID, Status: "ok", Data: []byte(`{}`), ErrorCode: optional.Some("")}, now.Add(time.Duration(i)*time.Second))
		if !ok {
			t.Fatal("Complete failed")
		}
		done = append(done, d)
	}
	// One pending and one dispatched/in-flight may survive trimming.
	inflight := q.Enqueue("dev-1", "shell", nil, 10, now.Add(10*time.Second))
	if _, ok := q.ClaimNext("dev-1", "msg-inflight", now.Add(10*time.Second), nil); !ok {
		t.Fatal("ClaimNext inflight failed")
	}
	q.Enqueue("dev-1", "shell", nil, 10, now.Add(11*time.Second))
	q.Enqueue("dev-1", "shell", nil, 10, now.Add(12*time.Second))
	q.Enqueue("dev-1", "shell", nil, 10, now.Add(13*time.Second))

	list := q.List()
	if len(list) != 4 {
		t.Fatalf("List len = %d, want 4 (1 in-flight + 3 pending): %+v", len(list), list)
	}
	for _, tk := range list {
		if tk.TaskID == inflight.TaskID && tk.Status != StatusDispatched {
			t.Errorf("in-flight task trimmed or changed: %+v", tk)
		}
	}
	for _, tk := range done {
		if _, ok := q.Get(tk.TaskID); ok {
			t.Errorf("completed task %s was not trimmed", tk.TaskID)
		}
	}
}

func TestAppendPartialKeepsSlotUntilFinalResult(t *testing.T) {
	q := New()
	now := time.Unix(1700000000, 0)
	task := q.Enqueue("dev-1", "shell", nil, 10, now)
	next := q.Enqueue("dev-1", "shell", nil, 10, now)
	if _, ok := q.ClaimNext("dev-1", "msg-1", now, nil); !ok {
		t.Fatal("ClaimNext failed")
	}
	got, ok := q.AppendPartial(protocol.ResultPayload{
		TaskId: task.TaskID, Status: "partial", Data: []byte(`{"stream":"stdout","chunk":"a"}`),
	}, now)
	if !ok || got.Status != StatusDispatched || got.Output != "a" {
		t.Fatalf("AppendPartial = %+v, %v", got, ok)
	}
	if _, ok := q.AppendPartial(protocol.ResultPayload{
		TaskId: task.TaskID, Status: "partial", Data: []byte(`{"stream":"stdout","chunk":"b"}`),
	}, now); !ok {
		t.Fatal("second AppendPartial failed")
	}
	got, _ = q.Get(task.TaskID)
	if got.Output != "ab" {
		t.Fatalf("Output = %q, want ab", got.Output)
	}
	// Still in flight: next task must stay pending.
	if _, ok := q.ClaimNext("dev-1", "msg-2", now, nil); ok {
		t.Fatal("ClaimNext succeeded after partial result")
	}
	done, ok := q.Complete(protocol.ResultPayload{
		TaskId: task.TaskID, Status: "ok", Data: []byte(`{"exit_code":0}`),
	}, now.Add(time.Second))
	if !ok || done.Status != StatusCompleted || done.Output != "ab" {
		t.Fatalf("Complete = %+v, %v", done, ok)
	}
	claim, ok := q.ClaimNext("dev-1", "msg-3", now.Add(time.Second), nil)
	if !ok || claim.TaskID != next.TaskID {
		t.Fatalf("ClaimNext after complete = %+v, %v", claim, ok)
	}
}

func TestCancel(t *testing.T) {
	q := New()
	now := time.Unix(1700000000, 0)
	// Pending task is removed from the queue.
	pending := q.Enqueue("dev-1", "shell", nil, 10, now)
	next := q.Enqueue("dev-1", "shell", nil, 10, now)
	cancelled, ok := q.Cancel(pending.TaskID, now)
	if !ok || cancelled.Status != StatusCancelled || cancelled.Error != "cancelled" || !cancelled.CompletedAt.Equal(now) {
		t.Fatalf("Cancel pending = %+v, %v", cancelled, ok)
	}
	got, ok := q.ClaimNext("dev-1", "msg-1", now, nil)
	if !ok || got.TaskID != next.TaskID {
		t.Fatalf("ClaimNext after cancel pending = %+v, %v", got, ok)
	}
	// Dispatched task is cancelled and frees the slot.
	third := q.Enqueue("dev-1", "shell", nil, 10, now)
	cancelled, ok = q.Cancel(next.TaskID, now.Add(time.Second))
	if !ok || cancelled.Status != StatusCancelled {
		t.Fatalf("Cancel dispatched = %+v, %v", cancelled, ok)
	}
	if _, ok := q.FailByMsgID("msg-1", "E", "m", now); ok {
		t.Fatal("msg_id still mapped after cancel")
	}
	got, ok = q.ClaimNext("dev-1", "msg-2", now.Add(time.Second), nil)
	if !ok || got.TaskID != third.TaskID {
		t.Fatalf("ClaimNext after cancel dispatched = %+v, %v", got, ok)
	}
	// Cancel a timed-out task frees the poisoned slot.
	if expired := q.SweepExpired(now.Add(20 * time.Second)); len(expired) != 1 {
		t.Fatalf("SweepExpired = %+v", expired)
	}
	if _, ok := q.Cancel(third.TaskID, now.Add(21*time.Second)); !ok {
		t.Fatal("Cancel timed-out task = false")
	}
	if _, ok := q.Cancel(third.TaskID, now.Add(21*time.Second)); ok {
		t.Fatal("Cancel terminal task succeeded twice")
	}
	if _, ok := q.Cancel("missing", now); ok {
		t.Fatal("Cancel unknown task succeeded")
	}
}

func TestAppendPartialOutputCap(t *testing.T) {
	q := New()
	now := time.Unix(1700000000, 0)
	task := q.Enqueue("dev-1", "shell", nil, 10, now)
	if _, ok := q.ClaimNext("dev-1", "msg-1", now, nil); !ok {
		t.Fatal("ClaimNext failed")
	}
	chunk, _ := json.Marshal(map[string]string{"chunk": strings.Repeat("a", DefaultMaxTaskOutput+10)})
	if _, ok := q.AppendPartial(protocol.ResultPayload{TaskId: task.TaskID, Status: "partial", Data: chunk}, now); !ok {
		t.Fatal("AppendPartial failed")
	}
	got, _ := q.Get(task.TaskID)
	if len(got.Output) != DefaultMaxTaskOutput || !got.OutputTruncated {
		t.Fatalf("output len=%d truncated=%v, want %d/true", len(got.Output), got.OutputTruncated, DefaultMaxTaskOutput)
	}
}

func TestClearTerminalTasks(t *testing.T) {
	q := New()
	now := time.Unix(1700000000, 0)
	done := q.Enqueue("dev-1", "shell", nil, 10, now)
	q.ClaimNext("dev-1", "m1", now, nil)
	q.Complete(protocol.ResultPayload{TaskId: done.TaskID, Status: "ok", Data: []byte(`{}`)}, now)
	pending := q.Enqueue("dev-1", "shell", nil, 10, now)
	other := q.Enqueue("dev-2", "shell", nil, 10, now)
	q.ClaimNext("dev-2", "m2", now, nil)
	q.Complete(protocol.ResultPayload{TaskId: other.TaskID, Status: "ok", Data: []byte(`{}`)}, now)

	if removed := q.ClearTerminal("dev-1"); removed != 1 {
		t.Fatalf("ClearTerminal(dev-1) removed %d, want 1", removed)
	}
	if _, ok := q.Get(done.TaskID); ok {
		t.Fatal("terminal task still present")
	}
	if _, ok := q.Get(pending.TaskID); !ok {
		t.Fatal("pending task was removed")
	}
	if _, ok := q.Get(other.TaskID); !ok {
		t.Fatal("other device task was removed")
	}
	if removed := q.ClearTerminal(""); removed != 1 {
		t.Fatalf("ClearTerminal(all) removed %d, want 1", removed)
	}
	if _, ok := q.Get(other.TaskID); ok {
		t.Fatal("other device task still present after global clear")
	}
}
