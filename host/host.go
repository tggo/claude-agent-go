package host

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/tggo/claude-agent-go/budget"
	"github.com/tggo/claude-agent-go/workspace"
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
	// Existing is set by the host once a message was sent: the agent's
	// conversation exists, so reopening must resume it.
	Existing bool `json:"existing,omitempty"`
	// MaxCostUSD caps what the session's turns may cost in total (0: no
	// cap). Once reached, Send and Compact are refused with a
	// *SpendCapError; a turn already running is not stopped.
	MaxCostUSD float64 `json:"max_cost_usd,omitempty"`
	// Worktree, when set, makes Create check out a git worktree for the
	// session and use it as WorkDir (see Worktree). Remove deletes it again
	// only if it holds no uncommitted changes and no commits of its own.
	Worktree *Worktree `json:"worktree,omitempty"`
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
	// Registry, when set, keeps every session on disk: New opens the ones
	// it finds (agents stopped; each resumes on its next Send), and the
	// host saves a session when it is created, sent to, or stopped.
	Registry *Registry
	// OnSaveError gets registry write failures after Create (Create itself
	// fails on one), from any goroutine. Nil drops them.
	OnSaveError func(id string, err error)
	// Budget, when set, gets every turn's cost (by session id), and once
	// it is exceeded the host refuses new turns in every session with a
	// *SpendCapError. A running turn is not stopped.
	Budget *budget.Tracker
	// WorktreeDir is where Spec.Worktree checkouts go. Default: a
	// "<repo>-sessions" folder next to each repo.
	WorktreeDir string
}

// ErrSpendCap: a spend cap is reached; the host starts no new turn.
var ErrSpendCap = errors.New("host: spend cap reached")

// SpendCapError says which cap stopped a turn. errors.Is(err, ErrSpendCap).
type SpendCapError struct {
	ID       string
	SpentUSD float64 // the session's, or the host budget's when Host is true
	MaxUSD   float64
	Host     bool // the host-wide Budget, not the session's MaxCostUSD
}

func (e *SpendCapError) Error() string {
	who := "session " + e.ID
	if e.Host {
		who = "host budget"
	}
	return fmt.Sprintf("host: %s spent $%g of its $%g cap; no new turn starts", who, e.SpentUSD, e.MaxUSD)
}

func (e *SpendCapError) Is(target error) bool { return target == ErrSpendCap }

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
	SpentUSD   float64   `json:"spent_usd"`
	// Tasks are the background tasks (sub-agents) running now.
	Tasks []Task `json:"tasks,omitempty"`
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
	loadErrs []error
}

type entry struct {
	spec    Spec
	s       Session
	created time.Time

	mu     sync.Mutex
	active time.Time // last Send/Reacquire through the host

	saveMu    sync.Mutex // one registry write per session at a time
	stopWatch func()     // ends the watcher (see watch)

	// opMu is held while an operation that may start the agent or a turn
	// runs (start, change); eviction only stops a session whose opMu it
	// can take, so it never stops one a Send is starting a turn in.
	opMu sync.Mutex

	// Under mu: what turns cost before this Session object (from the
	// registry), and how much of s.SpentUSD() went to the host Budget.
	base, budgeted float64
}

func newEntry(spec Spec, s Session, created, active time.Time, spent float64) *entry {
	return &entry{spec: spec, s: s, created: created, active: active, base: spent}
}

// spent is what the session's turns cost so far, over every process.
func (e *entry) spent() float64 {
	cur := e.s.SpentUSD()
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.base + cur
}

// RestartReason is the message on an approval that was pending when the
// host stopped (or crashed): after the restart it is closed as cancelled.
const RestartReason = "the host restarted while this waited for an answer; the tool did not run"

