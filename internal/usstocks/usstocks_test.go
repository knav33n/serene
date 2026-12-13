package usstocks

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"serene/internal/alpaca"
	"serene/internal/market"
)

func TestParseScreener(t *testing.T) {
	rows := []string{
		`{"symbol":"AAPL","name":"Apple Inc.","lastsale":"$250.10","volume":"50000000","marketCap":"3800000000000.00","sector":"Technology","industry":"Computer Manufacturing"}`,
		`{"symbol":"BRK/B","name":"Berkshire","lastsale":"$480.00","volume":"4000000","marketCap":"1000000000000","sector":"Finance","industry":"Insurance"}`,
		`{"symbol":"BA^A","name":"Boeing pref","lastsale":"$60","volume":"1000","marketCap":"","sector":"","industry":""}`,
	}
	for i := 0; i < 3000; i++ {
		rows = append(rows, fmt.Sprintf(`{"symbol":"X%d","lastsale":"$1","volume":"1","marketCap":"1"}`, i))
	}
	out, err := parseScreener([]byte(`{"data":{"rows":[` + strings.Join(rows, ",") + `]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 3002 {
		t.Fatalf("%d stocks, want 3002 (the preferred dropped)", len(out))
	}
	if a := out[0]; a.Symbol != "AAPL" || a.Last != 250.10 || a.MarketCap != 3.8e12 || a.Sector != "Technology" {
		t.Errorf("AAPL %+v", a)
	}
	if out[1].Symbol != "BRK.B" {
		t.Errorf("class share %q, want BRK.B", out[1].Symbol)
	}
	if _, err := parseScreener([]byte(`{"data":{"rows":[]}}`)); err == nil {
		t.Error("an empty list should fail")
	}
}

func TestCalendar(t *testing.T) {
	cal, err := NewCalendar([]alpaca.Day{
		{Date: "2026-11-25", Open: "09:30", Close: "16:00"},
		{Date: "2026-11-27", Open: "09:30", Close: "13:00"}, // after Thanksgiving
		{Date: "2026-11-30", Open: "09:30", Close: "16:00"},
	})
	if err != nil {
		t.Fatal(err)
	}
	d := func(s string) market.Date { x, _ := market.ParseDate(s); return x }
	if cal.Trading(d("2026-11-26")) {
		t.Error("Thanksgiving trades")
	}
	if p, _ := cal.Prev(d("2026-11-27")); p != d("2026-11-25") {
		t.Errorf("prev %v", p)
	}
	if n, _ := cal.Next(d("2026-11-27")); n != d("2026-11-30") {
		t.Errorf("next %v", n)
	}
	if b, _ := cal.Back(d("2026-11-30"), 2); b != d("2026-11-25") {
		t.Errorf("back 2 %v", b)
	}
	if b, _ := cal.Back(d("2026-11-28"), 0); b != d("2026-11-27") {
		t.Errorf("back 0 from a weekend %v", b)
	}
	if o, c, ok := cal.Hours(d("2026-11-27")); !ok || o != 570 || c != 780 {
		t.Errorf("hours %d %d", o, c)
	}
	if _, ok := cal.Prev(d("2026-11-25")); ok {
		t.Error("no session before the first")
	}
}

func TestScreen(t *testing.T) {
	bars := func(n int, close, vol float64) []alpaca.Bar {
		out := make([]alpaca.Bar, n)
		for i := range out {
			out[i] = alpaca.Bar{T: time.Date(2026, 11, 1+i, 5, 0, 0, 0, time.UTC), Close: close, Volume: vol}
		}
		return out
	}
	stocks := []Stock{{Symbol: "BIG"}, {Symbol: "MID"}, {Symbol: "THIN"}, {Symbol: "PENNY"}, {Symbol: "NEW"}}
	daily := map[string][]alpaca.Bar{
		"BIG":   bars(25, 100, 2e6),  // $200M a day
		"MID":   bars(25, 50, 1.2e6), // $60M
		"THIN":  bars(25, 50, 0.5e6), // $25M
		"PENNY": bars(25, 3, 1e8),    // $300M but under $5
		"NEW":   bars(10, 100, 1e7),  // too little history
	}
	got := Screen(stocks, daily, 5, 50e6)
	if len(got) != 2 || got[0].Symbol != "BIG" || got[1].Symbol != "MID" || got[0].Turnover != 200e6 {
		t.Fatalf("screen %+v", got)
	}
	if CapCategory(15e9) != "Large" || CapCategory(5e9) != "Mid" || CapCategory(1e9) != "Small" || CapCategory(0) != "" {
		t.Error("cap categories")
	}
}

func TestBackClamps(t *testing.T) {
	cal, _ := NewCalendar([]alpaca.Day{{Date: "2026-11-25", Open: "09:30", Close: "16:00"}, {Date: "2026-11-27", Open: "09:30", Close: "13:00"}})
	d := func(s string) market.Date { x, _ := market.ParseDate(s); return x }
	if b, ok := cal.Back(d("2026-11-27"), 10); ok || b != d("2026-11-25") {
		t.Errorf("back past the start: %v %v", b, ok)
	}
}
