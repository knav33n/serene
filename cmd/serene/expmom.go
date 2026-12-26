package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sync"
	"time"

	"serene/internal/cost"
	"serene/internal/fyers"
	"serene/internal/gsheet"
	"serene/internal/kite"
	"serene/internal/market"
	"serene/internal/paper"
	"serene/internal/slack"
)

// runExpMom paper trades expiry-day momentum (internal/paper/expmom.go): no
// orders. It is a long-running service. On the days NIFTY or SENSEX options
// expire it follows the index and the strikes around it on Fyers' data socket
// from 09:14, closes a 1-minute bar a second after each minute, buys a signal
// at the ask on offer then, and closes it at the bid on the tick that hits
// the stop or the trail. Every day and trade is kept in data/live/expmom.json
// and in the Google Sheet (expmomsheet.go), and a traded contract's ticks,
// from its signal to 15:31, in data/expmom/<day>/. With --slack, failures go
// to SLACK_ALERT_CHANNEL, once each.
func runExpMom(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("paper expmom", flag.ContinueOnError)
	useSlack := fs.Bool("slack", false, "post failures to SLACK_ALERT_CHANNEL")
	check := fs.Bool("check", false, "show the next expiries, the contracts it would follow and the trades so far; change nothing")
	probe := fs.Duration("probe", 0, "with --check: follow those contracts for this long and show their quotes")
	liveDir := fs.String("live-dir", "data/live", "state")
	tickDir := fs.String("ticks", "data/expmom", "traded contracts' ticks")
	costsFile := fs.String("costs", "configs/costs.yaml", "charges schedule")
	sheet := fs.String("sheet", expMomSheetID, "Google Sheet of every trade; empty for none")
	key := fs.String("sheet-key", "secrets/google-sheets.json", "the service account's key file, when .env has no GOOGLE_SHEETS_KEY")
	syncSheet := fs.Bool("sync-sheet", false, "write the sheet from the state and stop")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg := paper.DefaultMom()
	path := filepath.Join(*liveDir, "expmom.json")
	var st momState
	if _, err := readJSONFile(path, &st); err != nil {
		return err
	}
	if *check {
		return expMomCheck(ctx, cfg, &st, *probe)
	}
	costs, err := cost.Load(*costsFile)
	if err != nil {
		return err
	}
	var client *slack.Client
	var channel string
	if *useSlack {
		if client, channel, err = openSlackChannel(ctx, "SLACK_ALERT_CHANNEL"); err != nil {
			return err
		}
	}
	write := func(tables []gsheet.Table) error {
		if *sheet == "" {
			return nil
		}
		err := sheetSync(ctx, *key, *sheet, filepath.Join(*liveDir, "expmom-sheet.json"), tables)
		stbtAlertOnce(ctx, client, channel, filepath.Join(*liveDir, "expmom-sheet_alert.json"), "Expiry Momentum Google Sheet", err)
		return err
	}
	tables, err := momTables(cfg, &st, costs)
	if err != nil {
		return err
	}
	if *syncSheet {
		return write(tables)
	}
	// The sheet is written on its own goroutine, so a slow Google never holds up a stop.
	sheets := make(chan []gsheet.Table, 1)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case t := <-sheets:
				if err := write(t); err != nil {
					fmt.Fprintln(os.Stderr, "expmom: sheet:", err)
				}
			}
		}
	}()
	save := func(event bool) error {
		if err := writeJSONFile(path, st); err != nil {
			return err
		}
		if !event {
			return nil
		}
		t, err := momTables(cfg, &st, costs)
		if err != nil {
			return err
		}
		select { // only the latest is worth writing
		case <-sheets:
		default:
		}
		sheets <- t
		return nil
	}
	sheets <- tables
	alert := func(err error) {
		stbtAlertOnce(ctx, client, channel, filepath.Join(*liveDir, "expmom_alert.json"), "Expiry-day momentum (paper)", err)
	}
	var done market.Date // nothing more to do on this day
	for {
		now := time.Now().In(market.IST)
		d, m := market.DateOf(now), minuteOfDay(now)
		if d == done || d.Before(cfg.Start) || !market.NSETradingDay(d) || m < tickStart || m >= tickEnd {
			if err := sleepCtx(ctx, 20*time.Second); err != nil {
				return err
			}
			continue
		}
		err := momDay(ctx, cfg, &st, d, *tickDir, save, alert)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			done = d
			continue
		}
		fmt.Fprintln(os.Stderr, "expmom:", err)
		alert(err)
		if err := sleepCtx(ctx, 5*time.Second); err != nil {
			return err
		}
	}
}

