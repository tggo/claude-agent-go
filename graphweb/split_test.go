package graphweb

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testdata/split.jsonl is a 70s run built to hit every part once:
// working 19s (plan 10, ask 4, flaky's last try 3, deploy 2), waiting 20s (the
// interrupt), retries 7s (a failed try of 5s and the 2s before the next),
// paused 15s (breakpoint to continue), failed 4s, other 5s (before the first node, after the last).
func TestSplitOfAFixtureJournal(t *testing.T) {
	sum, err := Summarize(filepath.Join("testdata", "split.jsonl"))
	require.NoError(t, err)
	assert.Equal(t, TimeSplit{TotalMS: 70000, WorkingMS: 19000, WaitingMS: 20000, RetriesMS: 7000,
		FailedMS: 4000, PausedMS: 15000, OtherMS: 5000}, sum.Split)
	assert.Equal(t, sum.Split.TotalMS, sum.Split.PartsMS(), "the parts add up to the total")
	assert.Equal(t, sum.DurationMS, sum.Split.TotalMS)

	b, err := json.Marshal(sum)
	require.NoError(t, err)
	assert.Contains(t, string(b), `"split":{"total_ms":70000,"working_ms":19000,"waiting_ms":20000`)
}

// The existing fixtures: whatever their shape, the parts sum to the total.
func TestSplitPartsSumToTotalOnEveryFixture(t *testing.T) {
	for _, name := range []string{"chain16.jsonl", "chain16_nogroups.jsonl", "inspector.jsonl", "split.jsonl"} {
		sum, err := Summarize(filepath.Join("testdata", name))
		require.NoError(t, err, name)
		assert.Positive(t, sum.Split.TotalMS, name)
		assert.Equal(t, sum.Split.TotalMS, sum.Split.PartsMS(), name)
		assert.Positive(t, sum.Split.WorkingMS, name)
	}
}

func evAt(run string, sec float64, typ, node string, step int) Event {
	base := time.Date(2026, 11, 10, 10, 0, 0, 0, time.UTC)
	return Event{Run: run, TS: base.Add(time.Duration(sec * float64(time.Second))), Type: typ, Node: node, Step: step}
}

// Parallel nodes overlap: wall-clock time counts once, not twice.
func TestSplitCountsParallelNodesOnce(t *testing.T) {
	evs := []Event{
		evAt("r", 0, TypeGraphStart, "", 0),
		evAt("r", 0, TypeNodeStart, "a", 1), evAt("r", 0, TypeNodeStart, "b", 2),
		evAt("r", 10, TypeNodeEnd, "a", 1), evAt("r", 6, TypeNodeEnd, "b", 2),
		evAt("r", 10, TypeGraphEnd, "", 0),
	}
	sp := splitRun(evs, time.Time{})
	assert.EqualValues(t, 10000, sp.WorkingMS)
	assert.Equal(t, sp.TotalMS, sp.PartsMS())
}

// A run still going: everything open runs until the last event, and a person's
// open question counts as waiting.
func TestSplitOfAnOpenRunWaitsUntilTheLastEvent(t *testing.T) {
	evs := []Event{
		evAt("r", 0, TypeGraphStart, "", 0),
		evAt("r", 1, TypeNodeStart, "ask", 1),
		evAt("r", 4, TypeInterrupt, "ask", 1),
		evAt("r", 14, TypeProgress, "ask", 1), // the last thing heard
	}
	sp := splitRun(evs, time.Time{})
	assert.EqualValues(t, 14000, sp.TotalMS)
	assert.EqualValues(t, 10000, sp.WaitingMS)
	assert.EqualValues(t, 3000, sp.WorkingMS) // 1..4, then the waiting wins over "running"
	assert.EqualValues(t, 1000, sp.OtherMS)
	assert.Equal(t, sp.TotalMS, sp.PartsMS())

	// on a live server the question keeps counting while nothing is heard
	now := evs[0].TS.Add(60 * time.Second)
	sp = splitRun(evs, now)
	assert.EqualValues(t, 60000, sp.TotalMS)
	assert.EqualValues(t, 56000, sp.WaitingMS)
	assert.Equal(t, sp.TotalMS, sp.PartsMS())

	// a pause that nobody lifted
	sp = splitRun([]Event{evAt("r", 0, TypeGraphStart, "", 0), evAt("r", 2, TypeBreakpointHit, "x", 1), evAt("r", 8, TypeProgress, "x", 1)}, time.Time{})
	assert.EqualValues(t, 6000, sp.PausedMS)
	assert.Equal(t, sp.TotalMS, sp.PartsMS())
}

