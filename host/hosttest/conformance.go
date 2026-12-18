package hosttest

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tggo/claude-agent-go/host"
)

// PNG is a 1x1 image for tests.
var PNG, _ = base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==")

// Run checks that a host.Session behaves as the interface says, the same way
// for every provider. open returns a fresh, idle session whose agent answers
// a plain message with text, and answers "tool Bash ..." by asking to run
// Bash (the in-memory fake does; a real agent is given a model script that
// does). Run closes the session at the end.
func Run(t *testing.T, open func(t *testing.T) host.Session) {
	t.Run("send and follow", func(t *testing.T) {
		s := open(t)
		defer s.Close()
		if st := s.State(); st != host.StateIdle {
			t.Fatalf("state before Send = %s", st)
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		ch, err := s.Events(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Send(ctx, "hello"); err != nil {
			t.Fatal(err)
		}
		evs := until(t, ch, host.EventTurnEnd)
		wantInOrder(t, evs, host.EventStarted, host.EventSent, host.EventAccepted, host.EventText, host.EventTurnEnd)
		checkSeqs(t, evs)
		waitState(t, s, host.StateLive)

		// A UI that reconnects from the middle gets the rest, in order.
		mid := evs[len(evs)/2].Seq
		ch2, err := s.Events(ctx, mid)
		if err != nil {
			t.Fatal(err)
		}
		if e := next(t, ch2); e.Seq != mid+1 {
			t.Fatalf("reconnect from %d got %d", mid, e.Seq)
		}
	})

	t.Run("approval allow and deny", func(t *testing.T) {
		s := open(t)
		defer s.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		ch, err := s.Events(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Approve(ctx, "no-such-id", host.Decision{Allow: true}); !errors.Is(err, host.ErrUnknownApproval) {
			t.Fatalf("Approve(unknown) = %v", err)
		}
		for _, allow := range []bool{true, false} {
			if err := s.Send(ctx, "tool Bash echo hi"); err != nil {
				t.Fatal(err)
			}
			evs := until(t, ch, host.EventApproval)
			a := evs[len(evs)-1].Approval
			if a == nil || a.ID == "" || a.Tool != "Bash" {
				t.Fatalf("approval = %+v", a)
			}
			if p := s.Pending(); len(p) != 1 || p[0].ID != a.ID {
				t.Fatalf("pending = %+v", p)
			}
			if st := s.State(); st != host.StateBusy {
				t.Errorf("state while waiting = %s", st)
			}
			if err := s.Approve(ctx, a.ID, host.Decision{Allow: allow, Message: "not now"}); err != nil {
				t.Fatal(err)
			}
			if err := s.Approve(ctx, a.ID, host.Decision{Allow: true}); !errors.Is(err, host.ErrUnknownApproval) {
				t.Fatalf("second Approve = %v", err)
			}
			evs = until(t, ch, host.EventTurnEnd)
			var done *host.Approval
			ran := false
			for _, e := range evs {
				if e.Kind == host.EventApprovalDone {
					done = e.Approval
				}
				if e.Kind == host.EventToolResult && !e.Tool.IsError {
					ran = true // a denied call may still get an error result
				}
			}
			want := map[bool]string{true: "allow", false: "deny"}[allow]
			if done == nil || done.ID != a.ID || done.Outcome != want {
				t.Fatalf("approval done = %+v, want %s", done, want)
			}
			if ran != allow {
				t.Fatalf("allow=%v but tool ran=%v", allow, ran)
			}
			if len(s.Pending()) != 0 {
				t.Fatal("still pending")
			}
			waitState(t, s, host.StateLive)
		}
	})

	t.Run("rich input", func(t *testing.T) {
		s := open(t)
		defer s.Close()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		err := s.SendParts(ctx, []host.Part{{Text: "a", File: "b"}})
		var ie *host.InputError
		if !errors.Is(err, host.ErrInvalidInput) || !errors.As(err, &ie) || ie.Part != 0 {
			t.Fatalf("a part with two fields: %v", err)
		}
		if err := s.SendParts(ctx, nil); !errors.Is(err, host.ErrInvalidInput) {
			t.Fatalf("no parts: %v", err)
		}
		if s.Log().Last() != 0 {
			t.Fatal("a refused message left events")
		}
		ch, err := s.Events(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.SendParts(ctx, []host.Part{{Text: "what is this"}, {Image: &host.Image{MediaType: "image/png", Data: PNG}}}); err != nil {
			t.Fatal(err)
		}
		until(t, ch, host.EventTurnEnd)
	})

	t.Run("model, mode, compact", func(t *testing.T) {
		s := open(t)
		defer s.Close()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		ch, err := s.Events(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Send(ctx, "hello"); err != nil {
			t.Fatal(err)
		}
		until(t, ch, host.EventTurnEnd)
		if err := s.SetModel(ctx, "sonnet"); err != nil {
			t.Fatal(err)
		}
		if err := s.SetPermissionMode(ctx, "acceptEdits"); err != nil {
			t.Fatal(err)
		}
		if err := s.SetPermissionMode(ctx, "no-such-mode"); err == nil {
			t.Fatal("an unknown permission mode was accepted")
		}
		if err := s.Send(ctx, "after the change"); err != nil {
			t.Fatal(err)
		}
		evs := until(t, ch, host.EventTurnEnd)
		if m := evs[len(evs)-1].Turn.Model; !strings.Contains(m, "sonnet") {
			t.Fatalf("turn model after SetModel(sonnet) = %q", m)
		}
		if err := s.Compact(ctx); err != nil {
			t.Fatal(err)
		}
		if err := s.Send(ctx, "after compact"); err != nil {
			t.Fatal(err)
		}
		until(t, ch, host.EventTurnEnd)
	})

	t.Run("stop keeps the session", func(t *testing.T) {
		s := open(t)
		defer s.Close()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		ch, err := s.Events(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Send(ctx, "hello"); err != nil {
			t.Fatal(err)
		}
		until(t, ch, host.EventTurnEnd)
		if err := s.Stop(ctx); err != nil {
			t.Fatal(err)
		}
		evs := until(t, ch, host.EventExited)
		wantInOrder(t, evs, host.EventStopped, host.EventExited)
		waitState(t, s, host.StateIdle)
		if err := s.Send(ctx, "again"); err != nil {
			t.Fatal(err)
		}
		evs = until(t, ch, host.EventTurnEnd)
		wantInOrder(t, evs, host.EventStarted, host.EventSent, host.EventText, host.EventTurnEnd)
	})

	t.Run("background task", func(t *testing.T) {
		s := open(t)
		defer s.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		ch, err := s.Events(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.StopTask(ctx, "no-such-task"); err != nil {
			t.Fatalf("StopTask before start = %v", err)
		}
		// The agent starts a task that runs until it is stopped; the turn
		// ends while it runs, and the session stays busy.
		if err := s.Send(ctx, "start a background task"); err != nil {
			t.Fatal(err)
		}
		var started *host.Task
		evs := allowUntil(t, s, ch, func(e host.Event) bool {
			if e.Kind == host.EventTask && started == nil {
				started = e.Task
			}
			return e.Kind == host.EventTurnEnd
		})
		if started == nil {
			evs = append(evs, allowUntil(t, s, ch, func(e host.Event) bool { return e.Kind == host.EventTask })...)
			started = evs[len(evs)-1].Task
		}
		if started.ID == "" || started.Status != host.TaskRunning || !started.Background {
			t.Fatalf("started task = %+v", started)
		}
		if ts := s.Tasks(); len(ts) != 1 || ts[0].ID != started.ID {
			t.Fatalf("Tasks after the turn = %+v\n%s", ts, describeAll(evs))
		}
		if st := s.State(); st != host.StateBusy {
			t.Fatalf("state while a task runs = %s", st)
		}

		// StopTask ends it; the agent may then take a turn of its own.
		if err := s.StopTask(ctx, started.ID); err != nil {
			t.Fatal(err)
		}
		evs = allowUntil(t, s, ch, func(e host.Event) bool {
			return e.Kind == host.EventTask && e.Task.ID == started.ID && e.Task.Status != host.TaskRunning
		})
		if st := evs[len(evs)-1].Task.Status; st != "stopped" {
			t.Fatalf("stopped task status = %q", st)
		}
		waitState(t, s, host.StateLive)
		if ts := s.Tasks(); len(ts) != 0 {
			t.Fatalf("Tasks after StopTask = %+v", ts)
		}
		// Skip the agent's own turn, if it took one.
		if ch, err = s.Events(ctx, s.Log().Last()); err != nil {
			t.Fatal(err)
		}
		if err := s.Send(ctx, "hello"); err != nil {
			t.Fatal(err)
		}
		allowUntil(t, s, ch, func(e host.Event) bool { return e.Kind == host.EventTurnEnd })
		waitState(t, s, host.StateLive)

		// Stop with a task running does not wait for it.
		if err := s.Send(ctx, "start a background task"); err != nil {
			t.Fatal(err)
		}
		allowUntil(t, s, ch, func(e host.Event) bool { return e.Kind == host.EventTurnEnd })
		waitFor(t, "a task runs", func() bool { return len(s.Tasks()) == 1 })
		t0 := time.Now()
		if err := s.Stop(ctx); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(t0); d > 10*time.Second {
			t.Fatalf("Stop with a task running took %v", d)
		}
		waitState(t, s, host.StateIdle)
		if ts := s.Tasks(); len(ts) != 0 {
			t.Fatalf("Tasks after Stop = %+v", ts)
		}
	})

	t.Run("release reacquire close", func(t *testing.T) {
		s := open(t)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		ch, err := s.Events(ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Send(ctx, "hello"); err != nil {
			t.Fatal(err)
		}
		until(t, ch, host.EventTurnEnd)
		if err := s.Release(ctx); err != nil {
			t.Fatal(err)
		}
		evs := until(t, ch, host.EventExited)
		wantInOrder(t, evs, host.EventStopped, host.EventExited)
		if st := s.State(); st != host.StateReleased {
			t.Fatalf("state after Release = %s", st)
		}
		if err := s.Reacquire(ctx); err != nil {
			t.Fatal(err)
		}
		until(t, ch, host.EventStarted)
		if st := s.State(); st != host.StateLive {
			t.Fatalf("state after Reacquire = %s", st)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if st := s.State(); st != host.StateClosed {
			t.Fatalf("state after Close = %s", st)
		}
		for range ch { // the follower ends once the log is closed
		}
	})
}

func next(t *testing.T, ch <-chan host.Event) host.Event {
	t.Helper()
	select {
	case e, ok := <-ch:
		if !ok {
			t.Fatal("event stream ended")
		}
		return e
	case <-time.After(time.Minute):
		t.Fatal("no event within a minute")
	}
	return host.Event{}
}

// until reads events up to and including the first of kind.
func until(t *testing.T, ch <-chan host.Event, kind host.EventKind) []host.Event {
	t.Helper()
	var evs []host.Event
	for {
		select {
		case e, ok := <-ch:
			if !ok {
				t.Fatalf("event stream ended waiting for %s; got: %s", kind, kinds(evs))
			}
			evs = append(evs, e)
			if e.Kind == kind {
				return evs
			}
		case <-time.After(time.Minute):
			t.Fatalf("no %s within a minute; got: %s", kind, describeAll(evs))
		}
	}
}

func describeAll(evs []host.Event) string {
	var b []string
	for _, e := range evs {
		d := string(e.Kind)
		switch {
		case e.Text != "":
			d += "(" + e.Text + ")"
		case e.Tool != nil:
			d += "(" + e.Tool.Name + e.Tool.Output + ")"
		case e.Approval != nil:
			d += "(" + e.Approval.Outcome + " " + e.Approval.Message + ")"
		}
		b = append(b, d)
	}
	return strings.Join(b, " ")
}

func kinds(evs []host.Event) string {
	var b []string
	for _, e := range evs {
		b = append(b, string(e.Kind))
	}
	return strings.Join(b, " ")
}

func wantInOrder(t *testing.T, evs []host.Event, want ...host.EventKind) {
	t.Helper()
	i := 0
	for _, e := range evs {
		if i < len(want) && e.Kind == want[i] {
			i++
		}
	}
	if i < len(want) {
		t.Fatalf("want %v in order, got: %s", want, kinds(evs))
	}
}

func checkSeqs(t *testing.T, evs []host.Event) {
	t.Helper()
	for i, e := range evs {
		if e.Seq != int64(i+1) {
			t.Fatalf("event %d has seq %d: %s", i, e.Seq, kinds(evs))
		}
	}
}

func waitState(t *testing.T, s host.Session, want host.State) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for s.State() != want {
		if time.Now().After(deadline) {
			t.Fatalf("state = %s, want %s", s.State(), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// allowUntil reads events, allowing every approval on the way, until done
// says so; it returns what it read.
func allowUntil(t *testing.T, s host.Session, ch <-chan host.Event, done func(host.Event) bool) []host.Event {
	t.Helper()
	var evs []host.Event
	for {
		e := next(t, ch)
		evs = append(evs, e)
		if e.Kind == host.EventApproval {
			if err := s.Approve(context.Background(), e.Approval.ID, host.Decision{Allow: true}); err != nil {
				t.Fatal(err)
			}
		}
		if done(e) {
			return evs
		}
	}
}

// waitFor waits up to a minute for cond.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting: %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
