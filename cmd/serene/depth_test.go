package main

import (
	"bytes"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	"serene/internal/cost"
	"serene/internal/market"
)

func upMsg(num protowire.Number, body []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(nil, num, protowire.BytesType), body)
}

func upDouble(num protowire.Number, f float64) []byte {
	return protowire.AppendFixed64(protowire.AppendTag(nil, num, protowire.Fixed64Type), math.Float64bits(f))
}

func upVarint(num protowire.Number, v uint64) []byte {
	return protowire.AppendVarint(protowire.AppendTag(nil, num, protowire.VarintType), v)
}

// upFrame is an Upstox frame of one contract's 1-level book.
func upFrame(key string, bq int64, bp float64, aq int64, ap float64) []byte {
	q := upMsg(1, append(append(append(upVarint(1, uint64(bq)), upDouble(2, bp)...), upVarint(3, uint64(aq))...), upDouble(4, ap)...))
	mff := upMsg(2, q)
	feed := upMsg(2, upMsg(1, mff))
	entry := append(upMsg(1, []byte(key)), upMsg(2, feed)...)
	return append(upVarint(1, 1), upMsg(2, entry)...)
}

func TestDepthRecordReplay(t *testing.T) {
	dir := t.TempDir()
	d, _ := market.ParseDate("2026-12-03")
	legs := []depthLeg{
		{Right: market.Call, Strike: 25800, Expiry: d.AddDays(5), Lot: 65, Fyers: "NSE:CE", UpstoxKey: "NSE_FO|1"},
		{Right: market.Put, Strike: 25800, Expiry: d.AddDays(5), Lot: 65, Fyers: "NSE:PE", UpstoxKey: "NSE_FO|2"},
	}
	if err := writeJSONFile(depthLegsPath(dir, d), legs); err != nil {
		t.Fatal(err)
	}
	// OBI 0.5 on the CE from 10:00:00 every second; buys at 10:00:30 at
	// 100.05; the bid reaches 105.10 at 10:01:00: a target exit.
	var buf bytes.Buffer
	start := d.At(10, 0)
	for i := 0; i <= 60; i++ {
		bid, ask := 100.00, 100.05
		if i == 60 {
			bid, ask = 105.10, 105.15
		}
		f := depthFrame{Feed: "upstox", Recv: start.Add(time.Duration(i) * time.Second), Data: upFrame("NSE_FO|1", 300, bid, 100, ask)}
		if err := writeDepthFrame(&buf, f); err != nil {
			t.Fatal(err)
		}
	}
	buf.Write([]byte{1, 2, 3}) // a frame cut short by a crash
	if err := os.WriteFile(depthFramePath(dir, d, "upstox"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := replayDepthDay(dir, d)
	if err != nil {
		t.Fatal(err)
	}
	if r.frames["upstox"] != 61 {
		t.Fatalf("frames %v", r.frames)
	}
	tr := r.imbs["obi/upstox"].Trades
	if len(tr) != 1 || tr[0].Why != "target" || tr[0].Buy != 10005 || tr[0].Sell != 10510 || !tr[0].Entry.Equal(start.Add(30*time.Second)) {
		t.Fatalf("obi trades %+v", tr)
	}
	if n := len(r.imbs["obi/fyers"].Trades); n != 0 {
		t.Fatalf("fyers traded %d with no frames", n)
	}
	costs, err := cost.Load(filepath.Join("..", "..", "configs", "costs.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	reports := t.TempDir()
	o := depthOpts{dir: dir, reports: reports}
	if err := depthClose(r, o, costs, nil, nil); err != nil {
		t.Fatal(err)
	}
	hist, err := readDepthRows(filepath.Join(reports, "paper_obi.csv"))
	if err != nil || len(hist) != 1 || hist[0].feed != "upstox" || hist[0].net >= (105.10-100.05)*65 || hist[0].net <= 0 {
		t.Fatalf("report %+v %v", hist, err)
	}
	// Once a day: a second close adds nothing.
	if err := depthClose(r, o, costs, nil, nil); err != nil {
		t.Fatal(err)
	}
	if hist, _ = readDepthRows(filepath.Join(reports, "paper_obi.csv")); len(hist) != 1 {
		t.Fatalf("closed twice: %d rows", len(hist))
	}
	text := depthSummaryText(r, "obi", costs, hist)
	t.Log("\n" + text)
	for _, want := range []string{"Order Book Imbalance", "*Upstox* (1 levels, 61 frames): 1 trades", "10:00:30–10:01:00 CE 100.05→105.10 target", "*Fyers* (0 levels, 0 frames): 0 trades", "So far"} {
		if !strings.Contains(text, want) {
			t.Errorf("summary lacks %q:\n%s", want, text)
		}
	}
}
