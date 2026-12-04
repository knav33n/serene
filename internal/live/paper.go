package live

// PaperBook is a pretend exchange account for paper trading a live
// strategy: the strategy code runs unchanged against it, and its orders fill
// against real market prices instead of reaching a broker.
//
// Fills, each time the book is looked at:
//   - an SL order triggers on the first closed 1m bar after it was placed
//     (or last looked at) whose low (SELL) or high (BUY) reaches the trigger,
//     or on the last price; it fills at the trigger, or at the bar's open
//     when the bar opened through it (a gap). A fill beyond the SL's limit
//     leaves it OPEN at the limit, as the exchange would, for the strategy to
//     chase;
//   - a LIMIT fills at the last price once that is at or through the limit,
//     or at the limit when a closed bar since it was placed traded through it;
//   - at the session close a DAY order still working is cancelled.

import (
	"context"
	"fmt"
	"strings"
	"time"

	"serene/internal/kite"
	"serene/internal/market"
)

// PaperOrder is one order in the book, priced in rupees.
type PaperOrder struct {
	ID      string    `json:"id"`
	Tag     string    `json:"tag,omitempty"`
	Symbol  string    `json:"symbol"`
	Side    string    `json:"side"` // BUY, SELL
	Type    string    `json:"type"` // LIMIT, SL
	Qty     int64     `json:"qty"`
	Price   float64   `json:"price"`
	Trigger float64   `json:"trigger,omitempty"`
	Status  string    `json:"status"` // TRIGGER PENDING, OPEN, COMPLETE, CANCELLED
	Filled  int64     `json:"filled,omitempty"`
	Average float64   `json:"average,omitempty"`
	Placed  time.Time `json:"placed"`
	Seen    time.Time `json:"seen"` // bars before this have been looked at
	Done    time.Time `json:"done,omitzero"`
	Message string    `json:"message,omitempty"`
}

// PaperBook is the account: orders and net positions by symbol.
type PaperBook struct {
	Seq    int              `json:"seq"`
	Orders []*PaperOrder    `json:"orders"`
	Pos    map[string]int64 `json:"pos"`
}

// PaperBar is one closed 1m bar.
type PaperBar struct {
	Time                   time.Time
	Open, High, Low, Close float64
}

// PaperPrices is the market the book fills against.
type PaperPrices interface {
	// LTP is the last traded price, 0 when there is none.
	LTP(ctx context.Context, symbol string) (float64, error)
	// Bars are the 1m bars starting in [from, to).
	Bars(ctx context.Context, symbol string, from, to time.Time) ([]PaperBar, error)
}

// Paper is a PaperBook with its market and session.
type Paper struct {
	Book   *PaperBook
	Prices PaperPrices
	// Close is the session end on a day: working orders lapse then.
	Close func(d market.Date) time.Time
	Open  func(d market.Date) time.Time
	Now   func() time.Time
}

func (p *Paper) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

func final(s string) bool { return s == "COMPLETE" || s == "CANCELLED" || s == "REJECTED" }

// Place adds an order and returns its id.
func (p *Paper) Place(ctx context.Context, o kite.OrderRequest) (string, error) {
	if o.Type != "LIMIT" && o.Type != "SL" {
		return "", fmt.Errorf("paper: order type %s not supported", o.Type)
	}
	if o.Qty <= 0 {
		return "", fmt.Errorf("paper: quantity %d", o.Qty)
	}
	now := p.now()
	p.Book.Seq++
	po := &PaperOrder{ID: fmt.Sprintf("paper%d", p.Book.Seq), Tag: o.Tag, Symbol: o.Symbol, Side: strings.ToUpper(o.Side), Type: o.Type,
		Qty: o.Qty, Price: o.Price, Trigger: o.Trigger, Status: "OPEN", Placed: now, Seen: now}
	if o.Type == "SL" {
		po.Status = "TRIGGER PENDING"
	}
	p.Book.Orders = append(p.Book.Orders, po)
	// the order is in the book either way; a price error is retried on the next look
	_ = p.sync(ctx, po)
	return po.ID, nil
}

