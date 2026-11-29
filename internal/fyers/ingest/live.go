package ingest

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"serene/internal/data"
	"serene/internal/fobhav"
	"serene/internal/fyers"
	oldingest "serene/internal/ingest"
	"serene/internal/market"
)

// LiveRecord is the resume state of an underlying's unexpired contracts:
// each ticker's last fully fetched day. A contract that has since expired is
// dropped from it; Backfill then refetches its whole life from the expired
// service, and the store's dedupe keeps one copy of each bar.
type LiveRecord struct {
	Through map[string]string `json:"through"`
}

// LiveOptions limits which live contracts are fetched.
type LiveOptions struct {
	// MaxDays keeps expiries at most this many days away; 0 keeps them all.
	MaxDays int
}

// Live fetches the 1-minute bars, with OI, of an underlying's unexpired
// options (strikes inside the band around the last 30 days' spot) and
// futures, as listed in the symbol master, through the last finished
// session. It resumes from each contract's last fetched day.
func Live(ctx context.Context, cfg Config, store *data.Store, c *fyers.Client, u fyers.Underlying, master []fyers.MasterRow, opt LiveOptions) error {
	today := cfg.today()
	through := today
	if now := cfg.now().In(market.IST); now.Before(today.At(15, 35)) {
		through = today.AddDays(-1) // today's session isn't over
	}
	bs, _, err := fobhav.Load(cfg.Dir, u.Exch())
	if err != nil {
		return err
	}
	closes, err := bandCloses(cfg, u, bs)
	if err != nil {
		return err
	}
	lo, hi, err := oldingest.StrikeBand(closes, today, cfg.BandPct)
	if err != nil {
		return fmt.Errorf("%s live: %w", u.Name, err)
	}

	var cands []LiveContract
	skipped := 0
	for _, r := range master {
		if r.Underlying != u.Exch() || r.Expiry.Before(today) || r.LotSize <= 0 {
			continue
		}
		if opt.MaxDays > 0 && today.AddDays(opt.MaxDays).Before(r.Expiry) {
			continue
		}
		inst, err := fyers.ParseContract(r.Ticker, u, r.Expiry)
		if err != nil {
			skipped++
			continue
		}
		if inst.Kind == market.KindOption {
			if s := inst.Strike.Rupees(); s < lo || s > hi {
				continue
			}
		}
		inst.LotSize = r.LotSize
		cands = append(cands, LiveContract{Ticker: r.Ticker, Inst: inst})
	}
	if skipped > 0 {
		cfg.Log("%s live: %d symbol master tickers not understood", u.Name, skipped)
	}
	label := fmt.Sprintf("%s live", u.Name)
	return FetchLive(ctx, cfg, store, c, u.Name, filepath.Join(stateDir(cfg, u), "live.json"), cands, through,
		label, fmt.Sprintf("strikes %.0f..%.0f", lo, hi))
}

// LiveContract is a listed contract to fetch.
type LiveContract struct {
	Ticker string
	Inst   market.Instrument
}

// FetchLive fetches the minute bars of listed contracts through `through`
// into store under name, resuming from the state file at path: each
// contract's last fetched day. Contracts no longer passed (expired) drop out
// of the state.
func FetchLive(ctx context.Context, cfg Config, store *data.Store, c *fyers.Client, name, path string,
	cands []LiveContract, through market.Date, label, note string) error {
	type job struct {
		ticker string
		inst   market.Instrument
		from   market.Date // zero: the contract's whole history
	}
	rec := LiveRecord{}
	if _, err := readJSON(path, &rec); err != nil {
		return err
	}
	if rec.Through == nil {
		rec.Through = map[string]string{}
	}
	var jobs []job
	keep := map[string]string{}
	expiries := map[market.Date]bool{}
	for _, lc := range cands {
		j := job{ticker: lc.Ticker, inst: lc.Inst}
		if t, ok := rec.Through[lc.Ticker]; ok {
			d, err := market.ParseDate(t)
			if err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			keep[lc.Ticker] = t
			if !d.Before(through) {
				continue
			}
			j.from = d.AddDays(1)
		}
		expiries[lc.Inst.Expiry] = true
		jobs = append(jobs, j)
	}
	rec.Through = keep // expired tickers drop out
	if len(jobs) == 0 {
		cfg.Log("%s: up to date through %s", label, through)
		return writeJSON(path, rec)
	}
	sort.Slice(jobs, func(i, k int) bool {
		if jobs[i].inst.Expiry != jobs[k].inst.Expiry {
			return jobs[i].inst.Expiry.Before(jobs[k].inst.Expiry)
		}
		return jobs[i].ticker < jobs[k].ticker
	})
	cfg.Log("%s: %d contracts over %d expiries, %s, through %s", label, len(jobs), len(expiries), note, through)

	// Bars go to the store in batches, so a stop loses at most one batch.
	const batch = 40
	var instruments []market.Instrument
	total := 0
	for start := 0; start < len(jobs); start += batch {
		part := jobs[start:min(start+batch, len(jobs))]
		barsOf := make([][]market.Bar, len(part))
		errs := make([]error, len(part))
		next := make(chan int)
		var wg sync.WaitGroup
		for range max(cfg.Workers, 1) {
			wg.Go(func() {
				for i := range next {
					cs, err := liveHistory(ctx, c, part[i].ticker, part[i].from, through)
					if err != nil {
						errs[i] = fmt.Errorf("%s: %w", part[i].ticker, err)
						continue
					}
					barsOf[i], _ = toBars(part[i].inst.Key(), cs)
				}
			})
		}
		for i := range part {
			if ctx.Err() != nil {
				break
			}
			next <- i
		}
		close(next)
		wg.Wait()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var bars []market.Bar
		var failed []error
		for i, j := range part {
			if errs[i] != nil {
				failed = append(failed, errs[i])
				continue
			}
			bars = append(bars, barsOf[i]...)
			if len(barsOf[i]) > 0 {
				instruments = append(instruments, j.inst)
			}
		}
		if err := store.PutBars(ctx, name, bars); err != nil {
			return err
		}
		for i, j := range part {
			if errs[i] == nil {
				rec.Through[j.ticker] = through.String()
			}
		}
		if err := writeJSON(path, rec); err != nil {
			return err
		}
		total += len(bars)
		cfg.Log("%s: %d/%d contracts, %d bars; %d requests today", label, min(start+batch, len(jobs)),
			len(jobs), total, c.Limiter.Usage().Requests)
		if len(failed) > 0 {
			return errors.Join(failed...)
		}
	}
	if len(instruments) > 0 {
		if err := store.PutContracts(ctx, name, instruments); err != nil {
			return err
		}
	}
	return nil
}

