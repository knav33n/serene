package fyers

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"serene/internal/auth"
	"serene/internal/market"
)

// Fyers' data socket streams quotes in its own binary framing ("HSM"), ported
// here from the fyers_apiv3 SDK's FyersWebsocket/data_ws.py (3.3.0). A symbol
// is named on the socket by a topic: sf|<segment>|<exchange token> for a
// tradable symbol, if|<segment>|<index name> for an index. Subscribing gives
// a snapshot of every field, then updates of the fields that changed.

// DataSocketURL is the socket.
const DataSocketURL = "wss://socket.fyers.in/hsm/v1-5/prod"

const (
	symbolTokenURL = "https://api-t1.fyers.in/data/symbol-token"
	indexMapURL    = "https://public.fyers.in/sym_details/index_hsm_mapping.json"
	socketSource   = "serene"
	socketChannel  = 11
	noValue        = math.MinInt32 // a field the frame leaves unset
)

// segments maps a fyToken's first four digits to the socket's segment.
var segments = map[string]string{"1010": "nse_cm", "1011": "nse_fo", "1120": "mcx_fo", "1210": "bse_cm",
	"1012": "cde_fo", "1211": "bse_fo", "1212": "bcs_fo", "1020": "nse_com"}

// The fields of a symbol's and an index's frames, in order (the SDK's
// map.json data_val and index_val).
const (
	fLTP = iota
	fVolume
	fLastTradeTime
	fFeedTime
	fBidQty
	fAskQty
	fBid
	fAsk
	fLastQty
	fBuyQty
	fSellQty
	fAvg
	fOI
	fLow
	fHigh
	fYearHigh
	fYearLow
	fLowerCkt
	fUpperCkt
	fOpen
	fPrevClose
	symbolFields
)

const (
	iLTP = iota
	iPrevClose
	iFeedTime
	iHigh
	iLow
	iOpen
	indexFields
)

// SocketTick is a symbol's state after a frame: an index has only LTP, Open,
// High, Low, PrevClose and Exchange.
type SocketTick struct {
	Ticker              string
	Index               bool
	LTP, Avg            float64
	Open, High, Low     float64
	PrevClose           float64
	Bid, Ask            float64
	Volume, LastQty     int64
	BuyQty, SellQty, OI int64
	BidQty, AskQty      int64
	LastTrade, Exchange time.Time
}

type topic struct {
	name, ticker string
	index        bool
	vals         []int32
	set          []bool
	multiplier   uint16
	precision    uint8
}

func (t *topic) tick() SocketTick {
	div := math.Pow10(int(t.precision)) * float64(max(t.multiplier, 1))
	px := func(i int) float64 {
		if !t.set[i] {
			return 0
		}
		return float64(t.vals[i]) / div
	}
	n := func(i int) int64 {
		if !t.set[i] {
			return 0
		}
		return int64(t.vals[i])
	}
	at := func(i int) time.Time {
		if !t.set[i] || t.vals[i] <= 0 {
			return time.Time{}
		}
		return time.Unix(int64(t.vals[i]), 0).In(market.IST)
	}
	if t.index {
		return SocketTick{Ticker: t.ticker, Index: true, LTP: px(iLTP), PrevClose: px(iPrevClose), Exchange: at(iFeedTime),
			High: px(iHigh), Low: px(iLow), Open: px(iOpen)}
	}
	return SocketTick{Ticker: t.ticker, LTP: px(fLTP), Volume: n(fVolume), LastTrade: at(fLastTradeTime), Exchange: at(fFeedTime),
		BidQty: n(fBidQty), AskQty: n(fAskQty), Bid: px(fBid), Ask: px(fAsk), LastQty: n(fLastQty), BuyQty: n(fBuyQty),
		SellQty: n(fSellQty), Avg: px(fAvg), OI: n(fOI), Low: px(fLow), High: px(fHigh), Open: px(fOpen), PrevClose: px(fPrevClose)}
}

// DataSocket is one connection.
type DataSocket struct {
	conn  *websocket.Conn
	token auth.Secret // the bare access token, for the symbol lookup
	wmu   sync.Mutex

	ackEvery, updates int
	names             map[string]*topic // topic name -> state, for every subscribed one
	nmu               sync.Mutex        // guards names
	ids               map[uint16]*topic // the frames' topic ids, once a snapshot names them
	stop              chan struct{}
}

