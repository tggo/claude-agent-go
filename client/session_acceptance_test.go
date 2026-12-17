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

// realClaude gates the acceptance tests that drive the real claude binary.
// They are not behind the integration build tag, so that the plain commands
// in the task's acceptance scenarios run them; instead they run only when
// CAG_TEST_ANTHROPIC_API_KEY is set (it costs money), and skip otherwise. The
// key reaches claude as ANTHROPIC_API_KEY (CAG_TEST_ANTHROPIC_BASE_URL, if
// set, as ANTHROPIC_BASE_URL). It returns the env for the claude process.
func realClaude(t *testing.T) []string {
	t.Helper()
	key := os.Getenv("CAG_TEST_ANTHROPIC_API_KEY")
	if key == "" {
		t.Skip("CAG_TEST_ANTHROPIC_API_KEY not set")
	}
	if _, err := exec.LookPath("claude"); err != nil {
		t.Skip("claude binary not on PATH")
	}
	env := []string{"ANTHROPIC_API_KEY=" + key, "CLAUDE_CODE_MAX_RETRIES=0"}
	if u := os.Getenv("CAG_TEST_ANTHROPIC_BASE_URL"); u != "" {
		env = append(env, "ANTHROPIC_BASE_URL="+u)
	}
	return env
}

func lifecycleSession(t *testing.T, sc SessionConfig) (*Session, func() []Event) {
	t.Helper()
	env := realClaude(t)
	var mu sync.Mutex
	var evs []Event
	sc.Model, sc.MaxTurns = "haiku", 3
	if sc.WorkDir == "" {
		sc.WorkDir = t.TempDir()
	}
	sc.Env = env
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
	cmd.Env = append(cmd.Environ(), realClaude(t)...)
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

// TestSession_IdleShutdownReopens (scenario S15): with a 5 s idle timeout the
// process exits after 6 quiet seconds, and the next Send starts it again with
// --resume under the same id; the agent remembers the earlier turn.
func TestSession_IdleShutdownReopens(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	s, events := lifecycleSession(t, SessionConfig{IdleTimeout: 5 * time.Second})
	if _, err := s.Query(ctx, "The code word is LYNX-3. Reply with exactly: OK", nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(6 * time.Second)
	if s.Running() {
		t.Fatal("process still running after 6 idle seconds")
	}
	turn, err := s.Query(ctx, "What is the code word? Reply with just the word.", nil)
	if err != nil {
		t.Fatal(err)
	}
	if turn.SessionID != s.ID() || !strings.Contains(turn.Text, "LYNX") {
		t.Fatalf("after idle stop: %q in %q", turn.Text, turn.SessionID)
	}
	var stopped bool
	var resumed []bool
	for _, e := range events() {
		switch e.Kind {
		case EventStopped:
			stopped = stopped || e.Text == "idle"
		case EventStarted:
			resumed = append(resumed, e.Resumed)
		case EventExited:
			if e.Err != nil {
				t.Errorf("idle stop was not a clean exit: %v", e.Err)
			}
		}
	}
	if !stopped || len(resumed) != 2 || resumed[0] || !resumed[1] {
		t.Errorf("stopped=%v resumed=%v", stopped, resumed)
	}
}

// TestSession_SendDuringTurn (scenario S14): Send returns at once also while
// the agent runs a 20 s command, and the message sent then is answered after
// that command, in order, with nothing lost. (The CLI folds it into the
// running turn: it reaches the model at the next step, after the command.)
func TestSession_SendDuringTurn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	env := realClaude(t)
	var mu sync.Mutex
	var log []string // one entry per event, in arrival order
	results := make(chan struct{}, 4)
	toolStarted := make(chan struct{}, 1)
	s, err := OpenSession(SessionConfig{Config: Config{
		Model: "haiku", MaxTurns: 4, WorkDir: t.TempDir(), Env: env,
		OnEvent: func(e Event) {
			mu.Lock()
			defer mu.Unlock()
			switch e.Kind {
			case EventSent:
				log = append(log, "sent:"+e.Text[:1])
			case EventStream:
				ev := e.Stream
				switch {
				case ev.IsResult():
					log = append(log, "result")
					results <- struct{}{}
				case ev.Type == "user" && strings.Contains(string(ev.Message), "tool_result"):
					log = append(log, "tool_result")
				case ev.AssistantMessage() != nil:
					for _, b := range ev.AssistantMessage().Content {
						switch {
						case b.Type == "tool_use":
							log = append(log, "tool_use")
							select {
							case toolStarted <- struct{}{}:
							default:
							}
						case b.Type == "text" && strings.Contains(b.Text, "B-ARRIVED"):
							log = append(log, "answer:B")
						}
					}
				}
			}
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Send(ctx, "A: run the shell command `sleep 20 && echo first` with the Bash tool, then reply with exactly: DONE-A"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-toolStarted:
	case <-ctx.Done():
		t.Fatal("the command never started")
	}
	time.Sleep(2 * time.Second) // well inside the 20 s command
	start := time.Now()
	if err := s.Send(ctx, "B: also put the word B-ARRIVED in your answer."); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("Send took %v during a turn", d)
	}
	// Wait for the turn(s) to end and the B answer to show up.
	deadline := time.After(2 * time.Minute)
	for {
		select {
		case <-results:
		case <-deadline:
			t.Fatal("no result")
		}
		mu.Lock()
		joined := strings.Join(log, " ")
		mu.Unlock()
		if strings.Contains(joined, "answer:B") && strings.HasSuffix(joined, "result") && !s.Busy() {
			break
		}
	}
	mu.Lock()
	joined := strings.Join(log, " ")
	mu.Unlock()
	t.Logf("events: %s", joined)
	order := []string{"sent:A", "tool_use", "sent:B", "tool_result", "answer:B", "result"}
	pos := 0
	for _, want := range order {
		i := strings.Index(joined[pos:], want)
		if i < 0 {
			t.Fatalf("%q missing or out of order in: %s", want, joined)
		}
		pos += i + len(want)
	}
}
