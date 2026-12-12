package main

import (
	"context"
	"database/sql"
	"encoding/csv"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"serene/internal/cost"
	"serene/internal/market"
	"serene/internal/optbt"
	"serene/internal/scan"
)

// `serene research screens` replays the "Short term breakouts" and
// "Volume shockers" scans at each run time of the day on the F&O stocks' 1m
// spot bars, trades the hits intraday, and reports which run time works.

const (
	scanSTB = iota
	scanVS
	nScans
)

var scanNames = [nScans]string{"STB", "VS"}

const (
	exitEOD    = iota // square off 15:15
	exitSL1TP2        // 1% stop, 2% target, else 15:15
	exitDayLow        // stop at the day's low so far (high for shorts), else 15:15
	exitTrail1        // 1% trail from the best price since entry, else 15:15
	nExits
)

var exitNames = [nExits]string{"eod", "sl1tp2", "daylow", "trail1"}

const (
	ckFirstSlot = 5      // 09:20, minutes after 09:15
	ckLastSlot  = 315    // 14:30
	ckStep      = 5      // minutes
	ckSquare    = 360    // 15:15: exit at the open of this minute
	ckAlert     = -1     // slot key for alert mode: each stock's first hit, any time
	ckPosition  = 100000 // ₹ per position
)

// ckEvent is one scan hit: a stock satisfying a scan at a run time, with the
// exit prices of each rule for a trade entered at the next minute's open.
type ckEvent struct {
	ord   int // trading day ordinal
	date  market.Date
	sym   string
	slot  int
	scan  uint8
	first bool
	up    bool // LTP above the previous close: long; else short
	rank  float64
	entry float64
	exits [nExits]float64
	// contra: exit prices for the opposite side (a short on a long signal)
	contra [nExits]float64
}

type ckCell struct {
	scan, dir, slot, n, exit int
}

// directions: 0 = trade the day's move, 1 = long only, 2 = short only.
var dirNames = [3]string{"move", "long", "short"}

var ckNs = []int{3, 5, 10}

type ckTradeStats struct {
	trades, wins     int
	sumWin, sumLoss  float64
	hitDays, hitsSum int
}