// Modify changes a working order's type, price or trigger.
func (p *Paper) Modify(ctx context.Context, id string, o kite.OrderRequest) error {
	po := p.find(id)
	if po == nil {
		return fmt.Errorf("paper: no order %s", id)
	}
	if err := p.sync(ctx, po); err != nil {
		return err
	}
	if final(po.Status) {
		return fmt.Errorf("paper: order %s is %s", id, po.Status)
	}
	if o.Type != "" {
		if o.Type == "LIMIT" {
			po.Status = "OPEN"
		}
		po.Type = o.Type
	}
	if o.Price > 0 {
		po.Price = o.Price
	}
	if o.Trigger > 0 {
		po.Trigger = o.Trigger
	}
	return p.sync(ctx, po)
}

// Cancel cancels a working order; one that has already filled stays filled.
func (p *Paper) Cancel(ctx context.Context, id string) error {
	po := p.find(id)
	if po == nil {
		return fmt.Errorf("paper: no order %s", id)
	}
	if err := p.sync(ctx, po); err != nil {
		return err
	}
	if final(po.Status) {
		return nil
	}
	po.Status, po.Done = "CANCELLED", p.now()
	return nil
}

// Order is the order as of now.
func (p *Paper) Order(ctx context.Context, id string) (kite.Order, error) {
	po := p.find(id)
	if po == nil {
		return kite.Order{}, fmt.Errorf("paper: no order %s", id)
	}
	if err := p.sync(ctx, po); err != nil {
		return kite.Order{}, err
	}
	return po.kite(), nil
}

// Orders is every order placed today.
func (p *Paper) Orders(ctx context.Context) ([]kite.Order, error) {
	if err := p.SyncAll(ctx); err != nil {
		return nil, err
	}
	today := market.DateOf(p.now().In(market.IST))
	var out []kite.Order
	for _, po := range p.Book.Orders {
		if market.DateOf(po.Placed.In(market.IST)) == today {
			out = append(out, po.kite())
		}
	}
	return out, nil
}

// Position is the net quantity held in the symbol.
func (p *Paper) Position(ctx context.Context, symbol string) (int64, error) {
	if err := p.SyncAll(ctx); err != nil {
		return 0, err
	}
	return p.Book.Pos[symbol], nil
}

// SyncAll brings every working order up to now, and forgets orders that
// finished more than a week ago.
func (p *Paper) SyncAll(ctx context.Context) error {
	cut := p.now().AddDate(0, 0, -7)
	keep := p.Book.Orders[:0]
	for _, po := range p.Book.Orders {
		if err := p.sync(ctx, po); err != nil {
			return err
		}
		if final(po.Status) && po.Done.Before(cut) {
			continue
		}
		keep = append(keep, po)
	}
	p.Book.Orders = keep
	return nil
}

func (p *Paper) find(id string) *PaperOrder {
	for _, po := range p.Book.Orders {
		if po.ID == id {
			return po
		}
	}
	return nil
}

func (po *PaperOrder) kite() kite.Order {
	return kite.Order{ID: po.ID, Tag: po.Tag, Status: po.Status, Symbol: po.Symbol, Side: po.Side, Type: po.Type, Qty: po.Qty,
		Filled: po.Filled, Price: po.Price, Trigger: po.Trigger, Average: po.Average, StatusMessage: po.Message}
}

func (p *Paper) fill(po *PaperOrder, px float64, at time.Time) {
	po.Status, po.Filled, po.Average, po.Done = "COMPLETE", po.Qty, px, at
	if p.Book.Pos == nil {
		p.Book.Pos = map[string]int64{}
	}
	q := po.Qty
	if po.Side == "SELL" {
		q = -q
	}
	p.Book.Pos[po.Symbol] += q
	if p.Book.Pos[po.Symbol] == 0 {
		delete(p.Book.Pos, po.Symbol)
	}
}

// buyable says a LIMIT on the side trades at px: a BUY at or under its
// limit, a SELL at or over it.
func buyable(side string, px, limit float64) bool {
	if side == "BUY" {
		return px <= limit+1e-9
	}
	return px >= limit-1e-9
}

