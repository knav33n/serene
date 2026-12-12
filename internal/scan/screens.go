// Package scan evaluates stock screeners the way a live screener does
// during market hours: "Daily" values include today's partial candle, whose
// close is the last traded price and whose volume is the volume so far.
package scan

// Day is one finished daily bar: official close and traded volume.
type Day struct {
	Close, Volume float64
}

// Partial is today's candle so far.
type Partial struct {
	LTP, Volume float64
}

// Hist is the earlier finished days of one stock, oldest first, ending the day
// before the partial one.
type Hist []Day

// STB is "Short term breakouts" (cash segment):
//
//	Daily Max(5, Daily Close) > 6 days ago Max(120, Daily Close) * 1.05
//	Daily Volume > Daily Sma(volume, 5)
//	Daily Close > 1 day ago Close
//
// With today as bar t, Max(5, close) covers t-4..t, "6 days ago Max(120)"
// covers t-125..t-6, and the SMA includes today. Strength is how far the
// 5-day high is above the 120-day high, as a fraction (0.08 = 8% above).
func STB(h Hist, p Partial) (ok bool, strength float64) {
	n := len(h)
	if n < 125 || p.LTP <= 0 {
		return false, 0
	}
	// today t = n; t-k = h[n-k].
	mx5 := p.LTP
	for k := 1; k <= 4; k++ {
		mx5 = max(mx5, h[n-k].Close)
	}
	mx120 := 0.0
	for k := 6; k <= 125; k++ {
		mx120 = max(mx120, h[n-k].Close)
	}
	if mx120 <= 0 {
		return false, 0
	}
	vol5 := p.Volume
	for k := 1; k <= 4; k++ {
		vol5 += h[n-k].Volume
	}
	strength = mx5/mx120 - 1
	ok = mx5 > mx120*1.05 && p.Volume > vol5/5 && p.LTP > h[n-1].Close
	return ok, strength
}

// VS is "Volume shockers" (cash segment):
//
//	Daily Volume > Daily Sma(volume, 20) * 5
//
// The SMA includes today's partial volume. Ratio is today's volume over that
// SMA.
func VS(h Hist, p Partial) (ok bool, ratio float64) {
	n := len(h)
	if n < 19 || p.Volume <= 0 {
		return false, 0
	}
	sum := p.Volume
	for k := 1; k <= 19; k++ {
		sum += h[n-k].Volume
	}
	sma := sum / 20
	if sma <= 0 {
		return false, 0
	}
	ratio = p.Volume / sma
	return ratio > 5, ratio
}

// Open is today's open, high and low so far, and the last price.
type Open struct {
	Open, High, Low, LTP float64
}

// OpenLow is bullish: the day's low so far is the open, and price is above it.
// Run 15 minutes into the session, the open has held as the low that long.
func OpenLow(o Open) bool { return o.Open > 0 && o.Low == o.Open && o.LTP > o.Open }

// OpenHigh is bearish: the day's high so far is the open, and price is below it.
func OpenHigh(o Open) bool { return o.Open > 0 && o.High == o.Open && o.LTP < o.Open }

// ClosePeak reports whether the close is within frac (0.002 = 0.2%) of the
// day's high, and how far below it, as a fraction.
func ClosePeak(close, high, frac float64) (ok bool, below float64) {
	if close <= 0 || high <= 0 {
		return false, 0
	}
	below = max(0, 1-close/high)
	return below <= frac, below
}