func runScreensResearch(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("research screens", flag.ContinueOnError)
	spotDir := fs.String("spot", "data/equities/fyers_spot1m", "1m stock spot cache (underlying=SYM/*.parquet)")
	dailyDir := fs.String("daily", filepath.Join(os.Getenv("HOME"), "INSIGHTS/fyers/daily"), "Fyers daily bars (underlying=SYM.parquet)")
	costsPath := fs.String("costs", "configs/costs_eq.yaml", "equity intraday charges")
	fromS := fs.String("from", "2022-01-01", "first day")
	splitS := fs.String("split", "2024-01-01", "holdout starts here")
	slipBps := fs.Float64("slip-bps", 5, "slippage each side, basis points")
	out := fs.String("out", "reports/screens-cells.csv", "every cell's research metrics")
	pick := fs.String("pick", "", "holdout: one pre-chosen cell scan,dir,HH:MM|alert,N,exit (e.g. VS,move,09:45,5,eod)")
	unseal := fs.Bool("unseal", false, "with --pick: report the holdout")
	workers := fs.Int("workers", 8, "stocks read at once")
	dump := fs.String("dump", "", "write every scan hit with its exit prices to this CSV")
	if err := fs.Parse(args); err != nil {
		return err
	}
	from, err := market.ParseDate(*fromS)
	if err != nil {
		return err
	}
	split, err := market.ParseDate(*splitS)
	if err != nil {
		return err
	}
	if *unseal && *pick == "" {
		return errors.New("--unseal needs --pick: the holdout is opened for one pre-chosen cell only")
	}
	costs, err := cost.Load(*costsPath)
	if err != nil {
		return err
	}
	dirs, err := filepath.Glob(filepath.Join(*spotDir, "underlying=*"))
	if err != nil || len(dirs) == 0 {
		return fmt.Errorf("no spot cache in %s", *spotDir)
	}
	db, err := sql.Open("duckdb", "")
	if err != nil {
		return err
	}
	defer db.Close()

	start := time.Now()
	var (
		mu     sync.Mutex
		events []ckEvent
		days   = map[market.Date]bool{}
		done   int
		errs   []string
	)
	jobs := make(chan string)
	var wg sync.WaitGroup
	for w := 0; w < *workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for d := range jobs {
				sym := strings.TrimPrefix(filepath.Base(d), "underlying=")
				evs, ds, err := ckStock(ctx, db, d, filepath.Join(*dailyDir, "underlying="+sym+".parquet"), sym, from)
				mu.Lock()
				if err != nil {
					errs = append(errs, sym+": "+err.Error())
				}
				events = append(events, evs...)
				for _, x := range ds {
					days[x] = true
				}
				done++
				if done%50 == 0 {
					fmt.Fprintf(os.Stderr, "%d/%d stocks, %d hits, %s\n", done, len(dirs), len(events), time.Since(start).Round(time.Second))
				}
				mu.Unlock()
			}
		}()
	}
	for _, d := range dirs {
		jobs <- d
	}
	close(jobs)
	wg.Wait()
	if len(errs) > 0 {
		fmt.Fprintf(os.Stderr, "%d stocks skipped: %s\n", len(errs), strings.Join(errs[:min(5, len(errs))], "; "))
	}
	cal := make([]market.Date, 0, len(days))
	for d := range days {
		cal = append(cal, d)
	}
	if len(cal) == 0 {
		return errors.New("no trading days read")
	}
	sort.Slice(cal, func(i, j int) bool { return cal[i].Before(cal[j]) })
	ordOf := map[market.Date]int{}
	for i, d := range cal {
		ordOf[d] = i
	}
	for i := range events {
		events[i].ord = ordOf[events[i].date]
	}
	nResearch := 0
	for _, d := range cal {
		if d.Before(split) {
			nResearch++
		}
	}
	fmt.Printf("screens: %d stocks, %d trading days (%s → %s; research to %s), %d scan hits, %s\n\n",
		len(dirs), len(cal), cal[0], cal[len(cal)-1], split.AddDays(-1), len(events), time.Since(start).Round(time.Second))

	if *dump != "" {
		if err := ckDump(*dump, events); err != nil {
			return err
		}
	}
	if *pick != "" {
		c, err := parseCKCell(*pick)
		if err != nil {
			return err
		}
		return ckReportPick(events, c, split, costs, *slipBps, *unseal)
	}
	res := ckAggregate(events, func(e *ckEvent) bool { return e.date.Before(split) }, costs, *slipBps, nil)
	return ckReport(res, nResearch, *out)
}

