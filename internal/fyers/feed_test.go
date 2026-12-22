package fyers

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"serene/internal/market"
)

// Rows as Fyers' symbol masters have them (2026-12-22).
const (
	nseFO = `101126122971505,NIFTY 29 Dec 26 26000 CE,14,65,0.05,,0915-1530|1815-1915:,2026-12-22,1798538400,NSE:NIFTY26DEC26000CE,10,11,71505,NIFTY,26000,26000.0,CE,101000000026000,None,0,0.0
101126122258738,NIFTY 22 Dec 26 26000 CE,14,65,0.05,,0915-1530|1815-1915:,2026-12-22,1797933600,NSE:NIFTY26D2226000CE,10,11,58738,NIFTY,26000,26000.0,CE,101000000026000,None,0,0.0
101126122935001,NIFTY 29 Dec 26 FUT,11,65,0.1,,0915-1530|1815-1915:,2026-12-22,1798538400,NSE:NIFTY26DECFUT,10,11,35001,NIFTY,26000,-1.0,XX,101000000026000,None,0,0.0
`
	nseCM = `101000000026000,NIFTY50-INDEX,10,0,0.05,,0915-1540|1815-1915:,2026-12-21,,NSE:NIFTY50-INDEX,10,10,26000,NIFTY,26000,-1.0,XX,101000000026000,None,0,0.0
10100000002885,RELIANCE INDUSTRIES LTD,0,1,0.1,INE002A01018,0915-1540|1815-1915:,2026-12-21,,NSE:RELIANCE-EQ,10,10,2885,RELIANCE,2885,-1.0,XX,10100000002885,None,1,3.7
1010000000910,BAJAJ AUTO LIMITED,0,1,0.5,INE917I01010,0915-1540|1815-1915:,2026-12-21,,NSE:BAJAJ-AUTO-EQ,10,10,16669,BAJAJ-AUTO,16669,-1.0,XX,1010000000910,None,1,3.7
`
)

