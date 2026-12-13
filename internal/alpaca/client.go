// Package alpaca reads US stock data from Alpaca's market data API v2 and the
// trading calendar from its trading API. A free account's keys are enough:
// IEX prices are live, consolidated (SIP) bars are served once 15 minutes old.
package alpaca

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	DataURL  = "https://data.alpaca.markets"
	TradeURL = "https://paper-api.alpaca.markets" // the calendar; paper keys work
)

// Feeds. SIP is every US exchange; a free plan gets it 15 minutes late. IEX
// is one exchange, live.
const (
	SIP = "sip"
	IEX = "iex"
)

// SIPDelay is how old SIP data must be for a free plan.
const SIPDelay = 15*time.Minute + 30*time.Second

// Client calls Alpaca with an API key.
type Client struct {
	KeyID, Secret     string
	DataURL, TradeURL string
	HTTP              *http.Client
}

// FromEnv builds a client from ALPACA_KEY_ID and ALPACA_SECRET_KEY.
func FromEnv() (*Client, error) {
	id, secret := os.Getenv("ALPACA_KEY_ID"), os.Getenv("ALPACA_SECRET_KEY")
	if id == "" || secret == "" {
		return nil, errors.New("ALPACA_KEY_ID and ALPACA_SECRET_KEY are not set (a free account at alpaca.markets: Paper Trading → API keys)")
	}
	return &Client{KeyID: id, Secret: secret, DataURL: DataURL, TradeURL: TradeURL, HTTP: &http.Client{Timeout: 60 * time.Second}}, nil
}

// APIError is a non-2xx answer.
type APIError struct {
	Status int
	Body   string
}

func (e *APIError) Error() string { return fmt.Sprintf("alpaca: HTTP %d: %s", e.Status, e.Body) }

// get decodes base+path?q into v, waiting out rate limits (200 calls a
// minute on the free plan) and retrying server errors.
func (c *Client) get(ctx context.Context, base, path string, q url.Values, v any) error {
	u := base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var last error
	for attempt := 0; attempt < 6; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return err
		}
		req.Header.Set("APCA-API-KEY-ID", c.KeyID)
		req.Header.Set("APCA-API-SECRET-KEY", c.Secret)
		req.Header.Set("Accept", "application/json")
		resp, err := c.HTTP.Do(req)
		if err != nil {
			last = err
		} else {
			body, rerr := io.ReadAll(resp.Body)
			resp.Body.Close()
			switch {
			case rerr != nil:
				last = rerr
			case resp.StatusCode == http.StatusOK:
				return json.Unmarshal(body, v)
			case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
				last = &APIError{resp.StatusCode, strings.TrimSpace(string(body))}
				if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
					if d := time.Until(time.Unix(reset, 0)); d > 0 && d < time.Minute {
						if err := sleep(ctx, d+time.Second); err != nil {
							return err
						}
						continue
					}
				}
			default:
				return &APIError{resp.StatusCode, strings.TrimSpace(string(body))}
			}
		}
		if err := sleep(ctx, time.Duration(1<<attempt)*time.Second); err != nil {
			return err
		}
	}
	return last
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Bar is one OHLCV bar; T is its start.
type Bar struct {
	T      time.Time `json:"t"`
	Open   float64   `json:"o"`
	High   float64   `json:"h"`
	Low    float64   `json:"l"`
	Close  float64   `json:"c"`
	Volume float64   `json:"v"`
	Trades int64     `json:"n"`
	VWAP   float64   `json:"vw"`
}

// BarsRequest asks for bars of many symbols.
type BarsRequest struct {
	Symbols    []string
	Timeframe  string // 1Min, 5Min, 15Min, 30Min, 1Hour, 1Day
	Start, End time.Time
	Feed       string // SIP by default
	// Adjustment: "all" (splits and dividends, the default), "split" or "raw".
	Adjustment string
}

// batch is how many symbols go in one request.
const batch = 200

// Bars returns each symbol's bars, oldest first. Symbols without data are
// missing from the map.
func (c *Client) Bars(ctx context.Context, r BarsRequest) (map[string][]Bar, error) {
	out := map[string][]Bar{}
	feed, adj := r.Feed, r.Adjustment
	if feed == "" {
		feed = SIP
	}
	if adj == "" {
		adj = "all"
	}
	for i := 0; i < len(r.Symbols); i += batch {
		syms := r.Symbols[i:min(i+batch, len(r.Symbols))]
		q := url.Values{
			"symbols":    {strings.Join(syms, ",")},
			"timeframe":  {r.Timeframe},
			"start":      {r.Start.UTC().Format(time.RFC3339)},
			"end":        {r.End.UTC().Format(time.RFC3339)},
			"feed":       {feed},
			"adjustment": {adj},
			"limit":      {"10000"},
			"sort":       {"asc"},
		}
		for {
			var page struct {
				Bars      map[string][]Bar `json:"bars"`
				NextToken *string          `json:"next_page_token"`
			}
			if err := c.get(ctx, c.DataURL, "/v2/stocks/bars", q, &page); err != nil {
				return nil, fmt.Errorf("bars %s: %w", r.Timeframe, err)
			}
			for s, bs := range page.Bars {
				out[s] = append(out[s], bs...)
			}
			if page.NextToken == nil || *page.NextToken == "" {
				break
			}
			q.Set("page_token", *page.NextToken)
		}
	}
	return out, nil
}

// Trade is a last trade.
type Trade struct {
	T     time.Time `json:"t"`
	Price float64   `json:"p"`
	Size  float64   `json:"s"`
}

// Snapshot is a symbol's latest trade and its current bars.
type Snapshot struct {
	LatestTrade  *Trade `json:"latestTrade"`
	MinuteBar    *Bar   `json:"minuteBar"`
	DailyBar     *Bar   `json:"dailyBar"`
	PrevDailyBar *Bar   `json:"prevDailyBar"`
}

// Snapshots returns the latest snapshot of each symbol; a free plan must ask
// for the IEX feed.
func (c *Client) Snapshots(ctx context.Context, symbols []string, feed string) (map[string]Snapshot, error) {
	out := map[string]Snapshot{}
	for i := 0; i < len(symbols); i += batch {
		syms := symbols[i:min(i+batch, len(symbols))]
		var page map[string]*Snapshot
		q := url.Values{"symbols": {strings.Join(syms, ",")}, "feed": {feed}}
		if err := c.get(ctx, c.DataURL, "/v2/stocks/snapshots", q, &page); err != nil {
			return nil, fmt.Errorf("snapshots: %w", err)
		}
		for s, snap := range page {
			if snap != nil {
				out[s] = *snap
			}
		}
	}
	return out, nil
}

// Day is a trading day: date YYYY-MM-DD, open and close HH:MM in New York
// time (13:00 on early closes).
type Day struct {
	Date  string `json:"date"`
	Open  string `json:"open"`
	Close string `json:"close"`
}

// Calendar returns the US trading days from start to end, dates YYYY-MM-DD.
func (c *Client) Calendar(ctx context.Context, start, end string) ([]Day, error) {
	var days []Day
	q := url.Values{"start": {start}, "end": {end}}
	if err := c.get(ctx, c.TradeURL, "/v2/calendar", q, &days); err != nil {
		return nil, fmt.Errorf("calendar: %w", err)
	}
	return days, nil
}