// sync works one order forward to now.
func (p *Paper) sync(ctx context.Context, po *PaperOrder) error {
	if final(po.Status) {
		return nil
	}
	now := p.now()
	day := market.DateOf(po.Placed.In(market.IST))
	closeAt := p.Close(day)
	end := now
	if closeAt.Before(end) {
		end = closeAt
	}
	// closed bars since the order was last looked at
	from := po.Seen.Truncate(time.Minute).Add(time.Minute)
	to := end.Truncate(time.Minute)
	if to.After(from) {
		bars, err := p.Prices.Bars(ctx, po.Symbol, from, to)
		if err != nil {
			return err
		}
		for _, b := range bars {
			if b.Time.Before(from) || !b.Time.Before(to) {
				continue
			}
			if p.step(po, b) {
				return nil
			}
		}
		po.Seen = to
	}
	if !now.Before(closeAt) {
		po.Status, po.Done, po.Message = "CANCELLED", closeAt, "lapsed at the session close"
		return nil
	}
	if p.Open != nil && now.Before(p.Open(day)) {
		return nil
	}
	ltp, err := p.Prices.LTP(ctx, po.Symbol)
	if err != nil || ltp <= 0 {
		return err
	}
	if po.Status == "TRIGGER PENDING" {
		if po.Side == "SELL" && ltp > po.Trigger || po.Side == "BUY" && ltp < po.Trigger {
			return nil
		}
		po.Status = "OPEN"
	}
	if buyable(po.Side, ltp, po.Price) {
		p.fill(po, ltp, now)
	}
	return nil
}

// step applies one closed bar; it reports a fill.
func (p *Paper) step(po *PaperOrder, b PaperBar) bool {
	at := b.Time.Add(time.Minute)
	if po.Status == "TRIGGER PENDING" {
		var px float64
		switch {
		case po.Side == "SELL" && b.Low <= po.Trigger:
			px = min(po.Trigger, b.Open)
		case po.Side == "BUY" && b.High >= po.Trigger:
			px = max(po.Trigger, b.Open)
		default:
			return false
		}
		po.Status = "OPEN"
		if buyable(po.Side, px, po.Price) {
			p.fill(po, px, at)
			return true
		}
		// gapped beyond the limit: it rests at the limit from here
		return false
	}
	// a resting LIMIT
	switch {
	case po.Side == "BUY" && b.Low <= po.Price:
		p.fill(po, min(po.Price, b.Open), at)
	case po.Side == "SELL" && b.High >= po.Price:
		p.fill(po, max(po.Price, b.Open), at)
	default:
		return false
	}
	return true
}

// PaperMCX is the Broker for MCX strategies (CloudMomentum) on a PaperBook:
// quantities are lots, prices paise.
type PaperMCX struct {
	P       *Paper
	Symbols map[string]string // instrument key → Kite symbol
}

func (z *PaperMCX) Name() string { return "paper" }

func (z *PaperMCX) Funds(ctx context.Context) (market.Paise, error) { return market.Rupees(1e9), nil }

func (z *PaperMCX) req(o OrderReq) (kite.OrderRequest, error) {
	sym, ok := z.Symbols[o.Instrument.Key()]
	if !ok {
		return kite.OrderRequest{}, fmt.Errorf("no Kite symbol for %s", o.Instrument.Key())
	}
	return kite.OrderRequest{Exchange: "MCX", Symbol: sym, Side: sideName(o.Side), Type: o.Type, Product: "NRML",
		Qty: o.Qty, Price: o.Price.Rupees(), Trigger: o.Trigger.Rupees(), Tag: o.Tag}, nil
}

func (z *PaperMCX) Place(ctx context.Context, o OrderReq) (string, error) {
	r, err := z.req(o)
	if err != nil {
		return "", err
	}
	return z.P.Place(ctx, r)
}

func (z *PaperMCX) Modify(ctx context.Context, id string, o OrderReq) error {
	r, err := z.req(o)
	if err != nil {
		return err
	}
	return z.P.Modify(ctx, id, r)
}

func (z *PaperMCX) Cancel(ctx context.Context, id string) error { return z.P.Cancel(ctx, id) }

func (z *PaperMCX) Order(ctx context.Context, id string) (OrderState, error) {
	o, err := z.P.Order(ctx, id)
	return kiteState(o), err
}

func (z *PaperMCX) ByTag(ctx context.Context, tag string) (OrderState, bool, error) {
	os, err := z.P.Orders(ctx)
	if err != nil {
		return OrderState{}, false, err
	}
	for _, o := range os {
		if o.Tag == tag {
			return kiteState(o), true, nil
		}
	}
	return OrderState{}, false, nil
}

func (z *PaperMCX) Position(ctx context.Context, in market.Instrument) (int64, error) {
	return z.P.Position(ctx, z.Symbols[in.Key()])
}
