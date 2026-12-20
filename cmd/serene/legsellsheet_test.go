package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"serene/internal/cost"
	"serene/internal/kite"
	"serene/internal/market"
	"serene/internal/paper"
)

func TestLegSellTables(t *testing.T) {
	costs, err := cost.Load("../../configs/costs.yaml")
	if err != nil {
		t.Fatal(err)
	}
	day, next, exp := market.Date{Year: 2026, Month: time.December, Day: 21}, market.Date{Year: 2026, Month: time.December, Day: 22}, market.Date{Year: 2026, Month: time.December, Day: 22}
	st := &legSellState{Days: []*legSellDay{
		{Day: day.AddDays(-3), Skipped: "No strikes were picked by 10:00"},
		{Day: day, Expiry: exp, Spot: 26010, Lot: 65, Lots: 1, Legs: []*paper.LegSellLeg{
			{Right: market.Call, Strike: 26100, Ref: 100, State: paper.LegSellClosed, SoldAt: day.At(9, 40), Sold: 96, SoldModel: 96.5, StopAt: 124.8, ExitAt: next.At(9, 25), Exit: 40, ExitModel: 39.5, Reason: paper.LegSellTime},
			{Right: market.Put, Strike: 25900, Ref: 100, State: paper.LegSellUnsold}}},
		{Day: next, Expiry: next.AddDays(7), Spot: 26050, Lot: 65, Lots: 1, Legs: []*paper.LegSellLeg{
			{Right: market.Call, Strike: 26300, Ref: 100, State: paper.LegSellOpen, SoldAt: next.At(9, 40), Sold: 96, StopAt: 124.8},
			{Right: market.Put, Strike: 25800, Ref: 100, State: paper.LegSellWaiting}}},
	}}
	tables, err := legSellTables(paper.DefaultLegSell(), st, costs)
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range tables {
		for _, r := range x.Rows {
			if len(r) != len(x.Header) {
				t.Errorf("%s %v: %d cells, header %d", x.Tab, r[0], len(r), len(x.Header))
			}
		}
	}
	trades, daily, sum := tables[0].Rows, tables[1].Rows, tables[2].Rows
	if len(trades) != 4 || len(daily) != 3 {
		t.Fatalf("%d trades, %d days", len(trades), len(daily))
	}
	if trades[0][14] != 3640.0 || trades[0][16].(float64) >= 3640 || trades[0][16].(float64) < 3550 {
		t.Errorf("closed call: %v", trades[0])
	}
	if daily[1][7] != "Closed" || daily[1][5] != 1 || daily[1][10] != trades[0][16] || daily[2][7] != "Open" || daily[2][10] != "" {
		t.Errorf("days: %v", daily)
	}
	if sum[0][1] != 1 || sum[1][1] != 1 || sum[2][1] != 100.0 || sum[12][1] != 1.0 {
		t.Errorf("summary: %v", sum)
	}
}

func TestLegSellPassQuiet(t *testing.T) {
	cfg, path := paper.DefaultLegSell(), filepath.Join(t.TempDir(), "legsell.json")
	st := &legSellState{}
	mon := market.Date{Year: 2026, Month: time.December, Day: 21}
	// Sunday, a holiday, before the open, after the close and before the 09:30
	// bar closes: nothing to do, and no Kite call (there is no login here)
	for _, at := range []time.Time{mon.AddDays(-1).At(10, 0), mon.AddDays(4).At(10, 0), mon.At(9, 14), mon.At(15, 41), mon.At(9, 30)} {
		if err := legSellPass(context.Background(), cfg, st, path, at); err != nil || len(st.Days) != 0 {
			t.Fatalf("%s: %v, %d days", at, err, len(st.Days))
		}
	}
	if err := legSellPass(context.Background(), cfg, st, path, mon.At(10, 0)); err != nil || len(st.Days) != 1 || st.Days[0].Skipped == "" {
		t.Fatalf("a late first pass: %v, %+v", err, st.Days)
	}
	if err := legSellPass(context.Background(), cfg, st, path, mon.At(10, 1)); err != nil || len(st.Days) != 1 {
		t.Fatalf("skipped twice: %v, %d days", err, len(st.Days))
	}
}

func TestLegSellNear(t *testing.T) {
	px := map[float64]float64{26000: 180, 26100: 120, 26200: 70, 26300: 0}
	var chain []kite.Instrument
	for _, k := range []float64{26000, 26100, 26200, 26300} {
		chain = append(chain, kite.Instrument{Strike: k, Type: "CE"}, kite.Instrument{Strike: k, Type: "PE"})
	}
	got := legSellNear(paper.DefaultLegSell(), chain, func(i kite.Instrument) float64 { return px[i.Strike] }, "CE", 2)
	if len(got) != 2 || got[0].Strike != 26100 || got[1].Strike != 26200 || got[0].Type != "CE" {
		t.Errorf("got %v", got)
	}
}
