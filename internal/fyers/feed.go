package fyers

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"serene/internal/auth"
	"serene/internal/kite"
	"serene/internal/market"
)

// Feed answers the market-data calls serene's jobs made to Kite, from Fyers,
// in Kite's shapes: instrument lists named as Kite names them (NFO, BFO, MCX,
// NSE, BSE; NIFTY26D2226000CE, "NIFTY 50"), candles, quotes and ticks. A
// Kite instrument token is a Fyers fyToken here, so tokens from one source
// mean nothing to the other. Orders stay with Kite.
type Feed struct {
	AppID string
	Token auth.Secret
	C     *Client

	mu      sync.Mutex
	masters map[string][]kite.Instrument // by Kite exchange
	tickers map[int64]string             // token -> Fyers ticker
	keys    map[string]string            // "NSE:NIFTY 50" -> NSE:NIFTY50-INDEX

	// KiteKeys maps Kite instrument tokens saved before the switch to their
	// quote keys, so a position opened on a Kite token can still be priced.
	KiteKeys map[int64]string
}

// NewFeed returns a feed on the day's Fyers login.
func NewFeed(appID string, token auth.Secret, lim *Limiter) *Feed {
	return &Feed{AppID: appID, Token: token, C: New(appID, token, lim),
		masters: map[string][]kite.Instrument{}, tickers: map[int64]string{}, keys: map[string]string{}}
}

// masterFiles maps a Kite exchange to its Fyers symbol master, and back.
var masterFiles = map[string]string{"NFO": "NSE_FO", "BFO": "BSE_FO", "MCX": "MCX_COM", "NSE": "NSE_CM", "BSE": "BSE_CM"}

// tokenExchange is the Kite exchange of a fyToken's segment.
var tokenExchange = map[string]string{"1010": "NSE", "1011": "NFO", "1120": "MCX", "1210": "BSE", "1211": "BFO"}

// fyersExchange is the Fyers exchange prefix of a Kite exchange.
var fyersExchange = map[string]string{"NFO": "NSE", "BFO": "BSE", "MCX": "MCX", "NSE": "NSE", "BSE": "BSE"}

// Instruments lists an exchange's instruments as of today, from Fyers' symbol
// master.
func (f *Feed) Instruments(ctx context.Context, exchange string) ([]kite.Instrument, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.load(ctx, exchange)
}

func (f *Feed) load(ctx context.Context, exchange string) ([]kite.Instrument, error) {
	if ins, ok := f.masters[exchange]; ok {
		return ins, nil
	}
	file, ok := masterFiles[exchange]
	if !ok {
		return nil, fmt.Errorf("fyers has no %s instrument list", exchange)
	}
	var idx map[string]string
	if exchange == "NSE" || exchange == "BSE" {
		var err error
		if idx, err = indexNames(ctx); err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.C.PublicURL+"/sym_details/"+file+".csv", nil)
	if err != nil {
		return nil, err
	}
	resp, err := f.C.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fyers symbol master %s: %w", file, errors.Unwrap(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fyers symbol master %s: HTTP %d", file, resp.StatusCode)
	}
	ins, err := ParseKiteMaster(resp.Body, exchange, idx)
	if err != nil {
		return nil, err
	}
	for _, in := range ins {
		f.tickers[in.Token] = fyersExchange[exchange] + ":" + in.ExchangeToken
		f.keys[exchange+":"+in.Symbol] = f.tickers[in.Token]
	}
	f.masters[exchange] = ins
	return ins, nil
}

// ParseKiteMaster reads a Fyers symbol master as Kite instruments of
// exchange. ExchangeToken holds the Fyers ticker without its exchange
// prefix. idx names indices (index_hsm_mapping.json); Kite's index symbol is
// that name in capitals.
// Columns: 0 fyToken, 1 description, 2 instrument type, 3 lot size, 4 tick,
// 8 expiry (epoch), 9 ticker, 13 underlying, 15 strike, 16 option type.
func ParseKiteMaster(r io.Reader, exchange string, idx map[string]string) ([]kite.Instrument, error) {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	var out []kite.Instrument
	for line := 1; ; line++ {
		rec, err := cr.Read()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("symbol master line %d: %w", line, err)
		}
		if len(rec) < 17 {
			continue
		}
		tok, err := strconv.ParseInt(strings.TrimSpace(rec[0]), 10, 64)
		if err != nil {
			continue
		}
		_, sym, ok := strings.Cut(strings.TrimSpace(rec[9]), ":")
		if !ok {
			continue
		}
		in := kite.Instrument{Token: tok, ExchangeToken: sym, Exchange: exchange}
		in.LotSize, _ = strconv.ParseInt(strings.TrimSpace(rec[3]), 10, 64)
		in.TickSize, _ = strconv.ParseFloat(strings.TrimSpace(rec[4]), 64)
		switch exchange {
		case "NSE", "BSE":
			switch {
			case strings.HasSuffix(sym, "-INDEX"):
				name := idx[rec[9]]
				if name == "" {
					name = strings.TrimSuffix(sym, "-INDEX")
				}
				in.Symbol, in.Name, in.Type, in.Segment = strings.ToUpper(name), strings.ToUpper(name), "EQ", "INDICES"
			case exchange == "NSE":
				in.Symbol, in.Name, in.Type, in.Segment = strings.TrimSuffix(sym, "-EQ"), strings.TrimSpace(rec[1]), "EQ", "NSE"
			default: // BSE names a share's group after it: RELIANCE-A
				if i := strings.LastIndexByte(sym, '-'); i > 0 && len(sym)-i <= 3 {
					sym = sym[:i]
				}
				in.Symbol, in.Name, in.Type, in.Segment = sym, strings.TrimSpace(rec[1]), "EQ", "BSE"
			}
		default:
			in.Symbol, in.Name = sym, strings.TrimSpace(rec[13])
			in.Type = strings.TrimSpace(rec[16])
			if in.Type != "CE" && in.Type != "PE" {
				in.Type = "FUT"
			}
			in.Segment = exchange + "-OPT"
			if in.Type == "FUT" {
				in.Segment = exchange + "-FUT"
			}
			if e, err := strconv.ParseInt(strings.TrimSpace(rec[8]), 10, 64); err == nil && e > 0 {
				in.Expiry = market.DateOf(time.Unix(e, 0))
			}
			if k, err := strconv.ParseFloat(strings.TrimSpace(rec[15]), 64); err == nil && k > 0 {
				in.Strike = k
			}
		}
		out = append(out, in)
	}
}

