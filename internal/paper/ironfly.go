package paper

import (
	"fmt"
	"math"
	"strings"
	"time"

	"serene/internal/market"
)

// The "We trade" NIFTY iron fly, paper traded (user, 2026-12-11): sell the
// ATM CE and PE at 09:22 with hedges 400 points out, close at 15:00. Two
// books share the entry: Rules adjusts for the day's direction, Plain never
// does (the control). Rules are frozen for the forward test.
//
// Rules adjusts when the future has closed Confirm minutes in a row outside
// its 09:15–09:45 range, is on that side of its VWAP, and the chain's put-call
// OI ratio has moved that way over PCRLook minutes: up closes the call side,
// down the put side. Held the other way later, it closes what is left and
// sells the ATM spread of the new side.
type FlyConfig struct {
	Lots                              int64
	Wing, Step, Chain                 float64 // hedge distance, strike step, OI ratio's reach either side of ATM
	Entry, EntryBy, Exit, ForceLast   int     // minutes of the day
	RangeFrom, RangeTo, LastAdjust    int
	Confirm, PCRLook, MaxAdjust, Poke int
	Stop                              float64 // ₹ loss that closes Rules for the day
}

// DefaultFly is the frozen forward test.
func DefaultFly() FlyConfig {
	return FlyConfig{Lots: 10, Wing: 400, Step: 50, Chain: 1000,
		Entry: 9*60 + 22, EntryBy: 9*60 + 30, Exit: 15 * 60, ForceLast: 15*60 + 29,
		RangeFrom: 9*60 + 15, RangeTo: 9*60 + 45, LastAdjust: 14*60 + 30,
		Confirm: 10, PCRLook: 30, MaxAdjust: 2, Poke: 3, Stop: 24000}
}

// FlyKey names an option of the traded expiry: "26000CE".
func FlyKey(strike float64, right string) string { return fmt.Sprintf("%.0f%s", strike, right) }

// FlyQuote is one option's market.
type FlyQuote struct{ Bid, Ask, Last, OI float64 }

// FlyBar is one 1m bar of the future.
type FlyBar struct {
	Time                   time.Time
	Open, High, Low, Close float64
	Volume                 int64
}

// FlyTick is the market at one pass.
type FlyTick struct {
	Now    time.Time
	Spot   float64
	Quotes map[string]FlyQuote
	Bars   []FlyBar // the future since 09:15, oldest first; unclosed ones are ignored
}

// FlyCharge is the charges on one fill, in rupees.
type FlyCharge func(strike float64, right, side string, qty int64, price float64, t time.Time) (float64, error)

// FlyLeg is an open position, Qty below zero when short.
type FlyLeg struct {
	Strike float64 `json:"strike"`
	Right  string  `json:"right"`
	Qty    int64   `json:"qty"`
}

// FlyFill is one paper trade.
type FlyFill struct {
	FlyLeg
	Price float64   `json:"price"`
	Time  time.Time `json:"time"`
	Why   string    `json:"why"`
}

func (f FlyFill) String() string {
	side := "bought"
	if f.Qty < 0 {
		side = "sold"
	}
	return fmt.Sprintf("%s %.0f %s @ ₹%.2f", side, f.Strike, f.Right, f.Price)
}

// FlyBook is one paper account for the day.
type FlyBook struct {
	Legs    []FlyLeg  `json:"legs"`
	Fills   []FlyFill `json:"fills"`
	Cash    float64   `json:"cash"` // premium in less out, before charges
	Charges float64   `json:"charges"`
	Low     float64   `json:"low"` // worst mark after charges
	Closed  string    `json:"closed,omitempty"`
}

// Net is the result after charges, final once the book is closed.
func (b *FlyBook) Net() float64 { return b.Cash - b.Charges }

// Mark is the net result at mid prices, false when a leg has no price.
func (b *FlyBook) Mark(t FlyTick) (float64, bool) {
	v := b.Net()
	for _, l := range b.Legs {
		q := t.Quotes[FlyKey(l.Strike, l.Right)]
		p := q.Last
		if q.Bid > 0 && q.Ask > 0 {
			p = (q.Bid + q.Ask) / 2
		}
		if p <= 0 {
			return 0, false
		}
		v += float64(l.Qty) * p
	}
	return v, true
}