// ckStock reads one stock's daily history and 1m spot, and returns every scan
// hit from `from` with its exit prices, plus the days it traded.
func ckStock(ctx context.Context, db *sql.DB, spotDir, dailyPath, sym string, from market.Date) ([]ckEvent, []market.Date, error) {
	type dd struct {
		date market.Date
		day  scan.Day
	}
	var hist []dd
	rows, err := db.QueryContext(ctx, `SELECT date, close, volume FROM read_parquet(?) WHERE close > 0 ORDER BY date`, dailyPath)
	if err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		var t time.Time
		var c, v int64
		if err := rows.Scan(&t, &c, &v); err != nil {
			rows.Close()
			return nil, nil, err
		}
		hist = append(hist, dd{market.DateOf(t), scan.Day{Close: float64(c) / 100, Volume: float64(v)}})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rows, err = db.QueryContext(ctx, `SELECT ts, open, high, low, close, volume FROM read_parquet(?) ORDER BY ts`,
		filepath.Join(spotDir, "*.parquet"))
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var (
		out   []ckEvent
		days  []market.Date
		cur   market.Date
		bars  [376]minuteBar // by minute after 09:15
		hi    int            // first history day on or after cur
		flush func()
	)
	flush = func() {
		if cur.IsZero() || cur.Before(from) {
			return
		}
		for hi < len(hist) && hist[hi].date.Before(cur) {
			hi++
		}
		days = append(days, cur)
		h := make(scan.Hist, hi)
		for i := 0; i < hi; i++ {
			h[i] = hist[i].day
		}
		out = append(out, ckDay(cur, sym, h, &bars)...)
	}
	for rows.Next() {
		var t time.Time
		var o, hh, l, c, v int64
		if err := rows.Scan(&t, &o, &hh, &l, &c, &v); err != nil {
			return nil, nil, err
		}
		ist := t.Add(330 * time.Minute) // stored as UTC wall time
		d := market.Date{Year: ist.Year(), Month: ist.Month(), Day: ist.Day()}
		if d != cur {
			flush()
			cur = d
			bars = [376]minuteBar{}
		}
		m := ist.Hour()*60 + ist.Minute() - (9*60 + 15)
		if m < 0 || m >= len(bars) {
			continue
		}
		bars[m] = minuteBar{ok: true, o: float64(o) / 100, h: float64(hh) / 100, l: float64(l) / 100, c: float64(c) / 100, v: float64(v)}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	flush()
	return out, days, nil
}

type minuteBar struct {
	ok         bool
	o, h, l, c float64
	v          float64
}

// ckDay runs both scans at every slot of one day and simulates the exits.
func ckDay(d market.Date, sym string, h scan.Hist, bars *[376]minuteBar) []ckEvent {
	if len(h) < 20 {
		return nil
	}
	prev := h[len(h)-1].Close
	var (
		out          []ckEvent
		cumV, ltp    float64
		dayLo, dayHi = math.Inf(1), math.Inf(-1)
		m            int
		fired        [nScans]bool
	)
	for slot := ckFirstSlot; slot <= ckLastSlot; slot += ckStep {
		for ; m < slot; m++ {
			if b := bars[m]; b.ok {
				cumV += b.v
				ltp = b.c
				dayLo, dayHi = min(dayLo, b.l), max(dayHi, b.h)
			}
		}
		if ltp <= 0 {
			continue
		}
		e := slot // entry bar: the first bar at or after the slot, within 2 minutes
		for e < slot+3 && !bars[e].ok {
			e++
		}
		if e == slot+3 {
			continue
		}
		p := scan.Partial{LTP: ltp, Volume: cumV}
		up := ltp > prev
		for s := 0; s < nScans; s++ {
			var ok bool
			var rank float64
			if s == scanSTB {
				ok, rank = scan.STB(h, p)
			} else {
				ok, rank = scan.VS(h, p)
			}
			if !ok {
				continue
			}
			ev := ckEvent{date: d, sym: sym, slot: slot, scan: uint8(s), first: !fired[s], up: up, rank: rank, entry: bars[e].o}
			fired[s] = true
			stop, cstop := dayLo, dayHi
			if !up {
				stop, cstop = dayHi, dayLo
			}
			for x := 0; x < nExits; x++ {
				ev.exits[x] = ckExit(bars, e, ev.entry, up, x, stop)
				ev.contra[x] = ckExit(bars, e, ev.entry, !up, x, cstop)
			}
			if ev.exits[exitEOD] > 0 {
				out = append(out, ev)
			}
		}
	}
	return out
}

// ckExit walks the minute bars from the entry bar and returns the exit price
// of one rule; 0 if there is no bar to exit on. A stop and a target in the
// same bar count as the stop.
func ckExit(bars *[376]minuteBar, e int, entry float64, long bool, rule int, dayStop float64) float64 {
	sgn := 1.0
	if !long {
		sgn = -1
	}
	var stop, target float64
	switch rule {
	case exitSL1TP2:
		stop, target = entry*(1-0.01*sgn), entry*(1+0.02*sgn)
	case exitDayLow:
		stop = dayStop
	case exitTrail1:
		stop = entry * (1 - 0.01*sgn)
	}
	best := entry
	last := 0.0
	for m := e; m < ckSquare; m++ {
		b := bars[m]
		if !b.ok {
			continue
		}
		if rule != exitEOD {
			// against: the price moved through the stop (o, l for longs).
			if (long && b.o <= stop) || (!long && b.o >= stop) {
				return b.o
			}
			if (long && b.l <= stop) || (!long && b.h >= stop) {
				return stop
			}
			if target > 0 {
				if (long && b.o >= target) || (!long && b.o <= target) {
					return b.o
				}
				if (long && b.h >= target) || (!long && b.l <= target) {
					return target
				}
			}
			if rule == exitTrail1 {
				if long {
					best = max(best, b.h)
				} else {
					best = min(best, b.l)
				}
				stop = best * (1 - 0.01*sgn)
			}
		}
		last = b.c
	}
	if b := bars[ckSquare]; b.ok {
		return b.o
	}
	return last
}

// ckResult is one cell's accumulated result over a window.
type ckResult struct {
	cell ckCell
	acc  *optbt.Acc
	ts   ckTradeStats
}

func dirOK(dir int, up bool) bool {
	return dir == 0 || (dir == 1) == up
}

// ckSide is the side a cell trades an event on and its exit prices. STB's
// hits are all up days: dir long trades with the breakout, dir short against
// it (contra). VS trades the day's move, or only the up or down days.
func ckSide(scan, dir int, e *ckEvent) (long bool, exits *[nExits]float64) {
	if scan == scanSTB && dir == 2 {
		return !e.up, &e.contra
	}
	return e.up, &e.exits
}

// ckAggregate picks each day's trades for every cell and accumulates them.
// only, if set, limits the run to that one cell.
func ckAggregate(events []ckEvent, keep func(*ckEvent) bool, costs *cost.Schedule, slipBps float64, only *ckCell) map[ckCell]*ckResult {
	// group: scan, slot (or alert), ord → events
	type key struct{ scan, slot, ord int }
	groups := map[key][]*ckEvent{}
	for i := range events {
		e := &events[i]
		if !keep(e) {
			continue
		}
		k := key{int(e.scan), e.slot, e.ord}
		groups[k] = append(groups[k], e)
		if e.first {
			k.slot = ckAlert
			groups[k] = append(groups[k], e)
		}
	}
	keys := make([]key, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.scan != b.scan {
			return a.scan < b.scan
		}
		if a.slot != b.slot {
			return a.slot < b.slot
		}
		return a.ord < b.ord
	})
	res := map[ckCell]*ckResult{}
	get := func(c ckCell) *ckResult {
		r := res[c]
		if r == nil {
			r = &ckResult{cell: c, acc: &optbt.Acc{}}
			res[c] = r
		}
		return r
	}
	for _, k := range keys {
		evs := groups[k]
		if k.slot == ckAlert {
			sort.SliceStable(evs, func(i, j int) bool {
				if evs[i].slot != evs[j].slot {
					return evs[i].slot < evs[j].slot
				}
				return evs[i].rank > evs[j].rank
			})
		} else {
			sort.SliceStable(evs, func(i, j int) bool { return evs[i].rank > evs[j].rank })
		}
		for dir := 0; dir < 3; dir++ {
			if k.scan == scanSTB && dir == 0 {
				continue // STB hits are all up days: long, or short as a contra trade
			}
			var picked []*ckEvent
			for _, e := range evs {
				if k.scan == scanSTB || dirOK(dir, e.up) {
					picked = append(picked, e)
				}
			}
			if len(picked) == 0 {
				continue
			}
			for _, n := range ckNs {
				for x := 0; x < nExits; x++ {
					c := ckCell{k.scan, dir, k.slot, n, x}
					if only != nil && c != *only {
						continue
					}
					r := get(c)
					r.ts.hitDays++
					r.ts.hitsSum += len(picked)
					day := optbt.DayResult{Date: picked[0].date, Ord: k.ord, Margin: float64(n * ckPosition)}
					for _, e := range picked[:min(n, len(picked))] {
						long, exits := ckSide(k.scan, dir, e)
						g, net, ns := ckTradePnL(e, long, exits[x], costs, slipBps)
						day.Gross += g
						day.Net += net
						day.NetSlip += ns
						r.ts.trades++
						if ns > 0 {
							r.ts.wins++
							r.ts.sumWin += ns
						} else {
							r.ts.sumLoss -= ns
						}
					}
					r.acc.Add(&day)
				}
			}
		}
	}
	return res
}

