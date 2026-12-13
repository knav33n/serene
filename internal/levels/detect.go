package levels

import (
	"fmt"
	"math"
	"time"

	"serene/internal/market"
)

// Method names where a level came from.
type Method string

const (
	MSwing Method = "swing"
	MPOC   Method = "vp_poc"
	MVAH   Method = "vp_vah"
	MVAL   Method = "vp_val"
	MHVN   Method = "vp_hvn"
	MPsych Method = "psych"
	MPDH   Method = "pdh"
	MPDL   Method = "pdl"
	MPDC   Method = "pdc"
	MPWH   Method = "pwh"
	MPWL   Method = "pwl"
	MPMH   Method = "pmh"
	MPML   Method = "pml"
	MFib   Method = "fib"
	MATR   Method = "atr"
)

// family groups methods into independent methodologies.
func (m Method) family() string {
	switch m {
	case MPOC, MVAH, MVAL, MHVN:
		return "volume"
	case MPDH, MPDL, MPDC, MPWH, MPWL, MPMH, MPML:
		return "period"
	}
	return string(m)
}

// Level is one price one method found on one timeframe.
type Level struct {
	Price  float64
	Method Method
	TF     TF // "" for round numbers
	// Source names the evidence behind the level. Levels that share one are
	// the same evidence seen twice, such as a daily swing low that is also
	// the previous week's low, and count once.
	Source string
	// Weight is the method's own strength: a swing's size in its timeframe's
	// ATR, a volume node's share of the profile's peak, 1 for a major round
	// number and 0.5 for a minor one, else 1.
	Weight float64
	Time   time.Time // when the evidence formed
}

func (l Level) String() string {
	if l.TF == "" {
		return fmt.Sprintf("%s:%.2f", l.Method, l.Price)
	}
	return fmt.Sprintf("%s@%s:%.2f", l.Method, l.TF, l.Price)
}

// Input is one symbol's completed bars, oldest first. 4h bars are built from
// H1, weeks and months from D.
type Input struct {
	Symbol   string
	For      market.Date // the session the levels are for
	Last     float64     // the price zones are judged against
	M15, H1  []Bar
	D        []Bar
	NoVolume bool     // an index: no volume profile
	Session  *Session // nil: NSE
}

func (in Input) sess() Session {
	if in.Session != nil {
		return *in.Session
	}
	return NSE
}

// series returns the bars of a detection timeframe.
func (in Input) series(tf TF) []Bar {
	switch tf {
	case TF15m:
		return in.M15
	case TF1h:
		return in.H1
	case TF4h:
		return in.sess().FourHour(in.H1)
	case TFD:
		return in.D
	case TFW:
		return in.sess().Weekly(in.D)
	}
	return nil
}

// bucket puts a price in a 0.1 ATR bucket, so two sightings of the same
// extreme a few paise apart share a source.
func bucket(p, atr float64) int64 { return int64(math.Round(p / (0.1 * atr))) }

func extremeID(s Session, high bool, t time.Time, p, atr float64) string {
	k := "L"
	if high {
		k = "H"
	}
	return fmt.Sprintf("%s%s#%d", k, s.dayOf(t), bucket(p, atr))
}

