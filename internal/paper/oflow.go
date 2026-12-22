package paper

import (
	"math"
	"sort"
	"time"

	"serene/internal/market"
)

// Order-flow bear spreads, paper traded (user, 2026-12-22): at 09:20 rank the
// F&O stocks by the order-flow terminal's "Strongest Flow" (internal/oflow),
// take the two top bearish ones, and buy a put spread on each: the put
// nearest the price, less the next listed strike below it, nearest expiry
// after today, one lot. Hold to 15:15; no stop, no target. Frozen for the
// forward test from 2026-12-23.
type OFlowConfig struct {
	Rank       int         // minute of the day the stocks are ranked (its bar is not in yet)
	EnterBy    int         // last minute a spread can be entered
	Exit       int         // minute the spreads are closed
	ExitBy     int         // last minute to wait for a bid and ask before using the last price
	Picks      int         // stocks a day
	Lots       int64       // a spread
	EventPct   float64     // a stock down this much or more is skipped (the terminal's EVENT RISK)
	Capital    float64     // ₹, for drawdown in %
	RankWithin int         // minutes after Rank that ranking is still tried
	Start      market.Date // first day of the forward test
}

// DefaultOFlow is the frozen forward test.
func DefaultOFlow() OFlowConfig {
	return OFlowConfig{Rank: 9*60 + 20, EnterBy: 9*60 + 30, Exit: 15*60 + 15, ExitBy: 15*60 + 25, Picks: 2, Lots: 1,
		EventPct: -10, Capital: 100000, RankWithin: 10,
		Start: market.Date{Year: 2026, Month: 12, Day: 23}}
}

// OFlowExpiry is the first expiry after today: on an expiry day, the next.
func OFlowExpiry(expiries []market.Date, today market.Date) (market.Date, bool) {
	var best market.Date
	for _, e := range expiries {
		if today.Before(e) && (best.IsZero() || e.Before(best)) {
			best = e
		}
	}
	return best, !best.IsZero()
}

// OFlowStrikes picks the put bought, the listed strike nearest the price (the
// higher of two as near), and the put sold, the next listed strike below it.
func OFlowStrikes(strikes []float64, price float64) (long, short float64, ok bool) {
	s := append([]float64(nil), strikes...)
	sort.Float64s(s)
	at := -1
	for i, k := range s {
		if at < 0 || math.Abs(k-price) <= math.Abs(s[at]-price) {
			at = i
		}
	}
	for at > 0 && s[at-1] == s[at] {
		at--
	}
	if at < 1 {
		return 0, 0, false
	}
	return s[at], s[at-1], true
}

// A spread's states.
const (
	OFlowWaiting = "waiting"
	OFlowOpen    = "open"
	OFlowClosed  = "closed"
	OFlowMissed  = "not entered"
)

// OFlowLeg is one put. Entry and Exit are the prices paid or received: the
// ask to buy, the bid to sell. Model is the last price at entry, for how much
// the spread cost against it.
type OFlowLeg struct {
	Symbol     string  `json:"symbol"`
	Token      int64   `json:"token"`
	Strike     float64 `json:"strike"`
	Entry      float64 `json:"entry,omitempty"`
	EntryModel float64 `json:"entry_model,omitempty"`
	Exit       float64 `json:"exit,omitempty"`
	ExitModel  float64 `json:"exit_model,omitempty"`
}

// OFlowSpread is one stock's put spread and what the flow said at 09:20.
type OFlowSpread struct {
	Stock    string      `json:"stock"`
	Rank     int         `json:"rank"`
	ChgPct   float64     `json:"chg_pct"`
	Agree    int         `json:"agree"` // bearish checks
	Checks   int         `json:"checks"`
	Strength float64     `json:"strength"`
	FlowCr   float64     `json:"flow_cr"` // rupee CVD, crore
	Spot     float64     `json:"spot"`    // stock price when ranked
	Expiry   market.Date `json:"expiry"`
	Lot      int64       `json:"lot"`
	Lots     int64       `json:"lots"`
	Long     OFlowLeg    `json:"long"`
	Short    OFlowLeg    `json:"short"`

	State     string    `json:"state"`
	EnteredAt time.Time `json:"entered_at,omitzero"`
	ExitAt    time.Time `json:"exit_at,omitzero"`
	Reason    string    `json:"reason,omitempty"`
	Mark      float64   `json:"mark"`  // ₹ before charges, as if closed now
	Worst     float64   `json:"worst"` // lowest Mark while open
	Best      float64   `json:"best"`
}

// Qty is the units of each put.
func (s *OFlowSpread) Qty() int64 { return s.Lot * s.Lots }

// Debit is ₹ paid for the spread, the most it can lose before charges.
func (s *OFlowSpread) Debit() float64 {
	return (s.Long.Entry - s.Short.Entry) * float64(s.Qty())
}

// Gross is ₹ before charges at these prices of the long and short put.
func (s *OFlowSpread) Gross(long, short float64) float64 {
	return ((long - s.Long.Entry) + (s.Short.Entry - short)) * float64(s.Qty())
}

// Working reports whether the spread still needs passes.
func (s *OFlowSpread) Working() bool { return s.State == OFlowWaiting || s.State == OFlowOpen }

// OFlowQuote is a put's live prices; 0 is none.
type OFlowQuote struct{ Bid, Ask, Last float64 }

// StepOFlow moves a spread on at minute m of the day, with its puts' live
// quotes at time at; it reports whether the spread entered or closed.
func StepOFlow(c OFlowConfig, s *OFlowSpread, m int, at time.Time, long, short OFlowQuote) bool {
	switch s.State {
	case OFlowWaiting:
		if long.Ask > 0 && short.Bid > 0 && long.Ask > short.Bid {
			s.Long.Entry, s.Short.Entry = long.Ask, short.Bid
			s.Long.EntryModel, s.Short.EntryModel = long.Last, short.Last
			s.State, s.EnteredAt = OFlowOpen, at
			s.mark(long, short)
			return true
		}
		if m >= c.EnterBy {
			s.State, s.Reason = OFlowMissed, "No bid and ask on both puts by 09:30"
			return true
		}
	case OFlowOpen:
		s.mark(long, short)
		if m < c.Exit {
			return false
		}
		lp, sp := long.Bid, short.Ask
		s.Reason = "15:15"
		if lp <= 0 || sp <= 0 {
			if m < c.ExitBy {
				return false
			}
			lp, sp = orLast(lp, long.Last), orLast(sp, short.Last)
			s.Reason = "15:15, at the last price: no bid or ask by 15:25"
		}
		s.Long.Exit, s.Short.Exit = lp, sp
		s.Long.ExitModel, s.Short.ExitModel = long.Last, short.Last
		s.State, s.ExitAt = OFlowClosed, at
		s.Mark = s.Gross(lp, sp)
		s.Worst, s.Best = math.Min(s.Worst, s.Mark), math.Max(s.Best, s.Mark)
		return true
	}
	return false
}

func orLast(p, last float64) float64 {
	if p > 0 {
		return p
	}
	return last
}

// mark values the spread at what closing it now would get: the long put's
// bid and the short put's ask, else their last prices.
func (s *OFlowSpread) mark(long, short OFlowQuote) {
	lp, sp := orLast(long.Bid, long.Last), orLast(short.Ask, short.Last)
	if lp <= 0 || sp <= 0 {
		return
	}
	s.Mark = s.Gross(lp, sp)
	s.Worst, s.Best = math.Min(s.Worst, s.Mark), math.Max(s.Best, s.Mark)
}
