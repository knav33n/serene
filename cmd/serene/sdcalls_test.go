package main

import (
	"math"
	"testing"
	"time"

	"serene/internal/kite"
	"serene/internal/market"
)

func TestSDReplay(t *testing.T) {
	at := market.Date{Year: 2026, Month: 11, Day: 23}.At(20, 19)
	bar := func(min int, o, h, l, c float64) kite.Candle {
		return kite.Candle{Time: at.Add(time.Duration(min) * time.Minute), Open: o, High: h, Low: l, Close: c}
	}
	near := func(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

	// the post's own minute doesn't count: it can have traded before the post
	long := sdCall{Side: "long", Price: 100, Stop: 90, Target: 110}
	r, err := sdReplay(long, at, []kite.Candle{bar(0, 100, 120, 80, 100), bar(1, 100, 111, 99, 105), bar(2, 95, 96, 89, 92)})
	if err != nil || !r.TargetAt.Equal(at.Add(time.Minute)) || !r.StopAt.Equal(at.Add(2*time.Minute)) ||
		!near(r.Best, 11) || !near(r.Worst, -11) || !near(r.Move, -8) || !near(r.WithStop, -10) {
		t.Errorf("long: %+v %v", r, err)
	}
	// short, with a bar that opens past the stop: out at its open
	short := sdCall{Side: "short", Price: 100, Stop: 110}
	r, err = sdReplay(short, at, []kite.Candle{bar(1, 100, 101, 95, 96), bar(2, 112, 115, 111, 113)})
	if err != nil || !r.StopAt.Equal(at.Add(2*time.Minute)) || !near(r.WithStop, -12) || !near(r.Best, 5) || !near(r.Move, -13) {
		t.Errorf("short: %+v %v", r, err)
	}
	// no price on the chart: the post minute's close; no stop: never stopped
	r, err = sdReplay(sdCall{Side: "long"}, at, []kite.Candle{bar(0, 50, 50, 50, 50), bar(1, 50, 56, 40, 55)})
	if err != nil || !near(r.Entry, 50) || !near(r.Move, 10) || !near(r.WithStop, 10) || !r.StopAt.IsZero() {
		t.Errorf("no price: %+v %v", r, err)
	}
}

func TestSDCheck(t *testing.T) {
	c := sdCall{ID: "W1", Symbol: "X", Kind: "new", Side: "long", Posted: "2026-12-01 09:23", Price: 100, Stop: 90, Target: 120}
	if _, err := c.check(); err != nil {
		t.Error(err)
	}
	c.Side = "short"
	if _, err := c.check(); err == nil {
		t.Error("a short with its stop below passed")
	}
}

func TestSDRestate(t *testing.T) {
	at := market.Date{Year: 2026, Month: 11, Day: 26}.At(10, 0)
	bars := []kite.Candle{{Time: at, Close: 910}, {Time: at.Add(time.Minute), Close: 500}}
	c, note := sdRestate(sdCall{Price: 1820, Stop: 1600, Level: 1760}, at, bars)
	if c.Price != 910 || c.Stop != 800 || c.Level != 880 || c.Target != 0 || note == "" {
		t.Errorf("bonus: %+v %q", c, note)
	}
	if c, note = sdRestate(sdCall{Price: 930, Stop: 800}, at, bars); c.Price != 930 || c.Stop != 800 || note == "" {
		t.Errorf("small difference: %+v %q", c, note)
	}
}
