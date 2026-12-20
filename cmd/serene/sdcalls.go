package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"serene/internal/data"
	"serene/internal/gsheet"
	"serene/internal/kite"
	"serene/internal/market"
)

// The WhatsApp channel "Multi-Asset Trading with SD" (Saanando Das). He posts
// charts, mostly of stocks to keep in view, and seldom a position of his own;
// he gives no exits. So each call is followed from the minute after its post,
// and what came of it is measured, not traded.

const sdSheet = "1FnwEsr-3cVnWdOhuQux4gOngOYQ-YlPkhQ2lzi9lLIo"

// sdCall is one post about one market, written by hand from the post and its
// chart into calls.json.
type sdCall struct {
	ID     string `json:"id"`
	Posted string `json:"posted"` // 2026-11-23 20:19
	// Kind is position (he says he has taken it), new (a stock or market he
	// points to) or update (one he says he pointed to before its move).
	Kind     string          `json:"kind"`
	Symbol   string          `json:"symbol"`
	Exchange market.Exchange `json:"exchange,omitempty"` // BSE; otherwise NSE
	// Contract is an MCX future's key in the Fyers store, the one whose price his chart showed.
	Contract string  `json:"contract,omitempty"`
	Side     string  `json:"side"` // long or short
	Chart    string  `json:"chart"`
	Price    float64 `json:"price,omitempty"` // on his chart; the post minute's close when it can't be read
	Stop     float64 `json:"stop,omitempty"`  // "Max stop" in his chart's table, or the one he wrote
	StopSaid bool    `json:"stop_said,omitempty"`
	Level    float64 `json:"level,omitempty"` // the line he marks or names
	Target   float64 `json:"target,omitempty"`
	Text     string  `json:"text"`
	Later    string  `json:"later,omitempty"`
}

// sdResult is what the market did after the post. Moves are in percent, in
// the call's direction.
type sdResult struct {
	Entry, Last              float64
	LastAt, StopAt, TargetAt time.Time
	Move, Best, Worst        float64
	// WithStop is the move with the stop kept to: at the stop, or at the open
	// of a bar that starts past it.
	WithStop float64
	Index    float64 // the index over the same time
}

func sdSigned(side string, from, to float64) float64 {
	m := (to/from - 1) * 100
	if side == "short" {
		m = -m
	}
	return m
}

// sdRestate puts his prices on the bars' terms: Kite restates old bars after a
// split or bonus, his chart had the prices of that day. A smaller difference
// is only told, as the chart may have been misread.
func sdRestate(c sdCall, posted time.Time, bars []kite.Candle) (sdCall, string) {
	at := 0.0
	for _, b := range bars {
		if b.Time.After(posted) {
			break
		}
		at = b.Close
	}
	if c.Price == 0 || at == 0 {
		return c, ""
	}
	f := at / c.Price
	switch {
	case f < 0.8 || f > 1.25:
		for _, x := range []*float64{&c.Price, &c.Stop, &c.Level, &c.Target} {
			*x *= f
		}
		return c, fmt.Sprintf("prices restated by %.4f (a split or bonus since the post?)", f)
	case math.Abs(f-1) > 0.01:
		return c, fmt.Sprintf("his chart said %g, the market %g", c.Price, at)
	}
	return c, ""
}

// sdReplay follows a call over the bars after its post's minute.
func sdReplay(c sdCall, posted time.Time, bars []kite.Candle) (sdResult, error) {
	r := sdResult{Entry: c.Price}
	short := c.Side == "short"
	for _, b := range bars {
		if !b.Time.After(posted) {
			if c.Price == 0 {
				r.Entry = b.Close
			}
			continue
		}
		if r.Entry == 0 {
			return r, errors.New("no price at the post")
		}
		up, down := sdSigned(c.Side, r.Entry, b.High), sdSigned(c.Side, r.Entry, b.Low)
		hitStop, hitTarget, gapped := b.Low <= c.Stop, b.High >= c.Target, b.Open <= c.Stop
		if short {
			up, down = down, up
			hitStop, hitTarget, gapped = b.High >= c.Stop, b.Low <= c.Target, b.Open >= c.Stop
		}
		r.Best, r.Worst = math.Max(r.Best, up), math.Min(r.Worst, down)
		if c.Stop != 0 && r.StopAt.IsZero() && hitStop {
			r.StopAt = b.Time
			out := c.Stop
			if gapped {
				out = b.Open
			}
			r.WithStop = sdSigned(c.Side, r.Entry, out)
		}
		if c.Target != 0 && r.TargetAt.IsZero() && hitTarget {
			r.TargetAt = b.Time
		}
		r.Last, r.LastAt = b.Close, b.Time
	}
	if r.LastAt.IsZero() { // nothing traded since
		r.Last, r.LastAt = r.Entry, posted
	}
	r.Move = sdSigned(c.Side, r.Entry, r.Last)
	if r.StopAt.IsZero() {
		r.WithStop = r.Move
	}
	return r, nil
}