// ticker is a token's Fyers ticker, loading the master its segment is in.
func (f *Feed) ticker(ctx context.Context, token int64) (string, error) {
	if key, ok := f.KiteKeys[token]; ok {
		if t, ok := f.quoteTicker(ctx, key); ok {
			return t, nil
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if t, ok := f.tickers[token]; ok {
		return t, nil
	}
	s := strconv.FormatInt(token, 10)
	ex, ok := tokenExchange[s[:min(4, len(s))]]
	if !ok {
		return "", fmt.Errorf("no fyers symbol for token %d", token)
	}
	if _, err := f.load(ctx, ex); err != nil {
		return "", err
	}
	if t, ok := f.tickers[token]; ok {
		return t, nil
	}
	return "", fmt.Errorf("no fyers symbol for token %d", token)
}

// Symbol is a token's Fyers ticker, for code that talks to Fyers itself.
func (f *Feed) Symbol(ctx context.Context, token int64) (string, error) { return f.ticker(ctx, token) }

// resolution is a Kite interval in Fyers' notation.
var resolution = map[string]Resolution{"minute": "1", "2minute": "2", "3minute": "3", "5minute": "5", "10minute": "10",
	"15minute": "15", "30minute": "30", "60minute": "60", "day": Day}

// Candles returns candles in [from, to], oldest first. Continuous stitches a
// future's expired contracts.
func (f *Feed) Candles(ctx context.Context, token int64, interval string, from, to time.Time, continuous bool) ([]kite.Candle, error) {
	res, ok := resolution[interval]
	if !ok {
		return nil, fmt.Errorf("fyers has no %q candles", interval)
	}
	sym, err := f.ticker(ctx, token)
	if err != nil {
		return nil, err
	}
	deriv := isDerivative(sym)
	cs, err := f.C.Bars(ctx, sym, res, market.DateOf(from), market.DateOf(to), deriv, continuous || !deriv)
	if errors.Is(err, ErrNoData) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	index := strings.HasSuffix(sym, "-INDEX")
	out := make([]kite.Candle, 0, len(cs))
	for _, c := range cs {
		if res == Day { // Fyers stamps a day 05:30 IST (00:00 UTC), Kite 00:00 IST
			c.Time = market.DateOf(c.Time).At(0, 0)
		}
		// Kite's range ends before to: a bar starting at to isn't in it.
		if c.Time.Before(from) || !c.Time.Before(to) {
			continue
		}
		if index { // Kite gives an index no volume
			c.Volume = 0
		}
		out = append(out, kite.Candle{Time: c.Time, Open: c.Open, High: c.High, Low: c.Low, Close: c.Close, Volume: c.Volume, OI: c.OI})
	}
	return out, nil
}

// isDerivative tells a future (…FUT) or option (…26000CE) ticker from a
// share's (NSE:BAJAJ-AUTO-EQ) or an index's.
func isDerivative(ticker string) bool {
	if strings.HasSuffix(ticker, "FUT") {
		return true
	}
	n := len(ticker)
	return n > 3 && (strings.HasSuffix(ticker, "CE") || strings.HasSuffix(ticker, "PE")) && ticker[n-3] >= '0' && ticker[n-3] <= '9'
}

// quoteTicker maps a Kite quote key to a Fyers ticker.
func (f *Feed) quoteTicker(ctx context.Context, key string) (string, bool) {
	ex, sym, ok := strings.Cut(key, ":")
	if !ok {
		return "", false
	}
	switch ex {
	case "NFO", "BFO", "MCX":
		return fyersExchange[ex] + ":" + sym, true
	case "NSE", "BSE":
		f.mu.Lock()
		defer f.mu.Unlock()
		if _, err := f.load(ctx, ex); err != nil {
			return "", false
		}
		t, ok := f.keys[key]
		return t, ok
	}
	return "", false
}

// Quotes is a snapshot of each key's market, as Kite's quote gives it, read
// from Fyers' data socket. A key Fyers doesn't know is left out.
func (f *Feed) Quotes(ctx context.Context, keys []string) (map[string]kite.Quote, error) {
	byTicker := map[string][]string{}
	var tickers []string
	for _, k := range keys {
		t, ok := f.quoteTicker(ctx, k)
		if !ok {
			continue
		}
		if _, seen := byTicker[t]; !seen {
			tickers = append(tickers, t)
		}
		byTicker[t] = append(byTicker[t], k)
	}
	out := map[string]kite.Quote{}
	if len(tickers) == 0 {
		return out, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	s, err := DialData(ctx, f.AppID, f.Token)
	if err != nil {
		return nil, err
	}
	defer s.Close()
	unknown, err := s.Subscribe(ctx, tickers)
	if err != nil {
		return nil, err
	}
	want := len(tickers) - len(unknown)
	got := map[string]bool{}
	for len(got) < want {
		ticks, err := s.Read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("fyers quotes: %d of %d came in 30s", len(got), want)
			}
			return nil, err
		}
		for _, t := range ticks {
			if got[t.Ticker] {
				continue
			}
			got[t.Ticker] = true
			for _, k := range byTicker[t.Ticker] {
				out[k] = KiteQuote(t)
			}
		}
	}
	return out, nil
}

// KiteQuote is a socket tick as a Kite quote: OHLC.Close is the previous
// day's close, as Kite's is, and the depth is the best bid and offer only.
func KiteQuote(t SocketTick) kite.Quote {
	q := kite.Quote{Last: t.LTP, Volume: t.Volume, AvgPrice: t.Avg, BuyQty: t.BuyQty, SellQty: t.SellQty, OI: float64(t.OI),
		OHLC: kite.OHLC{Open: t.Open, High: t.High, Low: t.Low, Close: t.PrevClose}}
	q.Timestamp.Time, q.LastTradeTime.Time = t.Exchange, t.LastTrade
	if t.Bid > 0 || t.BidQty > 0 {
		q.Depth.Buy = []kite.Level{{Price: t.Bid, Quantity: t.BidQty}}
	}
	if t.Ask > 0 || t.AskQty > 0 {
		q.Depth.Sell = []kite.Level{{Price: t.Ask, Quantity: t.AskQty}}
	}
	return q
}

// KiteTick is a socket tick as a Kite full-mode tick of token.
func KiteTick(token int64, t SocketTick) kite.Tick {
	return kite.Tick{Token: token, LTP: t.LTP, LastQty: t.LastQty, Avg: t.Avg, Volume: t.Volume, BuyQty: t.BuyQty,
		SellQty: t.SellQty, Open: t.Open, High: t.High, Low: t.Low, Close: t.PrevClose, LastTrade: t.LastTrade, OI: t.OI,
		Exchange: t.Exchange, Bid: t.Bid, Ask: t.Ask, BidQty: t.BidQty, AskQty: t.AskQty}
}

// FeedTicker streams Kite-shaped ticks of tokens from Fyers' data socket.
type FeedTicker struct {
	f      *Feed
	s      *DataSocket
	mu     sync.Mutex       // Subscribe may run while Read does
	tokens map[string]int64 // ticker -> token
}

// Ticker opens a tick stream.
func (f *Feed) Ticker(ctx context.Context) (*FeedTicker, error) {
	s, err := DialData(ctx, f.AppID, f.Token)
	if err != nil {
		return nil, err
	}
	return &FeedTicker{f: f, s: s, tokens: map[string]int64{}}, nil
}

// Subscribe follows tokens from this feed's instrument lists.
func (t *FeedTicker) Subscribe(ctx context.Context, tokens []int64) error {
	var tickers []string
	for _, tok := range tokens {
		sym, err := t.f.ticker(ctx, tok)
		if err != nil {
			return err
		}
		t.mu.Lock()
		t.tokens[sym] = tok
		t.mu.Unlock()
		tickers = append(tickers, sym)
	}
	unknown, err := t.s.Subscribe(ctx, tickers)
	if err != nil {
		return err
	}
	if len(unknown) > 0 {
		return fmt.Errorf("fyers doesn't know %s", strings.Join(unknown, ", "))
	}
	return nil
}

// Read waits for the next ticks. Cancelling ctx closes the connection.
func (t *FeedTicker) Read(ctx context.Context) ([]kite.Tick, error) {
	ticks, err := t.s.Read(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]kite.Tick, 0, len(ticks))
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, st := range ticks {
		if tok, ok := t.tokens[st.Ticker]; ok {
			out = append(out, KiteTick(tok, st))
		}
	}
	return out, nil
}

// Close ends the stream.
func (t *FeedTicker) Close() error { return t.s.Close() }
