package host

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

// Spec describes a session to open. It is plain data (JSON) so a registry
// can keep it and open the session again after the host restarts.
type Spec struct {
	// ID is the session id. Empty asks the Opener to choose one.
	ID             string `json:"id"`
	WorkDir        string `json:"workdir,omitempty"`
	Model          string `json:"model,omitempty"`
	PermissionMode string `json:"permission_mode,omitempty"`
	// Transport names how the agent runs (local, docker, ssh...); the
	// Opener decides what the names mean.
	Transport string `json:"transport,omitempty"`
	// Options are provider-specific settings.
	Options map[string]string `json:"options,omitempty"`
}

// Opener opens a session from its Spec without starting the agent (the
// first Send does). It is where the provider is chosen.
type Opener func(spec Spec) (Session, error)

// Config sets up a Host.
type Config struct {
	Open Opener
	// MaxLive caps the agent processes running at once (0: no cap). Starting
	// one more stops the least recently active session that has no turn
	// running; if every live session is busy, the start fails with
	// ErrTooManyLive.
	MaxLive int
	// IdleAfter stops a live session's process after this long with no
	// event and no Send (0: never). The session stays and reopens on the
	// next Send.
	IdleAfter time.Duration
}

var (
	ErrNotFound    = errors.New("host: no such session")
	ErrExists      = errors.New("host: session already exists")
	ErrTooManyLive = errors.New("host: too many live sessions, all of them busy")
	ErrShutdown    = errors.New("host: shut down")
)

// Info is a session as List reports it.
type Info struct {
	Spec       Spec      `json:"spec"`
	State      State     `json:"state"`
	Created    time.Time `json:"created"`
	LastActive time.Time `json:"last_active"`
	LastSeq    int64     `json:"last_seq"`
}

// Host keeps many sessions in one process. Safe for concurrent use.
type Host struct {
	cfg Config

	startMu sync.Mutex // one start at a time, so MaxLive holds

	mu       sync.Mutex
	sessions map[string]*entry
	shutdown bool
	quit     chan struct{}
	loop     sync.WaitGroup
}

type entry struct {
	spec    Spec
	s       Session
	created time.Time

	mu     sync.Mutex
	active time.Time // last Send/Reacquire through the host
}

// New returns a host; with IdleAfter set it checks for idle sessions in
// the background until Shutdown.
func New(cfg Config) (*Host, error) {
	if cfg.Open == nil {
		return nil, errors.New("host: Config.Open is required")
	}
	h := &Host{cfg: cfg, sessions: map[string]*entry{}, quit: make(chan struct{})}
	if cfg.IdleAfter > 0 {
		h.loop.Add(1)
		go h.idleLoop()
	}
	return h, nil
}

// Create opens a session (its agent starts on the first Send) and keeps it.
func (h *Host) Create(spec Spec) (Session, error) {
	h.mu.Lock()
	if h.shutdown {
		h.mu.Unlock()
		return nil, ErrShutdown
	}
	if _, ok := h.sessions[spec.ID]; ok && spec.ID != "" {
		h.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrExists, spec.ID)
	}
	h.mu.Unlock()

	s, err := h.cfg.Open(spec)
	if err != nil {
		return nil, err
	}
	spec.ID = s.ID()
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.sessions[spec.ID]; ok || h.shutdown {
		_ = s.Close()
		if h.shutdown {
			return nil, ErrShutdown
		}
		return nil, fmt.Errorf("%w: %s", ErrExists, spec.ID)
	}
	h.sessions[spec.ID] = &entry{spec: spec, s: s, created: now, active: now}
	return s, nil
}

// Get returns a session by id.
func (h *Host) Get(id string) (Session, error) {
	e, err := h.entry(id)
	if err != nil {
		return nil, err
	}
	return e.s, nil
}

func (h *Host) entry(id string) (*entry, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.sessions[id]
	if e == nil {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	return e, nil
}

func (h *Host) entries() []*entry {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]*entry, 0, len(h.sessions))
	for _, e := range h.sessions {
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b *entry) int { return a.created.Compare(b.created) })
	return out
}

// List reports every session, oldest first.
func (h *Host) List() []Info {
	var out []Info
	for _, e := range h.entries() {
		out = append(out, Info{
			Spec: e.spec, State: e.s.State(), Created: e.created,
			LastActive: e.lastActive(), LastSeq: e.s.Log().Last(),
		})
	}
	return out
}

