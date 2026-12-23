package main

import (
	"math"
	"testing"
	"time"

	"serene/internal/cost"
	"serene/internal/kite"
	"serene/internal/market"
)

func edgeFixture(exp market.Date, spots []float64, prices [][]float64, start time.Time) (*edgeTrade, []kite.Candle, [][]kite.Candle) {
	bars := func(ps []float64) (out []kite.Candle) {
		for i, p := range ps {
			out = append(out, kite.Candle{Time: start.Add(time.Duration(i) * time.Minute), Low: p, Close: p})
		}
		return out
	}
	t := &edgeTrade{Stock: "X", Expiry: exp, StopBelow: 900, LotSize: 1000,
		Legs: []edgeLeg{{Strike: 910, Right: "CE", Lots: 1}, {Strike: 930, Right: "CE", Lots: -2}, {Strike: 940, Right: "CE", Lots: 1}}}
	var legs [][]kite.Candle
	for _, p := range prices {
		legs = append(legs, bars(p))
	}
	return t, bars(spots), legs
}

func TestEdgeReplay(t *testing.T) {
	exp := market.Date{Year: 2026, Month: 12, Day: 29}
	prices := [][]float64{{20, 20, 22, 14, 10}, {12, 12, 13, 8, 6}, {9, 9, 9.5, 6, 5}}

	// 900 exactly is not below; the first trade under it exits, even if the
	// minute closes back above
	start := market.Date{Year: 2026, Month: 12, Day: 16}.At(10, 10)
	tr, spot, legs := edgeFixture(exp, []float64{914, 914, 900, 901, 890}, prices, start)
	spot[3].Low = 899.9
	if err := edgeReplay(tr, start.Add(time.Minute), spot, legs, 0.1, cost.Zero()); err != nil {
		t.Fatal(err)
	}
	// in 20.1 − 2×11.9 + 9.1 = 5.4, out 13.9 − 2×8.1 + 5.9 = 3.6
	if tr.Reason != "stop" || tr.ClosedAt != "2026-12-16 10:13" || math.Abs(tr.Net+1800) > 0.01 {
		t.Errorf("stop: %s at %s net %.2f, want stop at 10:13, -1800", tr.Reason, tr.ClosedAt, tr.Net)
	}

	// never stopped: still open before expiry day 15:00, closed there on it
	tr, spot, legs = edgeFixture(exp, []float64{914, 914, 915, 916, 917}, prices, start)
	if err := edgeReplay(tr, start, spot, legs, 0.1, cost.Zero()); err != nil || tr.ClosedAt != "" {
		t.Errorf("open: closed %q err %v", tr.ClosedAt, err)
	}
	start = exp.At(14, 58)
	tr, spot, legs = edgeFixture(exp, []float64{914, 914, 915, 916, 917}, prices, start)
	if err := edgeReplay(tr, start, spot, legs, 0.1, cost.Zero()); err != nil || tr.Reason != "expiry" || tr.ClosedAt != "2026-12-29 15:00" {
		t.Errorf("expiry: %s at %s err %v", tr.Reason, tr.ClosedAt, err)
	}
}

func TestEdgePayoff(t *testing.T) {
	tr := &edgeTrade{LotSize: 1000, Legs: []edgeLeg{{Strike: 910, Right: "CE", Lots: 1, Entry: 20.8},
		{Strike: 930, Right: "CE", Lots: -2, Entry: 12.5}, {Strike: 940, Right: "CE", Lots: 1, Entry: 9.35}}}
	// the post's own payoff chart: -5,150 / +14,850
	if loss, profit := edgePayoff(tr); math.Abs(loss+5150) > 0.01 || math.Abs(profit-14850) > 0.01 {
		t.Errorf("payoff %.2f %.2f", loss, profit)
	}
	tr.Legs = tr.Legs[1:2]
	if loss, profit := edgePayoff(tr); !math.IsInf(loss, -1) || math.Abs(profit-25000) > 0.01 {
		t.Errorf("naked short: %.2f %.2f", loss, profit)
	}
	for _, tb := range edgeTables([]edgeTrade{{ID: "1", MarkedAt: "x", Legs: tr.Legs}}) {
		if len(tb.Rows) != 1 || len(tb.Rows[0]) != len(tb.Header) {
			t.Errorf("%s: %d rows, want 1 as wide as the header", tb.Tab, len(tb.Rows))
		}
	}
}

