package main

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"serene/internal/market"
)

// A falling then rising price crosses MACD up after 10:00; the target and the
// low before it come from the ticks after the crossing bar.
func TestMACDMAE(t *testing.T) {
	d := market.Date{}
	if err := d.UnmarshalText([]byte("2026-11-30")); err != nil {
		t.Fatal(err)
	}
	var ticks []maeTick
	p := 100.0
	for m := 0; m < 120; m++ { // 09:15 .. 11:14
		at := d.At(9, 15).Add(time.Duration(m) * time.Minute)
		switch {
		case m < 60: // down to 10:14
			p -= 0.5
		default:
			p += 0.3
		}
		ticks = append(ticks, maeTick{at.Add(30 * time.Second), p})
	}
	r := macdMAE(ticks)
	if !r.Cross {
		t.Fatal("no cross")
	}
	if minuteOfDay(r.CrossBar) < macdFrom {
		t.Fatalf("cross at %v, before 10:00", r.CrossBar)
	}
	if !r.Hit || r.Low > r.Entry || r.HitAt.Before(r.EntryAt) {
		t.Fatalf("got %+v", r)
	}
	if want := r.Entry * 1.02; r.Target != want {
		t.Fatalf("target %v, want %v", r.Target, want)
	}
}

// The report takes the live order's contract and crossing bar, not its own.
func TestMACDMAEDayFollowsOrder(t *testing.T) {
	d := market.Date{}
	if err := d.UnmarshalText([]byte("2026-12-02")); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	ticksDir, liveDir, outDir := filepath.Join(dir, "ticks"), filepath.Join(dir, "live"), filepath.Join(dir, "out")
	sym, itm := "NIFTY25D0226200CE", "NIFTY25D0226100CE"
	for _, s := range []string{sym, itm} {
		src := tickPath(ticksDir, d, "NFO:"+s)
		if err := os.MkdirAll(filepath.Dir(src), 0o755); err != nil {
			t.Fatal(err)
		}
		var rows strings.Builder
		rows.WriteString("recv_time,exch_time,ltp\n")
		for m := 0; m < 60; m++ { // 09:15 .. 10:14, flat then +3 at 09:50
			p := 100.0
			if m >= 35 {
				p = 98
			}
			if m >= 40 {
				p = 103
			}
			at := d.At(9, 15).Add(time.Duration(m)*time.Minute + 10*time.Second)
			fmt.Fprintf(&rows, ",%s,%.2f\n", at.Format(tickTimeFmt), p)
		}
		if err := os.WriteFile(src, []byte(rows.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	fill := d.At(9, 37).Add(5 * time.Second)
	st := macdLiveState{Day: d, Strike: 26200, Lot: 75, Legs: []macdLiveLeg{
		{Right: "CE", Symbol: sym, Phase: mlSignal, Cross: d.At(9, 36), CrossClose: 99.5,
			Trades: []macdTrade{
				{Broker: "zerodha", Kind: "ATM", Name: sym, Qty: 75, Buy: 99, BuyAt: fill.Add(time.Second)},
				{Broker: "upstox", Kind: "ATM", Name: sym, Qty: 150, Buy: 100, BuyAt: fill},
				{Broker: "zerodha", Kind: "ITM", Name: itm, Qty: 75, Buy: 100, BuyAt: fill},
				{Broker: "fyers", Phase: mtSkipped, Note: "no login"}}},
		{Right: "PE", Symbol: "NIFTY25D0226200PE", Phase: mlNone, Note: "one trade a day"},
	}}
	if err := writeJSONFile(filepath.Join(liveDir, "macd-"+d.String()+".json"), st); err != nil {
		t.Fatal(err)
	}
	text, rs, err := macdMAEDay(d, ticksDir, liveDir, outDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 2 || rs[0].Symbol != sym || rs[1].Symbol != itm || math.Abs(rs[0].Entry-(99*75+100*150)/225.0) > 1e-9 {
		t.Fatalf("got %+v", rs)
	}
	if r := rs[0]; !r.Hit || r.Low != 98 || !r.EntryAt.Equal(fill) {
		t.Fatalf("got hit %v low %v entry at %v", r.Hit, r.Low, r.EntryAt)
	}
	if !strings.Contains(text, "09:36 bar") || !strings.Contains(text, "strike 26200") || !strings.Contains(text, "Zerodha ITM") || !strings.Contains(text, "Fyers: no fill") {
		t.Fatalf("text:\n%s", text)
	}
}
