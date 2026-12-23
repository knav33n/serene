package paper

import (
	"math"
	"time"

	"serene/internal/depth"
	"serene/internal/market"
)

// The order-book imbalance forward test (user, 2026-12-02: "forward test
// Order Book Imbalance and Order Flow Imbalance for the next 30 days", on
// Fyers' 50-level depth and, to compare, Upstox's). Paper only, 1 lot, long
// the NIFTY ATM CE or PE whose own book signals. Rules are mine (the user
// asked for defaults):
//
//   - OBI: (Σbid − Σask)/(Σbid + Σask) over every level the feed has ≥ +0.30
//     without a break for 30 s, spread ≤ ₹0.10 → buy at the best ask.
//     Early exit when it stays ≤ −0.30 for 10 s.
//   - OFI: multi-level order flow imbalance over the top 10 levels, summed
//     over 60 s, z-scored against the 60-s sums of the last 30 min (1 per
//     second; at least 5 min of them) ≥ +2 with spread ≤ ₹0.10 → buy at the
//     ask. Early exit when z ≤ −2.
//   - Both: entries 09:20–15:00, sell at the best bid on +5% or −3% of the
//     entry on the bid, after 10 min, or at 15:15. At most 6 trades a day,
//     one open per contract, 2 min before re-entering a contract.
//
// Entries can also be made to need the contract's own trades to agree (CVD,
// VWAP, Micro below); that did no better on the first 14 days, so only
// `paper depth --compare filters` does it. The combined setup that did is
// setup.go.

// Imbalance strategies.
const (
	OBI = "obi"
	OFI = "ofi"
)

// Strategies is the forward-tested strategies, in report order.
func Strategies() []string { return []string{OBI, OFI, Breakout} }

// ImbConfig is an imbalance strategy's rules.
type ImbConfig struct {
	Strategy              string // its name in the reports
	Signal                string // OBI or OFI
	EntryFrom, EntryUntil int    // minutes of the IST day
	ForceExit             int
	MaxTrades             int
	Cooldown              time.Duration
	TargetPct, StopPct    float64
	MaxHold               time.Duration
	MaxSpread             int64 // paise

	OBILevels     int // 0: every level
	OBIEntry      float64
	OBIHold       time.Duration
	OBIExit       float64
	OBIExitHold   time.Duration
	OFILevels     int
	OFIWindow     time.Duration
	OFIZWindow    time.Duration
	OFIMinSamples int
	OFIEntryZ     float64
	OFIExitZ      float64

	// Entry filters on the contract's trades and top of book.
	CVD, VWAP, Micro bool
	CVDWindow        time.Duration
	MaxFlowAge       time.Duration // CVD and VWAP older than this allow no entry
}

// DefaultImb is strategy's default rules.
func DefaultImb(strategy string) ImbConfig {
	return ImbConfig{Strategy: strategy, Signal: strategy,
		CVDWindow: time.Minute, MaxFlowAge: 10 * time.Second, EntryFrom: 9*60 + 20, EntryUntil: 15 * 60, ForceExit: 15*60 + 15,
		MaxTrades: 6, Cooldown: 2 * time.Minute, TargetPct: 5, StopPct: 3, MaxHold: 10 * time.Minute, MaxSpread: 10,
		OBIEntry: 0.30, OBIHold: 30 * time.Second, OBIExit: 0.30, OBIExitHold: 10 * time.Second,
		OFILevels: 10, OFIWindow: 60 * time.Second, OFIZWindow: 30 * time.Minute, OFIMinSamples: 300,
		OFIEntryZ: 2, OFIExitZ: 2}
}

// ImbTrade is one paper trade, open while Exit is zero.
type ImbTrade struct {
	Strategy string       `json:"strategy"`
	Feed     string       `json:"feed"`
	Leg      string       `json:"leg"` // the contract's label, e.g. NIFTY 25800 CE 2026-12-08
	Right    market.Right `json:"right"`
	Lot      int64        `json:"lot"`
	Entry    time.Time    `json:"entry"`
	Buy      market.Paise `json:"buy"`    // the best ask at entry
	Signal   float64      `json:"signal"` // OBI or z at entry
	Spread   market.Paise `json:"spread"`
	Exit     time.Time    `json:"exit,omitzero"`
	Sell     market.Paise `json:"sell,omitempty"` // the best bid at exit
	Why      string       `json:"why,omitempty"`  // target, stop, time, flip, eod
}

