package graphweb

import (
	"sort"
	"strconv"
	"strings"
	"time"
)

// TimeSplit says where the wall-clock time of a run went. Every millisecond
// between the run's start and its end (or its last event, while it is open)
// is counted in exactly one part, so the parts always add up to TotalMS:
//
//	working  a node ran and made progress (parallel nodes count once)
//	waiting  an interrupt was open: the run waited for a person's answer
//	retries  attempts that failed and were run again, and the gaps before the next try
//	failed   the last attempt of a node that failed and was not retried
//	paused   a breakpoint or a paused node held the run until it was continued
//	other    the rest: the engine between nodes, edges, startup
//
// When two parts overlap (a node waits for an answer while it is "running")
// the one higher in this list wins: waiting, paused, failed, retries, working
// (an interrupt is a person's wait even when its node ended as paused).
// TotalMS is measured from event timestamps, so it can differ by a few
// milliseconds from RunSummary.DurationMS, which the engine measured itself.
type TimeSplit struct {
	TotalMS   int64 `json:"total_ms"`
	WorkingMS int64 `json:"working_ms"`
	WaitingMS int64 `json:"waiting_ms"`
	RetriesMS int64 `json:"retries_ms"`
	FailedMS  int64 `json:"failed_ms"`
	PausedMS  int64 `json:"paused_ms"`
	OtherMS   int64 `json:"other_ms"`
}

// PartsMS is the sum of the parts; it equals TotalMS for a split made by this package.
func (t TimeSplit) PartsMS() int64 {
	return t.WorkingMS + t.WaitingMS + t.RetriesMS + t.FailedMS + t.PausedMS + t.OtherMS
}

// Add returns t plus o, part by part.
func (t TimeSplit) Add(o TimeSplit) TimeSplit {
	return TimeSplit{
		TotalMS:   t.TotalMS + o.TotalMS,
		WorkingMS: t.WorkingMS + o.WorkingMS,
		WaitingMS: t.WaitingMS + o.WaitingMS,
		RetriesMS: t.RetriesMS + o.RetriesMS,
		FailedMS:  t.FailedMS + o.FailedMS,
		PausedMS:  t.PausedMS + o.PausedMS,
		OtherMS:   t.OtherMS + o.OtherMS,
	}
}

// Time classes, lowest priority first: a later class wins where intervals overlap.
const (
	clsOther = iota
	clsWorking
	clsRetries
	clsFailed
	clsPaused
	clsWaiting
	nClasses
)

type span struct {
	from, to int64 // unix ms
	cls      int
}

// splitRun splits the time of one run. evs are the events of that run in
// journal order. A run with no graph_start has no start, so no split. A run
// that has not ended is measured up to now when now is set (a live server: a
// person's open question keeps counting while nothing else happens), else up
// to its last event.
func splitRun(evs []Event, now time.Time) TimeSplit {
	var t0, t1 int64
	var spans []span
	started, ended := false, false
	// open node attempts, failed attempts that may be retried, nodes held by a pause, open interrupts
	open := map[string]int64{}
	failedAt := map[string]int{} // key -> index in spans of the failed attempt
	pausedFrom := map[string]int64{}
	waitFrom := map[string]int64{}
	key := func(ev Event) string { return ev.Node + "#" + strconv.Itoa(ev.Step) + "#" + ev.Parent }
	for _, ev := range evs {
		if ev.TS.IsZero() {
			continue
		}
		ts := ev.TS.UnixMilli()
		if ev.Type == TypeGraphStart && !started {
			started, t0 = true, ts
		}
		if !started {
			continue
		}
		t1 = max(t1, ts)
		ended = ended || ev.Type == TypeGraphEnd
		k := key(ev)
		switch ev.Type {
		case TypeNodeStart:
			if i, ok := failedAt[k]; ok { // the failed attempt was retried: it and the gap are retry time
				spans[i].cls = clsRetries
				spans = append(spans, span{spans[i].to, ts, clsRetries})
				delete(failedAt, k)
			}
			if from, ok := pausedFrom[k]; ok {
				spans = append(spans, span{from, ts, clsPaused})
				delete(pausedFrom, k)
			}
			open[k] = ts
		case TypeNodeEnd:
			from, ok := open[k]
			if !ok {
				from = ts // an end without a start: nothing to count
			}
			delete(open, k)
			switch {
			case ev.Err != "":
				failedAt[k] = len(spans)
				spans = append(spans, span{from, ts, clsFailed})
			case ev.Paused:
				spans = append(spans, span{from, ts, clsWorking})
				pausedFrom[k] = ts
			default:
				spans = append(spans, span{from, ts, clsWorking})
			}
		case TypeBreakpointHit:
			if _, ok := pausedFrom[k]; !ok {
				pausedFrom[k] = ts
			}
		case TypeInterrupt:
			waitFrom[ev.Node] = ts
		case TypeResume:
			if from, ok := waitFrom[ev.Node]; ok {
				spans = append(spans, span{from, ts, clsWaiting})
				delete(waitFrom, ev.Node)
			}
		}
	}
	if !started {
		return TimeSplit{}
	}
	if !ended && !now.IsZero() {
		t1 = max(t1, now.UnixMilli())
	}
	// whatever is still open at the end of the run is open until t1
	for _, from := range pausedFrom {
		spans = append(spans, span{from, t1, clsPaused})
	}
	for _, from := range waitFrom {
		spans = append(spans, span{from, t1, clsWaiting})
	}
	for _, from := range open {
		spans = append(spans, span{from, t1, clsWorking})
	}
	return sweep(spans, t0, t1)
}

