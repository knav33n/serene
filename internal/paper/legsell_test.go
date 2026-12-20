package paper

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"serene/internal/market"
)

var (
	lsDay  = market.Date{Year: 2026, Month: time.December, Day: 24} // Friday the 25th is a holiday
	lsNext = market.Date{Year: 2026, Month: time.December, Day: 28}
)

func lsBar(d market.Date, h, m int, open, close float64) FlyBar {
	return FlyBar{Time: d.At(h, m), Open: open, Close: close}
}

func lsPass(d market.Date, h, m int) time.Time { return d.At(h, m).Add(12 * time.Second) }

func TestLegSellStop(t *testing.T) {
	c := DefaultLegSell()
	l := LegSellLeg{Right: market.Call, Ref: 100, State: LegSellWaiting}
	bars := []FlyBar{lsBar(lsDay, 9, 30, 100, 97.5), lsBar(lsDay, 9, 31, 97, 96.9), lsBar(lsDay, 9, 32, 96.5, 96)}
	if StepLegSell(c, lsDay, &l, lsPass(lsDay, 9, 31), bars, 97, 97.2) {
		t.Fatal("sold before a 3% fall")
	}
	if StepLegSell(c, lsDay, &l, lsPass(lsDay, 9, 32), bars, 0, 96.6) || l.State != LegSellWaiting {
		t.Fatal("sold without a bid")
	}
	if !StepLegSell(c, lsDay, &l, lsPass(lsDay, 9, 32), bars, 96.4, 96.6) || l.Sold != 96.4 || l.SoldModel != 96.5 {
		t.Fatalf("not sold at the bid: %+v", l)
	}
	bars = append(bars, lsBar(lsDay, 9, 33, 96, 125.3), lsBar(lsDay, 9, 34, 125.5, 126), lsBar(lsDay, 9, 35, 127, 90))
	if StepLegSell(c, lsDay, &l, lsPass(lsDay, 9, 34), bars, 125, 126) {
		t.Fatal("stopped below 30%")
	}
	if !StepLegSell(c, lsDay, &l, lsPass(lsDay, 9, 35), bars, 127, 127.5) || l.Exit != 127.5 || l.ExitModel != 127 || l.Reason != LegSellStop {
		t.Fatalf("not stopped: %+v", l)
	}
}

func TestLegSellOvernight(t *testing.T) {
	c := DefaultLegSell()
	open := LegSellLeg{State: LegSellOpen, SellBar: lsDay.At(9, 40), SoldAt: lsPass(lsDay, 9, 41), Sold: 100, SoldModel: 100, StopAt: 130}
	l := open
	bars := []FlyBar{lsBar(lsDay, 15, 39, 80, 80), lsBar(lsNext, 9, 15, 85, 129), lsBar(lsNext, 9, 24, 70, 71), lsBar(lsNext, 9, 25, 72, 72)}
	if StepLegSell(c, lsDay, &l, lsPass(lsNext, 9, 24), bars, 69, 70) {
		t.Fatal("closed before 09:25")
	}
	if !StepLegSell(c, lsDay, &l, lsPass(lsNext, 9, 25), bars, 71, 72.5) || l.Reason != LegSellTime || l.Exit != 72.5 || l.ExitModel != 72 {
		t.Fatalf("not closed at 09:25: %+v", l)
	}
	// a stop on the day's last bar is bought back at the next open
	l = open
	bars = []FlyBar{lsBar(lsDay, 15, 39, 120, 131), lsBar(lsNext, 9, 15, 150, 155)}
	if StepLegSell(c, lsDay, &l, lsPass(lsDay, 15, 40), bars[:1], 130, 131) {
		t.Fatal("bought back after the close")
	}
	if !StepLegSell(c, lsDay, &l, lsPass(lsNext, 9, 15), bars, 149, 151) || l.Reason != LegSellStop || l.ExitModel != 150 {
		t.Fatalf("not stopped at the open: %+v", l)
	}
	// passes lost until after 09:25: a later rise isn't what closes it
	l = open
	bars = []FlyBar{lsBar(lsNext, 9, 25, 90, 90), lsBar(lsNext, 9, 40, 140, 140)}
	if !StepLegSell(c, lsDay, &l, lsPass(lsNext, 9, 45), bars, 139, 141) || l.Reason != LegSellTime || l.ExitModel != 90 {
		t.Fatalf("late 09:25 exit: %+v", l)
	}
}

