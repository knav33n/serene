package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"serene/internal/auth"
	"serene/internal/cost"
	"serene/internal/fyers"
	"serene/internal/ingest"
	"serene/internal/kite"
	"serene/internal/manual"
	"serene/internal/market"
	"serene/internal/slack"
)

// macd_cross live (user, 2026-11-30): NIFTY ATM CE and PE, ATM = the NIFTY
// 9:35 minute bar's open rounded to 100 (10:00 until 2026-12-01), fixed for the day, nearest expiry.
// On each contract's 1-minute chart, buy at the first bullish MACD(12,26,9)
// cross (MACD line closes above the signal line) of a bar starting at or
// after 9:35. One trade a day (user, 2026-12-01): whichever of CE and PE
// crosses first is bought and the other stops watching; when both first
// cross on the same bar, the larger MACD−signal gap wins (user). The trade
// goes on each of Zerodha, Upstox and Fyers (user, 2026-11-30). If a broker
// already holds a contract (any product: stbt's straddle, a manual trade),
// that broker buys the same strike and right in the next expiry instead.
// ₹3L per broker, or the broker's whole available margin when it has less
// (user); above ₹3L up to ₹5L, ₹3L on the ATM and the rest on the contract
// one strike (100) in the money; above ₹5L, the whole margin up to ₹8L, half
// on the ATM and half on the ITM (user, 2026-12-01/02; the signal is still
// the ATM chart's). Target +2% on
// each broker's average fill net of charges (user, 2026-12-01), watched on
// Kite's websocket; only once the LTP reaches it does a LIMIT sell at the
// target price go in (user, 2026-12-01: a market sell filled 1.2 under the
// target), and it rests until filled or the square-off. Intraday
// product on each (Zerodha MIS, Upstox I, Fyers INTRADAY): with no stop and
// no time exit, the broker's square-off ends the trade. Everything goes to
// C0CMXPP7EKG.
//
// My choices: the signal and the target's LTP come from Kite (one feed for
// all three brokers); MACD on Kite's 1m candles with the previous session as
// warm-up (as a chart shows it), checked 3 s after each minute closes; a
// cross more than 3 minutes old when first seen (the service was down) is
// missed, not chased; no entries after 15:15; orders split at NIFTY's
// freeze quantity; a broker that can't be reached (no login) is skipped and
// the others still trade.
const (
	macdLiveLastEntry = 15*60 + 15                     // no buys after
	macdLiveSweep     = 15*60 + 29                     // after every broker's intraday square-off
	macdLiveEnd       = 15*60 + 35                     // service idles after
	macdLiveStart     = macdStartH*60 + macdStartM - 1 // service wakes
	macdStartH        = 9                              // the ATM is the open of this minute's NIFTY bar,
	macdStartM        = 35                             // and crosses count from it (user, 2026-12-01: 9:35, was 10:00)
	macdStartLabel    = "9:35"
	macdCapital       = 300000.0    // ₹ per trade per broker
	macdFreeze        = int64(1755) // NIFTY freeze quantity
	macdLiveStale     = 3 * time.Minute
	macdStrikeStep    = 100.0
	macdExchange      = "NFO"
	macdName          = "macd_cross"
	macdDefaultChan   = "C0CMXPP7EKG"
	macdBrokers       = "zerodha,upstox,fyers"
	macdTargetPct     = macdTarget // 2%, shared with the macdmae report
	macdTickSize      = 0.05
	macdFillWait      = 20 * time.Second
	macdMinuteSettled = 3 * time.Second
	macdSellRetry     = 15 * time.Second
	macdSellPoll      = 2 * time.Second // how often a resting target sell is read
	macdMarginPad     = 1.03            // sizing on the whole margin leaves this much room: a market buy blocks above the LTP (2026-12-01: Fyers ₹168 and Zerodha ₹1,087 short at 1.01)
	macdSplitAbove    = 500000.0        // ₹ margin above which it's split half ATM, half ITM
	macdMaxSpend      = 800000.0        // ₹ most a broker puts in a day (user, 2026-12-02)
	macdITMSteps      = 1               // ITM strike: this many strike steps in the money
)

// Leg phases (the signal on one contract).
const (
	mlWatch  = "watch"  // waiting for the first cross
	mlSignal = "signal" // crossed; Trades are the brokers' buys
	mlNone   = "none"   // no cross by the last entry time
	mlMissed = "missed" // the first cross was already old when seen
)

// Trade phases (one broker's buy and sell).
const (
	mtBuying  = "buying"  // buy orders placed, fills not yet read
	mtOpen    = "open"    // bought, watching for the target
	mtSelling = "selling" // target limit sell resting
	mtDone    = "done"    // sold (target, square-off, or by hand)
	mtSkipped = "skipped" // nothing bought (held both expiries, no funds, no login)
	mtFailed  = "failed"  // order trouble; see Note
)

type macdLiveState struct {
	Day      market.Date   `json:"day"`
	Open     float64       `json:"index_open_1000"`
	Strike   float64       `json:"strike"`
	Expiry   market.Date   `json:"expiry"`
	Next     market.Date   `json:"next_expiry"`
	Lot      int64         `json:"lot_size"`
	Legs     []macdLiveLeg `json:"legs"`
	Done     bool          `json:"done"`
	Summary  bool          `json:"summary_posted"`
	Announce bool          `json:"announced"`
}

type macdLiveLeg struct {
	Right  market.Right `json:"right"`
	Symbol string       `json:"symbol"` // today's ATM contract (its chart is the signal)
	Token  int64        `json:"token"`
	Phase  string       `json:"phase"`
	Note   string       `json:"note,omitempty"`

	Cross      time.Time `json:"cross_bar,omitempty"` // start of the crossing bar
	CrossClose float64   `json:"cross_close,omitempty"`
	MACD       float64   `json:"macd,omitempty"`
	Signal     float64   `json:"signal,omitempty"`

	Trades []macdTrade `json:"trades,omitempty"`
}

// macdTrade is one broker's trade on a leg's signal.
type macdTrade struct {
	Broker string  `json:"broker"`
	Kind   string  `json:"kind,omitempty"`   // ATM or ITM
	Strike float64 `json:"strike,omitempty"` // of the contract bought
	Phase  string  `json:"phase"`
	Note   string  `json:"note,omitempty"`

	Name    string      `json:"name"`   // Kite's trading symbol of the contract bought
	Symbol  string      `json:"symbol"` // what the broker's orders call it
	Token   int64       `json:"token"`  // Kite's, for the target's ticks
	Expiry  market.Date `json:"expiry"`
	Lot     int64       `json:"lot"`
	Rolled  bool        `json:"rolled,omitempty"`
	Qty     int64       `json:"qty,omitempty"`
	BuyTag  string      `json:"buy_tag,omitempty"`
	BuyIDs  []string    `json:"buy_ids,omitempty"`
	Buy     float64     `json:"buy,omitempty"`
	BuyAt   time.Time   `json:"buy_at,omitempty"`
	Target  float64     `json:"target,omitempty"`
	SellTag string      `json:"sell_tag,omitempty"`
	SellIDs []string    `json:"sell_ids,omitempty"`
	Sell    float64     `json:"sell,omitempty"`
	SellAt  time.Time   `json:"sell_at,omitempty"`
	SellQty int64       `json:"sell_qty,omitempty"`
	Exit    string      `json:"exit,omitempty"` // target, squareoff, outside
	Charges float64     `json:"charges,omitempty"`
	Priced  bool        `json:"charges_priced,omitempty"` // false: the broker has no charges API (Fyers)
	RetryAt time.Time   `json:"retry_at,omitempty"`
}

func (l *macdLiveLeg) terminal() bool {
	switch l.Phase {
	case mlNone, mlMissed:
		return true
	case mlSignal:
		for i := range l.Trades {
			if !l.Trades[i].terminal() {
				return false
			}
		}
		return true
	}
	return false
}

func (t *macdTrade) terminal() bool {
	switch t.Phase {
	case mtDone, mtSkipped, mtFailed:
		return true
	}
	return false
}

