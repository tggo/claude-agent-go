//go:build integration

package client

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tggo/claude-agent-go/sessions"
)

func lifecycleSession(t *testing.T, sc SessionConfig) (*Session, func() []Event) {
	t.Helper()
	if _, err := exec.LookPath("claude"); err != nil {
		t.Skip("claude binary not on PATH")
	}
	var mu sync.Mutex
	var evs []Event
	sc.Model, sc.MaxTurns = "haiku", 3
	if sc.WorkDir == "" {
		sc.WorkDir = t.TempDir()
	}
	sc.Env = []string{"CLAUDE_CODE_MAX_RETRIES=0"}
	sc.OnEvent = func(e Event) {
		if e.Kind != EventStream {
			mu.Lock()
			evs = append(evs, e)
			mu.Unlock()
		}
	}
	s, err := OpenSession(sc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, func() []Event {
		mu.Lock()
		defer mu.Unlock()
		return append([]Event(nil), evs...)
	}
}

// TestSession_ResumeAfterKill (scenario S1): the claude process is killed;
// the next Send reopens it with --resume under the same id, and the agent
// still knows what it was told.
func TestSession_ResumeAfterKill(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	s, events := lifecycleSession(t, SessionConfig{})
	t1, err := s.Query(ctx, "The code word is ORCA-17. Reply with exactly: OK", nil)
	if err != nil {
		t.Fatal(err)
	}
	if t1.SessionID != s.ID() {
		t.Fatalf("session id %q, want %q", t1.SessionID, s.ID())
	}
	if out, err := exec.Command("pkill", "-9", "-f", "session-id "+s.ID()).CombinedOutput(); err != nil {
		t.Fatalf("pkill: %v %s", err, out)
	}
	deadline := time.Now().Add(10 * time.Second)
	for s.Running() && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if s.Running() {
		t.Fatal("process still running after kill")
	}
	t2, err := s.Query(ctx, "What is the code word? Reply with just the word.", nil)
	if err != nil {
		t.Fatal(err)
	}
	if t2.SessionID != s.ID() || !strings.Contains(t2.Text, "ORCA") {
		t.Fatalf("after kill: %q in %q", t2.Text, t2.SessionID)
	}
	var kinds []string
	var resumed []bool
	for _, e := range events() {
		kinds = append(kinds, string(e.Kind))
		if e.Kind == EventStarted {
			resumed = append(resumed, e.Resumed)
		}
	}
	if len(resumed) != 2 || resumed[0] || !resumed[1] {
		t.Errorf("events %v, resumed %v", kinds, resumed)
	}
}

// TestSession_HandOverLock (scenario S3): the session is released to a
// terminal that takes the lock and runs claude --resume itself; Send is then
// refused with the held-elsewhere error and starts nothing; once the terminal
// drops the lock, Reacquire resumes the same session, which now includes the
// terminal's turn.
func TestSession_HandOverLock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	work := t.TempDir()
	lockDir, err := ProjectDir(work)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := lifecycleSession(t, SessionConfig{WorkDir: work, LockDir: lockDir})
	if _, err := s.Query(ctx, "The code word is HERON-5. Reply with exactly: OK", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Release(ctx); err != nil {
		t.Fatal(err)
	}

	// The person's terminal: take the lock, then continue the session.
	term, err := LockSession(lockDir, s.ID(), "terminal test")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, "claude", "-p", "--model", "haiku", "--resume", s.ID(),
		"Remember also the second word: MAPLE. Reply with exactly: NOTED")
	cmd.Dir = work
	cmd.Env = append(cmd.Environ(), "CLAUDE_CODE_MAX_RETRIES=0")
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "NOTED") {
		t.Fatalf("terminal turn: %v %s", err, out)
	}

	err = s.Send(ctx, "hello")
	var held *HeldError
	if !errors.As(err, &held) || held.Holder != "terminal test" {
		t.Fatalf("Send while the terminal holds the lock = %v", err)
	}
	if s.Running() {
		t.Fatal("Send started a process while the session was held elsewhere")
	}

	if err := term.Unlock(); err != nil {
		t.Fatal(err)
	}
	if err := s.Reacquire(ctx); err != nil {
		t.Fatal(err)
	}
	turn, err := s.Query(ctx, "What are the two words? Reply with just the two words.", nil)
	if err != nil {
		t.Fatal(err)
	}
	if turn.SessionID != s.ID() || !strings.Contains(turn.Text, "HERON") || !strings.Contains(turn.Text, "MAPLE") {
		t.Fatalf("after reacquire: %q in %q", turn.Text, turn.SessionID)
	}

	// The lock sits next to the transcript it guards.
	if _, err := os.Stat(filepath.Join(lockDir, s.ID()+".jsonl")); err != nil {
		t.Errorf("no transcript next to the lock: %v", err)
	}
	// History has all three turns in order, the terminal's one included.
	hist, err := s.History(sessions.HistoryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, m := range hist {
		lines = append(lines, m.Role+": "+m.Text)
	}
	all := strings.Join(lines, "\n")
	iH, iM, iW := strings.Index(all, "HERON-5. Reply"), strings.Index(all, "MAPLE. Reply"), strings.Index(all, "What are the two words")
	if len(hist) != 6 || iH < 0 || iM < iH || iW < iM {
		t.Fatalf("history:\n%s", all)
	}
}

// TestIntegrationIdleStopResumes: an idle process is stopped and the next
// Send reopens the same conversation.
func TestIntegrationIdleStopResumes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	s, events := lifecycleSession(t, SessionConfig{IdleTimeout: 2 * time.Second})
	if _, err := s.Query(ctx, "The code word is LYNX-3. Reply with exactly: OK", nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for s.Running() && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if s.Running() {
		t.Fatal("idle process not stopped")
	}
	turn, err := s.Query(ctx, "What is the code word? Reply with just the word.", nil)
	if err != nil {
		t.Fatal(err)
	}
	if turn.SessionID != s.ID() || !strings.Contains(turn.Text, "LYNX") {
		t.Fatalf("after idle stop: %q in %q", turn.Text, turn.SessionID)
	}
	var stopped bool
	for _, e := range events() {
		if e.Kind == EventStopped && e.Text == "idle" {
			stopped = true
		}
		if e.Kind == EventExited && e.Err != nil {
			t.Errorf("idle stop was not a clean exit: %v", e.Err)
		}
	}
	if !stopped {
		t.Error("no idle stop event")
	}
}
