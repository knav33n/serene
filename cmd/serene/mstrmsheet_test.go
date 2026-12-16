package main

import (
	"fmt"
	"testing"

	"serene/internal/market"
	"serene/internal/regime"
)

func TestMstrmTables(t *testing.T) {
	d := market.Date{Year: 2026, Month: 12, Day: 15}
	ts := rocTables([]regime.ROCDay{{Date: d, Nifty: regime.IndexROC{Close: 25939.25, ROC: 11.1932}, Small: regime.IndexROC{Close: 19821.8, ROC: 22.5061}, EMA: 24199.2164}})
	ts = append(ts, sectorTables(d, "Healthcare 26, Capital Goods 8")...)
	want := []string{
		"NIFTY 50 [2026-12-15 25939.25 11.19 24199.22 1740.03 7.19]",
		"Smallcap 100 [2026-12-15 19821.8 22.51]",
		"Leading sectors [2026-12-15 Healthcare 26, Capital Goods 8]",
	}
	for i, x := range ts {
		if got := fmt.Sprint(x.Tab, " ", x.Rows[0]); got != want[i] {
			t.Errorf("got %s, want %s", got, want[i])
		}
		if len(x.Rows[0]) != len(x.Header) {
			t.Errorf("%s: %d cells, %d headers", x.Tab, len(x.Rows[0]), len(x.Header))
		}
	}
}
