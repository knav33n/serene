// Package oflow ranks NSE F&O stocks by intraday order flow, a port of the
// Tredye Flow Alerts terminal (~/Workspace/order-flow): its five confluence
// checks and 0–100 strength score (src/engine/flow.js), the order-flow inputs
// it rebuilds from 1-minute bars (src/engine/tape-flow.js), and the funnel's
// bearish "Strongest Flow" order (src/engine/orderblock-ranking.js).
//
// The terminal takes buy% live from its WebSocket aggressor classifier; this
// port always uses the terminal's own bar fallback (the 1-minute tick rule),
// so it gives the same answer every run and can be replayed on history.
package oflow

import (
	"math"
	"sort"
)

// Bar is one 1-minute candle.
type Bar struct {
	Open, High, Low, Close, Volume float64
}

// Tape is what a stock's own bars say about today's flow.
type Tape struct {
	POC    float64 // price with the most volume
	VWAP   float64 // typical-price VWAP of the bars
	CVD    float64 // bar tick rule: volume of up bars less down bars
	BuyPct float64 // up-volume share of volume with a side, %; NaN if none
	Volume float64
	Bars   int
}

// TapeStats ports tapeFlowStats: ok is false with fewer than 5 bars that
// traded.
func TapeStats(candles []Bar) (Tape, bool) {
	const bins, minBars = 60, 5
	var bars []Bar
	for _, c := range candles {
		if finite(c.High) && finite(c.Low) && finite(c.Close) && c.Volume > 0 {
			bars = append(bars, c)
		}
	}
	if len(bars) < minBars {
		return Tape{}, false
	}
	lo, hi := math.Inf(1), math.Inf(-1)
	var volume, pv, up, down, cvd float64
	prev, havePrev := 0.0, false
	for _, c := range bars {
		lo, hi = math.Min(lo, c.Low), math.Max(hi, c.High)
		volume += c.Volume
		pv += (c.High + c.Low + c.Close) / 3 * c.Volume
		dir := 0.0
		switch {
		case c.Close > c.Open:
			dir = 1
		case c.Close < c.Open:
			dir = -1
		case !havePrev:
		case c.Close > prev:
			dir = 1
		case c.Close < prev:
			dir = -1
		}
		if dir > 0 {
			up += c.Volume
		} else if dir < 0 {
			down += c.Volume
		}
		cvd += dir * c.Volume
		prev, havePrev = c.Close, true
	}
	var poc float64
	if span := hi - lo; !(span > 0) {
		poc = lo
	} else {
		var vap [bins]float64
		step := span / bins
		for _, c := range bars {
			a, b := (c.Low-lo)/step, (c.High-lo)/step
			if b-a < 1e-9 {
				vap[min(bins-1, int(math.Floor(a)))] += c.Volume
				continue
			}
			for k := max(0, int(math.Floor(a))); k <= min(bins-1, int(math.Floor(b))); k++ {
				if ov := math.Min(b, float64(k+1)) - math.Max(a, float64(k)); ov > 0 {
					vap[k] += c.Volume * ov / (b - a)
				}
			}
		}
		best := 0
		for k := 1; k < bins; k++ {
			if vap[k] > vap[best] {
				best = k
			}
		}
		poc = lo + (float64(best)+0.5)*step
	}
	t := Tape{POC: round(poc, 2), CVD: math.Round(cvd), BuyPct: math.NaN(), Volume: math.Round(volume), Bars: len(bars)}
	if volume > 0 {
		t.VWAP = round(pv/volume, 2)
	}
	if up+down > 0 {
		t.BuyPct = round(up/(up+down)*100, 2)
	}
	return t, true
}

// RangePct ports trailingRangePct: the average (high−low)/close of the last
// 14 candles, in %; 0 when there are none.
func RangePct(candles []Bar) float64 {
	tail := candles[max(0, len(candles)-14):]
	var sum float64
	n := 0
	for _, c := range tail {
		if c.Close > 0 {
			if v := (c.High - c.Low) / c.Close * 100; finite(v) && v >= 0 {
				sum += v
				n++
			}
		}
	}
	if n == 0 || sum <= 0 {
		return 0
	}
	return sum / float64(n)
}

