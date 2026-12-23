package paper

import (
	"testing"
	"time"

	"serene/internal/depth"
	"serene/internal/market"
)

func book(bid, bidQ, ask, askQ int64) depth.Book {
	return depth.Book{Bids: []depth.Level{{Price: bid, Qty: bidQ}}, Asks: []depth.Level{{Price: ask, Qty: askQ}}}
}

var imbDay = time.Date(2026, 12, 3, 0, 0, 0, 0, market.IST)

func at(h, m, s int) time.Time {
	return imbDay.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute + time.Duration(s)*time.Second)
}

func TestOBIEntryNeedsHold(t *testing.T) {
	s := NewImb(DefaultImb(OBI), "fyers")
	s.AddLeg("CE", "NIFTY 25800 CE", market.Call, 65)
	// OBI 0.5 from 10:00:00; at 10:00:29 not yet, 10:00:30 buys at the ask.
	if _, o := s.Update("CE", book(10000, 300, 10005, 100), at(10, 0, 0)); o != nil {
		t.Fatal("entered at once")
	}
	if _, o := s.Update("CE", book(10000, 300, 10005, 100), at(10, 0, 29)); o != nil {
		t.Fatal("entered before 30 s")
	}
	_, o := s.Update("CE", book(10000, 300, 10005, 100), at(10, 0, 30))
	if o == nil || o.Buy != 10005 || o.Lot != 65 || o.Signal != 0.5 {
		t.Fatalf("entry %+v", o)
	}
	// +5% of 100.05 = 105.0525: a bid of 105.05 isn't there, 105.06 is.
	if c, _ := s.Update("CE", book(10505, 300, 10510, 100), at(10, 1, 0)); len(c) != 0 {
		t.Fatal("target too early")
	}
	c, _ := s.Update("CE", book(10506, 300, 10510, 100), at(10, 1, 1))
	if len(c) != 1 || c[0].Why != "target" || c[0].Sell != 10506 || c[0].Gross() != (10506-10005)*65 {
		t.Fatalf("exit %+v", c)
	}
}

func TestOBIBreakResetsHold(t *testing.T) {
	s := NewImb(DefaultImb(OBI), "fyers")
	s.AddLeg("CE", "CE", market.Call, 65)
	s.Update("CE", book(10000, 300, 10005, 100), at(10, 0, 0))
	s.Update("CE", book(10000, 100, 10005, 100), at(10, 0, 20)) // OBI 0
	s.Update("CE", book(10000, 300, 10005, 100), at(10, 0, 21))
	if _, o := s.Update("CE", book(10000, 300, 10005, 100), at(10, 0, 40)); o != nil {
		t.Fatal("hold not reset by the break")
	}
	if _, o := s.Update("CE", book(10000, 300, 10005, 100), at(10, 0, 51)); o == nil {
		t.Fatal("no entry after a fresh 30 s")
	}
}

func TestEntryRules(t *testing.T) {
	s := NewImb(DefaultImb(OBI), "fyers")
	s.AddLeg("CE", "CE", market.Call, 65)
	// Before 09:20 and with a wide spread: no entry.
	s.Update("CE", book(10000, 300, 10005, 100), at(9, 19, 0))
	if _, o := s.Update("CE", book(10000, 300, 10005, 100), at(9, 19, 59)); o != nil {
		t.Fatal("entered before 09:20")
	}
	if _, o := s.Update("CE", book(10000, 300, 10020, 100), at(9, 20, 0)); o != nil {
		t.Fatal("entered on a ₹0.20 spread")
	}
	if _, o := s.Update("CE", book(10000, 300, 10010, 100), at(9, 20, 1)); o == nil {
		t.Fatal("no entry on a ₹0.10 spread")
	}
}

func TestStopTimeEODAndCooldown(t *testing.T) {
	s := NewImb(DefaultImb(OBI), "fyers")
	s.AddLeg("CE", "CE", market.Call, 65)
	s.Update("CE", book(10000, 300, 10005, 100), at(10, 0, 0))
	s.Update("CE", book(10000, 300, 10005, 100), at(10, 0, 30))
	// −3% of 100.05 = 97.0485: 97.05 holds, 97.04 stops.
	if c, _ := s.Update("CE", book(9705, 300, 9710, 100), at(10, 1, 0)); len(c) != 0 {
		t.Fatal("stopped early")
	}
	c, _ := s.Update("CE", book(9704, 300, 9710, 100), at(10, 1, 1))
	if len(c) != 1 || c[0].Why != "stop" {
		t.Fatalf("%+v", c)
	}
	// Cooldown: 2 min from 10:01:01.
	if _, o := s.Update("CE", book(10000, 300, 10005, 100), at(10, 3, 0)); o != nil {
		t.Fatal("re-entered in the cooldown")
	}
	if _, o := s.Update("CE", book(10000, 300, 10005, 100), at(10, 3, 1)); o == nil {
		t.Fatal("no re-entry after the cooldown")
	}
	// Time exit on a Tick 10 min later, at the last bid.
	if c := s.Tick(at(10, 13, 0)); len(c) != 0 {
		t.Fatal("time exit early")
	}
	c = s.Tick(at(10, 13, 1))
	if len(c) != 1 || c[0].Why != "time" || c[0].Sell != 10000 {
		t.Fatalf("%+v", c)
	}
	// EOD.
	s.Update("CE", book(10000, 300, 10005, 100), at(15, 0, 30))
	s2 := NewImb(DefaultImb(OBI), "fyers")
	s2.AddLeg("CE", "CE", market.Call, 65)
	s2.Update("CE", book(10000, 300, 10005, 100), at(14, 59, 0))
	if _, o := s2.Update("CE", book(10000, 300, 10005, 100), at(14, 59, 30)); o == nil {
		t.Fatal("no entry at 14:59:30")
	}
	c = s2.Tick(at(15, 9, 0))
	if len(c) != 0 {
		t.Fatalf("%+v", c)
	}
	s2.Cfg.MaxHold = time.Hour
	if c = s2.Tick(at(15, 15, 0)); len(c) != 1 || c[0].Why != "eod" {
		t.Fatalf("%+v", c)
	}
}

