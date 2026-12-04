package main

import (
	"context"
	"fmt"
	"time"

	"serene/internal/kite"
	"serene/internal/live"
)

// kitePaperPrices feeds a live.PaperBook from Kite: last prices from quotes
// and 1m bars from historical candles, each cached within a run so a pass
// that looks at an order several times asks Kite once.
type kitePaperPrices struct {
	kc     *kite.Client
	exch   string
	tokens map[string]int64 // symbol → instrument token

	ltp     map[string]float64
	ltpAt   map[string]time.Time
	bars    map[string][]live.PaperBar
	barsTo  map[string]time.Time
	barFrom map[string]time.Time
}

func newKitePaperPrices(kc *kite.Client, exch string, tokens map[string]int64) *kitePaperPrices {
	return &kitePaperPrices{kc: kc, exch: exch, tokens: tokens, ltp: map[string]float64{}, ltpAt: map[string]time.Time{},
		bars: map[string][]live.PaperBar{}, barsTo: map[string]time.Time{}, barFrom: map[string]time.Time{}}
}

func (k *kitePaperPrices) LTP(ctx context.Context, symbol string) (float64, error) {
	if t, ok := k.ltpAt[symbol]; ok && time.Since(t) < 2*time.Second {
		return k.ltp[symbol], nil
	}
	key := k.exch + ":" + symbol
	qs, err := k.kc.Quotes(ctx, []string{key})
	if err != nil {
		return 0, fmt.Errorf("paper quote %s: %w", symbol, err)
	}
	k.ltp[symbol], k.ltpAt[symbol] = qs[key].Last, time.Now()
	return qs[key].Last, nil
}

func (k *kitePaperPrices) Bars(ctx context.Context, symbol string, from, to time.Time) ([]live.PaperBar, error) {
	if c, ok := k.barsTo[symbol]; !ok || c.Before(to) || from.Before(k.barFrom[symbol]) {
		tok, ok := k.tokens[symbol]
		if !ok || tok == 0 {
			return nil, fmt.Errorf("paper: no instrument token for %s", symbol)
		}
		cs, err := k.kc.Candles(ctx, tok, "minute", from, to, false)
		if err != nil {
			return nil, fmt.Errorf("paper bars %s: %w", symbol, err)
		}
		var bs []live.PaperBar
		for _, c := range cs {
			bs = append(bs, live.PaperBar{Time: c.Time, Open: c.Open, High: c.High, Low: c.Low, Close: c.Close})
		}
		k.bars[symbol], k.barsTo[symbol], k.barFrom[symbol] = bs, to, from
	}
	var out []live.PaperBar
	for _, b := range k.bars[symbol] {
		if !b.Time.Before(from) && b.Time.Before(to) {
			out = append(out, b)
		}
	}
	return out, nil
}