func TestEdgeMerge(t *testing.T) {
	exp := market.Date{Year: 2026, Month: 12, Day: 29}
	def := func(id string, stop float64) edgeTrade {
		return edgeTrade{ID: id, Stock: "X", Expiry: exp, StopBelow: stop, Legs: []edgeLeg{{Strike: 910, Right: "CE", Lots: 1}}}
	}
	open, closed := def("1", 900), def("2", 900)
	open.SpotToken, open.Legs[0].Token = 7, 8
	closed.ClosedAt, closed.Net = "2026-12-17 10:00", -5
	trades := []edgeTrade{def("1", 890), def("2", 890), def("3", 890)}
	if _, err := edgeMerge(trades, []edgeTrade{open, closed}); err != nil {
		t.Fatal(err)
	}
	if a := trades[0]; a.StopBelow != 890 || a.SpotToken != 7 || a.Legs[0].Token != 8 {
		t.Errorf("open trade: %+v, want the new stop and the old tokens", a)
	}
	if b := trades[1]; b.Net != -5 || b.StopBelow != 900 {
		t.Errorf("closed trade changed: %+v", b)
	}
	if _, err := edgeMerge([]edgeTrade{def("1", 1), def("1", 1)}, nil); err == nil {
		t.Error("a repeated id passed")
	}
}

func TestEdgeCalendar(t *testing.T) {
	near, far := market.Date{Year: 2026, Month: 12, Day: 29}, market.Date{Year: 2027, Month: 1, Day: 25}
	start := near.At(14, 58)
	tr, spot, legs := edgeFixture(near, []float64{500, 1, 515, 516}, [][]float64{{20, 20, 18, 17}, {1, 1, 1, 1}, {1, 1, 1, 1}}, start)
	tr.ID, tr.StopBelow, tr.Legs[0].Expiry = "1", 0, far
	if _, err := edgeMerge([]edgeTrade{*tr}, nil); err == nil {
		t.Error("two expiries without the post's max loss and profit passed")
	}
	tr.MaxLoss, tr.MaxProfit = 100, 200
	if _, err := edgeMerge([]edgeTrade{*tr}, nil); err != nil {
		t.Error(err)
	}
	// no stop: nothing closes it before 15:00 on the near expiry, the far leg too
	if err := edgeReplay(tr, start, spot, legs, 0.1, cost.Zero()); err != nil || tr.Reason != "expiry" || tr.ClosedAt != "2026-12-29 15:00" {
		t.Errorf("closed %s at %s err %v", tr.Reason, tr.ClosedAt, err)
	}
	row := edgeTables([]edgeTrade{*tr})[0].Rows[0]
	if row[4] != "2026-12-29, 2027-01-25" || row[5] != -100.0 || row[6] != 200.0 || row[7] != "None" {
		t.Errorf("sheet row %v", row)
	}
}

func TestEdgePostedExit(t *testing.T) {
	day := market.Date{Year: 2026, Month: 12, Day: 17}
	start := day.At(9, 40)
	run := func(spot []float64, exit string) (*edgeTrade, error) {
		tr, sc, legs := edgeFixture(market.Date{Year: 2026, Month: 12, Day: 29}, spot, [][]float64{{20, 21, 24, 30}, {10, 10, 10, 10}, {5, 5, 5, 5}}, start)
		tr.ExitAt = exit
		return tr, edgeReplay(tr, start, sc, legs, 0.1, cost.Zero())
	}
	tr, err := run([]float64{915, 915, 915, 915}, "2026-12-17 09:42")
	if err != nil || tr.Reason != "posted exit" || tr.ClosedAt != "2026-12-17 09:42" || math.Abs(tr.Legs[0].Exit-23.9) > 1e-9 {
		t.Errorf("closed %q at %s, leg out %.2f, err %v", tr.Reason, tr.ClosedAt, tr.Legs[0].Exit, err)
	}
	if s := edgeTables([]edgeTrade{*tr})[0].Rows[0][8]; s != "Closed when they said" {
		t.Errorf("sheet status %v", s)
	}
	if tr, err = run([]float64{915, 890, 915, 915}, "2026-12-17 09:42"); err != nil || tr.Reason != "stop" || tr.ClosedAt != "2026-12-17 09:41" {
		t.Errorf("stop before the exit: closed %q at %s, err %v", tr.Reason, tr.ClosedAt, err)
	}
	if _, err = run([]float64{915, 915, 915, 915}, "2026-12-17 09:40"); err == nil {
		t.Error("an exit at the entry passed")
	}
}

