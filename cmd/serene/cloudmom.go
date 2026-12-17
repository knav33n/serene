package main

import (
	"context"
	"encoding/csv"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"serene/internal/data"
	"serene/internal/market"
	"serene/internal/mcx"
)

// cmNames are the commodities CloudMomentum trades.
var cmNames = []string{"GOLDM", "SILVERM"}

// runResearchCloudMom replays CloudMomentum (aggressive) on a minute-bar
// store, as backtest101's `bt-futures run` does, to check the port.
func runResearchCloudMom(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("research cloudmom", flag.ContinueOnError)
	dir := fs.String("data", filepath.Join(os.Getenv("HOME"), "INSIGHTS/fyers/mcx"), "minute-bar store (Fyers MCX history)")
	names := fs.String("names", strings.Join(cmNames, ","), "commodities")
	warm := fs.String("warmup", "2021-09-01", "first day of bars read")
	from := fs.String("from", "2026-01-01", "first entry day")
	to := fs.String("to", "2026-11-27", "last day")
	slipTicks := fs.Float64("slip-ticks", 1, "ticks against every fill")
	trail := fs.Float64("trail", mcx.CloudMomAggressive.TrailMult, "trailing stop distance in ATR14s")
	out := fs.String("trades", "reports/cloudmom_trades.csv", "every trade")
	if err := fs.Parse(args); err != nil {
		return err
	}
	w, err := market.ParseDate(*warm)
	if err != nil {
		return err
	}
	f, err := market.ParseDate(*from)
	if err != nil {
		return err
	}
	t, err := market.ParseDate(*to)
	if err != nil {
		return err
	}
	store, err := data.Open(*dir)
	if err != nil {
		return err
	}
	defer store.Close()
	var rows [][]string
	for _, name := range strings.Split(*names, ",") {
		spec, ok := mcx.Specs[name]
		if !ok {
			return fmt.Errorf("no contract spec for %s", name)
		}
		candles, err := cmStoreCandles(ctx, store, name, w, t)
		if err != nil {
			return err
		}
		prm := mcx.CloudMomAggressive
		prm.TrailMult = *trail
		cs := mcx.NewCMContracts(candles, prm)
		ts := mcx.SimulateCM(cs, prm, f, t, *slipTicks*spec.Tick.Rupees(), spec.Multiplier)
		var net float64
		wins := 0
		for _, x := range ts {
			net += x.Gross
			if x.Gross > 0 {
				wins++
			}
			rows = append(rows, []string{name, sideWord(market.Side(x.Side)), x.Key, x.EntryT.Format("2006-01-02T15:04"),
				fmt.Sprintf("%.2f", x.Entry), x.ExitT.Format("2006-01-02T15:04"), fmt.Sprintf("%.2f", x.Exit), x.Reason,
				fmt.Sprint(x.Bars), fmt.Sprintf("%.2f", x.Gross), fmt.Sprintf("%.0f", x.SwingAtEntry)})
		}
		fmt.Printf("%s: %d trades, %d wins, gross ₹%.0f\n", name, len(ts), wins, net)
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0o755); err != nil {
		return err
	}
	fh, err := os.Create(*out)
	if err != nil {
		return err
	}
	defer fh.Close()
	cw := csv.NewWriter(fh)
	_ = cw.Write([]string{"symbol", "dir", "contract", "entry_time", "entry_px", "exit_time", "exit_px", "reason", "bars", "gross", "stop"})
	_ = cw.WriteAll(rows)
	fmt.Println("trades →", *out)
	return cw.Error()
}

// cmStoreCandles reads a store's minute bars a day at a time and resamples
// them, so a long history never sits in memory as minutes.
func cmStoreCandles(ctx context.Context, store *data.Store, name string, from, to market.Date) ([]mcx.CMCandle, error) {
	days, err := store.Days(name, from, to)
	if err != nil {
		return nil, err
	}
	var out []mcx.CMCandle
	for _, d := range days {
		b, err := store.DayBars(ctx, name, d)
		if err != nil {
			return nil, err
		}
		out = append(out, mcx.CMResample(b, mcx.CloudMomAggressive.Minutes)...)
	}
	return out, nil
}
