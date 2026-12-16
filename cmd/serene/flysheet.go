package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"time"

	"serene/internal/gsheet"
	"serene/internal/market"
	"serene/internal/paper"
)

// The "We Trade" Google Sheet's tabs for the two paper books, a row a spread.
// Its Telegram tab, the channel's own trades, is written by hand with
// ~/INSIGHTS/wetrade/scripts/sheet.py.
var flySheetHeader = []string{"ID", "Expiry", "Trade", "Lots", "In", "Out", "Sold at", "Hedge bought at",
	"Sold leg exit", "Hedge exit", "P&L ₹", "Day net ₹ (after charges)", "Note"}

// flySheet writes every finished day in liveDir, so a day that failed is
// picked up by the next.
func flySheet(ctx context.Context, keyFile, id, liveDir string) error {
	files, err := filepath.Glob(filepath.Join(liveDir, "ironfly-*.json"))
	if err != nil {
		return err
	}
	sort.Strings(files)
	rules, plain := gsheet.Table{Tab: "Rules", Header: flySheetHeader}, gsheet.Table{Tab: "Plain fly", Header: flySheetHeader}
	for _, f := range files {
		var st flyDay
		if _, err := readJSONFile(f, &st); err != nil {
			return err
		}
		if !st.Reported {
			continue
		}
		for _, x := range []struct {
			t *gsheet.Table
			b *paper.FlyBook
		}{{&rules, &st.Rules}, {&plain, &st.Plain}} {
			rows, err := flySheetRows(&st, x.b)
			if err != nil {
				return fmt.Errorf("%s: %w", f, err)
			}
			x.t.Rows = append(x.t.Rows, rows...)
		}
	}
	if len(rules.Rows) == 0 {
		return nil
	}
	c, err := openSheet(ctx, keyFile, id)
	if err != nil {
		return err
	}
	return c.Upsert(ctx, []gsheet.Table{rules, plain})
}

// flySheetOnce writes the sheet once today's results are in.
func flySheetOnce(ctx context.Context, keyFile, id, liveDir string) error {
	path := flyPath(liveDir, market.DateOf(time.Now().In(market.IST)))
	var st flyDay
	if ok, err := readJSONFile(path, &st); err != nil || !ok || !st.Reported || st.Sheeted {
		return err
	}
	if err := flySheet(ctx, keyFile, id, liveDir); err != nil {
		return fmt.Errorf("We Trade sheet: %w", err)
	}
	st.Sheeted = true
	return writeJSONFile(path, st)
}

// flySheetRows pairs a closed book's fills, which come as a sold leg then its
// hedge, into spreads in the order they were closed.
func flySheetRows(st *flyDay, b *paper.FlyBook) ([][]any, error) {
	if len(b.Fills)%2 != 0 {
		return nil, errors.New("an odd number of fills")
	}
	type pair struct{ s, h paper.FlyFill }
	paise := func(v float64) float64 { return math.Round(v*100) / 100 }
	var open []pair
	var rows [][]any
	for i := 0; i < len(b.Fills); i += 2 {
		p := pair{b.Fills[i], b.Fills[i+1]}
		if p.s.Right != p.h.Right || p.s.Qty != -p.h.Qty {
			return nil, fmt.Errorf("%s and %s aren't a spread", p.s, p.h)
		}
		if p.s.Qty < 0 {
			open = append(open, p)
			continue
		}
		k := 0
		for k < len(open) && (open[k].s.Strike != p.s.Strike || open[k].h.Strike != p.h.Strike || open[k].s.Right != p.s.Right) {
			k++
		}
		if k == len(open) {
			return nil, fmt.Errorf("%s closes nothing", p.s)
		}
		o := open[k]
		open = append(open[:k], open[k+1:]...)
		note := map[string]string{"entry": "Iron fly", "adjust": "Flipped"}[o.s.Why] + "; " +
			map[string]string{"adjust": "adjusted", "stop": "day stop", "exit": "15:00 exit"}[p.s.Why]
		hm := func(f paper.FlyFill) string { return f.Time.In(market.IST).Format("15:04") }
		rows = append(rows, []any{fmt.Sprintf("%s-%d", st.Day, len(rows)+1), st.Expiry.String(),
			fmt.Sprintf("Sell %.0f %s, buy %.0f %s", o.s.Strike, o.s.Right, o.h.Strike, o.h.Right), paper.DefaultFly().Lots,
			hm(o.s), hm(p.s), o.s.Price, o.h.Price, p.s.Price, p.h.Price,
			paise((o.s.Price - o.h.Price - p.s.Price + p.h.Price) * float64(p.s.Qty)), "", note})
	}
	if len(open) > 0 || len(rows) == 0 {
		return nil, errors.New("the book isn't closed")
	}
	rows[len(rows)-1][11] = paise(b.Net())
	return rows, nil
}