// momIndices are the indices with weekly expiries, and their strike steps.
var momIndices = []tickIndex{
	{Name: "NIFTY", Token: niftyIndexToken, Exchange: market.NFO, Step: 50},
	{Name: "SENSEX", Token: 12100000001, Exchange: market.BFO, Step: 100},
}

// momState is every expiry day so far, oldest first.
type momState struct {
	Days []*momDayState `json:"days"`
}

// momDayState is one index's expiry day.
type momDayState struct {
	Day    market.Date       `json:"day"`
	Index  string            `json:"index"`
	Lot    int64             `json:"lot"`
	Trades []*paper.MomTrade `json:"trades,omitempty"`
	Notes  []string          `json:"notes,omitempty"`
	Done   bool              `json:"done,omitempty"`
}

func (d *momDayState) note(s string) {
	for _, n := range d.Notes {
		if n == s {
			return
		}
	}
	d.Notes = append(d.Notes, s)
}

// open is the day's trade that is still on.
func (d *momDayState) open() *paper.MomTrade {
	for _, t := range d.Trades {
		if t.Open() {
			return t
		}
	}
	return nil
}

// momBand is how many strikes each side of the index are followed.
const momBand = 8

// momContract is an option followed today.
type momContract struct {
	in   kite.Instrument
	bars paper.MomBars
	tick kite.Tick // the latest
	at   time.Time // when it came
	keep bool      // write its ticks
}

type momLeg struct {
	strike float64
	right  market.Right
}

// momBook is one index's day in memory. Its methods run on one goroutine.
type momBook struct {
	cfg     paper.MomConfig
	x       tickIndex
	day     market.Date
	st      *momDayState
	list    map[momLeg]kite.Instrument // today's expiry
	legs    map[momLeg]*momContract
	byToken map[int64]*momContract
	spot    paper.MomBars
	last    float64 // the index now
	read    int     // last bar looked at
	busy    int     // no new signal from a bar up to this one: a trade was on
	pending *paper.MomSignal
	since   time.Time // when pending was found
}

func newMomBook(cfg paper.MomConfig, x tickIndex, d market.Date, st *momDayState, ins []kite.Instrument, now time.Time) *momBook {
	b := &momBook{cfg: cfg, x: x, day: d, st: st, list: map[momLeg]kite.Instrument{}, legs: map[momLeg]*momContract{},
		byToken: map[int64]*momContract{}, read: momMinute(d, now) - 1, busy: -1}
	for _, in := range ins {
		if in.Name == x.Name && in.Expiry == d && (in.Type == "CE" || in.Type == "PE") {
			b.list[momLeg{in.Strike, market.Right(in.Type)}] = in
		}
	}
	for _, t := range st.Trades { // after a restart
		if !t.ExitAt.IsZero() {
			b.busy = max(b.busy, momMinute(d, t.ExitAt))
		}
	}
	return b
}

// momMinute is t's minute from 09:15, negative before it.
func momMinute(d market.Date, t time.Time) int {
	return int(math.Floor(t.Sub(d.At(9, 15)).Minutes()))
}