func TestEdgeMCX(t *testing.T) {
	exp := market.Date{Year: 2026, Month: 12, Day: 23}
	costs, err := cost.Load("../../configs/costs_mcxopt.yaml")
	if err != nil {
		t.Fatal(err)
	}
	start := exp.At(14, 58)
	mk := func() (*edgeTrade, []kite.Candle, [][]kite.Candle) {
		tr, spot, legs := edgeFixture(exp, []float64{363, 364, 365, 366}, [][]float64{{15, 15, 14, 13}, {7, 7, 7, 6}}, start)
		for i := range spot {
			spot[i].High = spot[i].Close
		}
		tr.Exchange, tr.StopBelow, tr.StopAbove, tr.LotSize = market.MCX, 0, 367, 250
		tr.Legs = []edgeLeg{{Strike: 360, Right: "PE", Lots: 1}, {Strike: 340, Right: "PE", Lots: -1}}
		return tr, spot, legs
	}
	// its expiry day runs past 15:00
	tr, spot, legs := mk()
	if err := edgeReplay(tr, start, spot, legs, 0.1, costs); err != nil || tr.ClosedAt != "" || tr.Charges < 94 || tr.Charges > 110 {
		t.Errorf("closed %q, charges %.2f, err %v; want open and four ₹20 orders plus GST", tr.ClosedAt, tr.Charges, err)
	}
	tr, spot, legs = mk()
	spot[2].High = 367
	if err := edgeReplay(tr, start, spot, legs, 0.1, costs); err != nil || tr.Reason != "stop" || tr.ClosedAt != "2026-12-23 15:00" {
		t.Errorf("a touch of 367: %s at %s err %v", tr.Reason, tr.ClosedAt, err)
	}
}

func TestEdgeStopText(t *testing.T) {
	for _, c := range []struct {
		t    edgeTrade
		want string
	}{{edgeTrade{}, "none"}, {edgeTrade{StopBelow: 900}, "below 900"}, {edgeTrade{StopAbove: 2505, OnFuture: true}, "at or above 2505 (future)"},
		{edgeTrade{StopAbove: 367, Exchange: market.MCX}, "at or above 367 (future)"}} {
		if got := c.t.stopText(); got != c.want {
			t.Errorf("stop %q, want %q", got, c.want)
		}
	}
}

func TestEdgeTheirTable(t *testing.T) {
	pnl := -5.0
	legs := []edgeLeg{{Strike: 100, Right: "CE", Lots: 1, Posted: 2.5}, {Strike: 110, Right: "CE", Lots: -2, Posted: 1}}
	exp := market.Date{Year: 2026, Month: 12, Day: 29}
	tb, err := edgeTheirTable([]edgeTrade{{ID: "1", Expiry: exp, StopBelow: 90, Legs: legs},
		{ID: "2", Expiry: exp, Legs: legs, Theirs: &edgePosted{Exit: "x", Prices: []float64{1, 2}, PnL: &pnl, Why: "w", Stop: "premium"}}})
	if err != nil {
		t.Fatal(err)
	}
	a, b := tb.Rows[0], tb.Rows[1]
	if len(a) != len(tb.Header) || a[2] != "Buy 1 × 100 CE 29 Dec, Sell 2 × 110 CE 29 Dec" || a[5] != "2.5 / 1" || a[6] != "Below 90" || a[7] != "Open" || a[9] != "" {
		t.Error("open:", a)
	}
	if b[6] != "premium" || b[7] != "x" || b[8] != "1 / 2" || b[9] != -5.0 || b[11] != "w" {
		t.Error("closed:", b)
	}
	if _, err := edgeTheirTable([]edgeTrade{{ID: "3", Expiry: exp, Legs: legs, Theirs: &edgePosted{Exit: "x", Prices: []float64{1}}}}); err == nil {
		t.Error("a missing exit price was taken")
	}
}

func TestEdgeLegNotYetTraded(t *testing.T) {
	start := market.Date{Year: 2026, Month: 12, Day: 23}.At(13, 38)
	mk := func(posted float64) (*edgeTrade, error) {
		tr, spot, legs := edgeFixture(market.Date{Year: 2027, Month: 1, Day: 25}, []float64{915, 915, 915}, [][]float64{{20, 20, 20}, {10, 10, 10}, {5, 5, 7}}, start)
		legs[2] = legs[2][2:] // its first trade is two minutes after the entry
		tr.Legs[2].Posted = posted
		return tr, edgeReplay(tr, start, spot, legs, 0.1, cost.Zero())
	}
	tr, err := mk(6)
	if err != nil || !tr.Legs[2].AtPosted || tr.Legs[0].AtPosted || math.Abs(tr.Legs[2].Entry-6.1) > 1e-9 || tr.Legs[2].Last != 7 {
		t.Errorf("legs %+v, err %v", tr.Legs, err)
	}
	if _, err := mk(0); err == nil {
		t.Error("a leg with no trade and no posted price was filled")
	}
}
