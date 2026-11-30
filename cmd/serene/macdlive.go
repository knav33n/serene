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
	"serene/internal/kite"
	"serene/internal/market"
	"serene/internal/slack"
)

// macd_cross live (user, 2026-11-30): NIFTY ATM CE and PE, ATM = the NIFTY
// 10:00 minute bar's open rounded to 100, fixed for the day, nearest expiry.
// On each contract's 1-minute chart, buy at the first bullish MACD(12,26,9)
// cross (MACD line closes above the signal line) of a bar starting at or
// after 10:00. One trade per contract per day. If Zerodha already holds the
// contract (any product: stbt's straddle, a manual trade), buy the same
// strike and right in the next expiry instead. ₹3L per trade (less when the
// account has less). Target +2% on the average fill, watched on Kite's
// websocket and sold at MARKET when the LTP reaches it; no target order
// rests at the exchange. Zerodha only, MIS (user's choice): with no stop and
// no time exit, Zerodha squares off whatever is still open at ~15:20.
// Everything goes to C0CMXPP7EKG.
//
// My choices: MACD on Kite's 1m candles with the previous session as
// warm-up (as a chart shows it), checked 3 s after each minute closes; a
// cross more than 3 minutes old when first seen (the service was down) is
// missed, not chased; no entries after 15:15; orders split at NIFTY's
// freeze quantity.
const (
	macdLiveFrom      = 10 * 60     // ATM bar and the first bar that may cross
	macdLiveLastEntry = 15*60 + 15  // no buys after
	macdLiveSweep     = 15*60 + 25  // after Zerodha's MIS square-off
	macdLiveEnd       = 15*60 + 31  // service idles after
	macdLiveStart     = 9*60 + 59   // service wakes
	macdCapital       = 300000.0    // ₹ per trade
	macdFreeze        = int64(1755) // NIFTY freeze quantity
	macdLiveStale     = 3 * time.Minute
	macdStrikeStep    = 100.0
	macdIndexQuote    = "NSE:NIFTY 50"
	macdExchange      = "NFO"
	macdProduct       = "MIS"
	macdName          = "macd_cross"
	macdDefaultChan   = "C0CMXPP7EKG"
	macdTargetPct     = macdTarget // 2%, shared with the macdmae report
	macdTickSize      = 0.05
	macdFillWait      = 20 * time.Second
	macdMinuteSettled = 3 * time.Second
)

// Leg phases.
const (
	mlWatch   = "watch"   // waiting for the first cross
	mlBuying  = "buying"  // buy orders placed, fills not yet read
	mlOpen    = "open"    // bought, watching for the target
	mlSelling = "selling" // target sell placed
	mlDone    = "done"    // sold (target, or Zerodha's square-off)
	mlNone    = "none"    // no cross by the last entry time
	mlSkipped = "skipped" // signal, but nothing bought (held both expiries, no funds)
	mlMissed  = "missed"  // the first cross was already old when seen
	mlFailed  = "failed"  // order trouble; see Note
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

	// the trade (Symbol/Token of the contract actually bought)
	TradeSymbol string      `json:"trade_symbol,omitempty"`
	TradeToken  int64       `json:"trade_token,omitempty"`
	TradeExpiry market.Date `json:"trade_expiry,omitempty"`
	Rolled      bool        `json:"rolled,omitempty"`
	Qty         int64       `json:"qty,omitempty"`
	BuyTag      string      `json:"buy_tag,omitempty"`
	Buy         float64     `json:"buy,omitempty"`
	BuyAt       time.Time   `json:"buy_at,omitempty"`
	Target      float64     `json:"target,omitempty"`
	SellTag     string      `json:"sell_tag,omitempty"`
	Sell        float64     `json:"sell,omitempty"`
	SellAt      time.Time   `json:"sell_at,omitempty"`
	SellQty     int64       `json:"sell_qty,omitempty"`
	Exit        string      `json:"exit,omitempty"` // target, squareoff, outside
	Charges     float64     `json:"charges,omitempty"`
}