// need adds the contracts around the index, and those of an open trade, that
// aren't followed yet, and returns them.
func (b *momBook) need() []*momContract {
	var add []*momContract
	want := func(l momLeg) {
		in, listed := b.list[l]
		if _, have := b.legs[l]; have || !listed {
			return
		}
		c := &momContract{in: in}
		b.legs[l], b.byToken[in.Token] = c, c
		add = append(add, c)
	}
	if t := b.st.open(); t != nil {
		l := momLeg{t.Signal.Strike, t.Signal.Right}
		want(l)
		if c := b.legs[l]; c != nil {
			c.keep = true
		}
	}
	if b.last > 0 {
		atm := math.RoundToEven(b.last/b.x.Step) * b.x.Step
		for i := -momBand; i <= momBand; i++ {
			k := atm + float64(i)*b.x.Step
			want(momLeg{k, market.Call})
			want(momLeg{k, market.Put})
		}
	}
	return add
}

// index takes the index's price.
func (b *momBook) index(t kite.Tick, now time.Time) {
	if t.LTP <= 0 {
		return
	}
	b.last = t.LTP
	if i := momMinute(b.day, momTime(t, now)); i >= 0 && i < paper.MomMinutes {
		b.spot.Close[i] = t.LTP
	}
}

// momTime is when the exchange sent the tick.
func momTime(t kite.Tick, now time.Time) time.Time {
	if t.Exchange.IsZero() {
		return now
	}
	return t.Exchange
}

// option takes a tick of a followed contract. It reports whether a trade
// opened or closed.
func (b *momBook) option(c *momContract, t kite.Tick, now time.Time) bool {
	c.tick, c.at = t, now
	// The snapshot sent on subscribing can hold a trade from an earlier day.
	if i := momMinute(b.day, t.LastTrade); i >= 0 && i < paper.MomMinutes && t.LTP > 0 {
		c.bars.Traded[i] = true
		c.bars.Close[i] = t.LTP
	}
	changed := false
	if tr := b.st.open(); tr != nil && tr.Token == c.in.Token {
		changed = b.step(tr, now, t.LTP, t.Bid, t.BidQty)
	}
	return b.fill(now) || changed
}

func (b *momBook) step(tr *paper.MomTrade, now time.Time, last, bid float64, qty int64) bool {
	if !b.cfg.Step(tr, now, last, bid, qty) {
		return false
	}
	b.busy = max(b.busy, momMinute(b.day, now))
	fmt.Printf("%s closed %s at %.2f (%s), ₹%.0f before charges\n", now.In(market.IST).Format(time.TimeOnly), tr.Symbol, tr.Exit, tr.Reason, tr.Gross())
	return true
}

// fill buys a waiting signal at the ask, if one has come since the bar ended.
func (b *momBook) fill(now time.Time) bool {
	s := b.pending
	if s == nil {
		return false
	}
	c := b.legs[momLeg{s.Strike, s.Right}]
	end := b.day.At(9, 15).Add(time.Duration(s.Minute+1) * time.Minute)
	if c.tick.Ask > 0 && c.at.After(end) {
		b.pending = nil
		tr := b.cfg.Buy(*s, len(b.st.Trades)+1, c.in.Symbol, c.in.Token, c.in.LotSize, now, c.tick.Bid, c.tick.Ask, c.tick.AskQty)
		b.st.Trades = append(b.st.Trades, tr)
		fmt.Printf("%s bought %d %s at %.2f (bid %.2f): up %.1f%% in %d minutes\n", now.In(market.IST).Format(time.TimeOnly),
			tr.Qty, tr.Symbol, tr.Entry, tr.EntryBid, s.Move, b.cfg.Lookback)
		return true
	}
	if now.Sub(b.since) > time.Duration(b.cfg.Fill)*time.Second {
		b.pending = nil
		b.st.note(fmt.Sprintf("%s %s signal not bought: no ask in %d seconds", end.Format("15:04"), c.in.Symbol, b.cfg.Fill))
		return true
	}
	return false
}

