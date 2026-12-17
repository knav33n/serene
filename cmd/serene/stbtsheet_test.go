package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestSTBTSheetTables(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	head := "strategy,entry_day,expiry,lot,spot,trades,gross,charges,net\n"
	write("live_stbt.csv", head+"nifty_stbt_1dte,2026-11-30,2026-12-01,65,25915.30,25900 CE ₹114.05→₹159.55 (sl) | 25900 CE ₹113.90→₹125.30 (sl) | 25900 PE ₹81.75→₹6.60 (exit by hand after the halt),1186.25,188.79,997.46\n")
	write("paper_stbt.csv", head+"sensex_stbt_1dte,2026-12-09,2026-12-10,20,84448.86,,0,0,0\n")
	write("stbt-nifty.json", `{"Active":false,"EntryDay":"2026-11-30"}`)
	write("stbt-sensex.json", `{"Active":true,"EntryDay":"2026-12-16","Expiry":"2026-12-17","Lot":20,"Spot":83929.72,"Legs":[
		{"Right":"CE","Strike":83900,"State":"open","Entry":311.35,"Stop":373.65},
		{"Right":"PE","Strike":83900,"State":"recost","Trig":280.1,"Trades":[{"Entry":280.1,"Exit":402.9,"Reason":"sl"}]}]}`)
	ts, err := stbtSheetTables(dir, dir, false)
	if err != nil {
		t.Fatal(err)
	}
	got := ""
	for _, x := range ts {
		for _, r := range x.Rows {
			got += fmt.Sprintf("%s %q\n", x.Tab, r)
			if len(r) != len(x.Header) {
				t.Errorf("%s: %d cells", x.Tab, len(r))
			}
		}
	}
	want := `NIFTY ["2026-11-30" "2026-12-01" "Live" %!q(float64=25900) %!q(float64=65) %!q(float64=25915.3) "₹114.05→₹159.55 stop\n₹113.90→₹125.30 stop" "₹81.75→₹6.60 exit by hand after the halt" "Closed" %!q(float64=1186.25) %!q(float64=188.79) %!q(float64=997.46)]
SENSEX ["2026-12-09" "2026-12-10" "Paper" "" %!q(float64=20) %!q(float64=84448.86) "" "" "Nothing sold" %!q(float64=0) %!q(float64=0) %!q(float64=0)]
SENSEX ["2026-12-16" "2026-12-17" "Paper" %!q(float64=83900) %!q(float64=20) %!q(float64=83929.72) "₹311.35→" "₹280.10→₹402.90 stop" "Open: CE short, stop ₹373.65; PE waits to sell at ₹280.10" "" "" ""]
`
	if got != want {
		t.Errorf("got\n%swant\n%s", got, want)
	}
	write("paper_stbt.csv", head+"sensex_stbt_1dte,2026-12-09,2026-12-10,20,84448.86,garbled,0,0,0\n")
	if _, err := stbtSheetTables(dir, dir, false); err == nil {
		t.Error("an unreadable trade was taken")
	}
}
