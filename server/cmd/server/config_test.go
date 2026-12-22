package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParsePSKList(t *testing.T) {
	got := parsePSKList(" new, old ,,new, ")
	want := []string{"new", "old"}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("parsePSKList = %v, want %v", got, want)
	}
}

func TestMergeRoleTokens(t *testing.T) {
	roles, err := mergeRoleTokens("admin-tok", "viewer-tok", map[string]string{"op": "operator"})
	if err != nil {
		t.Fatal(err)
	}
	if roles["admin-tok"] != roleAdmin || roles["viewer-tok"] != roleViewer || roles["op"] != roleOperator {
		t.Fatalf("roles = %v", roles)
	}
	if _, err := mergeRoleTokens("tok", "", map[string]string{"tok": "viewer"}); err == nil {
		t.Fatal("expected role conflict")
	}
	if _, err := mergeRoleTokens("admin", "admin", nil); err != nil {
		t.Fatalf("same token admin/viewer should keep admin: %v", err)
	}
}

func TestLoadRBACFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "rbac.json")
	if err := os.WriteFile(path, []byte(`{"tok1":"admin","tok2":"operator","tok3":"viewer"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	roles, err := loadRBACFile(path)
	if err != nil || len(roles) != 3 || roles["tok2"] != "operator" {
		t.Fatalf("loadRBACFile = %v, %v", roles, err)
	}
	if err := os.WriteFile(path, []byte(`{"tok":"root"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadRBACFile(path); err == nil || !strings.Contains(err.Error(), "invalid role") {
		t.Fatalf("invalid role error = %v", err)
	}
}

func TestValidateStrict(t *testing.T) {
	ok := securityConfig{
		Strict: true, TLSCert: "cert", TLSKey: "key",
		PSKs:         []string{"psk"},
		Roles:        map[string]string{"admin": roleAdmin},
		DeviceTokens: map[string]string{"dev": "tok"},
		ReplayWindow: time.Minute,
	}
	if err := ok.validateStrict(); err != nil {
		t.Fatalf("valid strict config rejected: %v", err)
	}
	bad := securityConfig{Strict: true, ReplayWindow: 0}
	err := bad.validateStrict()
	if err == nil {
		t.Fatal("incomplete strict config accepted")
	}
	for _, want := range []string{"TLS", "PSK", "admin token", "device tokens", "replay-window"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("strict error %q missing %q", err, want)
		}
	}
	if err := (securityConfig{Strict: false}).validateStrict(); err != nil {
		t.Fatalf("non-strict config rejected: %v", err)
	}
}