// ckTradePnL is one ₹1L position's P&L: gross, after charges, after charges
// and slippage.
func ckTradePnL(e *ckEvent, long bool, out float64, costs *cost.Schedule, slipBps float64) (gross, net, netSlip float64) {
	in := e.entry
	qty := math.Floor(ckPosition / in)
	if qty < 1 {
		return 0, 0, 0
	}
	sgn := 1.0
	if !long {
		sgn = -1
	}
	gross = sgn * (out - in) * qty
	slip := slipBps / 1e4
	inS, outS := in*(1+slip*sgn), out*(1-slip*sgn)
	inst := market.Instrument{Exchange: market.NSE, Kind: market.KindEquity, Underlying: e.sym, LotSize: 1}
	t := e.date.At(10, 0)
	buyP, sellP := in, out
	if !long {
		buyP, sellP = out, in
	}
	ch := 0.0
	for _, f := range []market.Fill{
		{Instrument: inst, Side: market.Buy, Qty: int64(qty), Price: rupeesToPaise(buyP), Time: t},
		{Instrument: inst, Side: market.Sell, Qty: int64(qty), Price: rupeesToPaise(sellP), Time: t},
	} {
		c, err := costs.Charges(f)
		if err != nil {
			panic(err) // the schedule covers 2021 on; a gap is a config error
		}
		ch += c.Rupees()
	}
	net = gross - ch
	netSlip = sgn*(outS-inS)*qty - ch
	return gross, net, netSlip
}

