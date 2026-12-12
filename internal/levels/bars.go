package levels

import (
	"math"
	"time"

	"serene/internal/dow"
	"serene/internal/indicator"
	"serene/internal/market"
)

// TF is a timeframe.
type TF string

const (
	TF5m  TF = "5m"
	TF15m TF = "15m"
	TF1h  TF = "1h"
	TF4h  TF = "4h"
	TFD   TF = "D"
	TFW   TF = "W"
	TFM   TF = "M"
)

// TFs are the timeframes detection runs on, shortest first.
var TFs = []TF{TF15m, TF1h, TF4h, TFD, TFW}

// Duration is a bar's nominal length.
func (tf TF) Duration() time.Duration {
	switch tf {
	case TF5m:
		return 5 * time.Minute
	case TF15m:
		return 15 * time.Minute
	case TF1h:
		return time.Hour
	case TF4h:
		return 4 * time.Hour
	case TFD:
		return 24 * time.Hour
	case TFW:
		return 7 * 24 * time.Hour
	}
	return 31 * 24 * time.Hour
}

// Bar is a completed candle in rupees. Time is its start; daily and longer
// bars start at midnight IST of their first day.
type Bar struct {
	Time                   time.Time
	Open, High, Low, Close float64
	Volume                 float64
}

// Merge adds b, a later bar, into a.
func (a *Bar) Merge(b Bar) {
	a.High = max(a.High, b.High)
	a.Low = min(a.Low, b.Low)
	a.Close = b.Close
	a.Volume += b.Volume
}

// aggregate groups consecutive bars that share a key.
func aggregate(bars []Bar, key func(time.Time) time.Time) []Bar {
	var out []Bar
	var cur time.Time
	for _, b := range bars {
		k := key(b.Time)
		if len(out) > 0 && k.Equal(cur) {
			out[len(out)-1].Merge(b)
			continue
		}
		cur = k
		nb := b
		nb.Time = k
		out = append(out, nb)
	}
	return out
}

// FourHour builds 4h bars from 1h bars in NSE's two blocks, 09:15–13:15 and
// 13:15 to the close.
func FourHour(h1 []Bar) []Bar {
	return aggregate(h1, func(t time.Time) time.Time {
		t = t.In(market.IST)
		d := market.DateOf(t)
		if t.Hour()*60+t.Minute() < 13*60+15 {
			return d.At(9, 15)
		}
		return d.At(13, 15)
	})
}

// Weekly builds weeks (Monday to Sunday) from daily bars.
func Weekly(d []Bar) []Bar {
	return aggregate(d, WeekStart)
}

// Monthly builds calendar months from daily bars.
func Monthly(d []Bar) []Bar {
	return aggregate(d, func(t time.Time) time.Time {
		t = t.In(market.IST)
		return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, market.IST)
	})
}

// WeekStart is midnight IST of the Monday of t's week.
func WeekStart(t time.Time) time.Time {
	t = t.In(market.IST)
	d := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, market.IST)
	return d.AddDate(0, 0, -((int(d.Weekday()) + 6) % 7))
}

// Daily builds days from intraday bars.
func Daily(bars []Bar) []Bar {
	return aggregate(bars, func(t time.Time) time.Time {
		t = t.In(market.IST)
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, market.IST)
	})
}

func toMarket(bars []Bar, tf TF) []market.Bar {
	out := make([]market.Bar, len(bars))
	for i, b := range bars {
		out[i] = market.Bar{Time: b.Time, End: b.Time.Add(tf.Duration()), Open: market.Rupees(b.Open),
			High: market.Rupees(b.High), Low: market.Rupees(b.Low), Close: market.Rupees(b.Close), Volume: int64(b.Volume)}
	}
	return out
}

// ATR is the last n-bar Wilder ATR of bars, NaN with too few.
func ATR(bars []Bar, n int) float64 {
	if len(bars) < n+1 {
		return math.NaN()
	}
	a := indicator.ATR(toMarket(bars, TFD), n)
	return a[len(a)-1]
}

// swing is a confirmed zigzag swing with its size.
type swing struct {
	high      bool
	price     float64
	time      time.Time
	amplitude float64 // the larger of the legs into and out of it, rupees
}

// swings runs the zigzag with a reversal of threshold rupees.
func swings(bars []Bar, tf TF, threshold float64) []swing {
	ss, running := dow.Swings(toMarket(bars, tf), market.Rupees(threshold))
	out := make([]swing, len(ss))
	for i, s := range ss {
		out[i] = swing{high: s.High, price: s.Price.Rupees(), time: s.Time}
	}
	for i := range out {
		if i > 0 {
			out[i].amplitude = math.Abs(out[i].price - out[i-1].price)
		}
		next := running.Price.Rupees()
		if i+1 < len(out) {
			next = out[i+1].price
		}
		if running.Price != 0 || i+1 < len(out) {
			out[i].amplitude = max(out[i].amplitude, math.Abs(next-out[i].price))
		}
	}
	return out
}
