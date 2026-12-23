package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"serene/internal/cost"
	"serene/internal/gsheet"
	"serene/internal/market"
	"serene/internal/paper"
)

// The "Order Flow" Google Sheet: a tab for each feed and strategy, a row a
// paper trade, known by its entry time and side (a CE and a PE can be bought
// in the same second). An open trade's row gets the result when it closes. A
// column added right of these is the user's own.
var depthSheetHeader = []string{"ID", "Contract", "Qty", "Signal", "Spread ₹", "Buy ₹", "Exit at", "Sell ₹", "Status",
	"Gross ₹", "Charges ₹", "Net ₹"}

// depthSheetTabs is the sheet's tabs in order.
var depthSheetTabs = []struct{ Tab, Feed, Strategy string }{
	{"Upstox OBI", "upstox", paper.OBI}, {"Upstox OFI", "upstox", paper.OFI},
	{"Fyers OBI", "fyers", paper.OBI}, {"Fyers OFI", "fyers", paper.OFI},
	{"Upstox Breakout", "upstox", paper.Breakout}, {"Fyers Breakout", "fyers", paper.Breakout}}

var depthSheetWhy = map[string]string{"target": "Target", "stop": "Stop", "time": "Held 10 min", "flip": "Signal flipped", "eod": "Closed at 15:15"}

func depthSheetID(entry time.Time, right market.Right) string {
	return entry.In(market.IST).Format(time.DateTime) + " " + string(right)
}

// depthSheetTables is every trade: the reports' and, with a run, its day's
// open and closed ones. The day's are in the reports too after its summary.
func depthSheetTables(reports string, r *depthRun, costs *cost.Schedule) ([]gsheet.Table, error) {
	var out []gsheet.Table
	for _, tab := range depthSheetTabs {
		t := gsheet.Table{Tab: tab.Tab, Header: depthSheetHeader}
		seen := map[string]bool{}
		path := filepath.Join(reports, "paper_"+tab.Strategy+".csv")
		rows, err := readCSVMaps(path) // none when there is no file
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row["feed"] != tab.Feed {
				continue
			}
			entry, err := time.ParseInLocation(time.DateTime, row["entry"], market.IST)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
			n := map[string]float64{}
			for _, k := range []string{"lot", "signal", "spread", "buy", "sell", "gross", "charges", "net"} {
				if n[k], err = strconv.ParseFloat(row[k], 64); err != nil {
					return nil, fmt.Errorf("%s: %s of the %s trade: %w", path, k, row["entry"], err)
				}
			}
			// The leg is "NIFTY 25800 CE 2026-12-08".
			var under, strike, right, expiry string
			if _, err := fmt.Sscan(row["leg"], &under, &strike, &right, &expiry); err != nil {
				return nil, fmt.Errorf("%s: can't read the contract %q", path, row["leg"])
			}
			id := depthSheetID(entry, market.Right(right))
			seen[id] = true
			t.Rows = append(t.Rows, []any{id, row["leg"], n["lot"], n["signal"], n["spread"], n["buy"], row["exit"], n["sell"],
				depthSheetWhy[row["why"]], n["gross"], n["charges"], n["net"]})
		}
		if r != nil {
			imb := r.imbs[tab.Strategy+"/"+tab.Feed]
			for _, x := range imb.Trades {
				id := depthSheetID(x.Entry, x.Right)
				if seen[id] {
					continue
				}
				row, err := depthRow(x, r.legs, costs)
				if err != nil {
					return nil, err
				}
				t.Rows = append(t.Rows, append(depthSheetEntry(id, x), x.Exit.In(market.IST).Format(time.DateTime), x.Sell.Rupees(),
					depthSheetWhy[x.Why], row.Gross().Rupees(), row.Charges.Rupees(), row.Net().Rupees()))
			}
			for _, x := range imb.Open() {
				t.Rows = append(t.Rows, append(depthSheetEntry(depthSheetID(x.Entry, x.Right), x), "", "", "Open", "", "", ""))
			}
		}
		// The ID starts with the entry time.
		sort.SliceStable(t.Rows, func(i, j int) bool { return t.Rows[i][0].(string) < t.Rows[j][0].(string) })
		out = append(out, t)
	}
	return out, nil
}

func depthSheetEntry(id string, x paper.ImbTrade) []any {
	signal, _ := strconv.ParseFloat(strconv.FormatFloat(x.Signal, 'f', 3, 64), 64) // as the report has it
	return []any{id, x.Leg, float64(x.Lot), signal, x.Spread.Rupees(), x.Buy.Rupees()}
}

// depthSheet writes the sheet in the background, so a slow Google never holds
// up the books. A nil one writes nothing.
type depthSheet struct {
	in    chan []gsheet.Table // the newest tables not yet taken
	write func(context.Context, []gsheet.Table) error
	retry time.Duration
}

func newDepthSheet(keyFile, id, dir string) *depthSheet {
	return &depthSheet{in: make(chan []gsheet.Table, 1), retry: time.Minute,
		write: func(ctx context.Context, t []gsheet.Table) error {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
			return sheetSync(ctx, keyFile, id, filepath.Join(dir, "sheet.json"), t)
		}}
}

// update hands over the trades as they are now, replacing any not yet
// written. Only one goroutine may call it at a time.
func (s *depthSheet) update(reports string, r *depthRun, costs *cost.Schedule) {
	if s == nil {
		return
	}
	tables, err := depthSheetTables(reports, r, costs)
	if err != nil {
		fmt.Fprintln(os.Stderr, "depth: sheet:", err)
		return
	}
	select {
	case <-s.in:
	default:
	}
	s.in <- tables
}

// run writes what update hands over until ctx ends, trying a failed write
// again each minute with the newest tables.
func (s *depthSheet) run(ctx context.Context) {
	var todo []gsheet.Table
	for {
		var again <-chan time.Time
		if todo != nil {
			again = time.After(s.retry)
		}
		select {
		case <-ctx.Done():
			return
		case todo = <-s.in:
		case <-again:
		}
		if err := s.write(ctx, todo); err != nil {
			fmt.Fprintln(os.Stderr, "depth: sheet, trying again in a minute:", err)
			continue
		}
		todo = nil
	}
}

// tradeCount changes whenever a book opens or closes a trade.
func (r *depthRun) tradeCount() (n int) {
	for _, imb := range r.imbs {
		n += 2*len(imb.Trades) + len(imb.Open())
	}
	return n
}
