package main

import (
	"strings"
	"testing"

	"droidmux/internal/tunnel"
)

func TestValidateTunnelServerStrict(t *testing.T) {
	routes := []tunnel.TunnelConfig{{TunnelID: "a", PublicAddr: "127.0.0.1:0", Token: "tok"}}
	if err := validateStrict(true, "cert", "key", "", routes); err != nil {
		t.Fatalf("valid strict tunnel rejected: %v", err)
	}
	err := validateStrict(true, "", "", "", []tunnel.TunnelConfig{{TunnelID: "a"}, {TunnelID: "b"}})
	if err == nil {
		t.Fatal("incomplete strict tunnel accepted")
	}
	for _, want := range []string{"TLS", "route 0", "route 1"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err, want)
		}
	}
	if err := validateStrict(false, "", "", "", nil); err != nil {
		t.Fatalf("non-strict tunnel rejected: %v", err)
	}
}
