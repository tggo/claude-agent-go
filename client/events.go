package client

import (
	"context"
	"fmt"
	"time"

	"github.com/tggo/claude-agent-go/claudecli"
)

// EventKind names what an Event reports.
type EventKind string

const (
	// EventSent: a user message was written to the CLI (Text, Steer).
	EventSent EventKind = "sent"
	// EventStream: a line the CLI wrote (Stream). A turn ends with the line
	// for which Stream.IsResult() is true.
	EventStream EventKind = "stream"
	// EventPermission: the CLI asks whether a tool may run (Permission); the
	// CanUseTool / OnAskUser callback is running now.
	EventPermission EventKind = "permission"
	// EventPermissionDone: that request is settled (Permission.Outcome).
	EventPermissionDone EventKind = "permission_done"
	// EventStarted: a Session started a claude process (Resumed: with
	// --resume, else with --session-id).
	EventStarted EventKind = "started"
	// EventStopped: a Session is stopping its process on purpose (Text:
	// "idle", "release" or "close"); EventExited follows.
	EventStopped EventKind = "stopped"
	// EventExited: the claude process ended (Err is its exit error, nil on a
	// clean exit). It is the last event of a Client.
	EventExited EventKind = "exited"
)

// Event is one entry of a session's event stream (Config.OnEvent): every line
// the CLI writes, plus what the SDK itself did, in the order it happened, for
// the whole life of the process, between turns too.
type Event struct {
	Kind   EventKind
	Time   time.Time
	Stream *claudecli.StreamEvent // EventStream
	Text   string                 // EventSent: the message
	// Steer is true on EventSent when a turn was already running. The CLI does
	// not queue such a message as a turn of its own: it hands it to the model
	// at the next step of the running turn, and that turn ends with one result
	// for both messages (verified on CLI 2.1.352).
	Steer bool
	// Resumed is set on EventStarted when the process continues an existing
	// transcript (--resume).
	Resumed bool
	Err     error // EventExited
	// Permission is set on EventPermission and EventPermissionDone.
	Permission *PermissionEvent

	epoch int64 // EventStream: results read before this line (see Client.results)
}

func (c *Client) emitPermission(kind EventKind, pe PermissionEvent) {
	if c.qcond == nil { // a bare Client in unit tests has no event queue
		return
	}
	c.enqueue(Event{Kind: kind, Permission: &pe})
}

// Send writes a user message and returns without waiting for the reply. The
// reply arrives on Config.OnEvent; the turn ends with a result line. Send may
// be called while a turn is running (also while a Query waits): the CLI then
// folds the message into the running turn, see Event.Steer. Safe to call from
// any goroutine.
func (c *Client) Send(ctx context.Context, prompt string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.closed.Load() {
		return fmt.Errorf("client is closed")
	}
	steer := c.busy.Swap(true)
	if err := c.writeLine(userMessage{
		Type:    "user",
		Message: userMessageBody{Role: "user", Content: prompt},
	}); err != nil {
		c.busy.Store(steer)
		return err
	}
	c.enqueue(Event{Kind: EventSent, Text: prompt, Steer: steer})
	return nil
}

// Done is closed when the claude process has exited.
func (c *Client) Done() <-chan struct{} { return c.done }

// Busy reports whether a turn is running: a message was sent and its result
// has not arrived yet.
func (c *Client) Busy() bool { return c.busy.Load() }