// DialData connects and logs in with appID:token.
func DialData(ctx context.Context, appID string, token auth.Secret) (*DataSocket, error) {
	dctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(dctx, DataSocketURL, nil)
	if err != nil {
		return nil, fmt.Errorf("fyers data socket: dial: %w", err)
	}
	conn.SetReadLimit(1 << 24)
	s := &DataSocket{conn: conn, token: token, names: map[string]*topic{}, ids: map[uint16]*topic{}, stop: make(chan struct{})}
	if err := s.write(dctx, authMsg(appID+":"+token.Reveal())); err != nil {
		conn.CloseNow()
		return nil, err
	}
	for {
		_, b, err := conn.Read(dctx)
		if err != nil {
			conn.CloseNow()
			return nil, fmt.Errorf("fyers data socket: no login reply: %w", err)
		}
		if len(b) < 3 {
			continue
		}
		switch b[2] {
		case 1:
			ok, ack, err := parseAuth(b)
			if err != nil || !ok {
				conn.CloseNow()
				if err == nil {
					err = errors.New("refused the token")
				}
				return nil, fmt.Errorf("fyers data socket: login: %w", err)
			}
			s.ackEvery = ack
			if err := s.write(dctx, modeMsg(70)); err != nil { // full mode
				conn.CloseNow()
				return nil, err
			}
			go s.ping()
			return s, nil
		case 51:
			conn.CloseNow()
			return nil, fmt.Errorf("fyers data socket: login: %s", customMsg(b))
		}
	}
}

func (s *DataSocket) write(ctx context.Context, b []byte) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if err := s.conn.Write(ctx, websocket.MessageBinary, b); err != nil {
		return fmt.Errorf("fyers data socket: %w", err)
	}
	return nil
}

func (s *DataSocket) ping() {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.stop:
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			err := s.write(ctx, []byte{0, 1, 11})
			cancel()
			if err != nil {
				return
			}
		}
	}
}

// Close ends the connection.
func (s *DataSocket) Close() error {
	select {
	case <-s.stop:
	default:
		close(s.stop)
	}
	return s.conn.Close(websocket.StatusNormalClosure, "")
}

// Subscribe follows tickers such as NSE:NIFTY26D2226000CE or
// NSE:NIFTY50-INDEX. It returns the tickers Fyers doesn't know.
func (s *DataSocket) Subscribe(ctx context.Context, tickers []string) ([]string, error) {
	var topics []string
	var unknown []string
	var idx map[string]string
	for chunk := range slicesChunk(tickers, 500) {
		valid, bad, err := symbolTokens(ctx, s.token, chunk)
		if err != nil {
			return nil, err
		}
		unknown = append(unknown, bad...)
		for ticker, fy := range valid {
			seg, ok := segments[fy[:min(4, len(fy))]]
			if !ok || len(fy) <= 10 {
				unknown = append(unknown, ticker)
				continue
			}
			t := &topic{ticker: ticker}
			if strings.HasSuffix(ticker, "-INDEX") {
				if idx == nil {
					if idx, err = indexNames(ctx); err != nil {
						idx = map[string]string{}
					}
				}
				name := idx[ticker]
				if name == "" {
					_, rest, _ := strings.Cut(ticker, ":")
					name = strings.TrimSuffix(rest, "-INDEX")
				}
				t.name, t.index = "if|"+seg+"|"+name, true
				t.vals, t.set = make([]int32, indexFields), make([]bool, indexFields)
			} else {
				t.name = "sf|" + seg + "|" + fy[10:]
				t.vals, t.set = make([]int32, symbolFields), make([]bool, symbolFields)
			}
			s.nmu.Lock() // Read may be looking names up
			if _, have := s.names[t.name]; !have {
				s.names[t.name] = t
				topics = append(topics, t.name)
			}
			s.nmu.Unlock()
		}
	}
	for chunk := range slicesChunk(topics, 1500) {
		if err := s.write(ctx, subscribeMsg(chunk)); err != nil {
			return unknown, err
		}
	}
	return unknown, nil
}

func slicesChunk(v []string, n int) func(func([]string) bool) {
	return func(yield func([]string) bool) {
		for len(v) > 0 {
			k := min(n, len(v))
			if !yield(v[:k]) {
				return
			}
			v = v[k:]
		}
	}
}

