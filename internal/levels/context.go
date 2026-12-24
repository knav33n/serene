package levels

import (
	"math"
	"time"

	"serene/internal/indicator"
)

// What surrounded a signal when it fired, recorded with it so results can be
// split by it later. Nothing here changes a score or decides an alert.

const (
	ContextADX   = 14 // daily bars
	trendFast    = 20 // daily EMAs of Trend
	trendSlow    = 50
	relVolDays   = 20
	minPeers     = 3 // fewer sector peers than this say nothing of a sector
	trendingADX  = 25
	rangingADX   = 20
	Bullish      = "Bullish"
	Bearish      = "Bearish"
	Neutral      = "Neutral"
	Trending     = "Trending"
	Ranging      = "Ranging"
	Transitional = "Transitional"
)

// Counts is a zone's evidence, by timeframe and by method. Evidence is
// counted by Source: a daily swing low that is also the week's low is one
// piece in each timeframe it shows on, and one swing.
type Counts struct {
	W, D, H4, H1           int
	Swing, Fib, VolProfile int
}

// Counts counts the zone's evidence.
func (z Zone) Counts() Counts {
	seen := map[string]bool{}
	first := func(k string) int {
		if seen[k] {
			return 0
		}
		seen[k] = true
		return 1
	}
	var c Counts
	for _, m := range z.Members {
		n := first(string(m.TF) + "|" + m.Source)
		switch m.TF {
		case TFW, TFM:
			c.W += n
		case TFD:
			c.D += n
		case TF4h:
			c.H4 += n
		case TF1h:
			c.H1 += n
		}
		f := m.Method.family()
		n = first("family " + f + "|" + m.Source)
		switch f {
		case "swing":
			c.Swing += n
		case "fib":
			c.Fib += n
		case "volume":
			c.VolProfile += n
		}
	}
	return c
}

// ADX is the last n-bar ADX of daily bars, NaN with too few.
func ADX(daily []Bar, n int) float64 {
	if len(daily) == 0 {
		return math.NaN()
	}
	a := indicator.ADX(toMarket(daily, TFD), n)
	return a[len(a)-1]
}

// Regime names a market by its index's daily ADX, "" when unknown.
func Regime(adx float64) string {
	switch {
	case math.IsNaN(adx):
		return ""
	case adx >= trendingADX:
		return Trending
	case adx < rangingADX:
		return Ranging
	}
	return Transitional
}

// Trend holds a price series' daily EMAs as of the last completed day, to be
// judged against today's price as it moves.
type Trend struct {
	last, fast, slow float64
	ok               bool
}

// ema is the last n-value EMA of vals, seeded with the mean of the first n.
func ema(vals []float64, n int) float64 {
	e := 0.0
	for _, v := range vals[:n] {
		e += v / float64(n)
	}
	for _, v := range vals[n:] {
		e += 2 / float64(n+1) * (v - e)
	}
	return e
}

// NewTrend is the trend of daily closes, oldest first and without today's.
func NewTrend(closes []float64) Trend {
	if len(closes) < trendSlow {
		return Trend{}
	}
	return Trend{last: closes[len(closes)-1], fast: ema(closes, trendFast), slow: ema(closes, trendSlow), ok: true}
}

// At is the trend with today's price as the day's close so far: Bullish with
// price above the 20-day EMA and that above the 50-day, Bearish with both the
// other way, else Neutral. "" when unknown.
func (t Trend) At(price float64) string {
	if !t.ok || price <= 0 {
		return ""
	}
	f := t.fast + 2.0/(trendFast+1)*(price-t.fast)
	s := t.slow + 2.0/(trendSlow+1)*(price-t.slow)
	switch {
	case price > f && f > s:
		return Bullish
	case price < f && f < s:
		return Bearish
	}
	return Neutral
}

// AtReturn is At for a day's return so far, 0.01 being 1%.
func (t Trend) AtReturn(r float64) string { return t.At(t.last * (1 + r)) }

// BasketTrend is the trend of an equal-weighted basket of daily series, or an
// unknown one with fewer than three. Each day's return is the mean over the
// series that traded that day.
func BasketTrend(s Session, peers [][]Bar) Trend {
	if len(peers) < minPeers {
		return Trend{}
	}
	sum, n := map[string]float64{}, map[string]int{}
	var longest []Bar
	for _, bars := range peers {
		if len(bars) > len(longest) {
			longest = bars
		}
		for i := 1; i < len(bars); i++ {
			if p := bars[i-1].Close; p > 0 {
				k := s.dayOf(bars[i].Time)
				sum[k] += bars[i].Close/p - 1
				n[k]++
			}
		}
	}
	level := 100.0
	var closes []float64
	for _, b := range longest {
		if k := s.dayOf(b.Time); n[k] > 0 {
			level *= 1 + sum[k]/float64(n[k])
			closes = append(closes, level)
		}
	}
	return NewTrend(closes)
}

// RelVolume is the day's volume so far, cum, over the mean volume traded by
// the same time on up to the last 20 sessions before now's, the 15m bar now
// is in counted by the share of it gone. NaN when unknown.
func RelVolume(s Session, m15 []Bar, cum float64, now time.Time) float64 {
	today := s.Midnight(now)
	for len(m15) > 0 && !m15[len(m15)-1].Time.Before(today) {
		m15 = m15[:len(m15)-1]
	}
	if cum <= 0 || len(m15) == 0 {
		return math.NaN()
	}
	gone := now.Sub(s.OpenAt(s.Date(now)))
	days, sum := map[string]bool{}, 0.0
	for _, b := range lastSessions(s, m15, relVolDays) {
		days[s.dayOf(b.Time)] = true
		into := gone - b.Time.Sub(s.OpenAt(s.Date(b.Time)))
		sum += b.Volume * min(max(into.Minutes()/15, 0), 1)
	}
	if sum <= 0 {
		return math.NaN()
	}
	return cum / (sum / float64(len(days)))
}
