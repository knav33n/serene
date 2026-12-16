package regime

import (
	"math"
	"strings"
	"testing"

	"serene/internal/market"
)

func dayBar(d market.Date, close float64) market.Bar {
	return market.Bar{Time: d.At(9, 15), Close: market.Rupees(close)}
}

func TestRollingROC(t *testing.T) {
	// Closes on 2025-04-04 (Fri) and 2025-04-07 (Mon); 2026-12-06 is a Sunday,
	// so 2026-12-07 looks back to 2025-04-07 and 2026-12-05 to 2025-04-04.
	bars := []market.Bar{
		dayBar(market.Date{Year: 2025, Month: 4, Day: 4}, 100),
		dayBar(market.Date{Year: 2025, Month: 4, Day: 7}, 80),
		dayBar(market.Date{Year: 2026, Month: 12, Day: 5}, 120),
		dayBar(market.Date{Year: 2026, Month: 12, Day: 6}, 120),
		dayBar(market.Date{Year: 2026, Month: 12, Day: 7}, 120),
	}
	got := RollingROC(bars, 20)
	if !math.IsNaN(got[0]) || !math.IsNaN(got[1]) {
		t.Fatalf("old bars: %v", got[:2])
	}
	for i, want := range map[int]float64{2: 20, 3: 20, 4: 50} {
		if math.Abs(got[i]-want) > 1e-9 {
			t.Errorf("bar %d: %v, want %v", i, got[i], want)
		}
	}
}

func TestROCHint(t *testing.T) {
	for _, c := range []struct {
		l    ROCLevels
		roc  float64
		want string
	}{
		{NiftyROC, 10, "buy"}, {NiftyROC, 10.1, ""}, {NiftyROC, 35, "book profit"},
		{SmallROC, 5, "buy"}, {SmallROC, -3, "buy"}, {SmallROC, 32, ""}, {SmallROC, 96, "book profit"},
	} {
		if h := c.l.Hint(c.roc); (c.want == "" && h != "") || !strings.Contains(h, c.want) {
			t.Errorf("%s %v: %q, want %q", c.l.Name, c.roc, h, c.want)
		}
	}
}

func TestNearBottom(t *testing.T) {
	for roc, want := range map[float64]bool{-3: true, 5: true, 10: true, 10.01: false, 36: false} {
		if got := NiftyROC.NearBottom(roc); got != want {
			t.Errorf("NearBottom(%g) = %v, want %v", roc, got, want)
		}
	}
}
