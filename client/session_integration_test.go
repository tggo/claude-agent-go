//go:build integration

package client

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestIntegrationSessionIDResumeFork checks the three session flags against the
// real CLI: a session started under a chosen id reports that id, a new process
// with Resume remembers what was said, and a fork remembers it under a new id.
func TestIntegrationSessionIDResumeFork(t *testing.T) {
	if _, err := exec.LookPath("claude"); err != nil {
		t.Skip("claude binary not on PATH")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	dir := t.TempDir()
	base := Config{Model: "haiku", MaxTurns: 2, WorkDir: dir, Env: []string{"CLAUDE_CODE_MAX_RETRIES=0"}}

	id := NewSessionID()
	cfg := base
	cfg.SessionID = id
	c, err := New(ctx, cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t1, err := c.Query(ctx, "The code word is PELICAN-42. Reply with exactly: OK", nil)
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if t1.SessionID != id {
		t.Fatalf("session id = %q, want the one we chose %q", t1.SessionID, id)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	cfg = base
	cfg.Resume = id
	r, err := New(ctx, cfg)
	if err != nil {
		t.Fatalf("New resume: %v", err)
	}
	t2, err := r.Query(ctx, "What is the code word? Reply with just the word.", nil)
	_ = r.Close()
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if t2.SessionID != id || !strings.Contains(t2.Text, "PELICAN") {
		t.Fatalf("resumed turn = %q in %q, want the code word in %q", t2.Text, t2.SessionID, id)
	}

	forkID := NewSessionID()
	cfg = base
	cfg.Resume, cfg.ForkSession, cfg.SessionID = id, true, forkID
	f, err := New(ctx, cfg)
	if err != nil {
		t.Fatalf("New fork: %v", err)
	}
	t3, err := f.Query(ctx, "Repeat the code word. Reply with just the word.", nil)
	_ = f.Close()
	if err != nil {
		t.Fatalf("turn 3: %v", err)
	}
	if t3.SessionID != forkID || !strings.Contains(t3.Text, "PELICAN") {
		t.Fatalf("fork turn = %q in %q, want the code word in %q", t3.Text, t3.SessionID, forkID)
	}
}
