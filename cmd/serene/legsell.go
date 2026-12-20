package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"path/filepath"
	"sort"
	"time"

	"serene/internal/cost"
	"serene/internal/kite"
	"serene/internal/market"
	"serene/internal/paper"
	"serene/internal/slack"
)

// runLegSell paper trades NIFTY leg selling (internal/paper/legsell.go): no
// orders. A timer runs one pass a minute through the day. Signals come from
// Kite's closed 1m bars, fills are the live bid and ask. Every leg is kept in
// data/live/legsell.json and in the Google Sheet (legsellsheet.go); with
// --slack, failures go to SLACK_ALERT_CHANNEL, once each.
func runLegSell(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("paper legsell", flag.ContinueOnError)
	useSlack := fs.Bool("slack", false, "post failures to SLACK_ALERT_CHANNEL")
	check := fs.Bool("check", false, "show the next expiry, live prices and the open legs; change nothing")
	liveDir := fs.String("live-dir", "data/live", "state")
	costsFile := fs.String("costs", "configs/costs.yaml", "charges schedule")
	sheet := fs.String("sheet", "1z3Cmno5twGQ7cayE0XY78i8BpOdETKSVzXeJYpYGX0Q", "Google Sheet of every leg; empty for none")
	key := fs.String("sheet-key", "secrets/google-sheets.json", "the service account's key file, when .env has no GOOGLE_SHEETS_KEY")
	syncSheet := fs.Bool("sync-sheet", false, "write the sheet from the state and stop")
	if err := fs.Parse(args); err != nil {
		return err
	}
	costs, err := cost.Load(*costsFile)
	if err != nil {
		return err
	}
	path := filepath.Join(*liveDir, "legsell.json")
	var st legSellState
	if _, err := readJSONFile(path, &st); err != nil {
		return err
	}
	cfg := paper.DefaultLegSell()
	if *check {
		return legSellCheck(ctx, cfg, &st)
	}
	var client *slack.Client
	var channel string
	if *useSlack {
		if client, channel, err = openSlackChannel(ctx, "SLACK_ALERT_CHANNEL"); err != nil {
			return err
		}
	}
	if !*syncSheet {
		err = legSellPass(ctx, cfg, &st, path, time.Now())
		stbtAlertOnce(ctx, client, channel, filepath.Join(*liveDir, "legsell_alert.json"), "NIFTY leg selling (paper)", err)
	}
	if *sheet == "" {
		return err
	}
	tables, serr := legSellTables(cfg, &st, costs)
	if serr == nil {
		serr = sheetSync(ctx, *key, *sheet, filepath.Join(*liveDir, "legsell-sheet.json"), tables)
	}
	stbtAlertOnce(ctx, client, channel, filepath.Join(*liveDir, "legsell-sheet_alert.json"), "NIFTY Leg Selling Google Sheet", serr)
	return errors.Join(err, serr)
}

// legSellState is every day so far, oldest first.
type legSellState struct {
	Days []*legSellDay `json:"days"`
}

type legSellDay struct {
	Day     market.Date         `json:"day"`
	Expiry  market.Date         `json:"expiry,omitzero"`
	Spot    float64             `json:"spot,omitempty"` // NIFTY when the strikes were picked
	Lot     int64               `json:"lot,omitempty"`  // units
	Lots    int64               `json:"lots,omitempty"`
	Legs    []*paper.LegSellLeg `json:"legs,omitempty"`
	Skipped string              `json:"skipped,omitempty"`
}

func (d *legSellDay) done() bool {
	for _, l := range d.Legs {
		if l.Working() {
			return false
		}
	}
	return true
}

