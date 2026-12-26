package paper

import (
	"compress/gzip"
	"encoding/json"
	"math"
	"os"
	"strconv"
	"testing"

	"serene/internal/market"
)

// The golden days are the Python backtest's input bars and the signals it
// found in them, without its one-at-a-time and two-a-day limits.
type momGolden struct {
	Index   string
	Day     string
	Step    float64
	Spot    []float64
	Bars    map[string][5][]float64 // open, high, low, close, volume
	Signals [][3]any
}

func loadMomGolden(t *testing.T) []momGolden {
	t.Helper()
	f, err := os.Open("testdata/expmom_golden.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var g []momGolden
	if err := json.NewDecoder(z).Decode(&g); err != nil {
		t.Fatal(err)
	}
	return g
}

func TestMomSignalsMatchBacktest(t *testing.T) {
	c := DefaultMom()
	for _, g := range loadMomGolden(t) {
		series := map[string]*MomBars{}
		for k, b := range g.Bars {
			s := &MomBars{}
			copy(s.Close[:], b[3])
			for i, v := range b[4] {
				s.Traded[i] = v > 0
			}
			series[k] = s
		}
		get := func(k float64, r market.Right) *MomBars { return series[strconv.Itoa(int(k))+string(r)] }
		// The backtest lists a minute's call and put both; Signal gives the first.
		want := map[int][3]any{}
		for _, s := range g.Signals {
			i := int(s[0].(float64))
			if _, ok := want[i]; !ok {
				want[i] = s
			}
		}
		n := 0
		for i := range MomMinutes {
			s, ok := c.Signal(i, g.Spot[i], g.Step, get)
			w, expected := want[i]
			if !ok {
				// the backtest leaves out a bar the option doesn't trade right after
				if expected {
					t.Errorf("%s %s minute %d: missed %v", g.Index, g.Day, i, w)
				}
				continue
			}
			if !expected {
				t.Errorf("%s %s minute %d: extra %+v", g.Index, g.Day, i, s)
				continue
			}
			n++
			if string(s.Right) != w[1].(string) || math.Abs(s.Move-w[2].(float64)) > 0.01 {
				t.Errorf("%s %s minute %d: %+v, want %v", g.Index, g.Day, i, s, w)
			}
		}
		if n < 20 {
			t.Errorf("%s %s: only %d signals compared", g.Index, g.Day, n)
		}
	}
}

func TestMomTrade(t *testing.T) {
	c := DefaultMom()
	day := market.Date{Year: 2026, Month: 12, Day: 29}
	buy := func() *MomTrade { return c.Buy(MomSignal{}, 1, "X", 1, 65, day.At(9, 21), 99, 100, 650) }
	if tr := buy(); tr.Lots != 15 || tr.Qty != 975 {
		t.Fatalf("size %+v", tr)
	}
	step := func(tr *MomTrade, last, bid float64) bool { return c.Step(tr, day.At(9, 30), last, bid, 10) }

	tr := buy()
	if step(tr, 90.05, 89.9) || !step(tr, 90, 89.5) || tr.Exit != 89.5 || tr.Reason != MomStopped {
		t.Fatalf("stop: %+v", tr)
	}
	// 102.1 doesn't start the trail; 102.2 does, at 99.134
	tr = buy()
	if step(tr, 102.1, 102) || step(tr, 98, 97.9) || step(tr, 102.2, 102) || step(tr, 99.2, 99) || !step(tr, 99.1, 99) || tr.Reason != MomTrailed {
		t.Fatalf("trail: %+v", tr)
	}
	// no bid: it waits, then sells at the first one, even if the price is back above the stop
	tr = buy()
	if step(tr, 80, 0) || !step(tr, 95, 94) || tr.Exit != 94 || tr.Reason != MomStopped {
		t.Fatalf("no bid: %+v", tr)
	}
	tr = buy()
	if c.Step(tr, day.At(15, 19), 101, 100.5, 1) || !c.Step(tr, day.At(15, 20), 101, 100.5, 1) || tr.Reason != MomTimed || tr.Gross() != 487.5 {
		t.Fatalf("time: %+v", tr)
	}
}
