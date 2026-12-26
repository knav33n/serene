package paper

import (
	"math"
	"time"

	"serene/internal/market"
)

// Expiry-day momentum, paper traded (user, 2026-12-26). It came out of the
// user's own 2026 tradebook: on an expiry day, buy the first out-of-the-money
// option when its price is up more than 20% in 5 minutes, take only the day's
// first two signals an index, stop 10% down, and once 2.2% up trail 3% below
// the high. It was the best of 640 trailing versions backtested on 2022–2025
// 1-minute bars, +1.4% a trade when the order of a bar's high and low is taken
// against it and +4.5% when taken for it, so ticks and real quotes have to
// settle it. Frozen for the forward test from 2026-12-29.
type MomConfig struct {
	Trigger  float64     // % rise over Lookback minutes that is a signal
	Lookback int         // minutes
	MinPrice float64     // ₹, the least the option may cost
	LastBar  int         // minutes after 09:15 of the last bar that can signal
	MaxDay   int         // trades a day in each index
	Stop     float64     // % below the entry
	Arm      float64     // % above the entry at which the trail starts
	Trail    float64     // % below the highest price
	Exit     int         // minute of the day an open trade is closed
	Fill     int         // seconds a signal waits for an ask
	Stake    float64     // ₹ of premium a trade, in whole lots
	Capital  float64     // ₹, for drawdown in %
	Judge    int         // trades after which the test is judged
	Start    market.Date // first day of the forward test
}

// DefaultMom is the frozen forward test.
func DefaultMom() MomConfig {
	return MomConfig{Trigger: 20, Lookback: 5, MinPrice: 5, LastBar: 345, MaxDay: 2, Stop: 10, Arm: 2.2, Trail: 3,
		Exit: 15*60 + 20, Fill: 30, Stake: 100000, Capital: 1600000, Judge: 100,
		Start: market.Date{Year: 2026, Month: 12, Day: 29}}
}

// MomMinutes is the session's 1-minute bars, 09:15 to 15:29.
const MomMinutes = 375

// MomBars is a contract's closes by minute from 09:15 (0: no price in it) and
// the minutes it traded in.
type MomBars struct {
	Close  [MomMinutes]float64
	Traded [MomMinutes]bool
}

// At is the last close up to minute i, 0 if there is none yet.
func (b *MomBars) At(i int) float64 {
	for i = min(i, MomMinutes-1); i >= 0; i-- {
		if b.Close[i] > 0 {
			return b.Close[i]
		}
	}
	return 0
}

// MomSignal is a bar that calls for a trade.
type MomSignal struct {
	Minute int          `json:"minute"` // of the bar, from 09:15
	Right  market.Right `json:"right"`
	Strike float64      `json:"strike"`
	Move   float64      `json:"move"`  // % over the lookback
	Price  float64      `json:"price"` // the bar's close
	Spot   float64      `json:"spot"`  // the index's close
}

// MomStrike is the first strike out of the money: one step beyond the one
// nearest the index.
func MomStrike(spot, step float64, r market.Right) float64 {
	atm := math.RoundToEven(spot/step) * step
	if r == market.Put {
		return atm - step
	}
	return atm + step
}

// Signal reads bar i once it is complete. The call is looked at first, as in
// the backtest.
func (c MomConfig) Signal(i int, spot, step float64, bars func(strike float64, r market.Right) *MomBars) (MomSignal, bool) {
	if i < c.Lookback || i > c.LastBar || spot <= 0 {
		return MomSignal{}, false
	}
	for _, r := range []market.Right{market.Call, market.Put} {
		k := MomStrike(spot, step, r)
		b := bars(k, r)
		if b == nil || !b.Traded[i] {
			continue
		}
		now, was := b.At(i), b.At(i-c.Lookback)
		if now < c.MinPrice || was <= 0 {
			continue
		}
		if move := (now/was - 1) * 100; move > c.Trigger {
			return MomSignal{Minute: i, Right: r, Strike: k, Move: move, Price: now, Spot: spot}, true
		}
	}
	return MomSignal{}, false
}

