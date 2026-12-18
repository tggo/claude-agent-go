// Package claudehost adapts a client.Session (one Claude conversation kept
// open across processes) to host.Session, the provider-neutral interface a
// session host drives. Events become host.Events in the session's
// host.EventLog; tool approvals wait for host.Session.Approve, addressed by
// the CLI's control request id.
package claudehost

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/tggo/claude-agent-go/transport"
	"strings"
	"sync"

	"github.com/tggo/claude-agent-go/claudecli"
	"github.com/tggo/claude-agent-go/client"
	"github.com/tggo/claude-agent-go/host"
)

// Config opens a session. CanUseTool and OnAskUser must be nil: approvals go
// through Session.Approve (an AskUserQuestion arrives as an approval of that
// tool; answer it with Decision.Input = its input plus "answers"). OnEvent,
// if set, still gets every client.Event.
type Config struct {
	client.SessionConfig
	// LogEvents and LogBytes bound the event log (0 = host defaults).
	LogEvents, LogBytes int

	// Open refuses a transport that cannot resume a conversation in a later
	// process (transport.Capabilities.Resume), because a host restarts
	// agents with --resume. AllowNoResume opens it anyway: every restart
	// then starts the conversation over.
	AllowNoResume bool
	// With LockDir empty the session is locked next to its transcript
	// (Capabilities.TranscriptDir), when that is on this machine. NoLock
	// turns that off.
	NoLock bool
}

// Session is a Claude session behind host.Session.
type Session struct {
	cs        *client.Session
	log       *host.EventLog
	approvals host.Approvals
	onEvent   func(client.Event)

	mu       sync.Mutex
	released bool  // Release was called and nothing took it back yet
	held     bool  // the last start found the session held elsewhere
	failed   error // the last start failed for another reason
	closed   bool

	// emit only:
	model    string  // of the last assistant message, for TurnResult.Model
	procCost float64 // the running process's total_cost_usd so far

	spentMu sync.Mutex
	spent   float64 // sum of turn costs
}

var _ host.Session = (*Session)(nil)

// Open creates the session; the claude process starts on the first Send or
// Reacquire. ApprovalTimeout 0 means no bound here (a person may answer
// hours later); set it to deny after a while instead.
func Open(cfg Config) (*Session, error) {
	sc := cfg.SessionConfig
	if sc.CanUseTool != nil || sc.OnAskUser != nil {
		return nil, errors.New("claudehost: approvals go through Session.Approve; leave CanUseTool and OnAskUser nil")
	}
	caps := Capabilities(sc.Config)
	if !caps.Resume && !cfg.AllowNoResume {
		return nil, &host.UnsupportedError{Transport: fmt.Sprintf("%T", sc.Transport), What: "resume a conversation in a later process (for a sandbox: add a transport.SessionMount)"}
	}
	if sc.LockDir == "" && !cfg.NoLock {
		sc.LockDir = caps.TranscriptDir
	}
	if sc.ApprovalTimeout == 0 {
		sc.ApprovalTimeout = client.NoTimeout
	}
	s := &Session{log: host.NewEventLog(cfg.LogEvents, cfg.LogBytes), onEvent: sc.OnEvent}
	sc.CanUseTool = s.canUseTool
	sc.OnEvent = s.emit
	cs, err := client.OpenSession(sc)
	if err != nil {
		return nil, err
	}
	s.cs = cs
	return s, nil
}

// Client is the underlying client.Session, for what host.Session does not
// cover (Query, History).
func (s *Session) Client() *client.Session { return s.cs }

func (s *Session) ID() string               { return s.cs.ID() }
func (s *Session) Log() *host.EventLog      { return s.log }
func (s *Session) Pending() []host.Approval { return s.approvals.List() }

func (s *Session) Events(ctx context.Context, after int64) (<-chan host.Event, error) {
	return s.log.Follow(ctx, after)
}

// started records how a start (Send, Reacquire) went.
func (s *Session) started(err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.held, s.failed = false, nil
	switch {
	case err == nil:
		s.released = false
	case errors.Is(err, client.ErrHeldElsewhere):
		s.held = true
		return errors.Join(err, host.ErrHeld)
	case !s.cs.Running():
		s.failed = err
	}
	return err
}

func (s *Session) Send(ctx context.Context, text string) error {
	return s.started(s.cs.Send(ctx, text))
}

// Capabilities are the transport's (transport.CapabilitiesOf) for this
// config; for a local CLI with HOME set in Env the transcripts are under
// that HOME.
func Capabilities(c client.Config) transport.Capabilities {
	caps := transport.CapabilitiesOf(c.Transport, c.WorkDir)
	if _, local := c.Transport.(transport.Local); c.Transport == nil || local {
		for _, kv := range c.Env {
			if home, ok := strings.CutPrefix(kv, "HOME="); ok {
				caps.TranscriptDir = transport.LocalTranscriptDir(home, c.WorkDir)
			}
		}
	}
	return caps
}

