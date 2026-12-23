package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"droidmux/agent/internal/c2client"
	"droidmux/agent/internal/executor"
	"droidmux/internal/tunnel"
	"droidmux/protocol"
)

// version is injected at build time via -ldflags "-X main.version=...".
var version = "dev"

func main() {
	showVersion := flag.Bool("version", false, "print version and exit")
	url := flag.String("url", "ws://127.0.0.1:8080/ws/device", "C2 device WebSocket URL")
	deviceID := flag.String("device-id", "mock-device", "device identifier")
	model := flag.String("model", "mock-model", "device model")
	androidVersion := flag.String("android-version", "14", "Android version")
	heartbeat := flag.Duration("heartbeat", 30*time.Second, "heartbeat interval")
	psk := flag.String("psk", os.Getenv("DROIDMUX_PSK"), "shared passphrase for AES-256-GCM payload encryption (empty = plaintext)")
	deviceToken := flag.String("device-token", os.Getenv("DROIDMUX_DEVICE_TOKEN"), "per-device token validated by the server when configured")
	superviseFlag := flag.Bool("supervise", false, "run as a supervisor that restarts the agent when it exits")
	lockFile := flag.String("lock-file", "", "single-instance lock file path (default <tmpdir>/droidmux-agent.lock)")
	strict := flag.Bool("strict", envBool("DROIDMUX_STRICT"), "fail-closed mode: require wss://, PSK, device-token and replay window")
	replayWindow := flag.Duration("replay-window", 5*time.Minute, "reject messages with timestamp outside this window; 0 disables")
	tunnelURL := flag.String("tunnel-url", os.Getenv("DROIDMUX_TUNNEL_URL"), "optional tunnel server WebSocket URL (empty disables in-process tunnel)")
	tunnelID := flag.String("tunnel-id", os.Getenv("DROIDMUX_TUNNEL_ID"), "tunnel identifier")
	tunnelToken := flag.String("tunnel-token", os.Getenv("DROIDMUX_TUNNEL_TOKEN"), "tunnel handshake token")
	tunnelTarget := flag.String("tunnel-target", envOrDefault("DROIDMUX_TUNNEL_TARGET", "127.0.0.1:5555"), "local TCP target for tunnel forwarding")
	tunnelDialTimeout := flag.Duration("tunnel-dial-timeout", 5*time.Second, "tunnel local target dial timeout")
	flag.Parse()
	if *showVersion {
		fmt.Println("droidmux-agent", version)
		return
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	psks := parsePSKList(*psk)
	if *replayWindow < 0 {
		logger.Error("replay-window must be >= 0")
		os.Exit(1)
	}
	if err := (agentSecurityConfig{
		Strict: *strict, URL: *url, PSKs: psks, DeviceToken: *deviceToken, ReplayWindow: *replayWindow,
		TunnelURL: *tunnelURL, TunnelToken: *tunnelToken,
	}).validateStrict(); err != nil {
		logger.Error("strict security check failed", "err", err)
		os.Exit(1)
	}
	if len(psks) == 0 {
		logger.Warn("payload encryption disabled; set -psk or DROIDMUX_PSK")
	}
	if *replayWindow == 0 {
		logger.Warn("replay protection disabled; set -replay-window > 0")
	}
	clientReplayWindow := *replayWindow
	if clientReplayWindow == 0 {
		clientReplayWindow = -1
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	lockPath := *lockFile
	if lockPath == "" {
		lockPath = defaultLockPath(*deviceID)
	}
	if *superviseFlag {
		os.Exit(supervise(ctx, os.Args[0], stripSuperviseFlags(os.Args[1:]), logger, nil))
	}

	lock, err := acquireLock(lockPath)
	if err != nil {
		if errors.Is(err, errLockBusy) {
			logger.Info("another agent instance is running; exiting", "lock_file", lockPath)
			os.Exit(exitLockBusy)
		}
		logger.Error("acquire instance lock failed", "err", err)
		os.Exit(1)
	}
	defer releaseLock(lock)

	client, err := c2client.New(c2client.Config{
		URL:                 *url,
		DeviceID:            *deviceID,
		DeviceToken:         *deviceToken,
		Model:               *model,
		AndroidVersion:      *androidVersion,
		HeartbeatInterval:   *heartbeat,
		ReplayWindow:        clientReplayWindow,
		Executor:            executor.NewDeviceRegistry(),
		Codec:               protocol.NewCodecKeys(psks...),
		Logger:              logger,
		EnableTerminal:      true,
		TerminalMaxSessions: 1,
	})
	if err != nil {
		logger.Error("agent config error", "err", err)
		os.Exit(1)
	}

	var tunnelClient *tunnel.Client
	if *tunnelURL != "" {
		tunnelClient, err = tunnel.NewClient(tunnel.ClientConfig{
			ServerURL:   *tunnelURL,
			TunnelID:    *tunnelID,
			Token:       *tunnelToken,
			TargetAddr:  *tunnelTarget,
			DialTimeout: *tunnelDialTimeout,
			Logger:      logger,
		})
		if err != nil {
			logger.Error("agent tunnel config error", "err", err)
			os.Exit(1)
		}
	}
	if err := runAgentAndTunnel(ctx, client, tunnelClient); err != nil && ctx.Err() == nil {
		logger.Error("agent stopped", "err", err)
		os.Exit(1)
	}
}

func envOrDefault(name, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return fallback
}

func defaultLockPath(deviceID string) string {
	name := "droidmux-agent"
	var safe strings.Builder
	for _, r := range deviceID {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			safe.WriteRune(r)
		} else {
			safe.WriteRune('_')
		}
	}
	if safe.Len() > 0 {
		name += "-" + safe.String()
	}
	return filepath.Join(os.TempDir(), name+".lock")
}
