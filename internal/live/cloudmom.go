package live

// CloudMomentum on MCX futures: one lot, Zerodha NRML. Entries and
// close-based exits are LIMIT orders worked by StepMCX toward CMState.Want;
// the trailing stop is a resting SL order kept here. The stop is a DAY order,
// so it is placed again each morning; a stop that the market has already gone
// through when it is placed (a gap) is an exit at once.

import (
	"context"
	"fmt"
	"math"
	"time"

	"serene/internal/market"
)

// CMStop is the working stop order.
type CMStop struct {
	ID      string       `json:"id"` // empty when the place request failed
	Tag     string       `json:"tag"`
	Key     string       `json:"key"`
	Side    market.Side  `json:"side"`
	Trigger market.Paise `json:"trigger"`
	Price   market.Paise `json:"price"`
	Day     market.Date  `json:"day"`
	Placed  time.Time    `json:"placed"`
	// Cancelling: serene asked Kite to cancel it for a close-based exit;
	// Kite confirms asynchronously (CANCEL PENDING), so a CANCELLED stop
	// seen after this is serene's own cancel, never an outside one.
	Cancelling bool `json:"cancelling,omitempty"`
}

// cmCancelWait is how long CancelStop waits between looks at a pending cancel.
var cmCancelWait = time.Second

// CMState is one commodity's live state.
type CMState struct {
	Since time.Time `json:"since"` // only candles that close after this are traded
	MCXState
	Want    market.Side `json:"want"` // the side the strategy wants; 0 flat
	WantKey string      `json:"want_key,omitempty"`
	Reason  string      `json:"reason,omitempty"` // why Want last changed
	// EntryCandle is the start of the candle whose close signalled the trade.
	EntryCandle time.Time `json:"entry_candle,omitzero"`
	// Level is the chart's trailing stop for the next candle (0 none yet).
	Level float64 `json:"level,omitempty"`
	Stop  *CMStop `json:"stop,omitempty"`
	// LastCandle is the start of the last candle decided on.
	LastCandle time.Time `json:"last_candle,omitzero"`
}

// CMStopConfig prices stop orders.
type CMStopConfig struct {
	Tick    market.Paise
	Buffer  float64 // the SL's limit is this fraction beyond its trigger
	TagCode string
}

// StopTrigger is the chart level as a trigger on the tick: a long's sell stop
// rounds down (low ≤ level ⇔ low ≤ floor(level) on whole ticks), a short's up.
func StopTrigger(level float64, held market.Side, tick market.Paise) market.Paise {
	t := float64(tick)
	p := level * 100
	if held == market.Buy {
		return market.Paise(math.Floor(p/t+1e-9) * t)
	}
	return market.Paise(math.Ceil(p/t-1e-9) * t)
}

// exitFill closes the position with a stop fill.
func (st *CMState) stopFill(s *CMStop, filled int64, avg market.Paise, now time.Time) MCXEvent {
	o := &MCXOrder{Key: s.Key, Side: s.Side, Close: true, Why: fmt.Sprintf("trailing stop ₹%s", s.Trigger)}
	ev := applyMCXFill(&st.MCXState, o, filled, avg, now)
	st.Stop = nil
	if st.Qty == 0 {
		st.Want, st.WantKey, st.Reason, st.Level, st.EntryCandle = 0, "", "trail", 0, time.Time{}
	}
	return ev
}

// CheckStop follows the stop order: a fill closes the position; one that
// lapsed at the session close (closeAt) or overnight is dropped so it is
// placed again; a rejection or a cancel from outside serene during the
// session halts.
func CheckStop(ctx context.Context, b Broker, st *CMState, now, closeAt time.Time) ([]MCXEvent, error) {
	s := st.Stop
	if s == nil || st.Halted != "" {
		return nil, nil
	}
	today := market.DateOf(now.In(market.IST))
	if s.ID == "" {
		os, found, err := b.ByTag(ctx, s.Tag)
		if err != nil {
			return nil, err
		}
		if !found {
			if now.Sub(s.Placed) < 2*time.Minute {
				return nil, nil
			}
			st.Stop = nil
			return nil, nil
		}
		s.ID = os.ID
	}
	os, err := b.Order(ctx, s.ID)
	if err != nil {
		if s.Day.Before(today) {
			st.Stop = nil // yesterday's order may no longer be listed
			return nil, nil
		}
		return nil, err
	}
	switch os.Status {
	case Complete:
		return []MCXEvent{st.stopFill(s, os.Filled, os.Average, now)}, nil
	case Rejected:
		st.Stop = nil
		return st.halt(fmt.Sprintf("Zerodha rejected the stop for %s at ₹%s: %s. The position is open WITHOUT a stop", s.Key, s.Trigger, os.Message)), nil
	case Cancelled:
		var evs []MCXEvent
		if os.Filled > 0 {
			evs = append(evs, st.stopFill(s, os.Filled, os.Average, now))
		}
		st.Stop = nil
		// MCX cancels open DAY orders at the close, so a cancel seen from
		// the close on is the lapse, not a hand cancel.
		if !s.Cancelling && !s.Day.Before(today) && now.Before(closeAt) && st.Qty != 0 {
			return append(evs, st.halt(fmt.Sprintf("the stop %s for %s was cancelled outside serene", s.ID, s.Key))...), nil
		}
		return evs, nil
	}
	if s.Day.Before(today) {
		// Still open from an earlier day: MCX should have lapsed it. Leave it be.
		return nil, nil
	}
	return nil, nil
}

