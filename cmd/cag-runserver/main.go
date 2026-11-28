// Command cag-runserver serves claude runs over HTTP for transport.Remote
// (see package runserver). It runs the local claude binary; to put every run
// in a sandbox instead, build your own server with runserver.Handler and a
// sandbox transport. Configured by environment only:
//
//	RUNSERVER_ADDR         listen address (default "127.0.0.1:8090")
//	RUNSERVER_SECRET       shared bearer secret, 24+ characters (required)
//	RUNSERVER_CONCURRENCY  runs at once (default 3)
//	RUNSERVER_BINARY       claude binary (default "claude" on PATH)
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/tggo/claude-agent-go/runserver"
	"github.com/tggo/claude-agent-go/transport"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, log); err != nil {
		log.Error("runserver", "err", err)
		stop()
		os.Exit(1) //nolint:gocritic // stop already called
	}
}

func config(log *slog.Logger) (string, runserver.Config) {
	addr := os.Getenv("RUNSERVER_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8090"
	}
	n, _ := strconv.Atoi(os.Getenv("RUNSERVER_CONCURRENCY"))
	return addr, runserver.Config{
		Secret:        os.Getenv("RUNSERVER_SECRET"),
		Transport:     transport.Local{Binary: os.Getenv("RUNSERVER_BINARY")},
		MaxConcurrent: n,
		Logger:        log,
	}
}

func run(ctx context.Context, log *slog.Logger) error {
	addr, cfg := config(log)
	h, err := runserver.Handler(cfg)
	if err != nil {
		return err
	}
	srv := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Info("runserver listening", "addr", addr, "concurrency", cfg.MaxConcurrent)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
