package paper

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"serene/internal/market"
)

// flySim drives StepFly a minute at a time: the future sits at 26000 in the
// range (25980–26020) unless path says otherwise.
type flySim struct {
	s    FlyState
	bars []FlyBar
	evs  []FlyEvent
	path func(m int) float64
	pcr  func(m int) float64
	bad  map[int]string // minute → key with no quote
	px   func(m int, strike float64, right string) float64
}

func flyTime(m int) time.Time { return time.Date(2026, 12, 14, m/60, m%60, 5, 0, market.IST) }

func (x *flySim) run(from, to int) {
	free := func(float64, string, string, int64, float64, time.Time) (float64, error) { return 10, nil }
	for m := from; m <= to; m++ {
		if m > 9*60+15 {
			p := x.path(m - 1)
			hi, lo := p+1, p-1
			if m-1 < 9*60+45 {
				hi, lo = 26020, 25980
			}
			x.bars = append(x.bars, FlyBar{Time: flyTime(m - 1).Truncate(time.Minute), Open: p, High: hi, Low: lo, Close: p, Volume: 100})
		}
		q := map[string]FlyQuote{}
		for k := 24950.0; k <= 27050; k += 50 {
			for _, r := range []string{"CE", "PE"} {
				oi := 1000.0
				if r == "PE" {
					oi *= x.pcr(m)
				}
				p := 100.0
				if x.px != nil {
					p = x.px(m, k, r)
				}
				q[FlyKey(k, r)] = FlyQuote{p, p + 1, p, oi}
			}
		}
		delete(q, x.bad[m])
		t := FlyTick{Now: flyTime(m), Spot: x.path(m), Quotes: q, Bars: append([]FlyBar(nil), x.bars...)}
		x.evs = append(x.evs, StepFly(DefaultFly(), &x.s, t, free)...)
	}
}

func newFlySim(path func(m int) float64, up bool) *flySim {
	return &flySim{s: FlyState{Qty: 650}, path: path, bad: map[int]string{}, pcr: func(m int) float64 {
		if up {
			return 1 + float64(m)/1000
		}
		return 2 - float64(m)/1000
	}}
}

func (x *flySim) kinds() string {
	var out []string
	for _, e := range x.evs {
		out = append(out, e.Kind)
	}
	return strings.Join(out, " ")
}

// between is 26050 for minutes [a, b), else 26000.
func between(a, b int, p float64) func(int) float64 {
	return func(m int) float64 {
		if m >= a && m < b {
			return p
		}
		return 26000
	}
}

const flyOpen = 9*60 + 15

func TestFlyNineMinutesIsAPoke(t *testing.T) {
	x := newFlySim(between(600, 609, 26050), true)
	x.run(flyOpen, 15*60)
	if got := x.kinds(); got != "entry range poke exit exit" {
		t.Fatal(got)
	}
	if x.s.Strike != 26000 || len(x.s.Rules.Legs) != 0 || len(x.s.Rules.Fills) != 8 {
		t.Fatalf("%+v", x.s.Rules)
	}
	// 4 sold at 100 and bought at 101, each way: −1 × 650 × 4, and 8 × ₹10
	if x.s.Plain.Net() != -2680 || !x.s.Over() {
		t.Fatalf("net %v over %v", x.s.Plain.Net(), x.s.Over())
	}
}

func TestFlyTenMinutesAdjustsThenFlips(t *testing.T) {
	x := newFlySim(func(m int) float64 {
		switch {
		case m >= 600 && m < 660:
			return 26050
		case m >= 660 && m < 720:
			return 25900
		case m >= 720 && m < 840:
			return 26090
		}
		return 26000
	}, true)
	x.pcr = func(m int) float64 {
		if m >= 640 && m < 720 {
			return 2 - float64(m)/1000
		}
		return 1 + float64(m)/1000
	}
	x.run(flyOpen, 609)
	if x.s.Side != 0 {
		t.Fatal("nine closed bars must not adjust")
	}
	x.run(610, 659)
	if x.s.Side != 1 || len(x.s.Adjusts) != 1 || !x.s.Adjusts[0].Time.Equal(flyTime(610)) {
		t.Fatalf("%+v", x.s.Adjusts)
	}
	for _, l := range x.s.Rules.Legs {
		if l.Right != "PE" {
			t.Fatalf("call side still held: %+v", x.s.Rules.Legs)
		}
	}
	if len(x.s.Plain.Legs) != 4 {
		t.Fatal("the plain fly must not adjust")
	}
	x.run(660, 719)
	if x.s.Side != -1 || len(x.s.Rules.Legs) != 2 || x.s.Rules.Legs[0] != (FlyLeg{25900, "CE", -650}) || x.s.Rules.Legs[1] != (FlyLeg{26300, "CE", 650}) {
		t.Fatalf("side %d legs %+v", x.s.Side, x.s.Rules.Legs)
	}
	x.run(720, 900)
	if len(x.s.Adjusts) != 2 {
		t.Fatalf("a third adjustment: %+v", x.s.Adjusts)
	}
}

