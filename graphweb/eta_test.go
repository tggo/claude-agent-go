package graphweb

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tggo/claude-agent-go/graph"
)

const sec = int64(1000)

// trace builds a finished run from node durations in seconds: A, B, C ... run back to back.
func trace(run string, names []string, durs []int64) RunTrace {
	t := RunTrace{Run: run}
	var at int64
	for i, n := range names {
		t.Visits = append(t.Visits, visit{Node: n, Start: at, End: at + durs[i]*sec})
		at += durs[i] * sec
	}
	t.TotalMS = at
	return t
}

// history: A takes 10s, B takes 20..34s, C takes 5s.
func spreadHistory(n int) []RunTrace {
	var h []RunTrace
	for i := 0; i < n; i++ {
		h = append(h, trace("r"+strconv.Itoa(i), []string{"A", "B", "C"}, []int64{10, int64(20 + 2*i), 5}))
	}
	return h
}

func TestEstimateIsTheMedianOfWhatWasLeftInPastRuns(t *testing.T) {
	h := spreadHistory(8) // B: 20,22,...,34
	// inside B for 21s: runs with B > 21s are 22..34 (7 of them); left = B+5-21 = 6,8,...,18, median 12
	st := curState{Node: "B", Idx: 0, InMS: 21 * sec, Valid: true}
	got := remainingSamples(h, st)
	assert.Len(t, got, 7)
	assert.EqualValues(t, 12*sec, median(got))

	// between nodes, right after A: the rest is B + C, median of 25..39 = 32s
	st = curState{Node: "A", Idx: 0, InMS: -1, Valid: true}
	assert.EqualValues(t, 32*sec, median(remainingSamples(h, st)))

	// slower than every past run: no sample, no estimate
	st = curState{Node: "B", Idx: 0, InMS: 40 * sec, Valid: true}
	assert.Empty(t, remainingSamples(h, st))
	e, ok := estimate(h, Backtest(h), st)
	require.True(t, ok)
	assert.Equal(t, ETALonger, e.State, "no number: the run is past everything history covers")
	assert.True(t, e.SlowerThanAll)
	assert.Zero(t, e.RemainingMS)
}

// A run past the p90 of its node has taken longer than usual even when a few
// slower past runs could still give a sample.
func TestJudgeSaysLongerPastTheP90AndNothingOnThinAgreement(t *testing.T) {
	h := spreadHistory(10) // B: 20..38
	v, _, n, all := judge(h, curState{Node: "B", InMS: 37 * sec, Valid: true})
	assert.Equal(t, vLonger, v)
	assert.Equal(t, 1, n, "one past run is still slower, but 37s is past the p90")
	assert.False(t, all)
	v, est, _, _ := judge(h, curState{Node: "B", InMS: 25 * sec, Valid: true})
	assert.Equal(t, vETA, v)
	assert.Positive(t, est)

	// the second pass of a loop exists in 3 of 8 runs: three agree, but fewer than half the history does
	once := trace("a", []string{"W", "R"}, []int64{10, 5})
	twice := trace("b", []string{"W", "R", "W", "R"}, []int64{10, 5, 10, 5})
	hist := []RunTrace{once, once, once, once, once, twice, twice, twice}
	v, _, n, _ = judge(hist, curState{Node: "W", Idx: 1, InMS: 2 * sec, Valid: true})
	assert.Equal(t, vNone, v)
	assert.Equal(t, 3, n)
}

// Between nodes the estimate ages: the time already spent since the node ended is not left any more.
func TestEstimateAgesBetweenNodes(t *testing.T) {
	h := spreadHistory(8) // after A: B+C = 25..39s left
	fresh := median(remainingSamples(h, curState{Node: "A", InMS: -1, GapMS: 0, Valid: true}))
	aged := median(remainingSamples(h, curState{Node: "A", InMS: -1, GapMS: 10 * sec, Valid: true}))
	assert.EqualValues(t, 10*sec, fresh-aged)
	// a gap longer than anything that was left in the past: no sample, and "longer" rather than a number
	v, _, _, _ := judge(h, curState{Node: "A", InMS: -1, GapMS: 100 * sec, Valid: true})
	assert.Equal(t, vLonger, v)
}