// legSellPass steps every working leg, then picks today's once the 09:30 bar
// has closed. A failure never loses the legs already stepped.
func legSellPass(ctx context.Context, cfg paper.LegSellConfig, st *legSellState, path string, now time.Time) error {
	now = now.In(market.IST)
	today, m := market.DateOf(now), minuteOfDay(now)
	if !market.NSETradingDay(today) || m < cfg.Open || m > cfg.Close {
		return nil
	}
	type item struct {
		day *legSellDay
		leg *paper.LegSellLeg
	}
	var work []item
	for _, d := range st.Days {
		for _, l := range d.Legs {
			if l.NeedsBars(today) {
				work = append(work, item{d, l})
			}
		}
	}
	picking := m > cfg.Ref && (len(st.Days) == 0 || st.Days[len(st.Days)-1].Day.Before(today))
	if picking && m >= cfg.PickBy {
		st.Days = append(st.Days, &legSellDay{Day: today, Skipped: "No strikes were picked by 10:00"})
		if err := writeJSONFile(path, st); err != nil {
			return err
		}
		picking = false
	}
	if len(work) == 0 && !picking {
		return nil
	}
	kc, err := kiteClient(ctx)
	if err != nil {
		return err
	}
	var errs []error
	if picking {
		d, err := legSellPick(ctx, kc, cfg, today)
		if err != nil {
			errs = append(errs, fmt.Errorf("picking today's strikes: %w", err))
		} else {
			st.Days = append(st.Days, d)
			for _, l := range d.Legs {
				work = append(work, item{d, l})
				fmt.Printf("picked %s, ₹%.2f at 09:30, sells at ₹%.2f or less\n", l.Symbol, l.Ref, l.Ref*(1-cfg.Wait))
			}
			if err := writeJSONFile(path, st); err != nil {
				return err
			}
		}
	}
	for _, w := range work {
		bars, err := legSellBars(ctx, kc, w.leg.Token, w.day.Day, time.Now())
		if err != nil {
			errs = append(errs, fmt.Errorf("%s bars: %w", w.leg.Symbol, err))
			continue
		}
		qs, err := kc.Quotes(ctx, []string{"NFO:" + w.leg.Symbol})
		if err != nil {
			errs = append(errs, fmt.Errorf("%s quote: %w", w.leg.Symbol, err))
			continue
		}
		q := qs["NFO:"+w.leg.Symbol]
		at := time.Now() // when the quote was taken
		if paper.StepLegSell(cfg, w.day.Day, w.leg, at, bars, q.Bid(), q.Ask()) {
			if w.leg.State == paper.LegSellOpen {
				fmt.Printf("sold %s at ₹%.2f, stop ₹%.2f\n", w.leg.Symbol, w.leg.Sold, w.leg.StopAt)
			} else {
				fmt.Printf("closed %s at ₹%.2f: %s\n", w.leg.Symbol, w.leg.Exit, w.leg.Reason)
			}
		} else if today == w.day.Expiry && w.leg.State == paper.LegSellOpen && m >= cfg.Exit+5 {
			errs = append(errs, fmt.Errorf("%s should have closed at 09:25 and expires today: no ask", w.leg.Symbol))
		}
		if err := writeJSONFile(path, st); err != nil {
			return err
		}
	}
	return errors.Join(errs...)
}

func legSellBars(ctx context.Context, kc *kite.Client, token int64, from market.Date, now time.Time) ([]paper.FlyBar, error) {
	cs, err := kc.Candles(ctx, token, "minute", from.At(9, 15), now, false)
	if err != nil {
		return nil, err
	}
	var out []paper.FlyBar
	for _, c := range cs {
		out = append(out, paper.FlyBar{Time: c.Time, Open: c.Open, High: c.High, Low: c.Low, Close: c.Close, Volume: c.Volume})
	}
	return out, nil
}

// legSellChain is NIFTY's next expiry after today: its strikes on the step
// within 1,500 points of spot.
func legSellChain(ctx context.Context, kc *kite.Client, cfg paper.LegSellConfig, today market.Date) (*legSellDay, []kite.Instrument, error) {
	ins, err := kc.Instruments(ctx, "NFO")
	if err != nil {
		return nil, nil, fmt.Errorf("kite NFO instruments: %w", err)
	}
	qs, err := kc.Quotes(ctx, []string{niftyIndexQuote})
	if err != nil {
		return nil, nil, err
	}
	d := &legSellDay{Day: today, Spot: qs[niftyIndexQuote].Last}
	if d.Spot <= 0 {
		return nil, nil, errors.New("no NIFTY price")
	}
	for _, i := range ins {
		if i.Name == "NIFTY" && i.Type == "CE" && today.Before(i.Expiry) && (d.Expiry.IsZero() || i.Expiry.Before(d.Expiry)) {
			d.Expiry = i.Expiry
		}
	}
	var out []kite.Instrument
	for _, i := range ins {
		if i.Name == "NIFTY" && i.Expiry == d.Expiry && (i.Type == "CE" || i.Type == "PE") &&
			math.Mod(i.Strike, cfg.Step) == 0 && math.Abs(i.Strike-d.Spot) <= 1500 {
			out = append(out, i)
			d.Lot = i.LotSize
		}
	}
	if len(out) == 0 || d.Lot <= 0 {
		return nil, nil, fmt.Errorf("kite lists no NIFTY options near %.0f after %s", d.Spot, today)
	}
	d.Lots = cfg.Lots(d.Lot)
	return d, out, nil
}

