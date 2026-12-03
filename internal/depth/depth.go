// Package depth is a market-depth order book shared by the Fyers TBT and
// Upstox depth feeds, and the order-book signals computed on it.
package depth

import "time"

// Level is one price level: price in paise, quantity in units (not lots).
type Level struct {
	Price  int64
	Qty    int64
	Orders int64
}

// Book is one contract's order book at an instant, best level first on each
// side. Levels with no quantity or price are dropped, so Bids and Asks may be
// shorter than the feed's depth.
type Book struct {
	Feed     string // fyers, upstox
	Symbol   string // the feed's name for the contract
	Bids     []Level
	Asks     []Level
	TBQ, TSQ int64     // total buy and sell quantity the exchange reports
	Exch     time.Time // the feed's timestamp of the update
	Recv     time.Time // when serene received it
}

// Valid reports whether both sides have a level and the book isn't crossed.
func (b Book) Valid() bool {
	return len(b.Bids) > 0 && len(b.Asks) > 0 && b.Bids[0].Price < b.Asks[0].Price
}

// Spread is the best ask minus the best bid in paise; 0 if not Valid.
func (b Book) Spread() int64 {
	if !b.Valid() {
		return 0
	}
	return b.Asks[0].Price - b.Bids[0].Price
}

// OBI is the order book imbalance over the top n levels of each side (all of
// them when n ≤ 0): (Σbid qty − Σask qty) / (Σbid qty + Σask qty), in −1..1.
// It is 0 for an empty book.
func (b Book) OBI(n int) float64 {
	var bq, aq int64
	for i, l := range b.Bids {
		if n > 0 && i >= n {
			break
		}
		bq += l.Qty
	}
	for i, l := range b.Asks {
		if n > 0 && i >= n {
			break
		}
		aq += l.Qty
	}
	if bq+aq == 0 {
		return 0
	}
	return float64(bq-aq) / float64(bq+aq)
}

// OFI is the multi-level order flow imbalance (Cont, Kukanov and Stoikov;
// Xu, Gould and Howison's multi-level form) from prev to b, summed over the
// top n levels: at each level i,
//
//	e = 1{Pb≥Pb'}·qb − 1{Pb≤Pb'}·qb' − 1{Pa≤Pa'}·qa + 1{Pa≥Pa'}·qa'
//
// where primed values are prev's. A level missing on one book counts as
// price 0 (bids) or never matching (asks) with no quantity.
func OFI(prev, b Book, n int) int64 {
	var e int64
	for i := range n {
		pb, qb := level(b.Bids, i)
		ppb, pqb := level(prev.Bids, i)
		pa, qa := level(b.Asks, i)
		ppa, pqa := level(prev.Asks, i)
		if pb >= ppb && pb > 0 {
			e += qb
		}
		if pb <= ppb && ppb > 0 {
			e -= pqb
		}
		if pa > 0 && (pa <= ppa || ppa == 0) {
			e -= qa
		}
		if ppa > 0 && (pa >= ppa || pa == 0) {
			e += pqa
		}
	}
	return e
}

func level(ls []Level, i int) (price, qty int64) {
	if i < len(ls) {
		return ls[i].Price, ls[i].Qty
	}
	return 0, 0
}
