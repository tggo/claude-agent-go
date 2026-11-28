package main

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"
)

func TestConfigDefaults(t *testing.T) {
	t.Setenv("RUNSERVER_ADDR", "")
	t.Setenv("RUNSERVER_CONCURRENCY", "5")
	t.Setenv("RUNSERVER_SECRET", "s")
	addr, cfg := config(slog.New(slog.DiscardHandler))
	if addr != "127.0.0.1:8090" || cfg.MaxConcurrent != 5 || cfg.Secret != "s" {
		t.Fatalf("%s %+v", addr, cfg)
	}
}

func TestRunRejectsShortSecret(t *testing.T) {
	t.Setenv("RUNSERVER_SECRET", "short")
	if err := run(context.Background(), slog.New(slog.DiscardHandler)); err == nil {
		t.Fatal("short secret accepted")
	}
}

func TestRunServesAndShutsDown(t *testing.T) {
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := l.Addr().String()
	_ = l.Close()
	t.Setenv("RUNSERVER_ADDR", addr)
	t.Setenv("RUNSERVER_SECRET", "0123456789abcdef0123456789abcdef")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, slog.New(slog.DiscardHandler)) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := http.Get("http://" + addr + "/healthz")
		if err == nil && resp.StatusCode == http.StatusNoContent {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("not serving: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	t.Setenv("RUNSERVER_ADDR", "256.0.0.1:1")
	if err := run(context.Background(), slog.New(slog.DiscardHandler)); err == nil {
		t.Fatal("bad address accepted")
	}
}
