package protocol

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/apache/fory/go/fory/optional"
)

func testEnvelope(t *testing.T, msgID string, ts int64) *Envelope {
	t.Helper()
	return &Envelope{
		Version:   CurrentVersion,
		MsgId:     msgID,
		Type:      TypeResult,
		Timestamp: ts,
		Payload: mustPayload(t, &ResultPayload{
			TaskId: "task-1", Status: "ok", Data: []byte(`{"ok":true}`), ErrorCode: optional.Some(""),
		}),
	}
}

func TestCodecMultiKeyRotation(t *testing.T) {
	oldCodec := NewCodec("old-secret")
	newCodec := NewCodec("new-secret")
	both := NewCodecKeys("new-secret", "old-secret")
	if !both.Encrypted() {
		t.Fatal("multi-key codec should be encrypted")
	}
	env := testEnvelope(t, "msg-1", 1700000000)

	oldWire, err := oldCodec.Encode(env)
	if err != nil {
		t.Fatalf("old encode: %v", err)
	}
	if _, err := both.Decode(oldWire); err != nil {
		t.Fatalf("decode old-key wire with rotated codec: %v", err)
	}
	newWire, err := both.Encode(env)
	if err != nil {
		t.Fatalf("new encode: %v", err)
	}
	if _, err := newCodec.Decode(newWire); err != nil {
		t.Fatalf("new codec should decrypt primary-key wire: %v", err)
	}
	if _, err := oldCodec.Decode(newWire); !errors.Is(err, ErrMalformed) {
		t.Fatalf("old codec decoding new-key wire error = %v, want ErrMalformed", err)
	}
	if _, err := NewCodec("wrong").Decode(newWire); !errors.Is(err, ErrMalformed) {
		t.Fatalf("wrong key error = %v, want ErrMalformed", err)
	}
	if got := NewCodecKeys("", "", "dup", "dup"); got.Encrypted() != true {
		t.Fatal("codec with non-empty duplicate keys should be encrypted")
	}
	if NewCodecKeys().Encrypted() {
		t.Fatal("empty key list should be plaintext")
	}
}

func TestReplayGuard(t *testing.T) {
	now := time.Unix(1700000000, 0)
	g := NewReplayGuard(2*time.Minute, 3)
	if err := g.Check("m1", now, now); err != nil {
		t.Fatalf("first m1: %v", err)
	}
	if err := g.Check("m1", now, now.Add(30*time.Second)); !errors.Is(err, ErrReplay) {
		t.Fatalf("duplicate m1 error = %v, want ErrReplay", err)
	}
	if err := g.Check("m2", now.Add(-3*time.Minute), now); !errors.Is(err, ErrStale) {
		t.Fatalf("stale m2 error = %v, want ErrStale", err)
	}
	if err := g.Check("m2", now.Add(3*time.Minute), now); !errors.Is(err, ErrStale) {
		t.Fatalf("future m2 error = %v, want ErrStale", err)
	}
	if err := g.Check("m2", now.Add(2*time.Minute), now.Add(2*time.Minute)); err != nil {
		t.Fatalf("m2 after window: %v", err)
	}
	// Bounded cache: inserting past maxEntries evicts the oldest id.
	for i := 0; i < 5; i++ {
		if err := g.Check(string(rune('a'+i)), now, now); err != nil {
			t.Fatalf("insert %d: %v", i, err)
		}
	}
	if len(g.seen) > 3 {
		t.Fatalf("seen entries = %d, want <= 3", len(g.seen))
	}
	// Disabled guard accepts everything.
	d := NewReplayGuard(0, 10)
	if err := d.Check("same", now.Add(-time.Hour), now); err != nil {
		t.Fatalf("disabled guard reject: %v", err)
	}
	if err := d.Check("same", now, now); err != nil {
		t.Fatalf("disabled guard duplicate reject: %v", err)
	}
}

func TestReplayGuardConcurrent(t *testing.T) {
	now := time.Unix(1700000000, 0)
	g := NewReplayGuard(time.Minute, 128)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				_ = g.Check("shared", now, now)
			}
		}()
	}
	wg.Wait()
}
