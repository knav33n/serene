package levels

import (
	"math"
	"testing"
	"time"

	"serene/internal/market"
)

func TestCounts(t *testing.T) {
	z := Zone{Members: []Level{
		{Method: MSwing, TF: TFW, Source: "L1"},
		{Method: MPWL, TF: TFW, Source: "L1"}, // the same low again
		{Method: MSwing, TF: TFD, Source: "L1"},
		{Method: MSwing, TF: TFD, Source: "L2"},
		{Method: MFib, TF: TF4h, Source: "fib"},
		{Method: MPOC, TF: TFD, Source: "vp1"},
		{Method: MHVN, TF: TF1h, Source: "vp1"},
		{Method: MSwing, TF: TF15m, Source: "L3"},
		{Method: MPsych, Source: "psych:100"},
	}}
	if got, want := z.Counts(), (Counts{W: 1, D: 3, H4: 1, H1: 1, Swing: 3, Fib: 1, VolProfile: 1}); got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

// ramp is n daily bars from 2026-01-01 growing by r a day.
func ramp(n int, r float64) []Bar {
	out := make([]Bar, n)
	p := 100.0
	for i := range out {
		out[i] = Bar{Time: time.Date(2026, 1, 1+i, 0, 0, 0, 0, market.IST), Open: p, High: p * 1.01, Low: p * 0.99, Close: p}
		p *= 1 + r
	}
	return out
}

func TestBasketTrend(t *testing.T) {
	up, down := ramp(100, 0.005), ramp(100, -0.005)
	if got := BasketTrend(NSE, [][]Bar{down, down, down}).AtReturn(0); got != Bearish {
		t.Errorf("falling basket: %q", got)
	}
	tr := BasketTrend(NSE, [][]Bar{up, up, up[60:]})
	if got := tr.AtReturn(0); got != Bullish {
		t.Errorf("rising basket: %q", got)
	}
	if got := tr.AtReturn(-0.06); got != Neutral { // below the fast EMA today, the EMAs still up
		t.Errorf("rising basket down 6%% today: %q", got)
	}
	if got := BasketTrend(NSE, [][]Bar{up, up}).AtReturn(0); got != "" {
		t.Errorf("two peers: %q", got)
	}
	if got := NewTrend(make([]float64, 49)).At(1); got != "" {
		t.Errorf("49 days: %q", got)
	}
}

func TestRegime(t *testing.T) {
	for adx, want := range map[float64]string{30: Trending, 25: Trending, 22: Transitional, 19: Ranging} {
		if got := Regime(adx); got != want {
			t.Errorf("%g: %q", adx, got)
		}
	}
	if Regime(ADX(ramp(10, 0.01), ContextADX)) != "" || Regime(ADX(nil, ContextADX)) != "" {
		t.Error("too few bars should be unknown")
	}
	if Regime(ADX(ramp(80, 0.01), ContextADX)) != Trending {
		t.Error("a steady rise should be Trending")
	}
}

func TestRelVolume(t *testing.T) {
	var m15 []Bar
	for d := 1; d <= 25; d++ {
		v := 100.0
		if d <= 5 {
			v = 1e6 // over 20 sessions back
		}
		for i := range 4 {
			m15 = append(m15, Bar{Time: time.Date(2026, 6, d, 9, 15+15*i, 0, 0, market.IST), Volume: v})
		}
	}
	today := time.Date(2026, 6, 26, 9, 15, 0, 0, market.IST)
	m15 = append(m15, Bar{Time: today, Volume: 5e6}) // today's own bar doesn't count
	if got := RelVolume(NSE, m15, 300, today.Add(30*time.Minute)); math.Abs(got-1.5) > 1e-9 {
		t.Errorf("at 09:45: %v, want 1.5", got)
	}
	if got := RelVolume(NSE, m15, 300, today.Add(22*time.Minute+30*time.Second)); math.Abs(got-2) > 1e-9 {
		t.Errorf("at 09:37:30: %v, want 2", got)
	}
	if !math.IsNaN(RelVolume(NSE, m15, 0, today.Add(time.Hour))) || !math.IsNaN(RelVolume(NSE, nil, 5, today)) {
		t.Error("no volume or no history should be unknown")
	}
}
