// Command eta shows how graphweb estimates the time left of a run.
//
// It runs one three-step graph many times with a fake workload (no model, no
// network): the middle step takes a random but reproducible time, so the runs
// differ. graphweb reads the finished runs, backtests its estimator on them
// and prints the calibration. With -web it then starts one more, slower run
// and serves the page with live runs, where the metrics strip shows
// "ETA ~12s ±3s" and a step slower than 9 in 10 past runs is dashed amber
// (-live 120 makes it slow, -live 6 keeps it normal).
//
//	go run ./examples/eta                  # history + calibration
//	go run ./examples/eta -web :8800       # the same, then a live run to watch
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math/rand"
	"net/http/httptest"
	"time"

	"github.com/tggo/claude-agent-go/graph"
	"github.com/tggo/claude-agent-go/graphweb"
)

type State struct{ Done []string }

func main() {
	runs := flag.Int("runs", 14, "finished runs to learn from")
	unit := flag.Duration("unit", 60*time.Millisecond, "one time unit of the fake workload")
	web := flag.String("web", "", "graphweb address for a live run after the history (empty: no UI)")
	live := flag.Int("live", 120, "units the middle step of each live run takes (the history takes 3 to 9: above that it is slow)")
	delay := flag.Duration("delay", 10*time.Second, "pause before the live run, to open the page")
	flag.Parse()

	srv, err := graphweb.New()
	if err != nil {
		log.Fatal(err)
	}
	ctx := context.Background()
	rnd := rand.New(rand.NewSource(7))
	history, err := build(srv, *unit, func() time.Duration { return *unit * time.Duration(3+rnd.Intn(7)) })
	if err != nil {
		log.Fatal(err)
	}
	for i := 0; i < *runs; i++ {
		if _, _, err := history.Run(ctx, State{}); err != nil {
			log.Fatal(err)
		}
	}
	printReport(srv)

	if *web == "" {
		return
	}
	url, err := srv.Start(ctx, *web)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("graphweb:", url, "(live runs start in", *delay, ")")
	time.Sleep(*delay)
	for ctx.Err() == nil { // live runs, one after another, for as long as the page is open
		run, err := build(srv, *unit, func() time.Duration { return *unit * time.Duration(*live) })
		if err != nil {
			log.Fatal(err)
		}
		if _, _, err := run.Run(ctx, State{}); err != nil {
			log.Fatal(err)
		}
		time.Sleep(3 * time.Second)
	}
}

// build makes fetch (1 unit) -> analyze (mid) -> write (2 units).
func build(srv *graphweb.Server, unit time.Duration, mid func() time.Duration) (*graph.Runnable[State], error) {
	work := func(name string, d func() time.Duration) graph.NodeFunc[State] {
		return func(ctx context.Context, s *State) error {
			select {
			case <-time.After(d()):
			case <-ctx.Done():
				return ctx.Err()
			}
			s.Done = append(s.Done, name)
			return nil
		}
	}
	fixed := func(d time.Duration) func() time.Duration { return func() time.Duration { return d } }
	u := unit
	return graph.New[State]("report").
		AddNode("fetch", work("fetch", fixed(u))).
		AddNode("analyze", work("analyze", mid)).
		AddNode("write", work("write", fixed(2*u))).
		AddEdge(graph.Start, "fetch").AddEdge("fetch", "analyze").AddEdge("analyze", "write").AddEdge("write", graph.End).
		Compile(graph.WithObserver(srv))
}

// printReport asks the server what it learned, the way the page does.
func printReport(srv *graphweb.Server) {
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "http://127.0.0.1/api/eta", nil))
	var rep struct {
		Graphs map[string]struct {
			OK       bool    `json:"ok"`
			Runs     int     `json:"runs"`
			Attempts int     `json:"attempts"`
			Points   int     `json:"points"`
			Coverage float64 `json:"coverage"`
			Coef     float64 `json:"coef"`
			BandRel  float64 `json:"band_rel"`
			BandMS   int64   `json:"band_ms"`
		} `json:"graphs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
		log.Fatal(err)
	}
	for name, c := range rep.Graphs {
		if !c.OK {
			fmt.Printf("graph %s: %d runs, not enough history for an ETA\n", name, c.Runs)
			continue
		}
		fmt.Printf("graph %s: %d finished runs, %d of %d backtest points had an estimate (coverage %.0f%%; each run replayed at 25/50/75%% without its own data)\n", name, c.Runs, c.Points, c.Attempts, 100*c.Coverage)
		fmt.Printf("  calibration coefficient (median actual/estimated): %.2f\n", c.Coef)
		fmt.Printf("  error band: p90 |error| = %d ms, or %.0f%% of the calibrated estimate\n", c.BandMS, 100*c.BandRel)
	}
}
