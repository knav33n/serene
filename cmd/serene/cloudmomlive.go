package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	_ "time/tzdata" // America/New_York for MCX's US-DST close

	"serene/internal/cost"
	"serene/internal/kite"
	"serene/internal/live"
	"serene/internal/market"
	"serene/internal/mcx"
	"serene/internal/slack"
)

// cmTagCodes are each commodity's order-tag code.
var cmTagCodes = map[string]string{"GOLDM": "cg", "SILVERM": "cs"}

// cmFrame is a candle length CloudMomentum trades. Each commodity and frame
// is its own book: state, paper account and sheet tab.
type cmFrame struct {
	Label    string // 1h, 2h
	Minutes  int
	Lookback int    // calendar days of minute bars the chart is built from
	Suffix   string // of state file names; 1h keeps its old, bare ones
}

var cmFrames = []cmFrame{{"1h", 60, 30, ""}, {"2h", 120, 60, "-2h"}}

func (f cmFrame) params() mcx.CMParams {
	p := mcx.CloudMomAggressive
	p.Minutes = f.Minutes
	return p
}

// strategy is the name in Slack, reports and state.
func (f cmFrame) strategy(name string) string {
	return "cloudmom_" + strings.ToLower(name) + strings.ReplaceAll(f.Suffix, "-", "_")
}