func runLiveMACD(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("live macd", flag.ContinueOnError)
	useSlack := fs.Bool("slack", false, "post every signal, order, fill and P&L to --channel")
	channelS := fs.String("channel", macdDefaultChan, "Slack channel for macd_cross")
	check := fs.Bool("check", false, "read-only: today's state, ATM, MACD so far, each broker's funds and holdings; place nothing")
	replay := fs.String("replay", "", "read-only: the ATM and first crosses for a past day YYYY-MM-DD from Kite candles (unexpired contracts only)")
	liveDir := fs.String("live-dir", "data/live", "live state")
	report := fs.String("report", "reports/live_macd.csv", "closed trades")
	capital := fs.Float64("capital", macdCapital, "₹ per trade per broker (less when the broker has less margin)")
	brokersS := fs.String("brokers", macdBrokers, "brokers to trade on, comma-separated: zerodha, upstox, fyers")
	costsFile := fs.String("costs", "configs/costs.yaml", "charges schedule: the target is +2% net of the buy's and the sell's charges")
	if err := fs.Parse(args); err != nil {
		return err
	}
	var brokers []string
	for _, b := range strings.Split(*brokersS, ",") {
		b = strings.TrimSpace(strings.ToLower(b))
		switch b {
		case "":
		case "zerodha", "upstox", "fyers":
			brokers = append(brokers, b)
		default:
			return fmt.Errorf("unknown broker %q", b)
		}
	}
	if len(brokers) == 0 {
		return errors.New("no --brokers")
	}
	costs, err := cost.Load(*costsFile)
	if err != nil {
		return err
	}
	cl := &clients{at: map[string]time.Time{}}
	if *replay != "" || *check {
		kc, err := kiteClient(ctx)
		if err != nil {
			return err
		}
		d := market.DateOf(time.Now().In(market.IST))
		if *replay != "" {
			if d, err = market.ParseDate(*replay); err != nil {
				return err
			}
		}
		return macdLiveCheck(ctx, kc, cl, brokers, d, *liveDir, *check)
	}
	var client *slack.Client
	var channel string
	if *useSlack {
		if err := auth.LoadDotEnv(".env"); err != nil {
			return err
		}
		token := os.Getenv("SLACK_TOKEN")
		if token == "" {
			return errors.New("--slack needs SLACK_TOKEN in .env")
		}
		client = slack.New(token)
		if channel, err = client.Resolve(ctx, *channelS); err != nil {
			return err
		}
	}
	for {
		now := time.Now().In(market.IST)
		d := market.DateOf(now)
		m := minuteOfDay(now)
		if !market.NSETradingDay(d) || m < macdLiveStart || m >= macdLiveEnd {
			if err := sleepCtx(ctx, 30*time.Second); err != nil {
				return err
			}
			continue
		}
		r := &macdRun{ctx: ctx, client: client, channel: channel, day: d, capital: *capital, costs: costs, brokers: brokers, cl: cl,
			path: filepath.Join(*liveDir, "macd-"+d.String()+".json"), report: *report}
		err := r.run()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		stbtAlertOnce(ctx, client, channel, filepath.Join(*liveDir, "macd_alert.json"), "serene live macd ("+macdName+", "+strings.Join(brokers, "+")+")", err)
		if err != nil {
			fmt.Fprintln(os.Stderr, "live macd:", err)
			if err := sleepCtx(ctx, 15*time.Second); err != nil {
				return err
			}
			continue
		}
		if err := sleepCtx(ctx, 30*time.Second); err != nil { // day done: idle to the end of the window
			return err
		}
	}
}

type macdRun struct {
	ctx     context.Context
	client  *slack.Client
	channel string
	day     market.Date
	capital float64
	costs   *cost.Schedule
	brokers []string
	cl      *clients
	path    string
	report  string

	kc     *kite.Client
	st     macdLiveState
	byKey  map[string]kite.Instrument // expiry|strike|right
	ups    map[string]string          // expiry|strike|right → Upstox instrument key
	fys    map[string]string          // expiry|strike|right → Fyers ticker
	ticker *kite.Ticker
	subbed map[int64]bool
	fakes  map[string]manual.Broker // tests only
}

func (r *macdRun) post(text string) { post(r.ctx, r.client, r.channel, text) }
func (r *macdRun) save() error      { return writeJSONFile(r.path, r.st) }

// broker is one of the accounts, on its stored login.
func (r *macdRun) broker(name string) (manual.Broker, error) {
	if b, ok := r.fakes[name]; ok { // tests
		return b, nil
	}
	switch name {
	case "zerodha":
		k, err := r.cl.zerodha(r.ctx)
		if err != nil {
			return nil, err
		}
		return &manual.Zerodha{C: k}, nil
	case "upstox":
		u, err := r.cl.upstox(r.ctx)
		if err != nil {
			return nil, err
		}
		return &manual.Upstox{C: u}, nil
	case "fyers":
		f, err := r.cl.fyers(r.ctx)
		if err != nil {
			return nil, err
		}
		return &manual.Fyers{C: f}, nil
	}
	return nil, fmt.Errorf("unknown broker %q", name)
}

func brokerTitle(name string) string {
	return map[string]string{"zerodha": "Zerodha", "upstox": "Upstox", "fyers": "Fyers"}[name]
}

