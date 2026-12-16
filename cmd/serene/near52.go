package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"serene/internal/bhav"
	"serene/internal/data"
	"serene/internal/market"
	"serene/internal/slack"
)

// NSE's index constituent lists, which carry each company's sector ("Industry").
// Total Market is the 750 largest; Microcap 250 the next 250.
var sectorLists = []string{"ind_niftytotalmarket_list.csv", "ind_niftymicrocap250_list.csv"}

const sectorOverrides = "configs/sectors.csv" // for stocks outside both lists

// runEquitiesNear52 lists the stocks that closed within 5% of their 52-week
// high, with sector and SEBI market-cap category, as a CSV, and adds the
// leading sectors to the MSTRM India Google Sheet.
func runEquitiesNear52(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("equities near52", flag.ContinueOnError)
	dir := fs.String("data", "data/equities", "data directory")
	date := fs.String("date", "", "trading day, default today (the last trading day before 17:00 IST)")
	frac := fs.Float64("pct", 0.95, "close at least this fraction of the 52-week high")
	minVol := fs.Int64("min-volume", 10000, "volume above this on every trading day of the year")
	useSlack := fs.Bool("slack", false, "write the sheet, failures to SLACK_ALERT_CHANNEL")
	prune := fs.Bool("prune", false, "after the run, delete the price files of years before last year and CSVs over 30 days old (for hearth's small disk)")
	sheet := daySheetFlags(fs, mstrmIndiaSheet)
	if err := fs.Parse(args); err != nil {
		return err
	}
	// Before 17:00 IST the day's files aren't out, so a run caught up at boot
	// reports the last trading day.
	now := time.Now().In(market.IST)
	d := market.DateOf(now)
	if now.Hour() < 17 {
		d = d.AddDays(-1)
		for !market.NSETradingDay(d) {
			d = d.AddDays(-1)
		}
	}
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
	var client *slack.Client
	var channel string
	if *useSlack && !*sheet.only {
		var err error
		if client, channel, err = openSlackChannel(ctx, "SLACK_NEAR52_CHANNEL"); err != nil {
			return err
		}
	}
	path, summary, recs, err := near52(ctx, *dir, d, *frac, *minVol)
	if err != nil {
		if client != nil {
			postAlert(ctx, client, channel, fmt.Sprintf(":x: *serene equities near52 failed:* %v", err))
		}
		return err
	}
	fmt.Println(summary)
	fmt.Println("wrote", path)
	if *prune {
		if err := near52Prune(*dir, d); err != nil {
			fmt.Fprintln(os.Stderr, "serene: prune:", err)
		}
	}
	if *sheet.only {
		return sheet.writeNear52(ctx, d, recs, nseSectors, *date == "")
	}
	if client == nil {
		return nil
	}
	if err = sheet.writeNear52(ctx, d, recs, nseSectors, *date == ""); err != nil {
		postAlert(ctx, client, channel, fmt.Sprintf(":x: *serene equities near52: %s isn't in the sheet:* %v", d, err))
	}
	return err
}

func near52(ctx context.Context, dir string, d market.Date, frac float64, minVol int64) (path, summary string, recs [][]string, err error) {
	store, err := data.Open(dir)
	if err != nil {
		return "", "", nil, err
	}
	defer store.Close()
	years, err := equitiesDownload(ctx, dir, d.AddDays(-10), d)
	if err != nil {
		return "", "", nil, err
	}
	if err := bhav.Rebuild(ctx, dir, store, years); err != nil {
		return "", "", nil, err
	}
	if ok, err := store.EquityHasDay(ctx, d); err != nil {
		return "", "", nil, err
	} else if !ok {
		return "", "", nil, fmt.Errorf("NSE has not published the %s bhavcopy yet", d)
	}
	rows, err := store.Near52(ctx, d, frac, minVol)
	if err != nil {
		return "", "", nil, err
	}
	listed, err := store.EquityListed(ctx)
	if err != nil {
		return "", "", nil, err
	}
	caps, err := marketCaps(ctx, dir, d, listed)
	if err != nil {
		return "", "", nil, err
	}
	sectors, err := loadSectors(ctx, dir)
	if err != nil {
		return "", "", nil, err
	}

	type out struct {
		symbol, sector, category string
		mcap                     float64
	}
	var list []out
	counts := map[string]int{}
	for _, r := range rows {
		c := caps[r.Symbol]
		list = append(list, out{r.Symbol, sectors[r.Symbol], c.category, c.mcap})
		if sectors[r.Symbol] != "" {
			counts[sectors[r.Symbol]]++
		}
	}
	// Biggest first.
	slices.SortStableFunc(list, func(a, b out) int {
		switch {
		case a.mcap > b.mcap:
			return -1
		case a.mcap < b.mcap:
			return 1
		}
		return strings.Compare(a.symbol, b.symbol)
	})

	path = filepath.Join(dir, "near52", d.String()+".csv")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", "", nil, err
	}
	names := companyNames(ctx, dir)
	recs = [][]string{{"Stock", "Sector", "Market Cap", "Name"}}
	for _, o := range list {
		recs = append(recs, []string{o.symbol, o.sector, o.category, names[o.symbol]})
	}
	var buf bytes.Buffer
	if err := csv.NewWriter(&buf).WriteAll(recs); err != nil {
		return "", "", nil, err
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		return "", "", nil, err
	}
	summary = fmt.Sprintf("*%d stocks within %.0f%% of their 52-week high on %s* (volume > %d every day this year)\nLeading sectors: %s",
		len(list), 100*(1-frac), d, minVol, leadingSectors(counts, 5))
	return path, summary, recs, nil
}

