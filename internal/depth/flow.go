package depth

import "time"

// flowGap is the longest silence whose traded volume is still signed: after a
// longer one (a reconnect) the volume can't be matched to a quote.
const flowGap = 5 * time.Second

// Flow is one contract's traded flow: signed volume (for the cumulative
// volume delta) and the day's average traded price, from a feed that sends
// last price, the day's volume and VWAP with its book. The feed sends a few
// updates a second, not every trade, so each step's volume is signed as one
// trade at the last price.
type Flow struct {
	VWAP float64 // the day's, paise
	At   time.Time

	book  Book
	vol   int64
	sign  int64
	steps []flowStep
}

type flowStep struct {
	t time.Time
	v int64
}

// Update takes the feed's book b with the last price ltp (paise), the day's
// volume vol and its VWAP (paise) at t. New volume is bought when ltp is at or
// above the previous ask, sold at or below the previous bid, else on the side
// of the previous mid it is nearer; at the mid it keeps the last side.
func (f *Flow) Update(b Book, ltp, vol int64, vwap float64, t time.Time) {
	if ltp <= 0 || vol <= 0 {
		return
	}
	if dv := vol - f.vol; f.vol > 0 && dv > 0 && f.book.Valid() && t.Sub(f.At) <= flowGap {
		switch mid2 := f.book.Bids[0].Price + f.book.Asks[0].Price; {
		case 2*ltp > mid2:
			f.sign = 1
		case 2*ltp < mid2:
			f.sign = -1
		}
		f.steps = append(f.steps, flowStep{t, f.sign * dv})
	}
	f.vol, f.VWAP, f.At = max(f.vol, vol), vwap, t
	if b.Valid() {
		f.book = b
	}
	// An hour is more than any window asked for.
	for len(f.steps) > 0 && t.Sub(f.steps[0].t) > time.Hour {
		f.steps = f.steps[1:]
	}
}

// CVD is the bought minus sold volume over the window up to t.
func (f *Flow) CVD(t time.Time, window time.Duration) int64 {
	var sum int64
	for i := len(f.steps) - 1; i >= 0 && t.Sub(f.steps[i].t) <= window; i-- {
		sum += f.steps[i].v
	}
	return sum
}

// Mid is the middle of the best bid and ask in paise; 0 if not Valid.
func (b Book) Mid() float64 {
	if !b.Valid() {
		return 0
	}
	return float64(b.Bids[0].Price+b.Asks[0].Price) / 2
}

// Microprice is the best bid and ask weighted by the opposite side's
// quantity, in paise: above the mid when more is bid than offered at the top.
func (b Book) Microprice() float64 {
	if !b.Valid() {
		return 0
	}
	bid, ask := b.Bids[0], b.Asks[0]
	if bid.Qty+ask.Qty == 0 {
		return b.Mid()
	}
	return (float64(bid.Price)*float64(ask.Qty) + float64(ask.Price)*float64(bid.Qty)) / float64(bid.Qty+ask.Qty)
}
