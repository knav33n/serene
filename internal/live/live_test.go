package live

import (
	"context"
	"errors"
	"fmt"

	"serene/internal/market"
)

type fake struct {
	funds     market.Paise
	orders    map[string]*OrderState
	reqs      map[string]OrderReq
	log       []string
	held      map[string]int64
	failPlace bool // the request fails but the order is placed
	lostPlace bool // the request fails and nothing is placed
	slowCxl   bool // a cancel is accepted but the order stays Open (CANCEL PENDING)
	n         int
}

func newFake(funds float64) *fake {
	return &fake{funds: market.Rupees(funds), orders: map[string]*OrderState{}, reqs: map[string]OrderReq{}, held: map[string]int64{}}
}

func (f *fake) Name() string                                { return "zerodha" }
func (f *fake) Funds(context.Context) (market.Paise, error) { return f.funds, nil }
func (f *fake) Place(_ context.Context, o OrderReq) (string, error) {
	if f.lostPlace {
		f.lostPlace = false
		return "", errors.New("timeout")
	}
	f.n++
	id := fmt.Sprint(f.n)
	f.orders[id] = &OrderState{ID: id, Tag: o.Tag, Status: Open}
	f.reqs[id] = o
	f.log = append(f.log, fmt.Sprintf("place %s %s %s %d @%s/%s", id, o.Side, o.Type, o.Qty, o.Price, o.Trigger))
	if f.failPlace {
		f.failPlace = false
		return "", errors.New("timeout")
	}
	return id, nil
}
func (f *fake) Modify(_ context.Context, id string, o OrderReq) error {
	if f.orders[id].Status != Open {
		return errors.New("not open")
	}
	f.reqs[id] = o
	f.log = append(f.log, fmt.Sprintf("modify %s %d @%s/%s", id, o.Qty, o.Price, o.Trigger))
	return nil
}
func (f *fake) Cancel(_ context.Context, id string) error {
	o := f.orders[id]
	if o.Status != Open {
		return errors.New("not open")
	}
	if !f.slowCxl {
		o.Status = Cancelled
	}
	f.log = append(f.log, "cancel "+id)
	return nil
}
func (f *fake) Order(_ context.Context, id string) (OrderState, error) {
	o, ok := f.orders[id]
	if !ok {
		return OrderState{}, errors.New("no such order")
	}
	return *o, nil
}
func (f *fake) ByTag(_ context.Context, tag string) (OrderState, bool, error) {
	for _, o := range f.orders {
		if o.Tag == tag {
			return *o, true, nil
		}
	}
	return OrderState{}, false, nil
}
func (f *fake) Position(_ context.Context, in market.Instrument) (int64, error) {
	return f.held[in.Key()], nil
}

// fill fills qty of order id at price, updating the position.
func (f *fake) fill(id string, qty int64, price float64) {
	o := f.orders[id]
	r := f.reqs[id]
	o.Average = market.Rupees(price)
	o.Filled += qty
	if o.Filled == r.Qty {
		o.Status = Complete
	}
	if r.Side == market.Buy {
		f.held[r.Instrument.Key()] += qty
	} else {
		f.held[r.Instrument.Key()] -= qty
	}
}

func (f *fake) last() string { return f.log[len(f.log)-1] }