func slotName(s int) string {
	if s == ckAlert {
		return "alert"
	}
	m := 9*60 + 15 + s
	return fmt.Sprintf("%02d:%02d", m/60, m%60)
}

func parseCKCell(s string) (ckCell, error) {
	p := strings.Split(s, ",")
	if len(p) != 5 {
		return ckCell{}, fmt.Errorf("--pick wants scan,dir,HH:MM|alert,N,exit, got %q", s)
	}
	idx := func(names []string, v string) int {
		for i, n := range names {
			if strings.EqualFold(n, v) {
				return i
			}
		}
		return -1
	}
	c := ckCell{scan: idx(scanNames[:], p[0]), dir: idx(dirNames[:], p[1]), exit: idx(exitNames[:], p[4])}
	if p[2] == "alert" {
		c.slot = ckAlert
	} else {
		t, err := time.Parse("15:04", p[2])
		if err != nil {
			return c, err
		}
		c.slot = t.Hour()*60 + t.Minute() - (9*60 + 15)
	}
	n, err := strconv.Atoi(p[3])
	if err != nil {
		return c, err
	}
	c.n = n
	if c.scan < 0 || c.dir < 0 || c.exit < 0 {
		return c, fmt.Errorf("--pick: unknown scan, direction or exit in %q", s)
	}
	return c, nil
}

// ckRow is the reported view of one cell.
type ckRow struct {
	c       ckCell
	s       optbt.Summary
	trades  int
	win     float64
	exp     float64 // ₹ per trade after costs and slippage
	expR    float64 // per ₹ of average loss
	hitsDay float64 // scan hits per trading day before the top-N cut
	pass    bool
}

func ckRowOf(r *ckResult, nDays int) ckRow {
	s := r.acc.Summary()
	row := ckRow{c: r.cell, s: s, trades: r.ts.trades}
	if r.ts.trades > 0 {
		n := float64(r.ts.trades)
		row.win = float64(r.ts.wins) / n * 100
		row.exp = (r.ts.sumWin - r.ts.sumLoss) / n
		if losses := r.ts.trades - r.ts.wins; losses > 0 {
			row.expR = row.exp / (r.ts.sumLoss / float64(losses))
		}
	}
	row.hitsDay = float64(r.ts.hitsSum) / float64(nDays)
	row.pass = s.MDDPct < 10 && row.exp > 0 && row.trades >= 100
	return row
}

