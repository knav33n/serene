package main

import (
	"context"
	"encoding/csv"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"serene/internal/bhav"
	"serene/internal/data"
	"serene/internal/kite"
	"serene/internal/market"
	"serene/internal/scan"
)

// scanIndices are the indices the open and close screens check beside the
// F&O stocks.
var scanIndices = []struct{ name, key string }{
	{"NIFTY", "NSE:NIFTY 50"},
	{"BANKNIFTY", "NSE:NIFTY BANK"},
	{"FINNIFTY", "NSE:NIFTY FIN SERVICE"},
	{"MIDCPNIFTY", "NSE:NIFTY MID SELECT"},
	{"SENSEX", "BSE:SENSEX"},
}

// runScan runs the stock screens and writes their hits to CSVs. They were
// posted to Slack until 2026-12-24; now `scan pull` says once a day where the
// files are.
//
//	open  (09:31, 16 minutes into the session): indices and F&O stocks whose
//	      open is still the day's low (bullish) or high (bearish), then short
//	      term breakouts and volume shockers on today's candle so far.
//	close (16:00): indices and F&O stocks that closed at the day's high, then
//	      short term breakouts and volume shockers on the whole day.
//
// Earlier days come from the adjusted bhavcopy store, today's candle from Kite
// quotes.
func runScan(ctx context.Context, mode string, args []string) error {
	fs := flag.NewFlagSet("scan "+mode, flag.ContinueOnError)
	dir := fs.String("data", "data/equities", "equities data directory (bhavcopy store)")
	useSlack := fs.Bool("slack", false, "post a failure to SLACK_ALERT_CHANNEL; hits go to the CSV only, and are printed without this")
	minCr := fs.Float64("min-turnover", 10, "breakouts and volume shockers: 20-day average traded value, ₹ crore; 0 lists every stock")
	top := fs.Int("top", 25, "most names listed per screen")
	csvDir := fs.String("csv", "data/scans", "every hit goes to DIR/<date>-<mode>.csv (`serene scan pull` copies them here)")
	peakPct := fs.Float64("peak-pct", 0.2, "close: closed within this % of the day's high (NSE's close is a 30-minute average, rarely the high itself)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	now := time.Now().In(market.IST)
	if today := market.DateOf(now); !market.NSETradingDay(today) {
		fmt.Println(today, "is not a trading day")
		return nil
	}
	text, rows, err := scanStocks(ctx, mode, *dir, *minCr, *peakPct/100, *top, now)
	if err == nil {
		var path string
		if path, err = writeScanCSV(*csvDir, mode, now, rows); err == nil {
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
		postAlert(ctx, client, channel, fmt.Sprintf(":x: *serene scan %s failed:* %v", mode, err))
	}
	return err
}

// scanMetric names each screen's own column in the CSV.
var scanMetric = map[string]string{"vs open": "vs_open_pct", "< high%": "below_high_pct", "brk%": "breakout_pct", "vol×": "volume_x"}

type scanHit struct {
	sym, sector string
	ltp, chg    float64 // chg: % from the previous close
	col         float64 // the screen's own column
	rank        float64
	turnCr      float64
}

func scanStocks(ctx context.Context, mode, dir string, minCr, peak float64, top int, now time.Time) (string, [][]string, error) {
	today := market.DateOf(now)
	prev := today.AddDays(-1)
	for !market.NSETradingDay(prev) {
		prev = prev.AddDays(-1)
	}
	hist, last, err := scanHistory(ctx, dir, today, prev)
	if err != nil {
		return "", nil, err
	}
	kc, err := dataClient(ctx)
	if err != nil {
		return "", nil, err
	}
	ins, err := kc.Instruments(ctx, "NSE")
	if err != nil {
		return "", nil, err
	}
	nfo, err := kc.Instruments(ctx, "NFO")
	if err != nil {
		return "", nil, err
	}
	fno := map[string]bool{}
	for _, in := range nfo {
		if in.Type == "FUT" {
			fno[in.Name] = true
		}
	}
	var keys []string
	for _, in := range ins {
		if h, ok := hist[in.Symbol]; ok && last[in.Symbol] == prev && len(h) >= 20 {
			keys = append(keys, "NSE:"+in.Symbol)
		}
	}
	for _, ix := range scanIndices {
		keys = append(keys, ix.key)
	}
	quotes, err := kc.Quotes(ctx, keys)
	if err != nil {
		return "", nil, err
	}
	traded := 0
	for _, q := range quotes {
		if q.Volume > 0 {
			traded++
		}
	}
	if traded == 0 {
		return "", nil, fmt.Errorf("Kite's %d quotes carry no volume today (they reset after the market), so breakouts and volume shockers can't be judged", len(quotes))
	}
	sectors, err := loadSectors(ctx, dir)
	if err != nil {
		return "", nil, err
	}

	var bull, bear, peaks, stb, vs []scanHit
	// Opening and closing screens: indices, then F&O stocks.
	check := func(name, sector string, prevClose float64, q kite.OHLC, ltp float64) {
		hit := scanHit{sym: name, sector: sector, ltp: ltp}
		if prevClose > 0 {
			hit.chg = (ltp/prevClose - 1) * 100
		}
		switch mode {
		case "open":
			o := scan.Open{Open: q.Open, High: q.High, Low: q.Low, LTP: ltp}
			hit.col = (ltp/q.Open - 1) * 100
			hit.rank = hit.col
			if scan.OpenLow(o) {
				bull = append(bull, hit)
			} else if scan.OpenHigh(o) {
				hit.rank = -hit.col
				bear = append(bear, hit)
			}
		case "close":
			if ok, below := scan.ClosePeak(ltp, q.High, peak); ok {
				hit.col = below * 100
				hit.rank = hit.chg
				peaks = append(peaks, hit)
			}
		}
	}
	for _, ix := range scanIndices {
		if q, ok := quotes[ix.key]; ok && q.Last > 0 {
			check(ix.name, "index", q.OHLC.Close, q.OHLC, q.Last)
		}
	}
	for k, q := range quotes {
		sym, ok := strings.CutPrefix(k, "NSE:")
		h := hist[sym]
		if !ok || len(h) == 0 || q.Last <= 0 {
			continue
		}
		sector := sectors[strings.SplitN(sym, "-", 2)[0]]
		if fno[sym] {
			check(sym, sector, h[len(h)-1].Close, q.OHLC, q.Last)
		}
		turn := 0.0
		for _, d := range h[max(0, len(h)-20):] {
			turn += d.Close * d.Volume
		}
		turn /= float64(min(20, len(h))) * 1e7
		if turn < minCr {
			continue
		}
		p := scan.Partial{LTP: q.Last, Volume: float64(q.Volume)}
		hit := scanHit{sym: sym, sector: sector, ltp: q.Last, chg: (q.Last/h[len(h)-1].Close - 1) * 100, turnCr: turn}
		if ok, r := scan.STB(h, p); ok {
			hit.col, hit.rank = r*100, r*100
			stb = append(stb, hit)
		}
		if ok, r := scan.VS(h, p); ok {
			hit.col, hit.rank = r, r
			vs = append(vs, hit)
		}
	}

	text, rows := renderScan(scanHits{bull, bear, peaks, stb, vs}, scanStyle{
		title: "Stock scan", zone: "IST", money: "₹Cr/d", note: fmt.Sprintf("stocks with 20-day turnover ≥ ₹%g Cr; open/close screens: indices + F&O stocks", minCr),
	}, mode, now, peak, top)
	return text, rows, nil
}

// scanHits are a run's hits by screen.
type scanHits struct{ bull, bear, peaks, stb, vs []scanHit }

// scanStyle is what differs between the NSE and US posts.
type scanStyle struct {
	title, zone string // "Stock scan", "IST"
	money       string // the turnover column's heading
	note        string // which stocks the screens cover
}

// renderScan writes the Slack post and the CSV rows of a run.
func renderScan(h scanHits, st scanStyle, mode string, now time.Time, peak float64, top int) (string, [][]string) {
	var b strings.Builder
	fmt.Fprintf(&b, "*%s — %s* %s %s\n", st.title, mode, now.Format("2006-01-02 15:04"), st.zone)
	var rows [][]string
	write := func(screen, title, col, format string, hits []scanHit, turnover bool) {
		sort.Slice(hits, func(i, j int) bool { return hits[i].rank > hits[j].rank })
		for _, h := range hits {
			turn := ""
			if turnover {
				turn = strconv.FormatFloat(h.turnCr, 'f', 1, 64)
			}
			rows = append(rows, []string{now.Format(time.DateOnly), now.Format("15:04"), mode, screen, h.sym,
				strconv.FormatFloat(h.ltp, 'f', 2, 64), strconv.FormatFloat(h.chg, 'f', 2, 64),
				scanMetric[col], strconv.FormatFloat(h.col, 'f', 2, 64), turn, h.sector})
		}
		fmt.Fprintf(&b, "\n*%s*: %d\n", title, len(hits))
		if len(hits) == 0 {
			return
		}
		b.WriteString("```\n")
		tcol := ""
		if turnover {
			tcol = fmt.Sprintf(" %7s", st.money)
		}
		fmt.Fprintf(&b, "%-14s %9s %7s %7s%s  %s\n", "name", "LTP", "chg%", col, tcol, "sector")
		for _, h := range hits[:min(top, len(hits))] {
			if turnover {
				tcol = fmt.Sprintf(" %7.0f", h.turnCr)
			}
			fmt.Fprintf(&b, "%-14s %9.2f %+7.2f "+format+"%s  %s\n", h.sym, h.ltp, h.chg, h.col, tcol, h.sector)
		}
		if len(hits) > top {
			fmt.Fprintf(&b, "… %d more\n", len(hits)-top)
		}
		b.WriteString("```\n")
	}
	switch mode {
	case "open":
		write("open_low", "Open = low, held 15 min (bullish)", "vs open", "%+7.2f", h.bull, false)
		write("open_high", "Open = high, held 15 min (bearish)", "vs open", "%+7.2f", h.bear, false)
	case "close":
		write("close_high", fmt.Sprintf("Closed at the day's high (within %g%%)", peak*100), "< high%", "%7.2f", h.peaks, false)
	}
	stbTitle, vsTitle := "Short term breakouts", "Volume shockers"
	if mode == "open" {
		stbTitle += " (day so far)"
		vsTitle += " (day so far)"
	}
	fmt.Fprintf(&b, "\n_Breakouts and volume shockers: %s._\n", st.note)
	write("short_term_breakout", stbTitle, "brk%", "%7.1f", h.stb, true)
	write("volume_shocker", vsTitle, "vol×", "%7.1f", h.vs, true)
	return b.String(), rows
}

// scanHistory loads every stock's daily closes and volumes up to prev, keyed by
// Kite symbol, fetching NSE's bhavcopies first if the store is behind.
func scanHistory(ctx context.Context, dir string, today, prev market.Date) (map[string]scan.Hist, map[string]market.Date, error) {
	store, err := data.Open(dir)
	if err != nil {
		return nil, nil, err
	}
	defer store.Close()
	if ok, err := store.EquityHasDay(ctx, prev); err != nil {
		return nil, nil, err
	} else if !ok {
		years, err := equitiesDownload(ctx, dir, prev.AddDays(-10), prev)
		if err != nil {
			return nil, nil, err
		}
		if err := bhav.Rebuild(ctx, dir, store, years); err != nil {
			return nil, nil, err
		}
	}
	days, err := store.EquityRecent(ctx, today.AddDays(-260), prev)
	if err != nil {
		return nil, nil, err
	}
	hist := map[string]scan.Hist{}
	last := map[string]market.Date{}
	var newest market.Date
	for _, d := range days {
		k := d.Symbol
		if d.Series != "EQ" {
			k += "-" + d.Series // Kite's name for BE/BZ/SM/ST shares
		}
		hist[k] = append(hist[k], scan.Day{Close: d.Close, Volume: d.Volume})
		last[k] = d.Date
		if newest.Before(d.Date) {
			newest = d.Date
		}
	}
	if newest != prev {
		return nil, nil, fmt.Errorf("the bhavcopy store ends %s, not on the previous trading day %s", newest, prev)
	}
	return hist, last, nil
}

// writeScanCSV writes a run's hits, every one and not only those posted, to
// dir/<date>-<mode>.csv, replacing a same-day run's file.
func writeScanCSV(dir, mode string, now time.Time, rows [][]string) (string, error) {
	return writeScanCSVAs(dir, now.Format(time.DateOnly)+"-"+mode+".csv", "turnover_cr", rows)
}

// writeScanCSVAs writes rows to dir/name under the scan header, its turnover
// column named turnCol.
func writeScanCSVAs(dir, name, turnCol string, rows [][]string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, name)
	f, err := os.CreateTemp(dir, ".scan-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	w := csv.NewWriter(f)
	w.Write([]string{"date", "time", "run", "screen", "name", "ltp", "chg_pct", "metric", "value", turnCol, "sector"})
	w.WriteAll(rows)
	if err := w.Error(); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if err := os.Chmod(f.Name(), 0o644); err != nil {
		return "", err
	}
	return path, os.Rename(f.Name(), path)
}
