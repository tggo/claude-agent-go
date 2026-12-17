package client

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tggo/claude-agent-go/claudecli"
	"github.com/tggo/claude-agent-go/sessions"
)

// SessionConfig configures a Session: the Config of every claude process it
// starts, plus the session's identity and lifecycle.
type SessionConfig struct {
	// Config is used for each process. SessionID, Resume and ForkSession must
	// be empty: the Session sets them. Config.OnEvent receives the events of
	// every process of the session plus EventStarted / EventStopped, one at a
	// time, in order per process.
	Config

	// ID is the session id (a UUID). Empty: NewSessionID().
	ID string
	// Existing says ID already has a transcript (a session started earlier,
	// e.g. before the host restarted): the first process opens it with
	// --resume instead of --session-id.
	Existing bool

	// IdleTimeout stops the process once no turn has run for this long; the
	// next Send starts it again with --resume. 0: never. The session keeps
	// its lock while idle.
	IdleTimeout time.Duration

	// LockDir is where the session's lock file lives (see LockSession);
	// ProjectDir(WorkDir) puts it next to the transcript. Empty: no lock, and
	// nothing stops a second process from opening the same session.
	LockDir string
	// Holder is written into the lock file for whoever finds it held.
	// Default "claude-agent-go pid <pid>".
	Holder string
}

// Session is a long-lived conversation that a host keeps open across many
// turns and across claude processes. It starts a process on first use, and
// again with --resume after the process died (crash, OOM, kill) or was
// stopped for being idle. Release hands it to someone else (a person in a
// terminal); the next Send or Reacquire takes it back. Methods are safe for
// concurrent use.
type Session struct {
	cfg     SessionConfig
	onEvent func(Event)
	emitMu  sync.Mutex

	mu      sync.Mutex
	pending []Event // EventStarted/EventStopped, emitted once mu is released
	cur     *Client
	lock    *SessionLock
	closed  bool
	idle    *time.Timer

	hasTranscript atomic.Bool
	lastActive    atomic.Int64 // unix nanos of the last event or Send
}

// OpenSession prepares a session. It starts no process and takes no lock;
// the first Send (or Reacquire) does.
func OpenSession(cfg SessionConfig) (*Session, error) {
	if cfg.SessionID != "" || cfg.Resume != "" || cfg.ForkSession {
		return nil, errors.New("client: SessionConfig manages SessionID/Resume/ForkSession; set ID (and Existing) instead")
	}
	if cfg.ID == "" {
		cfg.ID = NewSessionID()
	}
	if !uuidRe.MatchString(cfg.ID) {
		return nil, fmt.Errorf("client: session ID %q is not a UUID", cfg.ID)
	}
	if cfg.Holder == "" {
		cfg.Holder = fmt.Sprintf("claude-agent-go pid %d", os.Getpid())
	}
	s := &Session{cfg: cfg, onEvent: cfg.OnEvent}
	s.hasTranscript.Store(cfg.Existing)
	return s, nil
}

// ID is the session id.
func (s *Session) ID() string { return s.cfg.ID }

// Busy reports whether a turn is running.
func (s *Session) Busy() bool {
	s.mu.Lock()
	c := s.cur
	s.mu.Unlock()
	return c != nil && c.Busy()
}

// Running reports whether a claude process is up.
func (s *Session) Running() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur != nil && !isDone(s.cur)
}

func isDone(c *Client) bool {
	select {
	case <-c.Done():
		return true
	default:
		return false
	}
}

// emit hands one event to the caller's OnEvent, never two at once.
func (s *Session) emit(e Event) {
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	s.lastActive.Store(e.Time.UnixNano())
	if e.Kind == EventStream {
		switch e.Stream.Type {
		case "user", "assistant", "result":
			// The CLI has taken a message: the transcript exists now, so a
			// restart must resume it rather than start a new one.
			s.hasTranscript.Store(true)
		}
		if e.Stream.IsResult() {
			s.armIdle()
		}
	}
	if s.onEvent == nil {
		return
	}
	s.emitMu.Lock()
	defer s.emitMu.Unlock()
	s.onEvent(e)
}

// unlock releases s.mu and then emits the events queued under it, so the
// caller's OnEvent never runs while s.mu is held and may call any method.
func (s *Session) unlock() {
	evs := s.pending
	s.pending = nil
	s.mu.Unlock()
	for _, e := range evs {
		s.emit(e)
	}
}

// later queues an event for unlock. Callers hold s.mu.
func (s *Session) later(e Event) {
	e.Time = time.Now()
	s.pending = append(s.pending, e)
}

// ensure returns a live process, starting one (taking the lock first) when
// there is none. Callers hold s.mu.
func (s *Session) ensure(ctx context.Context) (*Client, error) {
	if s.closed {
		return nil, errors.New("client: session is closed")
	}
	if s.cur != nil {
		if !isDone(s.cur) {
			return s.cur, nil
		}
		_ = s.cur.Close() // reap the dead one; its exit was already reported
		s.cur = nil
	}
	if s.cfg.LockDir != "" && s.lock == nil {
		l, err := LockSession(s.cfg.LockDir, s.cfg.ID, s.cfg.Holder)
		if err != nil {
			return nil, err
		}
		s.lock = l
	}
	cfg := s.cfg.Config
	resumed := s.hasTranscript.Load()
	if resumed {
		cfg.Resume = s.cfg.ID
	} else {
		cfg.SessionID = s.cfg.ID
	}
	cfg.OnEvent = s.emit
	c, err := New(ctx, cfg)
	if err != nil {
		return nil, err
	}
	s.cur = c
	s.later(Event{Kind: EventStarted, Resumed: resumed})
	return c, nil
}

