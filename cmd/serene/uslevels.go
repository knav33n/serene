package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"serene/internal/alpaca"
	"serene/internal/levels"
	"serene/internal/market"
	"serene/internal/slack"
	"serene/internal/usstocks"
)

// US key levels: the levels build and watch on the most traded US stocks and
// the index ETFs, in New York time, files prefixed us- in data/levels.
//
//	us levels build  (16:40 ET): the next session's zones and a digest
//	us levels watch  (long-running, 09:20–16:05 ET on trading days): IEX
//	                 prices polled every few seconds against the zones
//	us levels show   a symbol's zones
//
// History is consolidated (SIP) bars; live prices are IEX's, the one feed a
// free plan has live. Live candles carry no volume, so the day's volume only
// counts from the next build.

const usPrefix, usTag = "us-", ":us: "

func runUSLevels(ctx context.Context, sub string, args []string) error {
	fs := flag.NewFlagSet("us levels "+sub, flag.ContinueOnError)
	cfgPath := fs.String("config", "configs/levels.yaml", "weights and thresholds")
	dir := fs.String("dir", "data/levels", "zones, alerts and state (files us-*)")
	dataDir := fs.String("data", "data/us", "the stock list and calendar copies")
	top := fs.Int("top", 250, "the most traded stocks by 20-day traded value, besides SPY, QQQ, IWM, DIA")
	minPrice := fs.Float64("min-price", 5, "last close, $")
	symbols := fs.String("symbols", "", "only these, comma-separated")
	useSlack := fs.Bool("slack", false, "post failures to SLACK_ALERT_CHANNEL; events go to the CSVs only")
	poll := fs.Duration("poll", 5*time.Second, "watch: how often IEX prices are read")
	minScore := fs.Float64("min", 0, "show: only zones scoring this or more")
	fresh := fs.Bool("fresh", false, "show: build now instead of reading the last build")
	if err := fs.Parse(reorderFlags(args)); err != nil {
		return err
	}
	c, err := loadLevelsConfig(*cfgPath)
	if err != nil {
		return err
	}
	var client *slack.Client
	var channel string
	if *useSlack {
		if client, channel, err = openSlackChannel(ctx, "SLACK_LEVELS_CHANNEL"); err != nil {
			return err
		}
	}
	fail := func(err error) error {
		if err != nil && client != nil {
			postAlert(ctx, client, channel, fmt.Sprintf(":x: *serene us levels %s failed:* %v", sub, err))
		}
		return err
	}
	switch sub {
	case "build":
		return fail(usLevelsBuild(ctx, c, *dir, *dataDir, *symbols, *top, *minPrice))
	case "watch":
		return usLevelsWatch(ctx, c, *dir, *dataDir, *symbols, *top, *minPrice, *poll, client, channel)
	case "show":
		if fs.NArg() != 1 {
			return errors.New("usage: serene us levels show SYMBOL [--min 60] [--fresh]")
		}
		return usLevelsShow(ctx, c, *dir, *dataDir, strings.ToUpper(fs.Arg(0)), *minScore, *fresh, *minPrice)
	}
	return fmt.Errorf("unknown us levels command %q", sub)
}

// usNextSession is the session levels built at now are for: today before its
// close, else the next trading day.
func usNextSession(cal *usstocks.Calendar, now time.Time) (market.Date, error) {
	d := market.DateIn(now, market.ET)
	if _, closeM, ok := cal.Hours(d); ok && now.Before(levels.US.At(d, closeM)) {
		return d, nil
	}
	next, ok := cal.Next(d)
	if !ok {
		return market.Date{}, errors.New("the calendar has no next session")
	}
	return next, nil
}

// usLevelSyms is the index ETFs and the top most traded stocks as of the
// session before forDay, or only the named ones.
func usLevelSyms(ctx context.Context, u *usEnv, forDay market.Date, now time.Time, top int, minPrice float64, only map[string]bool) ([]*levelSym, error) {
	last, ok := u.cal.Prev(forDay)
	if !ok {
		return nil, errors.New("the calendar has no session before " + forDay.String())
	}
	from, _ := u.cal.Back(last, 25)
	liq, _, _, err := u.universe(ctx, last, from, now, minPrice, 1e6)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, ix := range usIndices {
		if len(only) == 0 || only[ix] {
			names = append(names, ix)
		}
	}
	for i, s := range liq {
		if len(only) == 0 && i >= top {
			break
		}
		if len(only) == 0 || only[s.Symbol] {
			names = append(names, s.Symbol)
		}
	}
	if len(names) == 0 {
		return nil, errors.New("no symbols to watch")
	}
	return usSyms(names), nil
}

