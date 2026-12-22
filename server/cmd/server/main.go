package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"droidmux/protocol"
	"droidmux/server/internal/registry"
	"droidmux/server/internal/state"
	"droidmux/server/internal/taskqueue"
	"droidmux/server/internal/ws"
)

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	tlsCert := flag.String("tls-cert", "", "TLS certificate file (requires -tls-key)")
	tlsKey := flag.String("tls-key", "", "TLS key file (requires -tls-cert)")
	psk := flag.String("psk", os.Getenv("DROIDMUX_PSK"), "shared passphrase for AES-256-GCM payload encryption (empty = plaintext)")
	operatorToken := flag.String("operator-token", os.Getenv("DROIDMUX_OPERATOR_TOKEN"), "admin token for /api/* and /ws/operator (empty disables auth)")
	viewerToken := flag.String("viewer-token", os.Getenv("DROIDMUX_VIEWER_TOKEN"), "read-only token for GET /api/* and /ws/operator")
	deviceTokensFile := flag.String("device-tokens-file", os.Getenv("DROIDMUX_DEVICE_TOKENS_FILE"), "path to JSON map of device_id -> token (empty disables per-device auth)")
	stateFile := flag.String("state-file", os.Getenv("DROIDMUX_STATE_FILE"), "path to JSON state file for persistence (empty disables)")
	heartbeatTimeout := flag.Duration("device-heartbeat-timeout", 90*time.Second, "mark a device offline after this long without a heartbeat")
	taskHistoryLimit := flag.Int("task-history-limit", taskqueue.DefaultHistoryLimit, "maximum number of task records kept in memory")
	strict := flag.Bool("strict", envBool("DROIDMUX_STRICT"), "fail-closed mode: require TLS, PSK, admin token, device tokens and replay window")
	rbacFile := flag.String("rbac-file", os.Getenv("DROIDMUX_RBAC_FILE"), "JSON map of token -> role (admin|operator|viewer)")
	replayWindow := flag.Duration("replay-window", 5*time.Minute, "reject messages with timestamp outside this window; 0 disables")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if (*tlsCert == "") != (*tlsKey == "") {
		logger.Error("both -tls-cert and -tls-key must be provided")
		os.Exit(1)
	}
	if *heartbeatTimeout <= 0 {
		logger.Error("device-heartbeat-timeout must be positive")
		os.Exit(1)
	}
	if *heartbeatTimeout < 10*time.Second {
		logger.Warn("device-heartbeat-timeout is very small; ensure it exceeds the agent heartbeat interval", "timeout", *heartbeatTimeout)
	}
	if *replayWindow < 0 {
		logger.Error("replay-window must be >= 0")
		os.Exit(1)
	}
	psks := parsePSKList(*psk)
	fileRoles, err := loadRBACFile(*rbacFile)
	if err != nil {
		logger.Error("load RBAC file", "err", err)
		os.Exit(1)
	}
	roles, err := mergeRoleTokens(*operatorToken, *viewerToken, fileRoles)
	if err != nil {
		logger.Error("build operator roles", "err", err)
		os.Exit(1)
	}
	deviceTokens, err := loadDeviceTokens(*deviceTokensFile)
	if err != nil {
		logger.Error("load device tokens", "err", err)
		os.Exit(1)
	}
	secCfg := securityConfig{
		Strict: *strict, TLSCert: *tlsCert, TLSKey: *tlsKey,
		PSKs: psks, Roles: roles, DeviceTokens: deviceTokens, ReplayWindow: *replayWindow,
	}
	if err := secCfg.validateStrict(); err != nil {
		logger.Error("strict security check failed", "err", err)
		os.Exit(1)
	}
	if len(psks) == 0 {
		logger.Warn("payload encryption disabled; set -psk or DROIDMUX_PSK")
	}
	if *tlsCert == "" {
		logger.Warn("TLS disabled; use -tls-cert/-tls-key in production")
	}
	if len(roles) == 0 {
		logger.Warn("operator authentication disabled; set -operator-token/-viewer-token/-rbac-file or DROIDMUX_* env")
	}
	if len(deviceTokens) == 0 {
		logger.Warn("per-device token authentication disabled; set -device-tokens-file")
	}
	if *replayWindow <= 0 {
		logger.Warn("replay protection disabled; set -replay-window > 0")
	}
	reg := registry.New()
	q := taskqueue.NewWithHistoryLimit(*taskHistoryLimit)
	if err := state.Load(*stateFile, reg, q); err != nil {
		logger.Error("load state", "err", err)
		os.Exit(1)
	}
	hub := ws.NewHub(reg, q, logger,
		ws.WithCodec(protocol.NewCodecKeys(psks...)),
		ws.WithRoleTokens(roles),
		ws.WithDeviceTokens(deviceTokens),
		ws.WithHeartbeatTimeout(*heartbeatTimeout),
		ws.WithReplayWindow(*replayWindow),
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *stateFile != "" {
		go func() {
			ticker := time.NewTicker(2 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					if err := state.Save(*stateFile, reg, q); err != nil {
						logger.Warn("save state", "err", err)
					}
					return
				case <-ticker.C:
					if err := state.Save(*stateFile, reg, q); err != nil {
						logger.Warn("save state", "err", err)
					}
				}
			}
		}()
	}

	go hub.Run(ctx, time.Second)

	srv := &http.Server{
		Addr:              *addr,
		Handler:           hub.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	var serveErr error
	if *tlsCert != "" {
		logger.Info("c2 server listening", "addr", *addr, "tls", true)
		serveErr = srv.ListenAndServeTLS(*tlsCert, *tlsKey)
	} else {
		logger.Info("c2 server listening", "addr", *addr, "tls", false)
		serveErr = srv.ListenAndServe()
	}
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		logger.Error("server stopped", "err", serveErr)
		os.Exit(1)
	}
}

func loadDeviceTokens(path string) (map[string]string, error) {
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
	return tokens, nil
}
