package host

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// ErrGap: the events after the asked seq are no longer in the log. The UI
// should reload the conversation (history from the transcript) and follow
// from EventLog.Last.
var ErrGap = errors.New("host: events are gone from the log")

// GapError says which events are gone. errors.Is(err, ErrGap) is true.
type GapError struct {
	After  int64 // the seq asked for
	Oldest int64 // the oldest seq still in the log
}

func (e *GapError) Error() string {
	return fmt.Sprintf("host: events after seq %d are gone, the log starts at %d", e.After, e.Oldest)
}

func (e *GapError) Is(target error) bool { return target == ErrGap }

// ErrLogClosed is returned by Follow on a closed log.
var ErrLogClosed = errors.New("host: event log is closed")

// EventLog numbers a session's events and keeps the newest of them, bounded
// by count and by size, so a UI that reconnects can catch up from the last
// seq it saw. Safe for concurrent use.
type EventLog struct {
	maxCount int
	maxBytes int

	mu     sync.Mutex
	cond   *sync.Cond // broadcast on Append and Close
	events []Event    // oldest first
	sizes  []int
	bytes  int
	next   int64 // seq of the next event
	closed bool
}

// NewEventLog keeps at most maxCount events and about maxBytes of them
// (the newest event is always kept). Zero means a default: 10000 events,
// 8 MiB.
func NewEventLog(maxCount, maxBytes int) *EventLog {
	if maxCount <= 0 {
		maxCount = 10000
	}
	if maxBytes <= 0 {
		maxBytes = 8 << 20
	}
	l := &EventLog{maxCount: maxCount, maxBytes: maxBytes, next: 1}
	l.cond = sync.NewCond(&l.mu)
	return l
}

// ResumeAt makes the next event get seq next. A host that reloads a session
// after its own restart calls it before the first Append, so seqs a UI saw
// before are not reused. It does nothing once events were appended.
func (l *EventLog) ResumeAt(next int64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.events) == 0 && next > l.next {
		l.next = next
	}
}

// Append numbers e, stores it and wakes the followers. It returns e with Seq
// (and Time, if it was zero) set. Appending to a closed log drops e.
func (l *EventLog) Append(e Event) Event {
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return e
	}
	e.Seq = l.next
	l.next++
	n := e.size()
	l.events = append(l.events, e)
	l.sizes = append(l.sizes, n)
	l.bytes += n
	drop := 0
	for len(l.events)-drop > 1 && (len(l.events)-drop > l.maxCount || l.bytes > l.maxBytes) {
		l.bytes -= l.sizes[drop]
		drop++
	}
	if drop > 0 {
		l.events = append([]Event(nil), l.events[drop:]...)
		l.sizes = append([]int(nil), l.sizes[drop:]...)
	}
	l.cond.Broadcast()
	return e
}

// Last is the seq of the newest event, 0 when there is none yet.
func (l *EventLog) Last() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.next - 1
}

// Since returns the events with Seq > after, oldest first. after = 0 asks
// for everything since the start; a *GapError means some of those events
// were dropped.
func (l *EventLog) Since(after int64) ([]Event, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sinceLocked(after)
}

func (l *EventLog) sinceLocked(after int64) ([]Event, error) {
	if after >= l.next-1 {
		return nil, nil
	}
	oldest := l.next - int64(len(l.events))
	if after+1 < oldest {
		return nil, &GapError{After: after, Oldest: oldest}
	}
	i := int(after + 1 - oldest)
	return append([]Event(nil), l.events[i:]...), nil
}

// Follow replays the events after seq after, then streams new ones as they
// are appended. The channel closes when ctx ends, the log closes, or the
// reader fell so far behind that the next event is gone: then call Follow
// again with the last seq read, which returns the *GapError. A gap at the
// start is returned at once.
func (l *EventLog) Follow(ctx context.Context, after int64) (<-chan Event, error) {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil, ErrLogClosed
	}
	if _, err := l.sinceLocked(after); err != nil {
		l.mu.Unlock()
		return nil, err
	}
	l.mu.Unlock()

	ch := make(chan Event)
	stop := context.AfterFunc(ctx, func() {
		l.mu.Lock()
		l.cond.Broadcast()
		l.mu.Unlock()
	})
	go func() {
		defer close(ch)
		defer stop()
		cursor := after
		for {
			l.mu.Lock()
			for cursor >= l.next-1 && !l.closed && ctx.Err() == nil {
				l.cond.Wait()
			}
			batch, err := l.sinceLocked(cursor)
			closed := l.closed
			l.mu.Unlock()
			if err != nil || ctx.Err() != nil {
				return
			}
			for _, e := range batch {
				select {
				case ch <- e:
					cursor = e.Seq
				case <-ctx.Done():
					return
				}
			}
			if closed && len(batch) == 0 {
				return
			}
		}
	}()
	return ch, nil
}

// Close ends every Follow (after it has sent what is already in the log) and
// makes later Appends no-ops.
func (l *EventLog) Close() {
	l.mu.Lock()
	l.closed = true
	l.cond.Broadcast()
	l.mu.Unlock()
}