func (l *macdLiveLeg) terminal() bool {
	switch l.Phase {
	case mlDone, mlNone, mlSkipped, mlMissed, mlFailed:
		return true
	}
	return false
}

func runLiveMACD(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("live macd", flag.ContinueOnError)
	useSlack := fs.Bool("slack", false, "post every signal, order, fill and P&L to --channel")
	channelS := fs.String("channel", macdDefaultChan, "Slack channel for macd_cross")
	check := fs.Bool("check", false, "read-only: today's state, ATM, MACD so far, funds and holdings; place nothing")
	replay := fs.String("replay", "", "read-only: the ATM and first crosses for a past day YYYY-MM-DD from Kite candles (unexpired contracts only)")
	liveDir := fs.String("live-dir", "data/live", "live state")
	report := fs.String("report", "reports/live_macd.csv", "closed trades")
	capital := fs.Float64("capital", macdCapital, "₹ per trade")
	if err := fs.Parse(args); err != nil {
		return err
	}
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
		return macdLiveCheck(ctx, kc, d, *liveDir, *check)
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
		var err error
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
		r := &macdRun{ctx: ctx, client: client, channel: channel, day: d, capital: *capital,
			path: filepath.Join(*liveDir, "macd-"+d.String()+".json"), report: *report}
		err := r.run()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		stbtAlertOnce(ctx, client, channel, filepath.Join(*liveDir, "macd_alert.json"), "serene live macd ("+macdName+", Zerodha)", err)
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
	path    string
	report  string

	kc     *kite.Client
	st     macdLiveState
	byKey  map[string]kite.Instrument // expiry|strike|right
	ticker *kite.Ticker
	subbed map[int64]bool
}

func (r *macdRun) post(text string) { post(r.ctx, r.client, r.channel, text) }
func (r *macdRun) save() error      { return writeJSONFile(r.path, r.st) }