// Send starts the process if needed (see Session) and writes a user message
// without waiting for the reply (Client.Send). While someone else holds the
// session's lock it returns a *HeldError and starts nothing.
func (s *Session) Send(ctx context.Context, prompt string) error {
	s.mu.Lock()
	defer s.unlock()
	c, err := s.ensure(ctx)
	if err != nil {
		return err
	}
	if err := c.Send(ctx, prompt); err != nil {
		if !isDone(c) {
			return err
		}
		// The process died between the check and the write: once more.
		if c, err = s.ensure(ctx); err != nil {
			return err
		}
		if err := c.Send(ctx, prompt); err != nil {
			return err
		}
	}
	s.lastActive.Store(time.Now().UnixNano())
	s.armIdleLocked()
	return nil
}

// Query is Send plus a wait for the turn's result (Client.Query).
func (s *Session) Query(ctx context.Context, prompt string, onEvent func(claudecli.StreamEvent)) (*Turn, error) {
	s.mu.Lock()
	c, err := s.ensure(ctx)
	s.unlock()
	if err != nil {
		return nil, err
	}
	s.lastActive.Store(time.Now().UnixNano())
	defer s.armIdle()
	return c.Query(ctx, prompt, onEvent)
}

// History returns the session's conversation from its transcript, for a UI
// that connects late (sessions.History). It reads the local
// ~/.claude/projects, so it sees a session run by the Local transport, not
// one inside a container or on another host. A session that has not taken a
// message yet has no transcript: History then returns an empty list.
func (s *Session) History(opt sessions.HistoryOptions) ([]sessions.Message, error) {
	p, err := sessions.TranscriptPath("", s.cfg.WorkDir, s.cfg.ID)
	if err != nil {
		return nil, err
	}
	msgs, err := sessions.History(p, opt)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	return msgs, err
}

// Interrupt stops the running turn, if any.
func (s *Session) Interrupt(ctx context.Context) error {
	s.mu.Lock()
	c := s.cur
	s.mu.Unlock()
	if c == nil || isDone(c) {
		return nil
	}
	return c.Interrupt(ctx)
}

// Release hands the session over: it interrupts a running turn, closes the
// process cleanly (stdin EOF, so the CLI flushes the transcript) and drops
// the lock. A terminal can then take the lock and run claude --resume <id>.
// The next Send or Reacquire takes the session back.
func (s *Session) Release(ctx context.Context) error {
	s.mu.Lock()
	defer s.unlock()
	return s.stop(ctx, "release")
}

// Reacquire takes the session back after Release: it takes the lock and
// starts the process with --resume. It returns a *HeldError while someone
// else holds the lock.
func (s *Session) Reacquire(ctx context.Context) error {
	s.mu.Lock()
	defer s.unlock()
	_, err := s.ensure(ctx)
	return err
}

// Close stops the process and drops the lock for good.
func (s *Session) Close() error {
	s.mu.Lock()
	defer s.unlock()
	if s.closed {
		return nil
	}
	err := s.stop(context.Background(), "close")
	s.closed = true
	if s.idle != nil {
		s.idle.Stop()
	}
	return err
}

// interruptWait bounds how long stop waits for an interrupted turn to end.
var interruptWait = 10 * time.Second

// stop ends the process (interrupting a turn first) and drops the lock.
// Callers hold s.mu.
func (s *Session) stop(ctx context.Context, why string) error {
	c := s.cur
	s.cur = nil
	var err error
	if c != nil && !isDone(c) {
		if c.Busy() {
			ictx, cancel := context.WithTimeout(ctx, interruptWait)
			if c.Interrupt(ictx) == nil {
				for c.Busy() && ictx.Err() == nil {
					time.Sleep(20 * time.Millisecond)
				}
			}
			cancel()
		}
		s.later(Event{Kind: EventStopped, Text: why})
		err = c.Close()
	} else if c != nil {
		_ = c.Close()
	}
	if uerr := s.lock.Unlock(); uerr != nil && err == nil {
		err = uerr
	}
	s.lock = nil
	return err
}

// armIdle (re)starts the idle timer.
func (s *Session) armIdle() {
	if s.cfg.IdleTimeout <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.armIdleLocked()
}

// armIdleLocked is armIdle for callers that hold s.mu.
func (s *Session) armIdleLocked() {
	d := s.cfg.IdleTimeout
	if d <= 0 || s.closed {
		return
	}
	if s.closed {
		return
	}
	if s.idle == nil {
		s.idle = time.AfterFunc(d, s.idleCheck)
		return
	}
	s.idle.Reset(d)
}

// idleCheck stops the process when no turn runs and nothing happened for
// IdleTimeout; otherwise it looks again when that much time has passed.
func (s *Session) idleCheck() {
	d := s.cfg.IdleTimeout
	s.mu.Lock()
	defer s.unlock()
	c := s.cur
	if s.closed || c == nil || isDone(c) {
		return
	}
	quiet := time.Since(time.Unix(0, s.lastActive.Load()))
	if c.Busy() || quiet < d {
		wait := d - quiet
		if c.Busy() || wait <= 0 {
			wait = d
		}
		s.idle.Reset(wait)
		return
	}
	s.cur = nil
	s.later(Event{Kind: EventStopped, Text: "idle"})
	_ = c.Close()
}