// Gross is the trade's P&L before charges, for a lot.
func (t ImbTrade) Gross() market.Paise { return (t.Sell - t.Buy) * market.Paise(t.Lot) }

// imbLeg is one contract's signal state and open trade.
type imbLeg struct {
	name     string
	right    market.Right
	lot      int64
	book     depth.Book
	has      bool
	above    time.Time // OBI ≥ entry since
	below    time.Time // OBI ≤ −exit since
	flow     []flowPoint
	flowSum  int64
	sums     []flowPoint // 60-s sums, one a second
	lastSum  time.Time
	z        float64
	zok      bool
	open     *ImbTrade
	lastExit time.Time
	trades   *depth.Flow
}

type flowPoint struct {
	t time.Time
	v int64
}

// Imb runs one strategy on one feed's books of a day's contracts.
type Imb struct {
	Cfg    ImbConfig
	Feed   string
	legs   map[string]*imbLeg
	Trades []ImbTrade // closed, in exit order
	taken  int
}

// NewImb starts a day.
func NewImb(cfg ImbConfig, feed string) *Imb {
	return &Imb{Cfg: cfg, Feed: feed, legs: map[string]*imbLeg{}}
}

// AddLeg follows a contract: key is the feed's symbol, name its label.
func (s *Imb) AddLeg(key, name string, right market.Right, lot int64) {
	s.legs[key] = &imbLeg{name: name, right: right, lot: lot}
}

// SetFlow gives a contract the traded flow the CVD and VWAP filters read. The
// caller keeps it up to date; both feeds' books may share one.
func (s *Imb) SetFlow(key string, f *depth.Flow) {
	if l := s.legs[key]; l != nil {
		l.trades = f
	}
}

// Open is the open trades.
func (s *Imb) Open() []ImbTrade {
	var out []ImbTrade
	for _, l := range s.legs {
		if l.open != nil {
			out = append(out, *l.open)
		}
	}
	return out
}

func minuteOf(t time.Time) int {
	t = t.In(market.IST)
	return t.Hour()*60 + t.Minute()
}

// Update feeds a contract's new book at t and returns the trades it closed
// and the one it opened, if any.
func (s *Imb) Update(key string, b depth.Book, t time.Time) (closed []ImbTrade, opened *ImbTrade) {
	l := s.legs[key]
	if l == nil || !b.Valid() {
		return nil, nil
	}
	prev, had := l.book, l.has
	l.book, l.has = b, true
	sig := s.signal(l, prev, had, b, t)
	if c, ok := s.exit(l, t, sig, true); ok {
		closed = append(closed, c)
	}
	if l.open == nil && s.entryOK(l, t) && s.entry(l, b, sig, t) {
		l.open = &ImbTrade{Strategy: s.Cfg.Strategy, Feed: s.Feed, Leg: l.name, Right: l.right, Lot: l.lot, Entry: t,
			Buy: market.Paise(b.Asks[0].Price), Signal: sig, Spread: market.Paise(b.Spread())}
		s.taken++
		o := *l.open
		opened = &o
	}
	return closed, opened
}

// Tick runs the time exits at t on every open trade, at its last book.
func (s *Imb) Tick(t time.Time) []ImbTrade {
	var out []ImbTrade
	for _, l := range s.legs {
		if c, ok := s.exit(l, t, math.NaN(), false); ok {
			out = append(out, c)
		}
	}
	return out
}

