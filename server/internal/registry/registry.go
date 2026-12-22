// Package registry tracks in-memory device registration and heartbeat state.
package registry

import (
	"sort"
	"sync"
	"time"

	"droidmux/protocol"
)

// Device is the in-memory state of a registered device.
type Device struct {
	DeviceID       string    `json:"device_id"`
	Capabilities   []string  `json:"capabilities"`
	AndroidVersion string    `json:"android_version"`
	Model          string    `json:"model"`
	Status         string    `json:"status"`
	Online         bool      `json:"online"`
	ConnectedAt    time.Time `json:"connected_at"`
	LastHeartbeat  time.Time `json:"last_heartbeat"`
	LastTaskID     string    `json:"last_task_id"`
}

// Registry tracks registered devices and their heartbeat state.
type Registry struct {
	mu      sync.RWMutex
	devices map[string]*Device
}

func New() *Registry {
	return &Registry{devices: make(map[string]*Device)}
}

// Register creates or replaces a device record and marks it online.
func (r *Registry) Register(p protocol.RegisterPayload, now time.Time) Device {
	caps := append([]string{}, p.Capabilities...)
	d := &Device{
		DeviceID:       p.DeviceId,
		Capabilities:   caps,
		AndroidVersion: p.AndroidVersion,
		Model:          p.Model,
		Status:         "online",
		Online:         true,
		ConnectedAt:    now,
		LastHeartbeat:  now,
	}
	r.mu.Lock()
	r.devices[p.DeviceId] = d
	r.mu.Unlock()
	return copyDevice(d)
}

// Heartbeat updates an existing device's liveness state.
func (r *Registry) Heartbeat(p protocol.HeartbeatPayload, now time.Time) (Device, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.devices[p.DeviceId]
	if !ok {
		return Device{}, false
	}
	d.LastHeartbeat = now
	d.LastTaskID = p.LastTaskId
	d.Status = p.Status
	d.Online = true
	return copyDevice(d), true
}

// SetOffline marks a known device offline.
func (r *Registry) SetOffline(deviceID string) (Device, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.devices[deviceID]
	if !ok {
		return Device{}, false
	}
	d.Online = false
	d.Status = "offline"
	return copyDevice(d), true
}

// SetOfflineIfOnline marks a known online device offline and reports whether
// its state changed. It avoids duplicate offline events on repeated cleanup.
func (r *Registry) SetOfflineIfOnline(deviceID string) (Device, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	d, ok := r.devices[deviceID]
	if !ok || !d.Online {
		return Device{}, false
	}
	d.Online = false
	d.Status = "offline"
	return copyDevice(d), true
}

// ExpireOffline marks online devices whose last heartbeat is older than
// timeout as offline and returns the devices that changed state. Connections
// are closed by the caller.
func (r *Registry) ExpireOffline(now time.Time, timeout time.Duration) []Device {
	r.mu.Lock()
	defer r.mu.Unlock()
	var expired []Device
	for _, d := range r.devices {
		if !d.Online || timeout <= 0 {
			continue
		}
		if now.Sub(d.LastHeartbeat) >= timeout {
			d.Online = false
			d.Status = "offline"
			expired = append(expired, copyDevice(d))
		}
	}
	sort.Slice(expired, func(i, j int) bool { return expired[i].DeviceID < expired[j].DeviceID })
	return expired
}

// Restore loads persisted device metadata; all devices start offline until they reconnect.
func (r *Registry) Restore(devices []Device) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.devices = make(map[string]*Device, len(devices))
	for _, d := range devices {
		d.Online = false
		d.Status = "offline"
		d.Capabilities = append([]string{}, d.Capabilities...)
		copied := d
		r.devices[d.DeviceID] = &copied
	}
}

// Get returns a copy of the device record.
func (r *Registry) Get(deviceID string) (Device, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.devices[deviceID]
	if !ok {
		return Device{}, false
	}
	return copyDevice(d), true
}

// List returns copies of all devices sorted by DeviceID.
func (r *Registry) List() []Device {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Device, 0, len(r.devices))
	for _, d := range r.devices {
		out = append(out, copyDevice(d))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DeviceID < out[j].DeviceID })
	return out
}

// Supports reports whether the device declared the given task type.
func (r *Registry) Supports(deviceID, taskType string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.devices[deviceID]
	if !ok {
		return false
	}
	for _, cap := range d.Capabilities {
		if cap == taskType {
			return true
		}
	}
	return false
}

func copyDevice(d *Device) Device {
	c := *d
	c.Capabilities = append([]string{}, d.Capabilities...)
	return c
}
