package registry

import (
	"reflect"
	"testing"
	"time"

	"droidmux/protocol"
)

func TestRegisterAndGet(t *testing.T) {
	r := New()
	now := time.Unix(1700000000, 0)
	d := r.Register(protocol.RegisterPayload{
		DeviceId:       "dev-b",
		Capabilities:   []string{"shell", "camera"},
		AndroidVersion: "14",
		Model:          "Pixel 8",
	}, now)

	if !d.Online || d.Status != "online" || !d.ConnectedAt.Equal(now) || !d.LastHeartbeat.Equal(now) {
		t.Fatalf("unexpected registered device: %+v", d)
	}
	got, ok := r.Get("dev-b")
	if !ok {
		t.Fatal("Get(dev-b) not found")
	}
	if !reflect.DeepEqual(got, d) {
		t.Errorf("Get = %+v, want %+v", got, d)
	}

	// Returned records are copies: mutating them must not affect the registry.
	d.Capabilities[0] = "mutated"
	got.Capabilities[0] = "mutated"
	again, _ := r.Get("dev-b")
	if again.Capabilities[0] != "shell" {
		t.Errorf("Capabilities mutated through copy: %+v", again.Capabilities)
	}
}

func TestRegisterReplacesExisting(t *testing.T) {
	r := New()
	now := time.Unix(1700000000, 0)
	r.Register(protocol.RegisterPayload{
		DeviceId: "dev-1", Capabilities: []string{"shell"}, AndroidVersion: "13", Model: "Old",
	}, now)
	later := now.Add(time.Minute)
	d := r.Register(protocol.RegisterPayload{
		DeviceId: "dev-1", Capabilities: []string{"camera"}, AndroidVersion: "14", Model: "New",
	}, later)

	if d.Model != "New" || d.AndroidVersion != "14" || len(d.Capabilities) != 1 || d.Capabilities[0] != "camera" {
		t.Errorf("replacement device = %+v", d)
	}
	list := r.List()
	if len(list) != 1 {
		t.Fatalf("List len = %d, want 1", len(list))
	}
}

func TestHeartbeat(t *testing.T) {
	r := New()
	now := time.Unix(1700000000, 0)
	r.Register(protocol.RegisterPayload{
		DeviceId: "dev-1", Capabilities: []string{"shell"}, AndroidVersion: "14", Model: "Pixel",
	}, now)

	later := now.Add(30 * time.Second)
	d, ok := r.Heartbeat(protocol.HeartbeatPayload{
		DeviceId: "dev-1", Status: "busy", LastTaskId: "task-9",
	}, later)
	if !ok {
		t.Fatal("Heartbeat for registered device returned false")
	}
	if !d.Online || d.Status != "busy" || d.LastTaskID != "task-9" || !d.LastHeartbeat.Equal(later) {
		t.Errorf("heartbeat device = %+v", d)
	}

	if _, ok := r.Heartbeat(protocol.HeartbeatPayload{
		DeviceId: "unknown", Status: "online", LastTaskId: "x",
	}, later); ok {
		t.Error("Heartbeat for unknown device returned true")
	}
}

func TestSetOffline(t *testing.T) {
	r := New()
	now := time.Unix(1700000000, 0)
	r.Register(protocol.RegisterPayload{
		DeviceId: "dev-1", Capabilities: []string{"shell"}, AndroidVersion: "14", Model: "Pixel",
	}, now)

	d, ok := r.SetOffline("dev-1")
	if !ok {
		t.Fatal("SetOffline returned false")
	}
	if d.Online || d.Status != "offline" {
		t.Errorf("offline device = %+v", d)
	}
	if _, ok := r.SetOffline("unknown"); ok {
		t.Error("SetOffline(unknown) returned true")
	}
}

func TestListSorted(t *testing.T) {
	r := New()
	now := time.Unix(1700000000, 0)
	for _, id := range []string{"dev-c", "dev-a", "dev-b"} {
		r.Register(protocol.RegisterPayload{
			DeviceId: id, Capabilities: []string{}, AndroidVersion: "14", Model: "M",
		}, now)
	}
	list := r.List()
	if len(list) != 3 {
		t.Fatalf("List len = %d, want 3", len(list))
	}
	for i, want := range []string{"dev-a", "dev-b", "dev-c"} {
		if list[i].DeviceID != want {
			t.Errorf("List[%d].DeviceID = %q, want %q", i, list[i].DeviceID, want)
		}
	}
}

func TestSupports(t *testing.T) {
	r := New()
	now := time.Unix(1700000000, 0)
	r.Register(protocol.RegisterPayload{
		DeviceId: "dev-1", Capabilities: []string{"shell", "camera"}, AndroidVersion: "14", Model: "M",
	}, now)

	if !r.Supports("dev-1", "shell") {
		t.Error("Supports(dev-1, shell) = false, want true")
	}
	if r.Supports("dev-1", "shell2") {
		t.Error("Supports(dev-1, shell2) = true, want false")
	}
	if r.Supports("unknown", "shell") {
		t.Error("Supports(unknown, shell) = true, want false")
	}
}

func TestRestore(t *testing.T) {
	r := New()
	now := time.Unix(1700000000, 0)
	r.Restore([]Device{{
		DeviceID:       "dev-1",
		Capabilities:   []string{"shell"},
		AndroidVersion: "14",
		Model:          "M",
		Status:         "online",
		Online:         true,
		LastHeartbeat:  now,
		LastTaskID:     "t-1",
	}})
	d, ok := r.Get("dev-1")
	if !ok {
		t.Fatal("restored device missing")
	}
	if d.Online || d.Status != "offline" || d.LastTaskID != "t-1" || !d.LastHeartbeat.Equal(now) {
		t.Errorf("restored device = %+v", d)
	}
}

func TestExpireOffline(t *testing.T) {
	r := New()
	now := time.Unix(1700000000, 0)
	for _, id := range []string{"dev-2", "dev-1", "dev-3"} {
		r.Register(protocol.RegisterPayload{DeviceId: id, Model: "M"}, now)
	}
	// dev-3 keeps heartbeating; others go stale.
	if _, ok := r.Heartbeat(protocol.HeartbeatPayload{DeviceId: "dev-3", Status: "online"}, now.Add(20*time.Second)); !ok {
		t.Fatal("heartbeat failed")
	}
	expired := r.ExpireOffline(now.Add(25*time.Second), 20*time.Second)
	if len(expired) != 2 || expired[0].DeviceID != "dev-1" || expired[1].DeviceID != "dev-2" {
		t.Fatalf("ExpireOffline = %+v, want dev-1 and dev-2", expired)
	}
	for _, d := range expired {
		if d.Online || d.Status != "offline" {
			t.Errorf("expired device = %+v, want offline", d)
		}
	}
	if d, _ := r.Get("dev-3"); !d.Online {
		t.Errorf("fresh device marked offline: %+v", d)
	}
	// Already-offline devices are not reported again.
	if again := r.ExpireOffline(now.Add(25*time.Second), 20*time.Second); len(again) != 0 {
		t.Errorf("second ExpireOffline = %+v, want none", again)
	}
	if none := r.ExpireOffline(now.Add(time.Hour), 0); len(none) != 0 {
		t.Errorf("zero timeout expired devices: %+v", none)
	}
}
