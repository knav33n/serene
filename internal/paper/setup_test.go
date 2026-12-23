package paper

import (
	"testing"
	"time"

	"serene/internal/depth"
	"serene/internal/market"
)

// setupDay plays a flat five minutes, then a book that meets every condition
// in direction dir, then the mids given, one a second.
func setupDay(t *testing.T, rules SetupConfig, dir int64, mids ...int64) *Setup {
	t.Helper()
	s := NewSetup(rules, "fyers")
	var ce, pe depth.Flow
	s.AddLeg("CE", "CE", market.Call, 65)
	s.AddLeg("PE", "PE", market.Put, 65)
	s.SetFlow("CE", &ce)
	s.SetFlow("PE", &pe)
	now, vol := at(10, 0, 0), int64(1000)
	step := func(mid, heavy, light int64) {
		now, vol = now.Add(time.Second), vol+65
		bq, aq := heavy, light
		if dir < 0 {
			bq, aq = light, heavy
		}
		b := book(mid-2, bq, mid+3, aq)
		ce.Update(b, mid+3*dir, vol, float64(10000-100*dir), now)
		s.Update("PE", book(8000, 100, 8005, 100), now)
		s.Update("CE", b, now)
	}
	for i := range int64(400) {
		step(10000, 100+i%2, 100) // small changes, so OFI has a deviation
	}
	step(10000, 5000, 100)
	for _, m := range mids {
		step(m, 5000, 100)
	}
	return s
}

func TestSetupBreakout(t *testing.T) {
	r := BreakoutSetup()
	if s := setupDay(t, r, 1, 10000, 10000); s.Seen == 0 || len(s.Open()) != 0 {
		t.Fatalf("before a breakout: seen %d, open %v", s.Seen, s.Open())
	}
	if o := setupDay(t, r, 1, 10000, 10020).Open(); len(o) != 1 || o[0].Leg != "CE" || o[0].Buy != 10023 {
		t.Fatalf("buy setup: %+v", o)
	}
	// A breakdown on the CE buys the PE.
	if o := setupDay(t, r, -1, 10000, 9980).Open(); len(o) != 1 || o[0].Leg != "PE" || o[0].Buy != 8005 {
		t.Fatalf("sell setup: %+v", o)
	}
}

func TestSetupRetest(t *testing.T) {
	r := DefaultSetup()
	r.Breakout = false
	if o := setupDay(t, r, 1, 10020, 10060, 10080).Open(); len(o) != 0 {
		t.Fatalf("no retest yet: %+v", o)
	}
	if o := setupDay(t, r, 1, 10020, 10060, 10010, 10060).Open(); len(o) != 1 || o[0].Leg != "CE" {
		t.Fatalf("retest held: %+v", o)
	}
	if o := setupDay(t, r, 1, 10020, 10060, 9890, 9950).Open(); len(o) != 0 {
		t.Fatalf("failed retest: %+v", o)
	}
}