type capRank struct {
	mcap     float64
	category string
}

// marketCaps reads the day's market caps from NSE's PR zip and ranks the
// companies (INE ISINs) SEBI's way: top 100 Large, 101-250 Mid, the rest Small.
// SEBI's list ranks by six-month average market cap; this is the day's.
func marketCaps(ctx context.Context, dir string, d market.Date, listed []data.Listed) (map[string]capRank, error) {
	isin := map[string]string{}
	for _, l := range listed {
		isin[l.Symbol] = l.ISIN
	}
	url := fmt.Sprintf("https://nsearchives.nseindia.com/archives/equities/bhavcopy/pr/PR%02d%02d%02d.zip", d.Day, int(d.Month), d.Year%100)
	body, err := httpGet(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("market caps: %w", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return nil, fmt.Errorf("market caps: %w", err)
	}
	name := fmt.Sprintf("mcap%02d%02d%04d.csv", d.Day, int(d.Month), d.Year)
	f, err := zr.Open(name)
	if err != nil {
		return nil, fmt.Errorf("market caps: %s: %w", name, err)
	}
	defer f.Close()
	recs, err := csv.NewReader(f).ReadAll()
	if err != nil {
		return nil, fmt.Errorf("market caps: %w", err)
	}
	best := map[string]float64{}
	for _, r := range recs[min(1, len(recs)):] {
		if len(r) < 10 {
			continue
		}
		sym, series := strings.TrimSpace(r[1]), strings.TrimSpace(r[2])
		if !strings.Contains(data.EquitySeries, "'"+series+"'") || !strings.HasPrefix(isin[sym], "INE") {
			continue
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(r[9]), 64)
		if err != nil {
			continue
		}
		best[sym] = max(best[sym], v)
	}
	if len(best) < 1000 {
		return nil, fmt.Errorf("market caps: only %d companies in %s", len(best), name)
	}
	syms := slices.Collect(maps.Keys(best))
	slices.SortFunc(syms, func(a, b string) int {
		if best[a] != best[b] {
			if best[a] > best[b] {
				return -1
			}
			return 1
		}
		return strings.Compare(a, b)
	})
	out := make(map[string]capRank, len(syms))
	for i, s := range syms {
		cat := "Small"
		switch {
		case i < 100:
			cat = "Large"
		case i < 250:
			cat = "Mid"
		}
		out[s] = capRank{best[s], cat}
	}
	return out, nil
}

// loadSectors maps symbols to NSE's sector names: from configs/sectors.csv,
// then NSE's index lists over them. A list that fails to download is read
// from the last saved copy.
func loadSectors(ctx context.Context, dir string) (map[string]string, error) {
	out := map[string]string{}
	if err := readSectorCSV(sectorOverrides, 0, 1, out); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	for _, name := range sectorLists {
		path := filepath.Join(dir, "sectors", name)
		body, err := httpGet(ctx, "https://nsearchives.nseindia.com/content/indices/"+name)
		if err == nil && bytes.HasPrefix(body, []byte("Company Name,")) {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return nil, err
			}
			if err := os.WriteFile(path, body, 0o644); err != nil {
				return nil, err
			}
		} else {
			marketLog("sectors: %s: download failed (%v), using the saved copy", name, err)
		}
		if err := readSectorCSV(path, 2, 1, out); err != nil {
			return nil, fmt.Errorf("sectors: %w", err)
		}
	}
	return out, nil
}

