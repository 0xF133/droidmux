package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

const (
	roleAdmin    = "admin"
	roleOperator = "operator"
	roleViewer   = "viewer"
)

func envBool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func parsePSKList(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	seen := make(map[string]struct{}, len(parts))
	for _, part := range parts {
		key := strings.TrimSpace(part)
		if key == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, key)
	}
	return out
}

func loadRBACFile(path string) (map[string]string, error) {
	if path == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var tokens map[string]string
	if err := json.Unmarshal(data, &tokens); err != nil {
		return nil, err
	}
	for token, role := range tokens {
		if token == "" {
			return nil, fmt.Errorf("rbac file: empty token")
		}
		if !validRole(role) {
			return nil, fmt.Errorf("rbac file: invalid role %q", role)
		}
	}
	return tokens, nil
}

func validRole(role string) bool {
	switch role {
	case roleAdmin, roleOperator, roleViewer:
		return true
	default:
		return false
	}
}

func mergeRoleTokens(operatorToken, viewerToken string, fileTokens map[string]string) (map[string]string, error) {
	roles := make(map[string]string, len(fileTokens)+2)
	for token, role := range fileTokens {
		roles[token] = role
	}
	assign := func(token, role string) error {
		if token == "" {
			return nil
		}
		if existing, ok := roles[token]; ok && existing != role {
			return fmt.Errorf("token role conflict: %s vs %s", existing, role)
		}
		roles[token] = role
		return nil
	}
	if err := assign(operatorToken, roleAdmin); err != nil {
		return nil, err
	}
	if viewerToken != operatorToken {
		if err := assign(viewerToken, roleViewer); err != nil {
			return nil, err
		}
	}
	return roles, nil
}

type securityConfig struct {
	Strict       bool
	TLSCert      string
	TLSKey       string
	PSKs         []string
	Roles        map[string]string
	DeviceTokens map[string]string
	ReplayWindow time.Duration
}

func (c securityConfig) validateStrict() error {
	if !c.Strict {
		return nil
	}
	var missing []string
	if c.TLSCert == "" || c.TLSKey == "" {
		missing = append(missing, "TLS cert/key")
	}
	if len(c.PSKs) == 0 {
		missing = append(missing, "PSK")
	}
	hasAdmin := false
	for _, role := range c.Roles {
		if role == roleAdmin {
			hasAdmin = true
			break
		}
	}
	if !hasAdmin {
		missing = append(missing, "admin token")
	}
	if len(c.DeviceTokens) == 0 {
		missing = append(missing, "device tokens")
	} else {
		for id, token := range c.DeviceTokens {
			if id == "" || token == "" {
				missing = append(missing, "non-empty device token entries")
				break
			}
		}
	}
	if c.ReplayWindow <= 0 {
		missing = append(missing, "replay-window > 0")
	}
	if len(missing) > 0 {
		return fmt.Errorf("strict mode requires: %s", strings.Join(missing, ", "))
	}
	return nil
}