// usSyms are levelSyms for names, the index ETFs first; their tokens are only
// keys for the watcher.
func usSyms(names []string) []*levelSym {
	isIx := map[string]bool{}
	for _, ix := range usIndices {
		isIx[ix] = true
	}
	sort.SliceStable(names, func(i, j int) bool {
		if isIx[names[i]] != isIx[names[j]] {
			return isIx[names[i]]
		}
		return names[i] < names[j]
	})
	out := make([]*levelSym, len(names))
	for i, n := range names {
		out[i] = &levelSym{Name: n, Token: int64(i + 1), Index: isIx[n]}
	}
	return out
}

func toLevelBars(bs []alpaca.Bar) []levels.Bar {
	out := make([]levels.Bar, 0, len(bs))
	for _, b := range bs {
		if b.Low > 0 {
			out = append(out, levels.Bar{Time: b.T, Open: b.Open, High: b.High, Low: b.Low, Close: b.Close, Volume: b.Volume})
		}
	}
	return out
}

// usLoadHistory fills each symbol's input for the session forDay with SIP
// bars completed by now (less the free plan's delay): daily for ~550
// sessions, 15m for 62, and 1h, built from 30m bars aligned to 09:30, for a
// year. Regular hours only; Alpaca's bars are split- and dividend-adjusted.
// Intraday bars come through the cache in data/us/bars: the first build
// takes ~30 minutes, later ones a few.
func usLoadHistory(ctx context.Context, u *usEnv, syms []*levelSym, forDay market.Date, now time.Time) error {
	sess := levels.US
	for0 := sess.At(forDay, 0)
	end := now.Add(-alpaca.SIPDelay)
	dFrom, _ := u.cal.Back(forDay, 550)
	m15From, _ := u.cal.Back(forDay, 62)
	h1From, _ := u.cal.Back(forDay, 252)
	cache := &usstocks.BarCache{AC: u.ac, Dir: filepath.Join(u.dir, "bars"), Keep: regularHours,
		Log: func(f string, a ...any) { fmt.Fprintf(os.Stderr, "us levels: "+f+"\n", a...) }}
	const chunk = 40 // symbols per round, to bound memory
	for i := 0; i < len(syms); i += chunk {
		part := syms[i:min(i+chunk, len(syms))]
		names := make([]string, len(part))
		for k, s := range part {
			names[k] = s.Name
		}
		daily, err := u.ac.Bars(ctx, alpaca.BarsRequest{Symbols: names, Timeframe: "1Day", Start: sess.At(dFrom, 0), End: minTime(for0, end)})
		if err != nil {
			return err
		}
		m15, err := cache.Get(ctx, names, "15Min", sess.At(m15From, 0), end)
		if err != nil {
			return err
		}
		m30, err := cache.Get(ctx, names, "30Min", sess.At(h1From, 0), end)
		if err != nil {
			return err
		}
		for _, s := range part {
			in := levels.Input{Symbol: s.Name, For: forDay, Session: &levels.US}
			in.M15 = completed(sess.Resample(toLevelBars(m15[s.Name]), 15*time.Minute), 15*time.Minute, end)
			in.H1 = completed(sess.Resample(toLevelBars(m30[s.Name]), time.Hour), time.Hour, end)
			var d []levels.Bar
			for _, b := range toLevelBars(daily[s.Name]) {
				if b.Time = sess.Midnight(b.Time); b.Time.Before(for0) {
					d = append(d, b)
				}
			}
			var lastDay time.Time
			if len(d) > 0 {
				lastDay = d[len(d)-1].Time
			}
			for _, b := range sess.Daily(in.M15) {
				if b.Time.After(lastDay) && b.Time.Before(for0) {
					d = append(d, b)
				}
			}
			in.D = d
			switch {
			case len(in.M15) > 0:
				in.Last = in.M15[len(in.M15)-1].Close
			case len(d) > 0:
				in.Last = d[len(d)-1].Close
			}
			s.In = in
		}
		fmt.Fprintf(os.Stderr, "us levels: history of %d/%d symbols\n", min(i+chunk, len(syms)), len(syms))
	}
	return nil
}