// sweep gives every millisecond of [t0,t1] to the highest class that covers
// it, or to "other". Cutting the timeline at every span boundary makes the sum
// of the parts equal t1-t0 by construction.
func sweep(spans []span, t0, t1 int64) TimeSplit {
	cuts := []int64{t0, t1}
	for i := range spans {
		spans[i].from = min(max(spans[i].from, t0), t1)
		spans[i].to = min(max(spans[i].to, t0), t1)
		cuts = append(cuts, spans[i].from, spans[i].to)
	}
	sort.Slice(cuts, func(i, j int) bool { return cuts[i] < cuts[j] })
	var by [nClasses]int64
	for i := 1; i < len(cuts); i++ {
		a, b := cuts[i-1], cuts[i]
		if a == b {
			continue
		}
		cls := clsOther
		for _, sp := range spans {
			if sp.from <= a && sp.to >= b && sp.cls > cls {
				cls = sp.cls
			}
		}
		by[cls] += b - a
	}
	return TimeSplit{TotalMS: t1 - t0, WorkingMS: by[clsWorking], WaitingMS: by[clsWaiting], RetriesMS: by[clsRetries],
		FailedMS: by[clsFailed], PausedMS: by[clsPaused], OtherMS: by[clsOther]}
}

// splitReport is the answer of GET /api/split.
type splitReport struct {
	Period string               `json:"period"`
	Runs   int                  `json:"runs"`  // runs counted in Total
	Total  TimeSplit            `json:"total"` // the sum over the counted runs
	ByRun  map[string]TimeSplit `json:"by_run"`
}

// parsePeriod reads "all" (or empty), a Go duration ("90m", "24h") or days ("7d").
func parsePeriod(p string) (time.Duration, bool) {
	p = strings.TrimSpace(p)
	if p == "" || p == "all" {
		return 0, true
	}
	if n, ok := strings.CutSuffix(p, "d"); ok {
		days, err := strconv.Atoi(n)
		return time.Duration(days) * 24 * time.Hour, err == nil && days > 0
	}
	d, err := time.ParseDuration(p)
	return d, err == nil && d > 0
}

// splitReportOf splits every run of evs; Total counts the runs that started
// within period before ref (all of them when period is 0). now is zero for
// a replay: no run is still going.
func splitReportOf(evs []Event, period time.Duration, ref, now time.Time) splitReport {
	byRun := map[string][]Event{}
	var order []string
	for _, ev := range evs {
		if ev.Run == "" {
			continue
		}
		if _, ok := byRun[ev.Run]; !ok {
			order = append(order, ev.Run)
		}
		byRun[ev.Run] = append(byRun[ev.Run], ev)
	}
	rep := splitReport{ByRun: map[string]TimeSplit{}}
	for _, run := range order {
		sp := splitRun(byRun[run], now)
		rep.ByRun[run] = sp
		if period > 0 {
			var start time.Time
			for _, ev := range byRun[run] {
				if ev.Type == TypeGraphStart {
					start = ev.TS
					break
				}
			}
			if start.IsZero() || start.Before(ref.Add(-period)) {
				continue
			}
		}
		rep.Runs++
		rep.Total = rep.Total.Add(sp)
	}
	return rep
}