// Stock is one stock's inputs. A NaN field is missing: its check is dropped.
type Stock struct {
	Symbol string
	LTP    float64
	Prev   float64 // previous close
	ChgPct float64 // % change on Prev, to 2 decimals
	VWAP   float64 // 0 if unknown
	POC    float64 // 0 if unknown
	BuyPct float64 // NaN if unknown
	CVD    float64 // NaN if unknown
	Volume float64 // session volume, 0 if unknown
	Imb    float64 // book imbalance in %, NaN if unknown
	// RangePct is the stock's own volatility unit (RangePct of 3-minute
	// candles), 0 if unknown.
	RangePct float64
}

// Missing returns a Stock with every optional input missing.
func Missing(symbol string) Stock {
	return Stock{Symbol: symbol, BuyPct: math.NaN(), CVD: math.NaN(), Imb: math.NaN()}
}

// Check is one confluence check: +1 bullish, −1 bearish, 0 neutral.
type Check struct {
	Key string `json:"key"` // vwap, poc, buy_pct, cvd, imb
	Dir int    `json:"dir"`
}

// The neutral bands (NEUTRAL_BANDS): inside one a check counts for neither side.
const (
	bandPricePct   = 0.03
	bandBuyPct     = 1
	bandImbPct     = 2
	bandCVDVolFrac = 0.001
)

// classify ports classifySigned; ok is false for a missing value.
func classify(v, band float64) (int, bool) {
	if !finite(v) {
		return 0, false
	}
	if math.Abs(v) <= band {
		return 0, true
	}
	if v > 0 {
		return 1, true
	}
	return -1, true
}

// normImb ports normalizeImbPct: −1..1 is taken as a fraction.
func normImb(imb float64) float64 {
	if !finite(imb) {
		return math.NaN()
	}
	if math.Abs(imb) <= 1 {
		return imb * 100
	}
	return imb
}

// Conf is a stock's confluence (evaluateConfluence).
type Conf struct {
	Checks      []Check
	Bull, Bear  int
	N, Agree    int
	Score       int
	Side        string // BULL, BEAR, FLAT
	RupeeFlowCr float64
}

// Confluence ports evaluateConfluence. A stock with no book gets the
// terminal's stand-in fifth check, "Net Flow": the sign of its % change.
func Confluence(s Stock) Conf {
	var c Conf
	pctFrom := func(level float64) float64 {
		if finite(s.LTP) && s.LTP > 0 && finite(level) && level > 0 {
			return (s.LTP - level) / level * 100
		}
		return math.NaN()
	}
	add := func(key string, v, band float64) {
		if d, ok := classify(v, band); ok {
			c.Checks = append(c.Checks, Check{key, d})
		}
	}
	add("vwap", pctFrom(s.VWAP), bandPricePct)
	add("poc", pctFrom(s.POC), bandPricePct)
	add("buy_pct", s.BuyPct-50, bandBuyPct)
	cvdBand := 0.0
	if s.Volume > 0 {
		cvdBand = s.Volume * bandCVDVolFrac
	}
	add("cvd", s.CVD, cvdBand)
	if finite(s.Imb) {
		add("imb", normImb(s.Imb), bandImbPct)
	} else {
		add("flow", s.ChgPct, 0)
	}
	for _, ch := range c.Checks {
		if ch.Dir > 0 {
			c.Bull++
		} else if ch.Dir < 0 {
			c.Bear++
		}
	}
	c.N = len(c.Checks)
	c.Score = c.Bull - c.Bear
	switch {
	case c.Score > 0:
		c.Side, c.Agree = "BULL", c.Bull
	case c.Score < 0:
		c.Side, c.Agree = "BEAR", c.Bear
	default:
		c.Side, c.Agree = "FLAT", max(c.Bull, c.Bear)
	}
	c.RupeeFlowCr = rupeeFlowCr(s)
	return c
}

func rupeeFlowCr(s Stock) float64 {
	cvd := s.CVD
	if !finite(cvd) {
		cvd = 0
	}
	return cvd * s.LTP / 1e7
}

// Scored is a stock with its confluence and strength score.
type Scored struct {
	Stock
	Conf
	Strength float64 // 0–100, in the direction of Side
}

// p90Abs ports p90Abs: the 90th percentile of the non-zero |values|, never
// below floor.
func p90Abs(values []float64, floor float64) float64 {
	var abs []float64
	for _, v := range values {
		if finite(v) && v != 0 {
			abs = append(abs, math.Abs(v))
		}
	}
	if len(abs) == 0 {
		return floor
	}
	sort.Float64s(abs)
	return math.Max(floor, abs[min(len(abs)-1, int(math.Floor(float64(len(abs))*0.9)))])
}

