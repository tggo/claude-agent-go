package graphweb

import (
	"math"
	"sort"
	"strconv"
	"time"
)

// An ETA here is read from history, never modelled. For a run that is inside
// node N (the k-th time it runs N) after x ms, every finished run of the same
// graph that also ran N a k-th time for longer than x says how much was left:
// its end minus (its start of N plus x). The median of those is the estimate.
// Loops and conditional edges need no rule of their own, because the past
// runs already took the path they took. A run that is slower than every
// finished run has no sample left, and then there is no estimate.
//
// The estimate is then scaled by a calibration (Backtest) and shown with an
// error band measured on the same history. Without enough history there is
// no number at all.

const (
	minETASamples  = 3    // past runs that must agree on a node for an estimate
	minBacktestRun = 5    // finished runs before the calibration is trusted
	minBacktestPts = 6    // backtest points (runs x 25/50/75%) before it is trusted
	minSlowSamples = 5    // past visits of a node before "slower than 9 in 10" means anything
	slowFloorMS    = 1000 // a node is never slow under this
	slowFactor     = 1.5  // and not under this many times its median
)

// A visit is one top-level node execution, in ms from the start of its run.
type visit struct {
	Node       string
	Start, End int64 // End is -1 while it runs
	Failed     bool
}

// RunTrace is a finished run reduced to what an ETA needs.
type RunTrace struct {
	Run     string
	TotalMS int64
	Visits  []visit
}

// runInfo is any run of the journal, finished or not.
type runInfo struct {
	Run, Graph string
	Start, End int64 // unix ms; End is 0 until graph_end
	Ok         bool  // ended with status ok
	Visits     []visit
	Waiting    bool // an interrupt or a breakpoint holds the run: only a person moves it
}

// runInfos folds the events of a journal into one runInfo per run, in order of start.
func runInfos(evs []Event) []runInfo {
	var out []runInfo
	idx := map[string]int{}
	open := map[string]map[string]int{} // run -> node#step -> index in Visits
	for _, ev := range evs {
		if ev.Run == "" || ev.TS.IsZero() {
			continue
		}
		ts := ev.TS.UnixMilli()
		i, ok := idx[ev.Run]
		if !ok {
			if ev.Type != TypeGraphStart {
				continue
			}
			out = append(out, runInfo{Run: ev.Run, Start: ts})
			i = len(out) - 1
			idx[ev.Run] = i
			open[ev.Run] = map[string]int{}
		}
		r := &out[i]
		switch ev.Type {
		case TypeGraphStart:
			if ev.Topology != nil && r.Graph == "" {
				r.Graph = ev.Topology.Name
			}
		case TypeNodeStart:
			if ev.Parent != "" {
				continue
			}
			k := ev.Node + "#" + strconv.Itoa(ev.Step)
			if vi, ok := open[ev.Run][k]; ok && !r.Visits[vi].Failed {
				r.Visits[vi].End = -1 // continued after a pause: the same visit
				r.Waiting = false
				continue
			}
			r.Visits = append(r.Visits, visit{Node: ev.Node, Start: ts, End: -1})
			open[ev.Run][k] = len(r.Visits) - 1
			r.Waiting = false
		case TypeNodeEnd:
			if ev.Parent != "" {
				continue
			}
			if vi, ok := open[ev.Run][ev.Node+"#"+strconv.Itoa(ev.Step)]; ok {
				r.Visits[vi].End, r.Visits[vi].Failed = ts, ev.Err != ""
			}
		case TypeInterrupt, TypeBreakpointHit:
			r.Waiting = true
		case TypeResume:
			r.Waiting = false
		case TypeGraphEnd:
			r.End, r.Ok, r.Waiting = ts, ev.Status == "ok", false
		}
	}
	return out
}

// traceOf is the history entry of a run that finished ok. A node that never
// ended inside a finished run (a crash is no history) is closed at the run's end.
func traceOf(r runInfo) (RunTrace, bool) {
	if !r.Ok || r.End <= r.Start {
		return RunTrace{}, false
	}
	t := RunTrace{Run: r.Run, TotalMS: r.End - r.Start}
	for _, v := range r.Visits {
		v.Start -= r.Start
		if v.End < 0 {
			v.End = t.TotalMS
		} else {
			v.End -= r.Start
		}
		t.Visits = append(t.Visits, v)
	}
	return t, len(t.Visits) > 0
}

// curState says where a run is: inside Node (its Idx-th execution, InMS in)
// or, when InMS is -1, between nodes right after Node ended.
type curState struct {
	Node  string
	Idx   int
	InMS  int64
	GapMS int64 // between nodes: how long ago Node ended
	AtMS  int64 // ms since the run's start when the state was taken
	Valid bool
}