// New returns a host; with IdleAfter set it checks for idle sessions in
// the background until Shutdown. With a Registry it first opens every
// session recorded there; records or sessions that fail are reported by
// LoadErrors, not fatal.
func New(cfg Config) (*Host, error) {
	if cfg.Open == nil {
		return nil, errors.New("host: Config.Open is required")
	}
	h := &Host{cfg: cfg, sessions: map[string]*entry{}, quit: make(chan struct{})}
	if cfg.Registry != nil {
		recs, errs := cfg.Registry.Load()
		h.loadErrs = errs
		for _, rec := range recs {
			s, err := cfg.Open(rec.Spec)
			if err != nil {
				h.loadErrs = append(h.loadErrs, fmt.Errorf("host: reopen %s: %w", rec.Spec.ID, err))
				continue
			}
			s.Log().ResumeAt(rec.NextSeq)
			for _, a := range rec.Pending {
				a.Outcome, a.Message = "cancelled", RestartReason
				s.Log().Append(Event{Kind: EventApprovalDone, Approval: &a})
			}
			e := newEntry(rec.Spec, s, rec.Created, rec.LastActive, rec.SpentUSD)
			if len(rec.Pending) > 0 {
				if err := h.save(e); err != nil {
					h.loadErrs = append(h.loadErrs, fmt.Errorf("host: save %s: %w", rec.Spec.ID, err))
				}
			}
			h.sessions[rec.Spec.ID] = e
			h.watch(e)
		}
	}
	if cfg.IdleAfter > 0 {
		h.loop.Add(1)
		go h.idleLoop()
	}
	return h, nil
}

// LoadErrors lists what New could not restore from the registry.
func (h *Host) LoadErrors() []error { return h.loadErrs }

// save writes e's record, if there is a registry.
func (h *Host) save(e *entry) error { return h.saveWith(e, nil) }

// saveWith writes e's record with pending as its open approvals (nil: the
// session's own Pending).
func (h *Host) saveWith(e *entry, pending []Approval) error {
	if h.cfg.Registry == nil {
		return nil
	}
	e.saveMu.Lock()
	defer e.saveMu.Unlock()
	e.mu.Lock()
	spec := e.spec
	e.mu.Unlock()
	spent := e.spent()
	if pending == nil {
		pending = e.s.Pending()
	}
	return h.cfg.Registry.Save(Record{
		Spec: spec, State: e.s.State(), Created: e.created,
		LastActive: e.lastActive(), NextSeq: e.s.Log().Last() + 1,
		Pending: pending, SpentUSD: spent,
	})
}

// watch follows e's events for the session's life: it saves the record
// when an approval opens or settles, a turn ends or the agent exits, so the
// registry is current even if the host crashes, and passes turn costs on to
// the host Budget. It runs until e.stopWatch. Costs come from
// Session.SpentUSD, not from the events, so a watcher that falls behind
// loses none.
func (h *Host) watch(e *entry) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	e.stopWatch = func() { cancel(); <-done }
	cursor := e.s.Log().Last() // now, so no event after this call is missed
	go func() {
		defer close(done)
		for ctx.Err() == nil {
			ch, err := e.s.Log().Follow(ctx, cursor)
			switch {
			case errors.Is(err, ErrGap):
				// Fell behind: the events are gone, the state is not.
				h.account(e)
				h.saved(e)
				cursor = e.s.Log().Last()
				continue
			case err != nil:
				return // the log is closed
			}
			for ev := range ch {
				cursor = ev.Seq
				switch ev.Kind {
				case EventApproval, EventApprovalDone, EventTurnEnd, EventExited:
					if ev.Kind == EventTurnEnd {
						h.account(e)
					}
					h.saved(e)
				}
			}
			// The channel ends on ctx, on a closed log, or when this watcher
			// fell behind; the next Follow tells which.
		}
	}()
}

// account adds to the host Budget what e's turns cost since the last call.
func (h *Host) account(e *entry) {
	if h.cfg.Budget == nil {
		return
	}
	cur := e.s.SpentUSD()
	e.mu.Lock()
	d := cur - e.budgeted
	if d > 0 {
		e.budgeted = cur
	}
	e.mu.Unlock()
	if d > 0 {
		h.cfg.Budget.Add(e.spec.ID, d)
	}
}

