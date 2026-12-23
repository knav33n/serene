package upstox

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/protobuf/encoding/protowire"

	"serene/internal/depth"
)

// Upstox's market data feed v3 (upstox.com/developer/api-documentation/v3/
// get-market-data-feed; schema assets.upstox.com/feed/market-data-feed/v3/
// MarketDataFeed.proto): an authorize call returns a one-time wss URL;
// subscriptions are JSON sent as binary frames; replies are FeedResponse
// protobufs. Mode full gives 5 levels; full_d30 gives 30 and needs Upstox
// Plus. The first message is the market status, the second a snapshot.

// Feed modes.
const (
	ModeFull    = "full"
	ModeFullD30 = "full_d30"
)

// FeedURL authorizes a market data feed connection and returns its one-time
// websocket URL.
func (c *Client) FeedURL(ctx context.Context) (string, error) {
	var out struct {
		URL string `json:"authorized_redirect_uri"`
	}
	if err := c.get(ctx, "/v3/feed/market-data-feed/authorize", &out); err != nil {
		return "", fmt.Errorf("upstox feed authorize: %w", err)
	}
	if out.URL == "" {
		return "", fmt.Errorf("upstox feed authorize: no URL")
	}
	return out.URL, nil
}

// FeedMessage is one decoded FeedResponse, depth part only.
type FeedMessage struct {
	Type      int // 0 initial_feed, 1 live_feed, 2 market_info
	CurrentTS int64
	Feeds     []FeedDepth
}

// FeedDepth is one instrument's full feed.
type FeedDepth struct {
	Key         string
	RequestMode int // 0 ltpc, 1 full_d5, 2 option_greeks, 3 full_d30
	LTP         float64
	LTT         int64   // ms
	VTT         int64   // the day's volume
	ATP         float64 // the day's average traded price, rupees
	TBQ, TSQ    float64
	Levels      []FeedQuote
	HasMarket   bool
}

// FeedQuote is one depth row: the bid and ask at the same rank, prices in
// rupees.
type FeedQuote struct {
	BidQ, AskQ int64
	BidP, AskP float64
}

// ParseFeed decodes one binary frame.
func ParseFeed(b []byte) (FeedMessage, error) {
	var m FeedMessage
	err := pbFields(b, func(num protowire.Number, v uint64, raw []byte) error {
		switch num {
		case 1:
			m.Type = int(v)
		case 2:
			var f FeedDepth
			if err := pbFields(raw, func(n protowire.Number, _ uint64, r []byte) error {
				switch n {
				case 1:
					f.Key = string(r)
				case 2:
					return parseFeed(r, &f)
				}
				return nil
			}); err != nil {
				return err
			}
			m.Feeds = append(m.Feeds, f)
		case 3:
			m.CurrentTS = int64(v)
		}
		return nil
	})
	return m, err
}

// parseFeed reads a Feed (field 2 of the map entry).
func parseFeed(b []byte, f *FeedDepth) error {
	return pbFields(b, func(num protowire.Number, v uint64, raw []byte) error {
		switch num {
		case 1: // ltpc only
			return parseLTPC(raw, f)
		case 2: // fullFeed
			return pbFields(raw, func(n protowire.Number, _ uint64, r []byte) error {
				if n != 1 { // marketFF; indexFF has no depth
					return nil
				}
				f.HasMarket = true
				return pbFields(r, func(n protowire.Number, v uint64, r []byte) error {
					switch n {
					case 1:
						return parseLTPC(r, f)
					case 2: // marketLevel
						return pbFields(r, func(n protowire.Number, _ uint64, r []byte) error {
							if n != 1 {
								return nil
							}
							var q FeedQuote
							err := pbFields(r, func(n protowire.Number, v uint64, _ []byte) error {
								switch n {
								case 1:
									q.BidQ = int64(v)
								case 2:
									q.BidP = math.Float64frombits(v)
								case 3:
									q.AskQ = int64(v)
								case 4:
									q.AskP = math.Float64frombits(v)
								}
								return nil
							})
							f.Levels = append(f.Levels, q)
							return err
						})
					case 5:
						f.ATP = math.Float64frombits(v)
					case 6:
						f.VTT = int64(v)
					case 9:
						f.TBQ = math.Float64frombits(v)
					case 10:
						f.TSQ = math.Float64frombits(v)
					}
					return nil
				})
			})
		case 4:
			f.RequestMode = int(v)
		}
		return nil
	})
}

func parseLTPC(b []byte, f *FeedDepth) error {
	return pbFields(b, func(n protowire.Number, v uint64, _ []byte) error {
		switch n {
		case 1:
			f.LTP = math.Float64frombits(v)
		case 2:
			f.LTT = int64(v)
		}
		return nil
	})
}

// Book is f's depth as a book, best first, prices in paise.
func (f FeedDepth) Book() depth.Book {
	b := depth.Book{Feed: "upstox", Symbol: f.Key, TBQ: int64(f.TBQ), TSQ: int64(f.TSQ)}
	if f.LTT > 0 {
		b.Exch = time.UnixMilli(f.LTT)
	}
	for _, q := range f.Levels {
		if q.BidQ > 0 && q.BidP > 0 {
			b.Bids = append(b.Bids, depth.Level{Price: paise(q.BidP), Qty: q.BidQ})
		}
		if q.AskQ > 0 && q.AskP > 0 {
			b.Asks = append(b.Asks, depth.Level{Price: paise(q.AskP), Qty: q.AskQ})
		}
	}
	return b
}

func paise(r float64) int64 { return int64(math.Round(r * 100)) }

// pbFields walks a protobuf message: fn gets each field's varint or fixed
// value, or the bytes of a length-delimited field.
func pbFields(b []byte, fn func(num protowire.Number, v uint64, raw []byte) error) error {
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
		if err := fn(num, v, raw); err != nil {
			return err
		}
	}
	return nil
}

// Feed is one market data feed connection.
type Feed struct{ conn *websocket.Conn }

// DialFeed authorizes and connects.
func (c *Client) DialFeed(ctx context.Context) (*Feed, error) {
	u, err := c.FeedURL(ctx)
	if err != nil {
		return nil, err
	}
	dctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(dctx, u, nil)
	if err != nil {
		// The URL carries a one-time code: don't print it.
		return nil, fmt.Errorf("upstox feed: dial failed (%T)", err)
	}
	conn.SetReadLimit(1 << 24)
	return &Feed{conn: conn}, nil
}

// Subscribe asks for keys in mode.
func (f *Feed) Subscribe(ctx context.Context, keys []string, mode string) error {
	b, err := json.Marshal(map[string]any{"guid": strconv.FormatInt(time.Now().UnixNano(), 36), "method": "sub",
		"data": map[string]any{"mode": mode, "instrumentKeys": keys}})
	if err != nil {
		return err
	}
	if err := f.conn.Write(ctx, websocket.MessageBinary, b); err != nil {
		return fmt.Errorf("upstox feed: subscribe: %w", err)
	}
	return nil
}

// Read waits for the next frame and returns its bytes.
func (f *Feed) Read(ctx context.Context) (b []byte, text bool, err error) {
	typ, b, err := f.conn.Read(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("upstox feed: %w", err)
	}
	return b, typ == websocket.MessageText, nil
}

// Close ends the connection.
func (f *Feed) Close() error { return f.conn.Close(websocket.StatusNormalClosure, "") }