// regularHours keeps intraday bars starting 09:30–16:00 New York time.
func regularHours(b alpaca.Bar) bool {
	t := b.T.In(market.ET)
	m := t.Hour()*60 + t.Minute()
	return m >= levels.US.Open && m < levels.US.Close
}

// completed keeps bars of length d that ended by end (the last of a session
// may be cut short by the close, which only makes it end sooner).
func completed(bars []levels.Bar, d time.Duration, end time.Time) []levels.Bar {
	for len(bars) > 0 {
		b := bars[len(bars)-1]
		_, e := levels.US.Bucket(b.Time, d)
		if !e.After(end) {
			break
		}
		bars = bars[:len(bars)-1]
	}
	return bars
}

func usLevelsBuild(ctx context.Context, c levels.Config, dir, dataDir, symbols string, top int, minPrice float64) error {
	u, err := openUS(ctx, dataDir)
	if err != nil {
		return err
	}
	now := time.Now().In(market.ET)
	forDay, err := usNextSession(u.cal, now)
	if err != nil {
		return err
	}
	syms, err := usLevelSyms(ctx, u, forDay, now, top, minPrice, symbolSet(symbols))
	if err != nil {
		return err
	}
	if err := usLoadHistory(ctx, u, syms, forDay, now); err != nil {
		return err
	}
	prev, prevPath := latestZones(dir, usPrefix, forDay)
	zf, changes := buildAll(syms, prev, c, now)
	if len(zf) == 0 {
		return errors.New("no symbol had enough history")
	}
	csvPath := filepath.Join(dir, usPrefix+forDay.String()+"-zones.csv")
	if err := writeZonesCSV(csvPath, forDay, zf, now); err != nil {
		return err
	}
	if symbols == "" {
		if err := writeJSONFile(filepath.Join(dir, usPrefix+"zones-"+forDay.String()+".json"), zf); err != nil {
			return err
		}
	}
	if err := appendChangesCSV(filepath.Join(dir, usPrefix+forDay.String()+"-changes.csv"), now, changes); err != nil {
		return err
	}
	text := buildDigest(forDay, zf, changes, prevPath != "", c, usTag, usPrefix)
	fmt.Println("wrote", csvPath)
	fmt.Print(text)
	return nil
}

// usLevelsWatch runs every US trading day from 10 minutes before the open to
// 5 minutes after the close.
func usLevelsWatch(ctx context.Context, c levels.Config, dir, dataDir, symbols string, top int, minPrice float64, poll time.Duration,
	client *slack.Client, channel string) error {
	alerted := ""
	for {
		err := usWatchDay(ctx, c, dir, dataDir, symbols, top, minPrice, poll, client != nil)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "us levels watch:", err)
			if d := market.DateIn(time.Now(), market.ET).String(); client != nil && alerted != d {
				alerted = d
				postAlert(ctx, client, channel, fmt.Sprintf(":x: *serene us levels watch:* %v\nIt retries every minute; this is said once a day.", err))
			}
		}
		if err := sleepCtx(ctx, time.Minute); err != nil {
			return err
		}
	}
}

