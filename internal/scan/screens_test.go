package scan

import "testing"

func flat(n int, c, v float64) Hist {
	h := make(Hist, n)
	for i := range h {
		h[i] = Day{Close: c, Volume: v}
	}
	return h
}

func TestSTBUsesLaggedHighAndPartialBar(t *testing.T) {
	h := flat(130, 100, 1000)
	// The 120-day window is t-125..t-6, so a spike at t-3 (inside the 5-day
	// max) must not raise the bar it is compared with.
	h[len(h)-3].Close = 104
	if ok, _ := STB(h, Partial{LTP: 105, Volume: 2000}); ok {
		t.Fatal("105 is not 5% above 100")
	}
	if ok, s := STB(h, Partial{LTP: 105.5, Volume: 2000}); !ok || s < 0.054 || s > 0.056 {
		t.Fatalf("105.5 with volume above the 5-day SMA should pass, got %v %.4f", ok, s)
	}
	// The SMA includes today: 1000×4 + 1000 = 5000 / 5 = 1000, not above.
	if ok, _ := STB(h, Partial{LTP: 106, Volume: 1000}); ok {
		t.Fatal("volume equal to the SMA that includes it must fail")
	}
	// A high 6 days ago is inside the 120-day window and blocks the breakout.
	h[len(h)-6].Close = 103
	if ok, _ := STB(h, Partial{LTP: 108, Volume: 2000}); ok {
		t.Fatal("108 is not 5% above 103")
	}
	// Must close above yesterday.
	h2 := flat(130, 100, 1000)
	h2[len(h2)-1].Close = 110
	if ok, _ := STB(h2, Partial{LTP: 109, Volume: 2000}); ok {
		t.Fatal("down on the day must fail")
	}
	if ok, _ := STB(flat(124, 100, 1000), Partial{LTP: 200, Volume: 9e9}); ok {
		t.Fatal("needs 125 earlier days")
	}
}

func TestVSIncludesTodayInSMA(t *testing.T) {
	h := flat(30, 100, 1000)
	// 19 × 1000 = 19000. v > 5 × (v + 19000)/20 ⇔ 3v > 19000 ⇔ v > 6333.3.
	if ok, _ := VS(h, Partial{LTP: 100, Volume: 6333}); ok {
		t.Fatal("6333 is below the threshold")
	}
	ok, r := VS(h, Partial{LTP: 100, Volume: 6400})
	if !ok || r <= 5 {
		t.Fatalf("6400 should pass, ratio %.3f", r)
	}
}

func TestOpenLowHigh(t *testing.T) {
	cases := []struct {
		o       Open
		low, hi bool
	}{
		{Open{100, 103, 100, 102}, true, false},
		{Open{100, 103, 99.95, 102}, false, false}, // low broke the open
		{Open{100, 103, 100, 100}, false, false},   // back at the open
		{Open{100, 100, 97, 98}, false, true},
		{Open{100, 100, 100, 100}, false, false},
	}
	for _, c := range cases {
		if OpenLow(c.o) != c.low || OpenHigh(c.o) != c.hi {
			t.Errorf("%+v: OpenLow %v OpenHigh %v, want %v %v", c.o, OpenLow(c.o), OpenHigh(c.o), c.low, c.hi)
		}
	}
}

func TestClosePeak(t *testing.T) {
	if ok, b := ClosePeak(99.9, 100, 0.002); !ok || b < 0.0009 || b > 0.0011 {
		t.Errorf("99.9 vs 100: %v %v", ok, b)
	}
	if ok, _ := ClosePeak(99.7, 100, 0.002); ok {
		t.Error("99.7 vs 100 is 0.3% below")
	}
}
