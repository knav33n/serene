package paper

import (
	"math"
	"time"

	"serene/internal/market"
)

// NIFTY leg selling, paper traded (user, 2026-12-20): pick the call and the
// put nearest ₹100 at 09:30, sell each one only after it has fallen 3%, stop
// each 30% above its own sale price, and close at 09:25 the next trading day.
// Always the first expiry after today, so an expiry day sells the next one.
// The rules are backtest101's (2022–2025) and frozen for the forward test.
type LegSellConfig struct {
	Step, Target, Low, High float64 // strikes that are multiples of Step; ₹Low–₹High first, then nearest Target
	Wait, Stop              float64 // fall before selling, rise that stops it
	Ref, PickBy             int     // minutes of the day: the reference bar, and the latest pick
	LastSignal, LastSale    int     // the last bar that can sell, and the minute it must be sold by
	Exit                    int     // next trading day
	Open, Close             int     // options trade
	Capital, Risk           float64 // ₹, and the share of it risked a day
	RiskPoints              float64 // premium points a unit that risk allows for
}

// DefaultLegSell is the frozen forward test.
func DefaultLegSell() LegSellConfig {
	return LegSellConfig{Step: 100, Target: 100, Low: 90, High: 130, Wait: 0.03, Stop: 0.30,
		Ref: 9*60 + 30, PickBy: 10 * 60, LastSignal: 15*60 + 27, LastSale: 15*60 + 30, Exit: 9*60 + 25,
		Open: 9*60 + 15, Close: 15*60 + 40, Capital: 1000000, Risk: 0.02, RiskPoints: 200}
}

// Lots is how many lots the risk allows.
func (c LegSellConfig) Lots(lotSize int64) int64 {
	return int64(c.Capital * c.Risk / (c.RiskPoints * float64(lotSize)))
}

// Better reports whether a strike at price a is picked over one at price b.
func (c LegSellConfig) Better(strikeA, a, strikeB, b float64) bool {
	in := func(p float64) bool { return p >= c.Low && p <= c.High }
	if in(a) != in(b) {
		return in(a)
	}
	if da, db := math.Abs(a-c.Target), math.Abs(b-c.Target); da != db {
		return da < db
	}
	return strikeA < strikeB
}

// A leg's states.
const (
	LegSellWaiting = "waiting"
	LegSellOpen    = "open"
	LegSellClosed  = "closed"
	LegSellUnsold  = "not sold"
)

// Why a leg was closed.
const (
	LegSellStop = "Stop loss"
	LegSellTime = "Next day 09:25"
)

// LegSellLeg is one side's option. The Model prices are the open of the minute
// after the signal, which is what the backtest assumes it gets.
type LegSellLeg struct {
	Right     market.Right `json:"right"`
	Symbol    string       `json:"symbol"`
	Token     int64        `json:"token"`
	Strike    float64      `json:"strike"`
	Ref       float64      `json:"ref"`
	State     string       `json:"state"`
	SellBar   time.Time    `json:"sell_bar,omitzero"` // the bar that gave the signal
	SoldAt    time.Time    `json:"sold_at,omitzero"`
	Sold      float64      `json:"sold,omitempty"`
	SoldModel float64      `json:"sold_model,omitempty"`
	StopAt    float64      `json:"stop_at,omitempty"`
	ExitBar   time.Time    `json:"exit_bar,omitzero"`
	ExitAt    time.Time    `json:"exit_at,omitzero"`
	Exit      float64      `json:"exit,omitempty"`
	ExitModel float64      `json:"exit_model,omitempty"`
	Reason    string       `json:"reason,omitempty"`
}

// Working reports whether the leg can still trade.
func (l *LegSellLeg) Working() bool { return l.State == LegSellWaiting || l.State == LegSellOpen }

// NeedsBars reports whether the leg still has something to learn from bars:
// a signal, or on the same day the backtest's price of a fill.
func (l *LegSellLeg) NeedsBars(today market.Date) bool {
	return l.Working() || l.State == LegSellClosed && market.DateOf(l.ExitAt) == today && (l.ExitModel == 0 || l.SoldModel == 0)
}

func legSellMinute(t time.Time) int {
	t = t.In(market.IST)
	return t.Hour()*60 + t.Minute()
}

// StepLegSell takes one leg that was picked on day through one pass. bars are
// its 1m bars from day on; only those closed by now count. It sells at bid and
// buys back at ask, and returns whether it did either; with no bid or ask it
// waits for the next pass.
func StepLegSell(c LegSellConfig, day market.Date, l *LegSellLeg, now time.Time, bars []FlyBar, bid, ask float64) bool {
	today, m := market.DateOf(now), legSellMinute(now)
	trading := m >= c.Open && m < c.Close
	closed := func(b FlyBar) bool { return !b.Time.Add(time.Minute).After(now) }
	traded := false
	switch l.State {
	case LegSellWaiting:
		if today == day {
			for _, b := range bars {
				bm := legSellMinute(b.Time)
				if closed(b) && market.DateOf(b.Time) == day && bm >= c.Ref && bm <= c.LastSignal && b.Close <= l.Ref*(1-c.Wait) {
					l.SellBar = b.Time
					break
				}
			}
		}
		switch {
		case today != day || m >= c.LastSale || l.SellBar.IsZero() && m > c.LastSignal+1:
			l.State, l.SellBar = LegSellUnsold, time.Time{}
		case !l.SellBar.IsZero() && bid > 0:
			l.State, l.SoldAt, l.Sold, l.StopAt = LegSellOpen, now, bid, bid*(1+c.Stop)
			traded = true
		}
	case LegSellOpen:
		if l.ExitBar.IsZero() {
			from := l.SoldAt.Truncate(time.Minute)
			for _, b := range bars {
				if closed(b) && !b.Time.Before(from) && b.Close >= l.StopAt {
					l.ExitBar, l.Reason = b.Time, LegSellStop
					break
				}
			}
			if at := today.At(c.Exit/60, c.Exit%60); day.Before(today) && !now.Before(at) && (l.ExitBar.IsZero() || !l.ExitBar.Before(at)) {
				l.ExitBar, l.Reason = at.Add(-time.Minute), LegSellTime
			}
		}
		if !l.ExitBar.IsZero() && trading && ask > 0 {
			l.State, l.ExitAt, l.Exit = LegSellClosed, now, ask
			traded = true
		}
	}
	after := func(signal time.Time, p *float64) {
		if signal.IsZero() || *p != 0 {
			return
		}
		for _, b := range bars {
			if b.Time.After(signal) {
				*p = b.Open
				return
			}
		}
	}
	after(l.SellBar, &l.SoldModel)
	after(l.ExitBar, &l.ExitModel)
	return traded
}