func (c sdCall) check() (time.Time, error) {
	at, err := time.ParseInLocation(edgeTime, c.Posted, market.IST)
	if err != nil {
		return at, err
	}
	if c.ID == "" || c.Symbol == "" || c.Kind != "position" && c.Kind != "new" && c.Kind != "update" || c.Side != "long" && c.Side != "short" {
		return at, errors.New("needs an id, a symbol, a kind (position, new, update) and a side (long, short)")
	}
	if c.Price != 0 && c.Stop != 0 && (c.Side == "long") != (c.Stop < c.Price) {
		return at, fmt.Errorf("stop %g is on the wrong side of %g", c.Stop, c.Price)
	}
	if c.Price != 0 && c.Target != 0 && (c.Side == "long") != (c.Target > c.Price) {
		return at, fmt.Errorf("target %g is on the wrong side of %g", c.Target, c.Price)
	}
	return at, nil
}

func runSDCalls(ctx context.Context, args []string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	fs := flag.NewFlagSet("paper sd", flag.ContinueOnError)
	file := fs.String("calls", filepath.Join(home, "INSIGHTS/multi-asset-sd/calls.json"), "his calls, written by hand from the posts")
	mcxDir := fs.String("mcx", filepath.Join(home, "INSIGHTS/fyers/mcx"), "MCX minute bars (serene fyers sync)")
	sheet := fs.String("sheet", sdSheet, "Google Sheet to keep up to date; empty for none")
	key := fs.String("sheet-key", "secrets/google-sheets.json", "the service account's key file, when .env has no GOOGLE_SHEETS_KEY")
	indexName := fs.String("index", "NIFTY 500", "the NSE index to compare with")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var calls []sdCall
	if ok, err := readJSONFile(*file, &calls); err != nil || !ok {
		return errors.Join(err, fmt.Errorf("no calls read from %s", *file))
	}
	seen := map[string]bool{}
	first := time.Now()
	for _, c := range calls {
		at, err := c.check()
		if err == nil && seen[c.ID] {
			err = errors.New("its id is used twice")
		}
		if err != nil {
			return fmt.Errorf("call %s %s: %w", c.ID, c.Symbol, err)
		}
		seen[c.ID] = true
		if at.Before(first) {
			first = at
		}
	}
	kc, err := kiteClient(ctx)
	if err != nil {
		return err
	}
	store, err := data.Open(*mcxDir)
	if err != nil {
		return err
	}
	defer store.Close()
	p := &sdPrices{kc: kc, store: store, now: time.Now(), tokens: map[string]int64{}, bars: map[string][]kite.Candle{}}
	for _, x := range []string{"NSE", "BSE"} {
		in, err := kc.Instruments(ctx, x)
		if err != nil {
			return err
		}
		for _, i := range in {
			p.tokens[x+":"+i.Symbol] = i.Token
		}
	}
	index, err := p.stock(ctx, "NSE:"+*indexName, first)
	if err != nil {
		return err
	}
	results := map[string]sdResult{}
	var done []sdCall
	var errs []error
	for _, c := range calls {
		at, _ := c.check()
		var bars []kite.Candle
		if c.Contract != "" {
			bars, err = p.future(ctx, c.Symbol, c.Contract, at)
		} else {
			x := c.Exchange
			if x == "" {
				x = market.NSE
			}
			// every call of a stock shares one download, so it starts at the first
			bars, err = p.stock(ctx, string(x)+":"+c.Symbol, first)
		}
		var r sdResult
		if err == nil {
			var note string
			if c, note = sdRestate(c, at, bars); note != "" {
				fmt.Println("  " + c.ID + " " + c.Symbol + ": " + note)
			}
			r, err = sdReplay(c, at, bars)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s %s: %w", c.ID, c.Symbol, err))
			continue
		}
		r.Index = sdBetween(index, at, r.LastAt)
		results[c.ID] = r
		done = append(done, c)
		fmt.Printf("%-4s %s %-11s %-8s %-5s %9.2f → %9.2f  %+6.1f%%  best %+5.1f  worst %+5.1f  with stop %+5.1f  index %+5.1f  %s\n",
			c.ID, c.Posted, c.Symbol, c.Kind, c.Side, r.Entry, r.Last, r.Move, r.Best, r.Worst, r.WithStop, r.Index, sdStatus(c, r, p.now))
	}
	if *sheet != "" && len(done) > 0 {
		cl, err := openSheet(ctx, *key, *sheet)
		if err == nil {
			err = cl.Upsert(ctx, sdTables(done, results, p.now))
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// sdBetween is the percent change from the last close by from to the last by to.
func sdBetween(bars []kite.Candle, from, to time.Time) float64 {
	var a, b float64
	for _, x := range bars {
		if !x.Time.After(from) {
			a = x.Close
		}
		if !x.Time.After(to) {
			b = x.Close
		}
	}
	if a == 0 || b == 0 {
		return 0
	}
	return (b/a - 1) * 100
}

type sdPrices struct {
	kc     *kite.Client
	store  *data.Store
	now    time.Time
	tokens map[string]int64
	bars   map[string][]kite.Candle
}

// stock is a stock's minute bars from that day on, downloaded once.
func (p *sdPrices) stock(ctx context.Context, name string, from time.Time) ([]kite.Candle, error) {
	if b, ok := p.bars[name]; ok {
		return b, nil
	}
	token := p.tokens[name]
	if token == 0 {
		return nil, fmt.Errorf("kite doesn't list %s", name)
	}
	var out []kite.Candle
	for a := market.DateOf(from).At(9, 0); a.Before(p.now); {
		b := a.Add(kite.MinuteSpan - 24*time.Hour)
		if b.After(p.now) {
			b = p.now
		}
		cs, err := p.kc.Candles(ctx, token, "minute", a, b, false)
		if err != nil {
			return nil, err
		}
		out = append(out, cs...)
		a = b.Add(time.Second)
	}
	for len(out) > 0 && out[len(out)-1].Time.Add(time.Minute).After(p.now) { // still forming
		out = out[:len(out)-1]
	}
	p.bars[name] = out
	return out, nil
}

// future is one contract's stored minute bars from the post's day to its end.
func (p *sdPrices) future(ctx context.Context, name, contract string, from time.Time) ([]kite.Candle, error) {
	days, err := p.store.Days(name, market.DateOf(from), market.DateOf(p.now))
	if err != nil {
		return nil, err
	}
	var out []kite.Candle
	for _, d := range days {
		bars, err := p.store.DayBars(ctx, name, d)
		if err != nil {
			return nil, err
		}
		for _, b := range bars {
			if b.Key == contract {
				out = append(out, kite.Candle{Time: b.Time, Open: b.Open.Rupees(), High: b.High.Rupees(), Low: b.Low.Rupees(), Close: b.Close.Rupees()})
			}
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no bars of %s in the Fyers store", contract)
	}
	return out, nil
}

func sdStatus(c sdCall, r sdResult, now time.Time) string {
	var s []string
	add := func(what string, at time.Time) {
		if !at.IsZero() {
			s = append(s, what+" "+at.Format("2 Jan 15:04"))
		}
	}
	if r.TargetAt.Before(r.StopAt) {
		add("target hit", r.TargetAt)
		add("stop hit", r.StopAt)
	} else {
		add("stop hit", r.StopAt)
		add("target hit", r.TargetAt)
	}
	if c.Contract != "" && now.Sub(r.LastAt) > 5*24*time.Hour {
		add("contract ended", r.LastAt)
	}
	if len(s) == 0 {
		return "Open"
	}
	out := strings.Join(s, ", ")
	return strings.ToUpper(out[:1]) + out[1:]
}

var (
	sdTradeHeader = []string{"ID", "Posted at", "Market", "Side", "Chart", "Price then", "Stop on his chart", "Last price",
		"Move %", "Result with that stop %", "Status", "What he said", "Later posts"}
	sdWatchHeader = []string{"ID", "Posted at", "Stock", "Post", "Chart", "Price then", "His level", "His target", "Stop on his chart",
		"Last price", "Move %", "NIFTY 500 %", "Status", "What he said"}
)

func sdTables(calls []sdCall, results map[string]sdResult, now time.Time) []gsheet.Table {
	tt, wt := gsheet.Table{Tab: "Trades", Header: sdTradeHeader}, gsheet.Table{Tab: "Watchlist", Header: sdWatchHeader}
	num := func(v float64) any {
		if v == 0 {
			return ""
		}
		return math.Round(v*100) / 100
	}
	pct := func(v float64) any { return math.Round(v*10) / 10 }
	for _, c := range calls {
		r := results[c.ID]
		var stop = num(c.Stop)
		if c.StopSaid {
			stop = fmt.Sprintf("%g (he said)", c.Stop)
		}
		if c.Kind == "position" {
			tt.Rows = append(tt.Rows, []any{c.ID, c.Posted, c.Symbol, strings.ToUpper(c.Side[:1]) + c.Side[1:], c.Chart, num(r.Entry), stop,
				num(r.Last), pct(r.Move), pct(r.WithStop), sdStatus(c, r, now), c.Text, c.Later})
			continue
		}
		name, post := c.Symbol, "New"
		if c.Side == "short" {
			name += " (bearish)"
		}
		if c.Kind == "update" {
			post = "After the move"
		}
		wt.Rows = append(wt.Rows, []any{c.ID, c.Posted, name, post, c.Chart, num(r.Entry), num(c.Level), num(c.Target), stop,
			num(r.Last), pct(r.Move), pct(r.Index), sdStatus(c, r, now), c.Text})
	}
	return []gsheet.Table{tt, wt}
}
