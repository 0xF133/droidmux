// Package backoff implements capped exponential reconnect delays and degradation state.
package backoff

import "time"

// State is the reconnect state machine state.
//
//	Idle --Begin--> Connecting
//	Connecting --connect success--> Connected   (Reset)
//	Connecting --failure--> Backoff --sleep(Next)--> Connecting
//	Connected --read/write error or close--> Backoff --sleep(Next)--> Connecting
//	Backoff --failures >= DegradedAfter--> Degraded (log once, retry at cap)
//	Degraded --connect success--> Connected     (Reset)
type State int

const (
	StateIdle State = iota
	StateConnecting
	StateConnected
	StateBackoff
	StateDegraded
)

func (s State) String() string {
	switch s {
	case StateIdle:
		return "idle"
	case StateConnecting:
		return "connecting"
	case StateConnected:
		return "connected"
	case StateBackoff:
		return "backoff"
	case StateDegraded:
		return "degraded"
	default:
		return "unknown"
	}
}

const (
	DefaultBase          = time.Second
	DefaultMax           = 300 * time.Second
	DefaultDegradedAfter = 5
)

// Backoff implements exponential reconnect delays with a cap and a silent
// degradation threshold.
type Backoff struct {
	Base          time.Duration
	Max           time.Duration
	DegradedAfter int

	failures int
	next     time.Duration
	state    State
}

func New(base, max time.Duration, degradedAfter int) *Backoff {
	if base <= 0 {
		base = DefaultBase
	}
	if max < base {
		max = base
	}
	if degradedAfter <= 0 {
		degradedAfter = DefaultDegradedAfter
	}
	return &Backoff{
		Base:          base,
		Max:           max,
		DegradedAfter: degradedAfter,
		next:          base,
		state:         StateIdle,
	}
}

// Begin moves the state machine to Connecting before a dial attempt.
func (b *Backoff) Begin() {
	b.state = StateConnecting
}

// Next records a failure, moves to Backoff/Degraded, and returns the delay
// before the next attempt. Delays start at Base and double up to Max.
func (b *Backoff) Next() time.Duration {
	delay := b.next
	if delay <= 0 {
		delay = b.Base
	}
	if delay > b.Max {
		delay = b.Max
	}
	b.failures++
	if delay >= b.Max {
		b.next = b.Max
	} else if delay > b.Max/2 {
		b.next = b.Max
	} else {
		b.next = delay * 2
	}
	if b.failures >= b.DegradedAfter {
		b.state = StateDegraded
	} else {
		b.state = StateBackoff
	}
	return delay
}

// Reset clears failures after a successful connection and restarts backoff.
func (b *Backoff) Reset() {
	b.failures = 0
	b.next = b.Base
	b.state = StateConnected
}

func (b *Backoff) Degraded() bool { return b.failures >= b.DegradedAfter }
func (b *Backoff) Failures() int  { return b.failures }
func (b *Backoff) State() State   { return b.state }