// A loop: the k-th run of a node is matched with the k-th run of that node in
// the past, so a second pass uses only the runs that had a second pass.
func TestEstimateFollowsLoopsFromHistory(t *testing.T) {
	once := trace("a", []string{"W", "R"}, []int64{10, 5})
	twice := trace("b", []string{"W", "R", "W", "R"}, []int64{10, 5, 10, 5})
	h := []RunTrace{once, once, once, twice, twice, twice}
	// first pass of W, 2s in: left is 13s (once) or 28s (twice), median 20.5s
	assert.EqualValues(t, 20500, median(remainingSamples(h, curState{Node: "W", Idx: 0, InMS: 2 * sec, Valid: true})))
	// the second pass of W exists only in the three runs that looped
	got := remainingSamples(h, curState{Node: "W", Idx: 1, InMS: 2 * sec, Valid: true})
	assert.Len(t, got, 3)
	assert.EqualValues(t, 13*sec, median(got)) // 8s left in W, then R's 5
}

func TestBacktestOfIdenticalRunsIsExact(t *testing.T) {
	var h []RunTrace
	for i := 0; i < 6; i++ {
		h = append(h, trace("r"+strconv.Itoa(i), []string{"A", "B", "C"}, []int64{10, 20, 10}))
	}
	cal := Backtest(h)
	require.True(t, cal.OK)
	assert.Equal(t, 6, cal.Runs)
	assert.Equal(t, 18, cal.Points)
	assert.Equal(t, 18, cal.Attempts)
	assert.InDelta(t, 1.0, cal.Coverage, 1e-9)
	assert.InDelta(t, 1.0, cal.Coef, 1e-9)
	assert.InDelta(t, 0.0, cal.BandRel, 1e-9)
	assert.EqualValues(t, 0, cal.BandMS)

	// and then the estimate is the plain remaining time with a band of zero
	e, ok := estimate(h, cal, curState{Node: "B", InMS: 5 * sec, Valid: true})
	require.True(t, ok)
	assert.EqualValues(t, 25*sec, e.RemainingMS)
	assert.EqualValues(t, 0, e.BandMS)
	assert.Equal(t, 6, e.Samples)
}

func TestBacktestOnSpreadHistoryGivesACoefficientAndABand(t *testing.T) {
	cal := Backtest(spreadHistory(10))
	require.True(t, cal.OK)
	assert.Equal(t, 30, cal.Attempts)
	assert.Equal(t, 28, cal.Points, "two points had no estimate and still count as attempts")
	assert.InDelta(t, 28.0/30, cal.Coverage, 1e-9)
	assert.Greater(t, cal.Coef, 0.5)
	assert.Less(t, cal.Coef, 1.5)
	assert.Positive(t, cal.BandRel)
	assert.Less(t, cal.BandRel, 1.0, "a p90 error over 100% would be no information")
	assert.Positive(t, cal.BandMS)
	// deterministic: the same history gives the same numbers
	assert.Equal(t, cal, Backtest(spreadHistory(10)))
}

// Calibration corrects a bias: here every run is slower in its second half than
// the first half suggests, so actual/estimated is above 1.
func TestBacktestCoefficientCorrectsABias(t *testing.T) {
	var h []RunTrace
	for i := 0; i < 8; i++ {
		// B always takes 30s but C grows with the run number, so leaving B early says "short"
		h = append(h, trace("r"+strconv.Itoa(i), []string{"A", "B", "C"}, []int64{10, 30, int64(10 + 4*i)}))
	}
	cal := Backtest(h)
	require.True(t, cal.OK)
	assert.NotEqual(t, 1.0, cal.Coef)
}

