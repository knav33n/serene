package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"serene/internal/alpaca"
	"serene/internal/auth"
	"serene/internal/market"
	"serene/internal/scan"
	"serene/internal/usstocks"
)

// US stocks (user, 2026-12-13): the NSE stock screens run on liquid US
// stocks too, from Alpaca's free data (SIP bars once 15 minutes old, IEX
// prices live), Nasdaq's stock list for market caps and GICS sectors (the
// sector SPDRs' holdings, then Nasdaq's industry; see usstocks). They post to
// the same Slack channels as the NSE ones, marked US. Signals only.
//
//	us scan open   (10:02 ET): open = low/high held 15 min, breakouts + volume shockers so far
//	us scan close  (16:20 ET): closed at the day's high, breakouts + volume shockers on the day
//	us near52      (16:30 ET): stocks within 5% of their 52-week high, CSV
//	us levels build/watch/show: key-level zones on the most traded stocks
//
// Times are New York's, so the timers follow US daylight saving.

// usIndices stand in for the indices: ETFs, as Alpaca has no index data.
var usIndices = []string{"SPY", "QQQ", "IWM", "DIA"}

// usEnv is what every US command needs.
type usEnv struct {
	ac  *alpaca.Client
	cal *usstocks.Calendar
	dir string // data/us: the stock list and calendar copies
}

func openUS(ctx context.Context, dir string) (*usEnv, error) {
	if err := auth.LoadDotEnv(".env"); err != nil {
		return nil, err
	}
	ac, err := alpaca.FromEnv()
	if err != nil {
		return nil, err
	}
	cal, err := usstocks.LoadCalendar(ctx, ac, dir, time.Now())
	if err != nil {
		return nil, err
	}
	return &usEnv{ac: ac, cal: cal, dir: dir}, nil
}

// dailyEnd is the end for daily bars through session last: just before
// the midnight after it, or as late as a free plan may ask for SIP data.
func dailyEnd(last market.Date, now time.Time) time.Time {
	end := last.AddDays(1).AtIn(market.ET, 0, 0).Add(-time.Second) // Alpaca's end is inclusive
	if lim := now.Add(-alpaca.SIPDelay); lim.Before(end) {
		end = lim
	}
	return end
}

// universe is the liquid stocks as of session last, and the daily bars from
// session `from` through last of them and of the index ETFs. Each stock's
// bars end on last; one that didn't trade that day is left out.
func (u *usEnv) universe(ctx context.Context, last, from market.Date, now time.Time, minPrice, minTurnover float64) ([]usstocks.Liquid, map[string][]alpaca.Bar, string, error) {
	stocks, warn, err := usstocks.Stocks(ctx, u.dir)
	if err != nil {
		return nil, nil, "", err
	}
	cands := usstocks.Candidates(stocks, minPrice, minTurnover)
	syms := append(usstocks.Symbols(cands), usIndices...)
	daily, err := u.ac.Bars(ctx, alpaca.BarsRequest{Symbols: syms, Timeframe: "1Day",
		Start: from.AtIn(market.ET, 0, 0), End: dailyEnd(last, now)})
	if err != nil {
		return nil, nil, "", err
	}
	for s, bs := range daily {
		if len(bs) == 0 || market.DateIn(bs[len(bs)-1].T, market.ET) != last {
			delete(daily, s)
		}
	}
	for _, ix := range usIndices {
		if _, ok := daily[ix]; !ok {
			return nil, nil, "", fmt.Errorf("no %s daily bar on %s: Alpaca's SIP bars are not in yet", ix, last)
		}
	}
	liq := usstocks.Screen(cands, daily, minPrice, minTurnover)
	if len(liq) < 100 {
		return nil, nil, "", fmt.Errorf("only %d liquid US stocks on %s", len(liq), last)
	}
	return liq, daily, warn, nil
}

// usDay is one session's bar built from intraday bars.
type usDay struct {
	open, high, low, close, volume float64
	ok                             bool
}

// sessionBars sums each symbol's tf bars from start (inclusive) to end
// (exclusive), regular hours only.
func (u *usEnv) sessionBars(ctx context.Context, syms []string, tf string, start, end time.Time) (map[string]usDay, error) {
	bars, err := u.ac.Bars(ctx, alpaca.BarsRequest{Symbols: syms, Timeframe: tf, Start: start, End: end.Add(-time.Second)})
	if err != nil {
		return nil, err
	}
	out := map[string]usDay{}
	for s, bs := range bars {
		var d usDay
		for _, b := range bs {
			if b.T.Before(start) || !b.T.Before(end) || b.Low <= 0 {
				continue
			}
			if !d.ok {
				d = usDay{open: b.Open, high: b.High, low: b.Low, ok: true}
			}
			d.high, d.low, d.close = max(d.high, b.High), min(d.low, b.Low), b.Close
			d.volume += b.Volume
		}
		if d.ok {
			out[s] = d
		}
	}
	return out, nil
}

