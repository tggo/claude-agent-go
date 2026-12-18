package hosttest

import (
	"context"
	"errors"
	"testing"

	"github.com/tggo/claude-agent-go/host"
)

func TestFakeConforms(t *testing.T) {
	Run(t, func(t *testing.T) host.Session { return New("s1") })
}

func TestFakeHeldAndInterrupt(t *testing.T) {
	s := New("s2")
	defer s.Close()
	ctx := context.Background()
	s.HoldBy("terminal")
	if err := s.Send(ctx, "hi"); !errors.Is(err, host.ErrHeld) || s.State() != host.StateHeld {
		t.Fatalf("Send while held = %v, %s", err, s.State())
	}
	if err := s.Reacquire(ctx); !errors.Is(err, host.ErrHeld) {
		t.Fatal(err)
	}
	s.Free()
	if err := s.Reacquire(ctx); err != nil {
		t.Fatal(err)
	}
	ch, _ := s.Events(ctx, s.Log().Last())
	if err := s.Send(ctx, "tool Bash"); err != nil {
		t.Fatal(err)
	}
	until(t, ch, host.EventApproval)
	if err := s.Interrupt(ctx); err != nil {
		t.Fatal(err)
	}
	evs := until(t, ch, host.EventTurnEnd)
	if evs[0].Approval == nil || evs[0].Approval.Outcome != "cancelled" {
		t.Fatalf("after interrupt: %s %+v", kinds(evs), evs[0].Approval)
	}
	if !evs[len(evs)-1].Turn.IsError {
		t.Error("interrupted turn not an error")
	}
	s.Lock()
	n := len(s.Messages)
	s.Unlock()
	if n != 1 { // the Send while held wrote nothing
		t.Errorf("messages = %d", n)
	}
	if err := s.Close(); err != nil || s.Close() != nil {
		t.Fatal("close")
	}
	if err := s.Send(ctx, "x"); err == nil {
		t.Fatal("Send after Close")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if err := New("s3").Send(cctx, "x"); err == nil {
		t.Fatal("Send with a dead ctx")
	}
}