// Detect finds every level within RangeATR daily ATRs of in.Last. It returns
// the daily ATR too, the unit of every distance; ok is false when there are
// too few daily bars.
func Detect(in Input, c Config) (levels []Level, atrD float64, ok bool) {
	atrD = ATR(in.D, c.ATRPeriod)
	if math.IsNaN(atrD) || atrD <= 0 || in.Last <= 0 {
		return nil, 0, false
	}
	lo, hi := in.Last-c.RangeATR*atrD, in.Last+c.RangeATR*atrD
	add := func(l Level) {
		if l.Price >= lo && l.Price <= hi && l.Price > 0 {
			levels = append(levels, l)
		}
	}
	for _, tf := range TFs {
		bars := in.series(tf)
		atr := ATR(bars, c.ATRPeriod)
		if math.IsNaN(atr) || atr <= 0 {
			continue
		}
		ss := swings(bars, tf, c.SwingATR[tf]*atr)
		for _, s := range ss {
			add(Level{Price: s.price, Method: MSwing, TF: tf, Source: extremeID(in.sess(), s.high, s.time, s.price, atrD),
				Weight: s.amplitude / atr, Time: s.time})
		}
		if n := len(ss); n >= 2 {
			a, b := ss[n-2], ss[n-1]
			pair := extremeID(in.sess(), a.high, a.time, a.price, atrD) + "-" + extremeID(in.sess(), b.high, b.time, b.price, atrD)
			for _, r := range c.FibRatios {
				add(Level{Price: b.price - (b.price-a.price)*r, Method: MFib, TF: tf,
					Source: fmt.Sprintf("fib%g:%s", r, pair), Weight: 1, Time: b.time})
			}
		}
		if !in.NoVolume {
			for _, l := range volumeLevels(in, tf, atrD, c) {
				add(l)
			}
		}
	}
	for _, l := range psychLevels(in.Last, atrD, c.PsychATR) {
		add(l)
	}
	for _, l := range periodLevels(in, atrD, c) {
		add(l)
	}
	return levels, atrD, true
}

// volumeLevels is a timeframe's volume profile POC, value area edges and
// high-volume nodes.
func volumeLevels(in Input, tf TF, atrD float64, c Config) []Level {
	n := c.VPLookback[tf]
	var bars []Bar
	switch tf {
	case TF15m, TF1h, TF4h:
		bars = lastSessions(in.sess(), in.M15, n)
	default:
		bars = in.D[max(0, len(in.D)-n):]
	}
	p := NewProfile(bars, c.VPBinATR*atrD)
	if p == nil {
		return nil
	}
	end := bars[len(bars)-1].Time
	src := func(price float64) string { return fmt.Sprintf("vp#%d", bucket(price, atrD)) }
	poc := p.POC()
	vah, val := p.ValueArea(c.VPValueArea)
	out := []Level{
		{Price: poc, Method: MPOC, TF: tf, Source: src(poc), Weight: 1, Time: end},
		{Price: vah, Method: MVAH, TF: tf, Source: src(vah), Weight: p.Share(vah), Time: end},
		{Price: val, Method: MVAL, TF: tf, Source: src(val), Weight: p.Share(val), Time: end},
	}
	for _, h := range p.HVNs(c.HVNMult) {
		if h != poc {
			out = append(out, Level{Price: h, Method: MHVN, TF: tf, Source: src(h), Weight: p.Share(h), Time: end})
		}
	}
	return out
}

// lastSessions returns the bars of the last n trading days.
func lastSessions(s Session, bars []Bar, n int) []Bar {
	days := 0
	for i := len(bars) - 1; i >= 0; i-- {
		if i == len(bars)-1 || s.dayOf(bars[i].Time) != s.dayOf(bars[i+1].Time) {
			days++
			if days > n {
				return bars[i+1:]
			}
		}
	}
	return bars
}

// PsychStep is the round-number spacing at a price: minor and major.
func PsychStep(p float64) (minor, major float64) {
	switch {
	case p < 100:
		return 5, 10
	case p < 1000:
		return 50, 100
	case p < 5000:
		return 100, 500
	}
	return 500, 1000
}

func psychLevels(last, atr, rangeATR float64) []Level {
	minor, major := PsychStep(last)
	var out []Level
	for k := math.Ceil((last - rangeATR*atr) / minor); k*minor <= last+rangeATR*atr; k++ {
		p := k * minor
		w := 0.5
		if math.Mod(p, major) == 0 {
			w = 1
		}
		out = append(out, Level{Price: p, Method: MPsych, Source: fmt.Sprintf("psych:%g", p), Weight: w})
	}
	return out
}

