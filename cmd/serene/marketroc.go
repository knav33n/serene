package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"time"

	"serene/internal/data"
	"serene/internal/kite"
	"serene/internal/market"
	"serene/internal/regime"
)

// Kite's symbols for the two indices of the ROC report, and the names they
// have in data/market.
var rocIndices = []struct{ kite, store string }{
	{"NIFTY 50", "Nifty 50"},
	{"NIFTY SMLCAP 100", "NIFTY Smallcap 100"},
}

// runMarketROC adds NIFTY's and Smallcap 100's 20-month rolling ROC and
// NIFTY's distance from its 400-day EMA to the MSTRM India Google Sheet. It
// posts them to Slack only when NIFTY's ROC is near its bottom. On hearth it runs at 16:00 from
// Kite's daily candles, since NSE's close file lands near midnight.
func runMarketROC(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("market roc", flag.ContinueOnError)
	useSlack := fs.Bool("slack", false, "write the sheet, post to SLACK_ROC_CHANNEL when NIFTY's ROC is near its bottom, failures to SLACK_ALERT_CHANNEL")
	date := fs.String("date", "", "report date, default today")
	store := fs.String("store", "", "read closes from this data/market directory instead of Kite")
	sheet := daySheetFlags(fs, mstrmIndiaSheet)
	if err := fs.Parse(args); err != nil {
		return err
	}
	d := market.DateOf(time.Now())
	if *date != "" {
		var err error
		if d, err = market.ParseDate(*date); err != nil {
			return err
		}
	}
	if !market.NSETradingDay(d) {
		fmt.Println(d, "is not a trading day")
		return nil
	}
	days, err := marketROC(ctx, d, *store)
	if !*useSlack || *sheet.only {
		if err != nil {
			return err
		}
		fmt.Print(days[len(days)-1].Text())
		if *sheet.only {
			return sheet.write(ctx, rocTables(days))
		}
		return nil
	}
	client, channel, serr := openSlackChannel(ctx, "SLACK_ROC_CHANNEL")
	if serr != nil {
		return errors.Join(err, serr)
	}
	if err != nil {
		postAlert(ctx, client, channel, fmt.Sprintf(":x: *serene market roc failed:* %v", err))
		return err
	}
	if r := days[len(days)-1]; regime.NiftyROC.NearBottom(r.Nifty.ROC) {
		err = client.Post(ctx, channel, r.Text())
	}
	if serr := sheet.write(ctx, rocTables(days)); serr != nil {
		postAlert(ctx, client, channel, fmt.Sprintf(":x: *serene market roc: %s isn't in the sheet:* %v", d, serr))
		err = errors.Join(err, serr)
	}
	return err
}

// rocDays is how many trading days each run writes to the sheet. At 16:00
// Kite's candle of the day still ends on the last trade, not NSE's official
// close (25939.25 against 25900.60 on 2026-12-15), so the next runs put the
// day right. They also fill in a missed one.
const rocDays = 5

// marketROC is the last rocDays trading days up to d, oldest first.
func marketROC(ctx context.Context, d market.Date, storeDir string) ([]regime.ROCDay, error) {
	var load func(i int) ([]market.Bar, error)
	if storeDir != "" {
		store, err := data.Open(storeDir)
		if err != nil {
			return nil, err
		}
		defer store.Close()
		rows, err := store.IndexDays(ctx, market.Date{Year: 2000, Month: 1, Day: 1}, d)
		if err != nil {
			return nil, err
		}
		load = func(i int) ([]market.Bar, error) {
			var bars []market.Bar
			for _, r := range rows {
				if r.Name == rocIndices[i].store {
					bars = append(bars, market.Bar{Key: r.Name, Timeframe: market.Daily, Time: r.Date.At(9, 15), Close: r.Close})
				}
			}
			return bars, nil
		}
	} else {
		kc, err := dataClient(ctx)
		if err != nil {
			return nil, err
		}
		ins, err := kc.Instruments(ctx, "NSE")
		if err != nil {
			return nil, err
		}
		load = func(i int) ([]market.Bar, error) {
			tok := int64(0)
			for _, in := range ins {
				if in.Symbol == rocIndices[i].kite && in.Segment == "INDICES" {
					tok = in.Token
				}
			}
			if tok == 0 {
				return nil, fmt.Errorf("Kite has no NSE index %q", rocIndices[i].kite)
			}
			cs, err := kc.Candles(ctx, tok, "day", d.At(0, 0).Add(-kite.DaySpan+24*time.Hour), d.At(23, 59), false)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", rocIndices[i].kite, err)
			}
			bars := make([]market.Bar, len(cs))
			for j, c := range cs {
				bars[j] = market.Bar{Key: rocIndices[i].kite, Timeframe: market.Daily, Time: c.Time, Close: market.Rupees(c.Close)}
			}
			return bars, nil
		}
	}
	var all [2][]market.Bar
	for i := range rocIndices {
		bars, err := load(i)
		if err != nil {
			return nil, err
		}
		if len(bars) == 0 || market.DateOf(bars[len(bars)-1].Time) != d {
			return nil, fmt.Errorf("%s has no close for %s yet", rocIndices[i].store, d)
		}
		all[i] = bars
	}
	var out []regime.ROCDay
	for k := rocDays - 1; k >= 0; k-- {
		n, s := len(all[0])-k, len(all[1])-k
		if n < 1 || s < 1 || market.DateOf(all[0][n-1].Time) != market.DateOf(all[1][s-1].Time) {
			return nil, fmt.Errorf("the two indices' last %d days don't match", rocDays)
		}
		r, err := regime.NewROCDay(all[0][:n], all[1][:s])
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, nil
}
