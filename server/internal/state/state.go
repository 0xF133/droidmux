// Package state persists and restores registry and task queue snapshots.
package state

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"droidmux/server/internal/registry"
	"droidmux/server/internal/taskqueue"
)

type Snapshot struct {
	Devices []registry.Device `json:"devices"`
	Tasks   []taskqueue.Task  `json:"tasks"`
}

// Save atomically writes the current registry/task state to path.
func Save(path string, reg *registry.Registry, q *taskqueue.Queue) error {
	if path == "" {
		return nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(Snapshot{Devices: reg.List(), Tasks: q.List()})
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".droidmux-state-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// Load restores persisted state into reg and q; a missing file is not an error.
func Load(path string, reg *registry.Registry, q *taskqueue.Queue) error {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var snap Snapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return err
	}
	reg.Restore(snap.Devices)
	q.Restore(snap.Tasks, time.Now())
	return nil
}
