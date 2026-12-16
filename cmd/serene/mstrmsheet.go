package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"time"

	"serene/internal/gsheet"
	"serene/internal/market"
	"serene/internal/regime"
)

// The "MSTRM India" and "MSTRM US" Google Sheets: a row a day, known by its
// date. A column added right of these is the user's own and is never written.
const (
	mstrmIndiaSheet = "1H4LBcoRxW4DHqT-dJTas0eQ0wOyOdAx2IIwPnGu82-k"
	mstrmUSSheet    = "1unAlZjE9jDHimEZTC6E6EsASmDb4MrpUp355tLbFL6Y"
)

// daySheet is the flags of a command that adds its day's row to a sheet.
type daySheet struct {
	id, key *string
	only    *bool
}

func daySheetFlags(fs *flag.FlagSet, id string) daySheet {
	return daySheet{
		id:   fs.String("sheet", id, "Google Sheet for the day's row, written with --slack; empty for none"),
		key:  fs.String("sheet-key", "secrets/google-sheets.json", "the service account's key file, when .env has no GOOGLE_SHEETS_KEY"),
		only: fs.Bool("sheet-only", false, "write the day's row to the sheet and post nothing (with --date, fills in a missed day)"),
	}
}

// write adds the day's rows, or writes over them if they are there. These
// commands run once a day, so it tries three times.
func (s daySheet) write(ctx context.Context, tables []gsheet.Table) error {
	if *s.id == "" {
		if *s.only {
			return errors.New("--sheet-only needs a --sheet")
		}
		return nil
	}
	var err error
	for try := range 3 {
		if try > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(10 * time.Second):
			}
		}
		var c *gsheet.Client
		if c, err = openSheet(ctx, *s.key, *s.id); err == nil {
			err = c.Upsert(ctx, tables)
		}
		if err == nil {
			return nil
		}
	}
	return fmt.Errorf("google sheet: %w", err)
}

// rocTables is the ROC report's rows: NIFTY with its 400 EMA on one tab,
// Smallcap 100 on another.
func rocTables(days []regime.ROCDay) []gsheet.Table {
	paise := func(v float64) float64 { return math.Round(v*100) / 100 }
	out := []gsheet.Table{
		{Tab: "NIFTY 50", Header: []string{"Date", "Close", "20-month ROC %", "400 EMA", "Close vs EMA, pts", "Close vs EMA %"}},
		{Tab: "Smallcap 100", Header: []string{"Date", "Close", "20-month ROC %"}},
	}
	for _, r := range days {
		day := r.Date.String()
		out[0].Rows = append(out[0].Rows, []any{day, paise(r.Nifty.Close), paise(r.Nifty.ROC), paise(r.EMA),
			paise(r.Nifty.Close - r.EMA), paise(100 * (r.Nifty.Close/r.EMA - 1))})
		out[1].Rows = append(out[1].Rows, []any{day, paise(r.Small.Close), paise(r.Small.ROC)})
	}
	return out
}

func sectorTables(d market.Date, leading string) []gsheet.Table {
	return []gsheet.Table{{Tab: "Leading sectors", Header: []string{"Date", "Leading sectors"}, Rows: [][]any{{d.String(), leading}}}}
}