// CancelStop takes the stop off before a close-based exit. A stop that
// filled first closes the position instead.
func CancelStop(ctx context.Context, b Broker, st *CMState, now time.Time) ([]MCXEvent, error) {
	s := st.Stop
	if s == nil {
		return nil, nil
	}
	if s.ID == "" {
		if evs, err := CheckStop(ctx, b, st, now, now.Add(time.Hour)); err != nil || st.Stop == nil || st.Stop.ID == "" {
			if err == nil && st.Stop != nil {
				err = fmt.Errorf("stop %s isn't listed yet; will cancel next run", s.Tag)
			}
			return evs, err
		}
	}
	var cerr error
	if !s.Cancelling {
		cerr = b.Cancel(ctx, s.ID)
		s.Cancelling = true
	}
	for try := 0; ; try++ {
		os, err := b.Order(ctx, s.ID)
		if err != nil {
			return nil, err
		}
		switch os.Status {
		case Complete:
			return []MCXEvent{st.stopFill(s, os.Filled, os.Average, now)}, nil
		case Cancelled, Rejected:
			var evs []MCXEvent
			if os.Filled > 0 {
				evs = append(evs, st.stopFill(s, os.Filled, os.Average, now))
			}
			st.Stop = nil
			return evs, nil
		}
		if cerr != nil {
			s.Cancelling = false // ask again next run
			return nil, fmt.Errorf("cancel stop %s: %w", s.ID, cerr)
		}
		if try == 4 {
			// still CANCEL PENDING: the stop stays in the state and the
			// caller waits; the next run finds it cancelled and exits
			return nil, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(cmCancelWait):
		}
	}
}

// EnsureStop keeps the stop order at the chart level while the position is
// held and nothing else is working. It reports gapped when the market is
// already through the level, so the caller exits at once.
func EnsureStop(ctx context.Context, b Broker, st *CMState, last market.Paise, c CMStopConfig, now time.Time) (gapped bool, evs []MCXEvent, err error) {
	held := sign(st.Qty)
	if st.Halted != "" || held == 0 || st.Order != nil || st.Want != held || st.Level <= 0 {
		return false, nil, nil
	}
	trig := StopTrigger(st.Level, held, c.Tick)
	if held == market.Buy && last <= trig || held == market.Sell && last >= trig {
		return true, nil, nil
	}
	side := -held
	price := limitThrough(side, trig, c.Tick, c.Buffer)
	inst, err := market.ParseKey(st.Key)
	if err != nil {
		return false, nil, err
	}
	if s := st.Stop; s != nil {
		if s.ID == "" || s.Trigger == trig {
			return false, nil, nil
		}
		if err := b.Modify(ctx, s.ID, OrderReq{Instrument: inst, Side: side, Type: "SL", Qty: abs(st.Qty), Price: price, Trigger: trig, Tag: s.Tag}); err != nil {
			return false, nil, fmt.Errorf("move stop %s to ₹%s: %w", s.ID, trig, err)
		}
		old := s.Trigger
		s.Trigger, s.Price = trig, price
		return false, []MCXEvent{{Text: fmt.Sprintf("%s stop moved ₹%s → ₹%s", st.Strategy, old, trig)}}, nil
	}
	pos, err := b.Position(ctx, inst)
	if err != nil {
		return false, nil, err
	}
	if int64(held)*pos < int64(held)*st.Qty {
		return false, st.halt(fmt.Sprintf("Zerodha shows %d lot(s) of %s, serene expected %d", pos, st.Key, st.Qty)), nil
	}
	st.Seq++
	s := &CMStop{Tag: fmt.Sprintf("t%s%s%d", c.TagCode, now.In(market.IST).Format("0102"), st.Seq), Key: st.Key, Side: side,
		Trigger: trig, Price: price, Day: market.DateOf(now.In(market.IST)), Placed: now}
	st.Stop = s
	id, err := b.Place(ctx, OrderReq{Instrument: inst, Side: side, Type: "SL", Qty: abs(st.Qty), Price: price, Trigger: trig, Tag: s.Tag})
	if err != nil {
		return false, nil, fmt.Errorf("place stop for %s at ₹%s: %w", st.Key, trig, err)
	}
	s.ID = id
	return false, []MCXEvent{{Text: fmt.Sprintf("%s stop placed: SL %s %d lot at trigger ₹%s (limit ₹%s)", st.Strategy, side, abs(st.Qty), trig, price)}}, nil
}
