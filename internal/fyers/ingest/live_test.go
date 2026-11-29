package ingest

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"serene/internal/data"
	"serene/internal/fyers"
)

func TestLive(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := data.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var expired atomic.Int32
	c := fakeFyers(t, &expired)
	now := d(2025, 1, 20).At(12, 0) // Monday, before the close
	cfg := Config{Dir: dir, BandPct: 5, Workers: 2, Log: t.Logf, Now: func() time.Time { return now }}
	u := fyers.Indices["NIFTY"]
	if _, err := Index(ctx, cfg, store, c, u, d(2024, 12, 1)); err != nil {
		t.Fatal(err)
	}
	master := []fyers.MasterRow{
		{Ticker: "NSE:NIFTY2512322000CE", Underlying: "NIFTY", LotSize: 75, Expiry: d(2025, 1, 23), Strike: 22000, Right: "CE"},
		{Ticker: "NSE:NIFTY2512330000CE", Underlying: "NIFTY", LotSize: 75, Expiry: d(2025, 1, 23), Strike: 30000, Right: "CE"},
		{Ticker: "NSE:NIFTY25JANFUT", Underlying: "NIFTY", LotSize: 75, Expiry: d(2025, 1, 30), Right: "XX"},
		{Ticker: "NSE:NIFTY25DEC22000CE", Underlying: "NIFTY", LotSize: 75, Expiry: d(2025, 12, 24), Strike: 22000, Right: "CE"},
		{Ticker: "NSE:NIFTY2511622000CE", Underlying: "NIFTY", LotSize: 75, Expiry: d(2025, 1, 16), Strike: 22000, Right: "CE"},
		{Ticker: "NSE:BANKNIFTY25JAN48000CE", Underlying: "BANKNIFTY", LotSize: 30, Expiry: d(2025, 1, 30), Strike: 48000, Right: "CE"},
	}
	opt := LiveOptions{MaxDays: 120}
	if err := Live(ctx, cfg, store, c, u, master, opt); err != nil {
		t.Fatal(err)
	}
	// Out of band, too far out, expired and other underlyings are left out.
	cs, err := store.Contracts(ctx, "NIFTY")
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]int64{}
	for _, c := range cs {
		keys[c.Key()] = c.LotSize
	}
	if len(keys) != 2 || keys["NFO:NIFTY:2025-01-23:22000:CE"] != 75 || keys["NFO:NIFTY:2025-01-30:FUT"] != 75 {
		t.Fatalf("contracts %v", keys)
	}
	bars, err := store.DayBars(ctx, "NIFTY", d(2024, 12, 2))
	if err != nil || len(bars) != 3 {
		t.Fatalf("first day: %d bars, %v", len(bars), err)
	}
	if bars, _ := store.DayBars(ctx, "NIFTY", d(2025, 1, 20)); len(bars) > 1 {
		t.Fatalf("today's unfinished session stored: %d bars", len(bars))
	}
	var rec LiveRecord
	if ok, err := readJSON(filepath.Join(dir, "fetch", "NIFTY", "live.json"), &rec); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if len(rec.Through) != 2 || rec.Through["NSE:NIFTY25JANFUT"] != "2025-01-19" {
		t.Fatalf("live.json %v", rec.Through)
	}

	// After the close it resumes with today only.
	now = d(2025, 1, 20).At(18, 0)
	if _, err := Index(ctx, cfg, store, c, u, d(2024, 12, 1)); err != nil {
		t.Fatal(err)
	}
	if err := Live(ctx, cfg, store, c, u, master, opt); err != nil {
		t.Fatal(err)
	}
	if bars, _ := store.DayBars(ctx, "NIFTY", d(2025, 1, 20)); len(bars) != 3 {
		t.Fatalf("today after the close: %d bars", len(bars))
	}
	if expired.Load() != 0 {
		t.Fatal("live contracts read from the expired service")
	}
}

func TestMCXContracts(t *testing.T) {
	master := []fyers.MasterRow{
		{Ticker: "MCX:ZINC26DECFUT", Underlying: "ZINC", LotSize: 1, Expiry: d(2026, 12, 31), Strike: -1, Right: "XX"},
		{Ticker: "MCX:ZINC26DEC300CE", Underlying: "ZINC", LotSize: 1, Expiry: d(2026, 12, 23), Strike: 300, Right: "CE"},
		{Ticker: "MCX:ZINC26DEC252.5PE", Underlying: "ZINC", LotSize: 1, Expiry: d(2026, 12, 23), Strike: 252.5, Right: "PE"},
		{Ticker: "MCX:ZINC26DEC400CE", Underlying: "ZINC", LotSize: 1, Expiry: d(2026, 12, 23), Strike: 400, Right: "CE"},
		{Ticker: "MCX:ZINC27JUNFUT", Underlying: "ZINC", LotSize: 1, Expiry: d(2027, 6, 30), Strike: -1, Right: "XX"},
		{Ticker: "MCX:ZINC26NOVFUT", Underlying: "ZINC", LotSize: 1, Expiry: d(2026, 11, 27), Strike: -1, Right: "XX"},
		{Ticker: "MCX:ZINCMINI26DECFUT", Underlying: "ZINCMINI", LotSize: 1, Expiry: d(2026, 12, 31), Strike: -1, Right: "XX"},
	}
	got := map[string]int64{}
	for _, lc := range MCXContracts(master, "ZINC", d(2026, 11, 29), 120, 250, 320, 5000) {
		got[lc.Inst.Key()] = lc.Inst.LotSize
	}
	want := []string{"MCX:ZINC:2026-12-31:FUT", "MCX:ZINC:2026-12-23:300:CE", "MCX:ZINC:2026-12-23:252.50:PE"}
	if len(got) != len(want) {
		t.Fatalf("got %v", got)
	}
	for _, k := range want {
		if got[k] != 5000 {
			t.Fatalf("%s missing or wrong lot in %v", k, got)
		}
	}
	ist := func(h, m int) time.Time { return d(2026, 11, 27).At(h, m) }
	if MCXThrough(ist(23, 30)) != d(2026, 11, 26) || MCXThrough(ist(23, 58)) != d(2026, 11, 27) {
		t.Fatal("MCXThrough")
	}
}
