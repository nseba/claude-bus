// Package daemon wires store, service, REST and MCP into an HTTP server.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/nseba/claude-bus/internal/api"
	"github.com/nseba/claude-bus/internal/bus"
	"github.com/nseba/claude-bus/internal/config"
	"github.com/nseba/claude-bus/internal/store"
)

// MCPHandler is set by the mcp package (avoids an import cycle in tests).
var MCPHandler func(svc *bus.Service) http.Handler

// Handler builds the authenticated HTTP handler for svc.
func Handler(svc *bus.Service, token string) http.Handler {
	mux := http.NewServeMux()
	api.New(svc).Register(mux)
	if MCPHandler != nil {
		h := MCPHandler(svc)
		mux.Handle("/mcp", h)
		mux.Handle("/mcp/", h)
	}
	return api.Auth(token, mux, "/v1/health")
}

// Options configures Run.
type Options struct {
	DataDir string
	Listen  string // overrides config when set
	Logger  *slog.Logger
}

// Run starts the daemon and blocks until SIGINT/SIGTERM.
func Run(opts Options) error {
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	dir := opts.DataDir
	if dir == "" {
		dir = config.DataDir()
	}
	cfgPath := filepath.Join(dir, "config.toml")
	cfg, err := config.LoadDaemon(cfgPath)
	if err != nil {
		return err
	}
	if opts.Listen != "" {
		cfg.Listen = opts.Listen
	}
	token, err := config.EnsureToken(dir)
	if err != nil {
		return fmt.Errorf("token: %w", err)
	}
	st, err := store.Open(filepath.Join(dir, "bus.db"))
	if err != nil {
		return fmt.Errorf("open db: %w", err)
	}
	defer st.Close()
	svc, err := bus.New(st, cfg, log)
	if err != nil {
		return err
	}
	svc.Start()
	defer svc.Stop()

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: Handler(svc, token), ReadHeaderTimeout: 10 * time.Second}
	log.Info("claude-bus listening", "addr", ln.Addr().String(), "data_dir", dir, "version", api.Version)

	sig := make(chan os.Signal, 4)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	for {
		select {
		case err := <-errc:
			if errors.Is(err, http.ErrServerClosed) {
				return nil
			}
			return err
		case s := <-sig:
			if s == syscall.SIGHUP {
				c, err := config.LoadDaemon(cfgPath)
				if err != nil {
					log.Error("reload config", "err", err)
					continue
				}
				c.Listen = cfg.Listen // listen address needs a restart
				svc.SetConfig(c)
				log.Info("config reloaded")
				continue
			}
			log.Info("shutting down", "signal", s.String())
			svc.Stop() // wakes long-polls so Shutdown doesn't hang
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = srv.Shutdown(ctx)
			cancel()
			return nil
		}
	}
}
