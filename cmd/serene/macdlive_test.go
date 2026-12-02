package main

import (
	"testing"
	"time"

	"serene/internal/kite"
	"serene/internal/market"
)

func TestMacdLots(t *testing.T) {
	for _, c := range []struct {
		capital, funds, price float64
		lot                   int64
		atm, itm              int64
	}{
		{300000, 100000, 100, 65, 14, 0},   // whole margin 1L at 103: 14.9 lots
		{300000, 99000, 100, 65, 14, 0},    // 99k at 103: 14.8
		{300000, 300000, 100, 65, 46, 0},   // ₹3L exactly: ATM only
		{300000, 500000, 100, 65, 44, 29},  // ₹5L: ₹3L ATM at 103 = 44.8, ₹2L ITM = 29.9
		{300000, 400000, 100, 65, 44, 14},  // ₹4L: ₹3L ATM, ₹1L ITM = 14.9
		{300000, 700000, 100, 65, 52, 52},  // ₹7L: ₹3.5L each at 103 = 52.3 lots
		{300000, 800000, 100, 65, 59, 59},  // ₹8L: ₹4L each at 103 = 59.7
		{300000, 1000000, 100, 65, 59, 59}, // ₹10L: capped ₹8L, ₹4L each at 103 = 59.7
		{300000, 400000, 5000, 65, 0, 0},
		{300000, 400000, 0, 65, 0, 0},
	} {
		a, i, pad := macdBudgets(c.capital, c.funds)
		if got := macdLots(a, c.price, c.lot, pad); got != c.atm {
			t.Errorf("funds %v price %v: ATM %d lots, want %d", c.funds, c.price, got, c.atm)
		}
		if got := macdLots(i, c.price, c.lot, pad); got != c.itm {
			t.Errorf("funds %v price %v: ITM %d lots, want %d", c.funds, c.price, got, c.itm)
		}
	}
	if macdITM(26000, "CE") != 25900 || macdITM(26000, "PE") != 26100 {
		t.Error("ITM strikes")
	}
}

func TestMacdSlices(t *testing.T) {
	got := macdSlices(46*65, 65) // freeze 1755 = 27 lots
	if len(got) != 2 || got[0] != 1755 || got[1] != 19*65 {
		t.Fatalf("slices %v", got)
	}
	if got := macdSlices(65, 65); len(got) != 1 || got[0] != 65 {
		t.Fatalf("slices %v", got)
	}
}

func TestMacdFirstCross(t *testing.T) {
	d := market.Date{Year: 2026, Month: 11, Day: 30}
	prev := market.Date{Year: 2026, Month: 11, Day: 27}
	var cs []kite.Candle
	add := func(t0 time.Time, n int, f func(i int) float64) {
		for i := range n {
			cs = append(cs, kite.Candle{Time: t0.Add(time.Duration(i) * time.Minute), Close: f(i)})
		}
	}
	add(prev.At(9, 15), 60, func(i int) float64 { return 100 })
	// today: falls until 10:05, then rises; the first cross must come after the start
	add(d.At(9, 15), 120, func(i int) float64 {
		if i < 50 {
			return 100 - float64(i)
		}
		return 50 + 3*float64(i-50)
	})
	i, line, sig := macdFirstCross(cs, d)
	if i < 0 {
		t.Fatal("no cross")
	}
	if cs[i].Time.Before(d.At(macdStartH, macdStartM)) || !(line[i] > sig[i]) || !(line[i-1] <= sig[i-1]) {
		t.Fatalf("bad cross at %s", cs[i].Time)
	}
	// a cross before the start only: none
	cs = cs[:60+40]
	if j, _, _ := macdFirstCross(cs, d); j >= 0 {
		t.Fatalf("cross before the start counted: %s", cs[j].Time)
	}
}