func TestNoHistoryNoNumber(t *testing.T) {
	cal := Backtest(spreadHistory(4)) // fewer than 5 finished runs
	assert.False(t, cal.OK)
	assert.Equal(t, 4, cal.Runs)
	_, ok := estimate(spreadHistory(4), cal, curState{Node: "B", InMS: 1, Valid: true})
	assert.False(t, ok)

	assert.False(t, Backtest(nil).OK)
	// an invalid state has no estimate either
	_, ok = estimate(spreadHistory(8), Backtest(spreadHistory(8)), curState{})
	assert.False(t, ok)
	// two runs that agree are still too few samples for one node
	h := spreadHistory(8)
	_, ok = estimate(h[:2], Calibration{OK: true, Coef: 1}, curState{Node: "B", InMS: 1, Valid: true})
	assert.False(t, ok)
}

func TestStateAt(t *testing.T) {
	h := trace("r", []string{"A", "B", "A"}, []int64{10, 20, 5}) // A 0-10, B 10-30, A 30-35
	st := stateAt(h, 15*sec)
	assert.Equal(t, curState{Node: "B", Idx: 0, InMS: 5 * sec, AtMS: 15 * sec, Valid: true}, st)
	st = stateAt(h, 32*sec)
	assert.Equal(t, "A", st.Node)
	assert.Equal(t, 1, st.Idx, "the second A")
	assert.EqualValues(t, 2*sec, st.InMS)
	// a gap between nodes: the state is "after the one that ended last"
	g := RunTrace{TotalMS: 100 * sec, Visits: []visit{{Node: "A", Start: 0, End: 10 * sec}, {Node: "B", Start: 50 * sec, End: 60 * sec}}}
	st = stateAt(g, 30*sec)
	assert.Equal(t, "A", st.Node)
	assert.EqualValues(t, -1, st.InMS)
	assert.False(t, stateAt(RunTrace{Visits: []visit{{Node: "A", Start: 5 * sec, End: 6 * sec}}}, 1*sec).Valid)
}

func TestSlowNodesNeedNineOfTenAndEnoughHistory(t *testing.T) {
	h := spreadHistory(10) // B: 20,22,...,38
	run := func(bSecs int64, ended bool) runInfo {
		end := int64(-1)
		if ended {
			end = 100*sec + bSecs*sec
		}
		return runInfo{Visits: []visit{{Node: "B", Start: 100 * sec, End: end}}}
	}
	now := 100*sec + 45*sec
	got := slowNodes(h, run(0, false), now) // running 45s: slower than all ten, and 1.5x the 29s median
	require.Len(t, got, 1)
	assert.Equal(t, "B", got[0].Node)
	assert.InDelta(t, 1.0, got[0].Pct, 1e-9)
	assert.Empty(t, slowNodes(h, run(0, false), 100*sec+37*sec), "37s beats 9 of 10 but is under 1.5x the median")
	assert.Empty(t, slowNodes(h, run(0, false), 100*sec+35*sec), "35s is slower than 8 of 10 only")
	assert.Len(t, slowNodes(h, run(50, true), now), 1, "a finished slow visit counts too")
	assert.Empty(t, slowNodes(spreadHistory(4), run(0, false), now), "four past runs are too few to call anything slow")

	// a stable node: 602ms against 600ms is not slow, nor is 400ms against 100ms (under the 1s floor)
	var stable, quick []RunTrace
	for i := 0; i < 10; i++ {
		stable = append(stable, RunTrace{Visits: []visit{{Node: "S", Start: 0, End: 600}}})
		quick = append(quick, RunTrace{Visits: []visit{{Node: "S", Start: 0, End: 100}}})
	}
	r := func(d int64) runInfo { return runInfo{Visits: []visit{{Node: "S", Start: 0, End: d}}} }
	assert.Empty(t, slowNodes(stable, r(602), 0))
	assert.Empty(t, slowNodes(quick, r(400), 0))
	assert.Len(t, slowNodes(quick, r(1500), 0), 1)
}

