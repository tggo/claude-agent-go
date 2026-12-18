package host

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestApprovals(t *testing.T) {
	var p Approvals
	if err := p.Answer("x", Decision{}); !errors.Is(err, ErrUnknownApproval) {
		t.Fatal(err)
	}
	got := make(chan Decision, 2)
	for _, id := range []string{"a", "b"} {
		opened := make(chan struct{})
		go func() {
			d, err := p.Wait(context.Background(), Approval{ID: id}, func() { close(opened) })
			if err != nil {
				t.Error(err)
			}
			got <- d
		}()
		<-opened
	}
	if l := p.List(); len(l) != 2 || l[0].ID != "a" || l[1].ID != "b" {
		t.Fatalf("list = %+v", l)
	}
	if err := p.Answer("b", Decision{Allow: true, Message: "b"}); err != nil {
		t.Fatal(err)
	}
	if d := <-got; d.Message != "b" || !d.Allow {
		t.Fatal(d)
	}
	if l := p.List(); len(l) != 1 || l[0].ID != "a" {
		t.Fatalf("list = %+v", l)
	}

	// ctx end: an error (to be treated as a deny), and the entry is gone.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := p.Wait(ctx, Approval{ID: "c"}, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if err := p.Answer("c", Decision{}); !errors.Is(err, ErrUnknownApproval) {
		t.Fatal("timed-out approval still pending")
	}
	_ = p.Answer("a", Decision{})
	<-got
}
