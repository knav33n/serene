package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"serene/internal/gsheet"
	"serene/internal/live"
)

// The "Index STBT" Google Sheet: a tab for each index, a row a straddle,
// known by its entry day. An open straddle's row follows its legs and gets
// the result when it closes. A column added right of these is the user's own.
var stbtSheetHeader = []string{"Entry day", "Expiry", "Mode", "Strike", "Qty", "Spot", "CE sold → bought", "PE sold → bought", "Status",
	"Gross ₹", "Charges ₹", "Net ₹"}

// stbtSheetTables is every straddle: the closed ones of the live and paper
// reports and what the state files hold open.
func stbtSheetTables(liveDir, reportsDir string, isLive bool) ([]gsheet.Table, error) {
	rules := []live.STBTRules{live.NiftySTBT, live.SensexSTBT}
	var out []gsheet.Table
	at := map[string]int{} // strategy → table
	for i, r := range rules {
		at[r.Name] = i
		out = append(out, gsheet.Table{Tab: r.Index, Header: stbtSheetHeader})
	}
	for _, rep := range []struct{ file, mode string }{{"live_stbt.csv", "Live"}, {"paper_stbt.csv", "Paper"}} {
		path := filepath.Join(reportsDir, rep.file)
		rows, err := readCSVMaps(path) // none when there is no file
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			i, ok := at[r["strategy"]]
			if !ok {
				return nil, fmt.Errorf("%s: no tab for %q", path, r["strategy"])
			}
			var n [5]float64
			for j, k := range []string{"lot", "spot", "gross", "charges", "net"} {
				if n[j], err = strconv.ParseFloat(r[k], 64); err != nil {
					return nil, fmt.Errorf("%s: %s of the %s straddle: %w", path, k, r["entry_day"], err)
				}
			}
			strike, legs, err := stbtSheetLegs(r["trades"])
			if err != nil {
				return nil, fmt.Errorf("%s: the %s straddle: %w", path, r["entry_day"], err)
			}
			status := "Closed"
			if r["trades"] == "" {
				status = "Nothing sold"
			}
			out[i].Rows = append(out[i].Rows, []any{r["entry_day"], r["expiry"], rep.mode, strike, n[0], n[1], legs["CE"], legs["PE"], status, n[2], n[3], n[4]})
		}
	}
	for i, r := range rules {
		var st stbtState
		if _, err := readJSONFile(filepath.Join(liveDir, "stbt-"+strings.ToLower(r.Index)+".json"), &st); err != nil {
			return nil, err
		}
		if !st.Active {
			continue
		}
		var strike any = ""
		var now []string
		legs := map[string]string{}
		for _, l := range st.Legs {
			strike = l.Strike
			var ts []string
			for _, t := range l.Trades {
				ts = append(ts, stbtSheetTrade(fmt.Sprintf("₹%.2f→₹%.2f", t.Entry, t.Exit), t.Reason))
			}
			switch l.State {
			case live.LegOpen:
				ts = append(ts, fmt.Sprintf("₹%.2f→", l.Entry))
				now = append(now, fmt.Sprintf("%s short, stop ₹%.2f", l.Right, l.Stop))
			case live.LegWait, live.LegRecost:
				now = append(now, fmt.Sprintf("%s waits to sell at ₹%.2f", l.Right, l.Trig))
			default:
				now = append(now, l.Right+" done")
			}
			legs[l.Right] = strings.Join(ts, "\n")
		}
		status := "Open: " + strings.Join(now, "; ")
		if st.Halted != "" {
			status = "Open, halted: " + st.Halted
		}
		mode := map[bool]string{true: "Live", false: "Paper"}[isLive]
		out[i].Rows = append(out[i].Rows, []any{st.EntryDay.String(), st.Expiry.String(), mode, strike, float64(st.Lot), st.Spot,
			legs["CE"], legs["PE"], status, "", "", ""})
	}
	return out, nil
}

// stbtSheetLegs splits a report's trades, as stbtClosed writes them
// ("25750 CE ₹98.75→₹141.70 (sl) | …"), into the strike and each leg's cell.
func stbtSheetLegs(trades string) (strike any, legs map[string]string, err error) {
	strike, legs = "", map[string]string{}
	if trades == "" {
		return strike, legs, nil
	}
	for _, t := range strings.Split(trades, " | ") {
		f := strings.SplitN(t, " ", 4)
		if len(f) != 4 || (f[1] != "CE" && f[1] != "PE") {
			return nil, nil, fmt.Errorf("can't read the trade %q", t)
		}
		k, err := strconv.ParseFloat(f[0], 64)
		if err != nil {
			return nil, nil, fmt.Errorf("can't read the trade %q", t)
		}
		strike = k
		if legs[f[1]] != "" {
			legs[f[1]] += "\n"
		}
		legs[f[1]] += stbtSheetTrade(f[2], strings.Trim(f[3], "()"))
	}
	return strike, legs, nil
}

func stbtSheetTrade(prices, reason string) string {
	if reason == "sl" {
		reason = "stop"
	}
	return prices + " " + reason
}

// stbtSheetSync writes the sheet when a straddle has changed since the last
// write, so a failed write is tried again by the next run.
func stbtSheetSync(ctx context.Context, keyFile, id, liveDir, reportsDir string, isLive bool) error {
	tables, err := stbtSheetTables(liveDir, reportsDir, isLive)
	if err != nil {
		return err
	}
	return sheetSync(ctx, keyFile, id, filepath.Join(liveDir, "stbt-sheet.json"), tables)
}