// legSellNear is each side's strikes priced nearest the target now, the ones
// whose 09:30 price is worth asking for.
func legSellNear(cfg paper.LegSellConfig, chain []kite.Instrument, last func(kite.Instrument) float64, right string, n int) []kite.Instrument {
	var out []kite.Instrument
	for _, i := range chain {
		if i.Type == right && last(i) > 0 {
			out = append(out, i)
		}
	}
	sort.SliceStable(out, func(a, b int) bool {
		return math.Abs(last(out[a])-cfg.Target) < math.Abs(last(out[b])-cfg.Target)
	})
	return out[:min(n, len(out))]
}

// legSellPick is today's call and put, by their 09:30 bars' opens.
func legSellPick(ctx context.Context, kc *kite.Client, cfg paper.LegSellConfig, today market.Date) (*legSellDay, error) {
	d, chain, err := legSellChain(ctx, kc, cfg, today)
	if err != nil {
		return nil, err
	}
	if d.Lots < 1 {
		return nil, fmt.Errorf("the risk doesn't cover one lot of %d", d.Lot)
	}
	var keys []string
	for _, i := range chain {
		keys = append(keys, "NFO:"+i.Symbol)
	}
	qs, err := kc.Quotes(ctx, keys)
	if err != nil {
		return nil, err
	}
	last := func(i kite.Instrument) float64 { return qs["NFO:"+i.Symbol].Last }
	at := today.At(cfg.Ref/60, cfg.Ref%60)
	for _, right := range []string{"CE", "PE"} {
		var leg *paper.LegSellLeg
		for _, i := range legSellNear(cfg, chain, last, right, 6) {
			cs, err := kc.Candles(ctx, i.Token, "minute", at, at.Add(time.Minute), false)
			if err != nil {
				return nil, fmt.Errorf("%s 09:30 bar: %w", i.Symbol, err)
			}
			for _, c := range cs {
				if c.Time.Equal(at) && c.Volume > 0 && c.Open > 0 && (leg == nil || cfg.Better(i.Strike, c.Open, leg.Strike, leg.Ref)) {
					leg = &paper.LegSellLeg{Right: market.Right(right), Symbol: i.Symbol, Token: i.Token, Strike: i.Strike, Ref: c.Open, State: paper.LegSellWaiting}
				}
			}
		}
		if leg == nil {
			return nil, fmt.Errorf("no %s has a 09:30 bar yet", right)
		}
		d.Legs = append(d.Legs, leg)
	}
	return d, nil
}

func legSellCheck(ctx context.Context, cfg paper.LegSellConfig, st *legSellState) error {
	now := time.Now().In(market.IST)
	today := market.DateOf(now)
	kc, err := kiteClient(ctx)
	if err != nil {
		return err
	}
	d, chain, err := legSellChain(ctx, kc, cfg, today)
	if err != nil {
		return err
	}
	fmt.Printf("%s, trading day %v: NIFTY %.2f, would sell the %s expiry, %d lot(s) of %d, %d options\n",
		today, market.NSETradingDay(today), d.Spot, d.Expiry, d.Lots, d.Lot, len(chain))
	var keys []string
	for _, i := range chain {
		keys = append(keys, "NFO:"+i.Symbol)
	}
	qs, err := kc.Quotes(ctx, keys)
	if err != nil {
		return err
	}
	for _, right := range []string{"CE", "PE"} {
		for _, i := range legSellNear(cfg, chain, func(i kite.Instrument) float64 { return qs["NFO:"+i.Symbol].Last }, right, 1) {
			q := qs["NFO:"+i.Symbol]
			bars, err := legSellBars(ctx, kc, i.Token, today.AddDays(-4), now)
			if err != nil {
				return err
			}
			fmt.Printf("  nearest ₹100: %s last %.2f bid %.2f ask %.2f, %d minute bars in 4 days\n", i.Symbol, q.Last, q.Bid(), q.Ask(), len(bars))
		}
	}
	for _, d := range st.Days {
		for _, l := range d.Legs {
			if l.Working() {
				fmt.Printf("  %s %s: %s, 09:30 ₹%.2f, sold ₹%.2f, stop ₹%.2f\n", d.Day, l.Symbol, l.State, l.Ref, l.Sold, l.StopAt)
			}
		}
	}
	return nil
}