func (s *Session) SendParts(ctx context.Context, parts []host.Part) error {
	cp := make([]client.Part, len(parts))
	for i, p := range parts {
		cp[i] = client.Part{Text: p.Text, File: p.File}
		if p.Image != nil {
			cp[i].Image = &client.Image{MediaType: p.Image.MediaType, Data: p.Image.Data}
		}
	}
	err := s.cs.SendParts(ctx, cp)
	if ie, ok := errors.AsType[*client.InputError](err); ok {
		return &host.InputError{Part: ie.Part, Reason: ie.Reason}
	}
	return s.started(err)
}

func (s *Session) Reacquire(ctx context.Context) error {
	return s.started(s.cs.Reacquire(ctx))
}

func (s *Session) Interrupt(ctx context.Context) error { return s.cs.Interrupt(ctx) }

// Tasks lists the sub-agents (and other background tasks) running now.
func (s *Session) Tasks() []host.Task {
	var out []host.Task
	for _, t := range s.cs.Tasks() {
		out = append(out, *task(&t))
	}
	return out
}

// StopTask stops one background task (control request stop_task). The CLI
// reports it stopped, then takes a turn of its own to tell the agent.
func (s *Session) StopTask(ctx context.Context, id string) error {
	return s.cs.StopTask(ctx, id)
}

// task maps a claudecli.TaskEvent to a host.Task.
func task(t *claudecli.TaskEvent) *host.Task {
	ht := &host.Task{ID: t.TaskID, ToolUseID: t.ToolUseID, ParentID: t.ParentTaskID, Agent: t.SubagentType, Description: t.Description,
		Background: t.Background, Status: host.TaskRunning, LastTool: t.LastToolName, Tokens: t.TotalTokens, ToolUses: t.ToolUses}
	if t.Ended() {
		ht.Status, ht.Summary = t.Status, t.Summary
		if ht.Status == "killed" {
			ht.Status = "stopped"
		}
	}
	return ht
}

func (s *Session) SetModel(ctx context.Context, model string) error {
	return s.cs.SetModel(ctx, model)
}

func (s *Session) SetPermissionMode(ctx context.Context, mode string) error {
	return s.cs.SetPermissionMode(ctx, mode)
}

func (s *Session) Compact(ctx context.Context) error { return s.started(s.cs.Compact(ctx)) }

func (s *Session) SpentUSD() float64 {
	s.spentMu.Lock()
	defer s.spentMu.Unlock()
	return s.spent
}

func (s *Session) Approve(_ context.Context, id string, d host.Decision) error {
	return s.approvals.Answer(id, d)
}

func (s *Session) Stop(ctx context.Context) error { return s.cs.Stop(ctx) }

func (s *Session) Release(ctx context.Context) error {
	err := s.cs.Release(ctx)
	s.mu.Lock()
	s.released = true
	s.mu.Unlock()
	return err
}

func (s *Session) Close() error {
	err := s.cs.Close()
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.log.Close()
	return err
}

func (s *Session) State() host.State {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.closed:
		return host.StateClosed
	case s.held:
		return host.StateHeld
	case s.failed != nil:
		return host.StateFailed
	case s.cs.Active():
		return host.StateBusy // a turn, or a background task, runs
	case s.cs.Running():
		return host.StateLive
	case s.released:
		return host.StateReleased
	}
	return host.StateIdle
}

// canUseTool waits for Approve. The approval is published from inside Wait,
// so Approve can never come before it is pending. A timeout or a withdrawn
// request returns an error, which the client turns into a deny.
func (s *Session) canUseTool(ctx context.Context, tool string, input json.RawMessage, pc client.PermissionContext) (client.PermissionResult, error) {
	a := host.Approval{ID: pc.RequestID, Tool: tool, AgentID: pc.AgentID, Description: pc.Description, Input: input}
	d, err := s.approvals.Wait(ctx, a, func() {
		s.log.Append(host.Event{Kind: host.EventApproval, Approval: &a})
	})
	switch {
	case err != nil:
		return client.PermissionResult{}, err
	case !d.Allow:
		msg := d.Message
		if msg == "" {
			msg = "denied by the user"
		}
		return client.Deny(msg), nil
	case len(d.Input) > 0:
		return client.AllowWithInput(d.Input), nil
	}
	return client.Allow(), nil
}

func (s *Session) emit(e client.Event) {
	switch {
	case e.Kind == client.EventStarted:
		s.procCost = 0 // a new process counts from zero
	case e.Kind == client.EventStream && e.Stream.IsAssistant() && !e.Stream.IsSubagent():
		if m := e.Stream.AssistantMessage(); m != nil && m.Model != "" {
			s.model = m.Model
		}
	}
	for _, he := range Convert(e) {
		if he.Kind == host.EventTurnEnd && he.Turn != nil {
			he.Turn.Model = s.model // the model that wrote this turn's last reply
			// The CLI's total_cost_usd runs over the whole process: the
			// turn cost is what it grew by.
			total := he.Turn.CostUSD
			he.Turn.CostUSD = max(total-s.procCost, 0)
			s.procCost = total
			s.spentMu.Lock()
			s.spent += he.Turn.CostUSD
			s.spentMu.Unlock()
		}
		s.log.Append(he)
	}
	if s.onEvent != nil {
		s.onEvent(e)
	}
}

