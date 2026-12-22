package main

import (
	"strings"
	"testing"
)

func TestValidateTunnelClientStrict(t *testing.T) {
	if err := validateStrict(true, "wss://tunnel.example/ws/tunnel", "tok"); err != nil {
		t.Fatalf("valid strict client rejected: %v", err)
	}
	err := validateStrict(true, "ws://tunnel.example/ws/tunnel", "")
	if err == nil {
		t.Fatal("incomplete strict client accepted")
	}
	for _, want := range []string{"wss://", "token"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err, want)
		}
	}
	if err := validateStrict(false, "ws://dev", ""); err != nil {
		t.Fatalf("non-strict client rejected: %v", err)
	}
}
