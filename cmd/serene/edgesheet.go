package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"strings"

	"serene/internal/auth"
	"serene/internal/gsheet"
)

// The "Traders Edge" Google Sheet. A column added right of these is the
// user's own and is never written.
var (
	edgeTradeHeader = []string{"ID", "Posted at", "Stock", "Trade", "Expiry", "Max loss ₹", "Max profit ₹", "Stop loss",
		"Status", "Net P&L ₹", "Exit at", "Why"}
	edgeLegHeader = []string{"Leg", "Stock", "Option", "Posted price", "Entry", "Now / exit", "P&L ₹"}
)

func edgeSheet(ctx context.Context, keyFile, id string, trades []edgeTrade) error {
	c, err := openSheet(ctx, keyFile, id)
	if err != nil {
		return err
	}
	return c.Upsert(ctx, edgeTables(trades))
}

// openSheet signs in with GOOGLE_SHEETS_EMAIL and GOOGLE_SHEETS_KEY (hearth's
// .env) or, without them, the key file.
func openSheet(ctx context.Context, keyFile, id string) (*gsheet.Client, error) {
	if err := auth.LoadDotEnv(".env"); err != nil {
		return nil, err
	}
	key := gsheet.Key{Email: os.Getenv("GOOGLE_SHEETS_EMAIL"), Private: os.Getenv("GOOGLE_SHEETS_KEY")}
	if key.Email == "" || key.Private == "" {
		var err error
		if key, err = gsheet.ReadKey(keyFile); err != nil {
			return nil, err
		}
	}
	return gsheet.Open(ctx, key, id)
}

func edgeTables(trades []edgeTrade) []gsheet.Table {
	tt, lt := gsheet.Table{Tab: "Trades", Header: edgeTradeHeader}, gsheet.Table{Tab: "Legs", Header: edgeLegHeader}
	for i := range trades {
		t := &trades[i]
		if t.MarkedAt == "" { // no pass has priced it yet
			continue
		}
		var legs []string
		expiry := t.Expiry.String()
		for k, l := range t.Legs {
			side, n := "Buy", l.Lots
			if n < 0 {
				side, n = "Sell", -n
			}
			name := fmt.Sprintf("%s %d × %g %s", side, n, l.Strike, l.Right)
			if x := t.legExpiry(l); x != t.Expiry {
				name += " " + x.At(0, 0).Format("2 Jan")
				if !strings.Contains(expiry, x.String()) {
					expiry += ", " + x.String()
				}
			}
			legs = append(legs, name)
			now := l.Last
			if t.ClosedAt != "" {
				now = l.Exit
			}
			var posted any = "" // blank, not 0, when the post gave none
			if l.Posted != 0 {
				posted = l.Posted
			}
			lt.Rows = append(lt.Rows, []any{fmt.Sprintf("%s-%d", t.ID, k+1), t.Stock, name, posted,
				math.Round(l.Entry*100) / 100, math.Round(now*100) / 100, math.Round(l.Gross)})
		}
		loss, profit := edgePayoff(t)
		if t.MaxLoss != 0 {
			loss, profit = -t.MaxLoss, t.MaxProfit
		}
		limit := func(v float64) any {
			if math.IsInf(v, 0) {
				return "unlimited"
			}
			return math.Round(v)
		}
		status := "Open, " + t.MarkedAt
		switch t.Reason {
		case "stop":
			status = "Stopped out"
		case "posted exit":
			status = "Closed when they said"
		case "expiry":
			status = "Closed at expiry"
		}
		tt.Rows = append(tt.Rows, []any{t.ID, t.Entry, t.Stock, strings.Join(legs, ", "), expiry,
			limit(loss), limit(profit), strings.ToUpper(t.stopText()[:1]) + t.stopText()[1:], status, math.Round(t.Net), t.ClosedAt, t.Why})
	}
	return []gsheet.Table{tt, lt}
}

// edgePayoff is the paper position's worst and best result at expiry, before
// charges.
func edgePayoff(t *edgeTrade) (loss, profit float64) {
	loss, profit = math.Inf(1), math.Inf(-1)
	slope := 0.0
	xs := []float64{0}
	for _, l := range t.Legs {
		xs = append(xs, l.Strike)
		if l.Right == "CE" {
			slope += float64(l.Lots)
		}
	}
	for _, x := range xs {
		v := 0.0
		for _, l := range t.Legs {
			in := math.Max(x-l.Strike, 0)
			if l.Right == "PE" {
				in = math.Max(l.Strike-x, 0)
			}
			v += (in - l.Entry) * float64(l.Lots*t.LotSize)
		}
		loss, profit = math.Min(loss, v), math.Max(profit, v)
	}
	if slope > 0 {
		profit = math.Inf(1)
	} else if slope < 0 {
		loss = math.Inf(-1)
	}
	return loss, profit
}