func TestFlyLastAdjust(t *testing.T) {
	for start, want := range map[int]int{14*60 + 20: 1, 14*60 + 21: 0} { // confirmed at 14:30, 14:31
		x := newFlySim(between(start, 900, 26050), true)
		x.run(flyOpen, 900)
		if len(x.s.Adjusts) != want {
			t.Fatalf("break at %d: %d adjustments, want %d", start, len(x.s.Adjusts), want)
		}
	}
}

func TestFlyNeedsPCR(t *testing.T) {
	x := newFlySim(between(600, 900, 26050), false)
	x.run(flyOpen, 900)
	if got := x.kinds(); got != "entry range held exit exit" {
		t.Fatal(got)
	}
}

func TestFlyStop(t *testing.T) {
	x := newFlySim(between(0, 0, 0), true)
	x.px = func(m int, k float64, r string) float64 { // shorts up 40 points at 11:00: 40 × 650 = ₹26,000
		if m >= 660 && k == 26000 && r == "CE" {
			return 140
		}
		return 100
	}
	x.run(flyOpen, 900)
	if x.s.Rules.Closed != "stop" || x.s.Plain.Closed != "15:00" || x.s.Rules.Net() > -24000 {
		t.Fatalf("%+v", x.s.Rules)
	}
}

func TestFlyMissingQuotes(t *testing.T) {
	x := newFlySim(between(0, 0, 0), true)
	x.bad[562] = "25600PE"
	x.bad[900] = "26400CE"
	x.run(flyOpen, 562)
	if x.s.Entered || len(x.s.Rules.Fills) != 0 {
		t.Fatal("filled without every quote")
	}
	x.run(563, 900)
	if !x.s.Entered || x.s.Over() || len(x.s.Rules.Legs) != 4 {
		t.Fatalf("%+v", x.s.Rules)
	}
	x.run(901, 901)
	if !x.s.Over() {
		t.Fatal("not retried")
	}
	y := newFlySim(between(0, 0, 0), true)
	y.run(570, 600)
	if y.kinds() != "skip" {
		t.Fatal(y.kinds())
	}
}

func TestFlyRestart(t *testing.T) {
	a, b := newFlySim(between(600, 900, 26050), true), newFlySim(between(600, 900, 26050), true)
	a.run(flyOpen, 900)
	b.run(flyOpen, 605)
	j, _ := json.Marshal(b.s)
	b.s = FlyState{}
	if err := json.Unmarshal(j, &b.s); err != nil {
		t.Fatal(err)
	}
	b.run(606, 900)
	if a.s.Rules.Net() != b.s.Rules.Net() || len(b.s.Adjusts) != 1 {
		t.Fatalf("%v %v", a.s.Rules.Net(), b.s.Rules.Net())
	}
}

func TestFlyExpiry(t *testing.T) {
	d := func(s string) market.Date { x, _ := market.ParseDate(s); return x }
	es := []market.Date{d("2026-12-15"), d("2026-12-22")}
	if FlyExpiry(d("2026-12-14"), es) != es[0] || FlyExpiry(d("2026-12-15"), es) != es[1] {
		t.Fatal("wrong expiry")
	}
}

func TestFlyRupees(t *testing.T) {
	for v, want := range map[float64]string{-59572: "−₹59,572", 1234567: "+₹12,34,567", 5: "+₹5"} {
		if got := FlyRupees(v); got != want {
			t.Fatal(got)
		}
	}
}
