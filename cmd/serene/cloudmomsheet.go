package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"serene/internal/gsheet"
	"serene/internal/live"
	"serene/internal/market"
	"serene/internal/slack"
)

// The "Cloud momentum" Google Sheet: a tab for each commodity and timeframe,
// a row a trade, known by its entry time. An open trade's row is filled in
// when it closes. A column added right of these is the user's own.
var cmSheetHeader = []string{"Entry at", "Mode", "Contract", "Side", "Lots", "Entry", "Exit at", "Exit", "Status",
	"Gross ₹", "Charges ₹", "Net ₹"}

// cmSheetTabs names the commodities' tabs, in the sheet's order.
var cmSheetTabs = []struct{ Name, Tab string }{{"GOLDM", "Gold"}, {"SILVERM", "Silver"}}

// cmSheetTables is every trade: the closed ones of the live and paper reports
// and what the state files hold open.
func cmSheetTables(liveDir, reportsDir string, live bool) ([]gsheet.Table, error) {
	var out []gsheet.Table
	at := map[string]int{} // strategy → table
	for _, c := range cmSheetTabs {
		for _, f := range cmFrames {
			at[f.strategy(c.Name)] = len(out)
			out = append(out, gsheet.Table{Tab: c.Tab + " " + f.Label, Header: cmSheetHeader})
		}
	}
	for _, rep := range []struct{ file, mode string }{{"live_cloudmom.csv", "Live"}, {"paper_cloudmom.csv", "Paper"}} {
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
			row := []any{r["entry_time"], rep.mode, r["contract"], r["side"]}
			for _, k := range []string{"lots", "entry", "exit_time", "exit", "reason", "gross", "charges", "net"} {
				switch k {
				case "exit_time":
					row = append(row, r[k])
				case "reason":
					row = append(row, cmSheetReason(r[k]))
				default:
					v, err := strconv.ParseFloat(r[k], 64)
					if err != nil {
						return nil, fmt.Errorf("%s: %s of the %s trade: %w", path, k, r["entry_time"], err)
					}
					row = append(row, v)
				}
			}
			out[i].Rows = append(out[i].Rows, row)
		}
	}
	mode := map[bool]string{true: "Live", false: "Paper"}[live]
	for _, c := range cmSheetTabs {
		for _, f := range cmFrames {
			st, err := cmReadState(liveDir, c.Name, f)
			if err != nil {
				return nil, err
			}
			if st.Qty == 0 {
				continue
			}
			status := "Open"
			if st.Level > 0 {
				status += fmt.Sprintf(", stop ₹%.0f", st.Level)
			}
			if st.Halted != "" {
				status = "Open, halted: " + st.Halted
			}
			t := &out[at[f.strategy(c.Name)]]
			t.Rows = append(t.Rows, []any{st.EntryTime.In(market.IST).Format(time.DateTime), mode, kiteSymbol(st.Key), sideWord(sideOf(st.Qty)),
				math.Abs(float64(st.Qty)), st.Entry.Rupees(), "", "", status, "", "", ""})
		}
	}
	return out, nil
}

func cmReadState(liveDir, name string, f cmFrame) (live.CMState, error) {
	var st live.CMState
	_, err := readJSONFile(filepath.Join(liveDir, "cloudmom-"+name+f.Suffix+".json"), &st)
	return st, err
}

// cmSheetReason words a report's reason. Trades before 2026-12-16 closed on
// a candle say only "flat".
func cmSheetReason(s string) string {
	switch s {
	case "flat":
		return "Closed on a candle signal"
	case "structure":
		return "Closed beyond the opposite swing"
	case "cloud_flip":
		return "EMA 7/21 flipped"
	case "roll":
		return "Contract near expiry"
	case "trail":
		return "Trailing stop"
	case "":
		return ""
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// cmSheetSync writes the sheet when a trade has changed since the last
// write, so a failed write is tried again by the next run.
func cmSheetSync(ctx context.Context, keyFile, id, liveDir, reportsDir string, live bool) error {
	tables, err := cmSheetTables(liveDir, reportsDir, live)
	if err != nil {
		return fmt.Errorf("cloudmom sheet: %w", err)
	}
	if err := sheetSync(ctx, keyFile, id, filepath.Join(liveDir, "cloudmom-sheet.json"), tables); err != nil {
		return fmt.Errorf("cloudmom sheet: %w", err)
	}
	return nil
}

// sheetSync upserts tables unless sentFile says the sheet has them already.
func sheetSync(ctx context.Context, keyFile, id, sentFile string, tables []gsheet.Table) error {
	now, err := json.Marshal(map[string]any{"sheet": id, "tables": tables})
	if err != nil {
		return err
	}
	if was, err := os.ReadFile(sentFile); err == nil && string(was) == string(now) {
		return nil
	}
	c, err := openSheet(ctx, keyFile, id)
	if err != nil {
		return err
	}
	if err := c.Upsert(ctx, tables); err != nil {
		return err
	}
	return os.WriteFile(sentFile, now, 0o644)
}

// cmSheetAlert posts once when the sheet stops taking trades and once when
// it works again; trading goes on either way.
func cmSheetAlert(ctx context.Context, client *slack.Client, channel, path string, err error) {
	failing := fileExists(path)
	switch {
	case err != nil && !failing:
		postAlert(ctx, client, channel, fmt.Sprintf(":x: *Cloud momentum trades aren't reaching the Google Sheet:* %v\nTrading goes on; it is tried again every minute and this is posted once.", err))
		_ = os.WriteFile(path, []byte(time.Now().Format(time.RFC3339)+"\n"), 0o644)
	case err == nil && failing:
		postAlert(ctx, client, channel, ":white_check_mark: *Cloud momentum trades are in the Google Sheet again*")
		_ = os.Remove(path)
	}
}
