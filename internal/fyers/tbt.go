package fyers

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/encoding/protowire"

	"serene/internal/auth"
	"serene/internal/depth"
)

// Fyers' tick-by-tick (TBT) socket streams 50-level depth of NSE F&O and
// equity symbols (fyers.in/api-docs/v3, "Tick by Tick socket"; the message
// schema is public.fyers.in/tbtproto/1.0.0/msg.proto). A Standard account
// may follow 1 symbol, a Prime account 15 (5 per connection). The first
// packet of a symbol is a snapshot; later ones carry only the levels that
// changed, each keyed by its level number 0–49 (the fyers_apiv3 SDK's
// tbt_ws.py merges them field by field).

// TBTURL is the socket used when the URL lookup fails, as the SDK does.
const TBTURL = "wss://rtsocket-api.fyers.in/versova"

// tbtURLLookup returns the socket URL to use (the SDK asks for it first).
const tbtURLLookup = "https://api-t1.fyers.in/indus/home/tbtws"

// TBTDepthLevels is the TBT depth.
const TBTDepthLevels = 50

// TBTMessage is one decoded SocketMessage.
type TBTMessage struct {
	Type     int
	Snapshot bool
	Error    bool
	Msg      string
	Feeds    []TBTFeed
}

// TBTFeed is one symbol's MarketFeed, depth part only.
type TBTFeed struct {
	Key      string // the feeds map key
	Ticker   string
	Token    string
	Snapshot bool
	Seq      uint64
	FeedTime uint64 // as sent: the exchange-side time
	SendTime uint64
	HasDepth bool
	TBQ, TSQ *uint64
	Asks     []TBTLevel
	Bids     []TBTLevel
}

// TBTLevel is a MarketLevel: each field is nil when the packet leaves it out
// (unchanged).
type TBTLevel struct {
	Num    *uint32
	Price  *int64 // paise
	Qty    *uint32
	Orders *uint32
}

// ParseTBT decodes one binary frame.
func ParseTBT(b []byte) (TBTMessage, error) {
	var m TBTMessage
	err := fields(b, func(num protowire.Number, typ protowire.Type, v uint64, raw []byte) error {
		switch num {
		case 1:
			m.Type = int(v)
		case 2:
			var key string
			var f TBTFeed
			if err := fields(raw, func(n protowire.Number, _ protowire.Type, _ uint64, r []byte) error {
				switch n {
				case 1:
					key = string(r)
				case 2:
					var err error
					f, err = parseTBTFeed(r)
					return err
				}
				return nil
			}); err != nil {
				return err
			}
			f.Key = key
			m.Feeds = append(m.Feeds, f)
		case 3:
			m.Snapshot = v != 0
		case 4:
			m.Msg = string(raw)
		case 5:
			m.Error = v != 0
		}
		return nil
	})
	// Fyers marks a snapshot on the message, not on each feed (seen
	// 2026-12-02): every feed of a snapshot message is one.
	for i := range m.Feeds {
		m.Feeds[i].Snapshot = m.Feeds[i].Snapshot || m.Snapshot
	}
	return m, err
}

func parseTBTFeed(b []byte) (TBTFeed, error) {
	var f TBTFeed
	err := fields(b, func(num protowire.Number, _ protowire.Type, v uint64, raw []byte) error {
		switch num {
		case 5:
			f.HasDepth = true
			return fields(raw, func(n protowire.Number, _ protowire.Type, _ uint64, r []byte) error {
				switch n {
				case 1, 2:
					u, err := wrapped(r)
					if err != nil {
						return err
					}
					if n == 1 {
						f.TBQ = &u
					} else {
						f.TSQ = &u
					}
				case 3, 4:
					l, err := parseTBTLevel(r)
					if err != nil {
						return err
					}
					if n == 3 {
						f.Asks = append(f.Asks, l)
					} else {
						f.Bids = append(f.Bids, l)
					}
				}
				return nil
			})
		case 6, 7:
			u, err := wrapped(raw)
			if err != nil {
				return err
			}
			if num == 6 {
				f.FeedTime = u
			} else {
				f.SendTime = u
			}
		case 8:
			f.Token = string(raw)
		case 9:
			f.Seq = v
		case 10:
			f.Snapshot = v != 0
		case 11:
			f.Ticker = string(raw)
		}
		return nil
	})
	return f, err
}

