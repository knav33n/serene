package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"strings"
	"time"

	"serene/internal/cost"
	"serene/internal/kite"
	"serene/internal/market"
	"serene/internal/mcx"
)

// edgeLeg is one option leg of a posted trade.
type edgeLeg struct {
	Strike float64 `json:"strike"`
	Right  string  `json:"right"`
	Lots   int64   `json:"lots"`             // negative = sold
	Posted float64 `json:"posted,omitempty"` // price in the post
	// Expiry is for a leg that outlives the trade's own (a calendar).
	Expiry market.Date `json:"expiry,omitzero"`
	Symbol string      `json:"symbol,omitempty"`
	Token  int64       `json:"token,omitempty"`
	Entry  float64     `json:"entry,omitempty"` // after slippage
	// AtPosted: it had not traded by the entry, so it was filled from the post's price.
	AtPosted bool    `json:"at_posted,omitempty"`
	Last     float64 `json:"last,omitempty"`
	Exit     float64 `json:"exit,omitempty"` // after slippage
	Gross    float64 `json:"gross"`
}

// edgeTrade is a posted trade and what its paper version has done. The trades
// file has the fields down to Legs, written by hand; the state file has all.
type edgeTrade struct {
	ID     string `json:"id"`
	Source string `json:"source"`
	Why    string `json:"why"`

	Stock     string      `json:"stock"`
	Entry     string      `json:"entry"`                // 2026-12-16 10:11
	Expiry    market.Date `json:"expiry"`               // the nearest, when the whole trade is closed
	StopBelow float64     `json:"stop_below,omitempty"` // on the stock, any trade below it; 0: the post gives none
	// StopAbove is the same for a bearish trade: out once it trades there.
	StopAbove float64 `json:"stop_above,omitempty"`
	// OnFuture puts an NSE trade's stops on the stock's future instead.
	OnFuture bool `json:"stop_on_future,omitempty"`
	// ExitAt is when the poster said to get out (2026-12-17 09:42), if they did:
	// the trade closes at that minute's close, unless its stop came first.
	ExitAt string `json:"exit,omitempty"`
	// Theirs is what the poster did with the trade, for the sheet's own tab; the
	// paper trade doesn't use it.
	Theirs *edgePosted `json:"theirs,omitempty"`
	// Exchange is MCX for a commodity, whose stops are on its future, or
	// empty for an NSE stock.
	Exchange market.Exchange `json:"exchange,omitempty"`
	// The post's figures, for a trade over several expiries: what it can make
	// or lose by the first one depends on what the later legs are worth then.
	MaxLoss   float64   `json:"max_loss,omitempty"`
	MaxProfit float64   `json:"max_profit,omitempty"`
	Legs      []edgeLeg `json:"legs"`

	SpotToken int64   `json:"spot_token,omitempty"`
	LotSize   int64   `json:"lot_size,omitempty"`
	Spot      float64 `json:"spot,omitempty"`
	MarkedAt  string  `json:"marked_at,omitempty"`
	ClosedAt  string  `json:"closed_at,omitempty"`
	Reason    string  `json:"reason,omitempty"`
	Gross     float64 `json:"gross"`
	Charges   float64 `json:"charges"`
	Net       float64 `json:"net"` // open trades: as if closed now
	Worst     float64 `json:"worst"`
	Best      float64 `json:"best"`
}

// edgePosted is how a trade ended for its poster, as they posted it.
type edgePosted struct {
	Exit   string    `json:"exit,omitempty"`   // when they posted it
	Prices []float64 `json:"prices,omitempty"` // one a leg
	PnL    *float64  `json:"pnl,omitempty"`
	Why    string    `json:"why,omitempty"`
	Stop   string    `json:"stop,omitempty"` // their stop, when it's one the paper trade can't watch
}

const edgeTime = "2006-01-02 15:04"