// Rank ports scoreAndRankUniverse's strength score: each part is scaled by
// what the strongest ~10% of the universe shows right now.
func Rank(stocks []Stock) []Scored {
	confs := make([]Conf, len(stocks))
	flows, buys, imbs := make([]float64, len(stocks)), make([]float64, len(stocks)), make([]float64, len(stocks))
	vwapPct := func(s Stock) float64 {
		if finite(s.VWAP) && s.VWAP > 0 && finite(s.LTP) {
			return (s.LTP - s.VWAP) / s.VWAP * 100
		}
		return math.NaN()
	}
	vwapATR := func(s Stock) float64 {
		if d := vwapPct(s); finite(d) && s.RangePct > 0 {
			return d / s.RangePct
		}
		return math.NaN()
	}
	var atrs, pcts []float64
	for i, s := range stocks {
		confs[i] = Confluence(s)
		flows[i] = rupeeFlowCr(s)
		buys[i] = s.BuyPct - 50
		imbs[i] = normImb(s.Imb)
		atrs = append(atrs, vwapATR(s))
		if !finite(vwapATR(s)) {
			pcts = append(pcts, vwapPct(s))
		}
	}
	p90Flow := p90Abs(flows, 1e-9)
	p90Buy := p90Abs(buys, 5)
	p90Imb := p90Abs(imbs, 10)
	p90ATR := p90Abs(atrs, 0.5)
	p90Pct := p90Abs(pcts, 0.25)
	clamp01 := func(v float64) float64 { return math.Max(0, math.Min(1, v)) }
	out := make([]Scored, len(stocks))
	for i, s := range stocks {
		c := confs[i]
		dir := 0.0
		switch c.Side {
		case "BULL":
			dir = 1
		case "BEAR":
			dir = -1
		}
		confPts := 0.0
		if c.N > 0 {
			confPts = float64(c.Agree) / float64(c.N) * 40
		}
		buy := s.BuyPct
		if !finite(buy) {
			buy = 50
		}
		buyPts := clamp01((buy-50)*dir/p90Buy) * 20
		cvdPts := clamp01(c.RupeeFlowCr*dir/p90Flow) * 15
		depth := 0.5
		if n := normImb(s.Imb); finite(n) {
			depth = clamp01(n * dir / p90Imb)
		}
		var vwapRatio float64
		if a := vwapATR(s); finite(a) {
			vwapRatio = clamp01(a * dir / p90ATR)
		} else {
			d := vwapPct(s)
			if !finite(d) {
				d = 0
			}
			vwapRatio = clamp01(d * dir / p90Pct)
		}
		strength := math.Round(confPts)
		if dir != 0 {
			strength = round(confPts+buyPts+cvdPts+depth*10+vwapRatio*15, 1)
		}
		out[i] = Scored{Stock: s, Conf: c, Strength: strength}
	}
	return out
}

// AgreeBear is the number of bearish checks (getDirectionalFlowMetrics).
func (s Scored) AgreeBear() int {
	n := 0
	for _, c := range s.Checks {
		if c.Dir < 0 {
			n++
		}
	}
	return n
}

// StrengthBear is the strength credited to the bearish side: none for a
// stock whose flow is bullish or flat.
func (s Scored) StrengthBear() float64 {
	if s.Side != "BEAR" {
		return 0
	}
	return math.Max(0, math.Min(100, s.Strength))
}

// Bears ports the funnel's bearish side under "Strongest Flow": stocks down
// on the day (or flat with bearish flow), bearish flow first, then more
// bearish checks, then strength, then rupees sold, then the bigger fall.
func Bears(all []Scored) []Scored {
	var out []Scored
	for _, s := range all {
		if s.ChgPct < 0 || (s.ChgPct == 0 && s.Side == "BEAR") {
			out = append(out, s)
		}
	}
	b2i := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if x, y := b2i(a.Side == "BEAR"), b2i(b.Side == "BEAR"); x != y {
			return x > y
		}
		if x, y := a.AgreeBear(), b.AgreeBear(); x != y {
			return x > y
		}
		if x, y := a.StrengthBear(), b.StrengthBear(); x != y {
			return x > y
		}
		if x, y := -round(a.RupeeFlowCr, 2), -round(b.RupeeFlowCr, 2); x != y { // the funnel's flow is to the paisa crore
			return x > y
		}
		return math.Abs(a.ChgPct) > math.Abs(b.ChgPct)
	})
	return out
}

func finite(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

func round(v float64, places int) float64 {
	p := math.Pow(10, float64(places))
	return math.Round(v*p) / p
}
