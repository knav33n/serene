package main

import (
	"fmt"
	"math"
	"strings"
	"time"

	"serene/internal/cost"
	"serene/internal/gsheet"
	"serene/internal/market"
	"serene/internal/paper"
)

// expMomSheetID is the "Expiry Momentum (paper)" Google Sheet.
const expMomSheetID = "1f-C0_7hAlCUKVjTdExuadTCR1cQ8o6Khx2oNr6FuN4E"

// The sheet: Trades has a row a trade, Daily a row an index's expiry day,
// Summary the measures to judge it by. A column added right of these is the
// user's own.
var (
	momTradeHeader = []string{"Day", "Index", "Trade", "Option", "Status", "Signal at", "Rise in 5 minutes (%)", "Price at the signal",
		"Index at the signal", "Bought at", "Paid (ask)", "Bid then", "Paid above the signal price (%)", "Quantity on offer at that ask",
		"Lots", "Quantity", "Premium (₹)", "Highest after", "Lowest after", "Closed at", "Got (bid)", "Stop or trail level",
		"Got below that level (%)", "Exit reason", "Minutes held", "Profit before charges (₹)", "Charges (₹)", "Profit after charges (₹)",
		"Return after charges (%)"}
	momDayHeader = []string{"Day", "Index", "Trades closed", "Status", "Profit before charges (₹)", "Charges (₹)",
		"Profit after charges (₹)", "Running total (₹)", "Drawdown from peak (₹)", "Notes"}
	momSumHeader = []string{"Measure", "Value"}
)

// momCharges is a closed trade's two fills' charges.
func momCharges(costs *cost.Schedule, d *momDayState, t *paper.MomTrade) (float64, error) {
	ex := market.NFO
	if d.Index == "SENSEX" {
		ex = market.BFO
	}
	in := market.Option(ex, d.Index, d.Day, market.Rupees(t.Signal.Strike), t.Signal.Right, d.Lot)
	var sum float64
	for _, f := range []market.Fill{
		{Instrument: in, Side: market.Buy, Qty: t.Qty, Price: market.Rupees(t.Entry), Time: t.EnteredAt, Kind: market.Traded},
		{Instrument: in, Side: market.Sell, Qty: t.Qty, Price: market.Rupees(t.Exit), Time: t.ExitAt, Kind: market.Traded},
	} {
		c, err := costs.Charges(f)
		if err != nil {
			return 0, err
		}
		sum += c.Rupees()
	}
	return sum, nil
}