// nameLists are NSE's lists of every main-board and SME stock, with full names.
var nameLists = []struct{ url, header string }{
	{"https://nsearchives.nseindia.com/emerge/corporates/content/SME_EQUITY_L.csv", "SYMBOL,NAME_OF_COMPANY"},
	{"https://nsearchives.nseindia.com/content/equities/EQUITY_L.csv", "SYMBOL,NAME OF COMPANY"},
}

// companyNames maps symbols to company names, from NSE's lists or their last
// saved copies. The stocks are still worth having without names, so a failure
// only logs.
func companyNames(ctx context.Context, dir string) map[string]string {
	out := map[string]string{}
	for _, l := range nameLists {
		path := filepath.Join(dir, "sectors", filepath.Base(l.url))
		body, err := httpGet(ctx, l.url)
		if err == nil && !bytes.HasPrefix(body, []byte(l.header)) {
			err = errors.New("not the list of stocks")
		}
		if err == nil {
			if err = os.MkdirAll(filepath.Dir(path), 0o755); err == nil {
				err = os.WriteFile(path, body, 0o644)
			}
		}
		if err != nil {
			marketLog("company names: %s: %v, using the saved copy", filepath.Base(path), err)
		}
		if err := readSectorCSV(path, 0, 1, out); err != nil {
			marketLog("company names: %v", err)
		}
	}
	for s, n := range out {
		if i := len(n) - len(" Limited"); i > 0 && strings.EqualFold(n[i:], " Limited") {
			out[s] = n[:i]
		}
	}
	return out
}

func readSectorCSV(path string, symCol, sectorCol int, out map[string]string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	r := csv.NewReader(f)
	r.Comment = '#'
	r.FieldsPerRecord = -1
	recs, err := r.ReadAll()
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	for _, rec := range recs[min(1, len(recs)):] {
		if len(rec) > max(symCol, sectorCol) {
			out[strings.TrimSpace(rec[symCol])] = strings.TrimSpace(rec[sectorCol])
		}
	}
	return nil
}

func httpGet(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "serene/0.1")
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: HTTP %d", url, resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

// leadingSectors names the n sectors with the most stocks, with their counts.
func leadingSectors(counts map[string]int, n int) string {
	names := slices.Collect(maps.Keys(counts))
	slices.SortFunc(names, func(a, b string) int {
		if counts[a] != counts[b] {
			return counts[b] - counts[a]
		}
		return strings.Compare(a, b)
	})
	if len(names) == 0 {
		return "none"
	}
	parts := make([]string, 0, n)
	for _, name := range names[:min(n, len(names))] {
		parts = append(parts, fmt.Sprintf("%s %d", name, counts[name]))
	}
	return strings.Join(parts, ", ")
}

// near52Prune keeps only what near52 reads: the raw files and store years from
// last January on (365 days back plus this year's volumes), and a month of CSVs.
func near52Prune(dir string, d market.Date) error {
	var errs []error
	keep := d.Year - 1
	years, _ := filepath.Glob(filepath.Join(dir, "raw", "*"))
	for _, p := range years {
		if y, err := strconv.Atoi(filepath.Base(p)); err == nil && y < keep {
			errs = append(errs, os.RemoveAll(p))
			marketLog("prune: removed %s", p)
		}
	}
	stores, _ := filepath.Glob(filepath.Join(dir, "stocks", "year=*.parquet"))
	for _, p := range stores {
		y, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(filepath.Base(p), "year="), ".parquet"))
		if err == nil && y < keep {
			errs = append(errs, os.Remove(p))
			marketLog("prune: removed %s", p)
		}
	}
	cutoff := d.AddDays(-30).String()
	csvs, _ := filepath.Glob(filepath.Join(dir, "near52", "*.csv"))
	for _, p := range csvs {
		if strings.TrimSuffix(filepath.Base(p), ".csv") < cutoff {
			errs = append(errs, os.Remove(p))
		}
	}
	return errors.Join(errs...)
}
