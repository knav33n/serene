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

// oflowSheetID is the "Order Flow Bear Spreads" Google Sheet.
const oflowSheetID = "1mBjHJjFwZmOlmyYgXdgeycb2qoQXW0CFgET2NNCS1lI"

// The sheet: Trades has a row a spread, Daily a row a day, Ranking the top
// bears each morning, Summary the measures to judge it by. A column added
// right of these is the user's own.
var (
	oflowTradeHeader = []string{"Day", "Stock", "Rank at 09:20", "Change at 09:20 (%)", "Bearish checks", "Strength (0–100)",
		"Rupee flow (₹ crore)", "Stock price at 09:20", "Expiry", "Put bought", "Put sold", "Status", "Entered at",
		"Paid for the put bought", "Got for the put sold", "Debit (₹, the most it can lose)", "Closed at",
		"Got for the put bought", "Paid for the put sold", "Exit reason", "Lots", "Quantity", "Worst while open (₹)",
		"Best while open (₹)", "Profit before charges (₹)", "Charges (₹)", "Profit after charges (₹)", "Return on the debit (%)"}
	oflowDayHeader = []string{"Day", "Stocks", "Spreads closed", "Status", "Profit before charges (₹)", "Charges (₹)",
		"Profit after charges (₹)", "Running total (₹)", "Drawdown from peak (₹)", "Notes"}
	oflowRankHeader = []string{"Day", "Rank", "Stock", "Price", "Change (%)", "Flow side", "Bearish checks", "Checks",
		"Strength (0–100)", "Rupee flow (₹ crore)", "VWAP", "Point of control", "Buy %", "Book imbalance (%)",
		"Each check (↓ bearish, ↑ bullish, · neutral)", "Traded"}
	oflowSumHeader = []string{"Measure", "Value"}
)

func oflowCharge(costs *cost.Schedule, stock string, exp market.Date, lot int64, strike float64, side market.Side, qty int64, price float64, t time.Time) (float64, error) {
	c, err := costs.Charges(market.Fill{Instrument: market.Option(market.NFO, stock, exp, market.Rupees(strike), market.Put, lot),
		Side: side, Qty: qty, Price: market.Rupees(price), Time: t, Kind: market.Traded})
	return c.Rupees(), err
}

// oflowCharges is a closed spread's four fills' charges.
func oflowCharges(costs *cost.Schedule, s *paper.OFlowSpread) (float64, error) {
	var sum float64
	for _, f := range []struct {
		strike, price float64
		side          market.Side
		t             time.Time
	}{
		{s.Long.Strike, s.Long.Entry, market.Buy, s.EnteredAt}, {s.Short.Strike, s.Short.Entry, market.Sell, s.EnteredAt},
		{s.Long.Strike, s.Long.Exit, market.Sell, s.ExitAt}, {s.Short.Strike, s.Short.Exit, market.Buy, s.ExitAt},
	} {
		c, err := oflowCharge(costs, s.Stock, s.Expiry, s.Lot, f.strike, f.side, s.Qty(), f.price, f.t)
		if err != nil {
			return 0, err
		}
		sum += c
	}
	return sum, nil
}