func TestScoreShots(t *testing.T) {
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	ms := func(d time.Duration) int64 { return now.Add(d).UnixMilli() }
	var shots []etaShot
	infos := []runInfo{{Run: "open"}}
	// one ETA is shown per run per 30s
	shots, sc := scoreShots(shots, infos, map[string]ETAResult{"open": {RemainingMS: 60 * sec}}, now)
	require.Len(t, shots, 1)
	assert.False(t, sc.OK)
	shots, _ = scoreShots(shots, infos, map[string]ETAResult{"open": {RemainingMS: 50 * sec}}, now.Add(10*time.Second))
	assert.Len(t, shots, 1, "nothing new within 30s")
	shots, _ = scoreShots(shots, infos, map[string]ETAResult{"open": {RemainingMS: 30 * sec}}, now.Add(40*time.Second))
	assert.Len(t, shots, 2)

	// the run ends 10s later than the first prediction (now+60s) and 5s after the second (now+70s)
	infos = []runInfo{{Run: "open", End: ms(70 * time.Second), Ok: true}}
	shots, sc = scoreShots(shots, infos, nil, now.Add(2*time.Minute))
	require.Len(t, shots, 2)
	assert.EqualValues(t, 10*sec, shots[0].errMS)
	assert.EqualValues(t, 0, shots[1].errMS)
	assert.False(t, sc.OK, "two checked ETAs are not a score")
	assert.Equal(t, 2, sc.N)

	// five or more checked: a p90 error
	for i := 0; i < 4; i++ {
		shots = append(shots, etaShot{run: "open", at: now, predicted: now.Add(time.Duration(i+1) * time.Second), scored: false})
	}
	_, sc = scoreShots(shots, infos, nil, now.Add(2*time.Minute))
	assert.True(t, sc.OK)
	assert.Equal(t, 6, sc.N)
	assert.EqualValues(t, 69*sec, sc.BandMS) // the p90 of 10,0,69,68,67,66

	// a run that failed is no check of its ETA; shots older than 24h age out
	failed := []runInfo{{Run: "open", End: ms(70 * time.Second), Ok: false}}
	fresh := []etaShot{{run: "open", at: now, predicted: now.Add(time.Minute)}}
	fresh, sc = scoreShots(fresh, failed, nil, now.Add(2*time.Minute))
	assert.Equal(t, 0, sc.N)
	assert.Empty(t, fresh)
	old, _ := scoreShots([]etaShot{{run: "x", at: now, predicted: now}}, nil, nil, now.Add(25*time.Hour))
	assert.Empty(t, old)
}

// ---- the server: journals in, report out ----

func tsAt(base time.Time, s int64) time.Time { return base.Add(time.Duration(s) * time.Second) }

// runEvents is a run of graph "g" over A, B, C with the given durations in seconds; end=false leaves it open after the last node started.
func runEvents(run string, base time.Time, durs []int64, end bool) []Event {
	topo := &graph.Topology{Name: "g"}
	evs := []Event{{V: 1, Run: run, TS: base, Type: TypeGraphStart, Topology: topo}}
	at := int64(0)
	for i, n := range []string{"A", "B", "C"} {
		if i >= len(durs) {
			break
		}
		evs = append(evs, Event{V: 1, Run: run, TS: tsAt(base, at), Type: TypeNodeStart, Node: n, Step: i + 1})
		if durs[i] >= 0 {
			at += durs[i]
			evs = append(evs, Event{V: 1, Run: run, TS: tsAt(base, at), Type: TypeNodeEnd, Node: n, Step: i + 1})
		}
	}
	if end {
		evs = append(evs, Event{V: 1, Run: run, TS: tsAt(base, at), Type: TypeGraphEnd, Status: "ok"})
	}
	return evs
}

func getETA(t *testing.T, s *Server) etaReport {
	t.Helper()
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "http://127.0.0.1/api/eta", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	var rep etaReport
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rep))
	return rep
}

