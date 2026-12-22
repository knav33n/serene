package main

import (
	"math"
	"testing"

	"serene/internal/cost"
	"serene/internal/market"
	"serene/internal/paper"
)

func TestOFlowDrawdown(t *testing.T) {
	d := func(s string) market.Date { v, _ := market.ParseDate(s); return v }
	// Tue 22, Wed 23, Thu 24, (Fri 25 Christmas), Mon 28, Tue 29
	curve := []oflowPoint{{d("2026-12-22"), 1000}, {d("2026-12-23"), 400}, {d("2026-12-24"), 200}, {d("2026-12-28"), 900}, {d("2026-12-29"), 1100}}
	dd, ddDays, rec := oflowDrawdown(curve)
	if dd != 800 || ddDays != 2 || rec != 2 {
		t.Fatalf("dd %v over %d days, recovered in %d", dd, ddDays, rec)
	}
	dd, ddDays, rec = oflowDrawdown(curve[:4])
	if dd != 800 || ddDays != 2 || rec != -1 {
		t.Fatalf("dd %v over %d days, recovered in %d", dd, ddDays, rec)
	}
	if dd, _, _ := oflowDrawdown([]oflowPoint{{d("2026-12-22"), -300}}); dd != 300 { // from zero
		t.Fatal(dd)
	}
}

func TestOFlowTables(t *testing.T) {
	costs, err := cost.Load("../../configs/costs.yaml")
	if err != nil {
		t.Fatal(err)
	}
	day := market.Date{Year: 2026, Month: 12, Day: 28}
	at := day.At(9, 21)
	exp := market.Date{Year: 2026, Month: 12, Day: 29}
	closed := &paper.OFlowSpread{Stock: "KOTAKBANK", Rank: 1, Expiry: exp, Lot: 2000, Lots: 1, State: paper.OFlowClosed,
		Long:      paper.OFlowLeg{Symbol: "KOTAKBANK26DEC515PE", Strike: 515, Entry: 5.25, Exit: 7.1},
		Short:     paper.OFlowLeg{Symbol: "KOTAKBANK26DEC510PE", Strike: 510, Entry: 3.25, Exit: 4.4},
		EnteredAt: at, ExitAt: day.At(15, 15), Mark: 1400, Worst: -300, Best: 2000}
	open := &paper.OFlowSpread{Stock: "PFC", Rank: 2, Expiry: exp, Lot: 1300, Lots: 1, State: paper.OFlowOpen,
		Long: paper.OFlowLeg{Strike: 305, Entry: 4}, Short: paper.OFlowLeg{Strike: 300, Entry: 2}, EnteredAt: at, Mark: -500}
	st := &oflowState{Days: []*oflowDay{
		{Day: market.Date{Year: 2026, Month: 12, Day: 22}, Skipped: "before the test: left out"},
		{Day: market.Date{Year: 2026, Month: 12, Day: 24}, Skipped: "Not ranked by 09:30"},
		{Day: day, Spreads: []*paper.OFlowSpread{closed, open}, Ranking: []oflowRanked{{Rank: 1, Stock: "KOTAKBANK"}, {Rank: 2, Stock: "PFC"}}},
	}}
	tables, err := oflowTables(paper.DefaultOFlow(), st, costs)
	if err != nil {
		t.Fatal(err)
	}
	if len(tables) != 4 || len(tables[0].Rows) != 2 || len(tables[1].Rows) != 2 || len(tables[2].Rows) != 2 {
		t.Fatalf("%+v", tables)
	}
	row := tables[0].Rows[0]
	if g := row[24].(float64); g != 1400 { // (7.1−5.25 + 3.25−4.4) × 2000
		t.Fatalf("gross %v", g)
	}
	if c, n := row[25].(float64), row[26].(float64); c <= 80 || c > 200 || math.Abs(n-(1400-c)) > 0.011 {
		t.Fatalf("charges %v net %v", c, n)
	}
	if tables[1].Rows[1][3] != "Open" || tables[2].Rows[0][15] != "Yes" {
		t.Fatalf("daily %v ranking %v", tables[1].Rows[1], tables[2].Rows[0])
	}
	if tables[0].Rows[1][24].(float64) != -500 {
		t.Fatal("open spread not marked")
	}
}