func ckReport(res map[ckCell]*ckResult, nDays int, outPath string) error {
	rows := make([]ckRow, 0, len(res))
	for _, r := range res {
		rows = append(rows, ckRowOf(r, nDays))
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := rows[i].c, rows[j].c
		if a.scan != b.scan {
			return a.scan < b.scan
		}
		if a.dir != b.dir {
			return a.dir < b.dir
		}
		if a.slot != b.slot {
			return a.slot < b.slot
		}
		if a.n != b.n {
			return a.n < b.n
		}
		return a.exit < b.exit
	})
	if err := ckWriteCSV(outPath, rows); err != nil {
		return err
	}
	fmt.Println("Research window only. Capital = ₹1L × N positions (notional, no MIS leverage); MDD % on that.")
	fmt.Println("Each row: the run time's best cell over N ∈ {3,5,10} × exit, picked by MDD < 10% and ≥100 trades first, then expectancy.")
	fmt.Println("hits/d = stocks the scan lists at that time, average per trading day (before the top-N cut).")
	years := map[int]bool{}
	for _, r := range rows {
		for y := range r.s.ROI {
			years[y] = true
		}
	}
	var ys []int
	for y := range years {
		ys = append(ys, y)
	}
	sort.Ints(ys)
	for s := 0; s < nScans; s++ {
		for dir := 0; dir < 3; dir++ {
			best := map[int]ckRow{}
			var slots []int
			for _, r := range rows {
				if r.c.scan != s || r.c.dir != dir {
					continue
				}
				b, ok := best[r.c.slot]
				if !ok {
					slots = append(slots, r.c.slot)
				}
				if !ok || ckBetter(r, b) {
					best[r.c.slot] = r
				}
			}
			if len(slots) == 0 {
				continue
			}
			sort.Ints(slots)
			fmt.Printf("\n%s %s\n", scanNames[s], dirNames[dir])
			fmt.Printf("%-6s %6s %-7s %3s | %6s %8s %9s | %8s %6s %5s |", "time", "hits/d", "exit", "N", "MDD%", "MDD ₹", "dd/rec d", "E/trade", "E/L", "win%")
			for _, y := range ys {
				fmt.Printf(" %6d", y)
			}
			fmt.Printf(" | %6s %10s %5s\n", "trades", "net ₹", "t")
			for _, sl := range slots {
				r := best[sl]
				mark := " "
				if r.pass {
					mark = "✓"
				}
				rec := "not rec"
				if r.s.RecDays >= 0 {
					rec = fmt.Sprintf("%d/%d", r.s.MDDDays, r.s.RecDays)
				} else {
					rec = fmt.Sprintf("%d/–", r.s.MDDDays)
				}
				fmt.Printf("%-6s %6.1f %-7s %3d |%s%5.1f %8.0f %9s | %8.0f %6.2f %5.1f |", slotName(sl), r.hitsDay, exitNames[r.c.exit], r.c.n, mark, r.s.MDDPct, r.s.MDD, rec, r.exp, r.expR, r.win)
				for _, y := range ys {
					fmt.Printf(" %5.1f%%", r.s.ROI[y])
				}
				fmt.Printf(" | %6d %10.0f %5.2f\n", r.trades, r.s.NetSlip, r.s.T)
			}
			// heat grid: net ₹k by run time × exit at N = 5
			fmt.Printf("  net ₹k at N=5, by exit: %s\n", strings.Join(exitNames[:], " / "))
			byKey := map[ckCell]ckRow{}
			for _, r := range rows {
				byKey[r.c] = r
			}
			for _, sl := range slots {
				fmt.Printf("  %-6s", slotName(sl))
				for x := 0; x < nExits; x++ {
					r, ok := byKey[ckCell{s, dir, sl, 5, x}]
					if !ok {
						fmt.Printf(" %8s", "–")
						continue
					}
					fmt.Printf(" %8.0f", r.s.NetSlip/1000)
				}
				fmt.Println()
			}
		}
	}
	fmt.Printf("\nall cells: %s\n", outPath)
	return nil
}