// dayBars is each symbol's daily bar of day, asked for up to end.
func (u *usEnv) dayBars(ctx context.Context, syms []string, day market.Date, end time.Time) (map[string]usDay, error) {
	bars, err := u.ac.Bars(ctx, alpaca.BarsRequest{Symbols: syms, Timeframe: "1Day", Start: day.AtIn(market.ET, 0, 0), End: end})
	if err != nil {
		return nil, err
	}
	out := map[string]usDay{}
	for s, bs := range bars {
		for _, b := range bs {
			if market.DateIn(b.T, market.ET) == day && b.Low > 0 {
				out[s] = usDay{open: b.Open, high: b.High, low: b.Low, close: b.Close, volume: b.Volume, ok: true}
			}
		}
	}
	return out, nil
}

func runUS(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: serene us scan open|close | us near52 | us levels build|watch|show")
	}
	switch args[0] {
	case "scan":
		if len(args) < 2 || (args[1] != "open" && args[1] != "close") {
			return errors.New("usage: serene us scan open|close")
		}
		return runUSScan(ctx, args[1], args[2:])
	case "near52":
		return runUSNear52(ctx, args[1:])
	case "levels":
		if len(args) < 2 {
			return errors.New("usage: serene us levels build|watch|show")
		}
		return runUSLevels(ctx, args[1], args[2:])
	}
	return fmt.Errorf("unknown us command %q", args[0])
}

// runUSScan is the NSE scan's US twin, posting to SLACK_SCAN_CHANNEL.
//
//	open  (10:02 ET): the first 16 minutes' bars, so the open has held as
//	      the day's low or high for 15 minutes; SIP bars are 15 minutes late.
//	close (16:20 ET): the session's bars to the close.
func runUSScan(ctx context.Context, mode string, args []string) error {
	fs := flag.NewFlagSet("us scan "+mode, flag.ContinueOnError)
	dir := fs.String("data", "data/us", "the stock list and calendar copies")
	useSlack := fs.Bool("slack", false, "post to SLACK_SCAN_CHANNEL, failures to SLACK_ALERT_CHANNEL")
	minM := fs.Float64("min-turnover", 50, "20-day average traded value, $ million")
	minPrice := fs.Float64("min-price", 5, "last close, $")
	top := fs.Int("top", 25, "most names listed per screen")
	csvDir := fs.String("csv", "data/scans", "every hit goes to DIR/<date>-us-<mode>.csv (`serene scan pull` copies them here)")
	peakPct := fs.Float64("peak-pct", 0.2, "close: closed within this % of the day's high")
	at := fs.String("at", "", `run as of a past New York time, "2026-12-11 10:02"`)
	if err := fs.Parse(args); err != nil {
		return err
	}
	now := time.Now().In(market.ET)
	if *at != "" {
		t, err := time.ParseInLocation("2006-01-02 15:04", *at, market.ET)
		if err != nil {
			return fmt.Errorf("--at: %w", err)
		}
		now = t
	}
	text, rows, now, err := usScan(ctx, mode, *dir, *minPrice, *minM*1e6, *peakPct/100, *top, now)
	if err == nil && text == "" {
		return nil // not a trading day
	}
	if err == nil {
		var path string
		if path, err = writeScanCSVAs(*csvDir, now.Format(time.DateOnly)+"-us-"+mode+".csv", "turnover_musd", rows); err == nil {
			fmt.Println("wrote", path)
		}
	}
	if !*useSlack {
		if err == nil {
			fmt.Print(text)
		}
		return err
	}
	client, channel, serr := openSlackChannel(ctx, "SLACK_SCAN_CHANNEL")
	if serr != nil {
		return errors.Join(err, serr)
	}
	if err != nil {
		postAlert(ctx, client, channel, fmt.Sprintf(":x: *serene us scan %s failed:* %v", mode, err))
		return err
	}
	return client.Post(ctx, channel, text)
}

