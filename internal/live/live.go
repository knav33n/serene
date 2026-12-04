// Package live trades with real orders, one broker account at a time, or on
// paper against a PaperBook (paper.go): the
// STBT straddles (stbt.go), CloudMomentum (cloudmom.go) and the MCX futures
// cross (mcx.go). This file holds the broker interface they share.
package live

import (
	"context"

	"serene/internal/market"
)

// Status is an order's state, folded to what Step needs.
type Status int

const (
	Open      Status = iota // working, pending or trigger pending
	Complete                // fully filled
	Cancelled               // cancelled, possibly after a partial fill
	Rejected
)

func (s Status) String() string {
	return [...]string{"open", "complete", "cancelled", "rejected"}[s]
}

// OrderReq is a regular intraday order.
type OrderReq struct {
	Instrument     market.Instrument
	Side           market.Side
	Type           string // LIMIT or SL
	Qty            int64
	Price, Trigger market.Paise
	Tag            string
}

// OrderState is the broker's view of an order.
type OrderState struct {
	ID      string
	Tag     string
	Status  Status
	Filled  int64
	Average market.Paise
	Message string
}

// Broker is one account.
type Broker interface {
	Name() string
	// Funds is the money available for new positions.
	Funds(ctx context.Context) (market.Paise, error)
	Place(ctx context.Context, o OrderReq) (string, error)
	Modify(ctx context.Context, id string, o OrderReq) error
	Cancel(ctx context.Context, id string) error
	Order(ctx context.Context, id string) (OrderState, error)
	// ByTag finds today's order with the tag, if any.
	ByTag(ctx context.Context, tag string) (OrderState, bool, error)
	// Position is the account's net quantity in the instrument, intraday.
	Position(ctx context.Context, inst market.Instrument) (int64, error)
}
