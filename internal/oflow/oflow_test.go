package oflow

import (
	"encoding/json"
	"math"
	"os"
	"testing"
)

// golden.json is a fixed random universe run through the order-flow
// terminal's own JavaScript (tapeFlowStats, scoreAndRankUniverse and the
// funnel's FLOW_SCORE comparator); remake it with
// node testdata/golden.js ~/Workspace/order-flow testdata/golden.json
type golden struct {
	Stocks []struct {
		Symbol   string       `json:"symbol"`
		Prev     float64      `json:"prev"`
		LTP      float64      `json:"ltp"`
		ChgPct   float64      `json:"chgPct"`
		VWAP     *float64     `json:"vwap"`
		Imb      *float64     `json:"imb"`
		RangePct *float64     `json:"rangePct"`
		Bars     [][6]float64 `json:"bars"`
		Tape     *struct {
			POC    float64  `json:"poc"`
			VWAP   *float64 `json:"vwap"`
			CVD    float64  `json:"cvd"`
			BuyPct *float64 `json:"buyPct"`
			Volume float64  `json:"volume"`
		} `json:"tape"`
		Want struct {
			Side     string   `json:"side"`
			Agree    int      `json:"agree"`
			N        int      `json:"n"`
			Strength float64  `json:"strength"`
			Checks   [][2]any `json:"checks"`
		} `json:"want"`
	} `json:"stocks"`
	Bears []string `json:"bears"`
}

func TestGolden(t *testing.T) {
	b, err := os.ReadFile("testdata/golden.json")
	if err != nil {
		t.Fatal(err)
	}
	var g golden
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	var stocks []Stock
	for _, gs := range g.Stocks {
		var bars []Bar
		for _, x := range gs.Bars {
			bars = append(bars, Bar{Open: x[1], High: x[2], Low: x[3], Close: x[4], Volume: x[5]})
		}
		s := Missing(gs.Symbol)
		s.LTP, s.Prev, s.ChgPct = gs.LTP, gs.Prev, gs.ChgPct
		if gs.VWAP != nil {
			s.VWAP = *gs.VWAP
		}
		if gs.Imb != nil {
			s.Imb = *gs.Imb
		}
		if gs.RangePct != nil {
			s.RangePct = *gs.RangePct
		}
		tape, ok := TapeStats(bars)
		if ok != (gs.Tape != nil) {
			t.Fatalf("%s: tape ok %v, want %v", gs.Symbol, ok, gs.Tape != nil)
		}
		if ok {
			w := gs.Tape
			wantBuy := math.NaN()
			if w.BuyPct != nil {
				wantBuy = *w.BuyPct
			}
			if tape.POC != w.POC || tape.CVD != w.CVD || tape.Volume != w.Volume || !same(tape.BuyPct, wantBuy) || (w.VWAP != nil && tape.VWAP != *w.VWAP) {
				t.Errorf("%s: tape %+v, want %+v", gs.Symbol, tape, *w)
			}
			s.POC, s.CVD, s.Volume, s.BuyPct = tape.POC, tape.CVD, tape.Volume, tape.BuyPct
		}
		stocks = append(stocks, s)
	}
	ranked := Rank(stocks)
	for i, r := range ranked {
		w := g.Stocks[i].Want
		if r.Side != w.Side || r.Agree != w.Agree || r.N != w.N || math.Abs(r.Strength-w.Strength) > 0.01 {
			t.Errorf("%s: %s %d/%d strength %.1f, want %s %d/%d %.1f", r.Symbol, r.Side, r.Agree, r.N, r.Strength, w.Side, w.Agree, w.N, w.Strength)
		}
		for k, c := range r.Checks {
			if k >= len(w.Checks) || c.Key != w.Checks[k][0] || float64(c.Dir) != w.Checks[k][1] {
				t.Errorf("%s: checks %v, want %v", r.Symbol, r.Checks, w.Checks)
				break
			}
		}
	}
	bears := Bears(ranked)
	if len(bears) != len(g.Bears) {
		t.Fatalf("%d bears, want %d", len(bears), len(g.Bears))
	}
	for i, b := range bears {
		if b.Symbol != g.Bears[i] {
			t.Errorf("bear #%d is %s, want %s", i+1, b.Symbol, g.Bears[i])
		}
	}
}

func same(a, b float64) bool { return a == b || (math.IsNaN(a) && math.IsNaN(b)) }

func TestRangePct(t *testing.T) {
	if got := RangePct(nil); got != 0 {
		t.Fatal(got)
	}
	got := RangePct([]Bar{{High: 101, Low: 99, Close: 100}, {High: 102, Low: 101, Close: 100}})
	if math.Abs(got-1.5) > 1e-9 {
		t.Fatal(got)
	}
}