// runLiveCloudMom trades CloudMomentum (aggressive) with one lot per
// commodity and timeframe (1h and 2h candles): on paper by default (orders fill in a live.PaperBook against
// Kite prices, data/live/cloudmom-<NAME>-paper.json), on Zerodha NRML with
// --live. Paper posts the same messages, marked PAPER. It runs each minute through the MCX session.
// At each candle close it rebuilds the chart from Kite minute bars and
// decides: enter on a fresh signal when flat; when holding, exit on a
// close-based rule or move the trailing stop, a resting SL order. The last
// candle of the day (23:00) is decided 5 minutes before the close so its
// order can still trade. State: data/live/cloudmom-<NAME>.json (1h) and
// cloudmom-<NAME>-2h.json; the first run writes it, and only candles closing
// after that are traded. With --slack every trade, open or closed, is kept in
// the Google Sheet (cloudmomsheet.go); Slack's SLACK_ALERT_CHANNEL gets only
// the closed trade (its entry, exit and P&L), halts and failures. Everything
// else is printed (the journal).
func runLiveCloudMom(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("live cloudmom", flag.ContinueOnError)
	names := fs.String("names", strings.Join(cmNames, ","), "commodities")
	useSlack := fs.Bool("slack", false, "write the Google Sheet, and post closed trades, halts and failures to SLACK_ALERT_CHANNEL")
	costsFile := fs.String("costs", "configs/costs_mcx.yaml", "charges schedule")
	liveDir := fs.String("live-dir", "data/live", "live state")
	report := fs.String("report", "", "closed trades (default reports/paper_cloudmom.csv, reports/live_cloudmom.csv with --live)")
	liveFlag := fs.Bool("live", false, "place real orders on Zerodha instead of paper trading")
	frames := fs.String("frames", "", "timeframes (default 1h,2h on paper; 1h with --live)")
	sheet := fs.String("sheet", "16Lm45KTty6GhDjdU20ZseoTrq4VRJh3P5EdNu4CLR6g", "Google Sheet of every trade, written with --slack; empty for none")
	sheetKey := fs.String("sheet-key", "secrets/google-sheets.json", "the service account's key file, when .env has no GOOGLE_SHEETS_KEY")
	buffer := fs.Float64("buffer", 0.003, "how far through the last price an entry/exit LIMIT is priced")
	stopBuf := fs.Float64("stop-buffer", 0.01, "how far beyond its trigger the stop's limit is priced")
	check := fs.Bool("check", false, "show each commodity's chart decision, state and position; place nothing")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *report == "" {
		*report = map[bool]string{true: "reports/live_cloudmom.csv", false: "reports/paper_cloudmom.csv"}[*liveFlag]
	}
	tfs, err := cmParseFrames(*frames, *liveFlag)
	if err != nil {
		return err
	}
	var client *slack.Client
	var channel string
	if *useSlack {
		var err error
		if client, channel, err = openSlackChannel(ctx, "SLACK_ALERT_CHANNEL"); err != nil {
			return err
		}
	}
	now := time.Now()
	if !*check && !cmMarketDay(now) {
		return nil
	}
	kc, err := dataClient(ctx)
	if err != nil {
		return err
	}
	var zc *kite.Client
	if *liveFlag {
		if zc, err = kiteClient(ctx); err != nil {
			return err
		}
	}
	ins, err := cmInstruments(ctx, kc, *liveDir, now)
	if err != nil {
		return err
	}
	costs, err := cost.Load(*costsFile)
	if err != nil {
		return err
	}
	var errs []error
	for _, name := range strings.Split(*names, ",") {
		name = strings.ToUpper(strings.TrimSpace(name))
		if cmTagCodes[name] == "" {
			return fmt.Errorf("CloudMomentum trades only %s", strings.Join(cmNames, ", "))
		}
		for _, tf := range tfs {
			r := &cmRun{ctx: ctx, kc: kc, zc: zc, ins: ins, costs: costs, client: client, channel: channel, name: name, tf: tf, now: now,
				liveDir: *liveDir, report: *report, buffer: *buffer, stopBuf: *stopBuf, check: *check, live: *liveFlag}
			err := r.step()
			if !*check {
				alertOnce(ctx, client, channel, filepath.Join(*liveDir, "cloudmom-"+name+tf.Suffix+"_alert.json"), "serene live cloudmom "+name+" "+tf.Label+" "+r.account(), err)
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("%s %s: %w", name, tf.Label, err))
			}
		}
	}
	if *useSlack && !*check && *sheet != "" {
		err := cmSheetSync(ctx, *sheetKey, *sheet, *liveDir, filepath.Dir(*report), *liveFlag)
		cmSheetAlert(ctx, client, channel, filepath.Join(*liveDir, "cloudmom-sheet_alert.json"), err)
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// cmParseFrames reads --frames. Real orders are 1h only: Zerodha nets both
// timeframes into one position, which the stop's position check can't split.
func cmParseFrames(s string, live bool) ([]cmFrame, error) {
	if s == "" {
		if live {
			return cmFrames[:1], nil
		}
		return cmFrames, nil
	}
	var out []cmFrame
	for _, l := range strings.Split(s, ",") {
		i := slices.IndexFunc(cmFrames, func(f cmFrame) bool { return f.Label == strings.TrimSpace(l) })
		if i < 0 {
			return nil, fmt.Errorf("CloudMomentum has no %q timeframe (1h, 2h)", l)
		}
		if live && cmFrames[i].Minutes != 60 {
			return nil, errors.New("--live trades only 1h")
		}
		out = append(out, cmFrames[i])
	}
	return out, nil
}

// cmMarketDay: MCX trades Monday to Friday; holidays show as no fresh quote.
func cmMarketDay(now time.Time) bool {
	wd := now.In(market.IST).Weekday()
	return wd != time.Saturday && wd != time.Sunday
}

// mcxClose is the session end on d: 23:30 while the US is on daylight
// saving time, 23:55 otherwise.
func mcxClose(d market.Date) time.Time {
	ny, err := time.LoadLocation("America/New_York")
	if err == nil && d.At(12, 0).In(ny).IsDST() {
		return d.At(23, 30)
	}
	return d.At(23, 55)
}

// cmBoundary is the latest close at or before now of a candle of the given
// minutes (anchored at 09:00), and that candle's start. The day's last candle
// closes 5 minutes before the session ends, so its decision can still trade.
func cmBoundary(now time.Time, minutes int) (close, start time.Time, ok bool) {
	now = now.In(market.IST)
	d := market.DateOf(now)
	open, step := d.At(9, 0), time.Duration(minutes)*time.Minute
	if pc := mcxClose(d).Add(-5 * time.Minute); !now.Before(pc) {
		return pc, open.Add(pc.Sub(open) / step * step), true
	}
	if now.Before(open.Add(step)) {
		return time.Time{}, time.Time{}, false
	}
	b := open.Add(now.Sub(open) / step * step)
	return b, b.Add(-step), true
}

// cmInstruments is Kite's MCX instrument list, cached for the day.
func cmInstruments(ctx context.Context, kc marketData, dir string, now time.Time) ([]kite.Instrument, error) {
	path := filepath.Join(dir, "kite-mcx-"+market.DateOf(now.In(market.IST)).String()+".json")
	var ins []kite.Instrument
	if ok, err := readJSONFile(path, &ins); err == nil && ok && len(ins) > 0 {
		return ins, nil
	}
	all, err := kc.Instruments(ctx, "MCX")
	if err != nil {
		return nil, fmt.Errorf("kite MCX instruments: %w", err)
	}
	for _, i := range all {
		if i.Type == "FUT" && i.Exchange == "MCX" && cmTagCodes[i.Name] != "" {
			ins = append(ins, i)
		}
	}
	old, _ := filepath.Glob(filepath.Join(dir, "kite-mcx-*.json"))
	for _, o := range old {
		_ = os.Remove(o)
	}
	return ins, writeJSONFile(path, ins)
}

type cmRun struct {
	ctx     context.Context
	kc      marketData   // Fyers
	zc      *kite.Client // Zerodha, for --live orders only
	ins     []kite.Instrument
	costs   *cost.Schedule
	client  *slack.Client
	channel string
	name    string
	tf      cmFrame
	now     time.Time
	liveDir string
	report  string
	buffer  float64
	stopBuf float64
	check   bool
	live    bool // real orders on Zerodha; otherwise paper

	futs  []kite.Instrument // nearest expiry first
	syms  map[string]string // key → Kite symbol
	byKey map[string]kite.Instrument
	evs   []live.MCXEvent
}

func (r *cmRun) account() string {
	if r.live {
		return "on Zerodha"
	}
	return "on paper"
}

// fillLabel marks a fill in Slack; %s is the strategy.
func (r *cmRun) fillLabel() string {
	if r.live {
		return "*LIVE %s* Zerodha"
	}
	return "*PAPER %s*"
}

func futKey(name string, exp market.Date) string {
	return market.Instrument{Exchange: market.MCX, Kind: market.KindFuture, Underlying: name, Expiry: exp}.Key()
}

func (r *cmRun) note(format string, a ...any) {
	r.evs = append(r.evs, live.MCXEvent{Text: fmt.Sprintf(format, a...)})
}

func (r *cmRun) step() (rerr error) {
	name, now := r.name, r.now
	spec := mcx.Specs[name]
	strat := r.tf.strategy(name)
	path := filepath.Join(r.liveDir, "cloudmom-"+name+r.tf.Suffix+".json")
	var st live.CMState
	ok, err := readJSONFile(path, &st)
	if err != nil {
		return err
	}
	if !ok {
		st.Since, st.Strategy = now, strat
		if !r.check {
			if err := writeJSONFile(path, st); err != nil {
				return err
			}
		}
		fmt.Printf("%s: live from %s; trades start at the next signal\n", strat, now.In(market.IST).Format("2006-01-02 15:04"))
	}

	r.syms, r.byKey = map[string]string{}, map[string]kite.Instrument{}
	for _, f := range r.ins {
		if f.Name != name {
			continue
		}
		if f.LotSize != 1 {
			return fmt.Errorf("kite lists %s with lot size %d; serene orders in lots and expects 1", f.Symbol, f.LotSize)
		}
		r.futs = append(r.futs, f)
		k := futKey(name, f.Expiry)
		r.syms[k], r.byKey[k] = f.Symbol, f
	}
	sort.Slice(r.futs, func(a, b int) bool { return r.futs[a].Expiry.Before(r.futs[b].Expiry) })
	today := market.DateOf(now.In(market.IST))
	var sigKey string
	for _, f := range r.futs {
		if mcxDays(f.Expiry, today) >= mcx.CloudMomAggressive.MinDTE {
			sigKey = futKey(name, f.Expiry)
			break
		}
	}
	if sigKey == "" {
		return fmt.Errorf("no %s future with %d+ days to expiry", name, mcx.CloudMomAggressive.MinDTE)
	}

	var b live.Broker = &live.Zerodha{C: r.zc, Symbols: r.syms, Exchange: "MCX", Product: "NRML"}
	paperPath := filepath.Join(r.liveDir, "cloudmom-"+name+r.tf.Suffix+"-paper.json")
	var book live.PaperBook
	if !r.live {
		if _, err := readJSONFile(paperPath, &book); err != nil {
			return err
		}
		tokens := map[string]int64{}
		for _, f := range r.futs {
			tokens[f.Symbol] = f.Token
		}
		b = &live.PaperMCX{Symbols: r.syms, P: &live.Paper{Book: &book, Prices: newKitePaperPrices(r.kc, "MCX", tokens),
			Close: mcxClose, Open: func(d market.Date) time.Time { return d.At(9, 0) }}}
	}
	if r.check {
		return r.show(&st, b, sigKey)
	}
	if st.Halted != "" {
		fmt.Printf("%s: halted: %s\n", strat, st.Halted)
		return nil
	}

	// Quotes: the market is open when the contract to trade has a fresh trade.
	keys := map[string]bool{sigKey: true}
	for _, k := range []string{st.Key, st.WantKey} {
		if k != "" {
			keys[k] = true
		}
	}
	if st.Order != nil {
		keys[st.Order.Key] = true
	}
	var qk []string
	for k := range keys {
		qk = append(qk, "MCX:"+r.syms[k])
	}
	quotes, err := r.kc.Quotes(r.ctx, qk)
	if err != nil {
		return fmt.Errorf("kite quotes: %w", err)
	}
	last := map[string]market.Paise{}
	fresh := map[string]bool{}
	sc := mcxClose(today)
	inSession := !now.Before(today.At(9, 0)) && now.Before(sc)
	for k := range keys {
		q, ok := quotes["MCX:"+r.syms[k]]
		if !ok || q.Last <= 0 {
			continue
		}
		last[k] = market.Rupees(q.Last)
		fresh[k] = inSession && now.Sub(q.LastTradeTime.Time) < 5*time.Minute
	}

	defer func() {
		if err := writeJSONFile(path, st); err != nil {
			rerr = errors.Join(rerr, err)
		}
		if !r.live {
			if err := writeJSONFile(paperPath, book); err != nil {
				rerr = errors.Join(rerr, err)
			}
		}
		r.post(strat, spec, &st)
	}()

	// 1. The stop.
	evs, err := live.CheckStop(r.ctx, b, &st, now, sc)
	r.evs = append(r.evs, evs...)
	if err != nil {
		return err
	}

	// 2. A candle that just closed.
	if cl, start, ok := cmBoundary(now, r.tf.Minutes); ok && start.After(st.LastCandle) && cl.After(st.Since) && now.Sub(cl) < 15*time.Minute && st.Halted == "" {
		if err := r.decide(&st, sigKey, cl, start); err != nil {
			return err
		}
	}

	// 3. Work toward the strategy's side: cancel the stop before a close.
	held := sideOf(st.Qty)
	for pass := 0; pass < 2 && st.Halted == ""; pass++ {
		if st.Want != held && held != 0 && st.Stop != nil {
			evs, err := live.CancelStop(r.ctx, b, &st, now)
			r.evs = append(r.evs, evs...)
			if err != nil {
				return err
			}
			if st.Stop != nil {
				return nil
			}
		}
		next := st.WantKey
		switch {
		case st.Order != nil:
			next = st.Order.Key
		case st.Qty != 0:
			next = st.Key
		}
		if next != "" && fresh[next] {
			tgt := live.MCXTarget{Side: st.Want, Key: st.WantKey, Last: last, Tick: spec.Tick}
			if st.Want == 0 {
				tgt.Key = st.Key
			}
			evs, err := live.StepMCX(r.ctx, b, &st.MCXState, tgt, live.MCXConfig{Lots: 1, Buffer: r.buffer, MaxMods: 10, TagCode: cmTagCodes[name]}, now)
			r.evs = append(r.evs, evs...)
			if err != nil {
				return err
			}
			if st.Qty == 0 && st.Order == nil && st.Want == 0 {
				st.Level, st.EntryCandle = 0, time.Time{}
			}
		}
		// 4. Keep the stop at the chart level while holding.
		if st.Qty != 0 && fresh[st.Key] {
			gapped, evs, err := live.EnsureStop(r.ctx, b, &st, last[st.Key], live.CMStopConfig{Tick: spec.Tick, Buffer: r.stopBuf, TagCode: cmTagCodes[name]}, now)
			r.evs = append(r.evs, evs...)
			if err != nil {
				return err
			}
			if gapped {
				st.Want, st.Reason = 0, "trail"
				r.note("*%s* price ₹%s is already through the stop ₹%.0f: exit now", strat, last[st.Key], st.Level)
				held = sideOf(st.Qty)
				continue
			}
		}
		break
	}
	fmt.Printf("%s: want %s %s, holding %d lot(s) %s, stop %v, level %.0f\n", strat, sideWord(st.Want), st.WantKey, st.Qty, st.Key, st.Stop != nil, st.Level)
	return nil
}

func sideOf(q int64) market.Side {
	switch {
	case q > 0:
		return market.Buy
	case q < 0:
		return market.Sell
	}
	return 0
}

func mcxDays(exp, d market.Date) int {
	return int(math.Round(exp.At(12, 0).Sub(d.At(12, 0)).Hours() / 24))
}

// contracts builds the chart's contracts from Kite minute bars before cl.
func (r *cmRun) contracts(cl time.Time, extra string, from market.Date) (*mcx.CMContracts, map[string]time.Time, error) {
	limit := r.byKey[extra].Expiry
	var bars []market.Bar
	lastBar := map[string]time.Time{}
	for _, f := range r.futs {
		if limit.Before(f.Expiry) {
			continue
		}
		k := futKey(r.name, f.Expiry)
		for a := from.At(9, 0); a.Before(cl); a = a.Add(kite.MinuteSpan - 24*time.Hour) {
			z := a.Add(kite.MinuteSpan - 24*time.Hour)
			if cl.Before(z) {
				z = cl
			}
			cs, err := r.kc.Candles(r.ctx, f.Token, "minute", a, z, false)
			if err != nil {
				return nil, nil, fmt.Errorf("kite minute bars %s: %w", f.Symbol, err)
			}
			for _, c := range cs {
				if !c.Time.Before(cl) || c.Time.Before(a) {
					continue
				}
				bars = append(bars, market.Bar{Key: k, Timeframe: market.Minute1, Time: c.Time, End: c.Time.Add(time.Minute),
					Open: market.Rupees(c.Open), High: market.Rupees(c.High), Low: market.Rupees(c.Low), Close: market.Rupees(c.Close), Volume: c.Volume})
				if c.Volume > 0 && c.Time.After(lastBar[k]) {
					lastBar[k] = c.Time
				}
			}
		}
	}
	return mcx.NewCMContracts(mcx.CMResample(bars, r.tf.Minutes), r.tf.params()), lastBar, nil
}

// decide acts on the candle [start, cl).
func (r *cmRun) decide(st *live.CMState, sigKey string, cl, start time.Time) error {
	p := r.tf.params()
	held := sideOf(st.Qty)
	flat := held == 0 && st.Order == nil && st.Want == 0
	holding := held != 0 && st.Order == nil && st.Want == held
	if !flat && !holding {
		st.LastCandle = start // an order is working: nothing new is decided
		return nil
	}
	key := sigKey
	if holding {
		key = st.Key
		if r.byKey[key].Token == 0 {
			return fmt.Errorf("held contract %s is not in Kite's list", key)
		}
	}
	from := market.DateOf(r.now.In(market.IST)).AddDays(-r.tf.Lookback)
	if holding && !st.EntryCandle.IsZero() {
		if e := market.DateOf(st.EntryCandle).AddDays(-5); e.Before(from) {
			from = e
		}
	}
	extra := sigKey
	if holding && r.byKey[sigKey].Expiry.Before(r.byKey[key].Expiry) {
		extra = key
	}
	cs, lastBar, err := r.contracts(cl, extra, from)
	if err != nil {
		return err
	}
	// Kite may lag a few seconds: wait up to 4 minutes for the candle's last minute.
	if lastBar[key].Before(cl.Add(-3*time.Minute)) && r.now.Before(cl.Add(4*time.Minute)) {
		fmt.Printf("%s: %s candle not complete yet (last bar %s); waiting\n", r.name, start.Format("15:04"), lastBar[key].In(market.IST).Format("15:04"))
		return nil
	}
	st.LastCandle = start
	strat := st.Strategy
	if flat {
		sig := mcx.Analyse(cs.Chain(""), p)
		j := sig.Ch.Len() - 1
		if j < 0 || !sig.Ch.T[j].Equal(start) {
			fmt.Printf("%s: no %s candle on the signal chart\n", strat, start.Format("15:04"))
			return nil
		}
		d := sig.EntryAt(j)
		fmt.Printf("%s: %s candle close ₹%.0f trend %+d swings %.0f/%.0f, entry %+d\n", strat, start.Format("01-02 15:04"),
			sig.Ch.C[j], sig.Trend[j], sig.SwHi[j], sig.SwLo[j], d)
		if d == 0 {
			return nil
		}
		k := sig.Ch.Key[j]
		if k != sigKey {
			return fmt.Errorf("chart signal contract %s, Kite's is %s", k, sigKey)
		}
		f := mcx.Analyse(cs.Chain(k), p)
		kk := f.Ch.Index(start)
		if kk < 0 {
			return fmt.Errorf("held chart of %s lacks the %s candle", k, start)
		}
		lvl := f.Stop(kk, kk, d)
		if math.IsNaN(lvl) {
			return fmt.Errorf("no ATR yet on %s", k)
		}
		side, swing, word := market.Buy, sig.SwHi[j], "above swing high"
		if d < 0 {
			side, swing, word = market.Sell, sig.SwLo[j], "below swing low"
		}
		st.Want, st.WantKey, st.EntryCandle, st.Level = side, k, start, lvl
		st.Reason = "breakout"
		if d < 0 {
			st.Reason = "breakdown"
		}
		r.note(":bell: *%s signal: %s* %s · %s candle closed ₹%.0f, %s ₹%.0f · trend %s · first stop ₹%.0f (3×ATR %.0f) · %s 1 lot %s now",
			strat, strings.ToUpper(sideWord(side)), r.syms[k], start.Format("15:04"), sig.Ch.C[j], word, swing, readingsText(sig, j), lvl, 3*sig.ATR[j], side, r.account())
		return nil
	}
	f := mcx.Analyse(cs.Chain(key), p)
	k := f.Ch.Index(start)
	if k < 0 {
		fmt.Printf("%s: no %s candle on %s\n", strat, start.Format("15:04"), key)
		return nil
	}
	d := int(held)
	reason := f.ExitAt(k, d, r.byKey[key].Expiry)
	if reason == "" && st.Level > 0 && (d > 0 && f.Ch.L[k] <= st.Level || d < 0 && f.Ch.H[k] >= st.Level) {
		reason = "trail (the chart hit the stop but the stop order didn't fill)"
	}
	fmt.Printf("%s: %s candle close ₹%.0f swings %.0f/%.0f ema7/21 %.0f/%.0f exit %q\n", strat, start.Format("01-02 15:04"),
		f.Ch.C[k], f.SwHi[k], f.SwLo[k], f.E1[k], f.E2[k], reason)
	if reason != "" {
		st.Want, st.Reason = 0, reason
		r.note(":checkered_flag: *%s exit: %s* · %s candle closed ₹%.0f (swing low ₹%.0f, swing high ₹%.0f, EMA7 %.0f / EMA21 %.0f) · closing 1 lot now",
			strat, reason, start.Format("15:04"), f.Ch.C[k], f.SwLo[k], f.SwHi[k], f.E1[k], f.E2[k])
		return nil
	}
	lvl := math.NaN()
	if k0 := f.Ch.Index(st.EntryCandle); k0 >= 0 && k0 <= k {
		lvl = f.Stop(k0, k, d)
	}
	if !math.IsNaN(lvl) && (st.Level <= 0 || d > 0 && lvl > st.Level || d < 0 && lvl < st.Level) {
		st.Level = lvl
	}
	return nil
}

func readingsText(f *mcx.CMFrame, j int) string {
	names := [5]string{"HA", "cloud", "A>B", "A>C", "B>C"}
	var b strings.Builder
	for i, v := range f.Reading[j] {
		if i > 0 {
			b.WriteString(" ")
		}
		b.WriteString(names[i])
		b.WriteString(map[int8]string{1: "+", -1: "−", 0: "0"}[v])
	}
	return b.String()
}

// cmToSlack: Slack gets a trade once, when it closes, and halts.
func cmToSlack(e live.MCXEvent) bool {
	if e.Fill != nil {
		return e.Fill.Close
	}
	return strings.Contains(e.Text, "halted")
}

// post prints the run's events and sends cmToSlack's to Slack; a close carries
// its entry and P&L and goes to the report.
func (r *cmRun) post(strat string, spec mcx.Spec, st *live.CMState) {
	for _, e := range r.evs {
		text := e.Text
		if f := e.Fill; f != nil {
			if f.Close && f.Why == "flat" && st.Reason != "" {
				f.Why = st.Reason // StepMCX only knows it was told to be flat
			}
			text = mcxFillText(strat, r.syms[f.Key], spec, r.costs, f, r.report, r.fillLabel())
			if f.Close && f.Why != st.Reason {
				text += " · " + st.Reason
			}
		}
		fmt.Println(text)
		if r.client != nil && cmToSlack(e) {
			if err := r.client.Post(r.ctx, r.channel, text); err != nil {
				fmt.Fprintln(os.Stderr, "slack:", err)
			}
		}
	}
	r.evs = nil
}

// show is --check: the chart's view of the last closed candle, the state and
// the Zerodha position. Nothing is placed or saved.
func (r *cmRun) show(st *live.CMState, b live.Broker, sigKey string) error {
	p := r.tf.params()
	cl := r.now
	from := market.DateOf(r.now.In(market.IST)).AddDays(-r.tf.Lookback)
	extra := sigKey
	if st.Key != "" && r.byKey[sigKey].Expiry.Before(r.byKey[st.Key].Expiry) {
		extra = st.Key
	}
	cs, _, err := r.contracts(cl, extra, from)
	if err != nil {
		return err
	}
	sig := mcx.Analyse(cs.Chain(""), p)
	n := sig.Ch.Len()
	fmt.Printf("%s %s: signal contract %s (%s), chart %d candles from %s\n", r.name, r.tf.Label, sigKey, r.syms[sigKey], n, sig.Ch.T[0].Format("2006-01-02"))
	for j := max(0, n-6); j < n; j++ {
		fmt.Printf("  %s %s close %.0f trend %+d [%s] swing hi %.0f lo %.0f ATR %.0f entry %+d\n", sig.Ch.T[j].Format("01-02 15:04"),
			sig.Ch.Key[j], sig.Ch.C[j], sig.Trend[j], readingsText(sig, j), sig.SwHi[j], sig.SwLo[j], sig.ATR[j], sig.EntryAt(j))
	}
	fmt.Printf("  state %+v\n", *st)
	if st.Key != "" {
		inst, _ := market.ParseKey(st.Key)
		pos, perr := b.Position(r.ctx, inst)
		fmt.Printf("  %s NRML %s: %d lot(s) %v\n", b.Name(), r.syms[st.Key], pos, perr)
	}
	return nil
}
