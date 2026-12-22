package paper

import (
	"math"
	"testing"
	"time"

	"serene/internal/market"
)

func TestOFlowExpiry(t *testing.T) {
	d := func(s string) market.Date { v, _ := market.ParseDate(s); return v }
	exps := []market.Date{d("2027-01-26"), d("2026-12-29"), d("2027-02-23")}
	if e, _ := OFlowExpiry(exps, d("2026-12-23")); e != d("2026-12-29") {
		t.Fatal(e)
	}
	if e, _ := OFlowExpiry(exps, d("2026-12-29")); e != d("2027-01-26") { // expiry day rolls
		t.Fatal(e)
	}
	if _, ok := OFlowExpiry(nil, d("2026-12-23")); ok {
		t.Fatal("no expiries")
	}
}

func TestOFlowStrikes(t *testing.T) {
	strikes := []float64{1300, 1280, 1260, 1250, 1240, 1220}
	for _, c := range []struct {
		price       float64
		long, short float64
		ok          bool
	}{
		{1262, 1260, 1250, true},
		{1255, 1260, 1250, true}, // halfway: the higher
		{1251, 1250, 1240, true},
		{1225, 1220, 0, false}, // nothing below
		{1290, 1300, 1280, true},
	} {
		l, s, ok := OFlowStrikes(strikes, c.price)
		if ok != c.ok || (ok && (l != c.long || s != c.short)) {
			t.Errorf("%.0f: %.0f/%.0f %v, want %.0f/%.0f %v", c.price, l, s, ok, c.long, c.short, c.ok)
		}
	}
}

func TestStepOFlow(t *testing.T) {
	c := DefaultOFlow()
	at := time.Date(2026, 12, 23, 9, 21, 40, 0, market.IST)
	s := &OFlowSpread{Lot: 500, Lots: 1, State: OFlowWaiting}
	if StepOFlow(c, s, c.Rank+1, at, OFlowQuote{Ask: 0}, OFlowQuote{Bid: 5}) || s.State != OFlowWaiting {
		t.Fatal("entered with no ask")
	}
	if !StepOFlow(c, s, c.Rank+1, at, OFlowQuote{Bid: 11.8, Ask: 12, Last: 11.9}, OFlowQuote{Bid: 7, Ask: 7.2, Last: 7.1}) || s.State != OFlowOpen {
		t.Fatal("not entered")
	}
	if s.Debit() != 2500 || math.Abs(s.Mark+200) > 1e-6 {
		t.Fatalf("debit %v mark %v", s.Debit(), s.Mark)
	}
	StepOFlow(c, s, 12*60, at, OFlowQuote{Bid: 9, Ask: 9.2}, OFlowQuote{Bid: 6, Ask: 6.2})
	if math.Abs(s.Worst+1100) > 1e-6 {
		t.Fatalf("worst %v", s.Worst)
	}
	// 15:15 with no ask on the short put waits, then takes the last price at 15:25
	if StepOFlow(c, s, c.Exit, at, OFlowQuote{Bid: 20, Ask: 20.5}, OFlowQuote{Last: 9}) {
		t.Fatal("closed with no ask")
	}
	if !StepOFlow(c, s, c.ExitBy, at, OFlowQuote{Bid: 20, Ask: 20.5}, OFlowQuote{Last: 9}) || s.State != OFlowClosed {
		t.Fatal("not closed")
	}
	if want := ((20 - 12) + (7 - 9.0)) * 500; math.Abs(s.Mark-want) > 1e-6 || s.Best != s.Mark {
		t.Fatalf("mark %v best %v want %v", s.Mark, s.Best, want)
	}

	m := &OFlowSpread{Lot: 100, Lots: 1, State: OFlowWaiting}
	if !StepOFlow(c, m, c.EnterBy, at, OFlowQuote{}, OFlowQuote{}) || m.State != OFlowMissed {
		t.Fatal("should give up at 09:30")
	}
}
