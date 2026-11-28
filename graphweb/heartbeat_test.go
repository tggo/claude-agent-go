package graphweb

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An idle stream must still say something: the page tells a quiet stream
// from a dead one by the heartbeat.
func TestHeartbeatArrivesOnAnIdleStream(t *testing.T) {
	s := newSrv(t, WithHeartbeat(40*time.Millisecond))
	ts := newTS(t, s)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	req, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+"/api/events", nil)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	lines := make(chan string, 64)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	var beats []time.Time
	deadline := time.After(3 * time.Second)
	for len(beats) < 3 {
		select {
		case l := <-lines:
			if l == "event: heartbeat" {
				beats = append(beats, time.Now())
			}
		case <-deadline:
			t.Fatalf("only %d heartbeats in 3s", len(beats))
		}
	}
	// the 2nd and 3rd come on the timer, not at once
	assert.GreaterOrEqual(t, beats[2].Sub(beats[1]), 30*time.Millisecond)
}

// The beat reaches the page as a named event; a data event stays unnamed so onmessage never sees a beat.
func TestHeartbeatIsNamedAndCarriesNoJournalEvent(t *testing.T) {
	s := newSrv(t, WithHeartbeat(20*time.Millisecond))
	ts := newTS(t, s)
	resp, err := http.Get(ts.URL + "/api/events")
	require.NoError(t, err)
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	var block []string
	for sc.Scan() {
		if sc.Text() != "" {
			block = append(block, sc.Text())
			continue
		}
		break
	}
	require.Len(t, block, 2)
	assert.Equal(t, "event: heartbeat", block[0])
	assert.True(t, strings.HasPrefix(block[1], `data: {"ts":`), block[1])
	assert.Len(t, s.Events(), 0)
}

func TestWithHeartbeatRejectsTinyValuesAndBootsTheInterval(t *testing.T) {
	_, err := New(WithHeartbeat(time.Millisecond))
	require.Error(t, err)

	s := newSrv(t, WithHeartbeat(7*time.Second))
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "http://127.0.0.1/", nil))
	assert.Contains(t, rec.Body.String(), `"heartbeatMS":7000`)

	def := newSrv(t)
	rec = httptest.NewRecorder()
	def.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "http://127.0.0.1/", nil))
	assert.Contains(t, rec.Body.String(), `"heartbeatMS":20000`)
}
