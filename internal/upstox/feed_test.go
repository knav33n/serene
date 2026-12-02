package upstox

import (
	"math"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

func pbMsg(num protowire.Number, body []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(nil, num, protowire.BytesType), body)
}

func pbVarint(num protowire.Number, v uint64) []byte {
	return protowire.AppendVarint(protowire.AppendTag(nil, num, protowire.VarintType), v)
}

func pbDouble(num protowire.Number, f float64) []byte {
	return protowire.AppendFixed64(protowire.AppendTag(nil, num, protowire.Fixed64Type), math.Float64bits(f))
}

func join(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func TestParseFeedDepth(t *testing.T) {
	quote := func(bq int64, bp float64, aq int64, ap float64) []byte {
		return pbMsg(1, join(pbVarint(1, uint64(bq)), pbDouble(2, bp), pbVarint(3, uint64(aq)), pbDouble(4, ap)))
	}
	level := join(quote(845, 131.80, 910, 133.30), quote(195, 131.75, 0, 0))
	mff := join(pbMsg(1, join(pbDouble(1, 133.30), pbVarint(2, 1796206318000))), pbMsg(2, level),
		pbDouble(9, 215280), pbDouble(10, 853190))
	feed := join(pbMsg(2, pbMsg(1, mff)), pbVarint(4, 3))
	entry := join(pbMsg(1, []byte("NSE_FO|42754")), pbMsg(2, feed))
	m, err := ParseFeed(join(pbVarint(1, 1), pbMsg(2, entry), pbVarint(3, 1796206318470)))
	if err != nil {
		t.Fatal(err)
	}
	if m.Type != 1 || m.CurrentTS != 1796206318470 || len(m.Feeds) != 1 {
		t.Fatalf("%+v", m)
	}
	f := m.Feeds[0]
	if f.Key != "NSE_FO|42754" || f.RequestMode != 3 || f.LTP != 133.30 || f.TBQ != 215280 || len(f.Levels) != 2 {
		t.Fatalf("%+v", f)
	}
	b := f.Book()
	if len(b.Bids) != 2 || len(b.Asks) != 1 || b.Bids[0].Price != 13180 || b.Asks[0].Price != 13330 || b.Asks[0].Qty != 910 {
		t.Fatalf("%+v", b)
	}
}
