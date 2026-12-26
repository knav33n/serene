package main

import (
	"compress/gzip"
	"encoding/json"
	"math"
	"os"
	"strconv"
	"testing"
	"time"

	"serene/internal/cost"
	"serene/internal/kite"
	"serene/internal/market"
	"serene/internal/paper"
)

type momReplay struct {
	Index   string
	Day     string
	Step    float64
	Spot    []float64
	Bars    map[string][5][]float64
	Signals [][3]any
}

// The backtest's reference days, sent through the service's book as ticks:
// each bar its open, high, low and close, 10 seconds apart from the 5th.
func TestMomBookReplay(t *testing.T) {
	f, err := os.Open("../../internal/paper/testdata/expmom_golden.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var days []momReplay
	if err := json.NewDecoder(z).Decode(&days); err != nil {
		t.Fatal(err)
	}
	costs, err := cost.Load("../../configs/costs.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg := paper.DefaultMom()
	all := &momState{}
	for _, g := range days {
		for _, restart := range []bool{false, true} {
			d, _ := market.ParseDate(g.Day)
			x := momIndices[0]
			if g.Index == "SENSEX" {
				x = momIndices[1]
			}
			var ins []kite.Instrument
			token := map[string]int64{}
			for k := range g.Bars {
				strike, _ := strconv.ParseFloat(k[:len(k)-2], 64)
				token[k] = int64(len(ins) + 1)
				ins = append(ins, kite.Instrument{Token: token[k], Symbol: k, Name: g.Index, Type: k[len(k)-2:], Strike: strike, Expiry: d, LotSize: 20})
			}
			st := &momDayState{Day: d, Index: g.Index, Lot: 20}
			b := newMomBook(cfg, x, d, st, ins, d.At(9, 14))
			feed := func(from, to int) {
				for i := from; i < to; i++ {
					start := d.At(9, 15).Add(time.Duration(i) * time.Minute)
					b.clock(start.Add(500 * time.Millisecond)) // too early: the bar isn't closed yet
					b.index(kite.Tick{LTP: g.Spot[i], Exchange: start}, start)
					b.need()
					for n, sec := range []int{0, 15, 30, 59} {
						at := start.Add(time.Duration(sec) * time.Second)
						for k, bar := range g.Bars {
							if c := b.byToken[token[k]]; c != nil && bar[4][i] > 0 {
								p := bar[n][i]
								b.option(c, kite.Tick{Token: token[k], LTP: p, Exchange: at, LastTrade: at, Bid: p, Ask: p, BidQty: 20, AskQty: 20}, at)
							}
						}
						b.clock(at.Add(1100 * time.Millisecond))
					}
				}
			}
			if restart { // a new book from the saved state, its bars from history
				feed(0, 100)
				raw, _ := json.Marshal(st)
				st = &momDayState{}
				if err := json.Unmarshal(raw, st); err != nil {
					t.Fatal(err)
				}
				old := b
				b = newMomBook(cfg, x, d, st, ins, d.At(9, 15).Add(100*time.Minute))
				b.last = g.Spot[100]
				b.spot = old.spot
				for _, c := range b.need() {
					var cs []kite.Candle
					for i := range 100 {
						if bar := g.Bars[c.in.Symbol]; bar[3][i] > 0 {
							cs = append(cs, kite.Candle{Time: d.At(9, 15).Add(time.Duration(i) * time.Minute), Close: bar[3][i], Volume: int64(bar[4][i])})
						}
					}
					momFill(&c.bars, d, cs)
				}
				feed(100, paper.MomMinutes)
			} else {
				feed(0, paper.MomMinutes)
			}
			if len(st.Trades) != cfg.MaxDay || st.open() != nil {
				t.Fatalf("%s %s: %d trades, open %v", g.Index, g.Day, len(st.Trades), st.open())
			}
			after := -1
			for n, tr := range st.Trades {
				want := -1
				for _, s := range g.Signals {
					if i := int(s[0].(float64)); i > after {
						want = i
						break
					}
				}
				if tr.Signal.Minute != want || tr.EnteredAt.Before(d.At(9, 15).Add(time.Duration(want+1)*time.Minute)) {
					t.Errorf("%s %s trade %d (restart %v): signal at minute %d entered %s, want %d", g.Index, g.Day, n+1, restart, tr.Signal.Minute, tr.EnteredAt, want)
				}
				after = momMinute(d, tr.ExitAt)
				if !restart {
					t.Logf("%s %s %s in %s %.2f out %s %.2f %s", g.Index, g.Day, tr.Symbol, tr.EnteredAt.In(market.IST).Format(time.TimeOnly), tr.Entry, tr.ExitAt.In(market.IST).Format(time.TimeOnly), tr.Exit, tr.Reason)
				}
			}
			if !restart {
				st.Done = true
				all.Days = append(all.Days, st)
			}
		}
	}
	tables, err := momTables(cfg, all, costs)
	if err != nil {
		t.Fatal(err)
	}
	if len(tables[0].Rows) != 8 || len(tables[1].Rows) != 4 {
		t.Fatalf("%d trades, %d days", len(tables[0].Rows), len(tables[1].Rows))
	}
	var net float64
	for _, tb := range tables {
		for _, r := range tb.Rows {
			if len(r) != len(tb.Header) {
				t.Fatalf("%s: row of %d cells, header %d", tb.Tab, len(r), len(tb.Header))
			}
			if tb.Tab == "Trades" {
				net += r[27].(float64)
			}
		}
	}
	if total := tables[1].Rows[3][7].(float64); math.Abs(total-net) > 0.1 {
		t.Fatalf("running total %v, trades %v", total, net)
	}
}

func TestMomNoAskAndLost(t *testing.T) {
	cfg := paper.DefaultMom()
	d := cfg.Start
	in := kite.Instrument{Token: 1, Symbol: "A", Name: "NIFTY", Type: "CE", Strike: 100, Expiry: d, LotSize: 65}
	st := &momDayState{Day: d, Index: "NIFTY", Lot: 65}
	b := newMomBook(cfg, momIndices[0], d, st, []kite.Instrument{in}, d.At(9, 14))
	b.last = 60
	b.need()
	b.pending, b.since = &paper.MomSignal{Minute: 6, Right: market.Call, Strike: 100, Price: 50}, d.At(9, 22)
	c := b.byToken[1]
	// a quote from before the bar ended doesn't count, and an offer has to be there
	c.tick, c.at = kite.Tick{Ask: 50}, d.At(9, 21)
	if b.fill(d.At(9, 22)) || b.option(c, kite.Tick{LTP: 50, Bid: 49}, d.At(9, 22).Add(time.Second)) || len(st.Trades) != 0 {
		t.Fatal("bought without an ask")
	}
	if !b.fill(d.At(9, 23)) || b.pending != nil || len(st.Notes) != 1 {
		t.Fatalf("signal not given up: %+v", st)
	}
	st.Trades = append(st.Trades, cfg.Buy(paper.MomSignal{Price: 50}, 1, "A", 1, 65, d.At(9, 30), 49, 50, 1))
	s := &momState{Days: []*momDayState{st}}
	if s.lose(d) || !s.lose(d.AddDays(1)) || st.open() != nil || !st.Trades[0].Lost {
		t.Fatalf("yesterday's trade: %+v", st.Trades[0])
	}
}