// usWatchDay watches today's session if one is on or about to be, and
// returns at once otherwise.
func usWatchDay(ctx context.Context, c levels.Config, dir, dataDir, symbols string, top int, minPrice float64, poll time.Duration,
	quiet bool) error {
	u, err := openUS(ctx, dataDir)
	if err != nil {
		return err
	}
	now := time.Now().In(market.ET)
	d := market.DateIn(now, market.ET)
	openM, closeM, ok := u.cal.Hours(d)
	if !ok {
		return nil
	}
	sess := levels.US
	open, end := sess.At(d, openM), sess.At(d, closeM).Add(5*time.Minute)
	if now.Before(open.Add(-10*time.Minute)) || !now.Before(end) {
		return nil
	}
	// The build's symbols, so the watch follows what the digest told of.
	var syms []*levelSym
	var built zonesFile
	if symbols == "" {
		if ok, err := readJSONFile(filepath.Join(dir, usPrefix+"zones-"+d.String()+".json"), &built); err == nil && ok && len(built) > 0 {
			names := make([]string, 0, len(built))
			for n := range built {
				names = append(names, n)
			}
			syms = usSyms(names)
		}
	}
	if syms == nil {
		if syms, err = usLevelSyms(ctx, u, d, now, top, minPrice, symbolSet(symbols)); err != nil {
			return err
		}
	}
	if err := usLoadHistory(ctx, u, syms, d, now); err != nil {
		return err
	}
	var prev zonesFile
	for _, name := range []string{usPrefix + "zones-live-" + d.String() + ".json", usPrefix + "zones-" + d.String() + ".json"} {
		if ok, err := readJSONFile(filepath.Join(dir, name), &prev); err == nil && ok {
			break
		}
	}
	zf, _ := buildAll(syms, prev, c, now)
	sectors := map[string]string{}
	stocks, warn, err := usstocks.Stocks(ctx, u.dir)
	if err != nil {
		warn = "alerts go without sectors: " + err.Error()
	}
	if warn != "" {
		fmt.Fprintln(os.Stderr, "us levels:", warn)
	}
	for _, s := range stocks {
		sectors[s.Symbol] = s.Sector
	}
	w := &levelsWatcher{sess: sess, index: "SPY", sectors: sectors, prefix: usPrefix, tag: usTag, cfg: c, dir: dir, day: d, byToken: map[int64]*liveSym{}, quiet: quiet}
	if err := w.start(syms, zf, now); err != nil {
		return err
	}
	defer w.flush(time.Now().In(market.ET))
	names := make([]string, len(w.syms))
	for i, s := range w.syms {
		names[i] = s.Name
	}
	seen := map[string]time.Time{}
	failing := 0
	tick := time.NewTicker(poll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
		now := time.Now().In(market.ET)
		if !now.Before(end) {
			return nil
		}
		snaps, err := u.ac.Snapshots(ctx, names, alpaca.IEX)
		if err != nil {
			if failing++; failing == 60 {
				return fmt.Errorf("IEX snapshots failing for %s: %w", time.Duration(failing)*poll, err)
			}
			fmt.Fprintln(os.Stderr, "us levels watch:", err)
			continue
		}
		failing = 0
		for _, s := range w.syms {
			tr := snaps[s.Name].LatestTrade
			// Pre-market prints are not the session's.
			if tr == nil || tr.Price <= 0 || tr.T.Before(open) || !tr.T.After(seen[s.Name]) {
				continue
			}
			seen[s.Name] = tr.T
			w.onTick(s.Token, tr.Price, 0, now)
		}
		w.flush(now)
	}
}

func usLevelsShow(ctx context.Context, c levels.Config, dir, dataDir, sym string, minScore float64, fresh bool, minPrice float64) error {
	now := time.Now().In(market.ET)
	var e zonesEntry
	found := false
	if !fresh {
		files, _ := filepath.Glob(filepath.Join(dir, usPrefix+"zones-*.json"))
		sort.Slice(files, func(i, j int) bool { return fileMtime(files[i]).After(fileMtime(files[j])) })
		for _, f := range files {
			var zf zonesFile
			if ok, err := readJSONFile(f, &zf); err == nil && ok {
				if e, found = zf[sym]; found {
					fmt.Println("from", filepath.Base(f))
					break
				}
			}
		}
	}
	if !found {
		u, err := openUS(ctx, dataDir)
		if err != nil {
			return err
		}
		forDay, err := usNextSession(u.cal, now)
		if err != nil {
			return err
		}
		syms := usSyms([]string{sym})
		if err := usLoadHistory(ctx, u, syms, forDay, now); err != nil {
			return err
		}
		zf, _ := buildAll(syms, nil, c, now)
		if e, found = zf[sym]; !found {
			return fmt.Errorf("%s: too little history", sym)
		}
	}
	printZones(sym, e, minScore)
	return nil
}

func fileMtime(p string) time.Time {
	info, err := os.Stat(p)
	if err != nil {
		return time.Time{}
	}
	return info.ModTime()
}