func usScan(ctx context.Context, mode, dir string, minPrice, minTurnover, peak float64, top int, now time.Time) (string, [][]string, time.Time, error) {
	u, err := openUS(ctx, dir)
	if err != nil {
		return "", nil, now, err
	}
	today := market.DateIn(now, market.ET)
	openM, closeM, ok := u.cal.Hours(today)
	if !ok {
		fmt.Println(today, "is not a US trading day")
		return "", nil, now, nil
	}
	prev, ok := u.cal.Prev(today)
	if !ok {
		return "", nil, now, errors.New("the calendar has no session before today")
	}
	from, _ := u.cal.Back(prev, 140)
	liq, daily, warn, err := u.universe(ctx, prev, from, now, minPrice, minTurnover)
	if err != nil {
		return "", nil, now, err
	}
	// Today's bars: the first 16 minutes from 1-minute bars, or the day's
	// bar, whose close is the closing auction's and whose volume has the
	// auction's and the extended hours' in it, as the history's does.
	start := today.AtIn(market.ET, openM/60, openM%60)
	end := start.Add(16 * time.Minute)
	if mode == "close" {
		end = today.AtIn(market.ET, closeM/60, closeM%60)
	}
	lim := now.Add(-alpaca.SIPDelay)
	if lim.Before(end) {
		return "", nil, now, fmt.Errorf("too early: SIP bars to %s ET are out at %s ET", end.Format("15:04"), end.Add(alpaca.SIPDelay).Format("15:04"))
	}
	syms := append(usstocks.Symbols(liq), usIndices...)
	var days map[string]usDay
	if mode == "open" {
		days, err = u.sessionBars(ctx, syms, "1Min", start, end)
	} else {
		days, err = u.dayBars(ctx, syms, today, lim)
	}
	if err != nil {
		return "", nil, now, err
	}
	if len(days) < len(syms)/2 {
		return "", nil, now, fmt.Errorf("only %d of %d symbols have bars today", len(days), len(syms))
	}

	var h scanHits
	check := func(name, sector string, prevClose float64, d usDay) {
		hit := scanHit{sym: name, sector: sector, ltp: d.close}
		if prevClose > 0 {
			hit.chg = (d.close/prevClose - 1) * 100
		}
		switch mode {
		case "open":
			o := scan.Open{Open: d.open, High: d.high, Low: d.low, LTP: d.close}
			hit.col = (d.close/d.open - 1) * 100
			hit.rank = hit.col
			if scan.OpenLow(o) {
				h.bull = append(h.bull, hit)
			} else if scan.OpenHigh(o) {
				hit.rank = -hit.col
				h.bear = append(h.bear, hit)
			}
		case "close":
			if ok, below := scan.ClosePeak(d.close, d.high, peak); ok {
				hit.col = below * 100
				hit.rank = hit.chg
				h.peaks = append(h.peaks, hit)
			}
		}
	}
	for _, ix := range usIndices {
		if d, ok := days[ix]; ok {
			bs := daily[ix]
			check(ix, "index ETF", bs[len(bs)-1].Close, d)
		}
	}
	for _, s := range liq {
		d, ok := days[s.Symbol]
		bs := daily[s.Symbol]
		if !ok || len(bs) == 0 {
			continue
		}
		check(s.Symbol, s.Sector, bs[len(bs)-1].Close, d)
		hist := make(scan.Hist, len(bs))
		for i, b := range bs {
			hist[i] = scan.Day{Close: b.Close, Volume: b.Volume}
		}
		p := scan.Partial{LTP: d.close, Volume: d.volume}
		hit := scanHit{sym: s.Symbol, sector: s.Sector, ltp: d.close, chg: (d.close/bs[len(bs)-1].Close - 1) * 100, turnCr: s.Turnover / 1e6}
		if ok, r := scan.STB(hist, p); ok {
			hit.col, hit.rank = r*100, r*100
			h.stb = append(h.stb, hit)
		}
		if ok, r := scan.VS(hist, p); ok {
			hit.col, hit.rank = r, r
			h.vs = append(h.vs, hit)
		}
	}
	note := fmt.Sprintf("%d US stocks at $%g or more with 20-day traded value ≥ $%gM; open/close screens: those + SPY, QQQ, IWM, DIA", len(liq), minPrice, minTurnover/1e6)
	stamp := end
	if mode == "close" {
		stamp = now
	}
	text, rows := renderScan(h, scanStyle{title: ":us: US stock scan", zone: "ET", money: "$M/d", note: note}, mode, stamp, peak, top)
	if warn != "" {
		text += "_" + warn + "_\n"
	}
	return text, rows, now, nil
}

