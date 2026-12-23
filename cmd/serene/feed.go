package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"serene/internal/auth"
	"serene/internal/fyers"
	"serene/internal/kite"
)

// marketData is what hearth's jobs read: Kite's calls, answered by Fyers
// (fyers.Feed) since the daily Zerodha login was dropped. Orders, where a job
// has a --live switch, still go to Zerodha.
type marketData interface {
	Instruments(ctx context.Context, exchange string) ([]kite.Instrument, error)
	Candles(ctx context.Context, token int64, interval string, from, to time.Time, continuous bool) ([]kite.Candle, error)
	Quotes(ctx context.Context, keys []string) (map[string]kite.Quote, error)
}

// feedLimits are one job's share of Fyers' request caps, and feedShared what
// all the jobs may send together, counted in feedRateFile: they run at once on
// one login, and Fyers blocks the account for the day once its per-minute cap
// is broken more than three times. Two jobs' bursts in one second were refused
// on 2026-12-23. The rest of Prime's 10 a second and 500 a minute is left for
// the laptop's download (3 a second).
var (
	feedLimits = fyers.Limits{Name: "hearth job", PerSecond: 5, PerMinute: 200, PerDay: 100_000}
	feedShared = fyers.Limits{Name: "hearth", PerSecond: 5, PerMinute: 300}
)

const feedRateFile = "data/fyers-rate.json"

// kiteTokenMap is the Kite instrument tokens saved at the switch, so that a
// position opened on Kite's tokens can still be priced (serene feed kitemap).
const kiteTokenMap = "data/kite-tokens.json"

// dataClient is the day's market data, from Fyers.
func dataClient(ctx context.Context) (*fyers.Feed, error) {
	tokens, err := openTokens(ctx)
	if err != nil {
		return nil, err
	}
	defer tokens.Close()
	t, err := auth.Load(ctx, tokens, "fyers")
	if err != nil {
		return nil, fmt.Errorf("%w (hearth logs in at 07:45 by itself: serene auth auto)", err)
	}
	app := os.Getenv("FYERS_APP_ID")
	if app == "" {
		return nil, errors.New("FYERS_APP_ID is not set")
	}
	lim, err := fyers.NewLimiter(feedLimits, "")
	if err != nil {
		return nil, err
	}
	if err := lim.ShareWith(feedRateFile, feedShared); err != nil {
		return nil, err
	}
	f := fyers.NewFeed(app, t.AccessToken, lim)
	if b, err := os.ReadFile(kiteTokenMap); err == nil {
		m := map[int64]string{}
		if err := json.Unmarshal(b, &m); err != nil {
			return nil, fmt.Errorf("%s: %w", kiteTokenMap, err)
		}
		f.KiteKeys = m
	}
	return f, nil
}

// runFeed is `serene feed kitemap`: run once on hearth while the Zerodha
// login still works, it saves each Kite instrument token's quote key.
func runFeed(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] != "kitemap" {
		return errors.New("usage: serene feed kitemap [--out=" + kiteTokenMap + "]")
	}
	fs := flag.NewFlagSet("feed kitemap", flag.ContinueOnError)
	out := fs.String("out", kiteTokenMap, "where to write the map")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	kc, err := kiteClient(ctx)
	if err != nil {
		return err
	}
	m := map[int64]string{}
	for _, ex := range []string{"NFO", "BFO", "MCX", "NSE", "BSE"} {
		ins, err := kc.Instruments(ctx, ex)
		if err != nil {
			return err
		}
		for _, in := range ins {
			m[in.Token] = in.Exchange + ":" + in.Symbol
		}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0o755); err != nil {
		return err
	}
	if err := writeWhole(*out, b); err != nil {
		return err
	}
	fmt.Printf("wrote %d Kite tokens to %s\n", len(m), *out)
	return nil
}
