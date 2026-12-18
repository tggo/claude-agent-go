package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func recv(t *testing.T, ch <-chan Event) Event {
	t.Helper()
	select {
	case e, ok := <-ch:
		if !ok {
			t.Fatal("channel closed")
		}
		return e
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
	}
	return Event{}
}

func closed(t *testing.T, ch <-chan Event) {
	t.Helper()
	select {
	case e, ok := <-ch:
		if ok {
			t.Fatalf("got %+v, want a closed channel", e)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("channel not closed")
	}
}

// TestEventLog_ReplayFromSeq (scenario S2): a UI that saw seq 25 of 40 gets
// 26..40 replayed in order, then live events; a seq older than the log is a
// gap.
func TestEventLog_ReplayFromSeq(t *testing.T) {
	l := NewEventLog(30, 0)
	for i := 1; i <= 40; i++ {
		if e := l.Append(Event{Kind: EventText, Text: fmt.Sprint("m", i)}); e.Seq != int64(i) {
			t.Fatalf("seq %d for event %d", e.Seq, i)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := l.Follow(ctx, 25)
	if err != nil {
		t.Fatal(err)
	}
	for want := int64(26); want <= 40; want++ {
		if e := recv(t, ch); e.Seq != want || e.Text != fmt.Sprint("m", want) {
			t.Fatalf("replay: got %d %q, want %d", e.Seq, e.Text, want)
		}
	}
	l.Append(Event{Kind: EventText, Text: "live"})
	if e := recv(t, ch); e.Seq != 41 || e.Text != "live" {
		t.Fatalf("live: %+v", e)
	}

	// The log keeps 30 events: 12..41. Seq 10 asks for 11, which is gone.
	_, err = l.Follow(ctx, 10)
	var gap *GapError
	if !errors.Is(err, ErrGap) || !errors.As(err, &gap) || gap.After != 10 || gap.Oldest != 12 {
		t.Fatalf("Follow(10) = %v", err)
	}
	if _, err := l.Since(10); !errors.Is(err, ErrGap) {
		t.Fatalf("Since(10) = %v", err)
	}
	if evs, err := l.Since(11); err != nil || len(evs) != 30 || evs[0].Seq != 12 {
		t.Fatalf("Since(11) = %d events, %v", len(evs), err)
	}
	if !strings.Contains(gap.Error(), "after seq 10") {
		t.Error(gap.Error())
	}
	t.Logf("replayed 26..40, live 41, gap from 10: %v", err)
}

func TestEventLogBoundBySize(t *testing.T) {
	l := NewEventLog(0, 1000)
	big := strings.Repeat("x", 300)
	for range 10 {
		l.Append(Event{Kind: EventText, Text: big})
	}
	evs, err := l.Since(l.Last() - 1)
	if err != nil || len(evs) != 1 {
		t.Fatal(evs, err)
	}
	if _, err := l.Since(0); !errors.Is(err, ErrGap) {
		t.Fatalf("Since(0) after trimming = %v", err)
	}
	if l.bytes > 1000 {
		t.Errorf("bytes = %d", l.bytes)
	}
	// One event bigger than the bound is still kept.
	l.Append(Event{Kind: EventText, Text: strings.Repeat("y", 5000)})
	if evs, _ := l.Since(l.Last() - 1); len(evs) != 1 || len(evs[0].Text) != 5000 {
		t.Fatal("newest event dropped")
	}
	if ev := (&Event{Tool: &ToolCall{Output: big}, Approval: &Approval{Message: big}, Turn: &TurnResult{Text: big}}); ev.size() < 900 {
		t.Errorf("size = %d", ev.size())
	}
}

func TestEventLogFollowEnds(t *testing.T) {
	l := NewEventLog(3, 0)
	l.Append(Event{Kind: EventText})

	// ctx cancel closes the channel.
	ctx, cancel := context.WithCancel(context.Background())
	ch, err := l.Follow(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	closed(t, ch)

	// A reader that falls behind the log gets a closed channel, then a gap.
	ch, err = l.Follow(context.Background(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if e := recv(t, ch); e.Seq != 1 {
		t.Fatal(e)
	}
	for range 10 { // the reader does not read: seq 2.. drop out
		l.Append(Event{Kind: EventText})
	}
	// It may still get the batch it copied before falling behind (in order,
	// no holes); then the channel ends, and following on from the last seq
	// it read is a gap.
	last := int64(1)
	for e := range ch {
		if e.Seq != last+1 {
			t.Fatalf("got %d after %d", e.Seq, last)
		}
		last = e.Seq
	}
	if _, err := l.Follow(context.Background(), last); !errors.Is(err, ErrGap) {
		t.Fatalf("Follow(%d) after falling behind = %v (log ends at %d)", last, err, l.Last())
	}

	// Close ends a follower after it got what is left, and later Follows fail.
	ch, err = l.Follow(context.Background(), l.Last()-1)
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
	if e := recv(t, ch); e.Seq != l.Last() {
		t.Fatal(e)
	}
	closed(t, ch)
	if _, err := l.Follow(context.Background(), 0); !errors.Is(err, ErrLogClosed) {
		t.Fatal(err)
	}
	if e := l.Append(Event{}); e.Seq != 0 {
		t.Fatal("append after close numbered an event")
	}
}

func TestEventLogResumeAt(t *testing.T) {
	l := NewEventLog(0, 0)
	l.ResumeAt(100)
	if e := l.Append(Event{}); e.Seq != 100 {
		t.Fatalf("seq %d", e.Seq)
	}
	l.ResumeAt(500) // too late: ignored
	if e := l.Append(Event{}); e.Seq != 101 {
		t.Fatalf("seq %d", e.Seq)
	}
	// A UI that saw seq 50 in the previous life gets a gap, not seqs reused.
	if _, err := l.Since(50); !errors.Is(err, ErrGap) {
		t.Fatal(err)
	}
	if evs, err := l.Since(101); err != nil || evs != nil {
		t.Fatal(evs, err)
	}
}

func TestEventLogConcurrent(t *testing.T) {
	l := NewEventLog(0, 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, err := l.Follow(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				l.Append(Event{Kind: EventText})
			}
		}()
	}
	for want := int64(1); want <= 800; want++ {
		if e := recv(t, ch); e.Seq != want {
			t.Fatalf("got %d, want %d", e.Seq, want)
		}
	}
	wg.Wait()
}

func TestEventJSONRoundTrip(t *testing.T) {
	e := Event{
		Seq: 7, Time: time.Date(2026, 12, 18, 1, 2, 3, 0, time.UTC), Kind: EventApproval,
		Text: "t", Steer: true, Resumed: true, Err: "e",
		Tool:     &ToolCall{ID: "t1", Name: "Bash", Input: json.RawMessage(`{"command":"ls"}`), Output: "o", IsError: true},
		Approval: &Approval{ID: "r1", Tool: "Bash", Input: json.RawMessage(`{}`), Outcome: "deny", Message: "no"},
		Turn:     &TurnResult{IsError: true, CostUSD: 0.5, Model: "m", Text: "x"},
		Raw:      json.RawMessage(`{"type":"x"}`),
	}
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	var back Event
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(e, back) {
		t.Fatalf("round trip:\n%+v\n%+v", e, back)
	}
}
