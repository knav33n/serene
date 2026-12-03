package fyers

import (
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

func msg(num protowire.Number, body []byte) []byte {
	b := protowire.AppendTag(nil, num, protowire.BytesType)
	return protowire.AppendBytes(b, body)
}

func varint(num protowire.Number, v uint64) []byte {
	b := protowire.AppendTag(nil, num, protowire.VarintType)
	return protowire.AppendVarint(b, v)
}

func wrap(num protowire.Number, v uint64) []byte { return msg(num, varint(1, v)) }

func cat(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// lvl is a MarketLevel; a negative field is left out.
func lvl(num, price, qty int64) []byte {
	b := wrap(4, uint64(num))
	if price >= 0 {
		b = append(b, wrap(1, uint64(price))...)
	}
	if qty >= 0 {
		b = append(b, wrap(2, uint64(qty))...)
	}
	return b
}

func frame(snapshot bool, seq uint64, bids, asks [][]byte) []byte {
	var d []byte
	d = append(d, wrap(1, 1000)...)
	d = append(d, wrap(2, 2000)...)
	for _, a := range asks {
		d = append(d, msg(3, a)...)
	}
	for _, b := range bids {
		d = append(d, msg(4, b)...)
	}
	feed := cat(msg(5, d), wrap(6, 1796206142), varint(9, seq), msg(11, []byte("NSE:X")))
	entry := cat(msg(1, []byte("101")), msg(2, feed))
	s := uint64(0)
	if snapshot {
		s = 1
	}
	return cat(varint(1, 6), msg(2, entry), varint(3, s))
}

func TestTBTSnapshotThenDiff(t *testing.T) {
	m, err := ParseTBT(frame(true, 7,
		[][]byte{lvl(0, 13220, 455), lvl(1, 13215, 390)},
		[][]byte{lvl(0, 13240, 100), lvl(1, 13245, 65)}))
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Feeds) != 1 || !m.Feeds[0].Snapshot || m.Feeds[0].Ticker != "NSE:X" || m.Feeds[0].Seq != 7 || m.Feeds[0].Key != "101" {
		t.Fatalf("feed %+v", m.Feeds)
	}
	var bk TBTBook
	if !bk.Apply(m.Feeds[0]) {
		t.Fatal("not ready after snapshot")
	}
	b := bk.Book()
	if b.TBQ != 1000 || b.TSQ != 2000 || len(b.Bids) != 2 || b.Bids[0].Price != 13220 || b.Asks[0].Qty != 100 {
		t.Fatalf("book %+v", b)
	}
	// Diff: bid 0 qty changes only; ask 0 emptied; bid 1 new price.
	m, err = ParseTBT(frame(false, 8, [][]byte{lvl(0, -1, 500), lvl(1, 13210, -1)}, [][]byte{lvl(0, -1, 0)}))
	if err != nil {
		t.Fatal(err)
	}
	bk.Apply(m.Feeds[0])
	b = bk.Book()
	if b.Bids[0].Price != 13220 || b.Bids[0].Qty != 500 || b.Bids[1].Price != 13210 || b.Bids[1].Qty != 390 {
		t.Fatalf("bids %+v", b.Bids)
	}
	if len(b.Asks) != 1 || b.Asks[0].Price != 13245 {
		t.Fatalf("asks %+v", b.Asks)
	}
	// A new snapshot replaces everything.
	m, _ = ParseTBT(frame(true, 9, [][]byte{lvl(0, 100, 1)}, [][]byte{lvl(0, 105, 1)}))
	bk.Apply(m.Feeds[0])
	if b = bk.Book(); len(b.Bids) != 1 || len(b.Asks) != 1 || b.Bids[0].Price != 100 {
		t.Fatalf("after snapshot %+v", b)
	}
}

func TestTBTDiffBeforeSnapshot(t *testing.T) {
	m, _ := ParseTBT(frame(false, 1, [][]byte{lvl(0, 100, 1)}, nil))
	var bk TBTBook
	if bk.Apply(m.Feeds[0]) {
		t.Fatal("ready without a snapshot")
	}
}

func TestTBTErrorMessage(t *testing.T) {
	m, err := ParseTBT(cat(varint(1, 8), msg(4, []byte("limit")), varint(5, 1)))
	if err != nil || !m.Error || m.Msg != "limit" {
		t.Fatalf("%+v %v", m, err)
	}
}
