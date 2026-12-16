// Package usstocks is the US side of the stock screens: the list of US
// common stocks with market cap (Nasdaq's screener) and GICS sector, the trading
// calendar (Alpaca's) and the liquid universe drawn from them.
package usstocks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"serene/internal/alpaca"
	"serene/internal/market"
)

// Stock is one listed US common stock, from Nasdaq's screener.
type Stock struct {
	Symbol    string  `json:"symbol"` // Alpaca's form: BRK.B
	Name      string  `json:"name"`
	Sector    string  `json:"sector"`     // GICS's, once Stocks has classified it; Nasdaq's in screener.json
	Industry  string  `json:"industry"`   // Nasdaq's
	MarketCap float64 `json:"market_cap"` // dollars
	Last      float64 `json:"last"`
	Volume    float64 `json:"volume"` // the last session's
}

// CapCategory buckets a market cap the usual US way.
func CapCategory(mcap float64) string {
	switch {
	case mcap >= 10e9:
		return "Large"
	case mcap >= 2e9:
		return "Mid"
	case mcap > 0:
		return "Small"
	}
	return ""
}

// ScreenerURL lists every stock on NASDAQ, NYSE and NYSE American (no ETFs).
var ScreenerURL = "https://api.nasdaq.com/api/screener/stocks?tableonly=true&download=true"

// Stocks is the stock list with GICS sectors (see InfoTech). warn says
// when a download failed and a saved copy was used.
func Stocks(ctx context.Context, dir string) ([]Stock, string, error) {
	stocks, warn, err := nasdaqStocks(ctx, dir)
	if err != nil {
		return nil, "", err
	}
	gics, gwarn, err := gicsSectors(ctx, dir, time.Now())
	if err != nil {
		return nil, "", err
	}
	over, err := readOverrides(SectorOverrides)
	if err != nil {
		return nil, "", err
	}
	classify(stocks, over, gics)
	return stocks, strings.Trim(warn+"; "+gwarn, "; "), nil
}

// nasdaqStocks downloads the stock list, saving it (with Nasdaq's sectors)
// to dir/screener.json; when the download fails it reads the saved copy
// and says so in warn.
func nasdaqStocks(ctx context.Context, dir string) (stocks []Stock, warn string, err error) {
	path := filepath.Join(dir, "screener.json")
	stocks, err = fetchScreener(ctx)
	if err == nil {
		if werr := writeJSON(path, stocks); werr != nil {
			return nil, "", werr
		}
		return stocks, "", nil
	}
	b, rerr := os.ReadFile(path)
	if rerr != nil {
		return nil, "", fmt.Errorf("nasdaq screener: %w (and no saved copy)", err)
	}
	if err := json.Unmarshal(b, &stocks); err != nil {
		return nil, "", fmt.Errorf("%s: %w", path, err)
	}
	info, _ := os.Stat(path)
	return stocks, fmt.Sprintf("Nasdaq's stock list failed (%v); used the copy from %s", err, info.ModTime().Format(time.DateOnly)), nil
}

func fetchScreener(ctx context.Context) ([]Stock, error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ScreenerURL, nil)
	if err != nil {
		return nil, err
	}
	// Nasdaq's API hangs on clients without a browser's headers.
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return parseScreener(body)
}