// clock closes the bar that has just ended, a second after it, and an open
// trade at 15:20. It reports whether a trade opened or closed.
func (b *momBook) clock(now time.Time) bool {
	changed := b.fill(now)
	if tr := b.st.open(); tr != nil {
		if m := minuteOfDay(now); m >= 15*60+30 && tr.ExitAt.IsZero() {
			tr.ExitAt, tr.Exit, tr.Reason = now, tr.Bid, paper.MomNoBid
			changed = true
		} else if c := b.byToken[tr.Token]; m >= b.cfg.Exit && c != nil && now.Sub(c.at) < time.Minute {
			changed = b.step(tr, now, 0, c.tick.Bid, c.tick.BidQty) || changed
		}
	}
	i := momMinute(b.day, now.Add(-time.Second)) - 1
	if i <= b.read || i >= paper.MomMinutes {
		return changed
	}
	b.read = i // a bar missed while disconnected is not traded late
	// The backtest looks again from the bar after the one a trade closed in.
	if i <= b.busy || b.pending != nil || b.st.open() != nil || len(b.st.Trades) >= b.cfg.MaxDay {
		return changed
	}
	s, ok := b.cfg.Signal(i, b.spot.At(i), b.x.Step, func(k float64, r market.Right) *paper.MomBars {
		if c := b.legs[momLeg{k, r}]; c != nil {
			return &c.bars
		}
		return nil
	})
	if !ok {
		return changed
	}
	b.pending, b.since = &s, now
	c := b.legs[momLeg{s.Strike, s.Right}]
	c.keep = true
	return b.fill(now) || changed
}

// momFill puts earlier bars in, leaving what the ticks gave.
func momFill(b *paper.MomBars, d market.Date, cs []kite.Candle) {
	for _, k := range cs {
		i := momMinute(d, k.Time)
		if i < 0 || i >= paper.MomMinutes {
			continue
		}
		if b.Close[i] == 0 {
			b.Close[i] = k.Close
		}
		if k.Volume > 0 {
			b.Traded[i] = true
		}
	}
}

// momTicker is the part of Fyers' feed a day needs, for tests to stand in.
type momTicker interface {
	Subscribe(ctx context.Context, tokens []int64) error
	Read(ctx context.Context) ([]kite.Tick, error)
	Close() error
}

// momDay follows d until 15:31. It returns nil when the day is over, or if no
// index expires on it; an error asks to be started again.
func momDay(ctx context.Context, cfg paper.MomConfig, st *momState, d market.Date, tickDir string, save func(event bool) error, alert func(error)) error {
	kc, err := dataClient(ctx)
	if err != nil {
		return err
	}
	var books []*momBook
	now := time.Now().In(market.IST)
	for _, x := range momIndices {
		ins, err := kc.Instruments(ctx, string(x.Exchange))
		if err != nil {
			return fmt.Errorf("%s instruments: %w", x.Exchange, err)
		}
		exp, lot := momExpiry(ins, x.Name, d)
		if exp.IsZero() {
			return fmt.Errorf("no %s options in Fyers' %s list", x.Name, x.Exchange)
		}
		if exp != d {
			continue
		}
		books = append(books, newMomBook(cfg, x, d, st.day(d, x.Name, lot), ins, now))
	}
	lost := st.lose(d)
	if len(books) == 0 {
		alert(nil)
		if lost {
			return save(true)
		}
		return nil
	}
	if momMinute(d, now) > cfg.Lookback {
		for _, b := range books {
			b.st.note("Feed joined at " + now.Format("15:04") + ": signals before that not traded")
		}
	}
	if err := save(true); err != nil {
		return err
	}
	t, err := kc.Ticker(ctx)
	if err != nil {
		return err
	}
	if err := momFollow(ctx, kc, t, books, tickDir, save, func() { alert(nil) }); err != nil {
		return err
	}
	for _, b := range books {
		b.st.Done = true
	}
	return save(true)
}

// day is the state of index x's day d, made if new.
func (st *momState) day(d market.Date, x string, lot int64) *momDayState {
	for _, s := range st.Days {
		if s.Day == d && s.Index == x {
			return s
		}
	}
	s := &momDayState{Day: d, Index: x, Lot: lot}
	st.Days = append(st.Days, s)
	return s
}