// trade fills every leg at the bid or ask, or none of them.
func (b *FlyBook) trade(legs []FlyLeg, t FlyTick, why string, useLast bool, charge FlyCharge) ([]FlyFill, error) {
	var fills []FlyFill
	var charges float64
	for _, l := range legs {
		q := t.Quotes[FlyKey(l.Strike, l.Right)]
		p, side := q.Ask, "BUY"
		if l.Qty < 0 {
			p, side = q.Bid, "SELL"
		}
		if p <= 0 && useLast {
			p = q.Last
		}
		if p <= 0 {
			return nil, fmt.Errorf("no price to %s %.0f %s", strings.ToLower(side), l.Strike, l.Right)
		}
		n := l.Qty
		if n < 0 {
			n = -n
		}
		c, err := charge(l.Strike, l.Right, side, n, p, t.Now)
		if err != nil {
			return nil, err
		}
		charges += c
		fills = append(fills, FlyFill{l, p, t.Now, why})
	}
	b.Charges += charges
	for _, f := range fills {
		b.Cash -= float64(f.Qty) * f.Price
		b.add(f.FlyLeg)
	}
	b.Fills = append(b.Fills, fills...)
	return fills, nil
}

func (b *FlyBook) add(l FlyLeg) {
	for i := range b.Legs {
		if b.Legs[i].Strike == l.Strike && b.Legs[i].Right == l.Right {
			if b.Legs[i].Qty += l.Qty; b.Legs[i].Qty == 0 {
				b.Legs = append(b.Legs[:i], b.Legs[i+1:]...)
			}
			return
		}
	}
	b.Legs = append(b.Legs, l)
}

// closing is the trades that close the book's legs of right ("" for all).
func (b *FlyBook) closing(right string) []FlyLeg {
	var out []FlyLeg
	for _, l := range b.Legs {
		if right == "" || l.Right == right {
			out = append(out, FlyLeg{l.Strike, l.Right, -l.Qty})
		}
	}
	return out
}

// FlyPCR is the chain's put-call OI ratio at a pass.
type FlyPCR struct {
	Time  time.Time `json:"time"`
	Ratio float64   `json:"ratio"`
}

// FlyAdjust is an adjustment Rules made. AtExtreme is hypothesis H5's test
// (the last bar set a new day high or low), recorded but not a rule.
type FlyAdjust struct {
	Time      time.Time `json:"time"`
	Side      int       `json:"side"`
	AtExtreme bool      `json:"at_extreme"`
}

// FlyState is a day, saved between passes.
type FlyState struct {
	Qty      int64       `json:"qty"` // units a leg
	ATM      float64     `json:"atm"` // centre of the OI ratio's strikes, fixed for the day
	Strike   float64     `json:"strike"`
	Entered  bool        `json:"entered"`
	Skipped  string      `json:"skipped,omitempty"`
	Waiting  string      `json:"waiting,omitempty"` // what the last unfilled trade lacked
	Rules    FlyBook     `json:"rules"`
	Plain    FlyBook     `json:"plain"`
	High     float64     `json:"high"` // the opening range, once known
	Low      float64     `json:"low"`
	NoRange  bool        `json:"no_range,omitempty"`
	Side     int         `json:"side"` // Rules' direction: 1 bullish, -1 bearish
	Adjusts  []FlyAdjust `json:"adjusts,omitempty"`
	PCRs     []FlyPCR    `json:"pcrs"`
	Run      int         `json:"run"` // minutes outside the range now, below zero under it
	HeldNote bool        `json:"held_note,omitempty"`
}

// Over reports that nothing more happens today.
func (s *FlyState) Over() bool {
	return s.Skipped != "" || (s.Entered && s.Rules.Closed != "" && s.Plain.Closed != "")
}

// FlyEvent is something to report. Kinds: entry, skip, range, poke, held,
// adjust, stop, wait, exit.
type FlyEvent struct{ Kind, Text string }

func flyList(fs []FlyFill) string {
	var out []string
	for _, f := range fs {
		out = append(out, f.String())
	}
	return strings.Join(out, ", ")
}

// FlyRupees formats a signed amount: +₹1,234.
func FlyRupees(v float64) string {
	sign := "+"
	if v = math.Round(v); v < 0 {
		sign, v = "−", -v
	}
	s := fmt.Sprintf("%.0f", v)
	// Indian grouping: the last three digits, then pairs
	if len(s) > 3 {
		head, tail := s[:len(s)-3], s[len(s)-3:]
		for len(head) > 2 {
			tail = head[len(head)-2:] + "," + tail
			head = head[:len(head)-2]
		}
		s = head + "," + tail
	}
	return sign + "₹" + s
}

func flySide(s int) string {
	if s > 0 {
		return "bullish"
	}
	return "bearish"
}

// flyView is what the future and the chain say at a pass.
type flyView struct {
	last, vwap, pcr, pcrWas float64
	run                     int
	pcrOK, extreme          bool
}

func (v flyView) agrees(side int) bool {
	d := float64(side)
	return (v.last-v.vwap)*d > 0 && v.pcrOK && (v.pcr-v.pcrWas)*d > 0
}

