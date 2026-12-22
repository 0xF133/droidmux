package main

import (
	"strings"
	"testing"
	"time"
)

func TestAgentParsePSKList(t *testing.T) {
	got := parsePSKList(" new, old ,,new, ")
	if len(got) != 2 || got[0] != "new" || got[1] != "old" {
		t.Fatalf("parsePSKList = %v", got)
	}
}

func TestAgentValidateStrict(t *testing.T) {
	ok := agentSecurityConfig{
		Strict: true, URL: "wss://c2.example/ws/device",
		PSKs: []string{"psk"}, DeviceToken: "tok", ReplayWindow: time.Minute,
	}
	if err := ok.validateStrict(); err != nil {
		t.Fatalf("valid strict config rejected: %v", err)
	}
	bad := agentSecurityConfig{Strict: true, URL: "ws://c2.example/ws/device"}
	err := bad.validateStrict()
	if err == nil {
		t.Fatal("incomplete strict config accepted")
	}
	for _, want := range []string{"wss://", "PSK", "device-token", "replay-window"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("strict error %q missing %q", err, want)
		}
	}
	if err := (agentSecurityConfig{Strict: false, URL: "ws://dev"}).validateStrict(); err != nil {
		t.Fatalf("non-strict config rejected: %v", err)
	}
	withTunnel := ok
	withTunnel.TunnelURL = "ws://tunnel.example/ws/tunnel"
	withTunnel.TunnelToken = ""
	err = withTunnel.validateStrict()
	if err == nil || !strings.Contains(err.Error(), "tunnel") {
		t.Fatalf("strict tunnel config error = %v", err)
	}
	withTunnel.TunnelURL = "wss://tunnel.example/ws/tunnel"
	withTunnel.TunnelToken = "ttok"
	if err := withTunnel.validateStrict(); err != nil {
		t.Fatalf("valid strict tunnel config rejected: %v", err)
	}
}
