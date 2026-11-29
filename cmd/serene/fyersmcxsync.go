package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"serene/internal/data"
	"serene/internal/fyers"
	fyingest "serene/internal/fyers/ingest"
	"serene/internal/market"
	"serene/internal/mcx"
)

// runFyersMCXLive is `serene fyers mcxlive`: the listed MCX contracts.
func runFyersMCXLive(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("fyers mcxlive", flag.ContinueOnError)
	configPath := fs.String("config", "configs/fyers.yaml", "Fyers download config")
	names := fs.String("names", "", "MCX commodities (default: mcx in the config)")
	maxDays := fs.Int("max-days", 120, "expiries at most this many days away (0: all)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	s, err := openFyers(ctx, *configPath, true)
	if err != nil {
		return err
	}
	defer s.store.Close()
	unlock, err := lockFyersAll(s.cfg.Dir)
	if err != nil {
		return err
	}
	defer unlock()
	store, dir, err := openFyersMCX(s)
	if err != nil {
		return err
	}
	defer store.Close()
	return syncFyersMCXLive(ctx, s, store, dir, s.mcxNames(*names), *maxDays)
}

// mcxNames are the named MCX commodities, or the configured ones.
func (s *fyersSession) mcxNames(names string) []string {
	if names == "" {
		return s.cfg.MCX
	}
	var out []string
	for _, n := range strings.Split(names, ",") {
		out = append(out, strings.ToUpper(strings.TrimSpace(n)))
	}
	return out
}

func openFyersMCX(s *fyersSession) (*data.Store, string, error) {
	dir := filepath.Join(s.cfg.Dir, "mcx")
	store, err := data.Open(dir)
	return store, dir, err
}

// syncFyersMCXLive fetches each commodity's listed futures, then its listed
// options with strikes inside the band around the last 30 days' futures
// range, through the last finished MCX session.
func syncFyersMCXLive(ctx context.Context, s *fyersSession, store *data.Store, dir string, names []string, maxDays int) error {
	master, err := s.client.SymbolMaster(ctx, "MCX_COM")
	if err != nil {
		return err
	}
	now := time.Now()
	today, through := market.DateOf(now.In(market.IST)), fyingest.MCXThrough(now)
	var errs []error
	fail := func(name string, err error) error {
		if ctx.Err() != nil || errors.Is(err, fyers.ErrAuth) || errors.Is(err, fyers.ErrRateLimited) || errors.Is(err, fyers.ErrBudget) {
			return errors.Join(err, ctx.Err())
		}
		stamp("%s live: %v", name, err)
		errs = append(errs, fmt.Errorf("%s: %w", name, err))
		return nil
	}
	for _, name := range names {
		var lot int64 = 1
		if sp, ok := mcx.Specs[name]; ok {
			lot = sp.Multiplier
		}
		state := filepath.Join(dir, "fetch", name)
		futs := fyingest.MCXContracts(master, name, today, maxDays, 0, 0, lot)
		if len(futs) == 0 {
			stamp("%s live: nothing listed in the MCX symbol master", name)
			continue
		}
		if err := fyingest.FetchLive(ctx, s.ingest, store, s.client, name, filepath.Join(state, "live.json"), futs, through,
			name+" live futures", "futures"); err != nil {
			if err := fail(name, err); err != nil {
				return err
			}
			continue
		}
		if _, ok := mcxOptSteps[name]; !ok {
			continue
		}
		lo, hi, err := mcxBand(dir, name, today, s.cfg.BandPct)
		if err != nil {
			if err := fail(name, err); err != nil {
				return err
			}
			continue
		}
		opts := fyingest.MCXContracts(master, name, today, maxDays, lo, hi, lot)
		opts = slices.DeleteFunc(opts, func(lc fyingest.LiveContract) bool { return lc.Inst.Kind != market.KindOption })
		if err := fyingest.FetchLive(ctx, s.ingest, store, s.client, name, filepath.Join(state, "live-opt.json"), opts, through,
			name+" live options", fmt.Sprintf("strikes %.2f..%.2f", lo, hi)); err != nil {
			if err := fail(name, err); err != nil {
				return err
			}
		}
	}
	return errors.Join(errs...)
}

// mcxBand is the range every stored future of name traded in over the 30
// days before today, widened by pct on each side.
func mcxBand(dir, name string, today market.Date, pct float64) (lo, hi float64, err error) {
	futs, err := futureDays(dir, name)
	if err != nil {
		return 0, 0, err
	}
	since := today.AddDays(-30)
	for _, days := range futs {
		for _, fd := range days {
			if fd.day.Before(since) {
				continue
			}
			if lo == 0 || fd.low < lo {
				lo = fd.low
			}
			hi = max(hi, fd.high)
		}
	}
	if lo == 0 {
		return 0, 0, fmt.Errorf("no futures bars since %s for the strike band", since)
	}
	return lo * (1 - pct/100), hi * (1 + pct/100), nil
}

// syncFyersMCXAll brings the MCX store up to date: new expired futures, new
// expired option months, then the listed contracts. A failing step is
// logged and the rest still run; a stop, auth or rate-limit error ends it.
func syncFyersMCXAll(ctx context.Context, s *fyersSession) error {
	if len(s.cfg.MCX) == 0 {
		return nil
	}
	store, dir, err := openFyersMCX(s)
	if err != nil {
		return err
	}
	defer store.Close()
	fatal := func(err error) bool {
		return ctx.Err() != nil || errors.Is(err, fyers.ErrAuth) || errors.Is(err, fyers.ErrRateLimited) || errors.Is(err, fyers.ErrBudget)
	}
	var errs []error
	stamp("=== MCX expired futures")
	if err := syncFyersMCX(ctx, s.client, store, dir, s.cfg.MCX, fyersMCXStart); err != nil {
		if fatal(err) {
			return err
		}
		errs = append(errs, err)
	}
	var opts []string
	for _, n := range s.cfg.MCX {
		if _, ok := mcxOptSteps[n]; ok {
			opts = append(opts, n)
		}
	}
	stamp("=== MCX expired options")
	if err := syncFyersMCXOpt(ctx, s.client, store, dir, opts, fyersMCXStart, market.DateOf(time.Now().In(market.IST)), 6, s.cfg.Workers); err != nil {
		if fatal(err) {
			return err
		}
		errs = append(errs, err)
	}
	stamp("=== MCX live contracts")
	if err := syncFyersMCXLive(ctx, s, store, dir, s.cfg.MCX, 120); err != nil {
		if fatal(err) {
			return err
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}