// run runs until the day's legs are all finished, or an error.
func (r *macdRun) run() error {
	if _, err := readJSONFile(r.path, &r.st); err != nil {
		return err
	}
	if r.st.Done {
		return nil
	}
	if r.st.Strike == 0 {
		if err := sleepCtx(r.ctx, time.Until(r.day.At(macdStartH, macdStartM+1).Add(2*time.Second))); err != nil {
			return err
		}
	}
	var err error
	if r.kc, err = kiteClient(r.ctx); err != nil {
		return err
	}
	if err := r.loadChain(); err != nil {
		return err
	}
	for r.st.Strike == 0 {
		ok, err := r.pickATM()
		if err != nil {
			return err
		}
		if !ok {
			if err := sleepCtx(r.ctx, 5*time.Second); err != nil {
				return err
			}
		}
	}
	// a restart in the middle of an order: read what the broker has
	for i := range r.st.Legs {
		for j := range r.st.Legs[i].Trades {
			t := &r.st.Legs[i].Trades[j]
			switch t.Phase {
			case mtBuying:
				if err := r.readBuy(&r.st.Legs[i], t); err != nil {
					return err
				}
			case mtSelling:
				if err := r.pollSell(t); err != nil {
					return err
				}
			}
		}
	}
	if r.ticker, err = kite.DialTicker(r.ctx, kite.TickerURL, r.kc.APIKey, r.kc.Token); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(r.ctx)
	defer cancel()
	defer r.ticker.Close()
	r.subbed = map[int64]bool{}
	if err := r.subscribe(); err != nil {
		return err
	}
	type msg struct {
		ticks []kite.Tick
		err   error
	}
	msgs := make(chan msg, 64)
	go func() {
		for {
			rctx, rcancel := context.WithTimeout(ctx, time.Minute)
			ts, err := r.ticker.Read(rctx)
			rcancel()
			select {
			case msgs <- msg{ts, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	clock := time.NewTicker(time.Second)
	defer clock.Stop()
	var lastMin, lastPoll time.Time
	for {
		if r.st.Done {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case m := <-msgs:
			if m.err != nil {
				return m.err
			}
			ltp := map[int64]float64{}
			for _, tk := range m.ticks {
				ltp[tk.Token] = tk.LTP
			}
			if err := r.targets(ltp); err != nil {
				return err
			}
		case <-clock.C:
			now := time.Now().In(market.IST)
			if now.Sub(lastPoll) >= macdSellPoll {
				lastPoll = now
				r.pollSells()
			}
			min := now.Truncate(time.Minute)
			if min.Equal(lastMin) || now.Sub(min) < macdMinuteSettled {
				continue
			}
			lastMin = min
			if err := r.minute(now); err != nil {
				return err
			}
		}
	}
}

// targets sells every open trade whose contract's LTP reached its target.
func (r *macdRun) targets(ltp map[int64]float64) error {
	now := time.Now()
	for i := range r.st.Legs {
		for j := range r.st.Legs[i].Trades {
			t := &r.st.Legs[i].Trades[j]
			p, ok := ltp[t.Token]
			if t.Phase != mtOpen || !ok || p < t.Target-1e-9 || now.Before(t.RetryAt) {
				continue
			}
			b, err := r.broker(t.Broker)
			if err != nil {
				r.sellTrouble(t, fmt.Sprintf("%s: %v", brokerTitle(t.Broker), err))
				continue
			}
			if err := r.placeSell(b, t, p); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *macdRun) sellTrouble(t *macdTrade, why string) {
	t.RetryAt = time.Now().Add(macdSellRetry)
	r.post(fmt.Sprintf(":warning: %s %s %s: target reached but no sell: %s; trying again from the next tick after %s",
		macdName, brokerTitle(t.Broker), t.Name, why, t.RetryAt.In(market.IST).Format("15:04:05")))
	if err := r.save(); err != nil {
		fmt.Fprintln(os.Stderr, "macd save:", err)
	}
}

func (r *macdRun) loadChain() error {
	ins, err := r.kc.Instruments(r.ctx, macdExchange)
	if err != nil {
		return fmt.Errorf("kite NFO instruments: %w", err)
	}
	r.byKey = map[string]kite.Instrument{}
	for _, i := range ins {
		if i.Name == "NIFTY" && (i.Type == "CE" || i.Type == "PE") {
			r.byKey[macdKey(i.Expiry, i.Strike, market.Right(i.Type))] = i
		}
	}
	r.ups, r.fys = macdBrokerSymbols(r.ctx, r.cl, r.brokers)
	return nil
}

// macdBrokerSymbols is Upstox's instrument keys and Fyers' tickers for the
// live NIFTY options, when those brokers are traded. A failure leaves the
// map empty: that broker's buys are then skipped, and the reason posted.
func macdBrokerSymbols(ctx context.Context, cl *clients, brokers []string) (map[string]string, map[string]string) {
	ups, fys := map[string]string{}, map[string]string{}
	for _, b := range brokers {
		switch b {
		case "upstox":
			uc, err := cl.upstox(ctx)
			if err != nil {
				fmt.Fprintln(os.Stderr, "macd: upstox:", err)
				continue
			}
			cs, err := uc.LiveOptionContracts(ctx, ingest.IndexKeys["NIFTY"], market.Date{})
			if err != nil {
				fmt.Fprintln(os.Stderr, "macd: upstox contracts:", err)
				continue
			}
			for _, c := range cs {
				e, err := market.ParseDate(c.Expiry)
				if err == nil && (c.Type == "CE" || c.Type == "PE") {
					ups[macdKey(e, c.Strike, market.Right(c.Type))] = c.Key
				}
			}
		case "fyers":
			rows, err := fyers.New("", "", nil).SymbolMaster(ctx, "NSE_FO")
			if err != nil {
				fmt.Fprintln(os.Stderr, "macd: fyers symbol master:", err)
				continue
			}
			for _, row := range rows {
				if row.Underlying == "NIFTY" && (row.Right == "CE" || row.Right == "PE") && strings.HasPrefix(row.Ticker, "NSE:") {
					fys[macdKey(row.Expiry, row.Strike, market.Right(row.Right))] = row.Ticker
				}
			}
		}
	}
	return ups, fys
}

// contract is the contract at expiry, strike and right with each broker's
// name for it.
func (r *macdRun) contract(e market.Date, strike float64, right market.Right) (manual.Contract, kite.Instrument, bool) {
	k := macdKey(e, strike, right)
	in, ok := r.byKey[k]
	if !ok {
		return manual.Contract{}, in, false
	}
	return manual.Contract{Expiry: e, Strike: strike, Right: string(right), LotSize: in.LotSize, FreezeQty: macdFreeze,
		Tick: macdTickSize, KiteSymbol: in.Symbol, UpstoxKey: r.ups[k], FyersSymbol: r.fys[k]}, in, true
}

// macdITM is the in-the-money strike for right, macdITMSteps from the ATM.
func macdITM(atm float64, right market.Right) float64 {
	if right == "CE" {
		return atm - macdITMSteps*macdStrikeStep
	}
	return atm + macdITMSteps*macdStrikeStep
}

func macdKey(e market.Date, k float64, right market.Right) string {
	return fmt.Sprintf("%s|%.0f|%s", e, k, right)
}

// niftyExpiries is the listed NIFTY option expiries from d on, nearest first.
func niftyExpiries(byKey map[string]kite.Instrument, d market.Date) []market.Date {
	seen := map[market.Date]bool{}
	var out []market.Date
	for _, i := range byKey {
		if !i.Expiry.Before(d) && !seen[i.Expiry] {
			seen[i.Expiry] = true
			out = append(out, i.Expiry)
		}
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Before(out[b]) })
	return out
}

// pickATM fixes the day's strike from the NIFTY start bar's open; false
// (no error) until Kite has that bar.
func (r *macdRun) pickATM() (bool, error) {
	st, err := macdPick(r.ctx, r.kc, r.byKey, r.day)
	if err != nil || st == nil {
		return false, err
	}
	r.st = *st
	if err := r.save(); err != nil {
		return false, err
	}
	var names []string
	for _, b := range r.brokers {
		names = append(names, brokerTitle(b))
	}
	r.post(fmt.Sprintf(":compass: *%s* %s: NIFTY %s open %.2f → ATM *%.0f*, expiry %s (next %s), lot %d. Watching %s and %s for the first 1m MACD(12,26,9) buy cross; on each of %s: margin under ₹%.0f all on the ATM, up to ₹%.0f ₹%.0f ATM + the rest 1 strike ITM, above that half each, ₹%.0f at most; target +2%% net of charges, intraday.",
		macdName, r.day, macdStartLabel, st.Open, st.Strike, st.Expiry, st.Next, st.Lot, st.Legs[0].Symbol, st.Legs[1].Symbol, strings.Join(names, ", "), r.capital, macdSplitAbove, r.capital, macdMaxSpend))
	return true, nil
}

func macdPick(ctx context.Context, kc *kite.Client, byKey map[string]kite.Instrument, d market.Date) (*macdLiveState, error) {
	cs, err := kc.Candles(ctx, niftyIndexToken, "minute", d.At(macdStartH, macdStartM), d.At(macdStartH, macdStartM+1), false)
	if err != nil {
		return nil, fmt.Errorf("NIFTY index candles: %w", err)
	}
	if len(cs) == 0 || !cs[0].Time.Equal(d.At(macdStartH, macdStartM)) {
		if time.Now().After(d.At(macdStartH, macdStartM+10)) {
			return nil, fmt.Errorf("Kite has no NIFTY %s bar on %s", macdStartLabel, d)
		}
		return nil, nil
	}
	exps := niftyExpiries(byKey, d)
	if len(exps) < 2 {
		return nil, fmt.Errorf("Kite lists %d NIFTY option expiries from %s", len(exps), d)
	}
	st := &macdLiveState{Day: d, Open: cs[0].Open, Strike: math.Round(cs[0].Open/macdStrikeStep) * macdStrikeStep,
		Expiry: exps[0], Next: exps[1]}
	for _, right := range []market.Right{"CE", "PE"} {
		i, ok := byKey[macdKey(st.Expiry, st.Strike, right)]
		if !ok {
			return nil, fmt.Errorf("Kite lists no NIFTY %.0f %s for %s", st.Strike, right, st.Expiry)
		}
		st.Lot = i.LotSize
		st.Legs = append(st.Legs, macdLiveLeg{Right: right, Symbol: i.Symbol, Token: i.Token, Phase: mlWatch})
	}
	return st, nil
}

func (r *macdRun) subscribe() error {
	var add []int64
	for _, l := range r.st.Legs {
		toks := []int64{l.Token}
		for _, t := range l.Trades {
			toks = append(toks, t.Token)
		}
		for _, tok := range toks {
			if tok != 0 && !r.subbed[tok] {
				r.subbed[tok] = true
				add = append(add, tok)
			}
		}
	}
	if len(add) == 0 {
		return nil
	}
	return r.ticker.Subscribe(r.ctx, add)
}

// minute runs once just after each minute closes: crosses, positions closed
// elsewhere, the square-off sweep, then the end of day.
func (r *macdRun) minute(now time.Time) error {
	m := minuteOfDay(now)
	if m <= macdLiveLastEntry {
		if err := r.watch(now); err != nil {
			return err
		}
	} else {
		for i := range r.st.Legs {
			if l := &r.st.Legs[i]; l.Phase == mlWatch {
				l.Phase, l.Note = mlNone, "no MACD buy cross by 15:15"
				r.post(fmt.Sprintf(":zzz: %s %s: no MACD buy cross from %s to 15:15, no trade.", macdName, l.Symbol, macdStartLabel))
				if err := r.save(); err != nil {
					return err
				}
			}
		}
	}
	for i := range r.st.Legs {
		l := &r.st.Legs[i]
		for j := range l.Trades {
			t := &l.Trades[j]
			if t.Phase == mtSelling {
				if err := r.sellHeld(t, m >= macdLiveSweep); err != nil {
					fmt.Fprintf(os.Stderr, "macd %s %s: %v\n", t.Broker, t.Name, err)
				}
				continue
			}
			if t.Phase != mtOpen {
				continue
			}
			var err error
			if m >= macdLiveSweep {
				err = r.squaredOff(t)
			} else {
				err = r.stillHeld(t)
			}
			if err != nil { // a broker hiccup: try again next minute
				fmt.Fprintf(os.Stderr, "macd %s %s: %v\n", t.Broker, t.Name, err)
			}
		}
	}
	all := true
	for i := range r.st.Legs {
		all = all && r.st.Legs[i].terminal()
	}
	if all {
		r.st.Done = true
		r.summary()
		return r.save()
	}
	return nil
}

// macdCandles is a contract's closed 1m bars from the previous session's
// open to now.
func macdCandles(ctx context.Context, kc *kite.Client, token int64, d market.Date, now time.Time) ([]kite.Candle, error) {
	prev := d.AddDays(-1)
	for i := 0; i < 10 && !market.NSETradingDay(prev); i++ {
		prev = prev.AddDays(-1)
	}
	cs, err := kc.Candles(ctx, token, "minute", prev.At(9, 15), now, false)
	if err != nil {
		return nil, err
	}
	out := cs[:0]
	for _, c := range cs {
		if !c.Time.Add(time.Minute).After(now) {
			out = append(out, c)
		}
	}
	return out, nil
}

// macdFirstCross is the first bar of d starting at or after the start minute whose MACD
// line closes above its signal line after being at or below it on the bar
// before; -1 if none. It also returns each bar's MACD and signal.
func macdFirstCross(cs []kite.Candle, d market.Date) (int, []float64, []float64) {
	closes := make([]float64, len(cs))
	for i, c := range cs {
		closes[i] = c.Close
	}
	fast, slow := emaF(closes, macdFast), emaF(closes, macdSlow)
	line := make([]float64, len(closes))
	for i := range closes {
		line[i] = fast[i] - slow[i]
	}
	sig := make([]float64, len(closes))
	for i := range sig {
		sig[i] = math.NaN()
	}
	for i, v := range line {
		if !math.IsNaN(v) {
			copy(sig[i:], emaF(line[i:], macdSig))
			break
		}
	}
	from := d.At(macdStartH, macdStartM)
	for i := 1; i < len(cs); i++ {
		if cs[i].Time.Before(from) || market.DateOf(cs[i].Time.In(market.IST)) != d || math.IsNaN(sig[i-1]) {
			continue
		}
		if line[i] > sig[i] && line[i-1] <= sig[i-1] {
			return i, line, sig
		}
	}
	return -1, line, sig
}

// watch checks the watched legs' charts for a first cross. The earliest
// (on a tie, the larger MACD−signal gap) is the day's one trade: it buys on
// a fresh cross, and every other leg stops watching.
func (r *macdRun) watch(now time.Time) error {
	var watching []*macdLiveLeg
	for i := range r.st.Legs {
		l := &r.st.Legs[i]
		switch l.Phase {
		case mlWatch:
			watching = append(watching, l)
		case mlSignal, mlMissed: // the day's signal is taken (a state from before one-a-day)
			return r.dropOthers(l)
		}
	}
	type cross struct {
		l               *macdLiveLeg
		at              time.Time
		close, line, sg float64
	}
	var best *cross
	for _, l := range watching {
		cs, err := macdCandles(r.ctx, r.kc, l.Token, r.day, now)
		if err != nil {
			return fmt.Errorf("%s candles: %w", l.Symbol, err)
		}
		i, line, sig := macdFirstCross(cs, r.day)
		if i < 0 {
			continue
		}
		c := &cross{l, cs[i].Time, cs[i].Close, line[i], sig[i]}
		if best == nil || c.at.Before(best.at) || (c.at.Equal(best.at) && c.line-c.sg > best.line-best.sg) {
			best = c
		}
	}
	if best == nil {
		return nil
	}
	l := best.l
	l.Cross, l.CrossClose, l.MACD, l.Signal = best.at, best.close, best.line, best.sg
	if age := now.Sub(l.Cross.Add(time.Minute)); age > macdLiveStale {
		l.Phase, l.Note = mlMissed, fmt.Sprintf("first cross %s bar seen %s late", hhmm(l.Cross), age.Round(time.Second))
		r.post(fmt.Sprintf(":hourglass: %s %s: the day's first MACD buy cross was the %s bar, seen only now (%s after it closed). Not chased; no trade today.",
			macdName, l.Symbol, hhmm(l.Cross), age.Round(time.Second)))
		return r.dropOthers(l)
	}
	if err := r.dropOthers(l); err != nil { // l still watching: a crash here re-finds its cross
		return err
	}
	return r.buy(l)
}

// dropOthers stops every leg but the day's signal from watching.
func (r *macdRun) dropOthers(took *macdLiveLeg) error {
	changed := false
	for i := range r.st.Legs {
		l := &r.st.Legs[i]
		if l == took || l.Phase != mlWatch {
			continue
		}
		l.Phase, l.Note = mlNone, fmt.Sprintf("one trade a day: %s crossed first (%s bar)", took.Symbol, hhmm(took.Cross))
		r.post(fmt.Sprintf(":no_entry_sign: %s %s: stopped watching, one trade a day and %s crossed first (%s bar).", macdName, l.Symbol, took.Symbol, hhmm(took.Cross)))
		changed = true
	}
	if !changed {
		return nil
	}
	return r.save()
}

func hhmm(t time.Time) string { return t.In(market.IST).Format("15:04") }

// macdHeld is the net quantity of each F&O symbol (the broker's name for it)
// b holds, in every product and in its intraday product.
func macdHeld(ctx context.Context, b manual.Broker) (map[string]int64, map[string]int64, error) {
	ps, err := b.Positions(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("%s positions: %w", b.Name(), err)
	}
	all, intra := map[string]int64{}, map[string]int64{}
	for _, p := range ps {
		all[p.Symbol] += p.Qty
		if strings.EqualFold(p.Product, b.Product()) {
			intra[p.Symbol] += p.Qty
		}
	}
	return all, intra, nil
}

// macdBudgets is the ₹ for each contract a broker with funds buys: the whole
// margin on the ATM when it is under ₹capital; ₹capital exactly on the ATM;
// up to macdSplitAbove, ₹capital on the ATM and the rest on the ITM; above
// it, the whole margin capped at macdMaxSpend, half on each. pad: any split
// or whole-margin buy is sized 3% above the LTP so the market order has room
// to fill above it.
func macdBudgets(capital, funds float64) (atm, itm float64, pad bool) {
	switch {
	case funds > macdSplitAbove:
		total := min(funds, macdMaxSpend)
		return total / 2, total / 2, true // the buffer stays on even under the cap (user, 2026-12-02)
	case funds > capital:
		return capital, funds - capital, true
	case funds < capital:
		return funds, 0, true
	}
	return capital, 0, false
}

// macdLots is how many lots budget buys at price.
func macdLots(budget, price float64, lot int64, pad bool) int64 {
	p := price
	if pad {
		p *= macdMarginPad
	}
	if p <= 0 || lot <= 0 || budget <= 0 {
		return 0
	}
	return int64(budget / (p * float64(lot)))
}

// macdNetTarget is the lowest tick at which selling qty bought at avg nets
// +2% of the buy's value after charges: the buy's and the sell's at that
// price, each order (freeze slice) paying its own brokerage, from the costs
// schedule (Zerodha's rates; Upstox and Fyers charge about the same). With
// no rates for the day it falls back to the gross +2%.
func macdNetTarget(costs *cost.Schedule, t *macdTrade, right market.Right, avg float64, qty int64, at time.Time) float64 {
	gross := math.Ceil(avg*(1+macdTargetPct)/macdTickSize-1e-6) * macdTickSize
	if costs == nil {
		return gross
	}
	inst := market.Option(market.NFO, "NIFTY", t.Expiry, market.Rupees(t.Strike), right, t.Lot)
	charges := func(side market.Side, price float64) (float64, error) {
		var sum market.Paise
		for _, q := range macdSlices(qty, max(t.Lot, 1)) {
			c, err := costs.Charges(market.Fill{Instrument: inst, Side: side, Qty: q, Price: market.Rupees(price), Time: at, Kind: market.Traded})
			if err != nil {
				return 0, err
			}
			sum += c
		}
		return sum.Rupees(), nil
	}
	buyC, err := charges(market.Buy, avg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "macd target charges:", err)
		return gross
	}
	want := avg * float64(qty) * macdTargetPct
	for p := gross; p < avg*2; p += macdTickSize {
		p = math.Round(p/macdTickSize) * macdTickSize
		sellC, err := charges(market.Sell, p)
		if err != nil {
			fmt.Fprintln(os.Stderr, "macd target charges:", err)
			return gross
		}
		if (p-avg)*float64(qty)-buyC-sellC >= want-1e-6 {
			return p
		}
	}
	return gross
}

// macdSlices splits qty into orders no larger than the freeze quantity, in
// whole lots.
func macdSlices(qty, lot int64) []int64 {
	max := macdFreeze / lot * lot
	var out []int64
	for qty > 0 {
		q := min(qty, max)
		out = append(out, q)
		qty -= q
	}
	return out
}

// buy places the signal's buys on every broker, then reads the fills.
func (r *macdRun) buy(l *macdLiveLeg) error {
	l.Phase = mlSignal
	ltps := map[string]float64{}
	for _, name := range r.brokers {
		if err := r.placeBroker(l, name, ltps); err != nil {
			return err
		}
	}
	for j := range l.Trades {
		if l.Trades[j].Phase == mtBuying {
			if err := r.readBuy(l, &l.Trades[j]); err != nil {
				return err
			}
		}
	}
	return nil
}

// placeBroker sizes one broker's ATM (and, on a big margin, ITM) buys, then
// places them; each is a trade on l, buying or skipped.
func (r *macdRun) placeBroker(l *macdLiveLeg, name string, ltps map[string]float64) error {
	skip := func(kind, why string) error {
		l.Trades = append(l.Trades, macdTrade{Broker: name, Kind: kind, Phase: mtSkipped, Note: why})
		r.post(fmt.Sprintf(":double_vertical_bar: %s %s %s %s: MACD buy cross on the %s bar (close ₹%.2f) but no buy: %s.",
			macdName, brokerTitle(name), kind, l.Symbol, hhmm(l.Cross), l.CrossClose, why))
		return r.save()
	}
	b, err := r.broker(name)
	if err != nil {
		return skip("", err.Error())
	}
	held, _, err := macdHeld(r.ctx, b)
	if err != nil {
		return skip("", err.Error())
	}
	funds, err := b.Funds(r.ctx)
	if err != nil {
		return skip("", fmt.Sprintf("%s funds: %v", name, err))
	}
	atmB, itmB, pad := macdBudgets(r.capital, funds)
	type plan struct {
		kind   string
		strike float64
		budget float64
	}
	plans := []plan{{"ATM", r.st.Strike, atmB}}
	if itmB > 0 {
		plans = append(plans, plan{"ITM", macdITM(r.st.Strike, l.Right), itmB})
	}
	first := len(l.Trades)
	for _, p := range plans {
		t := macdTrade{Broker: name, Kind: p.kind, Strike: p.strike}
		if why := r.sizeBuy(l, b, &t, held, p.budget, pad, ltps); why != "" {
			if err := skip(p.kind, why); err != nil {
				return err
			}
			continue
		}
		switch {
		case itmB > 0:
			t.Note = strings.TrimSpace(t.Note + fmt.Sprintf(" ₹%.0f of the margin ₹%.0f (ATM ₹%.0f + ITM ₹%.0f)", atmB+itmB, funds, atmB, itmB))
		case pad:
			t.Note = strings.TrimSpace(t.Note + fmt.Sprintf(" sized on the whole margin ₹%.0f", funds))
		}
		l.Trades = append(l.Trades, t)
	}
	if err := r.save(); err != nil { // before the orders: a crash after them is read back by tag
		return err
	}
	for j := first; j < len(l.Trades); j++ {
		if t := &l.Trades[j]; t.Phase == mtBuying {
			if j > first && pad { // the ATM's buy has taken its margin: fit the ITM to what is left now
				if why := r.refit(b, t, ltps); why != "" {
					t.Phase, t.Note = mtSkipped, strings.TrimSpace(t.Note+" "+why)
					r.post(fmt.Sprintf(":double_vertical_bar: %s %s %s %s: no buy: %s.", macdName, brokerTitle(name), t.Kind, t.Name, why))
					if err := r.save(); err != nil {
						return err
					}
					continue
				}
			}
			for _, q := range macdSlices(t.Qty, t.Lot) {
				if _, err := b.Place(r.ctx, manual.OrderReq{Symbol: t.Symbol, Exchange: macdExchange, Product: b.Product(), Side: "BUY",
					Type: "MARKET", Qty: q, Tag: t.BuyTag}); err != nil {
					r.post(fmt.Sprintf(":x: %s %s %s %s: buy order failed: %v", macdName, brokerTitle(name), t.Kind, t.Name, err))
					break // what filled is read after
				}
			}
		}
	}
	return nil
}

// sizeBuy picks t's contract (the next expiry if the broker holds this one)
// and quantity on budget, leaving t buying; or it returns why there is none.
// refit shrinks t to the margin the broker has available now, read again
// after the earlier leg's buy went in; "" when some lots still fit.
func (r *macdRun) refit(b manual.Broker, t *macdTrade, ltps map[string]float64) string {
	funds, err := b.Funds(r.ctx)
	if err != nil {
		return fmt.Sprintf("%s funds: %v", b.Name(), err)
	}
	ltp := ltps[macdExchange+":"+t.Name]
	lots := min(macdLots(funds, ltp, t.Lot, true), t.Qty/max(t.Lot, 1))
	if lots < 1 {
		return fmt.Sprintf("₹%.0f margin left after the ATM buys no lot at ₹%.2f", funds, ltp)
	}
	if q := lots * t.Lot; q < t.Qty {
		t.Note = strings.TrimSpace(t.Note + fmt.Sprintf(" cut to %d of %d: ₹%.0f margin left after the ATM", q, t.Qty, funds))
		t.Qty = q
		if err := r.save(); err != nil {
			fmt.Fprintln(os.Stderr, "macd save:", err)
		}
	}
	return ""
}

func (r *macdRun) sizeBuy(l *macdLiveLeg, b manual.Broker, t *macdTrade, held map[string]int64, budget float64, pad bool, ltps map[string]float64) string {
	c, in, ok := r.contract(r.st.Expiry, t.Strike, l.Right)
	if !ok {
		return fmt.Sprintf("Kite lists no NIFTY %.0f %s for %s", t.Strike, l.Right, r.st.Expiry)
	}
	sym, err := b.Symbol(c)
	if err != nil {
		return err.Error()
	}
	why := ""
	if held[sym] != 0 {
		why = fmt.Sprintf("already holds %d of %s", held[sym], in.Symbol)
		nc, nin, ok := r.contract(r.st.Next, t.Strike, l.Right)
		if !ok {
			return why + fmt.Sprintf("; Kite lists no %.0f %s for the next expiry %s", t.Strike, l.Right, r.st.Next)
		}
		nsym, err := b.Symbol(nc)
		if err != nil {
			return why + "; " + err.Error()
		}
		if held[nsym] != 0 {
			return why + fmt.Sprintf(" and %d of the next expiry's %s", held[nsym], nin.Symbol)
		}
		c, in, sym, t.Rolled = nc, nin, nsym, true
	}
	key := macdExchange + ":" + in.Symbol
	ltp, ok := ltps[key]
	if !ok {
		qs, err := r.kc.Quotes(r.ctx, []string{key})
		if err != nil {
			return fmt.Sprintf("quote %s: %v", in.Symbol, err)
		}
		ltp = qs[key].Last
		ltps[key] = ltp
	}
	lots := macdLots(budget, ltp, in.LotSize, pad)
	if lots < 1 {
		return fmt.Sprintf("₹%.0f buys no lot of %s at ₹%.2f (lot %d)", budget, in.Symbol, ltp, in.LotSize)
	}
	t.Name, t.Symbol, t.Token, t.Expiry, t.Lot = in.Symbol, sym, in.Token, c.Expiry, in.LotSize
	t.Qty = lots * in.LotSize
	t.BuyTag = fmt.Sprintf("macd%s%s", l.Right, strings.ReplaceAll(r.day.String(), "-", ""))
	t.Phase, t.Note = mtBuying, why
	return ""
}

// tagFills waits for tag's orders on sym to finish and returns the filled
// quantity, the average price, the orders' ids, whether any were found and
// the first rejection message.
func (r *macdRun) tagFills(b manual.Broker, sym, tag string) (int64, float64, []string, string, error) {
	deadline := time.Now().Add(macdFillWait)
	for {
		o, err := r.tagOrders(b, sym, tag)
		if err != nil {
			return 0, 0, nil, "", err
		}
		if len(o.open) == 0 || time.Now().After(deadline) {
			msg := o.msg
			if len(o.open) > 0 {
				msg = strings.TrimSpace(msg + " (orders still open after 20s)")
			}
			if len(o.ids) == 0 {
				msg = "no order reached " + brokerTitle(b.Name())
			}
			return o.qty, o.avg, o.ids, msg, nil
		}
		if err := sleepCtx(r.ctx, 500*time.Millisecond); err != nil {
			return 0, 0, nil, "", err
		}
	}
}

// macdTagged is the broker's orders in one contract under one tag, as now.
type macdTagged struct {
	qty  int64   // filled
	avg  float64 // of the fills
	ids  []string
	open []string // not yet complete, rejected or cancelled
	msg  string   // the status of a finished order that filled nothing
}

func (r *macdRun) tagOrders(b manual.Broker, sym, tag string) (macdTagged, error) {
	var out macdTagged
	ords, err := b.Orders(r.ctx)
	if err != nil {
		return out, fmt.Errorf("%s orders: %w", b.Name(), err)
	}
	var val float64
	for _, o := range ords {
		if o.Tag != tag || o.Symbol != sym {
			continue
		}
		out.ids = append(out.ids, o.ID)
		s, err := b.Order(r.ctx, o.ID)
		if err != nil {
			return out, fmt.Errorf("%s order %s: %w", b.Name(), o.ID, err)
		}
		if !s.Done {
			out.open = append(out.open, o.ID)
		}
		out.qty += s.Filled
		val += float64(s.Filled) * s.Average
		if s.Done && s.Filled == 0 && out.msg == "" {
			out.msg = s.Status
		}
	}
	if out.qty > 0 {
		out.avg = val / float64(out.qty)
	}
	return out, nil
}

func (r *macdRun) readBuy(l *macdLiveLeg, t *macdTrade) error {
	b, err := r.broker(t.Broker)
	if err != nil {
		return err
	}
	qty, avg, ids, msg, err := r.tagFills(b, t.Symbol, t.BuyTag)
	if err != nil {
		return err
	}
	t.BuyIDs = ids
	if qty == 0 {
		t.Phase = mtFailed
		t.Note = strings.TrimSpace(t.Note + "; buy: " + msg)
		r.post(fmt.Sprintf(":x: %s %s %s %s: MACD cross on the %s bar but nothing bought: %s", macdName, brokerTitle(t.Broker), t.Kind, t.Name, hhmm(l.Cross), msg))
		return r.save()
	}
	t.Qty, t.Buy, t.BuyAt = qty, avg, time.Now()
	t.Target = macdNetTarget(r.costs, t, l.Right, avg, qty, time.Now())
	t.Phase = mtOpen
	if err := r.save(); err != nil {
		return err
	}
	roll := ""
	if t.Rolled {
		roll = fmt.Sprintf("\n%s, so bought the next expiry (%s) instead.", brokerTitle(t.Broker)+" "+t.Note, t.Expiry)
	}
	part := ""
	if msg != "" {
		part = " · " + msg
	}
	r.post(fmt.Sprintf(":large_green_circle: *%s %s BUY %s %s* %d qty (%d lots) @ ₹%.2f = ₹%.0f · signal: MACD %.2f crossed above signal %.2f on the %s bar (close ₹%.2f) · target ₹%.2f (+2%% net of charges), watched live, then a limit sell at it%s%s",
		macdName, brokerTitle(t.Broker), t.Kind, t.Name, t.Qty, t.Qty/max(t.Lot, 1), t.Buy, t.Buy*float64(t.Qty), l.MACD, l.Signal, hhmm(l.Cross), l.CrossClose, t.Target, part, roll))
	if r.ticker != nil {
		return r.subscribe()
	}
	return nil
}

// placeSell puts in t's target sell, a LIMIT at the target, once the LTP
// has reached it; it rests until filled (pollSell) or the square-off.
func (r *macdRun) placeSell(b manual.Broker, t *macdTrade, ltp float64) error {
	_, intra, err := macdHeld(r.ctx, b)
	if err != nil {
		r.sellTrouble(t, err.Error())
		return nil
	}
	qty := min(t.Qty, intra[t.Symbol])
	if qty <= 0 {
		return r.outside(b, t, intra[t.Symbol])
	}
	t.SellTag = fmt.Sprintf("macdx%s%s", strings.TrimPrefix(t.BuyTag, "macd")[:2], strings.ReplaceAll(r.day.String(), "-", ""))
	t.Phase, t.SellQty = mtSelling, qty
	t.Note = strings.TrimSpace(t.Note + fmt.Sprintf(" target seen at LTP ₹%.2f", ltp))
	if err := r.save(); err != nil {
		return err
	}
	placed := 0
	for _, q := range macdSlices(qty, max(t.Lot, 1)) {
		if _, err := b.Place(r.ctx, manual.OrderReq{Symbol: t.Symbol, Exchange: macdExchange, Product: b.Product(), Side: "SELL",
			Type: "LIMIT", Price: t.Target, Qty: q, Tag: t.SellTag}); err != nil {
			r.post(fmt.Sprintf(":x: %s %s %s: target limit sell order failed: %v", macdName, brokerTitle(t.Broker), t.Name, err))
			break
		}
		placed++
	}
	if placed > 0 {
		r.post(fmt.Sprintf(":dart: %s %s %s: LTP ₹%.2f reached the target; limit sell %d qty @ ₹%.2f placed",
			macdName, brokerTitle(t.Broker), t.Name, ltp, qty, t.Target))
	}
	return nil
}

// pollSells reads every resting target sell.
func (r *macdRun) pollSells() {
	for i := range r.st.Legs {
		for j := range r.st.Legs[i].Trades {
			if t := &r.st.Legs[i].Trades[j]; t.Phase == mtSelling {
				if err := r.pollSell(t); err != nil {
					fmt.Fprintf(os.Stderr, "macd %s %s sell: %v\n", t.Broker, t.Name, err)
				}
			}
		}
	}
}

// pollSell closes t when its target sell has filled in full. When every
// order is finished with nothing filled (rejected, cancelled), it goes back
// to watching and the next tick at the target places it again.
func (r *macdRun) pollSell(t *macdTrade) error {
	b, err := r.broker(t.Broker)
	if err != nil {
		return err
	}
	o, err := r.tagOrders(b, t.Symbol, t.SellTag)
	if err != nil {
		return err
	}
	t.SellIDs = o.ids
	switch {
	case o.qty >= t.SellQty:
		return r.closed(b, t, o.avg, o.qty, "target", o.ids)
	case len(o.open) == 0 && o.qty == 0:
		msg := o.msg
		if len(o.ids) == 0 {
			msg = "no order reached " + brokerTitle(b.Name())
		}
		t.Phase = mtOpen
		r.sellTrouble(t, "limit sell not filled ("+msg+")")
	}
	return nil
}

// sellHeld settles a resting target sell when the position is gone (sold by
// hand) or at the sweep after the square-off: what the limit filled plus the
// other sells, any limit order still open cancelled.
func (r *macdRun) sellHeld(t *macdTrade, sweep bool) error {
	b, err := r.broker(t.Broker)
	if err != nil {
		return err
	}
	_, intra, err := macdHeld(r.ctx, b)
	if err != nil {
		return err
	}
	held := intra[t.Symbol]
	if held > 0 && !sweep {
		return nil
	}
	if held > 0 {
		t.Phase, t.Note = mtFailed, strings.TrimSpace(t.Note+fmt.Sprintf(" still %d intraday at 15:29", held))
		r.post(fmt.Sprintf(":rotating_light: %s %s %s: still holds %d intraday at 15:29 with the target limit sell unfilled. Check %s now.",
			macdName, brokerTitle(t.Broker), t.Name, held, brokerTitle(t.Broker)))
		return r.save()
	}
	o, err := r.tagOrders(b, t.Symbol, t.SellTag)
	if err != nil {
		return err
	}
	for _, id := range o.open {
		if err := b.Cancel(r.ctx, id); err != nil {
			fmt.Fprintf(os.Stderr, "macd cancel %s: %v\n", id, err)
		}
	}
	t.SellIDs = o.ids
	oAvg, oQty, oIDs, err := r.otherSells(b, t)
	if err != nil {
		return err
	}
	oQty = min(oQty, max(t.Qty-o.qty, 0))
	qty := o.qty + oQty
	if qty == 0 {
		return r.outside(b, t, held)
	}
	avg := (o.avg*float64(o.qty) + oAvg*float64(oQty)) / float64(qty)
	how := "squareoff"
	if !sweep {
		how = "outside"
	}
	switch {
	case oQty == 0:
		how = "target"
	case o.qty > 0:
		t.Note = strings.TrimSpace(t.Note + fmt.Sprintf(" limit filled %d @ ₹%.2f, %d %s @ ₹%.2f", o.qty, o.avg, oQty, how, oAvg))
		how = "partial"
	}
	return r.closed(b, t, avg, qty, how, append(o.ids, oIDs...))
}

// stillHeld notices a position closed outside serene (by hand, or the
// broker's own square-off before the sweep).
func (r *macdRun) stillHeld(t *macdTrade) error {
	b, err := r.broker(t.Broker)
	if err != nil {
		return err
	}
	_, intra, err := macdHeld(r.ctx, b)
	if err != nil {
		return err
	}
	if intra[t.Symbol] <= 0 {
		return r.outside(b, t, intra[t.Symbol])
	}
	return nil
}

// outside closes t at the average of today's intraday sells not tagged by serene.
func (r *macdRun) outside(b manual.Broker, t *macdTrade, held int64) error {
	avg, qty, ids, err := r.otherSells(b, t)
	if err != nil {
		return err
	}
	if qty == 0 {
		t.Phase, t.Exit, t.Note = mtDone, "outside", strings.TrimSpace(t.Note+fmt.Sprintf(" %s intraday holds %d, no sell found", t.Broker, held))
		r.post(fmt.Sprintf(":warning: %s %s %s: the intraday position is gone (%d) and no sell was found; stopped watching. Check %s.",
			macdName, brokerTitle(t.Broker), t.Name, held, brokerTitle(t.Broker)))
		return r.save()
	}
	return r.closed(b, t, avg, qty, "outside", ids)
}

// squaredOff closes t after the broker's intraday square-off.
func (r *macdRun) squaredOff(t *macdTrade) error {
	b, err := r.broker(t.Broker)
	if err != nil {
		return err
	}
	_, intra, err := macdHeld(r.ctx, b)
	if err != nil {
		return err
	}
	if intra[t.Symbol] > 0 {
		t.Phase, t.Note = mtFailed, strings.TrimSpace(t.Note+fmt.Sprintf(" still %d intraday at 15:29", intra[t.Symbol]))
		r.post(fmt.Sprintf(":rotating_light: %s %s %s: still holds %d intraday at 15:29, after the square-off time. Check %s now.",
			macdName, brokerTitle(t.Broker), t.Name, intra[t.Symbol], brokerTitle(t.Broker)))
		return r.save()
	}
	avg, qty, ids, err := r.otherSells(b, t)
	if err != nil {
		return err
	}
	if qty == 0 {
		return r.outside(b, t, 0)
	}
	return r.closed(b, t, avg, qty, "squareoff", ids)
}

// otherSells is today's filled intraday sells of t's contract that aren't
// serene's target sell.
func (r *macdRun) otherSells(b manual.Broker, t *macdTrade) (float64, int64, []string, error) {
	fills, err := b.Fills(r.ctx)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("%s fills: %w", b.Name(), err)
	}
	ours := map[string]bool{}
	for _, id := range t.SellIDs {
		ours[id] = true
	}
	var qty int64
	var val float64
	var ids []string
	for _, f := range fills {
		if f.Symbol == t.Symbol && f.Side == "SELL" && strings.EqualFold(f.Product, b.Product()) && f.Qty > 0 && !ours[f.OrderID] {
			qty += f.Qty
			val += float64(f.Qty) * f.Price
			ids = append(ids, f.OrderID)
		}
	}
	if qty == 0 {
		return 0, 0, nil, nil
	}
	return val / float64(qty), min(qty, t.Qty), ids, nil
}

// closed records t's exit, its charges from the broker (none on Fyers),
// posts the result and appends it to the report.
func (r *macdRun) closed(b manual.Broker, t *macdTrade, avg float64, qty int64, how string, sellIDs []string) error {
	t.Phase, t.Exit, t.Sell, t.SellAt, t.SellQty = mtDone, how, avg, time.Now(), qty
	want := map[string]bool{}
	for _, id := range append(append([]string{}, t.BuyIDs...), sellIDs...) {
		want[id] = true
	}
	if fills, err := b.Fills(r.ctx); err == nil {
		var mine []manual.Fill
		for _, f := range fills {
			if want[f.OrderID] {
				mine = append(mine, f)
			}
		}
		if ch, err := b.Charges(r.ctx, mine); err == nil {
			for _, f := range mine {
				if c, ok := ch[f.OrderID]; ok {
					t.Charges += c
					t.Priced = true
				}
			}
		} else {
			fmt.Fprintln(os.Stderr, "macd charges:", err)
		}
	} else {
		fmt.Fprintln(os.Stderr, "macd fills:", err)
	}
	if err := r.save(); err != nil {
		return err
	}
	gross := (t.Sell - t.Buy) * float64(qty)
	net := gross - t.Charges
	what := map[string]string{"target": "target hit, limit sell filled", "partial": "limit sell part-filled, the rest closed by the square-off or by hand", "squareoff": "target not hit; intraday square-off",
		"outside": "closed outside serene"}[how]
	icon := ":dart:"
	if how != "target" {
		icon = ":checkered_flag:"
	}
	charges := fmt.Sprintf("charges ₹%.0f, *net ₹%.0f*", t.Charges, net)
	if !t.Priced {
		charges = fmt.Sprintf("charges not priced, *net before charges ₹%.0f*", gross)
	}
	r.post(fmt.Sprintf("%s *%s %s SELL %s* %d qty @ ₹%.2f (%s) · bought ₹%.2f at %s, %+.2f%% · gross ₹%.0f, %s",
		icon, macdName, brokerTitle(t.Broker), t.Name, qty, t.Sell, what, t.Buy, t.BuyAt.In(market.IST).Format("15:04:05"), (t.Sell/t.Buy-1)*100, gross, charges))
	f := func(v float64) string { return fmt.Sprintf("%.2f", v) }
	var leg *macdLiveLeg
	for i := range r.st.Legs {
		for j := range r.st.Legs[i].Trades {
			if &r.st.Legs[i].Trades[j] == t {
				leg = &r.st.Legs[i]
			}
		}
	}
	right, signal, cross := "", "", ""
	if leg != nil {
		right, signal, cross = string(leg.Right), leg.Symbol, hhmm(leg.Cross)
	}
	row := []string{r.day.String(), t.Broker, right, signal, t.Name, fmt.Sprint(t.Rolled), cross, fmt.Sprint(qty),
		f(t.Buy), t.BuyAt.In(market.IST).Format("15:04:05"), f(t.Target), f(t.Sell), t.SellAt.In(market.IST).Format("15:04:05"), how,
		f(gross), f(t.Charges), fmt.Sprint(t.Priced), f(net)}
	if err := appendCSVRow(r.report, []string{"day", "broker", "right", "signal_symbol", "trade_symbol", "rolled", "cross_bar", "qty",
		"buy", "buy_at", "target", "sell", "sell_at", "exit", "gross", "charges", "charges_priced", "net"}, row); err != nil {
		fmt.Fprintln(os.Stderr, "macd report:", err)
	}
	return nil
}

func (r *macdRun) summary() {
	if r.st.Summary {
		return
	}
	r.st.Summary = true
	var parts []string
	var net float64
	for _, l := range r.st.Legs {
		if l.Phase != mlSignal {
			parts = append(parts, fmt.Sprintf("%s %s %s", l.Symbol, l.Phase, l.Note))
			continue
		}
		for _, t := range l.Trades {
			switch t.Phase {
			case mtDone:
				n := (t.Sell-t.Buy)*float64(t.SellQty) - t.Charges
				net += n
				parts = append(parts, fmt.Sprintf("%s %s ₹%.2f→₹%.2f (%s) net ₹%.0f", brokerTitle(t.Broker), t.Name, t.Buy, t.Sell, t.Exit, n))
			default:
				parts = append(parts, fmt.Sprintf("%s %s %s %s %s", brokerTitle(t.Broker), t.Kind, l.Symbol, t.Phase, t.Note))
			}
		}
	}
	r.post(fmt.Sprintf(":bar_chart: *%s %s done* · %s · day net ₹%.0f (Fyers before charges)", macdName, r.day, strings.Join(parts, " · "), net))
}

// macdLiveCheck prints the day's ATM and MACD crosses so far, and (today)
// the live state and each broker's funds and holdings. It places nothing.
func macdLiveCheck(ctx context.Context, kc *kite.Client, cl *clients, brokers []string, d market.Date, liveDir string, today bool) error {
	ins, err := kc.Instruments(ctx, macdExchange)
	if err != nil {
		return err
	}
	r := &macdRun{ctx: ctx, kc: kc, cl: cl, brokers: brokers, day: d}
	r.byKey = map[string]kite.Instrument{}
	for _, i := range ins {
		if i.Name == "NIFTY" && (i.Type == "CE" || i.Type == "PE") {
			r.byKey[macdKey(i.Expiry, i.Strike, market.Right(i.Type))] = i
		}
	}
	st, err := macdPick(ctx, kc, r.byKey, d)
	if err != nil {
		return err
	}
	day, dayAt, dayGap := "", time.Time{}, 0.0
	if st == nil {
		fmt.Println("no NIFTY", macdStartLabel, "bar yet for", d)
	} else {
		r.st = *st
		fmt.Printf("%s: NIFTY %s open %.2f → ATM %.0f, expiry %s (next %s), lot %d\n", d, macdStartLabel, st.Open, st.Strike, st.Expiry, st.Next, st.Lot)
		now := time.Now()
		if end := d.At(15, 30); now.After(end) {
			now = end
		}
		for _, l := range st.Legs {
			cs, err := macdCandles(ctx, kc, l.Token, d, now)
			if err != nil {
				fmt.Printf("  %s: candles: %v\n", l.Symbol, err)
				continue
			}
			i, line, sig := macdFirstCross(cs, d)
			if i < 0 {
				fmt.Printf("  %s: no MACD buy cross from %s (%d bars)\n", l.Symbol, macdStartLabel, len(cs))
				continue
			}
			if g := line[i] - sig[i]; day == "" || cs[i].Time.Before(dayAt) || (cs[i].Time.Equal(dayAt) && g > dayGap) {
				day, dayAt, dayGap = l.Symbol, cs[i].Time, g
			}
			fmt.Printf("  %s: first cross %s bar, close %.2f (MACD %.2f > signal %.2f) → buy ~%s, target %.2f\n",
				l.Symbol, hhmm(cs[i].Time), cs[i].Close, line[i], sig[i], cs[i].Time.Add(time.Minute+macdMinuteSettled).In(market.IST).Format("15:04:05"),
				cs[i].Close*(1+macdTargetPct))
			for _, c := range cs[i+1:] {
				if c.High >= cs[i].Close*(1+macdTargetPct) {
					fmt.Printf("    1m high reaches +2%% in the %s bar (high %.2f)\n", hhmm(c.Time), c.High)
					break
				}
			}
		}
	}
	if day != "" {
		fmt.Printf("  the day's one trade: %s (%s bar)\n", day, hhmm(dayAt))
	}
	if !today {
		return nil
	}
	var ls macdLiveState
	if ok, err := readJSONFile(filepath.Join(liveDir, "macd-"+d.String()+".json"), &ls); err != nil {
		return err
	} else if ok {
		fmt.Printf("state: strike %.0f done %v\n", ls.Strike, ls.Done)
		for _, l := range ls.Legs {
			fmt.Printf("  %s %s %s\n", l.Symbol, l.Phase, l.Note)
			for _, t := range l.Trades {
				fmt.Printf("    %s %s %s qty %d buy %.2f target %.2f sell %.2f exit %s %s\n", t.Broker, t.Phase, t.Name, t.Qty, t.Buy, t.Target, t.Sell, t.Exit, t.Note)
			}
		}
	} else {
		fmt.Println("state: none for", d)
	}
	r.ups, r.fys = macdBrokerSymbols(ctx, cl, brokers)
	for _, name := range brokers {
		b, err := r.broker(name)
		if err != nil {
			fmt.Printf("%s: %v\n", name, err)
			continue
		}
		funds, err := b.Funds(ctx)
		if err != nil {
			fmt.Printf("%s funds: %v\n", name, err)
		} else {
			fmt.Printf("%s funds ₹%.0f\n", name, funds)
		}
		held, intra, err := macdHeld(ctx, b)
		if err != nil {
			fmt.Printf("%s: %v\n", name, err)
			continue
		}
		if st == nil {
			continue
		}
		atmB, itmB, _ := macdBudgets(macdCapital, funds)
		fmt.Printf("  a signal now buys ₹%.0f ATM", atmB)
		if itmB > 0 {
			fmt.Printf(" + ₹%.0f ITM", itmB)
		}
		fmt.Println()
		for _, l := range st.Legs {
			for _, e := range []market.Date{st.Expiry, st.Next} {
				for _, k := range []float64{st.Strike, macdITM(st.Strike, l.Right)} {
					c, in, ok := r.contract(e, k, l.Right)
					if !ok {
						continue
					}
					sym, err := b.Symbol(c)
					if err != nil {
						fmt.Printf("  %s: %v\n", in.Symbol, err)
						continue
					}
					fmt.Printf("  holds %s (%s): %d (intraday %d)\n", in.Symbol, sym, held[sym], intra[sym])
				}
			}
		}
	}
	return nil
}