func stateOfOpenRun(r runInfo, now int64) curState {
	if len(r.Visits) == 0 || r.End != 0 || r.Waiting {
		return curState{}
	}
	last := r.Visits[len(r.Visits)-1]
	idx := 0
	for _, v := range r.Visits[:len(r.Visits)-1] {
		if v.Node == last.Node {
			idx++
		}
	}
	st := curState{Node: last.Node, Idx: idx, AtMS: now - r.Start, Valid: true}
	if last.End < 0 {
		st.InMS = max(now-last.Start, 0)
	} else {
		st.InMS, st.GapMS = -1, max(now-r.Start-(last.End-r.Start), 0)
	}
	return st
}

// stateAt is the state of a finished trace at t ms: the visit holding t, or the last one that ended before it.
func stateAt(h RunTrace, t int64) curState {
	best := -1
	for i, v := range h.Visits {
		if v.Start > t {
			continue
		}
		if t < v.End { // inside this visit
			best = i
			break
		}
		if best < 0 || v.End >= h.Visits[best].End { // ended before t: keep the one that ended last
			best = i
		}
	}
	if best < 0 {
		return curState{}
	}
	v := h.Visits[best]
	idx := 0
	for _, w := range h.Visits[:best] {
		if w.Node == v.Node {
			idx++
		}
	}
	st := curState{Node: v.Node, Idx: idx, AtMS: t, Valid: true}
	if t < v.End {
		st.InMS = t - v.Start
	} else {
		st.InMS, st.GapMS = -1, t-v.End
	}
	return st
}

// remainingSamples: for every past run, how much was left from the same point.
func remainingSamples(hist []RunTrace, st curState) []int64 {
	var out []int64
	for _, h := range hist {
		n := 0
		for _, v := range h.Visits {
			if v.Node != st.Node {
				continue
			}
			if n++; n-1 != st.Idx {
				continue
			}
			var rem int64
			if st.InMS >= 0 {
				if v.End-v.Start <= st.InMS {
					break // this run left the node sooner: no information about being slower than that
				}
				rem = h.TotalMS - (v.Start + st.InMS)
			} else {
				rem = h.TotalMS - v.End - st.GapMS // the gap already spent is not left any more
				if rem < 0 {
					break // this run was over by then
				}
			}
			if rem >= 0 {
				out = append(out, rem)
			}
			break
		}
	}
	return out
}