// signal updates l's state with b and returns the strategy's value: OBI, or
// OFI's z (NaN until it has enough history).
func (s *Imb) signal(l *imbLeg, prev depth.Book, had bool, b depth.Book, t time.Time) float64 {
	c := s.Cfg
	if c.Signal == OBI {
		v := b.OBI(c.OBILevels)
		if v >= c.OBIEntry {
			if l.above.IsZero() {
				l.above = t
			}
		} else {
			l.above = time.Time{}
		}
		if v <= -c.OBIExit {
			if l.below.IsZero() {
				l.below = t
			}
		} else {
			l.below = time.Time{}
		}
		return v
	}
	if had {
		e := depth.OFI(prev, b, c.OFILevels)
		l.flow = append(l.flow, flowPoint{t, e})
		l.flowSum += e
	}
	for len(l.flow) > 0 && t.Sub(l.flow[0].t) > c.OFIWindow {
		l.flowSum -= l.flow[0].v
		l.flow = l.flow[1:]
	}
	l.zok = false
	if n := len(l.sums); n >= c.OFIMinSamples {
		var sum, sq float64
		for _, p := range l.sums {
			sum += float64(p.v)
		}
		mean := sum / float64(n)
		for _, p := range l.sums {
			sq += (float64(p.v) - mean) * (float64(p.v) - mean)
		}
		if sd := math.Sqrt(sq / float64(n)); sd > 0 {
			l.z, l.zok = (float64(l.flowSum)-mean)/sd, true
		}
	}
	if t.Sub(l.lastSum) >= time.Second {
		l.sums = append(l.sums, flowPoint{t, l.flowSum})
		l.lastSum = t
		for len(l.sums) > 0 && t.Sub(l.sums[0].t) > c.OFIZWindow {
			l.sums = l.sums[1:]
		}
	}
	if !l.zok {
		return math.NaN()
	}
	return l.z
}

func (s *Imb) entryOK(l *imbLeg, t time.Time) bool {
	m := minuteOf(t)
	return m >= s.Cfg.EntryFrom && m < s.Cfg.EntryUntil && s.taken < s.Cfg.MaxTrades &&
		(l.lastExit.IsZero() || t.Sub(l.lastExit) >= s.Cfg.Cooldown)
}

func (s *Imb) entry(l *imbLeg, b depth.Book, sig float64, t time.Time) bool {
	if b.Spread() > s.Cfg.MaxSpread || math.IsNaN(sig) {
		return false
	}
	if s.Cfg.Signal == OBI {
		if l.above.IsZero() || t.Sub(l.above) < s.Cfg.OBIHold {
			return false
		}
	} else if sig < s.Cfg.OFIEntryZ {
		return false
	}
	return s.confirmed(l, b, t)
}

// confirmed reports whether every entry filter in use agrees with a buy.
func (s *Imb) confirmed(l *imbLeg, b depth.Book, t time.Time) bool {
	c := s.Cfg
	if c.Micro && b.Microprice() <= b.Mid() {
		return false
	}
	if !c.CVD && !c.VWAP {
		return true
	}
	f := l.trades
	if f == nil || f.At.IsZero() || t.Sub(f.At) > c.MaxFlowAge {
		return false
	}
	if c.VWAP && (f.VWAP <= 0 || b.Mid() <= f.VWAP) {
		return false
	}
	return !c.CVD || f.CVD(t, c.CVDWindow) > 0
}

// exit closes l's open trade at its book's best bid if a rule says so.
// fresh is false on a Tick: no new book, so only the time rules run. sig is
// NaN while OFI's z has too little history, which skips the flip rule.
func (s *Imb) exit(l *imbLeg, t time.Time, sig float64, fresh bool) (ImbTrade, bool) {
	o := l.open
	if o == nil || !l.has || len(l.book.Bids) == 0 {
		return ImbTrade{}, false
	}
	c := s.Cfg
	bid := market.Paise(l.book.Bids[0].Price)
	why := ""
	switch {
	case fresh && float64(bid) >= float64(o.Buy)*(1+c.TargetPct/100):
		why = "target"
	case fresh && float64(bid) <= float64(o.Buy)*(1-c.StopPct/100):
		why = "stop"
	case minuteOf(t) >= c.ForceExit:
		why = "eod"
	case t.Sub(o.Entry) >= c.MaxHold:
		why = "time"
	case fresh && c.Signal == OBI && !l.below.IsZero() && t.Sub(l.below) >= c.OBIExitHold:
		why = "flip"
	case fresh && c.Signal == OFI && !math.IsNaN(sig) && sig <= -c.OFIExitZ:
		why = "flip"
	}
	if why == "" {
		return ImbTrade{}, false
	}
	o.Exit, o.Sell, o.Why = t, bid, why
	out := *o
	l.open, l.lastExit = nil, t
	s.Trades = append(s.Trades, out)
	return out, true
}
