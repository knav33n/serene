package main

import (
	"context"
	"fmt"
	"math"
	"path/filepath"
	"testing"

	"serene/internal/manual"
)

// sellFake is a broker holding one intraday long; sells rest until the test
// fills, rejects or squares them off.
type sellFake struct {
	funds  float64
	held   int64
	placed []manual.OrderReq
	state  map[string]manual.OrderState
	ids    []string
	other  []manual.Fill // sells not placed by serene (square-off, by hand)
	cancel []string
}

func (f *sellFake) Name() string                                 { return "zerodha" }
func (f *sellFake) Funds(context.Context) (float64, error)       { return f.funds, nil }
func (f *sellFake) Product() string                              { return "MIS" }
func (f *sellFake) Symbol(manual.Contract) (string, error)       { return "X", nil }
func (f *sellFake) Fills(context.Context) ([]manual.Fill, error) { return f.other, nil }
func (f *sellFake) Charges(context.Context, []manual.Fill) (map[string]float64, error) {
	return map[string]float64{}, nil
}
func (f *sellFake) Positions(context.Context) ([]manual.Position, error) {
	return []manual.Position{{Symbol: "X", Product: "MIS", Qty: f.held}}, nil
}
func (f *sellFake) Orders(context.Context) ([]manual.Order, error) {
	var out []manual.Order
	for i, id := range f.ids {
		out = append(out, manual.Order{ID: id, Symbol: "X", Side: "SELL", Tag: f.placed[i].Tag})
	}
	return out, nil
}
func (f *sellFake) Place(_ context.Context, o manual.OrderReq) (string, error) {
	id := fmt.Sprint(len(f.ids) + 1)
	f.placed, f.ids = append(f.placed, o), append(f.ids, id)
	f.state[id] = manual.OrderState{}
	return id, nil
}
func (f *sellFake) Cancel(_ context.Context, id string) error {
	f.cancel = append(f.cancel, id)
	s := f.state[id]
	s.Done = true
	f.state[id] = s
	return nil
}
func (f *sellFake) Order(_ context.Context, id string) (manual.OrderState, error) {
	return f.state[id], nil
}

func sellSetup(t *testing.T) (*macdRun, *sellFake, *macdTrade) {
	f := &sellFake{held: 2000, state: map[string]manual.OrderState{}}
	dir := t.TempDir()
	r := &macdRun{ctx: context.Background(), fakes: map[string]manual.Broker{"zerodha": f},
		path: filepath.Join(dir, "s.json"), report: filepath.Join(dir, "r.csv")}
	r.st.Legs = []macdLiveLeg{{Right: "CE", Phase: mlSignal, Trades: []macdTrade{{Broker: "zerodha", Name: "X", Symbol: "X",
		Lot: 65, Qty: 2000, Buy: 50, Target: 51.2, BuyTag: "macdCE20261202", Phase: mtOpen}}}}
	return r, f, &r.st.Legs[0].Trades[0]
}

// Only a tick at the target places the sell: a LIMIT at the target, in
// freeze slices, which rests until filled.
func TestMacdLimitSellFills(t *testing.T) {
	r, f, tr := sellSetup(t)
	if err := r.targets(map[int64]float64{0: 51.15}); err != nil || len(f.placed) != 0 {
		t.Fatalf("below target: placed %d, err %v", len(f.placed), err)
	}
	if err := r.targets(map[int64]float64{0: 51.4}); err != nil {
		t.Fatal(err)
	}
	if len(f.placed) != 2 || tr.Phase != mtSelling {
		t.Fatalf("placed %+v phase %s", f.placed, tr.Phase)
	}
	for _, o := range f.placed {
		if o.Type != "LIMIT" || o.Price != 51.2 || o.Side != "SELL" {
			t.Fatalf("order %+v, want LIMIT SELL @ 51.2", o)
		}
	}
	if err := r.targets(map[int64]float64{0: 51.5}); err != nil || len(f.placed) != 2 {
		t.Fatalf("a second tick placed again: %d", len(f.placed))
	}
	r.pollSells()
	if tr.Phase != mtSelling {
		t.Fatalf("closed with nothing filled: %s", tr.Phase)
	}
	f.state["1"] = manual.OrderState{Done: true, Filled: f.placed[0].Qty, Average: 51.2}
	f.state["2"] = manual.OrderState{Done: true, Filled: f.placed[1].Qty, Average: 51.25}
	r.pollSells()
	if tr.Phase != mtDone || tr.Exit != "target" || tr.SellQty != 2000 || tr.Sell < 51.2 {
		t.Fatalf("got phase %s exit %s qty %d sell %.2f", tr.Phase, tr.Exit, tr.SellQty, tr.Sell)
	}
}

// A rejected limit goes back to watching for the target.
func TestMacdLimitSellRejected(t *testing.T) {
	r, f, tr := sellSetup(t)
	tr.Qty, f.held = 650, 650
	if err := r.targets(map[int64]float64{0: 51.2}); err != nil {
		t.Fatal(err)
	}
	f.state["1"] = manual.OrderState{Done: true, Status: "REJECTED: price band"}
	r.pollSells()
	if tr.Phase != mtOpen || tr.RetryAt.IsZero() {
		t.Fatalf("phase %s retry %v", tr.Phase, tr.RetryAt)
	}
}

// At the sweep a part-filled limit is settled with the square-off's fill and
// the rest of the limit cancelled.
func TestMacdLimitSellSweep(t *testing.T) {
	r, f, tr := sellSetup(t)
	if err := r.targets(map[int64]float64{0: 51.2}); err != nil {
		t.Fatal(err)
	}
	f.state["1"] = manual.OrderState{Filled: 500, Average: 51.2} // part filled, still open
	r.pollSells()
	if err := r.sellHeld(tr, true); err != nil || tr.Phase != mtFailed {
		t.Fatalf("still held at the sweep should alert (failed), not close: %v %s", err, tr.Phase)
	}
	tr.Phase = mtSelling
	f.held = 0
	f.other = []manual.Fill{{OrderID: "sq", Symbol: "X", Product: "MIS", Side: "SELL", Qty: 1500, Price: 49}}
	if err := r.sellHeld(tr, true); err != nil {
		t.Fatal(err)
	}
	want := (500*51.2 + 1500*49) / 2000
	if tr.Phase != mtDone || tr.Exit != "partial" || tr.SellQty != 2000 || math.Abs(tr.Sell-want) > 1e-9 {
		t.Fatalf("phase %s exit %s qty %d sell %.4f want %.4f", tr.Phase, tr.Exit, tr.SellQty, tr.Sell, want)
	}
	if len(f.cancel) != 2 {
		t.Fatalf("cancelled %v, want both open limit orders", f.cancel)
	}
}

// The ITM leg is cut to the margin left once the ATM's buy has gone in.
func TestMacdRefit(t *testing.T) {
	r, f, _ := sellSetup(t)
	tr := &macdTrade{Name: "NIFTY26D0825900CE", Lot: 65, Qty: 76 * 65}
	ltps := map[string]float64{"NFO:NIFTY26D0825900CE": 100}
	f.funds = 100000 // 14.9 lots at 103
	if why := r.refit(f, tr, ltps); why != "" || tr.Qty != 14*65 {
		t.Fatalf("why %q qty %d, want 910", why, tr.Qty)
	}
	f.funds = 5000
	if why := r.refit(f, tr, ltps); why == "" {
		t.Fatal("no lot fits ₹5000 but refit kept the leg")
	}
}
