package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"droidmux/protocol"
	"droidmux/server/internal/registry"
	"droidmux/server/internal/store"
	"droidmux/server/internal/taskqueue"
	"droidmux/server/internal/ws"
)

// version is injected at build time via -ldflags "-X main.version=...".
var version = "dev"

func main() {
	showVersion := flag.Bool("version", false, "print version and exit")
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
	historyDir := flag.String("history-dir", os.Getenv("DROIDMUX_HISTORY_DIR"), "directory for task/audit history journals (default: state file directory)")
	historyMaxBytes := flag.Int64("history-max-bytes", store.DefaultMaxBytes, "rotate history journal segments after this many bytes")
	historyKeep := flag.Int("history-keep", store.DefaultKeep, "number of history journal segments to keep per journal")
	terminalIdle := flag.Duration("terminal-idle-timeout", 10*time.Minute, "close an idle operator terminal session after this duration; 0 disables")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if *showVersion {
		fmt.Println("droidmux-server", version)
		return
	}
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
	var hist store.Store
	if *stateFile != "" {
		dir := *historyDir
		if dir == "" {
			dir = filepath.Dir(*stateFile)
		}
		fs, err := store.Open(store.FileConfig{
			SnapshotPath: *stateFile, HistoryDir: dir,
			MaxBytes: *historyMaxBytes, Keep: *historyKeep, Logger: logger,
		})
		if err != nil {
			logger.Error("open state store", "err", err)
			os.Exit(1)
		}
		hist = fs
		defer func() {
			if err := fs.Close(); err != nil {
				logger.Warn("close state store", "err", err)
			}
		}()
		snap, err := fs.LoadSnapshot()
		if err != nil {
			logger.Error("load state", "err", err)
			os.Exit(1)
		}
		reg.Restore(snap.Devices)
		q.Restore(snap.Tasks, time.Now())
	}
	hub := ws.NewHub(reg, q, logger,
		ws.WithStore(hist),
		ws.WithCodec(protocol.NewCodecKeys(psks...)),
		ws.WithRoleTokens(roles),
		ws.WithDeviceTokens(deviceTokens),
		ws.WithHeartbeatTimeout(*heartbeatTimeout),
		ws.WithReplayWindow(*replayWindow),
		ws.WithTerminalIdleTimeout(*terminalIdle),
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	saveDone := make(chan struct{})
	if hist != nil {
		go func() {
			defer close(saveDone)
			save := func() {
				if err := hist.SaveSnapshot(store.Snapshot{Devices: reg.List(), Tasks: q.ActiveTasks()}); err != nil {
					logger.Warn("save state", "err", err)
				}
			}
			ticker := time.NewTicker(2 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-ctx.Done():
					save()
					return
				case <-ticker.C:
					save()
				}
			}
		}()
	} else {
		close(saveDone)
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
	stop()
	<-saveDone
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