func parseTBTLevel(b []byte) (TBTLevel, error) {
	var l TBTLevel
	err := fields(b, func(num protowire.Number, _ protowire.Type, _ uint64, raw []byte) error {
		u, err := wrapped(raw)
		if err != nil {
			return err
		}
		switch num {
		case 1:
			p := int64(u)
			l.Price = &p
		case 2:
			q := uint32(u)
			l.Qty = &q
		case 3:
			o := uint32(u)
			l.Orders = &o
		case 4:
			n := uint32(u)
			l.Num = &n
		}
		return nil
	})
	return l, err
}

// wrapped is the value of a google.protobuf wrapper message (field 1, a
// varint; absent means 0).
func wrapped(b []byte) (uint64, error) {
	var out uint64
	err := fields(b, func(num protowire.Number, _ protowire.Type, v uint64, _ []byte) error {
		if num == 1 {
			out = v
		}
		return nil
	})
	return out, err
}

// fields walks a protobuf message: fn gets each field's varint (or fixed)
// value, or its bytes for length-delimited fields.
func fields(b []byte, fn func(num protowire.Number, typ protowire.Type, v uint64, raw []byte) error) error {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return fmt.Errorf("protobuf: bad tag: %w", protowire.ParseError(n))
		}
		b = b[n:]
		var v uint64
		var raw []byte
		switch typ {
		case protowire.VarintType:
			v, n = protowire.ConsumeVarint(b)
		case protowire.Fixed64Type:
			v, n = protowire.ConsumeFixed64(b)
		case protowire.Fixed32Type:
			var x uint32
			x, n = protowire.ConsumeFixed32(b)
			v = uint64(x)
		case protowire.BytesType:
			raw, n = protowire.ConsumeBytes(b)
		default:
			n = protowire.ConsumeFieldValue(num, typ, b)
		}
		if n < 0 {
			return fmt.Errorf("protobuf: field %d: %w", num, protowire.ParseError(n))
		}
		b = b[n:]
		if err := fn(num, typ, v, raw); err != nil {
			return err
		}
	}
	return nil
}

// TBTBook merges a symbol's snapshot and diff packets into its 50-level book.
type TBTBook struct {
	bids, asks [TBTDepthLevels]depth.Level
	tbq, tsq   int64
	ready      bool // a snapshot has come
	Seq        uint64
}

// Apply merges f and reports whether the book is ready (a snapshot came).
// A snapshot clears the book first.
func (bk *TBTBook) Apply(f TBTFeed) bool {
	if !f.HasDepth {
		return bk.ready
	}
	if f.Snapshot {
		*bk = TBTBook{ready: true}
	}
	bk.Seq = f.Seq
	if f.TBQ != nil {
		bk.tbq = int64(*f.TBQ)
	}
	if f.TSQ != nil {
		bk.tsq = int64(*f.TSQ)
	}
	merge := func(side *[TBTDepthLevels]depth.Level, ls []TBTLevel) {
		for _, l := range ls {
			if l.Num == nil || *l.Num >= TBTDepthLevels {
				continue
			}
			x := &side[*l.Num]
			if l.Price != nil {
				x.Price = *l.Price
			}
			if l.Qty != nil {
				x.Qty = int64(*l.Qty)
			}
			if l.Orders != nil {
				x.Orders = int64(*l.Orders)
			}
		}
	}
	merge(&bk.bids, f.Bids)
	merge(&bk.asks, f.Asks)
	return bk.ready
}

