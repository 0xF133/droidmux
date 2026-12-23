package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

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

func validateStrict(strict bool, serverURL, token string) error {
	if !strict {
		return nil
	}
	var missing []string
	u, err := url.Parse(serverURL)
	if err != nil || u.Scheme != "wss" || u.Host == "" {
		missing = append(missing, "wss:// URL")
	}
	if token == "" {
		missing = append(missing, "token")
	}
	if len(missing) > 0 {
		return fmt.Errorf("strict mode requires: %s", strings.Join(missing, ", "))
	}
	return nil
}

// version is injected at build time via -ldflags "-X main.version=...".
var version = "dev"

func main() {
	showVersion := flag.Bool("version", false, "print version and exit")
	serverURL := flag.String("url", "ws://127.0.0.1:8081/ws/tunnel", "tunnel server WebSocket URL")
	tunnelID := flag.String("tunnel-id", "adb-device", "tunnel identifier")
	token := flag.String("token", "", "shared handshake token")
	target := flag.String("target", "127.0.0.1:5555", "local TCP target address")
	dialTimeout := flag.Duration("dial-timeout", 5*time.Second, "target dial timeout")
	strict := flag.Bool("strict", envBool("DROIDMUX_STRICT"), "fail-closed mode: require wss:// and token")
	flag.Parse()
	if *showVersion {
		fmt.Println("droidmux-tunnel", version)
		return
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := validateStrict(*strict, *serverURL, *token); err != nil {
		logger.Error("strict security check failed", "err", err)
		os.Exit(1)
	}
	client, err := tunnel.NewClient(tunnel.ClientConfig{
		ServerURL:   *serverURL,
		TunnelID:    *tunnelID,
		Token:       *token,
		TargetAddr:  *target,
		DialTimeout: *dialTimeout,
		Logger:      logger,
	})
	if err != nil {
		logger.Error("tunnel client config error", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := client.Run(ctx); err != nil && ctx.Err() == nil {
		logger.Error("tunnel client stopped", "err", err)
		os.Exit(1)
	}
}