func TestParseKiteMaster(t *testing.T) {
	fo, err := ParseKiteMaster(strings.NewReader(nseFO), "NFO", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(fo) != 3 {
		t.Fatalf("got %d rows", len(fo))
	}
	c := fo[0]
	if c.Symbol != "NIFTY26DEC26000CE" || c.Name != "NIFTY" || c.Type != "CE" || c.Segment != "NFO-OPT" || c.Strike != 26000 ||
		c.LotSize != 65 || c.Exchange != "NFO" || c.Expiry != mustDate("2026-12-29") || c.Token != 101126122971505 {
		t.Errorf("option %+v", c)
	}
	if f := fo[2]; f.Type != "FUT" || f.Segment != "NFO-FUT" || f.Strike != 0 || f.Symbol != "NIFTY26DECFUT" {
		t.Errorf("future %+v", f)
	}
	cm, err := ParseKiteMaster(strings.NewReader(nseCM), "NSE", map[string]string{"NSE:NIFTY50-INDEX": "Nifty 50"})
	if err != nil {
		t.Fatal(err)
	}
	want := []struct{ sym, seg string }{{"NIFTY 50", "INDICES"}, {"RELIANCE", "NSE"}, {"BAJAJ-AUTO", "NSE"}}
	for i, w := range want {
		if cm[i].Symbol != w.sym || cm[i].Segment != w.seg || cm[i].Type != "EQ" {
			t.Errorf("row %d: %+v", i, cm[i])
		}
	}
}

func TestIsDerivative(t *testing.T) {
	for tk, want := range map[string]bool{"NSE:NIFTY26DEC26000CE": true, "NSE:BAJAJ-AUTO26DECFUT": true, "MCX:GOLDM27JANFUT": true,
		"NSE:BAJAJ-AUTO-EQ": false, "NSE:NIFTY50-INDEX": false, "NSE:RELIANCE-EQ": false, "NSE:XYZPE-EQ": false} {
		if isDerivative(tk) != want {
			t.Errorf("isDerivative(%s) != %v", tk, want)
		}
	}
}

// dataFrame builds a data frame of packets.
func dataFrame(packets ...[]byte) []byte {
	var b bytes.Buffer
	b.Write([]byte{0, 0, 6})
	_ = binary.Write(&b, binary.BigEndian, uint32(7)) // message number
	_ = binary.Write(&b, binary.BigEndian, uint16(len(packets)))
	for _, p := range packets {
		b.Write(p)
	}
	return b.Bytes()
}

func snapshot(id uint16, name string, vals []int32, mult uint16, prec uint8) []byte {
	var b bytes.Buffer
	b.WriteByte(83)
	_ = binary.Write(&b, binary.LittleEndian, id)
	b.WriteByte(byte(len(name)))
	b.WriteString(name)
	b.WriteByte(byte(len(vals)))
	for _, v := range vals {
		_ = binary.Write(&b, binary.BigEndian, v)
	}
	b.Write([]byte{0, 0})
	_ = binary.Write(&b, binary.BigEndian, mult)
	b.WriteByte(prec)
	for _, s := range []string{"NSE", "71505", "NIFTY26DEC26000CE"} {
		b.WriteByte(byte(len(s)))
		b.WriteString(s)
	}
	return b.Bytes()
}

func update(id uint16, vals []int32) []byte {
	var b bytes.Buffer
	b.WriteByte(85)
	_ = binary.Write(&b, binary.LittleEndian, id)
	b.WriteByte(byte(len(vals)))
	for _, v := range vals {
		_ = binary.Write(&b, binary.BigEndian, v)
	}
	return b.Bytes()
}

func TestSocketFrames(t *testing.T) {
	s := &DataSocket{names: map[string]*topic{}, ids: map[uint16]*topic{}}
	name := "sf|nse_fo|71505"
	s.names[name] = &topic{name: name, ticker: "NSE:NIFTY26DEC26000CE", vals: make([]int32, symbolFields), set: make([]bool, symbolFields)}
	vals := make([]int32, symbolFields)
	for i := range vals {
		vals[i] = noValue
	}
	ts := int32(time.Date(2026, 12, 22, 10, 0, 0, 0, market.IST).Unix())
	vals[fLTP], vals[fVolume], vals[fFeedTime], vals[fBid], vals[fAsk], vals[fBidQty], vals[fAskQty], vals[fOI], vals[fPrevClose] =
		1665, 46071285, ts, 1665, 1690, 1300, 650, 14920060, 4230
	ticks, err := s.feed(context.Background(), dataFrame(snapshot(9, name, vals, 1, 2)))
	if err != nil {
		t.Fatal(err)
	}
	if len(ticks) != 1 {
		t.Fatalf("%d ticks", len(ticks))
	}
	k := ticks[0]
	if k.LTP != 16.65 || k.Volume != 46071285 || k.Bid != 16.65 || k.Ask != 16.9 || k.BidQty != 1300 || k.OI != 14920060 ||
		k.PrevClose != 42.3 || !k.Exchange.Equal(time.Unix(int64(ts), 0)) || k.High != 0 {
		t.Fatalf("snapshot tick %+v", k)
	}
	up := make([]int32, symbolFields)
	for i := range up {
		up[i] = noValue
	}
	up[fLTP] = 1700
	ticks, err = s.feed(context.Background(), dataFrame(update(9, up), update(3, up)))
	if err != nil {
		t.Fatal(err)
	}
	if len(ticks) != 1 || ticks[0].LTP != 17 || ticks[0].OI != 14920060 {
		t.Fatalf("update ticks %+v", ticks)
	}
	if q := KiteQuote(ticks[0]); q.Last != 17 || q.Bid() != 16.65 || q.Ask() != 16.9 || q.OHLC.Close != 42.3 {
		t.Fatalf("quote %+v", q)
	}
}

func TestMessages(t *testing.T) {
	m := authMsg("APP-100:tok")
	if int(binary.BigEndian.Uint16(m)) != len(m)-2 || m[2] != 1 || m[3] != 4 {
		t.Fatalf("auth % x", m)
	}
	ok, ack, err := parseAuth([]byte{0, 15, 1, 2, 1, 0, 1, 'K', 2, 0, 4, 0, 0, 0, 5})
	if err != nil || !ok || ack != 5 {
		t.Fatalf("parseAuth %v %d %v", ok, ack, err)
	}
	if s := subscribeMsg([]string{"sf|nse_cm|2885"}); s[2] != 4 || int(binary.BigEndian.Uint16(s)) != len(s)-2 {
		t.Fatalf("subscribe % x", s)
	}
}

func TestFeedCandles(t *testing.T) {
	day := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC).Unix() // Fyers stamps a day at 00:00 UTC
	m9 := time.Date(2026, 12, 22, 9, 15, 0, 0, market.IST).Unix()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		rows := [][]float64{{float64(m9), 1, 2, 0.5, 1.5, 100}, {float64(m9 + 60), 1, 2, 0.5, 1.5, 100}}
		if q.Get("resolution") == "1D" {
			rows = [][]float64{{float64(day), 1, 2, 0.5, 1.5, 100}}
		}
		if q.Get("symbol") != "NSE:NIFTY50-INDEX" || q.Get("cont_flag") != "1" {
			t.Errorf("query %v", q)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"s": "ok", "candles": rows})
	}))
	defer srv.Close()
	lim, _ := NewLimiter(Prime, "")
	f := NewFeed("APP-100", "tok", lim)
	f.C.DataURL = srv.URL
	f.tickers[101000000026000] = "NSE:NIFTY50-INDEX"
	d := mustDate("2026-12-22")
	cs, err := f.Candles(context.Background(), 101000000026000, "minute", d.At(9, 15), d.At(9, 16), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 1 || cs[0].Volume != 0 { // to is exclusive, as Kite's; an index has no volume
		t.Fatalf("minute %+v", cs)
	}
	cs, _ = f.Candles(context.Background(), 101000000026000, "day", d.At(0, 0), d.At(23, 0), false)
	if len(cs) != 1 || !cs[0].Time.Equal(d.At(0, 0)) {
		t.Fatalf("day %+v", cs)
	}
}

func mustDate(s string) market.Date {
	d, err := market.ParseDate(s)
	if err != nil {
		panic(err)
	}
	return d
}
