package regime

import (
	"fmt"
	"math"
	"strings"

	"serene/internal/indicator"
	"serene/internal/market"
)

// The 20-month ROC levels the user trades by (decided 2026-12-07). A value
// within ROCBand of a level counts as near it.
const (
	ROCMonths = 20
	ROCBand   = 5.0
	EMADays   = 400
)

// ROCLevels are one index's bottom and top 20-month ROC.
type ROCLevels struct {
	Name        string
	Bottom, Top float64
}

var (
	NiftyROC = ROCLevels{"NIFTY 50", 5, 40}
	SmallROC = ROCLevels{"NIFTY Smallcap 100", 0, 100}
)

// RollingROC is each bar's percent change from the last close on or before
// the same date months earlier; NaN while there is no such close.
func RollingROC(bars []market.Bar, months int) []float64 {
	out := make([]float64, len(bars))
	j := -1 // last bar on or before the reference date
	for i, b := range bars {
		ref := market.DateOf(b.Time).At(12, 0).AddDate(0, -months, 0)
		for j+1 < len(bars) && !market.DateOf(bars[j+1].Time).At(12, 0).After(ref) {
			j++
		}
		if j < 0 {
			out[i] = math.NaN()
			continue
		}
		out[i] = 100 * (b.Close.Rupees()/bars[j].Close.Rupees() - 1)
	}
	return out
}

// NearBottom is whether a ROC value is within ROCBand of the bottom or below it.
func (l ROCLevels) NearBottom(roc float64) bool { return roc <= l.Bottom+ROCBand }

// Hint is what a ROC value says against an index's levels: "" between them,
// where there is nothing to do.
func (l ROCLevels) Hint(roc float64) string {
	switch {
	case l.NearBottom(roc):
		return fmt.Sprintf(":large_green_circle: near bottom (%g): *buy aggressively*", l.Bottom)
	case roc >= l.Top-ROCBand:
		return fmt.Sprintf(":red_circle: near top (%g): *book profit*", l.Top)
	}
	return ""
}

// IndexROC is an index's close and its 20-month ROC, percent.
type IndexROC struct{ Close, ROC float64 }

// ROCDay is the numbers of one day's report.
type ROCDay struct {
	Date         market.Date
	Nifty, Small IndexROC
	EMA          float64 // NIFTY's daily EMA-400
}

// NewROCDay takes daily bars, oldest first, that end on the report date.
func NewROCDay(nifty, small []market.Bar) (ROCDay, error) {
	r := ROCDay{Date: market.DateOf(nifty[len(nifty)-1].Time)}
	for _, x := range []struct {
		l    ROCLevels
		bars []market.Bar
		out  *IndexROC
	}{{NiftyROC, nifty, &r.Nifty}, {SmallROC, small, &r.Small}} {
		roc := RollingROC(x.bars, ROCMonths)
		last := len(x.bars) - 1
		if math.IsNaN(roc[last]) {
			return ROCDay{}, fmt.Errorf("%s: no close %d months back", x.l.Name, ROCMonths)
		}
		*x.out = IndexROC{x.bars[last].Close.Rupees(), roc[last]}
	}
	if len(nifty) < EMADays {
		return ROCDay{}, fmt.Errorf("NIFTY: %d daily bars, EMA-%d needs more", len(nifty), EMADays)
	}
	r.EMA = indicator.EMA(nifty, EMADays)[len(nifty)-1]
	return r, nil
}

// Text is the daily message: each index's ROC and NIFTY's distance from its
// daily EMA-400, with a hint line only when there is something to do.
func (r ROCDay) Text() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "*20-month ROC, %s* (close vs the close 20 months earlier)\n", r.Date)
	for _, x := range []struct {
		l ROCLevels
		v IndexROC
	}{{NiftyROC, r.Nifty}, {SmallROC, r.Small}} {
		fmt.Fprintf(&sb, "\n*%s* %.2f  ROC *%.2f%%*\n", x.l.Name, x.v.Close, x.v.ROC)
		if h := x.l.Hint(x.v.ROC); h != "" {
			fmt.Fprintln(&sb, h)
		}
	}
	c, e := r.Nifty.Close, r.EMA
	fmt.Fprintf(&sb, "\n*NIFTY vs %d EMA* %.2f: close is %+.2f pts (%+.2f%%)\n", EMADays, e, c-e, 100*(c/e-1))
	if c < e {
		fmt.Fprintf(&sb, ":large_green_circle: close below the %d EMA: *buy aggressively*\n", EMADays)
	}
	return sb.String()
}
