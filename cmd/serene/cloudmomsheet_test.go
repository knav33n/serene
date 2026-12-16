package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestCMSheetTables(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	head := "strategy,contract,side,entry_time,entry,exit_time,exit,lots,reason,gross,charges,net\n"
	write("live_cloudmom.csv", head+"cloudmom_goldm,GOLDM27JANFUT,short,2026-11-30 19:01:20,124808,2026-12-01 16:01:09,125631,1,cloud_flip,-8230,262.16,-8492.16\n")
	write("paper_cloudmom.csv", head+"cloudmom_silverm_2h,SILVERM27FEBFUT,long,2026-12-17 11:01:20,150000,2026-12-17 13:01:20,151000,1,trailing stop ₹151000,5000,180,4820\n")
	write("cloudmom-GOLDM.json", `{"key":"MCX:GOLDM:2027-02-05:FUT","qty":-1,"entry":12546600,"entry_time":"2026-12-16T15:01:20.75+05:30","want":-1,"level":127106.9}`)
	ts, err := cmSheetTables(dir, dir, false)
	if err != nil {
		t.Fatal(err)
	}
	got := ""
	for _, x := range ts {
		got += fmt.Sprintln(x.Tab, x.Rows)
		for _, r := range x.Rows {
			if len(r) != len(x.Header) {
				t.Errorf("%s: %d cells", x.Tab, len(r))
			}
		}
	}
	want := `Gold 1h [[2026-11-30 19:01:20 Live GOLDM27JANFUT short 1 124808 2026-12-01 16:01:09 125631 EMA 7/21 flipped -8230 262.16 -8492.16] [2026-12-16 15:01:20 Paper GOLDM27FEBFUT short 1 125466   Open, stop ₹127107   ]]
Gold 2h []
Silver 1h []
Silver 2h [[2026-12-17 11:01:20 Paper SILVERM27FEBFUT long 1 150000 2026-12-17 13:01:20 151000 Trailing stop ₹151000 5000 180 4820]]
`
	if got != want {
		t.Errorf("got\n%swant\n%s", got, want)
	}
}

func TestCMParseFrames(t *testing.T) {
	if f, err := cmParseFrames("", false); err != nil || len(f) != 2 {
		t.Fatal(f, err)
	}
	if f, err := cmParseFrames("", true); err != nil || len(f) != 1 || f[0].Label != "1h" {
		t.Fatal(f, err)
	}
	if _, err := cmParseFrames("1h,2h", true); err == nil {
		t.Fatal("2h must not go live")
	}
	if cmFrames[0].strategy("GOLDM") != "cloudmom_goldm" || cmFrames[1].strategy("GOLDM") != "cloudmom_goldm_2h" {
		t.Fatal("strategy names")
	}
}