// ckBetter ranks cells: passing first, then expectancy per trade.
func ckBetter(a, b ckRow) bool {
	if a.pass != b.pass {
		return a.pass
	}
	return a.exp > b.exp
}

func ckWriteCSV(path string, rows []ckRow) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	w := csv.NewWriter(f)
	_ = w.Write([]string{"scan", "dir", "time", "n", "exit", "mdd_pct", "mdd_rs", "mdd_days", "rec_days", "exp_trade", "exp_per_loss", "win_pct", "roi_min_year", "trades", "days", "net_slip", "net", "gross", "t", "hits_per_day", "pass"})
	for _, r := range rows {
		_ = w.Write([]string{scanNames[r.c.scan], dirNames[r.c.dir], slotName(r.c.slot), strconv.Itoa(r.c.n), exitNames[r.c.exit],
			f2(r.s.MDDPct), f0(r.s.MDD), strconv.Itoa(r.s.MDDDays), strconv.Itoa(r.s.RecDays), f0(r.exp), f2(r.expR), f2(r.win), f2(r.s.ROIMin),
			strconv.Itoa(r.trades), strconv.Itoa(r.s.N), f0(r.s.NetSlip), f0(r.s.Net), f0(r.s.Gross), f2(r.s.T), f2(r.hitsDay), strconv.FormatBool(r.pass)})
	}
	w.Flush()
	return w.Error()
}

func f0(v float64) string { return strconv.FormatFloat(v, 'f', 0, 64) }
func f2(v float64) string { return strconv.FormatFloat(v, 'f', 2, 64) }

// ckReportPick prints one pre-chosen cell on the research window and, with
// unseal, on the holdout.
func ckReportPick(events []ckEvent, c ckCell, split market.Date, costs *cost.Schedule, slipBps float64, unseal bool) error {
	windows := []struct {
		name string
		keep func(*ckEvent) bool
	}{{"research", func(e *ckEvent) bool { return e.date.Before(split) }}}
	if unseal {
		windows = append(windows, struct {
			name string
			keep func(*ckEvent) bool
		}{"holdout", func(e *ckEvent) bool { return !e.date.Before(split) }})
	}
	fmt.Printf("cell %s %s %s N=%d exit=%s\n", scanNames[c.scan], dirNames[c.dir], slotName(c.slot), c.n, exitNames[c.exit])
	for _, w := range windows {
		res := ckAggregate(events, w.keep, costs, slipBps, &c)
		r, ok := res[c]
		if !ok {
			fmt.Printf("%s: no trades\n", w.name)
			continue
		}
		row := ckRowOf(r, max(1, r.acc.N))
		rec := "not recovered"
		if row.s.RecDays >= 0 {
			rec = strconv.Itoa(row.s.RecDays)
		}
		fmt.Printf("%-8s MDD %.1f%% (₹%.0f) dd %d d, rec %s | E/trade ₹%.0f, E/L %.2f, win %.1f%% | trades %d, net ₹%.0f, t %.2f | ROI",
			w.name, row.s.MDDPct, row.s.MDD, row.s.MDDDays, rec, row.exp, row.expR, row.win, row.trades, row.s.NetSlip, row.s.T)
		var ys []int
		for y := range row.s.ROI {
			ys = append(ys, y)
		}
		sort.Ints(ys)
		for _, y := range ys {
			fmt.Printf(" %d %.1f%%", y, row.s.ROI[y])
		}
		fmt.Println()
	}
	return nil
}

func ckDump(path string, events []ckEvent) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	w := csv.NewWriter(f)
	hdr := []string{"date", "sym", "time", "scan", "first", "up", "rank", "entry"}
	hdr = append(hdr, exitNames[:]...)
	_ = w.Write(hdr)
	for _, e := range events {
		row := []string{e.date.String(), e.sym, slotName(e.slot), scanNames[e.scan], strconv.FormatBool(e.first), strconv.FormatBool(e.up), f2(e.rank * 100), f2(e.entry)}
		for _, x := range e.exits {
			row = append(row, f2(x))
		}
		_ = w.Write(row)
	}
	w.Flush()
	return w.Error()
}
