package main

import (
	"context"
	"errors"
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
			if l.AtPosted {
				name += " (entry at the posted price: no trade yet)"
			}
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

// The posters' own trades have a tab to themselves, apart from the paper ones.
// It comes only from the trades file, so deploy/hearth/edge.sh writes it.
const edgeTheirTab = "Their trades"

var edgeTheirHeader = []string{"ID", "Stock", "Trade", "Posted by", "Entry at", "Entry prices", "Stop loss", "Exit at",
	"Exit prices", "P&L they posted ₹", "Why they took it", "Why they closed"}

func runEdgePosted(ctx context.Context, file, key, sheet string) error {
	var trades []edgeTrade
	if ok, err := readJSONFile(file, &trades); err != nil || !ok {
		return errors.Join(err, fmt.Errorf("no trades read from %s", file))
	}
	t, err := edgeTheirTable(trades)
	if err != nil {
		return err
	}
	c, err := openSheet(ctx, key, sheet)
	if err != nil {
		return err
	}
	if err := c.Upsert(ctx, []gsheet.Table{t}); err != nil {
		return err
	}
	fmt.Printf("%s: %d trades\n", edgeTheirTab, len(t.Rows))
	return nil
}

func edgeTheirTable(trades []edgeTrade) (gsheet.Table, error) {
	tb := gsheet.Table{Tab: edgeTheirTab, Header: edgeTheirHeader}
	for i := range trades {
		t := &trades[i]
		var legs, in, out []string
		for _, l := range t.Legs {
			side, n := "Buy", l.Lots
			if n < 0 {
				side, n = "Sell", -n
			}
			legs = append(legs, fmt.Sprintf("%s %d × %g %s %s", side, n, l.Strike, l.Right, t.legExpiry(l).At(0, 0).Format("2 Jan")))
			in = append(in, fmt.Sprintf("%g", l.Posted))
		}
		stop := strings.ToUpper(t.stopText()[:1]) + t.stopText()[1:]
		exit, why, pnl := "Open", "", any("")
		if p := t.Theirs; p != nil {
			if p.Stop != "" {
				stop = p.Stop
			}
			if p.Exit != "" {
				if len(p.Prices) != 0 && len(p.Prices) != len(t.Legs) {
					return tb, fmt.Errorf("trade %s: %d exit prices for %d legs", t.ID, len(p.Prices), len(t.Legs))
				}
				exit, why = p.Exit, p.Why
				for _, x := range p.Prices {
					out = append(out, fmt.Sprintf("%g", x))
				}
				if p.PnL != nil {
					pnl = *p.PnL
				}
			}
		}
		tb.Rows = append(tb.Rows, []any{t.ID, t.Stock, strings.Join(legs, ", "), strings.TrimSuffix(t.Source, " (WhatsApp)"), t.Entry,
			strings.Join(in, " / "), stop, exit, strings.Join(out, " / "), pnl, t.Why, why})
	}
	return tb, nil
}