// runEdge paper trades the WhatsApp "Traders edge" ideas (no orders). Each
// pass replays a trade from its entry on Kite's 1m bars, so missed passes
// lose nothing while the contracts are still listed.
func runEdge(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("paper edge", flag.ContinueOnError)
	file := fs.String("trades", "data/edge/trades.json", "the trades, written by hand (deploy/hearth/edge.sh puts them on hearth)")
	stateFile := fs.String("state", "data/live/edge.json", "their fills and results")
	slip := fs.Float64("slip", 0.10, "rupees against every fill")
	costsFile := fs.String("costs", "configs/costs.yaml", "charges schedule")
	mcxCosts := fs.String("mcx-costs", "configs/costs_mcxopt.yaml", "charges schedule for MCX options")
	sheet := fs.String("sheet", "1t4l5rvH4e7Dho-g9-6nQap55bCWUaBBmRRRqYtz26yY", "Google Sheet to keep up to date; empty for none")
	key := fs.String("sheet-key", "secrets/google-sheets.json", "the service account's key file, when .env has no GOOGLE_SHEETS_KEY")
	posted := fs.Bool("posted", false, "only write the posters' own entries and exits to the sheet's "+edgeTheirTab+" tab")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *posted {
		return runEdgePosted(ctx, *file, *key, *sheet)
	}
	costs, err := cost.Load(*costsFile)
	if err != nil {
		return err
	}
	costsMCX, err := cost.Load(*mcxCosts)
	if err != nil {
		return err
	}
	var trades, state []edgeTrade
	if ok, err := readJSONFile(*file, &trades); err != nil || !ok {
		return errors.Join(err, fmt.Errorf("no trades read from %s", *file))
	}
	if _, err := readJSONFile(*stateFile, &state); err != nil {
		return err
	}
	old, err := edgeMerge(trades, state)
	if err != nil {
		return err
	}
	var kc marketData
	var errs []error
	for i := range trades {
		t := &trades[i]
		if t.ClosedAt == "" {
			if kc == nil {
				if kc, err = dataClient(ctx); err != nil {
					return err
				}
			}
			c := costs
			if t.Exchange == market.MCX {
				c = costsMCX
			}
			if err := edgePass(ctx, kc, t, *slip, c); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", t.Stock, err))
				if o, ok := old[t.ID]; ok { // keep its last good pass
					*t = o
				}
				continue
			}
		}
		fmt.Println(edgeText(t))
	}
	errs = append(errs, writeJSONFile(*stateFile, trades))
	if *sheet != "" {
		errs = append(errs, edgeSheet(ctx, *key, *sheet, trades))
	}
	return errors.Join(errs...)
}

func (t *edgeTrade) stopOnFuture() bool { return t.OnFuture || t.Exchange == market.MCX }

func (t *edgeTrade) legExpiry(l edgeLeg) market.Date {
	if l.Expiry.IsZero() {
		return t.Expiry
	}
	return l.Expiry
}

// edgeMerge finishes trades from the saved state, by ID: a closed trade is
// final, and an open one, replayed from its entry each pass, needs only its
// contracts looked up once. It returns the state by ID.
func edgeMerge(trades, state []edgeTrade) (map[string]edgeTrade, error) {
	old, seen := map[string]edgeTrade{}, map[string]bool{}
	for _, s := range state {
		old[s.ID] = s
	}
	for i := range trades {
		t := &trades[i]
		if t.ID == "" || seen[t.ID] || len(t.Legs) == 0 || t.Expiry.IsZero() {
			return nil, fmt.Errorf("trade %d (%s) needs its own id, legs and an expiry", i+1, t.Stock)
		}
		seen[t.ID] = true
		if t.Exchange != "" && t.Exchange != market.MCX {
			return nil, fmt.Errorf("trade %s: exchange %q, want MCX or none", t.ID, t.Exchange)
		}
		for _, l := range t.Legs {
			if x := t.legExpiry(l); x.Before(t.Expiry) {
				return nil, fmt.Errorf("trade %s has a leg expiring %s, before the trade's %s", t.ID, x, t.Expiry)
			} else if x != t.Expiry && (t.MaxLoss == 0 || t.MaxProfit == 0) {
				return nil, fmt.Errorf("trade %s has several expiries, so it needs the post's max_loss and max_profit", t.ID)
			}
		}
		s, ok := old[t.ID]
		switch {
		case !ok:
		case s.ClosedAt != "":
			*t = s
		case s.Stock == t.Stock && s.Exchange == t.Exchange && s.OnFuture == t.OnFuture && s.Expiry == t.Expiry && len(s.Legs) == len(t.Legs):
			same := true
			for k, l := range t.Legs {
				same = same && l.Strike == s.Legs[k].Strike && l.Right == s.Legs[k].Right && t.legExpiry(l) == s.legExpiry(s.Legs[k])
			}
			if same {
				t.SpotToken, t.LotSize = s.SpotToken, s.LotSize
				for k := range t.Legs {
					t.Legs[k].Symbol, t.Legs[k].Token = s.Legs[k].Symbol, s.Legs[k].Token
				}
			}
		}
	}
	return old, nil
}

