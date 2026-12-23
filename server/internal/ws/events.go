package ws

import (
	"droidmux/protocol"
	"droidmux/server/internal/registry"
	"droidmux/server/internal/taskqueue"
)

// Operator event types pushed over /ws/operator.
const (
	EventSnapshot           = "snapshot"
	EventDeviceOnline       = "device_online"
	EventDeviceOffline      = "device_offline"
	EventHeartbeat          = "heartbeat"
	EventTaskQueued         = "task_queued"
	EventTaskDispatched     = "task_dispatched"
	EventTaskResult         = "task_result"
	EventTaskTimeout        = "task_timeout"
	EventTaskPartial        = "task_partial"
	EventTaskCancelled      = "task_cancelled"
	EventTaskHistoryCleared = "task_history_cleared"
)

// OperatorEvent is a server-to-operator push message for the WebUI.
type OperatorEvent struct {
	Seq      uint64                  `json:"seq,omitempty"`
	Type     string                  `json:"type"`
	DeviceID string                  `json:"device_id,omitempty"`
	TaskID   string                  `json:"task_id,omitempty"`
	Device   *registry.Device        `json:"device,omitempty"`
	Devices  []registry.Device       `json:"devices,omitempty"`
	Task     *taskqueue.Task         `json:"task,omitempty"`
	Result   *protocol.ResultPayload `json:"result,omitempty"`
}