func TestETAEndpointEstimatesAnOpenRunAndScoresItLater(t *testing.T) {
	s := newSrv(t)
	base := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	for i := 0; i < 8; i++ { // eight finished runs, B takes 20..34s
		s.preload(runEvents("old"+strconv.Itoa(i), base.Add(time.Duration(i)*time.Hour), []int64{10, int64(20 + 2*i), 5}, true))
	}
	live := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	s.preload(runEvents("live", live, []int64{10, -1}, false))     // inside B since second 10
	s.now = func() time.Time { return live.Add(31 * time.Second) } // B has run 21s

	rep := getETA(t, s)
	cal := rep.Graphs["g"]
	require.True(t, cal.OK)
	assert.Equal(t, 8, cal.Runs)
	e, ok := rep.Runs["live"]
	require.True(t, ok)
	assert.Equal(t, 7, e.Samples)
	// the raw median is 12s; the calibrated estimate is that times the coefficient
	assert.InDelta(t, 12000*cal.Coef, float64(e.RemainingMS), 2)
	assert.InDelta(t, float64(e.RemainingMS)*cal.BandRel, float64(e.BandMS), 2)
	assert.Empty(t, e.Slow)

	// the run ends 14s after the ETA was shown (it said ~12s * coef): a check, but one is not a score
	s.preload([]Event{{V: 1, Run: "live", TS: live.Add(45 * time.Second), Type: TypeNodeEnd, Node: "B", Step: 2},
		{V: 1, Run: "live", TS: live.Add(45 * time.Second), Type: TypeGraphEnd, Status: "ok"}})
	s.now = func() time.Time { return live.Add(time.Hour) }
	rep = getETA(t, s)
	assert.Equal(t, 1, rep.Score.N)
	assert.False(t, rep.Score.OK)
	assert.NotContains(t, rep.Runs, "live", "a finished run has no ETA")
}

func TestETAEndpointShowsNothingWithoutHistoryOrWhileAPersonIsNeeded(t *testing.T) {
	s := newSrv(t)
	base := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	for i := 0; i < 3; i++ {
		s.preload(runEvents("old"+strconv.Itoa(i), base.Add(time.Duration(i)*time.Hour), []int64{10, 20, 5}, true))
	}
	s.preload(runEvents("live", base.Add(10*time.Hour), []int64{10, -1}, false))
	s.now = func() time.Time { return base.Add(10*time.Hour + 20*time.Second) }
	rep := getETA(t, s)
	assert.False(t, rep.Graphs["g"].OK, "three finished runs are not enough to calibrate")
	assert.Empty(t, rep.Runs)

	// enough history, but the run waits for an answer: no ETA for a person's time
	s2 := newSrv(t)
	for i := 0; i < 8; i++ {
		s2.preload(runEvents("old"+strconv.Itoa(i), base.Add(time.Duration(i)*time.Hour), []int64{10, 20, 5}, true))
	}
	lv := runEvents("live", base.Add(10*time.Hour), []int64{10, -1}, false)
	lv = append(lv, Event{V: 1, Run: "live", TS: tsAt(base.Add(10*time.Hour), 15), Type: TypeInterrupt, Node: "B", Question: "ok?"})
	s2.preload(lv)
	s2.now = func() time.Time { return base.Add(10*time.Hour + 20*time.Second) }
	assert.NotContains(t, getETA(t, s2).Runs, "live")
}

func TestETAEndpointFlagsASlowNode(t *testing.T) {
	s := newSrv(t)
	base := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	for i := 0; i < 8; i++ {
		s.preload(runEvents("old"+strconv.Itoa(i), base.Add(time.Duration(i)*time.Hour), []int64{10, int64(20 + 2*i), 5}, true))
	}
	live := base.Add(10 * time.Hour)
	s.preload(runEvents("live", live, []int64{10, -1}, false))
	s.now = func() time.Time { return live.Add(10*time.Second + 45*time.Second) } // 45s in B: slower than all eight, over 1.5x the median
	rep := getETA(t, s)
	e := rep.Runs["live"]
	require.Len(t, e.Slow, 1)
	assert.Equal(t, "B", e.Slow[0].Node)
	assert.Equal(t, ETALonger, e.State, "past everything history covers: no number")
	assert.True(t, e.SlowerThanAll)
	assert.Zero(t, e.RemainingMS)
}

