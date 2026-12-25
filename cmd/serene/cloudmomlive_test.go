package main

import (
	"testing"
	"time"

	"serene/internal/live"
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
	newYear := market.Date{Year: 2027, Month: time.January, Day: 1}
	holi := market.Date{Year: 2027, Month: time.March, Day: 22}
	d := market.Date{Year: 2026, Month: time.November, Day: 30}
	for _, c := range []struct {
		at          time.Time
		min         int
		close, from string
		ok          bool
	}{
		{d.At(9, 30), 60, "", "", false},
		{d.At(10, 0).Add(20 * time.Second), 60, "10:00", "09:00", true},
		{d.At(15, 42), 60, "15:00", "14:00", true},
		{d.At(23, 10), 60, "23:00", "22:00", true},
		{d.At(23, 50).Add(20 * time.Second), 60, "23:50", "23:00", true}, // the short last candle, 5 min before 23:55
		{d.At(10, 59), 120, "", "", false},
		{d.At(11, 0).Add(20 * time.Second), 120, "11:00", "09:00", true},
		{d.At(12, 30), 120, "11:00", "09:00", true},
		{d.At(23, 10), 120, "23:00", "21:00", true},
		{d.At(23, 50).Add(20 * time.Second), 120, "23:50", "23:00", true},
		{market.Date{Year: 2026, Month: time.July, Day: 1}.At(23, 25), 120, "23:25", "23:00", true}, // US DST
		{newYear.At(16, 56), 60, "16:55", "16:00", true},                                            // morning only
		{newYear.At(16, 56), 120, "16:55", "15:00", true},
		{holi.At(17, 30), 60, "", "", false}, // evening only
		{holi.At(18, 0), 60, "18:00", "17:00", true},
		{holi.At(18, 30), 120, "", "", false},
		{holi.At(19, 0), 120, "19:00", "17:00", true},
	} {
		cl, st, ok := cmBoundary(c.at, c.min)
		if ok != c.ok || ok && (cl.Format("15:04") != c.close || st.Format("15:04") != c.from) {
			t.Errorf("%s %dm: %s %s %v", c.at.Format("15:04"), c.min, cl.Format("15:04"), st.Format("15:04"), ok)
		}
	}
}

func TestCMToSlack(t *testing.T) {
	for _, c := range []struct {
		e    live.MCXEvent
		want bool
	}{
		{live.MCXEvent{Fill: &live.MCXFill{}}, false},
		{live.MCXEvent{Fill: &live.MCXFill{Close: true}}, true},
		{live.MCXEvent{Text: ":bell: *cloudmom_goldm signal: LONG*"}, false},
		{live.MCXEvent{Text: "cloudmom_goldm stop placed: SL sell 1 lot"}, false},
		{live.MCXEvent{Text: ":octagonal_sign: *cloudmom_goldm halted:* rejected"}, true},
	} {
		if got := cmToSlack(c.e); got != c.want {
			t.Errorf("%+v: %v", c.e, got)
		}
	}
}
