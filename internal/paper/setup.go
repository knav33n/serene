package paper

import (
	"math"
	"time"

	"serene/internal/depth"
	"serene/internal/market"
)

// The combined order-flow setup (user, 2026-12-23). Buy: OFI strongly
// positive, OBI positive and increasing, CVD rising, microprice above the mid
// and price holding above VWAP, then a breakout or a successful retest. Sell
// is the mirror; as the test only buys options, a sell setup on the CE buys
// the PE and the other way round. The numbers are mine, set before any run.
// Exits are OFI's. On the test's first 14 days the breakout entry was the only
// one to earn anything (Upstox +₹3,354, Fyers −₹802), so it alone is forward
// tested, from 2026-12-24 with these numbers unchanged.

// Breakout is the forward-tested setup's name in the reports.
const Breakout = "breakout"

// SetupConfig is the setup's rules.
type SetupConfig struct {
	Name           string
	Buy, Sell      bool // which setups to trade
	Breakout       bool // enter on a new extreme after the setup
	Retest         bool // enter when the broken price is retested and holds
	OBIRise        time.Duration
	VWAPHold       time.Duration
	Arm            time.Duration // how long a setup waits for its breakout
	Range          time.Duration // the breakout is of this long's high or low
	RetestIn       time.Duration
	Away, Near, Ko float64 // percent of the level: moved off it, back at it, failed
}

// DefaultSetup trades both sides on a breakout or a retest. With neither
// Breakout nor Retest the setup itself enters.
func DefaultSetup() SetupConfig {
	return SetupConfig{Name: "setup", Buy: true, Sell: true, Breakout: true, Retest: true,
		OBIRise: 30 * time.Second, VWAPHold: 30 * time.Second, Arm: 2 * time.Minute, Range: 5 * time.Minute,
		RetestIn: 5 * time.Minute, Away: 0.5, Near: 0.25, Ko: 1}
}

// Setup runs the setup on one feed's books. The embedded Imb keeps the legs,
// OFI's z, the exits and the trades.
type Setup struct {
	*Imb
	Rules SetupConfig
	Seen  int // times all five conditions came true
	st    map[string]*setupLeg
}

type point struct {
	t time.Time
	v float64
}

type setupLeg struct {
	mids, obis []point
	side       int // of VWAP: 1 above, −1 below
	sideSince  time.Time
	dirs       [2]setupDir // buy, sell
}

type setupDir struct {
	on         bool
	armedUntil time.Time
	level      float64 // the broken price, signed by the direction
	brokeAt    time.Time
	stage      int // of the retest: 0 none, 1 broke, 2 moved away, 3 came back
}

// BreakoutSetup is the forward-tested setup: both sides, on a breakout only.
func BreakoutSetup() SetupConfig {
	c := DefaultSetup()
	c.Name, c.Retest = Breakout, false
	return c
}

// NewSetup starts a day.
func NewSetup(rules SetupConfig, feed string) *Setup {
	cfg := DefaultImb(OFI)
	cfg.Strategy = rules.Name
	return &Setup{Imb: NewImb(cfg, feed), Rules: rules, st: map[string]*setupLeg{}}
}

// Update feeds a contract's new book at t.
func (s *Setup) Update(key string, b depth.Book, t time.Time) {
	l := s.legs[key]
	if l == nil || !b.Valid() {
		return
	}
	prev, had := l.book, l.has
	l.book, l.has = b, true
	z := s.signal(l, prev, had, b, t)
	s.exit(l, t, z, true)
	st := s.st[key]
	if st == nil {
		st = &setupLeg{}
		s.st[key] = st
	}
	for i := range st.dirs {
		if st.trigger(s, i, l, b, z, t) && (i == 0 && s.Rules.Buy || i == 1 && s.Rules.Sell) {
			target := l
			if i == 1 {
				target = s.other(key)
			}
			s.buy(target, z, t)
		}
	}
	st.mids = append(st.mids, point{t, b.Mid()})
	for t.Sub(st.mids[0].t) > s.Rules.Range {
		st.mids = st.mids[1:]
	}
}

func (s *Setup) other(key string) *imbLeg {
	for k, l := range s.legs {
		if k != key {
			return l
		}
	}
	return nil
}

func (s *Setup) buy(l *imbLeg, z float64, t time.Time) {
	if l == nil || l.open != nil || !l.has || !l.book.Valid() || l.book.Spread() > s.Cfg.MaxSpread || !s.entryOK(l, t) {
		return
	}
	l.open = &ImbTrade{Strategy: s.Cfg.Strategy, Feed: s.Feed, Leg: l.name, Right: l.right, Lot: l.lot, Entry: t,
		Buy: market.Paise(l.book.Asks[0].Price), Signal: z, Spread: market.Paise(l.book.Spread())}
	s.taken++
}

// trigger advances direction i (0 buy, 1 sell) and reports an entry. Prices
// and signals are multiplied by the direction, so both read as a buy.
func (st *setupLeg) trigger(s *Setup, i int, l *imbLeg, b depth.Book, z float64, t time.Time) bool {
	r, d, dir := s.Rules, &st.dirs[i], 1-2*i
	sg := float64(dir)
	mid := b.Mid()
	if i == 0 { // the state both directions read, once a book
		v := b.OBI(0)
		st.obis = append(st.obis, point{t, v})
		for len(st.obis) > 1 && t.Sub(st.obis[1].t) >= r.OBIRise {
			st.obis = st.obis[1:]
		}
		side := 0
		if f := l.trades; f != nil && f.VWAP > 0 && t.Sub(f.At) <= 10*time.Second {
			switch {
			case mid > f.VWAP:
				side = 1
			case mid < f.VWAP:
				side = -1
			}
		}
		if side != st.side {
			st.side, st.sideSince = side, t
		}
	}
	if st.side != dir {
		*d = setupDir{}
		return false
	}
	obi, old := st.obis[len(st.obis)-1].v, st.obis[0]
	all := !math.IsNaN(z) && sg*z >= s.Cfg.OFIEntryZ &&
		sg*obi > 0 && t.Sub(old.t) >= r.OBIRise && sg*(obi-old.v) > 0 &&
		sg*float64(l.trades.CVD(t, time.Minute)) > 0 &&
		sg*(b.Microprice()-mid) > 0 &&
		t.Sub(st.sideSince) >= r.VWAPHold
	if all {
		if !d.on {
			s.Seen++
		}
		d.armedUntil = t.Add(r.Arm)
	}
	d.on = all
	if !r.Breakout && !r.Retest {
		return all
	}
	p := sg * mid
	if !t.After(d.armedUntil) && len(st.mids) > 0 && t.Sub(st.mids[0].t) > r.Range-5*time.Second {
		hi := math.Inf(-1)
		for _, x := range st.mids {
			hi = max(hi, sg*x.v)
		}
		if p > hi {
			d.armedUntil = time.Time{}
			if d.stage == 0 { // a move that runs on keeps the level it broke
				d.level, d.brokeAt, d.stage = hi, t, 1
			}
			if r.Breakout {
				return true
			}
		}
	}
	if d.stage == 0 || !r.Retest {
		return false
	}
	off := 100 * (p - d.level) / math.Abs(d.level)
	switch {
	case t.Sub(d.brokeAt) > r.RetestIn || off < -r.Ko:
		d.stage = 0
	case d.stage == 1 && off >= r.Away:
		d.stage = 2
	case d.stage == 2 && off <= r.Near:
		d.stage = 3
	case d.stage == 3 && off >= r.Away:
		d.stage = 0
		return true
	}
	return false
}
