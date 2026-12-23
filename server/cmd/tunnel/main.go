package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"droidmux/internal/tunnel"
)

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ";") }
func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func parseRoutes(raw []string) ([]tunnel.TunnelConfig, error) {
	routes := make([]tunnel.TunnelConfig, 0, len(raw))
	for _, item := range raw {
		var route tunnel.TunnelConfig
		for _, part := range strings.Split(item, ",") {
			kv := strings.SplitN(strings.TrimSpace(part), "=", 2)
			if len(kv) != 2 {
				return nil, fmt.Errorf("invalid route %q", item)
			}
			switch kv[0] {
			case "id":
				route.TunnelID = kv[1]
			case "public":
				route.PublicAddr = kv[1]
			case "token":
				route.Token = kv[1]
			default:
				return nil, fmt.Errorf("unknown route field %q", kv[0])
			}
		}
		if route.TunnelID == "" || route.PublicAddr == "" {
			return nil, fmt.Errorf("route needs id and public: %q", item)
		}
		routes = append(routes, route)
	}
	return routes, nil
}

// version is injected at build time via -ldflags "-X main.version=...".
var version = "dev"

func main() {
	showVersion := flag.Bool("version", false, "print version and exit")
	httpAddr := flag.String("http", ":8081", "WebSocket handshake listen address")
	publicAddr := flag.String("public", "127.0.0.1:15555", "legacy single-route public TCP listen address")
	tunnelID := flag.String("tunnel-id", "", "legacy single-route expected tunnel_id (empty accepts any)")
	token := flag.String("token", "", "shared handshake token (empty disables check)")
	var routeFlags stringList
	flag.Var(&routeFlags, "route", "tunnel route: id=<id>,public=<host:port>[,token=<token>] (repeatable)")
	tlsCert := flag.String("tls-cert", "", "TLS certificate file (requires -tls-key)")
	tlsKey := flag.String("tls-key", "", "TLS key file (requires -tls-cert)")
	strict := flag.Bool("strict", envBool("DROIDMUX_STRICT"), "fail-closed mode: require TLS and tokens on every route")
	flag.Parse()
	if *showVersion {
		fmt.Println("droidmux-tunnel", version)
		return
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if (*tlsCert == "") != (*tlsKey == "") {
		logger.Error("both -tls-cert and -tls-key must be provided")
		os.Exit(1)
	}
	routes, err := parseRoutes(routeFlags)
	if err != nil {
		logger.Error("invalid -route", "err", err)
		os.Exit(1)
	}
	if err := validateStrict(*strict, *tlsCert, *tlsKey, *token, routes); err != nil {
		logger.Error("strict security check failed", "err", err)
		os.Exit(1)
	}
	srv, err := tunnel.NewServer(tunnel.ServerConfig{
		PublicAddr: *publicAddr,
		TunnelID:   *tunnelID,
		Token:      *token,
		Tunnels:    routes,
		Logger:     logger,
	})
	if err != nil {
		logger.Error("tunnel server config error", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		if err := srv.Run(ctx); err != nil {
			logger.Error("tunnel accept loop stopped", "err", err)
		}
	}()

	httpSrv := &http.Server{
		Addr:              *httpAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdownCtx)
	}()

	var serveErr error
	if *tlsCert != "" {
		logger.Info("tunnel server listening", "http", *httpAddr, "public", srv.PublicAddr().String(), "routes", len(routes), "tls", true)
		serveErr = httpSrv.ListenAndServeTLS(*tlsCert, *tlsKey)
	} else {
		logger.Info("tunnel server listening", "http", *httpAddr, "public", srv.PublicAddr().String(), "routes", len(routes), "tls", false)
		serveErr = httpSrv.ListenAndServe()
	}
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		logger.Error("tunnel server stopped", "err", serveErr)
		os.Exit(1)
	}
}