func oflowTables(cfg paper.OFlowConfig, st *oflowState, costs *cost.Schedule) ([]gsheet.Table, error) {
	// a day has two spreads and ten ranked stocks: day and stock, day and rank
	trades := gsheet.Table{Tab: "Trades", Header: oflowTradeHeader, Keys: 2}
	daily := gsheet.Table{Tab: "Daily", Header: oflowDayHeader}
	ranking := gsheet.Table{Tab: "Ranking", Header: oflowRankHeader, Keys: 2}
	paise := func(v float64) float64 { return math.Round(v*100) / 100 }
	price := func(v float64) any {
		if v == 0 {
			return ""
		}
		return paise(v)
	}
	clock := func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.In(market.IST).Format("15:04:05")
	}
	status := map[string]string{paper.OFlowWaiting: "Waiting for a bid and ask", paper.OFlowOpen: "Open", paper.OFlowClosed: "Closed", paper.OFlowMissed: "Not entered"}

	var ranked, skipped, closed, missed, won, wonDays, closedDays int
	var total, peak, worstDD, sumR, sumWin, sumLoss float64
	var wins, losses int
	var curve []oflowPoint
	monthly := map[string]float64{}
	var months []string
	for _, d := range st.Days {
		if d.Day.Before(cfg.Start) {
			continue
		}
		if d.Skipped != "" && len(d.Spreads) == 0 {
			skipped++
			daily.Rows = append(daily.Rows, []any{d.Day.String(), "", 0, "Skipped: " + d.Skipped, "", "", "", "", "", ""})
			continue
		}
		ranked++
		traded := map[string]bool{}
		var names []string
		var gross, charges float64
		done, open := 0, 0
		for _, s := range d.Spreads {
			traded[s.Stock] = true
			names = append(names, s.Stock)
			row := []any{d.Day.String(), s.Stock, s.Rank, s.ChgPct, fmt.Sprintf("%d of %d", s.Agree, s.Checks), s.Strength, s.FlowCr,
				price(s.Spot), s.Expiry.String(), s.Long.Symbol, s.Short.Symbol, status[s.State], clock(s.EnteredAt),
				price(s.Long.Entry), price(s.Short.Entry), "", clock(s.ExitAt), price(s.Long.Exit), price(s.Short.Exit), s.Reason,
				s.Lots, s.Qty(), "", "", "", "", "", ""}
			switch s.State {
			case paper.OFlowMissed:
				missed++
			case paper.OFlowOpen, paper.OFlowWaiting:
				open++
				if s.State == paper.OFlowOpen {
					row[15], row[22], row[23], row[24] = paise(s.Debit()), paise(s.Worst), paise(s.Best), paise(s.Mark)
				}
			case paper.OFlowClosed:
				c, err := oflowCharges(costs, s)
				if err != nil {
					return nil, err
				}
				g := s.Gross(s.Long.Exit, s.Short.Exit)
				net := g - c
				row[15], row[22], row[23], row[24], row[25], row[26] = paise(s.Debit()), paise(s.Worst), paise(s.Best), paise(g), paise(c), paise(net)
				if s.Debit() > 0 {
					r := net / s.Debit()
					row[27] = paise(100 * r)
					sumR += r
				}
				gross, charges = gross+g, charges+c
				closed++
				done++
				if net > 0 {
					won++
					wins++
					sumWin += net
				} else {
					losses++
					sumLoss += net
				}
			}
			trades.Rows = append(trades.Rows, row)
		}
		for _, r := range d.Ranking {
			yes := ""
			if traded[r.Stock] {
				yes = "Yes"
			}
			ranking.Rows = append(ranking.Rows, []any{d.Day.String(), r.Rank, r.Stock, price(r.LTP), r.ChgPct, r.Side, r.Agree, r.Checks,
				r.Strength, r.FlowCr, price(r.VWAP), price(r.POC), price(r.BuyPct), r.Imb, r.Detail, yes})
		}
		notes := strings.Join(d.Passed, "; ")
		row := []any{d.Day.String(), strings.Join(names, ", "), done, "Open", "", "", "", "", "", notes}
		if open == 0 {
			net := gross - charges
			total += net
			closedDays++
			if net > 0 {
				wonDays++
			}
			peak = math.Max(peak, total)
			curve = append(curve, oflowPoint{d.Day, total})
			mon := d.Day.String()[:7]
			if _, ok := monthly[mon]; !ok {
				months = append(months, mon)
			}
			monthly[mon] += net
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
	worstDD, ddDays, recoverDays := oflowDrawdown(curve)
	recovery, ratio := any(""), any("")
	switch {
	case worstDD == 0:
	case recoverDays < 0:
		recovery = "Not recovered yet"
	default:
		recovery = recoverDays
		if ddDays > 0 {
			ratio = paise(float64(recoverDays) / float64(ddDays))
		}
	}
	sum := gsheet.Table{Tab: "Summary", Header: oflowSumHeader, Rows: [][]any{
		{"Maximum drawdown (% of ₹1,00,000)", paise(100 * worstDD / cfg.Capital)},
		{"Maximum drawdown (₹)", paise(worstDD)},
		{"Trading days from the peak to the bottom of that drawdown", ddDays},
		{"Trading days to recover it", recovery},
		{"Recovery days ÷ drawdown days", ratio},
		{"Expectancy (₹ a spread, after charges)", avg(total, closed)},
		{"Expectancy (profit after charges ÷ debit, average)", avg(sumR, closed)},
		{"Winning spreads (%)", avg(100*float64(won), closed)},
		{"Average win (₹)", avg(sumWin, wins)},
		{"Average loss (₹)", avg(sumLoss, losses)},
		{"Profit after charges (₹)", paise(total)},
		{"Days ranked", ranked},
		{"Days finished", closedDays},
		{"Winning days (%)", avg(100*float64(wonDays), closedDays)},
		{"Days skipped", skipped},
		{"Spreads closed", closed},
		{"Spreads not entered (no bid and ask by 09:30)", missed},
		{"Rules", "09:20: F&O stocks ranked by the order-flow terminal's Strongest Flow from Kite 1-minute bars and quotes; the top 2 bearish (not down 10%+) each get a 1-lot put spread, nearest expiry after today: buy the put nearest the price, sell the next strike below. Closed 15:15 at the bid and ask. No stop, no target. Paper only."},
	}}
	for _, m := range months {
		sum.Rows = append(sum.Rows, []any{"Profit after charges in " + m + " (₹)", paise(monthly[m])})
	}
	return []gsheet.Table{trades, daily, ranking, sum}, nil
}

type oflowPoint struct {
	day   market.Date
	total float64 // running profit after charges
}

// oflowDrawdown is the deepest fall from a peak of the running total (from
// zero before the first day), the trading days from that peak to its bottom,
// and the trading days from the bottom until the total is back at the peak,
// −1 if it isn't yet.
func oflowDrawdown(curve []oflowPoint) (dd float64, ddDays, recoverDays int) {
	if len(curve) == 0 {
		return 0, 0, -1
	}
	peak, peakAt := 0.0, -1
	worstPeak, worstPeakAt, troughAt := 0.0, -1, -1
	for i, p := range curve {
		if p.total > peak {
			peak, peakAt = p.total, i
		}
		if peak-p.total > dd {
			dd, worstPeak, worstPeakAt, troughAt = peak-p.total, peak, peakAt, i
		}
	}
	if troughAt < 0 {
		return 0, 0, -1
	}
	from := curve[0].day.AddDays(-1) // the start, before the first day
	if worstPeakAt >= 0 {
		from = curve[worstPeakAt].day
	}
	ddDays, recoverDays = tradingDaysBetween(from, curve[troughAt].day), -1
	for _, p := range curve[troughAt+1:] {
		if p.total >= worstPeak {
			recoverDays = tradingDaysBetween(curve[troughAt].day, p.day)
			break
		}
	}
	return dd, ddDays, recoverDays
}

// tradingDaysBetween counts NSE trading days after a up to and including b.
func tradingDaysBetween(a, b market.Date) int {
	n := 0
	for d := a.AddDays(1); !b.Before(d); d = d.AddDays(1) {
		if market.NSETradingDay(d) {
			n++
		}
	}
	return n
}