func parseScreener(body []byte) ([]Stock, error) {
	var doc struct {
		Data struct {
			Rows []map[string]string `json:"rows"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("nasdaq screener: %w", err)
	}
	var out []Stock
	for _, r := range doc.Data.Rows {
		sym := strings.TrimSpace(r["symbol"])
		// Preferreds (BA^A), warrants and units have no common-stock bars.
		if sym == "" || strings.ContainsAny(sym, "^ ") {
			continue
		}
		out = append(out, Stock{
			Symbol:    strings.ReplaceAll(sym, "/", "."),
			Name:      strings.TrimSpace(r["name"]),
			Sector:    strings.TrimSpace(r["sector"]),
			Industry:  strings.TrimSpace(r["industry"]),
			MarketCap: num(r["marketCap"]),
			Last:      num(r["lastsale"]),
			Volume:    num(r["volume"]),
		})
	}
	if len(out) < 3000 {
		return nil, fmt.Errorf("nasdaq screener: only %d stocks", len(out))
	}
	return out, nil
}

func num(s string) float64 {
	s = strings.NewReplacer("$", "", ",", "", "%", "").Replace(strings.TrimSpace(s))
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

func writeJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Calendar is the US trading days with their hours.
type Calendar struct {
	days  []market.Date
	hours map[market.Date][2]int // open, close: minutes after midnight ET
}

// LoadCalendar reads Alpaca's calendar from four years back to two months
// ahead, at most once a day, keeping a copy in dir/calendar.json for when
// Alpaca can't be reached.
func LoadCalendar(ctx context.Context, ac *alpaca.Client, dir string, now time.Time) (*Calendar, error) {
	path := filepath.Join(dir, "calendar.json")
	today := market.DateIn(now, market.ET)
	var days []alpaca.Day
	if info, err := os.Stat(path); err == nil && market.DateIn(info.ModTime(), market.ET) == today {
		if b, err := os.ReadFile(path); err == nil && json.Unmarshal(b, &days) == nil && len(days) > 0 {
			return newCalendar(days)
		}
	}
	days, err := ac.Calendar(ctx, today.AddDays(-1500).String(), today.AddDays(60).String())
	if err != nil {
		b, rerr := os.ReadFile(path)
		if rerr != nil || json.Unmarshal(b, &days) != nil {
			return nil, err
		}
		fmt.Fprintln(os.Stderr, "usstocks: calendar:", err, "(using the saved copy)")
	} else if err := writeJSON(path, days); err != nil {
		return nil, err
	}
	return newCalendar(days)
}

func newCalendar(days []alpaca.Day) (*Calendar, error) {
	c := &Calendar{hours: map[market.Date][2]int{}}
	for _, d := range days {
		date, err := market.ParseDate(d.Date)
		if err != nil {
			return nil, err
		}
		o, c1 := hhmm(d.Open), hhmm(d.Close)
		if o < 0 || c1 < 0 {
			return nil, fmt.Errorf("calendar: bad hours %q–%q on %s", d.Open, d.Close, d.Date)
		}
		c.days = append(c.days, date)
		c.hours[date] = [2]int{o, c1}
	}
	if len(c.days) == 0 {
		return nil, errors.New("calendar: no trading days")
	}
	sort.Slice(c.days, func(i, j int) bool { return c.days[i].Before(c.days[j]) })
	return c, nil
}

func hhmm(s string) int {
	h, m, ok := strings.Cut(s, ":")
	hi, err1 := strconv.Atoi(h)
	mi, err2 := strconv.Atoi(m)
	if !ok || err1 != nil || err2 != nil {
		return -1
	}
	return hi*60 + mi
}

// NewCalendar builds a calendar from days, for tests.
func NewCalendar(days []alpaca.Day) (*Calendar, error) { return newCalendar(days) }

// Trading reports whether d is a trading day.
func (c *Calendar) Trading(d market.Date) bool { _, ok := c.hours[d]; return ok }

// Hours are d's open and close in minutes after midnight ET.
func (c *Calendar) Hours(d market.Date) (open, close int, ok bool) {
	h, ok := c.hours[d]
	return h[0], h[1], ok
}

// Prev is the last trading day before d.
func (c *Calendar) Prev(d market.Date) (market.Date, bool) {
	i := sort.Search(len(c.days), func(i int) bool { return !c.days[i].Before(d) })
	if i == 0 {
		return market.Date{}, false
	}
	return c.days[i-1], true
}

// Next is the first trading day after d.
func (c *Calendar) Next(d market.Date) (market.Date, bool) {
	i := sort.Search(len(c.days), func(i int) bool { return d.Before(c.days[i]) })
	if i == len(c.days) {
		return market.Date{}, false
	}
	return c.days[i], true
}

// Back is the trading day n sessions before d (d itself when n is 0 and d
// trades). Past the calendar's start it is the first day, and ok is false.
func (c *Calendar) Back(d market.Date, n int) (market.Date, bool) {
	i := sort.Search(len(c.days), func(i int) bool { return d.Before(c.days[i]) }) - 1 - n
	switch {
	case i < 0:
		return c.days[0], false
	case i >= len(c.days):
		return c.days[len(c.days)-1], false
	}
	return c.days[i], true
}

// Daily turns Alpaca's daily bars, stamped at midnight ET, into dates.
func Daily(bars []alpaca.Bar) map[market.Date]alpaca.Bar {
	out := make(map[market.Date]alpaca.Bar, len(bars))
	for _, b := range bars {
		out[market.DateIn(b.T, market.ET)] = b
	}
	return out
}

// Liquid is a stock that passed the liquidity screen.
type Liquid struct {
	Stock
	Turnover float64 // average daily traded value over the last 20 days, dollars
}

// Candidates are the stocks worth fetching history for: priced at minPrice
// or more and with a last session's traded value, or market cap, that could
// put them over minTurnover. The screen proper is on 20 days of bars.
func Candidates(stocks []Stock, minPrice, minTurnover float64) []Stock {
	var out []Stock
	for _, s := range stocks {
		if s.Last >= minPrice*0.8 && (s.Last*s.Volume >= minTurnover/5 || s.MarketCap >= 2e9) {
			out = append(out, s)
		}
	}
	return out
}

// Screen keeps the stocks whose last close is minPrice or more and whose
// 20-day average traded value is minTurnover or more, by their daily bars
// (oldest first, ending on the last finished session), biggest first.
func Screen(stocks []Stock, daily map[string][]alpaca.Bar, minPrice, minTurnover float64) []Liquid {
	var out []Liquid
	for _, s := range stocks {
		bs := daily[s.Symbol]
		if len(bs) < 20 || bs[len(bs)-1].Close < minPrice {
			continue
		}
		t := 0.0
		for _, b := range bs[len(bs)-20:] {
			t += b.Close * b.Volume
		}
		if t /= 20; t >= minTurnover {
			out = append(out, Liquid{Stock: s, Turnover: t})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Turnover > out[j].Turnover })
	return out
}

// Symbols lists the stocks' symbols.
func Symbols[T interface{ symbol() string }](xs []T) []string {
	out := make([]string, len(xs))
	for i, x := range xs {
		out[i] = x.symbol()
	}
	return out
}

func (s Stock) symbol() string { return s.Symbol }

var shareClass = regexp.MustCompile(`(?i)\s+(class [a-z]\b|series [a-z]\b|common (stock|shares?|units?)\b|ordinary shares?\b|american depositary|depositary (shares?|receipts?)|new york registry|\().*$`)

// ShortName is a company's name without the kind of share that Nasdaq's
// screener adds: "Alcoa Corporation Common Stock" is "Alcoa Corporation".
func ShortName(name string) string {
	if s := strings.TrimRight(shareClass.ReplaceAllString(name, ""), " ,-"); s != "" {
		return s
	}
	return name
}