// Book is the merged book, best first. Empty levels are left out, and each
// side is sorted by price in case a level's number isn't its rank.
func (bk *TBTBook) Book() depth.Book {
	b := depth.Book{TBQ: bk.tbq, TSQ: bk.tsq}
	for _, l := range bk.bids {
		if l.Price > 0 && l.Qty > 0 {
			b.Bids = append(b.Bids, l)
		}
	}
	for _, l := range bk.asks {
		if l.Price > 0 && l.Qty > 0 {
			b.Asks = append(b.Asks, l)
		}
	}
	slices.SortStableFunc(b.Bids, func(x, y depth.Level) int { return cmp.Compare(y.Price, x.Price) })
	slices.SortStableFunc(b.Asks, func(x, y depth.Level) int { return cmp.Compare(x.Price, y.Price) })
	return b
}

// FeedTime converts a TBT feed_time to a time: Fyers sends epoch seconds or
// milliseconds; both are accepted.
func FeedTime(v uint64) time.Time {
	switch {
	case v == 0:
		return time.Time{}
	case v > 1e15:
		return time.UnixMicro(int64(v))
	case v > 1e12:
		return time.UnixMilli(int64(v))
	}
	return time.Unix(int64(v), 0)
}

// TBT is one TBT socket connection.
type TBT struct {
	conn *websocket.Conn
	mu   sync.Mutex
}

// DialTBT connects with appID:token, pinging every 10 s (as the SDK does)
// until ctx ends or the connection closes.
func DialTBT(ctx context.Context, appID string, token auth.Secret) (*TBT, error) {
	authz := appID + ":" + token.Reveal()
	u := tbtSocketURL(ctx, authz)
	dctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(dctx, u, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {authz}}})
	if err != nil {
		if resp != nil && (resp.StatusCode == 401 || resp.StatusCode == 403) {
			return nil, ErrAuth
		}
		return nil, fmt.Errorf("fyers tbt: dial %s: %w", u, err)
	}
	conn.SetReadLimit(1 << 24)
	t := &TBT{conn: conn}
	go func() {
		tk := time.NewTicker(10 * time.Second)
		defer tk.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tk.C:
				if t.write(ctx, websocket.MessageText, []byte("ping")) != nil {
					return
				}
			}
		}
	}()
	return t, nil
}

func tbtSocketURL(ctx context.Context, authz string) string {
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodGet, tbtURLLookup, nil)
	if err != nil {
		return TBTURL
	}
	req.Header.Set("Authorization", authz)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return TBTURL
	}
	defer resp.Body.Close()
	var out struct {
		Data struct {
			URL string `json:"socket_url"`
		} `json:"data"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&out) != nil || out.Data.URL == "" {
		return TBTURL
	}
	return out.Data.URL
}

func (t *TBT) write(ctx context.Context, typ websocket.MessageType, b []byte) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.conn.Write(ctx, typ, b)
}

// Subscribe asks for depth of symbols on channel, then resumes the channel
// (nothing streams until it is resumed).
func (t *TBT) Subscribe(ctx context.Context, symbols []string, channel string) error {
	for _, m := range []any{
		map[string]any{"type": 1, "data": map[string]any{"subs": 1, "symbols": symbols, "mode": "depth", "channel": channel}},
		map[string]any{"type": 2, "data": map[string]any{"resumeChannels": []string{channel}, "pauseChannels": []string{}}},
	} {
		b, err := json.Marshal(m)
		if err != nil {
			return err
		}
		if err := t.write(ctx, websocket.MessageText, b); err != nil {
			return fmt.Errorf("fyers tbt: subscribe: %w", err)
		}
	}
	return nil
}

// Read waits for the next binary frame and returns its bytes; text frames
// (pong, acknowledgements) come back with text true.
func (t *TBT) Read(ctx context.Context) (b []byte, text bool, err error) {
	typ, b, err := t.conn.Read(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("fyers tbt: %w", err)
	}
	return b, typ == websocket.MessageText, nil
}

// Close ends the connection.
func (t *TBT) Close() error { return t.conn.Close(websocket.StatusNormalClosure, "") }