func edgePass(ctx context.Context, kc marketData, t *edgeTrade, slip float64, costs *cost.Schedule) error {
	entry, err := time.ParseInLocation(edgeTime, t.Entry, market.IST)
	if err != nil {
		return err
	}
	if t.SpotToken == 0 {
		if err := edgeContracts(ctx, kc, t); err != nil {
			return err
		}
	}
	now := time.Now()
	get := func(token int64) ([]kite.Candle, error) {
		cs, err := kc.Candles(ctx, token, "minute", market.DateOf(entry).At(9, 0), now, false)
		for len(cs) > 0 && cs[len(cs)-1].Time.Add(time.Minute).After(now) { // still forming
			cs = cs[:len(cs)-1]
		}
		return cs, err
	}
	spot, err := get(t.SpotToken)
	if err != nil {
		return err
	}
	legs := make([][]kite.Candle, len(t.Legs))
	for i, l := range t.Legs {
		if legs[i], err = get(l.Token); err != nil {
			return err
		}
	}
	return edgeReplay(t, entry, spot, legs, slip, costs)
}

func edgeContracts(ctx context.Context, kc marketData, t *edgeTrade) error {
	var spot int64
	exch := "NFO"
	if t.Exchange == market.MCX {
		exch = "MCX"
	}
	opts, err := kc.Instruments(ctx, exch)
	if err != nil {
		return err
	}
	if t.stopOnFuture() {
		var fut market.Date // the first future to last as long as the trade
		for _, i := range opts {
			if i.Name == t.Stock && i.Type == "FUT" && !i.Expiry.Before(t.Expiry) && (spot == 0 || i.Expiry.Before(fut)) {
				spot, fut = i.Token, i.Expiry
			}
		}
	} else {
		nse, err := kc.Instruments(ctx, "NSE")
		if err != nil {
			return err
		}
		sym := t.Stock
		if s, ok := edgeIndexSymbols[sym]; ok { // an index trades as an option name but quotes under its own symbol
			sym = s
		}
		for _, i := range nse {
			if i.Symbol == sym {
				spot = i.Token
			}
		}
	}
	for k := range t.Legs {
		l := &t.Legs[k]
		for _, i := range opts {
			if i.Name == t.Stock && i.Expiry == t.legExpiry(*l) && i.Strike == l.Strike && i.Type == l.Right {
				l.Symbol, l.Token, t.LotSize = i.Symbol, i.Token, i.LotSize
			}
		}
		if l.Token == 0 {
			return fmt.Errorf("kite lists no %s %g %s", t.legExpiry(*l), l.Strike, l.Right)
		}
	}
	if spot == 0 {
		return errors.New("kite doesn't list the stock or future")
	}
	if t.Exchange == market.MCX { // Kite gives MCX lot sizes as 1
		if t.LotSize = mcx.Specs[t.Stock].Multiplier; t.LotSize == 0 {
			return errors.New("no MCX lot size known")
		}
	}
	t.SpotToken = spot // last: marks the lookup complete
	return nil
}