// Read waits for the next frame and returns the ticks it changed.
func (s *DataSocket) Read(ctx context.Context) ([]SocketTick, error) {
	for {
		_, b, err := s.conn.Read(ctx)
		if err != nil {
			return nil, fmt.Errorf("fyers data socket: %w", err)
		}
		if len(b) < 3 {
			continue
		}
		switch b[2] {
		case 4: // subscribe
			if len(b) >= 8 && b[7] != 'K' {
				return nil, errors.New("fyers data socket: subscription refused")
			}
		case 51:
			return nil, fmt.Errorf("fyers data socket: %s", customMsg(b))
		case 6:
			ticks, err := s.feed(ctx, b)
			if err != nil {
				return nil, err
			}
			if len(ticks) > 0 {
				return ticks, nil
			}
		}
	}
}

// feed applies one data frame.
func (s *DataSocket) feed(ctx context.Context, b []byte) ([]SocketTick, error) {
	if len(b) < 9 {
		return nil, nil
	}
	if s.ackEvery > 0 {
		s.updates++
		if s.updates == s.ackEvery {
			s.updates = 0
			if err := s.write(ctx, ackMsg(binary.BigEndian.Uint32(b[3:7]))); err != nil {
				return nil, err
			}
		}
	}
	r := &reader{b: b, off: 9}
	n := int(binary.BigEndian.Uint16(b[7:9]))
	var out []SocketTick
	for range n {
		kind := r.u8()
		switch kind {
		case 83: // snapshot
			id := r.u16le()
			name := r.str()
			s.nmu.Lock()
			t := s.names[name]
			s.nmu.Unlock()
			count := int(r.u8())
			vals := make([]int32, count)
			for i := range vals {
				vals[i] = r.i32()
			}
			r.skip(2)
			mult := r.u16()
			prec := r.u8()
			r.str() // exchange
			r.str() // exchange token
			r.str() // symbol
			if r.err != nil {
				return out, fmt.Errorf("fyers data socket: short snapshot frame")
			}
			if t == nil { // a depth topic, or one this connection didn't ask for
				continue
			}
			s.ids[id] = t
			t.multiplier, t.precision = mult, prec
			for i := range min(count, len(t.vals)) {
				if vals[i] != noValue {
					t.vals[i], t.set[i] = vals[i], true
				}
			}
			out = append(out, t.tick())
		case 85: // update
			id := r.u16le()
			count := int(r.u8())
			t := s.ids[id]
			changed := false
			for i := range count {
				v := r.i32()
				if t != nil && i < len(t.vals) && v != noValue && (!t.set[i] || t.vals[i] != v) {
					t.vals[i], t.set[i], changed = v, true, true
				}
			}
			if r.err != nil {
				return out, fmt.Errorf("fyers data socket: short update frame")
			}
			if changed {
				out = append(out, t.tick())
			}
		default:
			return out, nil // unknown packet kind: the rest can't be read
		}
	}
	return out, nil
}

type reader struct {
	b   []byte
	off int
	err error
}

func (r *reader) take(n int) []byte {
	if r.err != nil || r.off+n > len(r.b) {
		r.err = io.ErrUnexpectedEOF
		return make([]byte, n)
	}
	v := r.b[r.off : r.off+n]
	r.off += n
	return v
}
func (r *reader) skip(n int)    { r.take(n) }
func (r *reader) u8() uint8     { return r.take(1)[0] }
func (r *reader) u16() uint16   { return binary.BigEndian.Uint16(r.take(2)) }
func (r *reader) u16le() uint16 { return binary.LittleEndian.Uint16(r.take(2)) } // the SDK reads topic ids in native order
func (r *reader) i32() int32    { return int32(binary.BigEndian.Uint32(r.take(4))) }
func (r *reader) str() string   { return string(r.take(int(r.u8()))) }

// field appends one id, 2-byte length, value field.
func field(buf *bytes.Buffer, id byte, v []byte) {
	buf.WriteByte(id)
	_ = binary.Write(buf, binary.BigEndian, uint16(len(v)))
	buf.Write(v)
}