// runUSNear52 is equities near52 for US stocks: the liquid ones that closed
// within 5% of their 52-week high, biggest first, as a CSV posted to
// SLACK_NEAR52_CHANNEL.
func runUSNear52(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("us near52", flag.ContinueOnError)
	dir := fs.String("data", "data/us", "the stock list and calendar copies; CSVs go to DIR/near52")
	date := fs.String("date", "", "session, default the last one closed (SIP bars come 15 minutes after the close)")
	frac := fs.Float64("pct", 0.95, "close at least this fraction of the 52-week high")
	minM := fs.Float64("min-turnover", 50, "20-day average traded value, $ million")
	minPrice := fs.Float64("min-price", 5, "last close, $")
	useSlack := fs.Bool("slack", false, "write the sheet, failures to SLACK_ALERT_CHANNEL")
	sheet := daySheetFlags(fs, mstrmUSSheet)
	if err := fs.Parse(args); err != nil {
		return err
	}
	path, summary, recs, d, err := usNear52(ctx, *dir, *date, *frac, *minPrice, *minM*1e6)
	if err == nil && path == "" {
		return nil
	}
	if !*useSlack || *sheet.only {
		if err != nil {
			return err
		}
		fmt.Println(summary)
		fmt.Println("wrote", path)
		if *sheet.only {
			return sheet.writeNear52(ctx, d, recs, usSectors, *date == "")
		}
		return nil
	}
	client, channel, serr := openSlackChannel(ctx, "SLACK_NEAR52_CHANNEL")
	if serr != nil {
		return errors.Join(err, serr)
	}
	if err != nil {
		postAlert(ctx, client, channel, fmt.Sprintf(":x: *serene us near52 failed:* %v", err))
		return err
	}
	fmt.Println("wrote", path)
	if err = sheet.writeNear52(ctx, d, recs, usSectors, *date == ""); err != nil {
		postAlert(ctx, client, channel, fmt.Sprintf(":x: *serene us near52: %s isn't in the sheet:* %v", d, err))
	}
	return err
}

func usNear52(ctx context.Context, dir, date string, frac, minPrice, minTurnover float64) (path, summary string, recs [][]string, day market.Date, err error) {
	u, err := openUS(ctx, dir)
	if err != nil {
		return "", "", nil, market.Date{}, err
	}
	now := time.Now().In(market.ET)
	d := market.DateIn(now, market.ET)
	if date != "" {
		if d, err = market.ParseDate(date); err != nil {
			return "", "", nil, market.Date{}, err
		}
		if !u.cal.Trading(d) {
			fmt.Println(d, "is not a US trading day")
			return "", "", nil, d, nil
		}
	} else {
		_, closeM, ok := u.cal.Hours(d)
		if !ok || now.Before(d.AtIn(market.ET, closeM/60, closeM%60).Add(alpaca.SIPDelay)) {
			if d, ok = u.cal.Prev(d); !ok {
				return "", "", nil, market.Date{}, errors.New("the calendar has no earlier session")
			}
		}
	}
	from, _ := u.cal.Back(d, 252)
	liq, daily, warn, err := u.universe(ctx, d, from, now, minPrice, minTurnover)
	if err != nil {
		return "", "", nil, market.Date{}, err
	}
	type row struct {
		sym, sector, cat, name string
		mcap                   float64
	}
	var list []row
	counts := map[string]int{}
	for _, s := range liq {
		bs := daily[s.Symbol]
		if len(bs) < 240 { // a year of history: listed for most of it
			continue
		}
		h52 := 0.0
		for _, b := range bs {
			h52 = max(h52, b.High)
		}
		if c := bs[len(bs)-1].Close; c >= frac*h52 {
			list = append(list, row{s.Symbol, s.Sector, usstocks.CapCategory(s.MarketCap), usstocks.ShortName(s.Name), s.MarketCap})
			if s.Sector != "" {
				counts[s.Sector]++
			}
		}
	}
	slices.SortStableFunc(list, func(a, b row) int {
		switch {
		case a.mcap > b.mcap:
			return -1
		case a.mcap < b.mcap:
			return 1
		}
		return strings.Compare(a.sym, b.sym)
	})
	rows := [][]string{{"Stock", "Sector", "Market Cap", "Name"}}
	for _, r := range list {
		rows = append(rows, []string{r.sym, r.sector, r.cat, r.name})
	}
	path = filepath.Join(dir, "near52", d.String()+".csv")
	if err := writeCSVAtomic(path, rows); err != nil {
		return "", "", nil, market.Date{}, err
	}
	pruneOlder(filepath.Join(dir, "near52"), d.AddDays(-30).String())
	summary = fmt.Sprintf(":us: *%d US stocks within %.0f%% of their 52-week high on %s* (of %d at $%g or more with 20-day traded value ≥ $%gM)\nLeading sectors: %s",
		len(list), 100*(1-frac), d, len(liq), minPrice, minTurnover/1e6, leadingSectors(counts, 5))
	if warn != "" {
		summary += "\n_" + warn + "_"
	}
	return path, summary, rows, d, nil
}

// pruneOlder deletes dir's YYYY-MM-DD*.csv files dated before cutoff.
func pruneOlder(dir, cutoff string) {
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if n := e.Name(); strings.HasSuffix(n, ".csv") && len(n) >= 10 && n[:10] < cutoff {
			os.Remove(filepath.Join(dir, n))
		}
	}
}