// periodLevels are the previous day's high, low and close, the previous
// week's and month's high and low, and the ATR range around the previous
// day's and week's close.
func periodLevels(in Input, atrD float64, c Config) []Level {
	ss := in.sess()
	for0 := ss.At(in.For, 0)
	var out []Level
	var days []Bar
	for _, b := range in.D {
		if b.Time.Before(for0) {
			days = append(days, b)
		}
	}
	if len(days) == 0 {
		return nil
	}
	pd := days[len(days)-1]
	out = append(out,
		Level{Price: pd.High, Method: MPDH, TF: TFD, Source: extremeID(ss, true, pd.Time, pd.High, atrD), Weight: 1, Time: pd.Time},
		Level{Price: pd.Low, Method: MPDL, TF: TFD, Source: extremeID(ss, false, pd.Time, pd.Low, atrD), Weight: 1, Time: pd.Time},
		Level{Price: pd.Close, Method: MPDC, TF: TFD, Source: "C" + ss.dayOf(pd.Time), Weight: 1, Time: pd.Time},
		Level{Price: pd.Close + atrD, Method: MATR, TF: TFD, Source: "atrD+", Weight: 1, Time: pd.Time},
		Level{Price: pd.Close - atrD, Method: MATR, TF: TFD, Source: "atrD-", Weight: 1, Time: pd.Time},
	)
	// The bar of the day that made a week's or month's extreme, so a weekly
	// low that is also a daily swing low shares its source.
	extreme := func(from, to time.Time, high bool) Bar {
		var best Bar
		for _, b := range days {
			if b.Time.Before(from) || !b.Time.Before(to) {
				continue
			}
			if best.Time.IsZero() || (high && b.High > best.High) || (!high && b.Low < best.Low) {
				best = b
			}
		}
		return best
	}
	weeks := ss.Weekly(days)
	if ws := ss.WeekStart(for0); len(weeks) > 0 {
		w := weeks[len(weeks)-1]
		if w.Time.Equal(ws) {
			w = Bar{}
			if len(weeks) > 1 {
				w = weeks[len(weeks)-2]
			}
		}
		if !w.Time.IsZero() {
			end := w.Time.AddDate(0, 0, 7)
			h, l := extreme(w.Time, end, true), extreme(w.Time, end, false)
			out = append(out,
				Level{Price: w.High, Method: MPWH, TF: TFW, Source: extremeID(ss, true, h.Time, w.High, atrD), Weight: 1, Time: h.Time},
				Level{Price: w.Low, Method: MPWL, TF: TFW, Source: extremeID(ss, false, l.Time, w.Low, atrD), Weight: 1, Time: l.Time})
			if atrW := ATR(weeks[:len(weeks)-boolInt(weeks[len(weeks)-1].Time.Equal(ws))], c.ATRPeriod); !math.IsNaN(atrW) {
				out = append(out,
					Level{Price: w.Close + atrW, Method: MATR, TF: TFW, Source: "atrW+", Weight: 1, Time: w.Time},
					Level{Price: w.Close - atrW, Method: MATR, TF: TFW, Source: "atrW-", Weight: 1, Time: w.Time})
			}
		}
	}
	months := ss.Monthly(days)
	ms := time.Date(in.For.Year, in.For.Month, 1, 0, 0, 0, 0, ss.Loc)
	for i := len(months) - 1; i >= 0; i-- {
		m := months[i]
		if !m.Time.Before(ms) {
			continue
		}
		end := m.Time.AddDate(0, 1, 0)
		h, l := extreme(m.Time, end, true), extreme(m.Time, end, false)
		out = append(out,
			Level{Price: m.High, Method: MPMH, TF: TFW, Source: extremeID(ss, true, h.Time, m.High, atrD), Weight: 1, Time: h.Time},
			Level{Price: m.Low, Method: MPML, TF: TFW, Source: extremeID(ss, false, l.Time, m.Low, atrD), Weight: 1, Time: l.Time})
		break
	}
	return out
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