func (v flyView) String() string {
	p := "PCR 30 min ago unknown"
	if v.pcrOK {
		p = fmt.Sprintf("PCR %.3f → %.3f over 30 min", v.pcrWas, v.pcr)
	}
	return fmt.Sprintf("future %.1f, VWAP %.1f, %s", v.last, v.vwap, p)
}

// StepFly runs one pass.
func StepFly(c FlyConfig, s *FlyState, t FlyTick, charge FlyCharge) (evs []FlyEvent) {
	say := func(kind, f string, a ...any) { evs = append(evs, FlyEvent{kind, fmt.Sprintf(f, a...)}) }
	if s.Over() {
		return nil
	}
	m := minuteOf(t.Now)
	if s.ATM == 0 && t.Spot > 0 {
		s.ATM = c.atm(t.Spot)
	}
	s.samplePCR(c, t)

	if !s.Entered {
		if m < c.Entry {
			return nil
		}
		if m >= c.EntryBy {
			why := s.Waiting
			if why == "" {
				why = "no run between 09:22 and 09:30"
			}
			s.Skipped = why
			say("skip", "%s", why)
			return evs
		}
		if t.Spot <= 0 {
			s.Waiting = "no NIFTY price"
			return nil
		}
		k := c.atm(t.Spot)
		legs := append(c.spread(k, "CE", s.Qty), c.spread(k, "PE", s.Qty)...)
		fills, err := s.Rules.trade(legs, t, "entry", false, charge)
		if err == nil {
			_, err = s.Plain.trade(legs, t, "entry", false, charge)
		}
		if err != nil {
			s.Waiting = err.Error()
			return nil
		}
		s.Entered, s.Strike, s.Waiting = true, k, ""
		say("entry", "NIFTY %.2f: %s. Credit %s before charges", t.Spot, flyList(fills), FlyRupees(s.Rules.Cash))
		return evs
	}

	for _, b := range []*FlyBook{&s.Rules, &s.Plain} {
		if v, ok := b.Mark(t); ok && b.Closed == "" {
			b.Low = math.Min(b.Low, v)
		}
	}

	if m >= c.Exit {
		for _, x := range []struct {
			name string
			b    *FlyBook
		}{{"Rules", &s.Rules}, {"Plain fly", &s.Plain}} {
			if x.b.Closed != "" {
				continue
			}
			fills, err := x.b.trade(x.b.closing(""), t, "exit", m >= c.ForceLast, charge)
			if err != nil {
				s.wait(say, x.name+" exit", err)
				continue
			}
			x.b.Closed = "15:00"
			say("exit", "%s: %s", x.name, flyList(fills))
		}
		return evs
	}

	if v, ok := s.Rules.Mark(t); s.Rules.Closed == "" && ok && v <= -c.Stop {
		fills, err := s.Rules.trade(s.Rules.closing(""), t, "stop", false, charge)
		if err != nil {
			s.wait(say, "day stop", err)
			return evs
		}
		s.Rules.Closed = "stop"
		say("stop", "Rules closed for the day at %s: %s", FlyRupees(s.Rules.Net()), flyList(fills))
	}

	if m <= c.RangeTo || s.Rules.Closed != "" || s.NoRange {
		return evs
	}
	if s.High == 0 {
		n := 0
		hi, lo := 0.0, math.Inf(1)
		for _, b := range t.Bars {
			if bm := minuteOf(b.Time); bm >= c.RangeFrom && bm < c.RangeTo {
				n++
				hi, lo = math.Max(hi, b.High), math.Min(lo, b.Low)
			}
		}
		if n < (c.RangeTo-c.RangeFrom)*5/6 {
			if m >= c.RangeTo+30 {
				s.NoRange = true
				say("range", "only %d of the 09:15–09:45 bars arrived: no adjustments today", n)
			}
			return evs
		}
		s.High, s.Low = hi, lo
		say("range", "%.1f–%.1f on the future (%.0f points)", lo, hi, hi-lo)
	}
	if m > c.LastAdjust || len(s.Adjusts) >= c.MaxAdjust {
		return evs
	}
	v, ok := s.view(c, t)
	if !ok {
		return evs // the future's bars are stale: decide next pass
	}
	was := s.Run
	s.Run = v.run
	abs, sgn := was, 1
	if was < 0 {
		abs, sgn = -was, -1
	}
	if v.run*sgn <= 0 && was != 0 {
		if abs >= c.Poke && abs < c.Confirm && sgn != s.Side {
			say("poke", "future closed %d min %s the range, then came back (%.1f): no trade", abs, map[int]string{1: "above", -1: "below"}[sgn], v.last)
		}
		s.HeldNote = false
	}
	side := 1
	if v.run < 0 {
		side = -1
	}
	if v.run*side < c.Confirm || side == s.Side {
		return evs
	}
	if !v.agrees(side) {
		if !s.HeldNote {
			s.HeldNote = true
			say("held", "%d min outside the range looks %s, but VWAP or PCR doesn't agree yet: %s", v.run*side, flySide(side), v)
		}
		return evs
	}
	drop, keep := "CE", "PE"
	if side < 0 {
		drop, keep = "PE", "CE"
	}
	legs, what := s.Rules.closing(drop), "closed the "+drop+" side"
	if s.Side != 0 {
		k := c.atm(t.Spot)
		legs = append(s.Rules.closing(""), c.spread(k, keep, s.Qty)...)
		what = fmt.Sprintf("flipped to the %.0f %s spread", k, keep)
	}
	before := s.Rules.Net()
	fills, err := s.Rules.trade(legs, t, "adjust", false, charge)
	if err != nil {
		s.wait(say, "adjustment", err)
		return evs
	}
	s.Waiting = ""
	s.Side = side
	s.Adjusts = append(s.Adjusts, FlyAdjust{t.Now, side, v.extreme})
	at := "not at a day extreme"
	if v.extreme {
		at = "at a new day extreme"
	}
	mark := ""
	if x, ok := s.Rules.Mark(t); ok {
		mark = ", day so far " + FlyRupees(x)
	}
	say("adjust", "%s, %s: %d min outside %.1f–%.1f, %s (%s). %s. Cash %s after charges%s", flySide(side), what, v.run*side,
		s.Low, s.High, v, at, flyList(fills), FlyRupees(s.Rules.Net()-before), mark)
	return evs
}