// edgeReplay fills the legs at the close of the entry minute (a leg that has
// not traded yet that day is taken at the post's price until it does), then closes
// them in the first minute the stock (or future) hits the stop, if any, at
// that minute's close, at the exit the poster gave, or on expiry day at 15:00, 23:00 for MCX: both settle
// into the stock or future, so it never holds past that.
func edgeReplay(t *edgeTrade, entry time.Time, spot []kite.Candle, legs [][]kite.Candle, slip float64, costs *cost.Schedule) error {
	last, exch := t.Expiry.At(15, 0), market.NFO
	if t.Exchange == market.MCX {
		last, exch = t.Expiry.At(23, 0), market.MCX
	}
	var exit time.Time
	if t.ExitAt != "" {
		var err error
		if exit, err = time.ParseInLocation(edgeTime, t.ExitAt, market.IST); err != nil {
			return err
		}
		if !exit.After(entry) {
			return fmt.Errorf("exit %s is not after the entry", t.ExitAt)
		}
	}
	at := make([]int, len(legs)) // bars used so far
	price := func(i int, m time.Time) float64 {
		for at[i] < len(legs[i]) && !legs[i][at[i]].Time.After(m) {
			at[i]++
		}
		if at[i] == 0 {
			return t.Legs[i].Posted
		}
		return legs[i][at[i]-1].Close
	}
	// against moves a price the wrong way for an order of this sign
	against := func(px float64, lots int64) float64 {
		if lots > 0 {
			return px + slip
		}
		return math.Max(px-slip, 0.05)
	}
	charge := func(l edgeLeg, lots int64, px float64, when time.Time) (float64, error) {
		side := market.Buy
		if lots < 0 {
			side, lots = market.Sell, -lots
		}
		c, err := costs.Charges(market.Fill{Instrument: market.Option(exch, t.Stock, t.legExpiry(l), market.Rupees(l.Strike), market.Right(l.Right), t.LotSize),
			Side: side, Qty: lots * t.LotSize, Price: market.Rupees(px), Time: when, Kind: market.Traded})
		return c.Rupees(), err
	}
	var entryCharges float64
	entered := false
	for _, b := range spot {
		if b.Time.Before(entry) {
			continue
		}
		if !entered {
			for i := range t.Legs {
				l := &t.Legs[i]
				px := price(i, b.Time)
				if px <= 0 {
					return fmt.Errorf("no price for %s at entry", l.Symbol)
				}
				l.Entry, l.AtPosted = against(px, l.Lots), at[i] == 0
				c, err := charge(*l, l.Lots, l.Entry, b.Time)
				if err != nil {
					return err
				}
				entryCharges += c
			}
			entered, t.Worst, t.Best = true, math.Inf(1), math.Inf(-1)
		}
		gross, charges := 0.0, entryCharges
		exits := make([]float64, len(t.Legs))
		for i := range t.Legs {
			l := &t.Legs[i]
			l.Last = price(i, b.Time)
			exits[i] = against(l.Last, -l.Lots)
			l.Gross = (exits[i] - l.Entry) * float64(l.Lots*t.LotSize)
			gross += l.Gross
			c, err := charge(*l, -l.Lots, exits[i], b.Time)
			if err != nil {
				return err
			}
			charges += c
		}
		t.Spot, t.MarkedAt = b.Close, b.Time.In(market.IST).Format(edgeTime)
		t.Gross, t.Charges, t.Net = gross, charges, gross-charges
		t.Worst, t.Best = math.Min(t.Worst, t.Net), math.Max(t.Best, t.Net)
		switch {
		case b.Time.After(entry) && (b.Low < t.StopBelow || t.StopAbove > 0 && b.High >= t.StopAbove):
			t.Reason = "stop"
		case !exit.IsZero() && !b.Time.Before(exit):
			t.Reason = "posted exit"
		case !b.Time.Before(last):
			t.Reason = "expiry"
		default:
			continue
		}
		t.ClosedAt = t.MarkedAt
		for i := range t.Legs {
			t.Legs[i].Exit = exits[i]
		}
		return nil
	}
	if !entered {
		return errors.New("no bars at or after the entry yet")
	}
	return nil
}

func (t *edgeTrade) stopText() string {
	var s []string
	if t.StopBelow > 0 {
		s = append(s, fmt.Sprintf("below %g", t.StopBelow))
	}
	if t.StopAbove > 0 {
		s = append(s, fmt.Sprintf("at or above %g", t.StopAbove))
	}
	if len(s) == 0 {
		return "none"
	}
	if t.stopOnFuture() {
		return strings.Join(s, " or ") + " (future)"
	}
	return strings.Join(s, " or ")
}

func edgeText(t *edgeTrade) string {
	var b strings.Builder
	state := "OPEN, as if closed " + t.MarkedAt
	if t.ClosedAt != "" {
		state = "CLOSED " + t.ClosedAt + " (" + t.Reason + ")"
	}
	fmt.Fprintf(&b, "PAPER %s %s: %s\n  underlying %.2f, stop %s, net ₹%.0f (gross ₹%.0f, charges ₹%.0f), worst ₹%.0f, best ₹%.0f",
		t.Stock, t.Expiry, state, t.Spot, t.stopText(), t.Net, t.Gross, t.Charges, t.Worst, t.Best)
	for _, l := range t.Legs {
		fmt.Fprintf(&b, "\n  %+d %g %s in %.2f last %.2f", l.Lots, l.Strike, l.Right, l.Entry, l.Last)
		if l.AtPosted {
			b.WriteString(" (in at the posted price)")
		}
	}
	return b.String()
}

// edgeIndexSymbols maps an index's option name to its NSE quote symbol on Kite.
var edgeIndexSymbols = map[string]string{"NIFTY": "NIFTY 50", "BANKNIFTY": "NIFTY BANK", "FINNIFTY": "NIFTY FIN SERVICE", "MIDCPNIFTY": "NIFTY MID SELECT"}
