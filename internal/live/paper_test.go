package live

import (
	"context"
	"testing"
	"time"

	"serene/internal/kite"
	"serene/internal/market"
)

type fakePaperPrices struct {
	ltp  float64
	bars []PaperBar
}

func (f *fakePaperPrices) LTP(ctx context.Context, s string) (float64, error) { return f.ltp, nil }
func (f *fakePaperPrices) Bars(ctx context.Context, s string, from, to time.Time) ([]PaperBar, error) {
	var out []PaperBar
	for _, b := range f.bars {
		if !b.Time.Before(from) && b.Time.Before(to) {
			out = append(out, b)
		}
	}
	return out, nil
}

func newTestPaper(now *time.Time, pr *fakePaperPrices) *Paper {
	return &Paper{Book: &PaperBook{}, Prices: pr, Close: market.NSESession.Close, Open: market.NSESession.Open,
		Now: func() time.Time { return *now }}
}

func bar(t time.Time, o, h, l, c float64) PaperBar {
	return PaperBar{Time: t, Open: o, High: h, Low: l, Close: c}
}

func TestPaperSLSellTriggersOnBarLow(t *testing.T) {
	ctx := context.Background()
	d := market.Date{Year: 2026, Month: time.December, Day: 7}
	now := d.At(11, 0).Add(20 * time.Second)
	pr := &fakePaperPrices{ltp: 100}
	p := newTestPaper(&now, pr)
	id, err := p.Place(ctx, kite.OrderRequest{Symbol: "X", Side: "SELL", Type: "SL", Qty: 65, Trigger: 95, Price: 90.25})
	if err != nil {
		t.Fatal(err)
	}
	// 11:01 dips to 94 and recovers; the pass at 11:02:20 sees LTP 99
	pr.bars = []PaperBar{bar(d.At(11, 1), 99, 100, 94, 99)}
	now, pr.ltp = d.At(11, 2).Add(20*time.Second), 99
	o, err := p.Order(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if o.Status != "COMPLETE" || o.Average != 95 || o.Filled != 65 {
		t.Fatalf("got %+v", o)
	}
	if q, _ := p.Position(ctx, "X"); q != -65 {
		t.Fatalf("position %d", q)
	}
}

func TestPaperSLBuyGapPastLimitRests(t *testing.T) {
	ctx := context.Background()
	d := market.Date{Year: 2026, Month: time.December, Day: 7}
	now := d.At(11, 0)
	pr := &fakePaperPrices{ltp: 100}
	p := newTestPaper(&now, pr)
	id, _ := p.Place(ctx, kite.OrderRequest{Symbol: "X", Side: "BUY", Type: "SL", Qty: 1, Trigger: 140, Price: 147})
	pr.bars = []PaperBar{bar(d.At(11, 1), 160, 170, 155, 165)}
	now, pr.ltp = d.At(11, 2).Add(20*time.Second), 165
	o, _ := p.Order(ctx, id)
	if o.Status != "OPEN" {
		t.Fatalf("a gap past the limit should rest OPEN, got %+v", o)
	}
	// the strategy chases with a marketable LIMIT
	if err := p.Modify(ctx, id, kite.OrderRequest{Type: "LIMIT", Price: 170}); err != nil {
		t.Fatal(err)
	}
	o, _ = p.Order(ctx, id)
	if o.Status != "COMPLETE" || o.Average != 165 {
		t.Fatalf("got %+v", o)
	}
}

func TestPaperMarketableLimitFillsAtLTP(t *testing.T) {
	ctx := context.Background()
	d := market.Date{Year: 2026, Month: time.December, Day: 7}
	now := d.At(15, 15)
	pr := &fakePaperPrices{ltp: 50}
	p := newTestPaper(&now, pr)
	id, _ := p.Place(ctx, kite.OrderRequest{Symbol: "X", Side: "BUY", Type: "LIMIT", Qty: 20, Price: 51.5})
	o, _ := p.Order(ctx, id)
	if o.Status != "COMPLETE" || o.Average != 50 {
		t.Fatalf("got %+v", o)
	}
}

func TestPaperLapsesAtClose(t *testing.T) {
	ctx := context.Background()
	d := market.Date{Year: 2026, Month: time.December, Day: 7}
	now := d.At(15, 0)
	pr := &fakePaperPrices{ltp: 100}
	p := newTestPaper(&now, pr)
	id, _ := p.Place(ctx, kite.OrderRequest{Symbol: "X", Side: "BUY", Type: "SL", Qty: 1, Trigger: 140, Price: 147})
	// a spike after the close must not fill it
	pr.bars = []PaperBar{bar(d.At(15, 10), 100, 101, 99, 100), bar(d.At(15, 31), 150, 150, 150, 150)}
	now, pr.ltp = d.At(15, 41), 150
	o, _ := p.Order(ctx, id)
	if o.Status != "CANCELLED" || o.Filled != 0 {
		t.Fatalf("got %+v", o)
	}
	if err := p.Cancel(ctx, id); err != nil {
		t.Fatal(err)
	}
}

func TestPaperCancelAfterFillStaysFilled(t *testing.T) {
	ctx := context.Background()
	d := market.Date{Year: 2026, Month: time.December, Day: 7}
	now := d.At(10, 0)
	pr := &fakePaperPrices{ltp: 100}
	p := newTestPaper(&now, pr)
	id, _ := p.Place(ctx, kite.OrderRequest{Symbol: "X", Side: "BUY", Type: "SL", Qty: 1, Trigger: 110, Price: 115})
	now, pr.ltp = d.At(10, 0).Add(30*time.Second), 112
	if err := p.Cancel(ctx, id); err != nil {
		t.Fatal(err)
	}
	o, _ := p.Order(ctx, id)
	if o.Status != "COMPLETE" || o.Average != 112 {
		t.Fatalf("got %+v", o)
	}
}

// symPrices is a per-symbol market for the paper book and the STBT engine.
type symPrices struct {
	ltp  map[string]float64
	bars map[string][]PaperBar
}

func (s *symPrices) LTP(ctx context.Context, sym string) (float64, error) { return s.ltp[sym], nil }
func (s *symPrices) Bars(ctx context.Context, sym string, from, to time.Time) ([]PaperBar, error) {
	return (&fakePaperPrices{bars: s.bars[sym]}).Bars(ctx, sym, from, to)
}

type symMkt struct{ s *symPrices }

func (m symMkt) LTP(ctx context.Context, syms []string) (map[string]float64, error) {
	return m.s.ltp, nil
}
func (m symMkt) LowSince(context.Context, int64, time.Time) (float64, bool, error) {
	return 0, false, nil
}

// TestPaperSTBTRound runs a NIFTY straddle through the paper book: armed at
// 13:00, the CE sells on a dip, the PE never triggers, the CE's stop lapses
// overnight and is placed again, and the exit buys it back.
func TestPaperSTBTRound(t *testing.T) {
	ctx := context.Background()
	ce, pe := "NIFTY26DEC26000CE", "NIFTY26DEC26000PE"
	s := &symPrices{ltp: map[string]float64{ce: 100, pe: 80}, bars: map[string][]PaperBar{}}
	now := at(mon, 13, 0)
	p := &Paper{Book: &PaperBook{}, Prices: s, Close: market.NSESession.Close, Open: market.NSESession.Open, Now: func() time.Time { return now }}
	var st STBTState
	step := func(pick *STBTPick) []STBTEvent {
		t.Helper()
		evs, err := StepSTBT(ctx, p, symMkt{s}, &st, NiftySTBT, DefaultSTBTConfig, now, pick)
		if err != nil {
			t.Fatalf("%s: %v", now.Format("01-02 15:04"), err)
		}
		return evs
	}
	if evs := step(niftyPick()); len(evs) != 1 || evs[0].Kind != "armed" {
		t.Fatalf("armed: %+v", evs)
	}
	// CE trigger is 95: 13:01 dips to 94
	s.bars[ce] = []PaperBar{bar(mon.At(13, 1), 99, 99, 94, 96)}
	now, s.ltp[ce] = at(mon, 13, 2), 96
	evs := step(nil)
	if len(evs) != 1 || evs[0].Kind != "sold" || st.Legs[0].Entry != 95 || st.Legs[0].Stop != 133 {
		t.Fatalf("sold: %+v %+v", evs, st.Legs[0])
	}
	step(nil) // places the stop
	if st.Legs[0].Kind != KindStop {
		t.Fatalf("no stop: %+v", st.Legs[0])
	}
	// after the close the DAY orders lapse; the next morning they are placed again
	now = at(mon, 15, 45)
	step(nil)
	now, s.ltp[ce], s.ltp[pe] = at(tue, 9, 15), 70, 85
	step(nil)
	if st.Halted != "" || st.Legs[0].Kind != KindStop || st.Legs[0].OrderDay != tue.String() {
		t.Fatalf("morning: %q %+v", st.Halted, st.Legs[0])
	}
	if q, _ := p.Position(ctx, ce); q != -65 {
		t.Fatalf("paper CE position %d", q)
	}
	// exit at 15:15
	now, s.ltp[ce] = at(tue, 15, 15), 20
	var closed bool
	for i := 0; i < 4 && st.Active; i++ {
		for _, e := range step(nil) {
			closed = closed || e.Kind == "closed"
		}
	}
	if !closed || len(st.Legs[0].Trades) != 1 || st.Legs[0].Trades[0].Exit != 20 || len(st.Legs[1].Trades) != 0 {
		t.Fatalf("exit: closed %v %+v", closed, st.Legs)
	}
	if q, _ := p.Position(ctx, ce); q != 0 {
		t.Fatalf("paper CE position after exit %d", q)
	}
}
