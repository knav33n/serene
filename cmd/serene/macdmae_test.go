package main

import (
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
