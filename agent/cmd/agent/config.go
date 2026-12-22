package main

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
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

type agentSecurityConfig struct {
	Strict       bool
	URL          string
	PSKs         []string
	DeviceToken  string
	ReplayWindow time.Duration
	TunnelURL    string
	TunnelToken  string
}

func (c agentSecurityConfig) validateStrict() error {
	if !c.Strict {
		return nil
	}
	var missing []string
	u, err := url.Parse(c.URL)
	if err != nil || u.Scheme != "wss" || u.Host == "" {
		missing = append(missing, "wss:// URL")
	}
	if len(c.PSKs) == 0 {
		missing = append(missing, "PSK")
	}
	if c.DeviceToken == "" {
		missing = append(missing, "device-token")
	}
	if c.ReplayWindow <= 0 {
		missing = append(missing, "replay-window > 0")
	}
	if c.TunnelURL != "" {
		tu, err := url.Parse(c.TunnelURL)
		if err != nil || tu.Scheme != "wss" || tu.Host == "" {
			missing = append(missing, "wss:// tunnel-url")
		}
		if c.TunnelToken == "" {
			missing = append(missing, "tunnel-token")
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("strict mode requires: %s", strings.Join(missing, ", "))
	}
	return nil
}