// lose drops trades of days before d that never closed: the service was down
// at their 15:20, so there is no price to give them.
func (st *momState) lose(d market.Date) bool {
	any := false
	for _, s := range st.Days {
		if !s.Day.Before(d) {
			continue
		}
		if t := s.open(); t != nil {
			t.Lost, any = true, true
			s.note(t.Symbol + " never closed: the feed was down; not counted")
		}
		if !s.Done {
			s.Done, any = true, true
		}
	}
	return any
}

// momExpiry is an index's nearest expiry from d, and its lot size.
func momExpiry(ins []kite.Instrument, name string, d market.Date) (exp market.Date, lot int64) {
	for _, in := range ins {
		if in.Name == name && (in.Type == "CE" || in.Type == "PE") && !in.Expiry.Before(d) && (exp.IsZero() || in.Expiry.Before(exp)) {
			exp, lot = in.Expiry, in.LotSize
		}
	}
	return exp, lot
}

// momFollow streams the books' contracts until 15:31.
func momFollow(ctx context.Context, kc marketData, t momTicker, books []*momBook, tickDir string, save func(event bool) error, up func()) error {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	defer t.Close()

	msgs := make(chan []kite.Tick, 256)
	fail := make(chan error, 8)
	failed := func(err error) {
		select {
		case fail <- err:
		default:
		}
	}
	wg.Go(func() {
		for {
			rctx, rcancel := context.WithTimeout(ctx, time.Minute)
			ts, err := t.Read(rctx)
			rcancel()
			if err != nil {
				failed(err)
				return
			}
			select {
			case msgs <- ts:
			case <-ctx.Done():
				return
			}
		}
	})
	// Contracts are subscribed and their earlier bars fetched off the loop, so
	// the trades keep being watched meanwhile.
	type past struct {
		c  *momContract
		b  *momBook // set for the index's own bars
		cs []kite.Candle
	}
	pasts := make(chan past, 128)
	fetch := func(token int64, p past, d market.Date) error {
		now := time.Now().In(market.IST)
		if momMinute(d, now) < 1 {
			p.cs = nil
		} else {
			var err error
			if p.cs, err = kc.Candles(ctx, token, "minute", d.At(9, 15), now.Truncate(time.Minute), false); err != nil {
				return err
			}
		}
		select {
		case pasts <- p:
		case <-ctx.Done():
		}
		return nil
	}
	adds := make(chan []*momContract, 32)
	day := books[0].day
	wg.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case cs := <-adds:
				var toks []int64
				for _, c := range cs {
					toks = append(toks, c.in.Token)
				}
				if err := t.Subscribe(ctx, toks); err != nil {
					failed(err)
					return
				}
				for _, c := range cs {
					if err := fetch(c.in.Token, past{c: c}, day); err != nil {
						failed(fmt.Errorf("%s bars: %w", c.in.Symbol, err))
						return
					}
				}
			}
		}
	})
	var idx []int64
	for _, b := range books {
		idx = append(idx, b.x.Token)
	}
	if err := t.Subscribe(ctx, idx); err != nil {
		return err
	}
	for _, b := range books {
		if err := fetch(b.x.Token, past{b: b}, day); err != nil {
			return fmt.Errorf("%s bars: %w", b.x.Name, err)
		}
		if add := b.need(); len(add) > 0 { // an open trade first
			adds <- add
		}
	}

	files := map[int64]*tickFile{}
	defer func() {
		for _, f := range files {
			f.c.Flush()
			f.w.Flush()
			f.f.Close()
		}
	}()
	beat := time.NewTicker(200 * time.Millisecond)
	defer beat.Stop()
	saved, started := time.Now(), false
	for {
		changed := false
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-fail:
			return err
		case p := <-pasts:
			if p.b != nil {
				momFill(&p.b.spot, day, p.cs)
			} else {
				momFill(&p.c.bars, day, p.cs)
			}
		case ts := <-msgs:
			now := time.Now().In(market.IST)
			if !started {
				started = true
				up()
			}
			for _, tk := range ts {
				for _, b := range books {
					if tk.Token == b.x.Token {
						b.index(tk, now)
						continue
					}
					c := b.byToken[tk.Token]
					if c == nil {
						continue
					}
					changed = b.option(c, tk, now) || changed
					if c.keep {
						f := files[tk.Token]
						if f == nil {
							var err error
							if f, err = openTickFile(tickPath(tickDir, day, string(b.x.Exchange)+":"+c.in.Symbol)); err != nil {
								return err
							}
							files[tk.Token] = f
						}
						if err := f.c.Write(tickRow(now, tk)); err != nil {
							return err
						}
					}
				}
			}
		case <-beat.C:
			now := time.Now().In(market.IST)
			if minuteOfDay(now) >= tickEnd {
				return nil
			}
			for _, b := range books {
				changed = b.clock(now) || changed
				if add := b.need(); len(add) > 0 {
					select {
					case adds <- add:
					default:
						return errors.New("too many contracts waiting to be followed")
					}
				}
			}
		}
		// A trade's high is saved every few seconds, so a restart keeps its trail.
		if changed || time.Since(saved) > 5*time.Second {
			saved = time.Now()
			if err := save(changed); err != nil {
				return err
			}
		}
	}
}