func TestOBIFlipAndMaxTrades(t *testing.T) {
	cfg := DefaultImb(OBI)
	cfg.MaxTrades = 1
	s := NewImb(cfg, "fyers")
	s.AddLeg("CE", "CE", market.Call, 65)
	s.AddLeg("PE", "PE", market.Put, 65)
	s.Update("CE", book(10000, 300, 10005, 100), at(10, 0, 0))
	s.Update("CE", book(10000, 300, 10005, 100), at(10, 0, 30))
	s.Update("CE", book(10000, 100, 10005, 300), at(10, 1, 0)) // OBI −0.5
	if c, _ := s.Update("CE", book(10000, 100, 10005, 300), at(10, 1, 9)); len(c) != 0 {
		t.Fatal("flip before 10 s")
	}
	if c, _ := s.Update("CE", book(10000, 100, 10005, 300), at(10, 1, 10)); len(c) != 1 || c[0].Why != "flip" {
		t.Fatalf("%+v", c)
	}
	s.Update("PE", book(10000, 300, 10005, 100), at(10, 2, 0))
	if _, o := s.Update("PE", book(10000, 300, 10005, 100), at(10, 2, 30)); o != nil {
		t.Fatal("over the day's trade limit")
	}
}

func TestOFIZEntry(t *testing.T) {
	cfg := DefaultImb(OFI)
	cfg.OFIMinSamples = 10
	cfg.OFILevels = 1
	cfg.OFIEntryZ = 5 // the noise below is two-valued, so a low bar trips on it
	s := NewImb(cfg, "upstox")
	s.AddLeg("CE", "CE", market.Call, 65)
	// Alternating ±10 bid-queue changes once a second: the 60-s sum
	// wobbles near 0, then a +5000 jump lifts z far past 5.
	q := int64(100)
	tm := at(10, 0, 0)
	for i := range 120 {
		if i%2 == 0 {
			q += 10
		} else {
			q -= 10
		}
		if _, o := s.Update("CE", book(10000, q, 10005, 100), tm); o != nil {
			t.Fatalf("entered on noise at %v", tm)
		}
		tm = tm.Add(time.Second)
	}
	_, o := s.Update("CE", book(10000, q+5000, 10005, 100), tm)
	if o == nil || o.Signal < 5 {
		t.Fatalf("no OFI entry: %+v", o)
	}
}

func TestEntryNeedsEveryFilter(t *testing.T) {
	up, down := book(10000, 300, 10005, 100), book(10000, 100, 10005, 300)
	for _, c := range []struct {
		name  string
		cvd   int64 // volume traded at the ask (+) or bid (−)
		vwap  float64
		b     depth.Book
		stale time.Duration
		want  bool
	}{
		{"all agree", 650, 9900, up, 0, true},
		{"sold", -650, 9900, up, 0, false},
		{"below VWAP", 650, 10100, up, 0, false},
		{"microprice below the mid", 650, 9900, down, 0, false},
		{"trades stale", 650, 9900, up, 11 * time.Second, false},
	} {
		cfg := DefaultImb(OBI)
		cfg.CVD, cfg.VWAP, cfg.Micro = true, true, true
		s := NewImb(cfg, "fyers")
		s.AddLeg("CE", "CE", market.Call, 65)
		now := at(10, 0, 30)
		var f depth.Flow
		ltp, dv := int64(10005), c.cvd
		if dv < 0 {
			ltp, dv = 10000, -dv
		}
		f.Update(up, ltp, 1000, c.vwap, now.Add(-c.stale-time.Second))
		f.Update(up, ltp, 1000+dv, c.vwap, now.Add(-c.stale))
		s.SetFlow("CE", &f)
		if got := s.confirmed(s.legs["CE"], c.b, now); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	// OBI itself has no filters: it needs no trades.
	s := NewImb(DefaultImb(OBI), "fyers")
	s.AddLeg("CE", "CE", market.Call, 65)
	if !s.confirmed(s.legs["CE"], down, at(10, 0, 0)) {
		t.Error("OBI filtered")
	}
}