func median(xs []int64) int64 {
	if len(xs) == 0 {
		return 0
	}
	s := append([]int64(nil), xs...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	if len(s)%2 == 1 {
		return s[len(s)/2]
	}
	return (s[len(s)/2-1] + s[len(s)/2]) / 2
}

func medianF(xs []float64) float64 {
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	if len(s)%2 == 1 {
		return s[len(s)/2]
	}
	return (s[len(s)/2-1] + s[len(s)/2]) / 2
}

// quantile is the nearest-rank q-quantile (q in 0..1) of xs.
func quantile(xs []float64, q float64) float64 {
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	i := int(math.Ceil(q*float64(len(s)))) - 1
	return s[min(max(i, 0), len(s)-1)]
}

// verdict is what the history can say about a state.
type verdict int

const (
	vNone   verdict = iota // too little history agrees: say nothing
	vETA                   // enough past runs agree: a number
	vLonger                // the run is past what history covers: "taking longer than usual"
)

// judge decides whether history supports a number for state st. It says
// "longer" when the run has been inside its node longer than the p90 of that
// node's past visits, or when no past run is left to compare with; it says
// nothing when fewer than half the history (and fewer than 3 runs) agree.
// est is the median of what was left, uncalibrated; all is true when the
// run is slower than every past visit of the node.
func judge(hist []RunTrace, st curState) (v verdict, est int64, n int, all bool) {
	var durs []float64
	for _, h := range hist {
		k := 0
		for _, vi := range h.Visits {
			if vi.Node == st.Node {
				if k == st.Idx {
					durs = append(durs, float64(vi.End-vi.Start))
					break
				}
				k++
			}
		}
	}
	s := remainingSamples(hist, st)
	known := len(durs) >= minETASamples
	if known && st.InMS >= 0 {
		all = float64(st.InMS) >= quantile(durs, 1)
		if float64(st.InMS) > quantile(durs, .9) {
			return vLonger, 0, len(s), all
		}
	}
	if len(s) == 0 && known {
		return vLonger, 0, 0, st.InMS >= 0 && all
	}
	if len(s) < minETASamples || len(s)*2 < len(hist) {
		return vNone, 0, len(s), false
	}
	return vETA, median(s), len(s), false
}

// Calibration is what a backtest says about the estimator on one graph's history.
type Calibration struct {
	OK       bool    `json:"ok"`       // false: not enough history, show no ETA
	Runs     int     `json:"runs"`     // finished runs in the history
	Attempts int     `json:"attempts"` // points tried: every run at 25, 50 and 75%
	Points   int     `json:"points"`   // attempts that had an estimate
	Coverage float64 `json:"coverage"` // Points / Attempts: how often the estimator has a number at all
	Coef     float64 `json:"coef"`     // median of actual / estimated remaining; multiply an estimate by it
	BandRel  float64 `json:"band_rel"` // p90 of |calibrated estimate - actual| / calibrated estimate
	BandMS   int64   `json:"band_ms"`  // p90 of that error in ms, for reporting
}

// Backtest replays every finished run in hist at 25, 50 and 75% of its length,
// as if it were running now, and estimates the rest from the other runs only
// (the run never sees its own data). A point where the estimator would say
// nothing, or "taking longer than usual", counts as an attempt without an
// estimate: it lowers Coverage and is never dropped from sight. The
// coefficient is the median of actual/estimated over the points that had a
// number; the band is the p90 error of those calibrated estimates, so it
// describes the cases where an ETA is shown, and Coverage says how many
// those are.
func Backtest(hist []RunTrace) Calibration {
	cal := Calibration{Runs: len(hist)}
	type pt struct{ est, actual float64 }
	var pts []pt
	for i, h := range hist {
		rest := make([]RunTrace, 0, len(hist)-1)
		rest = append(rest, hist[:i]...)
		rest = append(rest, hist[i+1:]...)
		for _, f := range []float64{.25, .5, .75} {
			t := int64(f * float64(h.TotalMS))
			st := stateAt(h, t)
			if !st.Valid {
				continue
			}
			cal.Attempts++
			v, est, _, _ := judge(rest, st)
			if v != vETA || est <= 0 {
				continue
			}
			pts = append(pts, pt{float64(est), float64(h.TotalMS - t)})
		}
	}
	cal.Points = len(pts)
	if cal.Attempts > 0 {
		cal.Coverage = float64(cal.Points) / float64(cal.Attempts)
	}
	if len(hist) < minBacktestRun || len(pts) < minBacktestPts {
		return cal
	}
	ratios := make([]float64, len(pts))
	for i, p := range pts {
		ratios[i] = p.actual / p.est
	}
	cal.Coef = medianF(ratios)
	rel, abs := make([]float64, len(pts)), make([]float64, len(pts))
	for i, p := range pts {
		c := p.est * cal.Coef
		abs[i] = math.Abs(c - p.actual)
		rel[i] = abs[i] / c
	}
	cal.BandRel, cal.BandMS = quantile(rel, .9), int64(quantile(abs, .9))
	cal.OK = true
	return cal
}

// ETA states of a running run.
const (
	ETANumber = "eta"    // RemainingMS and BandMS are set
	ETALonger = "longer" // the run is past what history covers
)

// ETAResult is the estimate for one running run.
type ETAResult struct {
	State         string  `json:"state"`
	RemainingMS   int64   `json:"remaining_ms,omitempty"` // calibrated
	BandMS        int64   `json:"band_ms,omitempty"`      // plus or minus, p90 from the backtest
	Samples       int     `json:"samples,omitempty"`      // past runs the estimate rests on
	Coef          float64 `json:"coef,omitempty"`
	SlowerThanAll bool    `json:"slower_than_all,omitempty"` // state longer: slower than every past visit of this node
}

// estimate gives the ETA of a run in state st, or false when there is nothing honest to say.
func estimate(hist []RunTrace, cal Calibration, st curState) (ETAResult, bool) {
	if !cal.OK || !st.Valid {
		return ETAResult{}, false
	}
	v, est, n, all := judge(hist, st)
	switch v {
	case vETA:
		rem := float64(est) * cal.Coef
		return ETAResult{State: ETANumber, RemainingMS: int64(rem), BandMS: int64(rem * cal.BandRel), Samples: n, Coef: cal.Coef}, true
	case vLonger:
		return ETAResult{State: ETALonger, Samples: n, SlowerThanAll: all}, true
	}
	return ETAResult{}, false
}

// SlowNode is a node of a running run that is slower than at least 90% of its past visits.
type SlowNode struct {
	Node string  `json:"node"`
	MS   int64   `json:"ms"`
	Pct  float64 `json:"pct"` // share of past visits it is slower than, 0..1
}

// slowNodes compares the latest visit of each node of r (running ones up to now) with its past visits.
func slowNodes(hist []RunTrace, r runInfo, now int64) []SlowNode {
	past := map[string][]int64{}
	for _, h := range hist {
		for _, v := range h.Visits {
			past[v.Node] = append(past[v.Node], v.End-v.Start)
		}
	}
	latest := map[string]int64{}
	var order []string
	for _, v := range r.Visits {
		d := v.End - v.Start
		if v.End < 0 {
			d = now - v.Start
		}
		if _, ok := latest[v.Node]; !ok {
			order = append(order, v.Node)
		}
		latest[v.Node] = d
	}
	var out []SlowNode
	for _, n := range order {
		p := past[n]
		if len(p) < minSlowSamples {
			continue
		}
		slower := 0
		for _, d := range p {
			if d < latest[n] {
				slower++
			}
		}
		// slower than 9 in 10 is not enough on its own: a node that always takes 600ms is not slow at 602ms
		if f := float64(slower) / float64(len(p)); f >= .9 && latest[n] >= slowFloorMS && float64(latest[n]) >= slowFactor*float64(median(p)) {
			out = append(out, SlowNode{Node: n, MS: latest[n], Pct: f})
		}
	}
	return out
}

// ---- live score ----

// etaShot is one ETA that was shown: later checked against when the run ended.
type etaShot struct {
	run       string
	at        time.Time
	predicted time.Time // when the run was expected to end
	scored    bool
	errMS     int64 // actual end - predicted end
}

// ETAScore is how far off the ETAs shown in the last 24 hours were.
type ETAScore struct {
	OK     bool  `json:"ok"` // false: fewer than 5 checked, show nothing
	N      int   `json:"n"`
	BandMS int64 `json:"band_ms"` // p90 |actual end - predicted end|
}

const (
	shotEvery = 30 * time.Second
	scoreWin  = 24 * time.Hour
	minScored = 5
)

// scoreShots records the ETAs now shown (at most one per run per 30s), checks
// earlier ones against runs that have ended, and returns the 24h score.
// Runs that ended in anything but ok are dropped: their ETA was not wrong, the run did not finish.
func scoreShots(shots []etaShot, infos []runInfo, shown map[string]ETAResult, now time.Time) ([]etaShot, ETAScore) {
	last := map[string]time.Time{}
	for _, s := range shots {
		if s.at.After(last[s.run]) {
			last[s.run] = s.at
		}
	}
	for run, e := range shown {
		if now.Sub(last[run]) >= shotEvery {
			shots = append(shots, etaShot{run: run, at: now, predicted: now.Add(time.Duration(e.RemainingMS) * time.Millisecond)})
		}
	}
	byRun := map[string]runInfo{}
	for _, r := range infos {
		byRun[r.Run] = r
	}
	kept := shots[:0]
	var errs []float64
	for _, s := range shots {
		if now.Sub(s.at) > scoreWin {
			continue
		}
		if r, ok := byRun[s.run]; ok && r.End != 0 && !s.scored {
			if !r.Ok {
				continue
			}
			s.scored, s.errMS = true, time.UnixMilli(r.End).Sub(s.predicted).Milliseconds()
		}
		kept = append(kept, s)
		if s.scored {
			errs = append(errs, math.Abs(float64(s.errMS)))
		}
	}
	sc := ETAScore{N: len(errs)}
	if len(errs) >= minScored {
		sc.OK, sc.BandMS = true, int64(quantile(errs, .9))
	}
	return kept, sc
}

// ---- the report behind GET /api/eta ----

type etaRun struct {
	ETAResult
	Slow []SlowNode `json:"slow,omitempty"`
}

type etaReport struct {
	Graphs map[string]Calibration `json:"graphs"`
	Runs   map[string]etaRun      `json:"runs"` // open runs that have an estimate, or slow nodes
	Score  ETAScore               `json:"score"`
}

// buildETA computes the report for the open runs among infos. cals caches a
// graph's calibration by its number of finished runs.
func buildETA(infos []runInfo, cals map[string]etaCache, now time.Time) (etaReport, map[string]ETAResult) {
	hist := map[string][]RunTrace{}
	for _, r := range infos {
		if t, ok := traceOf(r); ok {
			hist[r.Graph] = append(hist[r.Graph], t)
		}
	}
	rep := etaReport{Graphs: map[string]Calibration{}, Runs: map[string]etaRun{}}
	shown := map[string]ETAResult{}
	for g, h := range hist {
		c, ok := cals[g]
		if !ok || c.n != len(h) {
			c = etaCache{n: len(h), cal: Backtest(h)}
			cals[g] = c
		}
		rep.Graphs[g] = c.cal
	}
	ms := now.UnixMilli()
	for _, r := range infos {
		if r.End != 0 {
			continue
		}
		var er etaRun
		if e, ok := estimate(hist[r.Graph], rep.Graphs[r.Graph], stateOfOpenRun(r, ms)); ok {
			er.ETAResult = e
			if e.State == ETANumber { // only a number can be checked against the end
				shown[r.Run] = e
			}
		}
		er.Slow = slowNodes(hist[r.Graph], r, ms)
		if er.State != "" || len(er.Slow) > 0 {
			rep.Runs[r.Run] = er
		}
	}
	return rep, shown
}

type etaCache struct {
	n   int
	cal Calibration
}
