package main

import (
	"testing"
	"time"

	"serene/internal/cost"
	"serene/internal/market"
)

// 2026-12-01's Zerodha fill: 4160 NIFTY 26000 CE at ₹59.478125 in 3 orders.
// The gross +2% target was ₹60.70; net of ~₹0.18/unit charges it is higher,
// and selling there nets at least 2% of the ₹2.47L bought.
func TestMacdNetTarget(t *testing.T) {
	costs, err := cost.Load("../../configs/costs.yaml")
	if err != nil {
		t.Fatal(err)
	}
	exp, _ := market.ParseDate("2026-12-01")
	tr := &macdTrade{Expiry: exp, Strike: 26000, Lot: 65}
	at := time.Date(2026, 12, 1, 10, 12, 5, 0, market.IST)
	avg, qty := 59.478125, int64(4160)
	got := macdNetTarget(costs, tr, market.Call, avg, qty, at)
	if got <= 60.70 || got > 61.0 {
		t.Fatalf("target %.2f, want just above the gross 60.70", got)
	}
	inst := market.Option(market.NFO, "NIFTY", exp, market.Rupees(26000), market.Call, 65)
	net := func(p float64) float64 {
		n := (p - avg) * float64(qty)
		for _, q := range macdSlices(qty, 65) {
			b, _ := costs.Charges(market.Fill{Instrument: inst, Side: market.Buy, Qty: q, Price: market.Rupees(avg), Time: at, Kind: market.Traded})
			s, _ := costs.Charges(market.Fill{Instrument: inst, Side: market.Sell, Qty: q, Price: market.Rupees(p), Time: at, Kind: market.Traded})
			n -= (b + s).Rupees()
		}
		return n
	}
	want := avg * float64(qty) * 0.02
	if net(got) < want || net(got-macdTickSize) >= want {
		t.Fatalf("target %.2f nets %.0f (one tick lower %.0f), want the first tick ≥ %.0f", got, net(got), net(got-macdTickSize), want)
	}
	t.Logf("target %.2f nets ₹%.0f ≥ ₹%.0f", got, net(got), want)
	if g := macdNetTarget(nil, tr, market.Call, avg, qty, at); g != 60.70 {
		t.Fatalf("no costs: %.2f, want 60.70", g)
	}
}
