package live

import (
	"context"
	"strings"
	"testing"
	"time"

	"serene/internal/market"
)

// cmClose is the session close on t0's day; t0 is well before it.
var cmClose = t0.Add(time.Hour)

func cmStopCfg() CMStopConfig {
	return CMStopConfig{Tick: market.Rupees(1), Buffer: 0.01, TagCode: "cg"}
}

// longJan is a 1-lot GOLDM Jan long, stop level 124819.4.
func longJan(f *fake) *CMState {
	f.held[jan] = 1
	return &CMState{MCXState: MCXState{Strategy: "cloudmom_goldm", Key: jan, Qty: 1, Entry: market.Rupees(125579)},
		Want: market.Buy, WantKey: jan, Level: 124819.4}
}

func TestStopTriggerRoundsAwayFromPrice(t *testing.T) {
	if g := StopTrigger(124819.4, market.Buy, market.Rupees(1)); g != market.Rupees(124819) {
		t.Fatal(g)
	}
	if g := StopTrigger(124819.4, market.Sell, market.Rupees(1)); g != market.Rupees(124820) {
		t.Fatal(g)
	}
	if g := StopTrigger(124819, market.Buy, market.Rupees(1)); g != market.Rupees(124819) {
		t.Fatal(g)
	}
}

func TestEnsureStopPlacesThenMovesOnlyOnChange(t *testing.T) {
	ctx := context.Background()
	f := newFake(0)
	st := longJan(f)
	gap, evs, err := EnsureStop(ctx, f, st, market.Rupees(126000), cmStopCfg(), t0)
	if err != nil || gap || len(evs) != 1 {
		t.Fatal(gap, evs, err)
	}
	// SELL SL, trigger 124819, limit 1% under on the tick.
	if f.last() != "place 1 SELL SL 1 @123570/124819" || st.Stop == nil || st.Stop.ID != "1" {
		t.Fatal(f.last(), st.Stop)
	}
	if _, _, err := EnsureStop(ctx, f, st, market.Rupees(126000), cmStopCfg(), t0.Add(time.Minute)); err != nil || len(f.log) != 1 {
		t.Fatal(f.log, err)
	}
	st.Level = 125100.7
	if _, _, err := EnsureStop(ctx, f, st, market.Rupees(126000), cmStopCfg(), t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if f.last() != "modify 1 1 @123849/125100" {
		t.Fatal(f.last())
	}
}

func TestEnsureStopGapIsAnExit(t *testing.T) {
	f := newFake(0)
	st := longJan(f)
	gap, _, err := EnsureStop(context.Background(), f, st, market.Rupees(124700), cmStopCfg(), t0)
	if err != nil || !gap || len(f.log) != 0 {
		t.Fatal(gap, f.log, err)
	}
}

func TestEnsureStopHaltsWhenZerodhaHoldsLess(t *testing.T) {
	f := newFake(0)
	st := longJan(f)
	f.held[jan] = 0
	_, evs, err := EnsureStop(context.Background(), f, st, market.Rupees(126000), cmStopCfg(), t0)
	if err != nil || st.Halted == "" || len(f.log) != 0 || len(evs) != 1 {
		t.Fatal(st.Halted, f.log, err)
	}
}

func TestStopFillClosesPosition(t *testing.T) {
	ctx := context.Background()
	f := newFake(0)
	st := longJan(f)
	if _, _, err := EnsureStop(ctx, f, st, market.Rupees(126000), cmStopCfg(), t0); err != nil {
		t.Fatal(err)
	}
	f.fill("1", 1, 124810)
	evs, err := CheckStop(ctx, f, st, t0.Add(time.Minute), cmClose)
	if err != nil || len(evs) != 1 || evs[0].Fill == nil || !evs[0].Fill.Close {
		t.Fatal(evs, err)
	}
	if st.Qty != 0 || st.Stop != nil || st.Want != 0 || st.Reason != "trail" || evs[0].Fill.Entry != market.Rupees(125579) {
		t.Fatalf("%+v", st)
	}
}

func TestStopLapsedOvernightIsPlacedAgain(t *testing.T) {
	ctx := context.Background()
	f := newFake(0)
	st := longJan(f)
	if _, _, err := EnsureStop(ctx, f, st, market.Rupees(126000), cmStopCfg(), t0); err != nil {
		t.Fatal(err)
	}
	f.orders["1"].Status = Cancelled // MCX lapses DAY orders at the close
	next := t0.Add(23 * time.Hour)
	if _, err := CheckStop(ctx, f, st, next, cmClose); err != nil || st.Stop != nil || st.Halted != "" {
		t.Fatal(st.Stop, st.Halted, err)
	}
	if _, _, err := EnsureStop(ctx, f, st, market.Rupees(126000), cmStopCfg(), next); err != nil || !strings.HasPrefix(f.last(), "place 2 SELL SL") {
		t.Fatal(f.last(), err)
	}
}

func TestStopLapsedAtCloseIsNotAHalt(t *testing.T) {
	ctx := context.Background()
	f := newFake(0)
	st := longJan(f)
	if _, _, err := EnsureStop(ctx, f, st, market.Rupees(126000), cmStopCfg(), t0); err != nil {
		t.Fatal(err)
	}
	f.orders["1"].Status = Cancelled // MCX cancels DAY orders at 23:55
	if _, err := CheckStop(ctx, f, st, cmClose.Add(2*time.Minute), cmClose); err != nil || st.Stop != nil || st.Halted != "" {
		t.Fatal(st.Stop, st.Halted, err)
	}
}

func TestStopCancelledOutsideSameDayHalts(t *testing.T) {
	ctx := context.Background()
	f := newFake(0)
	st := longJan(f)
	if _, _, err := EnsureStop(ctx, f, st, market.Rupees(126000), cmStopCfg(), t0); err != nil {
		t.Fatal(err)
	}
	f.orders["1"].Status = Cancelled
	if _, err := CheckStop(ctx, f, st, t0.Add(time.Minute), cmClose); err != nil || st.Halted == "" {
		t.Fatal(st.Halted, err)
	}
}

func TestStopRejectedHalts(t *testing.T) {
	ctx := context.Background()
	f := newFake(0)
	st := longJan(f)
	if _, _, err := EnsureStop(ctx, f, st, market.Rupees(126000), cmStopCfg(), t0); err != nil {
		t.Fatal(err)
	}
	f.orders["1"].Status = Rejected
	if _, err := CheckStop(ctx, f, st, t0.Add(time.Minute), cmClose); err != nil || !strings.Contains(st.Halted, "WITHOUT a stop") {
		t.Fatal(st.Halted, err)
	}
}

func TestCancelStopThenCloseExit(t *testing.T) {
	ctx := context.Background()
	f := newFake(0)
	st := longJan(f)
	if _, _, err := EnsureStop(ctx, f, st, market.Rupees(126000), cmStopCfg(), t0); err != nil {
		t.Fatal(err)
	}
	st.Want = 0 // a close-based exit
	if _, err := CancelStop(ctx, f, st, t0.Add(time.Hour)); err != nil || st.Stop != nil {
		t.Fatal(st.Stop, err)
	}
	if f.last() != "cancel 1" {
		t.Fatal(f.last())
	}
	mstep(t, f, &st.MCXState, tgt(0, jan, 126000), mcxCfg(), t0.Add(time.Hour))
	if !strings.HasPrefix(f.last(), "place 2 SELL LIMIT 1") {
		t.Fatal(f.last())
	}
}

func TestCancelStopThatFilledFirstIsTheExit(t *testing.T) {
	ctx := context.Background()
	f := newFake(0)
	st := longJan(f)
	if _, _, err := EnsureStop(ctx, f, st, market.Rupees(126000), cmStopCfg(), t0); err != nil {
		t.Fatal(err)
	}
	f.fill("1", 1, 124815)
	st.Want = 0
	evs, err := CancelStop(ctx, f, st, t0.Add(time.Hour))
	if err != nil || len(evs) != 1 || st.Qty != 0 || st.Stop != nil {
		t.Fatal(evs, st, err)
	}
	// Nothing more to close.
	mstep(t, f, &st.MCXState, tgt(0, jan, 126000), mcxCfg(), t0.Add(time.Hour))
	if strings.Contains(f.last(), "LIMIT") {
		t.Fatal(f.log)
	}
}

// 2026-12-01 16:00: the cloud_flip exit cancelled the GOLDM stop, Kite said
// CANCEL PENDING, the run errored, and the next one took the CANCELLED stop
// for an outside cancel and halted with the short still open.
func TestCancelStopPendingWaitsThenExits(t *testing.T) {
	ctx := context.Background()
	defer func(w time.Duration) { cmCancelWait = w }(cmCancelWait)
	cmCancelWait = 0
	f := newFake(0)
	st := longJan(f)
	if _, _, err := EnsureStop(ctx, f, st, market.Rupees(126000), cmStopCfg(), t0); err != nil {
		t.Fatal(err)
	}
	st.Want = 0 // a close-based exit
	f.slowCxl = true
	now := t0.Add(10 * time.Minute)
	if _, err := CancelStop(ctx, f, st, now); err != nil || st.Stop == nil || !st.Stop.Cancelling {
		t.Fatal(st.Stop, err)
	}
	n := len(f.log)
	if _, err := CancelStop(ctx, f, st, now); err != nil || len(f.log) != n { // no second cancel
		t.Fatal(f.log[n:], err)
	}
	f.orders["1"].Status = Cancelled
	// the next run: CheckStop sees serene's own cancel, not an outside one
	if _, err := CheckStop(ctx, f, st, now.Add(time.Minute), cmClose); err != nil || st.Halted != "" || st.Stop != nil {
		t.Fatal(st.Halted, st.Stop, err)
	}
	mstep(t, f, &st.MCXState, tgt(0, jan, 126000), mcxCfg(), now.Add(time.Minute))
	if !strings.HasPrefix(f.last(), "place 2 SELL LIMIT 1") {
		t.Fatal(f.log)
	}
}