// capErr is the cap that forbids a new turn in e, if any.
func (h *Host) capErr(e *entry) error {
	h.account(e)
	spent := e.spent()
	e.mu.Lock()
	max := e.spec.MaxCostUSD
	e.mu.Unlock()
	if max > 0 && spent >= max {
		return &SpendCapError{ID: e.spec.ID, SpentUSD: spent, MaxUSD: max}
	}
	if b := h.cfg.Budget; b != nil && b.Exceeded() {
		return &SpendCapError{ID: e.spec.ID, SpentUSD: b.Spent(), MaxUSD: b.Max(), Host: true}
	}
	return nil
}

// SetMaxCost changes a session's spend cap (0: none) and records it.
func (h *Host) SetMaxCost(id string, usd float64) error {
	return h.change(id, func(e *entry) error {
		e.spec.MaxCostUSD = usd
		return nil
	})
}

// saved is save for after Create: a failure goes to OnSaveError.
func (h *Host) saved(e *entry) {
	if err := h.save(e); err != nil && h.cfg.OnSaveError != nil {
		h.cfg.OnSaveError(e.spec.ID, err)
	}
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

	undo := func() {}
	if spec.Worktree != nil {
		var err error
		if spec, undo, err = addWorktree(context.Background(), h.cfg.WorktreeDir, spec); err != nil {
			return nil, err
		}
	}
	s, err := h.cfg.Open(spec)
	if err != nil {
		undo()
		return nil, err
	}
	spec.ID = s.ID()
	now := time.Now()
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.sessions[spec.ID]; ok || h.shutdown {
		_ = s.Close()
		undo()
		if h.shutdown {
			return nil, ErrShutdown
		}
		return nil, fmt.Errorf("%w: %s", ErrExists, spec.ID)
	}
	e := newEntry(spec, s, now, now, 0)
	if err := h.save(e); err != nil {
		_ = s.Close()
		undo()
		return nil, fmt.Errorf("host: save %s: %w", spec.ID, err)
	}
	h.sessions[spec.ID] = e
	h.watch(e)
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
		e.mu.Lock()
		spec := e.spec
		e.mu.Unlock()
		spent := e.spent()
		out = append(out, Info{
			SpentUSD: spent,
			Spec:     spec, State: e.s.State(), Created: e.created,
			LastActive: e.lastActive(), LastSeq: e.s.Log().Last(),
			Tasks: e.s.Tasks(),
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
	return h.start(ctx, id, func(s Session) error { return s.Send(ctx, text) }, true)
}

// SendParts is Send for a message with images and file references (see
// Session.SendParts).
func (h *Host) SendParts(ctx context.Context, id string, parts []Part) error {
	return h.start(ctx, id, func(s Session) error { return s.SendParts(ctx, parts) }, true)
}

// Reacquire takes a released session back (see Session.Reacquire), making
// room under MaxLive first.
func (h *Host) Reacquire(ctx context.Context, id string) error {
	return h.start(ctx, id, func(s Session) error { return s.Reacquire(ctx) }, false)
}

func (h *Host) start(ctx context.Context, id string, do func(Session) error, sends bool) error {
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
	e.opMu.Lock()
	defer e.opMu.Unlock()
	if sends {
		if err := h.capErr(e); err != nil {
			return err
		}
	}
	if !live(e.s.State()) {
		h.startMu.Lock()
		defer h.startMu.Unlock()
		if err := h.makeRoom(ctx, e); err != nil {
			return err
		}
	}
	err = do(e.s)
	if err == nil && sends {
		e.mu.Lock()
		e.spec.Existing = true
		e.mu.Unlock()
	}
	h.saved(e)
	return err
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
		if !victim.opMu.TryLock() {
			// An operation is starting a turn there: it is busy, not idle.
			// Wait a moment and look again.
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Millisecond):
			}
			continue
		}
		var err error
		if victim.s.State() == StateLive { // still idle now that we hold it
			err = victim.s.Stop(ctx)
		}
		victim.opMu.Unlock()
		h.saved(victim)
		if err != nil {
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
			h.startMu.Lock()      // not while a start is choosing who to stop
			if e.opMu.TryLock() { // and not while an operation runs on it
				if e.s.State() == StateLive && time.Since(e.lastActive()) >= h.cfg.IdleAfter {
					_ = e.s.Stop(context.Background())
					h.saved(e)
				}
				e.opMu.Unlock()
			}
			h.startMu.Unlock()
		}
	}
}