func authMsg(token string) []byte {
	var body bytes.Buffer
	body.Write([]byte{1, 4})
	field(&body, 1, []byte(token))
	field(&body, 2, []byte("P"))
	field(&body, 3, []byte{1})
	field(&body, 4, []byte(socketSource))
	out := binary.BigEndian.AppendUint16(nil, uint16(body.Len()))
	return append(out, body.Bytes()...)
}

// modeMsg sets the channel's mode: 70 full, 76 lite.
func modeMsg(mode byte) []byte {
	var b bytes.Buffer
	b.Write([]byte{0, 0, 12, 2})
	field(&b, 1, binary.BigEndian.AppendUint64(nil, 1<<socketChannel))
	field(&b, 2, []byte{mode})
	return b.Bytes()
}

func subscribeMsg(topics []string) []byte {
	var scrips bytes.Buffer
	_ = binary.Write(&scrips, binary.BigEndian, uint16(len(topics)))
	for _, t := range topics {
		scrips.WriteByte(byte(len(t)))
		scrips.WriteString(t)
	}
	var body bytes.Buffer
	body.Write([]byte{4, 2})
	field(&body, 1, scrips.Bytes())
	field(&body, 2, []byte{socketChannel})
	out := binary.BigEndian.AppendUint16(nil, uint16(body.Len()))
	return append(out, body.Bytes()...)
}

func ackMsg(n uint32) []byte {
	b := []byte{0, 9, 3, 1, 1, 0, 4}
	return binary.BigEndian.AppendUint32(b, n)
}

// parseAuth reads the login reply: K for success, then how many data frames
// to take before each acknowledgement.
func parseAuth(b []byte) (ok bool, ackEvery int, err error) {
	r := &reader{b: b, off: 5}
	n := int(r.u16())
	ok = string(r.take(n)) == "K"
	r.skip(1)
	r.skip(2)
	ack := r.take(4)
	if r.err != nil {
		return ok, 0, nil
	}
	return ok, int(binary.BigEndian.Uint32(ack)), nil
}

// customMsg reads a type 51 message: code, text, and the request it answers.
func customMsg(b []byte) string {
	if len(b) < 4 {
		return "unreadable message"
	}
	end := min(len(b), 2+int(binary.BigEndian.Uint16(b)))
	code, text := 0, ""
	off := 4
	for range int(b[3]) {
		if off+3 > end {
			break
		}
		id, n := b[off], int(binary.BigEndian.Uint16(b[off+1:]))
		off += 3
		if off+n > end {
			break
		}
		v := b[off : off+n]
		off += n
		switch {
		case id == 1 && n == 4:
			code = int(int32(binary.BigEndian.Uint32(v)))
		case id == 2:
			text = string(v)
		}
	}
	return fmt.Sprintf("%s (%d)", text, code)
}

// symbolTokens asks Fyers for each ticker's fyToken.
func symbolTokens(ctx context.Context, token auth.Secret, tickers []string) (map[string]string, []string, error) {
	body, _ := json.Marshal(map[string][]string{"symbols": tickers})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, symbolTokenURL, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Authorization", token.Reveal())
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("fyers symbol tokens: %w", errors.Unwrap(err))
	}
	defer resp.Body.Close()
	var r struct {
		S       string            `json:"s"`
		Message string            `json:"message"`
		Valid   map[string]string `json:"validSymbol"`
		Invalid []string          `json:"invalidSymbol"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&r); err != nil {
		return nil, nil, fmt.Errorf("fyers symbol tokens: HTTP %d", resp.StatusCode)
	}
	if r.S != "ok" {
		return nil, nil, fmt.Errorf("fyers symbol tokens: %s", r.Message)
	}
	return r.Valid, r.Invalid, nil
}

var (
	indexOnce sync.Mutex
	indexMap  map[string]string
)

// indexNames maps an index ticker to its socket name, e.g.
// NSE:NIFTY50-INDEX to "Nifty 50".
func indexNames(ctx context.Context) (map[string]string, error) {
	indexOnce.Lock()
	defer indexOnce.Unlock()
	if indexMap != nil {
		return indexMap, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, indexMapURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fyers index names: %w", errors.Unwrap(err))
	}
	defer resp.Body.Close()
	m := map[string]string{}
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		return nil, fmt.Errorf("fyers index names: %w", err)
	}
	indexMap = m
	return m, nil
}

// IndexNames is indexNames for other packages.
func IndexNames(ctx context.Context) (map[string]string, error) { return indexNames(ctx) }