func TestSplitIgnoresEventsBeforeStartAndRunsWithoutOne(t *testing.T) {
	assert.Equal(t, TimeSplit{}, splitRun(nil, time.Time{}))
	assert.Equal(t, TimeSplit{}, splitRun([]Event{evAt("r", 1, TypeNodeStart, "a", 1), evAt("r", 2, TypeNodeEnd, "a", 1)}, time.Time{}))
	// an end with no start is nothing to count, a zero timestamp is skipped
	sp := splitRun([]Event{{Type: TypeGraphStart}, evAt("r", 0, TypeGraphStart, "", 0), evAt("r", 5, TypeNodeEnd, "a", 1), evAt("r", 5, TypeGraphEnd, "", 0)}, time.Time{})
	assert.EqualValues(t, 5000, sp.OtherMS)
}

func TestTimeSplitAdd(t *testing.T) {
	a := TimeSplit{TotalMS: 3, WorkingMS: 1, WaitingMS: 1, OtherMS: 1}
	b := TimeSplit{TotalMS: 4, RetriesMS: 1, FailedMS: 1, PausedMS: 1, OtherMS: 1}
	sum := a.Add(b)
	assert.EqualValues(t, 7, sum.TotalMS)
	assert.Equal(t, sum.TotalMS, sum.PartsMS())
}

func TestParsePeriod(t *testing.T) {
	for in, want := range map[string]time.Duration{"": 0, "all": 0, "90m": 90 * time.Minute, "24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour} {
		d, ok := parsePeriod(in)
		assert.True(t, ok, in)
		assert.Equal(t, want, d, in)
	}
	for _, in := range []string{"xd", "0d", "-1h", "soon"} {
		_, ok := parsePeriod(in)
		assert.False(t, ok, in)
	}
}

// /api/split on a replay: per run, and the total over the runs inside the period,
// counted back from the journal's last event.
func TestSplitEndpointAggregatesOverAPeriod(t *testing.T) {
	s, err := NewReplay(filepath.Join("testdata", "split.jsonl"))
	require.NoError(t, err)
	// a second, older run in the same server
	old := []Event{
		{V: 1, Run: "run-old", TS: time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC), Type: TypeGraphStart},
		{V: 1, Run: "run-old", TS: time.Date(2026, 11, 1, 9, 0, 30, 0, time.UTC), Type: TypeGraphEnd, Status: "ok"},
	}
	s.preload(old)

	get := func(q string) (int, splitReport) {
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "http://127.0.0.1/api/split"+q, nil))
		var rep splitReport
		if rec.Code == http.StatusOK {
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &rep))
		}
		return rec.Code, rep
	}
	code, all := get("")
	assert.Equal(t, 200, code)
	assert.Equal(t, "all", all.Period)
	assert.Equal(t, 2, all.Runs)
	assert.EqualValues(t, 70000+30000, all.Total.TotalMS)
	assert.Equal(t, all.Total.TotalMS, all.Total.PartsMS())
	assert.EqualValues(t, 30000, all.ByRun["run-old"].OtherMS)
	assert.EqualValues(t, 19000, all.ByRun["run-split0000000001"].WorkingMS)

	// the newest event is the end of the Nov 10 run, so 24h back from it holds only that run, not the one of Nov 1
	_, day := get("?period=24h")
	assert.Equal(t, 1, day.Runs)
	assert.EqualValues(t, 70000, day.Total.TotalMS)
	assert.Len(t, day.ByRun, 2, "every run is still listed per run")

	code, _ = get("?period=soon")
	assert.Equal(t, http.StatusBadRequest, code)
}

// An interrupt is a person's wait even when its node ended as paused: the
// router example parks a run this way, and it must not read as "paused".
func TestSplitCountsAnInterruptOnAPausedNodeAsWaiting(t *testing.T) {
	evs := []Event{
		evAt("r", 0, TypeGraphStart, "", 0),
		evAt("r", 0, TypeNodeStart, "ask", 1),
		{Run: "r", TS: evAt("r", 5, "", "", 0).TS, Type: TypeNodeEnd, Node: "ask", Step: 1, Paused: true},
		evAt("r", 6, TypeInterrupt, "ask", 1),
		evAt("r", 16, TypeResume, "ask", 1),
		evAt("r", 16, TypeNodeStart, "ask", 1),
		evAt("r", 17, TypeNodeEnd, "ask", 1),
		evAt("r", 17, TypeGraphEnd, "", 0),
	}
	sp := splitRun(evs, time.Time{})
	assert.EqualValues(t, 10000, sp.WaitingMS)
	assert.EqualValues(t, 1000, sp.PausedMS, "only the second before the question was asked")
	assert.Equal(t, sp.TotalMS, sp.PartsMS())
}
