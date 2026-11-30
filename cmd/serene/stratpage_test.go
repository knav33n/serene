package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