// lastActive is the later of the last host call and the last event.
func (e *entry) lastActive() time.Time {
	e.mu.Lock()
	t := e.active
	e.mu.Unlock()
	if evs, err := e.s.Log().Since(e.s.Log().Last() - 1); err == nil && len(evs) == 1 && evs[0].Time.After(t) {
		t = evs[0].Time
	}
	return t
}

func (e *entry) touch() {
	e.mu.Lock()
	e.active = time.Now()
	e.mu.Unlock()
}

func live(st State) bool { return st == StateLive || st == StateBusy }

// Send writes a message to a session, starting its agent if needed (and
// making room under MaxLive first).
func (h *Host) Send(ctx context.Context, id, text string) error {
	return h.start(ctx, id, func(s Session) error { return s.Send(ctx, text) })
}

// Reacquire takes a released session back (see Session.Reacquire), making
// room under MaxLive first.
func (h *Host) Reacquire(ctx context.Context, id string) error {
	return h.start(ctx, id, func(s Session) error { return s.Reacquire(ctx) })
}

func (h *Host) start(ctx context.Context, id string, do func(Session) error) error {
	h.mu.Lock()
	down := h.shutdown
	h.mu.Unlock()
	if down {
		return ErrShutdown
	}
	e, err := h.entry(id)
	if err != nil {
		return err
	}
	e.touch()
	if live(e.s.State()) {
		return do(e.s)
	}
	h.startMu.Lock()
	defer h.startMu.Unlock()
	if err := h.makeRoom(ctx, e); err != nil {
		return err
	}
	return do(e.s)
}

// makeRoom stops the least recently active live, not busy session while
// starting e would exceed MaxLive. Callers hold startMu.
func (h *Host) makeRoom(ctx context.Context, e *entry) error {
	if h.cfg.MaxLive <= 0 {
		return nil
	}
	for {
		var running []*entry
		var victim *entry
		for _, o := range h.entries() {
			if o == e {
				continue
			}
			st := o.s.State()
			if !live(st) {
				continue
			}
			running = append(running, o)
			if st == StateLive && (victim == nil || o.lastActive().Before(victim.lastActive())) {
				victim = o
			}
		}
		if len(running) < h.cfg.MaxLive {
			return nil
		}
		if victim == nil {
			return fmt.Errorf("%w (%d live)", ErrTooManyLive, len(running))
		}
		if err := victim.s.Stop(ctx); err != nil {
			return fmt.Errorf("host: stop %s to make room: %w", victim.spec.ID, err)
		}
	}
}

func (h *Host) idleLoop() {
	defer h.loop.Done()
	tick := max(h.cfg.IdleAfter/4, 10*time.Millisecond)
	t := time.NewTicker(tick)
	defer t.Stop()
	for {
		select {
		case <-h.quit:
			return
		case <-t.C:
			h.stopIdle()
		}
	}
}

// stopIdle stops every live session idle for IdleAfter or longer.
func (h *Host) stopIdle() {
	for _, e := range h.entries() {
		if e.s.State() == StateLive && time.Since(e.lastActive()) >= h.cfg.IdleAfter {
			h.startMu.Lock() // not while a start is choosing who to stop
			if e.s.State() == StateLive && time.Since(e.lastActive()) >= h.cfg.IdleAfter {
				_ = e.s.Stop(context.Background())
			}
			h.startMu.Unlock()
		}
	}
}

// Remove closes a session for good and forgets it.
func (h *Host) Remove(id string) error {
	h.mu.Lock()
	e := h.sessions[id]
	delete(h.sessions, id)
	h.mu.Unlock()
	if e == nil {
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	return e.s.Close()
}

// Shutdown stops every session's agent (a running turn is interrupted and
// ends cleanly) in parallel, keeping the sessions themselves so they can be
// opened again after a restart. It waits until all have stopped or ctx
// ends. After Shutdown the host takes no new sessions or sends.
func (h *Host) Shutdown(ctx context.Context) error {
	h.mu.Lock()
	if h.shutdown {
		h.mu.Unlock()
		return nil
	}
	h.shutdown = true
	close(h.quit)
	h.mu.Unlock()
	h.loop.Wait()

	es := h.entries()
	errs := make([]error, len(es))
	var wg sync.WaitGroup
	for i, e := range es {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := e.s.Stop(ctx); err != nil {
				errs[i] = fmt.Errorf("%s: %w", e.spec.ID, err)
			}
		}()
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
		return errors.Join(errs...)
	case <-ctx.Done():
		return fmt.Errorf("host: shutdown: %w", ctx.Err())
	}
}
