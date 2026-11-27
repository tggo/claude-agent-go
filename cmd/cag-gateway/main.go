// Command cag-gateway runs the sandbox gateway (see package gateway) in its
// own container beside a sandbox. Configured by environment only:
//
//	GATEWAY_ADDR    listen address (default ":3128")
//	GATEWAY_ALLOW   comma-separated egress allow-list, e.g. "api.anthropic.com:443,*.github.com"
//	GATEWAY_ROUTES  JSON list of {"name","upstream","header","value"} routes
package main

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/tggo/claude-agent-go/gateway"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(log); err != nil {
		log.Error("gateway", "err", err)
		os.Exit(1)
	}
}

func config(log *slog.Logger) (string, gateway.Config, error) {
	addr := os.Getenv("GATEWAY_ADDR")
	if addr == "" {
		addr = ":3128"
	}
	cfg := gateway.Config{Logger: log}
	for _, a := range strings.Split(os.Getenv("GATEWAY_ALLOW"), ",") {
		if a = strings.TrimSpace(a); a != "" {
			cfg.Allow = append(cfg.Allow, a)
		}
	}
	if raw := os.Getenv("GATEWAY_ROUTES"); raw != "" && raw != "null" {
		var routes []struct{ Name, Upstream, Header, Value string }
		if err := json.Unmarshal([]byte(raw), &routes); err != nil {
			return "", cfg, err
		}
		for _, r := range routes {
			cfg.Routes = append(cfg.Routes, gateway.Route(r))
		}
	}
	return addr, cfg, nil
}

func run(log *slog.Logger) error {
	addr, cfg, err := config(log)
	if err != nil {
		return err
	}
	g, err := gateway.New(cfg)
	if err != nil {
		return err
	}
	log.Info("gateway listening", "addr", addr, "allow", len(cfg.Allow), "routes", len(cfg.Routes))
	srv := &http.Server{Addr: addr, Handler: g, ReadHeaderTimeout: 10 * time.Second}
	return srv.ListenAndServe()
}
