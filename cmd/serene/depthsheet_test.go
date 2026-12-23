package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"serene/internal/cost"
	"serene/internal/gsheet"
	"serene/internal/market"
	"serene/internal/paper"
)

func TestDepthSheetTables(t *testing.T) {
	costs, err := cost.Load(filepath.Join("..", "..", "configs", "costs.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	d, _ := market.ParseDate("2026-12-03")
	legs := []depthLeg{{Right: market.Call, Strike: 25800, Expiry: d.AddDays(5), Lot: 65}, {Right: market.Put, Strike: 25800, Expiry: d.AddDays(5), Lot: 65}}
	r := newDepthRun(d, legs)
	trade := func(l depthLeg, entry, exit time.Time) paper.ImbTrade {
		x := paper.ImbTrade{Strategy: paper.OBI, Feed: "upstox", Leg: depthLegName(l), Right: l.Right, Lot: 65, Entry: entry, Buy: 10005, Signal: 0.51234, Spread: 5}
		if !exit.IsZero() {
			x.Exit, x.Sell, x.Why = exit, 10510, "target"
		}
		return x
	}
	// Both sides bought in the same second must stay two rows.
	at := d.At(10, 0)
	r.imbs["obi/upstox"].Trades = []paper.ImbTrade{trade(legs[1], at, at.Add(time.Minute)), trade(legs[0], at, at.Add(time.Minute))}
	reports := t.TempDir()
	before, err := depthSheetTables(reports, r, costs)
	if err != nil {
		t.Fatal(err)
	}
	others := 0
	for _, x := range before[1:] {
		others += len(x.Rows)
	}
	if len(before) != 6 || before[0].Tab != "Upstox OBI" || len(before[0].Rows) != 2 || others != 0 {
		t.Fatalf("tables %+v", before)
	}
	if got := before[0].Rows[0]; got[0] != "2026-12-03 10:00:00 CE" || got[8] != "Target" || len(got) != len(depthSheetHeader) {
		t.Errorf("row %v", got)
	}
	// Once in the report, the same trades give the same rows, not more.
	if err := depthClose(r, depthOpts{dir: t.TempDir(), reports: reports}, costs); err == nil {
		t.Fatal("the marker's folder is missing, yet no error") // the report is written before it
	}
	for _, run := range []*depthRun{r, nil} {
		after, err := depthSheetTables(reports, run, costs)
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(after) != fmt.Sprint(before) {
			t.Errorf("from the report\n%v\nwant\n%v", after, before)
		}
	}
}

func TestDepthSheetOpenRow(t *testing.T) {
	r, start := openDepthRun(t)
	ts, err := depthSheetTables(t.TempDir(), r, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(ts[0].Rows) != 1 {
		t.Fatalf("rows %v", ts[0].Rows)
	}
	row := ts[0].Rows[0]
	if len(row) != len(depthSheetHeader) || row[0] != depthSheetID(start.Add(30*time.Second), market.Call) || row[8] != "Open" || row[11] != "" {
		t.Errorf("open row %v", row)
	}
}

// openDepthRun is a run holding one Upstox OBI trade, bought 30 s after start.
func openDepthRun(t *testing.T) (*depthRun, time.Time) {
	t.Helper()
	d, _ := market.ParseDate("2026-12-03")
	r := newDepthRun(d, []depthLeg{{Right: market.Call, Strike: 25800, Expiry: d.AddDays(5), Lot: 65, Fyers: "NSE:CE", UpstoxKey: "NSE_FO|1"}})
	start, n := d.At(10, 0), r.tradeCount()
	for i := 0; i <= 30; i++ {
		r.apply(depthFrame{Feed: "upstox", Recv: start.Add(time.Duration(i) * time.Second), Data: upFrame("NSE_FO|1", 300, 100, 100, 100.05)})
	}
	if r.tradeCount() == n {
		t.Fatal("the entry didn't change the trade count")
	}
	return r, start
}

func TestDepthSheetRetries(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	tries, wrote := 0, make(chan int)
	s := &depthSheet{in: make(chan []gsheet.Table, 1), retry: time.Millisecond, write: func(context.Context, []gsheet.Table) error {
		if tries++; tries < 3 {
			return errors.New("no network")
		}
		wrote <- tries
		return nil
	}}
	go s.run(ctx)
	s.update(t.TempDir(), nil, nil)
	select {
	case n := <-wrote:
		if n != 3 {
			t.Errorf("written on try %d", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("never written")
	}
	var none *depthSheet
	none.update("", nil, nil)
}