func expMomCheck(ctx context.Context, cfg paper.MomConfig, st *momState, probe time.Duration) error {
	kc, err := dataClient(ctx)
	if err != nil {
		return err
	}
	now := time.Now().In(market.IST)
	d := market.DateOf(now)
	var tokens []int64
	names := map[int64]string{}
	for _, x := range momIndices {
		ins, err := kc.Instruments(ctx, string(x.Exchange))
		if err != nil {
			return err
		}
		exp, lot := momExpiry(ins, x.Name, d)
		var spot float64
		for back := 0; back < 7 && spot == 0; back++ { // the last close
			day := d.AddDays(-back)
			cs, err := kc.Candles(ctx, x.Token, "minute", day.At(9, 15), day.At(15, 30), false)
			if err != nil {
				return err
			}
			if len(cs) > 0 {
				spot = cs[len(cs)-1].Close
			}
		}
		b := newMomBook(cfg, x, exp, &momDayState{}, ins, now)
		b.last = spot
		add := b.need()
		fmt.Printf("%s %.2f: next expiry %s, lot %d, %d options listed, %d followed around the index\n", x.Name, spot, exp, lot, len(b.list), len(add))
		if len(add) != 2*(2*momBand+1) {
			return fmt.Errorf("%s: %d of %d strikes listed", x.Name, len(add), 2*(2*momBand+1))
		}
		tokens = append(tokens, x.Token)
		names[x.Token] = x.Name
		for _, r := range []market.Right{market.Call, market.Put} {
			c := b.legs[momLeg{paper.MomStrike(spot, x.Step, r), r}]
			fmt.Printf("  would watch %s for a %g%% rise in %d minutes\n", c.in.Symbol, cfg.Trigger, cfg.Lookback)
			tokens = append(tokens, c.in.Token)
			names[c.in.Token] = c.in.Symbol
		}
	}
	for _, s := range st.Days {
		fmt.Printf("  %s %s: %d trades %v\n", s.Day, s.Index, len(s.Trades), s.Notes)
	}
	if probe <= 0 {
		return nil
	}
	var t *fyers.FeedTicker
	if t, err = kc.Ticker(ctx); err != nil {
		return err
	}
	defer t.Close()
	if err := t.Subscribe(ctx, tokens); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, probe)
	defer cancel()
	last := map[int64]kite.Tick{}
	for ctx.Err() == nil {
		ts, err := t.Read(ctx)
		if err != nil && ctx.Err() == nil {
			return err
		}
		for _, tk := range ts {
			last[tk.Token] = tk
		}
	}
	for _, tok := range tokens {
		tk := last[tok]
		fmt.Printf("  %s: last %.2f at %s, bid %.2f, ask %.2f\n", names[tok], tk.LTP, tk.LastTrade.In(market.IST).Format(time.DateTime), tk.Bid, tk.Ask)
	}
	return nil
}