// Convert maps one client.Event to the host events it stands for (an
// assistant line with text and two tool calls is three). EventPermission
// maps to nothing: the session publishes the approval itself once Approve
// can answer it. TurnResult.CostUSD is the CLI's total_cost_usd, which runs
// over the whole process; Session turns it into the turn's own cost.
func Convert(e client.Event) []host.Event {
	base := host.Event{Time: e.Time}
	one := func(he host.Event) []host.Event {
		he.Time = e.Time
		return []host.Event{he}
	}
	switch e.Kind {
	case client.EventSent:
		return one(host.Event{Kind: host.EventSent, Text: e.Text, Steer: e.Steer})
	case client.EventAccepted:
		return one(host.Event{Kind: host.EventAccepted, Text: e.Text, Steer: e.Steer, Raw: raw(e.Stream)})
	case client.EventStarted:
		return one(host.Event{Kind: host.EventStarted, Resumed: e.Resumed})
	case client.EventStopped:
		return one(host.Event{Kind: host.EventStopped, Text: e.Text})
	case client.EventExited:
		he := host.Event{Kind: host.EventExited}
		if e.Err != nil {
			he.Err = e.Err.Error()
		}
		return one(he)
	case client.EventPermissionDone:
		p := e.Permission
		return one(host.Event{Kind: host.EventApprovalDone, Approval: &host.Approval{
			ID: p.RequestID, Tool: p.ToolName, AgentID: p.AgentID, Description: p.Description, Input: p.Input,
			Outcome: p.Outcome, Message: p.Message,
		}})
	case client.EventStream:
		return convertStream(base, e.Stream)
	}
	return nil
}

func raw(ev *claudecli.StreamEvent) json.RawMessage {
	if ev == nil {
		return nil
	}
	return json.RawMessage(ev.Raw)
}

func convertStream(base host.Event, ev *claudecli.StreamEvent) []host.Event {
	base.Raw = raw(ev)
	if ev.IsSubagent() {
		base.Agent = &host.AgentRef{ID: ev.AgentID, ToolUseID: ev.ParentToolUseID}
	}
	if t := ev.Task(); t != nil && t.Kind != "updated" {
		// task_updated repeats what task_notification says (with the
		// summary): it stays an EventOther, so one task ends once.
		he := base
		he.Kind, he.Task = host.EventTask, task(t)
		return []host.Event{he}
	}
	with := func(k host.EventKind, f func(*host.Event)) host.Event {
		he := base
		he.Kind = k
		f(&he)
		return he
	}
	switch {
	case ev.IsResult():
		return []host.Event{with(host.EventTurnEnd, func(he *host.Event) {
			he.Turn = &host.TurnResult{IsError: ev.IsError, CostUSD: ev.Cost(), Text: ev.Result}
			var u struct {
				Usage *claudecli.MessageUsage `json:"usage"`
			}
			if json.Unmarshal(ev.Raw, &u) == nil && u.Usage != nil {
				he.Turn.InputTokens, he.Turn.OutputTokens = u.Usage.InputTokens, u.Usage.OutputTokens
				he.Turn.CacheReadTokens, he.Turn.CacheWriteTokens = u.Usage.CacheReadInputTokens, u.Usage.CacheCreationInputTokens
			}
		})}
	case ev.Type == "assistant" || ev.Type == "user":
		var m struct {
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(ev.Message, &m) != nil {
			break
		}
		var blocks []claudecli.ContentBlock
		if json.Unmarshal(m.Content, &blocks) != nil && ev.Type == "user" {
			return nil // a plain string: a user message, reported as accepted
		}
		var out []host.Event
		for _, b := range blocks {
			switch b.Type {
			case claudecli.BlockText:
				if ev.Type == "assistant" && strings.TrimSpace(b.Text) != "" {
					out = append(out, with(host.EventText, func(he *host.Event) { he.Text = b.Text }))
				}
			case claudecli.BlockToolUse:
				out = append(out, with(host.EventToolUse, func(he *host.Event) {
					he.Tool = &host.ToolCall{ID: b.ID, Name: b.Name, Input: b.Input}
				}))
			case claudecli.BlockToolResult:
				out = append(out, with(host.EventToolResult, func(he *host.Event) {
					he.Tool = &host.ToolCall{ID: b.ToolUseID, Output: resultText(b.Content), IsError: b.IsError}
				}))
			}
		}
		if out != nil {
			return out
		}
		if ev.Type == "user" {
			return nil // nothing a UI shows (an echo is EventAccepted)
		}
	}
	return []host.Event{with(host.EventOther, func(*host.Event) {})}
}

// resultText is a tool_result's content: a string, or text blocks.
func resultText(c json.RawMessage) string {
	var s string
	if json.Unmarshal(c, &s) == nil {
		return s
	}
	var blocks []claudecli.ContentBlock
	_ = json.Unmarshal(c, &blocks)
	var parts []string
	for _, b := range blocks {
		if b.Type == claudecli.BlockText {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}