// wait reports a trade that couldn't fill, once per reason.
func (s *FlyState) wait(say func(kind, f string, a ...any), what string, err error) {
	if w := what + ": " + err.Error(); w != s.Waiting {
		s.Waiting = w
		say("wait", "%s; trying again every minute", w)
	}
}

func (c FlyConfig) atm(spot float64) float64 { return math.Round(spot/c.Step) * c.Step }

// spread sells k and buys the hedge.
func (c FlyConfig) spread(k float64, right string, qty int64) []FlyLeg {
	w := c.Wing
	if right == "PE" {
		w = -w
	}
	return []FlyLeg{{k, right, -qty}, {k + w, right, qty}}
}

// samplePCR records the put-call OI ratio of the day's fixed strikes.
func (s *FlyState) samplePCR(c FlyConfig, t FlyTick) {
	if s.ATM == 0 {
		return
	}
	var ce, pe float64
	for k := s.ATM - c.Chain; k <= s.ATM+c.Chain; k += c.Step {
		ce += t.Quotes[FlyKey(k, "CE")].OI
		pe += t.Quotes[FlyKey(k, "PE")].OI
	}
	if ce > 0 && pe > 0 {
		s.PCRs = append(s.PCRs, FlyPCR{t.Now, pe / ce})
	}
}

func (s *FlyState) view(c FlyConfig, t FlyTick) (v flyView, ok bool) {
	var pv, vol float64
	var lastAt time.Time
	hi, lo := 0.0, math.Inf(1)
	for _, b := range t.Bars {
		if b.Time.Add(time.Minute).After(t.Now) || minuteOf(b.Time) < c.RangeFrom {
			continue
		}
		pv += (b.High + b.Low + b.Close) / 3 * float64(b.Volume)
		vol += float64(b.Volume)
		v.last, lastAt = b.Close, b.Time
		v.extreme = b.High > hi || b.Low < lo
		hi, lo = math.Max(hi, b.High), math.Min(lo, b.Low)
		if minuteOf(b.Time) < c.RangeTo {
			continue
		}
		switch {
		case b.Close > s.High:
			v.run = max(v.run, 0) + 1
		case b.Close < s.Low:
			v.run = min(v.run, 0) - 1
		default:
			v.run = 0
		}
	}
	if vol <= 0 || t.Now.Sub(lastAt) > 4*time.Minute || len(s.PCRs) == 0 {
		return v, false
	}
	v.vwap = pv / vol
	v.pcr = s.PCRs[len(s.PCRs)-1].Ratio
	// the sample 30 minutes back, a few seconds of timer jitter allowed
	then := t.Now.Add(-time.Duration(c.PCRLook)*time.Minute + 30*time.Second)
	for _, p := range s.PCRs {
		if p.Time.After(then) {
			break
		}
		v.pcrWas, v.pcrOK = p.Ratio, then.Sub(p.Time) < 10*time.Minute
	}
	return v, true
}

// FlyExpiry is the expiry traded on d: the nearest, or the next one on an
// expiry day. Expiries are sorted.
func FlyExpiry(d market.Date, expiries []market.Date) market.Date {
	for _, e := range expiries {
		if d.Before(e) {
			return e
		}
	}
	return market.Date{}
}
