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

// runMarketROC posts NIFTY's and Smallcap 100's 20-month rolling ROC and
// NIFTY's distance from its 400-day EMA. On hearth it runs at 16:00 from
// Kite's daily candles, since NSE's close file lands near midnight.
func runMarketROC(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("market roc", flag.ContinueOnError)
	useSlack := fs.Bool("slack", false, "post to SLACK_ROC_CHANNEL, failures to SLACK_ALERT_CHANNEL")
	date := fs.String("date", "", "report date, default today")
	store := fs.String("store", "", "read closes from this data/market directory instead of Kite")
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
	text, err := marketROC(ctx, d, *store)
	if !*useSlack {
		if err == nil {
			fmt.Print(text)
		}
		return err
	}
	client, channel, serr := openSlackChannel(ctx, "SLACK_ROC_CHANNEL")
	if serr != nil {
		return errors.Join(err, serr)
	}
	if err != nil {
		postAlert(ctx, client, channel, fmt.Sprintf(":x: *serene market roc failed:* %v", err))
		return err
	}
	return client.Post(ctx, channel, text)
}

func marketROC(ctx context.Context, d market.Date, storeDir string) (string, error) {
	var load func(i int) ([]market.Bar, error)
	if storeDir != "" {
		store, err := data.Open(storeDir)
		if err != nil {
			return "", err
		}
		defer store.Close()
		rows, err := store.IndexDays(ctx, market.Date{Year: 2000, Month: 1, Day: 1}, d)
		if err != nil {
			return "", err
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
		kc, err := kiteClient(ctx)
		if err != nil {
			return "", err
		}
		ins, err := kc.Instruments(ctx, "NSE")
		if err != nil {
			return "", err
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
			return "", err
		}
		if len(bars) == 0 || market.DateOf(bars[len(bars)-1].Time) != d {
			return "", fmt.Errorf("%s has no close for %s yet", rocIndices[i].store, d)
		}
		all[i] = bars
	}
	return regime.ROCReport(all[0], all[1])
}
