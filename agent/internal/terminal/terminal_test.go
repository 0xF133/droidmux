package terminal

import (
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestManager(t *testing.T, max int) (*Manager, chan []byte, chan int32) {
	t.Helper()
	dataCh := make(chan []byte, 256)
	closeCh := make(chan int32, 4)
	m := NewManager(Callbacks{
		OnData: func(id string, data []byte) {
			cp := append([]byte(nil), data...)
			select {
			case dataCh <- cp:
			default:
			}
		},
		OnClose: func(id, reason string, code int32) {
			select {
			case closeCh <- code:
			default:
			}
		},
	}, Config{Shell: "/bin/sh", MaxSessions: max})
	t.Cleanup(func() { m.CloseAll("test cleanup") })
	return m, dataCh, closeCh
}

func waitOutput(t *testing.T, dataCh <-chan []byte, needle string) {
	t.Helper()
	var buf strings.Builder
	deadline := time.After(5 * time.Second)
	for {
		select {
		case chunk := <-dataCh:
			buf.Write(chunk)
			if strings.Contains(buf.String(), needle) {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %q in %q", needle, buf.String())
		}
	}
}

func TestSessionEchoAndExitCode(t *testing.T) {
	m, dataCh, closeCh := newTestManager(t, 1)
	if err := m.Open("s1", "shell", 80, 24); err != nil {
		t.Fatalf("Open: %v", err)
	}
	if !m.Input("s1", []byte("printf TERM_OK\\n\n")) {
		t.Fatal("Input rejected")
	}
	waitOutput(t, dataCh, "TERM_OK")
	if !m.Input("s1", []byte("exit 7\n")) {
		t.Fatal("Input exit rejected")
	}
	select {
	case code := <-closeCh:
		if code != 7 {
			t.Fatalf("exit code = %d, want 7", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("session did not close")
	}
}

func TestSessionLimitAndClose(t *testing.T) {
	m, _, closeCh := newTestManager(t, 1)
	if err := m.Open("s1", "shell", 80, 24); err != nil {
		t.Fatal(err)
	}
	if err := m.Open("s2", "shell", 80, 24); err == nil {
		t.Fatal("second session allowed past limit")
	}
	if err := m.Open("s3", "exec", 80, 24); err == nil {
		t.Fatal("non-shell kind accepted")
	}
	m.Close("s1", "operator closed")
	if m.Input("s1", []byte("x")) {
		t.Fatal("Input succeeded after Close")
	}
	select {
	case code := <-closeCh:
		t.Fatalf("external close invoked OnClose with code %d", code)
	case <-time.After(200 * time.Millisecond):
	}
	// After close the slot can be reused.
	if err := m.Open("s4", "shell", 80, 24); err != nil {
		t.Fatalf("Open after close: %v", err)
	}
}

func TestConcurrentOpenRespectsLimit(t *testing.T) {
	m, _, _ := newTestManager(t, 2)
	var wg sync.WaitGroup
	var mu sync.Mutex
	success := 0
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			err := m.Open(string(rune('a'+i)), "shell", 80, 24)
			if err == nil {
				mu.Lock()
				success++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if success > 2 {
		t.Fatalf("concurrent opens succeeded = %d, limit 2", success)
	}
}