// SetModel changes a session's model (see Session.SetModel) and records it
// in its Spec.
func (h *Host) SetModel(ctx context.Context, id, model string) error {
	return h.change(id, func(e *entry) error {
		if err := e.s.SetModel(ctx, model); err != nil {
			return err
		}
		e.spec.Model = model
		return nil
	})
}

// SetPermissionMode changes a session's permission mode (see
// Session.SetPermissionMode) and records it in its Spec.
func (h *Host) SetPermissionMode(ctx context.Context, id, mode string) error {
	return h.change(id, func(e *entry) error {
		if err := e.s.SetPermissionMode(ctx, mode); err != nil {
			return err
		}
		e.spec.PermissionMode = mode
		return nil
	})
}

// change runs f on a session's entry under its lock, then saves it.
func (h *Host) change(id string, f func(*entry) error) error {
	e, err := h.entry(id)
	if err != nil {
		return err
	}
	e.opMu.Lock()
	e.mu.Lock()
	err = f(e)
	e.mu.Unlock()
	e.opMu.Unlock()
	if err != nil {
		return err
	}
	h.saved(e)
	return nil
}

// Compact compacts a session's conversation, starting its agent if needed
// (making room under MaxLive first).
func (h *Host) Compact(ctx context.Context, id string) error {
	return h.start(ctx, id, func(s Session) error { return s.Compact(ctx) }, true)
}

// StopTask stops one background task (a sub-agent) of a session. A session
// whose agent is not running has none: that is not an error.
func (h *Host) StopTask(ctx context.Context, id, taskID string) error {
	e, err := h.entry(id)
	if err != nil {
		return err
	}
	e.touch()
	return e.s.StopTask(ctx, taskID)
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
	e.stopWatch()
	err := e.s.Close()
	if h.cfg.Registry != nil {
		err = errors.Join(err, h.cfg.Registry.Delete(id))
	}
	if w := e.spec.Worktree; w != nil {
		ctx := context.Background()
		if why := worktreeBusy(ctx, w); why != "" {
			err = errors.Join(err, &WorktreeKeptError{Dir: w.Dir, Branch: w.Branch, Reason: why})
		} else {
			git := workspace.New("", nil)
			if _, e := git.RunGit(ctx, w.Repo, "worktree", "remove", w.Dir); e != nil {
				err = errors.Join(err, e)
			} else if _, e := git.RunGit(ctx, w.Repo, "branch", "-d", w.Branch); e != nil {
				err = errors.Join(err, e)
			}
		}
	}
	return err
}

// ErrWorktreeKept: Remove removed the session but left its worktree,
// because the worktree holds work (see WorktreeKeptError).
var ErrWorktreeKept = errors.New("host: worktree kept")

// WorktreeKeptError says which worktree Remove left and why.
type WorktreeKeptError struct {
	Dir, Branch, Reason string
}

func (e *WorktreeKeptError) Error() string {
	return fmt.Sprintf("host: worktree %s (branch %s) kept: %s", e.Dir, e.Branch, e.Reason)
}

func (e *WorktreeKeptError) Is(target error) bool { return target == ErrWorktreeKept }

// Shutdown stops every session's agent (a running turn is interrupted and
// ends cleanly) in parallel, keeping the sessions themselves so they can be
// opened again after a restart. Approvals still pending are recorded, so
// the next host closes them with RestartReason. It waits until all have
// stopped or ctx ends. After Shutdown the host takes no new sessions or
// sends.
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
			pending := e.s.Pending() // Stop withdraws them; keep the list
			if err := e.s.Stop(ctx); err != nil {
				errs[i] = fmt.Errorf("%s: %w", e.spec.ID, err)
			}
			// After Stop: the interrupted turn's cost is in SpentUSD.
			e.stopWatch()
			h.account(e)
			if err := h.saveWith(e, pending); err != nil {
				errs[i] = errors.Join(errs[i], fmt.Errorf("%s: save: %w", e.spec.ID, err))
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
