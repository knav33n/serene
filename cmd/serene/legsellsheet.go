package main

import (
	"fmt"
	"math"
	"time"

	"serene/internal/cost"
	"serene/internal/gsheet"
	"serene/internal/market"
	"serene/internal/paper"
)

// The "NIFTY Leg Selling" Google Sheet: Trades has a row a leg, Daily a row a
// day, Summary the totals beside the backtest's. Column names are in full. A
// column added right of these is the user's own.
var (
	legSellTradeHeader = []string{"Trade", "Expiry", "Option", "Price at 09:30", "Sells at or below", "Status", "Sold at", "Sale price", "Stop price",
		"Closed at", "Exit price", "Exit reason", "Lots", "Quantity", "Profit before charges (₹)", "Charges (₹)", "Profit after charges (₹)",
		"Sale price the backtest assumes", "Exit price the backtest assumes"}
	legSellDayHeader = []string{"Day", "Expiry", "NIFTY when picked", "Call strike", "Put strike", "Legs sold", "Legs stopped out", "Status",
		"Profit before charges (₹)", "Charges (₹)", "Profit after charges (₹)", "Profit after charges (points)", "Running total (₹)", "Drawdown from peak (₹)"}
	legSellSumHeader = []string{"Measure", "Paper trades", "Backtest 2022–2025"}
)

func legSellTables(cfg paper.LegSellConfig, st *legSellState, costs *cost.Schedule) ([]gsheet.Table, error) {
	trades := gsheet.Table{Tab: "Trades", Header: legSellTradeHeader}
	daily := gsheet.Table{Tab: "Daily", Header: legSellDayHeader}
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
		return t.In(market.IST).Format(time.DateTime)
	}
	var days, wonDays, skipped, legs, wonLegs, stops int
	var total, peak, worstDD, points, worstPoints, expect, slip float64
	var slips int
	for _, d := range st.Days {
		if d.Skipped != "" {
			skipped++
			daily.Rows = append(daily.Rows, []any{d.Day.String(), "", "", "", "", "", "", "Skipped: " + d.Skipped, "", "", "", "", "", ""})
			continue
		}
		qty := d.Lot * d.Lots
		charge := flyCharges(costs, d.Expiry, d.Lot)
		var gross, charges float64
		sold, stopped, open := 0, 0, 0
		strike := map[market.Right]any{market.Call: "", market.Put: ""}
		for _, l := range d.Legs {
			strike[l.Right] = l.Strike
			side := map[market.Right]string{market.Call: "Call", market.Put: "Put"}[l.Right]
			status := map[string]string{paper.LegSellWaiting: "Waiting for a 3% fall", paper.LegSellOpen: "Open", paper.LegSellClosed: "Closed",
				paper.LegSellUnsold: "Not sold: never fell 3%"}[l.State]
			row := []any{d.Day.String() + " " + side, d.Expiry.String(), fmt.Sprintf("NIFTY %.0f %s", l.Strike, side), price(l.Ref), price(l.Ref * (1 - cfg.Wait)),
				status, clock(l.SoldAt), price(l.Sold), price(l.StopAt), clock(l.ExitAt), price(l.Exit), l.Reason, d.Lots, qty, "", "", "", price(l.SoldModel), price(l.ExitModel)}
			if l.State == paper.LegSellOpen || l.State == paper.LegSellClosed {
				sold++
			}
			if l.State == paper.LegSellClosed {
				g := (l.Sold - l.Exit) * float64(qty)
				in, err := charge(l.Strike, string(l.Right), "SELL", qty, l.Sold, l.SoldAt)
				if err != nil {
					return nil, err
				}
				out, err := charge(l.Strike, string(l.Right), "BUY", qty, l.Exit, l.ExitAt)
				if err != nil {
					return nil, err
				}
				row[14], row[15], row[16] = paise(g), paise(in+out), paise(g-in-out)
				gross, charges = gross+g, charges+in+out
				legs++
				expect += (g - in - out) / (l.Sold * cfg.Stop * float64(qty))
				if g-in-out > 0 {
					wonLegs++
				}
				if l.Reason == paper.LegSellStop {
					stopped++
					stops++
				}
				if l.SoldModel > 0 && l.ExitModel > 0 {
					slips++
					slip += (l.SoldModel - l.Sold) + (l.Exit - l.ExitModel)
				}
			} else if l.Working() {
				open++
			}
			trades.Rows = append(trades.Rows, row)
		}
		row := []any{d.Day.String(), d.Expiry.String(), price(d.Spot), strike[market.Call], strike[market.Put], sold, stopped, "Open", "", "", "", "", "", ""}
		if open == 0 {
			net := gross - charges
			days++
			total += net
			peak = math.Max(peak, total)
			worstDD = math.Max(worstDD, peak-total)
			p := net / float64(qty)
			points += p
			worstPoints = math.Min(worstPoints, p)
			if net > 0 {
				wonDays++
			}
			row = append(row[:7], "Closed", paise(gross), paise(charges), paise(net), paise(p), paise(total), paise(peak-total))
		}
		daily.Rows = append(daily.Rows, row)
	}
	avg := func(sum float64, n int) any {
		if n == 0 {
			return ""
		}
		return paise(sum / float64(n))
	}
	// The backtest is the 956 days of backtest101's next-expiry version, after
	// costs; its slippage is the 0.5% a fill it assumes, so not comparable here.
	sum := gsheet.Table{Tab: "Summary", Header: legSellSumHeader, Rows: [][]any{
		{"Days finished", days, 956},
		{"Days skipped", skipped, ""},
		{"Winning days (%)", avg(100*float64(wonDays), days), 62.5},
		{"Legs finished", legs, 1789},
		{"Winning legs (%)", avg(100*float64(wonLegs), legs), 45.0},
		{"Legs stopped out (%)", avg(100*float64(stops), legs), 50.5},
		{"Average profit after charges (points a day)", avg(points, days), 5.04},
		{"Worst day (points)", paise(worstPoints), -148.94},
		{"Expectancy (average result ÷ money risked to the 30% stop)", avg(expect, legs), 0.09},
		{"Profit after charges (₹)", paise(total), 434903},
		{"Maximum drawdown (₹)", paise(worstDD), 85122},
		{"Maximum drawdown (% of ₹10,00,000)", paise(100 * worstDD / cfg.Capital), 8.5},
		{"Average lost to real prices (points a leg, against the next minute's open)", avg(slip, slips), ""},
	}}
	return []gsheet.Table{trades, daily, sum}, nil
}