// MomTrade is one option bought on paper: in at the ask, out at the bid.
type MomTrade struct {
	Signal    MomSignal `json:"signal"`
	N         int       `json:"n"` // of the day, from 1
	Symbol    string    `json:"symbol"`
	Token     int64     `json:"token"`
	Qty       int64     `json:"qty"`
	Lots      int64     `json:"lots"`
	EnteredAt time.Time `json:"entered_at"`
	Entry     float64   `json:"entry"`
	EntryBid  float64   `json:"entry_bid"`
	AskQty    int64     `json:"ask_qty"` // on offer at that ask
	High      float64   `json:"high"`    // highest trade since, or the entry
	Low       float64   `json:"low"`
	Last      float64   `json:"last"`
	Bid       float64   `json:"bid"`
	ExitAt    time.Time `json:"exit_at,omitzero"`
	Exit      float64   `json:"exit,omitempty"`
	Level     float64   `json:"level,omitempty"` // the stop or trail that was hit
	BidQty    int64     `json:"bid_qty,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	Lost      bool      `json:"lost,omitempty"` // the feed went before it could close: not counted
}

// Why a trade closed.
const (
	MomStopped = "Stop"
	MomTrailed = "Trail"
	MomTimed   = "15:20"
	MomNoBid   = "No bid by 15:30: last bid"
)

// Buy opens a signal's trade at the ask.
func (c MomConfig) Buy(s MomSignal, n int, symbol string, token, lot int64, at time.Time, bid, ask float64, askQty int64) *MomTrade {
	lots := max(int64(c.Stake/(ask*float64(lot))), 1)
	return &MomTrade{Signal: s, N: n, Symbol: symbol, Token: token, Lots: lots, Qty: lots * lot, EnteredAt: at,
		Entry: ask, EntryBid: bid, AskQty: askQty, High: ask, Low: ask, Last: ask, Bid: bid}
}

// Open reports whether the trade is still on.
func (t *MomTrade) Open() bool { return t.ExitAt.IsZero() && !t.Lost }

// StopAt is the price that closes the trade now, and why.
func (c MomConfig) StopAt(t *MomTrade) (float64, string) {
	level, why := t.Entry*(1-c.Stop/100), MomStopped
	if t.High >= t.Entry*(1+c.Arm/100) {
		if tr := t.High * (1 - c.Trail/100); tr > level {
			level, why = tr, MomTrailed
		}
	}
	return level, why
}

// Step takes a tick of the option: its last price and the bid it could be
// sold at. It reports whether the trade closed.
func (c MomConfig) Step(t *MomTrade, at time.Time, last, bid float64, bidQty int64) bool {
	if !t.Open() {
		return false
	}
	if bid > 0 {
		t.Bid = bid
	}
	sell := func(level float64, why string) bool {
		t.Level, t.Reason = level, why
		if bid <= 0 { // nobody to sell to: the next bid closes it
			return false
		}
		t.ExitAt, t.Exit, t.BidQty = at, bid, bidQty
		return true
	}
	if t.Reason != "" {
		return sell(t.Level, t.Reason)
	}
	if last > 0 {
		level, why := c.StopAt(t)
		t.Last, t.Low = last, math.Min(t.Low, last)
		if last <= level {
			return sell(level, why)
		}
		t.High = math.Max(t.High, last)
	}
	if ist := at.In(market.IST); ist.Hour()*60+ist.Minute() >= c.Exit {
		return sell(0, MomTimed)
	}
	return false
}

// Gross is the profit before charges in ₹, at the bid while it is open.
func (t *MomTrade) Gross() float64 {
	p := t.Exit
	if t.Open() {
		p = t.Bid
	}
	return (p - t.Entry) * float64(t.Qty)
}
