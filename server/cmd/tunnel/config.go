package main

import (
	"fmt"
	"os"
	"strings"

	"droidmux/internal/tunnel"
)

func envBool(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func validateStrict(strict bool, tlsCert, tlsKey, globalToken string, routes []tunnel.TunnelConfig) error {
	if !strict {
		return nil
	}
	var missing []string
	if tlsCert == "" || tlsKey == "" {
		missing = append(missing, "TLS cert/key")
	}
	if len(routes) == 0 {
		if globalToken == "" {
			missing = append(missing, "token")
		}
	} else {
		for i, rt := range routes {
			token := rt.Token
			if token == "" {
				token = globalToken
			}
			if token == "" {
				missing = append(missing, fmt.Sprintf("token for route %d", i))
			}
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("strict mode requires: %s", strings.Join(missing, ", "))
	}
	return nil
}
