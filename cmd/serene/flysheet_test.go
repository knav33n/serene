package main

import (
	"reflect"
	"testing"
	"time"

	"serene/internal/market"
	"serene/internal/paper"
)

func TestFlySheetRows(t *testing.T) {
	day := market.Date{Year: 2026, Month: time.December, Day: 15}
	st := &flyDay{Day: day, Expiry: market.Date{Year: 2026, Month: time.December, Day: 22}}
	fill := func(k float64, r string, q int64, p float64, h, m int, why string) paper.FlyFill {
		return paper.FlyFill{FlyLeg: paper.FlyLeg{Strike: k, Right: r, Qty: q}, Price: p, Time: day.At(h, m), Why: why}
	}
	// the live Rules book of 2026-12-15
	b := &paper.FlyBook{Cash: -4862, Charges: 366.25, Closed: "stop", Fills: []paper.FlyFill{
		fill(26050, "CE", -130, 215.3, 9, 22, "entry"), fill(26450, "CE", 130, 64.15, 9, 22, "entry"),
		fill(26050, "PE", -130, 183.1, 9, 22, "entry"), fill(25650, "PE", 130, 58.45, 9, 22, "entry"),
		fill(26050, "PE", 130, 319.6, 9, 59, "adjust"), fill(25650, "PE", -130, 125.9, 9, 59, "adjust"),
		fill(26050, "CE", 130, 163.8, 12, 28, "stop"), fill(26450, "CE", -130, 44.3, 12, 28, "stop")}}
	got, err := flySheetRows(st, b)
	if err != nil {
		t.Fatal(err)
	}
	want := [][]any{
		{"2026-12-15-1", "2026-12-22", "Sell 26050 PE, buy 25650 PE", int64(2), "09:22", "09:59", 183.1, 58.45, 319.6, 125.9, -8976.5, "", "Iron fly; adjusted"},
		{"2026-12-15-2", "2026-12-22", "Sell 26050 CE, buy 26450 CE", int64(2), "09:22", "12:28", 215.3, 64.15, 163.8, 44.3, 4114.5, -5228.25, "Iron fly; day stop"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
	b.Fills = b.Fills[:6]
	if _, err := flySheetRows(st, b); err == nil {
		t.Error("a book with an open spread gave no error")
	}
}
