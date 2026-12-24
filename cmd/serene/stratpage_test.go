package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStratPageReports(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("live_cloudmom.csv", "strategy,contract,side,entry_time,entry,exit_time,exit,lots,reason,gross,charges,net\n"+
		"cloudmom_goldm,GOLDM27JANFUT,long,2026-11-30 10:00:00,130000.00,2026-12-01 11:00:00,130500.00,1,stop,5000.00,60.00,4940.00\n")
	// on paper since 2026-12-04, 2h candles too: the page showed neither
	write("paper_cloudmom.csv", "strategy,contract,side,entry_time,entry,exit_time,exit,lots,reason,gross,charges,net\n"+
		"cloudmom_silverm_2h,SILVERM27FEBFUT,short,2026-12-08 10:00:00,150000.00,2026-12-09 11:00:00,150100.00,1,trail,-500.00,60.00,-560.00\n")
	write("cloudmom-GOLDM-2h.json", `{"Key":"MCX:GOLDM:2027-01-05:FUT","Qty":1,"Entry":13000000}`)
	write("cloudmom-GOLDM-2h-paper.json", `{"pos":{"GOLDM27JANFUT":1}}`)
	noKite := func(context.Context) (marketData, error) { return nil, errors.New("no market data in tests") }
	p, err := stratPageData(context.Background(), noKite, "cloudmom", dir, dir)
	if err != nil || len(p.Trades) != 2 || p.Trades[0].Mode != "Paper" || p.Trades[1].Mode != "Live" || p.Trades[1].Day != "2026-12-01" {
		t.Fatalf("cloudmom %v %+v", err, p)
	}
	if len(p.Summary) != 2 || p.Summary[0].Mode != "Paper" || p.Summary[0].Net != -560 || p.Summary[1].Net != 4940 {
		t.Fatalf("summary %+v", p.Summary)
	}
	if len(p.Status) != 4 || len(p.Open) != 1 || p.Open[0].Mode != "Paper" || p.Open[0].By != "cloudmom_goldm_2h" {
		t.Fatalf("status %+v open %+v", p.Status, p.Open)
	}
	write("paper_stbt.csv", "strategy,entry_day,expiry,lot,spot,trades,gross,charges,net\n"+
		"nifty_stbt_1dte,2026-12-07,2026-12-08,65,25900.00,25900 CE ₹100.00→₹80.00 (exit),1300.00,50.00,1250.00\n"+
		"nifty_stbt_1dte,2026-12-14,2026-12-15,65,25900.00,,0.00,0.00,0.00\n")
	if p, err = stratPageData(context.Background(), noKite, "stbt", dir, dir); err != nil || len(p.Trades) != 1 || len(p.Summary) != 1 ||
		p.Summary[0].Mode != "Paper" || p.Summary[0].Net != 1250 {
		t.Fatalf("stbt %v %+v", err, p)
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
	noKite := func(context.Context) (marketData, error) { return nil, errors.New("no market data in tests") }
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
	if len(p.Summary) != 1 || p.Summary[0].Mode != "Live" || p.Summary[0].Trades != 2 || p.Summary[0].Won != 0 {
		t.Fatalf("summary %+v", p.Summary)
	}
}
