package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"serene/internal/kite"
)

func TestStratPageReports(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("live_macd.csv", "day,broker,right,signal_symbol,trade_symbol,rolled,cross_bar,qty,buy,buy_at,target,sell,sell_at,exit,gross,charges,charges_priced,net\n"+
		"2026-12-01,fyers,CE,NIFTY25D0226100CE,NIFTY25D0226100CE,false,10:14,2925,100.00,10:15:04,102.00,102.10,10:31:00,target,6142.50,0.00,false,6142.50\n"+
		"2026-12-01,zerodha,CE,NIFTY25D0226100CE,NIFTY25D0226100CE,false,10:14,2925,100.00,10:15:04,102.00,99.00,15:25:00,squareoff,-2925.00,300.00,true,-3225.00\n")
	write("live_cloudmom.csv", "strategy,contract,side,entry_time,entry,exit_time,exit,lots,reason,gross,charges,net\n"+
		"cloudmom_goldm,GOLDM27JANFUT,long,2026-11-30 10:00:00,130000.00,2026-12-01 11:00:00,130500.00,1,stop,5000.00,60.00,4940.00\n")
	noKite := func(context.Context) (*kite.Client, error) { return nil, errors.New("no kite in tests") }
	p, err := stratPageData(context.Background(), noKite, "macd", dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Trades) != 2 || p.Summary.Trades != 2 || p.Summary.Won != 1 || p.Summary.Realised != 6142.5-3225 {
		t.Fatalf("macd %+v", p.Summary)
	}
	if p.Trades[0].By != "Zerodha" || p.Trades[1].Priced {
		t.Fatalf("macd order/priced %+v", p.Trades)
	}
	p, err = stratPageData(context.Background(), noKite, "cloudmom", dir, dir)
	if err != nil || len(p.Trades) != 1 || p.Trades[0].Day != "2026-12-01" || p.Summary.Net != 4940 {
		t.Fatalf("cloudmom %v %+v", err, p)
	}
	if _, err := stratPageData(context.Background(), noKite, "nope", dir, dir); err == nil {
		t.Fatal("unknown page")
	}
	if kiteSymbol("MCX:GOLDM:2027-01-05:FUT") != "GOLDM27JANFUT" || mcxSymbolName("SILVERM27FEBFUT") != "SILVERM" {
		t.Fatal("symbols")
	}
}

// 2026-12-01: the NIFTY straddle was still open (halted), so its CE sale, the
// stop, and the re-entry and its stop were on the page only in the status.
func TestStratPageSTBTOpenStraddleLegs(t *testing.T) {
	dir := t.TempDir()
	st := `{"Rules":"nifty_stbt_1dte","Active":true,"EntryDay":"2026-11-30","Expiry":"2026-12-01","Lot":65,"Spot":25915.3,"Legs":[
	 {"Right":"CE","Symbol":"NIFTY26D0125900CE","Strike":25900,"State":"done","ReUsed":1,"Trades":[
	  {"Entry":114.05,"Exit":159.55,"EntryTime":"2026-12-01T09:16:20+05:30","ExitTime":"2026-12-01T09:29:20+05:30","Reason":"sl"},
	  {"Entry":113.9,"Exit":125.3,"EntryTime":"2026-12-01T09:53:20+05:30","ExitTime":"2026-12-01T12:17:20+05:30","Reason":"sl"}]},
	 {"Right":"PE","Symbol":"NIFTY26D0125900PE","Strike":25900,"State":"open","Entry":81.75,"EntryT":"2026-11-30T13:05:20+05:30","Stop":81.75}],
	 "Halted":"the stop order was cancelled outside serene ()"}`
	if err := os.WriteFile(filepath.Join(dir, "stbt-nifty.json"), []byte(st), 0o644); err != nil {
		t.Fatal(err)
	}
	stratCostsFile = "../../configs/costs.yaml"
	noKite := func(context.Context) (*kite.Client, error) { return nil, errors.New("no kite in tests") }
	p, err := stratPageData(context.Background(), noKite, "stbt", dir, dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Trades) != 2 || len(p.Open) != 1 || p.Open[0].Contract != "NIFTY26D0125900PE" {
		t.Fatalf("trades %+v open %+v", p.Trades, p.Open)
	}
	re := p.Trades[0] // newest first
	if re.Contract != "NIFTY26D0125900CE" || re.Entry != 113.9 || re.EntryAt != "01 Dec 09:53" || re.ExitAt != "12:17:20" ||
		!strings.HasPrefix(re.Why, "re-entry 1 · stop") || re.Gross != -741 || !re.Priced || re.Charges <= 0 {
		t.Fatalf("re-entry %+v", re)
	}
	if first := p.Trades[1]; first.Entry != 114.05 || !strings.HasPrefix(first.Why, "stop") {
		t.Fatalf("first %+v", first)
	}
	if p.Summary.Trades != 2 || p.Summary.Won != 0 {
		t.Fatalf("summary %+v", p.Summary)
	}
}