func momTables(cfg paper.MomConfig, st *momState, costs *cost.Schedule) ([]gsheet.Table, error) {
	trades := gsheet.Table{Tab: "Trades", Header: momTradeHeader, Keys: 3}
	daily := gsheet.Table{Tab: "Daily", Header: momDayHeader, Keys: 2}
	paise := func(v float64) float64 { return math.Round(v*100) / 100 }
	clock := func(t time.Time) string { return t.In(market.IST).Format("15:04:05") }

	var rets []float64
	var total, peak, sumWin, sumLoss, sumSlipIn, sumSlipOut float64
	var wins, stops, lost, days, small int
	var curve []oflowPoint
	by := map[string][]float64{}
	for _, d := range st.Days {
		var gross, charges float64
		closed, open := 0, false
		for _, t := range d.Trades {
			sigEnd := d.Day.At(9, 15).Add(time.Duration(t.Signal.Minute+1) * time.Minute)
			slipIn := (t.Entry/t.Signal.Price - 1) * 100
			row := []any{d.Day.String(), d.Index, t.N, t.Symbol, "Open", clock(sigEnd), paise(t.Signal.Move), paise(t.Signal.Price),
				paise(t.Signal.Spot), clock(t.EnteredAt), paise(t.Entry), paise(t.EntryBid), paise(slipIn), t.AskQty,
				t.Lots, t.Qty, paise(t.Entry * float64(t.Qty)), paise(t.High), paise(t.Low), "", "", "", "", "", "", "", "", "", ""}
			switch {
			case t.Lost:
				row[4] = "Not counted: the feed was down"
				lost++
			case t.Open():
				open = true
			default:
				c, err := momCharges(costs, d, t)
				if err != nil {
					return nil, err
				}
				g := t.Gross()
				ret := (g - c) / (t.Entry * float64(t.Qty)) * 100
				row[4], row[19], row[20], row[23], row[24] = "Closed", clock(t.ExitAt), paise(t.Exit), t.Reason, paise(t.ExitAt.Sub(t.EnteredAt).Minutes())
				if t.Level > 0 {
					slip := (1 - t.Exit/t.Level) * 100
					row[21], row[22] = paise(t.Level), paise(slip)
					sumSlipOut += slip
					stops++
				}
				row[25], row[26], row[27], row[28] = paise(g), paise(c), paise(g-c), paise(ret)
				gross, charges = gross+g, charges+c
				closed++
				rets = append(rets, ret)
				by[d.Index] = append(by[d.Index], ret)
				sumSlipIn += slipIn
				if t.AskQty < t.Qty {
					small++
				}
				if g-c > 0 {
					wins++
					sumWin += g - c
				} else {
					sumLoss += g - c
				}
			}
			trades.Rows = append(trades.Rows, row)
		}
		row := []any{d.Day.String(), d.Index, closed, "Open", "", "", "", "", "", strings.Join(d.Notes, "; ")}
		if d.Done && !open {
			net := gross - charges
			total += net
			peak = math.Max(peak, total)
			days++
			curve = append(curve, oflowPoint{d.Day, total})
			row[3], row[4], row[5], row[6], row[7], row[8] = "Closed", paise(gross), paise(charges), paise(net), paise(total), paise(peak-total)
		}
		daily.Rows = append(daily.Rows, row)
	}
	avg := func(sum float64, n int) any {
		if n == 0 {
			return ""
		}
		return paise(sum / float64(n))
	}
	mean, t := momMean(rets)
	tstat := any("")
	if len(rets) > 1 {
		tstat = paise(t)
	}
	dd, ddDays, back := oflowDrawdown(curve)
	recovery, ratio := any(""), any("")
	switch {
	case dd == 0:
	case back < 0:
		recovery = "Not recovered yet"
	default:
		recovery = back
		if ddDays > 0 {
			ratio = paise(float64(back) / float64(ddDays))
		}
	}
	verdict := fmt.Sprintf("Not yet: %d of %d trades", len(rets), cfg.Judge)
	if len(rets) >= cfg.Judge {
		// judged once, on the first Judge trades
		m, ts := momMean(rets[:cfg.Judge])
		verdict = fmt.Sprintf("Failed: %+.2f%% a trade, t %.1f, drawdown %.1f%%", m, ts, 100*dd/cfg.Capital)
		if m > 0 && ts >= 2 && dd < 0.1*cfg.Capital {
			verdict = fmt.Sprintf("Passed: %+.2f%% a trade, t %.1f, drawdown %.1f%%", m, ts, 100*dd/cfg.Capital)
		}
	}
	sum := gsheet.Table{Tab: "Summary", Header: momSumHeader, Rows: [][]any{
		{"Verdict", verdict},
		{"Maximum drawdown (% of ₹16,00,000)", paise(100 * dd / cfg.Capital)},
		{"Maximum drawdown (₹)", paise(dd)},
		{"Trading days from the peak to the bottom of that drawdown", ddDays},
		{"Trading days to recover it", recovery},
		{"Recovery days ÷ drawdown days", ratio},
		{"Average return a trade after charges (%)", avg(mean*float64(len(rets)), len(rets))},
		{"How sure that is (t; 2 or more to pass)", tstat},
		{"Expectancy (₹ a trade, after charges)", avg(sumWin+sumLoss, len(rets))},
		{"Winning trades (%)", avg(100*float64(wins), len(rets))},
		{"Average win (₹)", avg(sumWin, wins)},
		{"Average loss (₹)", avg(sumLoss, len(rets)-wins)},
		{"Profit after charges (₹)", paise(total)},
		{"Trades closed", len(rets)},
		{"Trades not counted (feed down)", lost},
		{"Expiry days finished (each index's)", days},
	}}
	for _, x := range momIndices {
		m, _ := momMean(by[x.Name])
		sum.Rows = append(sum.Rows, []any{x.Name + ": average return a trade (%)", avg(m*float64(len(by[x.Name])), len(by[x.Name]))},
			[]any{x.Name + ": trades", len(by[x.Name])})
	}
	sum.Rows = append(sum.Rows,
		[]any{"Paid above the signal price, average (%)", avg(sumSlipIn, len(rets))},
		[]any{"Got below the stop or trail level, average (%)", avg(sumSlipOut, stops)},
		[]any{"Trades larger than the quantity on offer at the ask", small},
		[]any{"Backtest 2022–25, average a trade (%)", "+1.4 with each bar's high and low taken against it, +4.5 taken for it; gone at 1% slippage each side"},
		[]any{"To pass", fmt.Sprintf("After %d trades, judged once: average return above zero with t of 2 or more, and drawdown under 10%%", cfg.Judge)},
		[]any{"Rules", "NIFTY and SENSEX, on their expiry days. A second after each minute from 09:21 to 15:01: buy the first out-of-the-money call or put if its price is up more than 20% in 5 minutes and is ₹5 or more, at the ask, about ₹1 lakh in whole lots. One trade at a time and the first two a day in each index. Sold at the bid: 10% below the entry; once 2.2% up, 3% below the highest price; or at 15:20. Paper only."})
	return []gsheet.Table{trades, daily, sum}, nil
}

// momMean is the average and its t.
func momMean(v []float64) (mean, t float64) {
	if len(v) == 0 {
		return 0, 0
	}
	for _, x := range v {
		mean += x
	}
	mean /= float64(len(v))
	var ss float64
	for _, x := range v {
		ss += (x - mean) * (x - mean)
	}
	if len(v) < 2 || ss == 0 {
		return mean, 0
	}
	return mean, mean / math.Sqrt(ss/float64(len(v)-1)/float64(len(v)))
}