func TestLegSellUnsold(t *testing.T) {
	c := DefaultLegSell()
	l := LegSellLeg{Ref: 100, State: LegSellWaiting}
	bars := []FlyBar{lsBar(lsDay, 15, 27, 99, 99), lsBar(lsDay, 15, 28, 90, 90)}
	StepLegSell(c, lsDay, &l, lsPass(lsDay, 15, 28), bars, 90, 91)
	if l.State != LegSellWaiting {
		t.Fatalf("gave up early: %+v", l)
	}
	if StepLegSell(c, lsDay, &l, lsPass(lsDay, 15, 29), bars, 90, 91) || l.State != LegSellUnsold {
		t.Fatalf("a 15:28 bar sold it: %+v", l)
	}
}

func TestLegSellPickAndLots(t *testing.T) {
	c := DefaultLegSell()
	for _, x := range []struct {
		a, b float64
		want bool
	}{{128, 89.9, true}, {95, 106, true}, {85, 140, true}, {105, 95, false}} {
		if got := c.Better(26100, x.a, 26000, x.b); got != x.want {
			t.Errorf("Better(%v, %v) = %v", x.a, x.b, got)
		}
	}
	if c.Lots(75) != 1 || c.Lots(65) != 1 || c.Lots(50) != 2 || c.Lots(25) != 4 {
		t.Error("lots")
	}
}

// TestLegSellBacktest replays backtest101's legs when LEGSELL_FIXTURE names its
// export: filling at each minute's open must give the backtest's trades.
func TestLegSellBacktest(t *testing.T) {
	path := os.Getenv("LEGSELL_FIXTURE")
	if path == "" {
		t.Skip("LEGSELL_FIXTURE not set")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var legs []struct {
		Day, Next   market.Date
		Ref         float64
		Open, Close []float64
		Want        []float64 // sale minute, price, exit minute, price, stopped; none when not sold
	}
	if err := json.Unmarshal(b, &legs); err != nil {
		t.Fatal(err)
	}
	c, sold, stops := DefaultLegSell(), 0, 0
	for _, x := range legs {
		var bars []FlyBar
		for i := range x.Open {
			at := x.Day.At(9, 30).Add(time.Duration(i) * time.Minute)
			if i >= 360 {
				at = x.Next.At(9, 15).Add(time.Duration(i-360) * time.Minute)
			}
			bars = append(bars, FlyBar{Time: at, Open: x.Open[i], Close: x.Close[i]})
		}
		l := LegSellLeg{Ref: x.Ref, State: LegSellWaiting}
		got := []float64{}
		for i := 1; i < len(bars) && l.Working(); i++ {
			was := l.State
			if StepLegSell(c, x.Day, &l, bars[i].Time.Add(12*time.Second), bars[:i+1], bars[i].Open, bars[i].Open) {
				p := l.Sold
				if was == LegSellOpen {
					p = l.Exit
				}
				got = append(got, float64(i), p)
				if (was == LegSellOpen && l.ExitModel != p) || (was == LegSellWaiting && l.SoldModel != p) {
					t.Fatalf("%s: model price %+v", x.Day, l)
				}
			}
		}
		if len(got) == 4 {
			sold++
			s := 0.0
			if l.Reason == LegSellStop {
				s = 1
				stops++
			}
			got = append(got, s)
		}
		if len(got) != len(x.Want) {
			t.Fatalf("%s ref %v: got %v, want %v", x.Day, x.Ref, got, x.Want)
		}
		for i := range got {
			if got[i] != x.Want[i] {
				t.Fatalf("%s ref %v: got %v, want %v", x.Day, x.Ref, got, x.Want)
			}
		}
	}
	t.Logf("%d legs match: %d sold, %d stopped", len(legs), sold, stops)
}