// run runs until the day's legs are all finished, or an error.
func (r *macdRun) run() error {
	if _, err := readJSONFile(r.path, &r.st); err != nil {
		return err
	}
	if r.st.Done {
		return nil
	}
	if r.st.Strike == 0 {
		if err := sleepCtx(r.ctx, time.Until(r.day.At(10, 1).Add(2*time.Second))); err != nil {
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
	// a restart in the middle of an order: read what Kite has
	for i := range r.st.Legs {
		l := &r.st.Legs[i]
		switch l.Phase {
		case mlBuying:
			if err := r.readBuy(l); err != nil {
				return err
			}
		case mlSelling:
			if err := r.readSell(l); err != nil {
				return err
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
	var lastMin time.Time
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
			for _, tk := range m.ticks {
				for i := range r.st.Legs {
					l := &r.st.Legs[i]
					if l.Phase == mlOpen && l.TradeToken == tk.Token && tk.LTP >= l.Target-1e-9 {
						if err := r.sell(l, tk.LTP); err != nil {
							return err
						}
					}
				}
			}
		case <-clock.C:
			now := time.Now().In(market.IST)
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
	return nil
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

// pickATM fixes the day's strike from the NIFTY 10:00 bar's open; false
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
	r.post(fmt.Sprintf(":compass: *%s* %s: NIFTY 10:00 open %.2f → ATM *%.0f*, expiry %s (next %s), lot %d. Watching %s and %s for the first 1m MACD(12,26,9) buy cross; ₹%.0f per trade, target +2%%, MIS on Zerodha.",
		macdName, r.day, st.Open, st.Strike, st.Expiry, st.Next, st.Lot, st.Legs[0].Symbol, st.Legs[1].Symbol, r.capital))
	return true, nil
}

func macdPick(ctx context.Context, kc *kite.Client, byKey map[string]kite.Instrument, d market.Date) (*macdLiveState, error) {
	cs, err := kc.Candles(ctx, niftyIndexToken, "minute", d.At(10, 0), d.At(10, 1), false)
	if err != nil {
		return nil, fmt.Errorf("NIFTY index candles: %w", err)
	}
	if len(cs) == 0 || !cs[0].Time.Equal(d.At(10, 0)) {
		if time.Now().After(d.At(10, 10)) {
			return nil, fmt.Errorf("Kite has no NIFTY 10:00 bar on %s", d)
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
		for _, tok := range []int64{l.Token, l.TradeToken} {
			if tok != 0 && !r.subbed[tok] {
				r.subbed[tok] = true
				add = append(add, tok)
			}
		}
	}
	return r.ticker.Subscribe(r.ctx, add)
}

// minute runs once just after each minute closes: crosses, then the end of day.
func (r *macdRun) minute(now time.Time) error {
	m := minuteOfDay(now)
	for i := range r.st.Legs {
		l := &r.st.Legs[i]
		switch {
		case l.Phase == mlWatch && m <= macdLiveLastEntry:
			if err := r.watch(l, now); err != nil {
				return err
			}
		case l.Phase == mlWatch:
			l.Phase, l.Note = mlNone, "no MACD buy cross by 15:15"
			r.post(fmt.Sprintf(":zzz: %s %s: no MACD buy cross from 10:00 to 15:15, no trade.", macdName, l.Symbol))
			if err := r.save(); err != nil {
				return err
			}
		case l.Phase == mlOpen && m >= macdLiveSweep:
			if err := r.squaredOff(l); err != nil {
				return err
			}
		case l.Phase == mlOpen:
			if err := r.stillHeld(l); err != nil {
				return err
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

// macdFirstCross is the first bar of d starting at or after 10:00 whose MACD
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
	from := d.At(10, 0)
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

// watch checks l's chart for its first cross and buys on a fresh one.
func (r *macdRun) watch(l *macdLiveLeg, now time.Time) error {
	cs, err := macdCandles(r.ctx, r.kc, l.Token, r.day, now)
	if err != nil {
		return fmt.Errorf("%s candles: %w", l.Symbol, err)
	}
	i, line, sig := macdFirstCross(cs, r.day)
	if i < 0 {
		return nil
	}
	l.Cross, l.CrossClose, l.MACD, l.Signal = cs[i].Time, cs[i].Close, line[i], sig[i]
	if age := now.Sub(cs[i].Time.Add(time.Minute)); age > macdLiveStale {
		l.Phase, l.Note = mlMissed, fmt.Sprintf("first cross %s bar seen %s late", hhmm(cs[i].Time), age.Round(time.Second))
		r.post(fmt.Sprintf(":hourglass: %s %s: the first MACD buy cross was the %s bar, seen only now (%s after it closed). Not chased; no trade on this contract today.",
			macdName, l.Symbol, hhmm(cs[i].Time), age.Round(time.Second)))
		return r.save()
	}
	return r.buy(l)
}

func hhmm(t time.Time) string { return t.In(market.IST).Format("15:04") }

// heldNFO is the net quantity of each NFO symbol Zerodha holds, every product.
func (r *macdRun) heldNFO() (map[string]int64, map[string]int64, error) {
	ps, err := r.kc.Positions(r.ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("kite positions: %w", err)
	}
	all, mis := map[string]int64{}, map[string]int64{}
	for _, p := range ps {
		if p.Exchange != macdExchange {
			continue
		}
		all[p.Symbol] += p.Qty
		if p.Product == macdProduct {
			mis[p.Symbol] += p.Qty
		}
	}
	return all, mis, nil
}

// macdLots is how many lots ₹capital (or the account, if less) buys at price.
func macdLots(capital, funds, price float64, lot int64) int64 {
	budget := math.Min(capital, funds*0.98)
	if price <= 0 || lot <= 0 || budget <= 0 {
		return 0
	}
	return int64(budget / (price * float64(lot)))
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

func (r *macdRun) buy(l *macdLiveLeg) error {
	held, _, err := r.heldNFO()
	if err != nil {
		return err
	}
	in, ok := r.byKey[macdKey(r.st.Expiry, r.st.Strike, l.Right)]
	if !ok {
		return fmt.Errorf("no %s in the chain", l.Symbol)
	}
	why := ""
	if held[in.Symbol] != 0 {
		why = fmt.Sprintf("Zerodha already holds %d of %s", held[in.Symbol], in.Symbol)
		nx, ok := r.byKey[macdKey(r.st.Next, r.st.Strike, l.Right)]
		if !ok {
			return r.skip(l, why+fmt.Sprintf("; Kite lists no %.0f %s for the next expiry %s", r.st.Strike, l.Right, r.st.Next))
		}
		if held[nx.Symbol] != 0 {
			return r.skip(l, why+fmt.Sprintf(" and %d of the next expiry's %s", held[nx.Symbol], nx.Symbol))
		}
		in, l.Rolled = nx, true
	}
	key := macdExchange + ":" + in.Symbol
	qs, err := r.kc.Quotes(r.ctx, []string{key})
	if err != nil {
		return fmt.Errorf("quote %s: %w", in.Symbol, err)
	}
	ltp := qs[key].Last
	funds, err := r.kc.EquityFunds(r.ctx)
	if err != nil {
		return fmt.Errorf("kite funds: %w", err)
	}
	lots := macdLots(r.capital, funds, ltp, in.LotSize)
	if lots < 1 {
		return r.skip(l, fmt.Sprintf("₹%.0f available buys no lot of %s at ₹%.2f (lot %d)", funds, in.Symbol, ltp, in.LotSize))
	}
	l.TradeSymbol, l.TradeToken, l.TradeExpiry = in.Symbol, in.Token, in.Expiry
	l.Qty = lots * in.LotSize
	l.BuyTag = fmt.Sprintf("macd%s%s", l.Right, strings.ReplaceAll(r.day.String(), "-", ""))
	l.Phase, l.Note = mlBuying, why
	if err := r.save(); err != nil { // before the order: a crash after it is read back by tag
		return err
	}
	for _, q := range macdSlices(l.Qty, in.LotSize) {
		if _, err := r.kc.PlaceOrder(r.ctx, kite.OrderRequest{Exchange: macdExchange, Symbol: in.Symbol, Side: "BUY", Type: "MARKET",
			Product: macdProduct, Qty: q, Tag: l.BuyTag}); err != nil {
			r.post(fmt.Sprintf(":x: %s %s: buy order failed: %v", macdName, in.Symbol, err))
			break // what filled is read below
		}
	}
	return r.readBuy(l)
}

func (r *macdRun) skip(l *macdLiveLeg, why string) error {
	l.Phase, l.Note = mlSkipped, why
	r.post(fmt.Sprintf(":double_vertical_bar: %s %s: MACD buy cross on the %s bar (close ₹%.2f) but no trade: %s.",
		macdName, l.Symbol, hhmm(l.Cross), l.CrossClose, why))
	return r.save()
}

// tagFills waits for tag's orders to finish and returns the filled quantity,
// the average price, the orders and the first rejection message.
func (r *macdRun) tagFills(sym, tag string) (int64, float64, []kite.Order, string, error) {
	deadline := time.Now().Add(macdFillWait)
	for {
		ords, err := r.kc.Orders(r.ctx)
		if err != nil {
			return 0, 0, nil, "", fmt.Errorf("kite orders: %w", err)
		}
		var mine []kite.Order
		pending := false
		for _, o := range ords {
			if o.Tag == tag && o.Symbol == sym {
				mine = append(mine, o)
				switch o.Status {
				case "COMPLETE", "REJECTED", "CANCELLED":
				default:
					pending = true
				}
			}
		}
		if !pending || time.Now().After(deadline) {
			var qty int64
			var val float64
			msg := ""
			for _, o := range mine {
				qty += o.Filled
				val += float64(o.Filled) * o.Average
				if o.Status == "REJECTED" && msg == "" {
					msg = o.StatusMessage
				}
			}
			avg := 0.0
			if qty > 0 {
				avg = val / float64(qty)
			}
			if pending {
				msg = strings.TrimSpace(msg + " (orders still open after 20s)")
			}
			return qty, avg, mine, msg, nil
		}
		if err := sleepCtx(r.ctx, 500*time.Millisecond); err != nil {
			return 0, 0, nil, "", err
		}
	}
}

func (r *macdRun) readBuy(l *macdLiveLeg) error {
	qty, avg, orders, msg, err := r.tagFills(l.TradeSymbol, l.BuyTag)
	if err != nil {
		return err
	}
	if qty == 0 {
		l.Phase = mlFailed
		if len(orders) == 0 {
			msg = "no buy order reached Zerodha"
		}
		l.Note = strings.TrimSpace(l.Note + "; buy: " + msg)
		r.post(fmt.Sprintf(":x: %s %s: MACD cross on the %s bar but nothing bought: %s", macdName, l.TradeSymbol, hhmm(l.Cross), msg))
		return r.save()
	}
	l.Qty, l.Buy, l.BuyAt = qty, avg, time.Now()
	l.Target = math.Ceil(avg*(1+macdTargetPct)/macdTickSize-1e-6) * macdTickSize
	l.Phase = mlOpen
	if err := r.save(); err != nil {
		return err
	}
	roll := ""
	if l.Rolled {
		roll = fmt.Sprintf("\n%s, so bought the next expiry (%s) instead.", l.Note, l.TradeExpiry)
	}
	part := ""
	if msg != "" {
		part = " · " + msg
	}
	r.post(fmt.Sprintf(":large_green_circle: *%s BUY %s* %d qty (%d lots) @ ₹%.2f = ₹%.0f · signal: MACD %.2f crossed above signal %.2f on the %s bar (close ₹%.2f) · target ₹%.2f (+2%%), watched live, sold at market%s%s",
		macdName, l.TradeSymbol, l.Qty, l.Qty/r.lot(l), l.Buy, l.Buy*float64(l.Qty), l.MACD, l.Signal, hhmm(l.Cross), l.CrossClose, l.Target, part, roll))
	if r.ticker != nil {
		return r.subscribe()
	}
	return nil
}

func (r *macdRun) lot(l *macdLiveLeg) int64 {
	if in, ok := r.byKey[macdKey(l.TradeExpiry, r.st.Strike, l.Right)]; ok && in.LotSize > 0 {
		return in.LotSize
	}
	return max(r.st.Lot, 1)
}

// sell squares off l at market once its LTP reaches the target.
func (r *macdRun) sell(l *macdLiveLeg, ltp float64) error {
	_, mis, err := r.heldNFO()
	if err != nil {
		return err
	}
	qty := min(l.Qty, mis[l.TradeSymbol])
	if qty <= 0 {
		return r.outside(l, mis[l.TradeSymbol])
	}
	l.SellTag = fmt.Sprintf("macdx%s%s", l.Right, strings.ReplaceAll(r.day.String(), "-", ""))
	l.Phase, l.SellQty = mlSelling, qty
	l.Note = strings.TrimSpace(l.Note + fmt.Sprintf(" target seen at LTP ₹%.2f", ltp))
	if err := r.save(); err != nil {
		return err
	}
	for _, q := range macdSlices(qty, r.lot(l)) {
		if _, err := r.kc.PlaceOrder(r.ctx, kite.OrderRequest{Exchange: macdExchange, Symbol: l.TradeSymbol, Side: "SELL", Type: "MARKET",
			Product: macdProduct, Qty: q, Tag: l.SellTag}); err != nil {
			r.post(fmt.Sprintf(":x: %s %s: target sell order failed: %v", macdName, l.TradeSymbol, err))
			break
		}
	}
	return r.readSell(l)
}

func (r *macdRun) readSell(l *macdLiveLeg) error {
	qty, avg, _, msg, err := r.tagFills(l.TradeSymbol, l.SellTag)
	if err != nil {
		return err
	}
	if qty == 0 {
		// back to watching: the next tick at the target tries again
		l.Phase, l.SellTag = mlOpen, ""
		r.post(fmt.Sprintf(":warning: %s %s: target sell not filled (%s); will try again on the next tick at ₹%.2f", macdName, l.TradeSymbol, msg, l.Target))
		return r.save()
	}
	if qty < l.Qty {
		r.post(fmt.Sprintf(":warning: %s %s: sold %d of %d; the rest is left to Zerodha's MIS square-off (%s)", macdName, l.TradeSymbol, qty, l.Qty, msg))
	}
	return r.closed(l, avg, qty, "target")
}

// stillHeld notices a position closed outside serene (by hand on Kite).
func (r *macdRun) stillHeld(l *macdLiveLeg) error {
	_, mis, err := r.heldNFO()
	if err != nil {
		return err
	}
	if mis[l.TradeSymbol] <= 0 {
		return r.outside(l, mis[l.TradeSymbol])
	}
	return nil
}

// outside closes l at the average of today's MIS sells not tagged by serene.
func (r *macdRun) outside(l *macdLiveLeg, held int64) error {
	avg, qty, err := r.otherSells(l)
	if err != nil {
		return err
	}
	if qty == 0 {
		l.Phase, l.Exit, l.Note = mlDone, "outside", strings.TrimSpace(l.Note+fmt.Sprintf(" Zerodha MIS holds %d, no sell found", held))
		r.post(fmt.Sprintf(":warning: %s %s: Zerodha MIS no longer holds it (%d) and no sell was found; stopped watching. Check Zerodha.", macdName, l.TradeSymbol, held))
		return r.save()
	}
	return r.closed(l, avg, qty, "outside")
}

// squaredOff closes l after Zerodha's MIS square-off.
func (r *macdRun) squaredOff(l *macdLiveLeg) error {
	_, mis, err := r.heldNFO()
	if err != nil {
		return err
	}
	if mis[l.TradeSymbol] > 0 {
		l.Phase, l.Note = mlFailed, strings.TrimSpace(l.Note+fmt.Sprintf(" still %d MIS at 15:25", mis[l.TradeSymbol]))
		r.post(fmt.Sprintf(":rotating_light: %s %s: Zerodha MIS still holds %d at 15:25, after the square-off time. Check Zerodha now.", macdName, l.TradeSymbol, mis[l.TradeSymbol]))
		return r.save()
	}
	avg, qty, err := r.otherSells(l)
	if err != nil {
		return err
	}
	if qty == 0 {
		return r.outside(l, 0)
	}
	return r.closed(l, avg, qty, "squareoff")
}

// otherSells is today's filled MIS sells of l's contract that aren't serene's target sell.
func (r *macdRun) otherSells(l *macdLiveLeg) (float64, int64, error) {
	ords, err := r.kc.Orders(r.ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("kite orders: %w", err)
	}
	var qty int64
	var val float64
	for _, o := range ords {
		if o.Symbol == l.TradeSymbol && o.Side == "SELL" && o.Product == macdProduct && o.Filled > 0 && (l.SellTag == "" || o.Tag != l.SellTag) {
			qty += o.Filled
			val += float64(o.Filled) * o.Average
		}
	}
	if qty == 0 {
		return 0, 0, nil
	}
	return val / float64(qty), min(qty, l.Qty), nil
}

// closed records l's exit, its charges from Kite's contract note, posts the
// result and appends it to the report.
func (r *macdRun) closed(l *macdLiveLeg, avg float64, qty int64, how string) error {
	l.Phase, l.Exit, l.Sell, l.SellAt, l.SellQty = mlDone, how, avg, time.Now(), qty
	if ords, err := r.kc.Orders(r.ctx); err == nil {
		var mine []kite.Order
		for _, o := range ords {
			if o.Symbol == l.TradeSymbol && o.Filled > 0 && (o.Tag == l.BuyTag || o.Side == "SELL") {
				mine = append(mine, o)
			}
		}
		if ch, err := r.kc.OrderCharges(r.ctx, mine); err == nil {
			for _, c := range ch {
				l.Charges += c
			}
		} else {
			fmt.Fprintln(os.Stderr, "macd charges:", err)
		}
	}
	if err := r.save(); err != nil {
		return err
	}
	gross := (l.Sell - l.Buy) * float64(qty)
	net := gross - l.Charges
	what := map[string]string{"target": "target hit, sold at market", "squareoff": "target not hit; Zerodha's MIS square-off",
		"outside": "closed outside serene"}[how]
	icon := ":dart:"
	if how != "target" {
		icon = ":checkered_flag:"
	}
	r.post(fmt.Sprintf("%s *%s SELL %s* %d qty @ ₹%.2f (%s) · bought ₹%.2f at %s, %+.2f%% · gross ₹%.0f, charges ₹%.0f, *net ₹%.0f*",
		icon, macdName, l.TradeSymbol, qty, l.Sell, what, l.Buy, l.BuyAt.In(market.IST).Format("15:04:05"), (l.Sell/l.Buy-1)*100, gross, l.Charges, net))
	f := func(v float64) string { return fmt.Sprintf("%.2f", v) }
	row := []string{r.day.String(), string(l.Right), l.Symbol, l.TradeSymbol, fmt.Sprint(l.Rolled), hhmm(l.Cross), fmt.Sprint(qty),
		f(l.Buy), l.BuyAt.In(market.IST).Format("15:04:05"), f(l.Target), f(l.Sell), l.SellAt.In(market.IST).Format("15:04:05"), how,
		f(gross), f(l.Charges), f(net)}
	if err := appendCSVRow(r.report, []string{"day", "right", "signal_symbol", "trade_symbol", "rolled", "cross_bar", "qty",
		"buy", "buy_at", "target", "sell", "sell_at", "exit", "gross", "charges", "net"}, row); err != nil {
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
		switch l.Phase {
		case mlDone:
			n := (l.Sell-l.Buy)*float64(l.SellQty) - l.Charges
			net += n
			parts = append(parts, fmt.Sprintf("%s ₹%.2f→₹%.2f (%s) net ₹%.0f", l.TradeSymbol, l.Buy, l.Sell, l.Exit, n))
		default:
			parts = append(parts, fmt.Sprintf("%s %s %s", l.Symbol, l.Phase, l.Note))
		}
	}
	r.post(fmt.Sprintf(":bar_chart: *%s %s done* · %s · day net ₹%.0f", macdName, r.day, strings.Join(parts, " · "), net))
}

// macdLiveCheck prints the day's ATM and MACD crosses so far, and (today)
// the live state, funds and holdings. It places nothing.
func macdLiveCheck(ctx context.Context, kc *kite.Client, d market.Date, liveDir string, today bool) error {
	ins, err := kc.Instruments(ctx, macdExchange)
	if err != nil {
		return err
	}
	r := &macdRun{ctx: ctx, kc: kc, day: d}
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
	if st == nil {
		fmt.Println("no NIFTY 10:00 bar yet for", d)
	} else {
		fmt.Printf("%s: NIFTY 10:00 open %.2f → ATM %.0f, expiry %s (next %s), lot %d\n", d, st.Open, st.Strike, st.Expiry, st.Next, st.Lot)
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
				fmt.Printf("  %s: no MACD buy cross from 10:00 (%d bars)\n", l.Symbol, len(cs))
				continue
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
	if !today {
		return nil
	}
	var ls macdLiveState
	if ok, err := readJSONFile(filepath.Join(liveDir, "macd-"+d.String()+".json"), &ls); err != nil {
		return err
	} else if ok {
		fmt.Printf("state: strike %.0f done %v\n", ls.Strike, ls.Done)
		for _, l := range ls.Legs {
			fmt.Printf("  %s %s %s qty %d buy %.2f target %.2f sell %.2f exit %s %s\n", l.Symbol, l.Phase, l.TradeSymbol, l.Qty, l.Buy, l.Target, l.Sell, l.Exit, l.Note)
		}
	} else {
		fmt.Println("state: none for", d)
	}
	funds, err := kc.EquityFunds(ctx)
	if err != nil {
		return err
	}
	held, mis, err := r.heldNFO()
	if err != nil {
		return err
	}
	fmt.Printf("funds ₹%.0f\n", funds)
	if st != nil {
		for _, l := range st.Legs {
			fmt.Printf("  Zerodha holds %s: %d (MIS %d)\n", l.Symbol, held[l.Symbol], mis[l.Symbol])
			if nx, ok := r.byKey[macdKey(st.Next, st.Strike, l.Right)]; ok {
				fmt.Printf("  Zerodha holds %s: %d (MIS %d)\n", nx.Symbol, held[nx.Symbol], mis[nx.Symbol])
			}
		}
	}
	return nil
}
