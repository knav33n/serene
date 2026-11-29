package main

import (
	"testing"
	"time"

	"serene/internal/market"
)

func TestMCXCloseFollowsUSDST(t *testing.T) {
	if c := mcxClose(market.Date{Year: 2026, Month: time.November, Day: 30}); c.Hour() != 23 || c.Minute() != 55 {
		t.Fatal(c)
	}
	if c := mcxClose(market.Date{Year: 2026, Month: time.July, Day: 1}); c.Hour() != 23 || c.Minute() != 30 {
		t.Fatal(c)
	}
}

func TestCMBoundary(t *testing.T) {
	d := market.Date{Year: 2026, Month: time.November, Day: 30}
	for _, c := range []struct {
		at          time.Time
		close, from string
		ok          bool
	}{
		{d.At(9, 30), "", "", false},
		{d.At(10, 0).Add(20 * time.Second), "10:00", "09:00", true},
		{d.At(15, 42), "15:00", "14:00", true},
		{d.At(23, 10), "23:00", "22:00", true},
		{d.At(23, 50).Add(20 * time.Second), "23:50", "23:00", true}, // the short last candle, 5 min before 23:55
	} {
		cl, st, ok := cmBoundary(c.at)
		if ok != c.ok || ok && (cl.Format("15:04") != c.close || st.Format("15:04") != c.from) {
			t.Errorf("%s: %s %s %v", c.at.Format("15:04"), cl.Format("15:04"), st.Format("15:04"), ok)
		}
	}
}
