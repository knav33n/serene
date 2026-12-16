package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"slices"
	"time"

	"serene/internal/gsheet"
	"serene/internal/market"
	"serene/internal/regime"
	"serene/internal/usstocks"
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
	return s.do(ctx, func(c *gsheet.Client) error { return c.Upsert(ctx, tables) })
}

// writeNear52 adds the day's sector rows and, for the latest day, makes the
// Stocks tab its list. recs is the day's CSV, header first.
func (s daySheet) writeNear52(ctx context.Context, d market.Date, recs [][]string, sectors []string, latest bool) error {
	return s.do(ctx, func(c *gsheet.Client) error {
		if err := c.Upsert(ctx, sectorTables(d, recs, sectors)); err != nil || !latest {
			return err
		}
		return c.Replace(ctx, stocksTable(d, recs))
	})
}

func (s daySheet) do(ctx context.Context, write func(*gsheet.Client) error) error {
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
			err = write(c)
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

// The columns of the Sector counts tabs. They are fixed, so a day is never
// written under another sector's name: a sector that isn't here counts under
// "Other / none", with the stocks that have none.
var (
	nseSectors = []string{"Automobile and Auto Components", "Capital Goods", "Chemicals", "Construction", "Construction Materials",
		"Consumer Durables", "Consumer Services", "Diversified", "Fast Moving Consumer Goods", "Financial Services", "Forest Materials",
		"Healthcare", "Information Technology", "Media Entertainment & Publication", "Metals & Mining", "Oil Gas & Consumable Fuels",
		"Power", "Realty", "Services", "Telecommunication", "Textiles", "Utilities"}
	usSectors = []string{usstocks.CommSvc, usstocks.ConsDisc, usstocks.ConsStaples, usstocks.Energy, usstocks.Financials,
		usstocks.HealthCare, usstocks.Industrials, usstocks.InfoTech, usstocks.Materials, usstocks.RealEstate, usstocks.Utilities}
)

// sectorTables is a day's sectors: the leading five in words, and how many
// stocks each has.
func sectorTables(d market.Date, recs [][]string, sectors []string) []gsheet.Table {
	named, cols := map[string]int{}, make([]int, len(sectors)+1)
	for _, r := range recs[1:] {
		if r[1] != "" {
			named[r[1]]++
		}
		i := slices.Index(sectors, r[1])
		if i < 0 {
			i = len(sectors)
		}
		cols[i]++
	}
	header := append(append([]string{"Date", "All stocks"}, sectors...), "Other / none")
	row := []any{d.String(), len(recs) - 1}
	for _, n := range cols {
		row = append(row, n)
	}
	return []gsheet.Table{
		{Tab: "Leading sectors", Header: []string{"Date", "Leading sectors"}, Rows: [][]any{{d.String(), leadingSectors(named, 5)}}},
		{Tab: "Sector counts", Header: header, Rows: [][]any{row}},
	}
}

// stocksTable is the day's list, biggest company first.
func stocksTable(d market.Date, recs [][]string) gsheet.Table {
	t := gsheet.Table{Tab: "Stocks", Header: []string{"Stock", "Name", "Sector", "Market cap", "As of"}}
	for _, r := range recs[1:] {
		t.Rows = append(t.Rows, []any{r[0], r[3], r[1], r[2], d.String()})
	}
	return t
}