// MCXThrough is the last finished MCX session at now: MCX trades to 23:55.
func MCXThrough(now time.Time) market.Date {
	now = now.In(market.IST)
	today := market.DateOf(now)
	if now.Before(today.At(23, 56)) {
		return today.AddDays(-1)
	}
	return today
}

// MCXContracts are an MCX commodity's listed contracts in the symbol master:
// every future, and the options with strikes in [lo, hi] (lo == hi == 0
// keeps no options), expiring within maxDays (0: any). MCX tickers aren't
// parsed: the master's own expiry, strike and right are used, and the option
// lot is the commodity's multiplier (Fyers lists MCX lots as 1).
func MCXContracts(master []fyers.MasterRow, name string, today market.Date, maxDays int, lo, hi float64, lot int64) []LiveContract {
	var out []LiveContract
	for _, r := range master {
		if r.Underlying != name || r.Expiry.Before(today) {
			continue
		}
		if maxDays > 0 && today.AddDays(maxDays).Before(r.Expiry) {
			continue
		}
		switch market.Right(r.Right) {
		case market.Call, market.Put:
			if r.Strike < lo || r.Strike > hi || r.Strike <= 0 {
				continue
			}
			strike := market.Paise(math.Round(r.Strike * 100))
			out = append(out, LiveContract{Ticker: r.Ticker, Inst: market.Option(market.MCX, name, r.Expiry, strike, market.Right(r.Right), lot)})
		default:
			if !strings.HasSuffix(r.Ticker, "FUT") {
				continue
			}
			out = append(out, LiveContract{Ticker: r.Ticker, Inst: market.Instrument{Exchange: market.MCX, Kind: market.KindFuture,
				Underlying: name, Expiry: r.Expiry, LotSize: lot}})
		}
	}
	return out
}

// liveHistory reads a listed contract's minute bars over [from, to]. With no
// from it walks back from `to` in 100-day windows until one holds nothing
// from its first days, as contractHistory does for expired contracts.
func liveHistory(ctx context.Context, c *fyers.Client, ticker string, from, to market.Date) ([]fyers.Candle, error) {
	if !from.IsZero() {
		cs, err := c.ContractHistory(ctx, ticker, fyers.Minute, from, to)
		if errors.Is(err, fyers.ErrNoData) {
			return nil, nil
		}
		return cs, err
	}
	var out []fyers.Candle
	for end := to; ; {
		start := end.AddDays(-(fyers.MaxIntradayDays - 1))
		cs, err := c.ContractHistory(ctx, ticker, fyers.Minute, start, end)
		if errors.Is(err, fyers.ErrNoData) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		out = append(cs, out...)
		if len(cs) == 0 || start.AddDays(5).Before(market.DateOf(cs[0].Time)) || start.Before(to.AddDays(-lookback)) {
			return out, nil
		}
		end = start.AddDays(-1)
	}
}

// MasterFor is the symbol master segment an underlying's contracts are in.
func MasterFor(u fyers.Underlying) string {
	if u.Derivatives() == market.BFO {
		return "BSE_FO"
	}
	return "NSE_FO"
}