func TestETAEndpointOnAReplayKeepsOnlyTheCalibration(t *testing.T) {
	s, err := NewReplay("testdata/split.jsonl")
	require.NoError(t, err)
	base := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	for i := 0; i < 8; i++ {
		s.preload(runEvents("old"+strconv.Itoa(i), base.Add(time.Duration(i)*time.Hour), []int64{10, 20, 5}, true))
	}
	s.preload(runEvents("cut", base.Add(20*time.Hour), []int64{10, -1}, false)) // a journal cut mid-run
	rep := getETA(t, s)
	assert.True(t, rep.Graphs["g"].OK)
	assert.Empty(t, rep.Runs, "nothing runs in a replay")
}

func TestRunInfosRetryResumeAndCrash(t *testing.T) {
	base := time.Date(2026, 11, 10, 9, 0, 0, 0, time.UTC)
	evs := []Event{
		{Run: "r", TS: base, Type: TypeGraphStart},
		{Run: "r", TS: tsAt(base, 1), Type: TypeNodeStart, Node: "A", Step: 1},
		{Run: "r", TS: tsAt(base, 3), Type: TypeNodeEnd, Node: "A", Step: 1, Err: "boom"},
		{Run: "r", TS: tsAt(base, 5), Type: TypeNodeStart, Node: "A", Step: 1}, // the retry: a new visit
		{Run: "r", TS: tsAt(base, 9), Type: TypeNodeEnd, Node: "A", Step: 1},
		{Run: "r", TS: tsAt(base, 9), Type: TypeNodeStart, Node: "B", Step: 2, Parent: "grp"}, // not top level
		{Run: "x", TS: base, Type: TypeNodeStart, Node: "Z", Step: 1},                         // no graph_start: ignored
		{Run: "r", TS: tsAt(base, 10), Type: TypeBreakpointHit, Node: "C", Step: 3},
		{Run: "r", TS: tsAt(base, 12), Type: TypeNodeStart, Node: "C", Step: 3},
		{Run: "r", TS: tsAt(base, 13), Type: TypeNodeEnd, Node: "C", Step: 3, Paused: true},
		{Run: "r", TS: tsAt(base, 14), Type: TypeNodeStart, Node: "C", Step: 3}, // continued: the same visit
	}
	got := runInfos(evs)
	require.Len(t, got, 1)
	r := got[0]
	require.Len(t, r.Visits, 3)
	assert.EqualValues(t, 5*sec, r.Visits[1].Start-r.Start)
	assert.EqualValues(t, -1, r.Visits[2].End, "continued after the pause, open again")
	assert.False(t, r.Waiting)

	st := stateOfOpenRun(r, base.UnixMilli()+20*1000)
	assert.Equal(t, "C", st.Node)
	assert.EqualValues(t, 8*sec, st.InMS, "the visit keeps its first start, 12s")
}

func TestTraceOfOnlyFinishedOkRuns(t *testing.T) {
	_, ok := traceOf(runInfo{Start: 0, End: 0})
	assert.False(t, ok)
	_, ok = traceOf(runInfo{Start: 0, End: 10, Ok: false, Visits: []visit{{Node: "A", Start: 0, End: 5}}})
	assert.False(t, ok, "a failed run is no history")
	tr, ok := traceOf(runInfo{Start: 1000, End: 11000, Ok: true, Visits: []visit{{Node: "A", Start: 1000, End: -1}}})
	require.True(t, ok)
	assert.EqualValues(t, 10000, tr.Visits[0].End, "a visit that never ended is closed at the run's end")
}

func TestStateOfOpenRun(t *testing.T) {
	assert.False(t, stateOfOpenRun(runInfo{}, 5).Valid)
	assert.False(t, stateOfOpenRun(runInfo{End: 9, Visits: []visit{{Node: "A", Start: 1, End: 2}}}, 5).Valid)
	between := stateOfOpenRun(runInfo{Start: 0, Visits: []visit{{Node: "A", Start: 1000, End: 2000}}}, 5000)
	assert.EqualValues(t, -1, between.InMS)
	assert.EqualValues(t, 5000, between.AtMS)
}
