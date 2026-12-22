package protocol

import (
	"errors"
	"sync"
	"time"
)

const defaultReplayMaxEntries = 4096

var (
	// ErrReplay indicates a duplicate msg_id within the replay window.
	ErrReplay = errors.New("protocol: replayed message")
	// ErrStale indicates a timestamp outside the allowed clock-skew window.
	ErrStale = errors.New("protocol: stale message timestamp")
)

type replayEntry struct {
	id     string
	expiry time.Time
}

// ReplayGuard rejects duplicate msg_ids and timestamps outside +/- window.
// It is safe for concurrent use and bounded to maxEntries tracked ids.
type ReplayGuard struct {
	mu         sync.Mutex
	window     time.Duration
	maxEntries int
	seen       map[string]time.Time
	order      []replayEntry
}

func NewReplayGuard(window time.Duration, maxEntries int) *ReplayGuard {
	if maxEntries <= 0 {
		maxEntries = defaultReplayMaxEntries
	}
	return &ReplayGuard{
		window:     window,
		maxEntries: maxEntries,
		seen:       make(map[string]time.Time),
	}
}

// Check validates msgID/timestamp against now and records the message.
// A non-positive window disables the guard.
func (g *ReplayGuard) Check(msgID string, timestamp, now time.Time) error {
	if g == nil || g.window <= 0 {
		return nil
	}
	delta := now.Sub(timestamp)
	if delta > g.window || delta < -g.window {
		return ErrStale
	}
	expiry := now.Add(g.window)
	g.mu.Lock()
	defer g.mu.Unlock()
	if exp, ok := g.seen[msgID]; ok && now.Before(exp) {
		return ErrReplay
	}
	g.seen[msgID] = expiry
	g.order = append(g.order, replayEntry{id: msgID, expiry: expiry})
	g.evictLocked()
	return nil
}

func (g *ReplayGuard) evictLocked() {
	for len(g.seen) > g.maxEntries && len(g.order) > 0 {
		e := g.order[0]
		g.order = g.order[1:]
		if cur, ok := g.seen[e.id]; ok && cur.Equal(e.expiry) {
			delete(g.seen, e.id)
		}
	}
	if len(g.order) > g.maxEntries*2 {
		compacted := g.order[:0]
		for _, e := range g.order {
			if cur, ok := g.seen[e.id]; ok && cur.Equal(e.expiry) {
				compacted = append(compacted, e)
			}
		}
		g.order = compacted
	}
}
