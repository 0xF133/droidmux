package backoff

import (
	"testing"
	"time"
)

func TestBackoffSequence(t *testing.T) {
	b := New(DefaultBase, DefaultMax, DefaultDegradedAfter)
	if b.State() != StateIdle {
		t.Fatalf("initial state = %v, want idle", b.State())
	}
	b.Begin()
	if b.State() != StateConnecting {
		t.Fatalf("state after Begin = %v, want connecting", b.State())
	}

	want := []time.Duration{
		time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second,
		16 * time.Second, 32 * time.Second, 64 * time.Second, 128 * time.Second,
		256 * time.Second, 300 * time.Second, 300 * time.Second,
	}
	for i, w := range want {
		if got := b.Next(); got != w {
			t.Fatalf("Next() #%d = %v, want %v", i+1, got, w)
		}
	}
	if !b.Degraded() || b.State() != StateDegraded {
		t.Errorf("after many failures: degraded=%v state=%v", b.Degraded(), b.State())
	}
}

func TestBackoffDegradedAndReset(t *testing.T) {
	b := New(time.Second, 10*time.Second, 3)
	b.Begin()
	for i := 1; i <= 2; i++ {
		b.Next()
		if b.Degraded() {
			t.Fatalf("degraded after %d failures", i)
		}
		if b.State() != StateBackoff {
			t.Fatalf("state after %d failures = %v, want backoff", i, b.State())
		}
	}
	b.Next()
	if !b.Degraded() || b.State() != StateDegraded {
		t.Fatalf("after threshold: degraded=%v state=%v", b.Degraded(), b.State())
	}
	if b.Failures() != 3 {
		t.Errorf("Failures() = %d, want 3", b.Failures())
	}

	b.Reset()
	if b.Degraded() || b.Failures() != 0 || b.State() != StateConnected {
		t.Errorf("after Reset: degraded=%v failures=%d state=%v", b.Degraded(), b.Failures(), b.State())
	}
	if got := b.Next(); got != time.Second {
		t.Errorf("Next() after Reset = %v, want 1s", got)
	}
}

func TestBackoffCustomCap(t *testing.T) {
	b := New(50*time.Millisecond, 100*time.Millisecond, 5)
	want := []time.Duration{
		50 * time.Millisecond,
		100 * time.Millisecond,
		100 * time.Millisecond,
		100 * time.Millisecond,
	}
	for i, w := range want {
		if got := b.Next(); got != w {
			t.Errorf("Next() #%d = %v, want %v", i+1, got, w)
		}
	}
}
