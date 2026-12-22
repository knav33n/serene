package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"time"

	"serene/internal/cost"
	"serene/internal/kite"
	"serene/internal/market"
	"serene/internal/oflow"
	"serene/internal/paper"
	"serene/internal/slack"
)

// runOFlow paper trades order-flow bear spreads (internal/paper/oflow.go): no
// orders. A timer runs one pass a minute from 09:20 to 15:25. At 09:20 the F&O
// stocks are ranked by the order-flow terminal's Strongest Flow
// (internal/oflow) from Kite quotes and 1-minute bars; the top two bearish
// ones each get a 1-lot put spread, closed at 15:15. Fills are the live bid
// and ask. Every day is kept in data/live/oflow.json and in the Google Sheet
// (oflowsheet.go); with --slack, failures go to SLACK_ALERT_CHANNEL, once each.
func runOFlow(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("paper oflow", flag.ContinueOnError)
	useSlack := fs.Bool("slack", false, "post failures to SLACK_ALERT_CHANNEL")
	check := fs.Bool("check", false, "rank the stocks now (or at --at) and show the spreads it would buy; change nothing")
	atFlag := fs.String("at", "", "with --check: rank at this past minute, e.g. \"2026-12-22 09:20\", from Kite's history")
	top := fs.Int("top", 10, "with --check: bears to show")
	liveDir := fs.String("live-dir", "data/live", "state")
	costsFile := fs.String("costs", "configs/costs.yaml", "charges schedule")
	sheet := fs.String("sheet", oflowSheetID, "Google Sheet of every spread; empty for none")
	key := fs.String("sheet-key", "secrets/google-sheets.json", "the service account's key file, when .env has no GOOGLE_SHEETS_KEY")
	syncSheet := fs.Bool("sync-sheet", false, "write the sheet from the state and stop")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg := paper.DefaultOFlow()
	path := filepath.Join(*liveDir, "oflow.json")
	var st oflowState
	if _, err := readJSONFile(path, &st); err != nil {
		return err
	}
	if *check {
		return oflowCheck(ctx, cfg, &st, *atFlag, *top)
	}
	costs, err := cost.Load(*costsFile)
	if err != nil {
		return err
	}
	var client *slack.Client
	var channel string
	if *useSlack {
		if client, channel, err = openSlackChannel(ctx, "SLACK_ALERT_CHANNEL"); err != nil {
			return err
		}
	}
	if !*syncSheet {
		err = oflowPass(ctx, cfg, &st, path, time.Now())
		stbtAlertOnce(ctx, client, channel, filepath.Join(*liveDir, "oflow_alert.json"), "Order-flow bear spreads (paper)", err)
	}
	if *sheet == "" {
		return err
	}
	tables, serr := oflowTables(cfg, &st, costs)
	if serr == nil {
		serr = sheetSync(ctx, *key, *sheet, filepath.Join(*liveDir, "oflow-sheet.json"), tables)
	}
	stbtAlertOnce(ctx, client, channel, filepath.Join(*liveDir, "oflow-sheet_alert.json"), "Order Flow Bear Spreads Google Sheet", serr)
	return errors.Join(err, serr)
}

// oflowState is every day so far, oldest first.
type oflowState struct {
	Days []*oflowDay `json:"days"`
}

type oflowDay struct {
	Day      market.Date          `json:"day"`
	RankedAt time.Time            `json:"ranked_at,omitzero"`
	Universe int                  `json:"universe,omitempty"` // F&O stocks quoted
	Taped    int                  `json:"taped,omitempty"`    // of them, with 5 bars since 09:15
	Bears    int                  `json:"bears,omitempty"`
	Ranking  []oflowRanked        `json:"ranking,omitempty"` // the top bears
	Spreads  []*paper.OFlowSpread `json:"spreads,omitempty"`
	Skipped  string               `json:"skipped,omitempty"`
	Passed   []string             `json:"passed,omitempty"` // bears above the picks left out, and why
}

// oflowRanked is one bear at 09:20, for the sheet's Ranking tab.
type oflowRanked struct {
	Rank     int     `json:"rank"`
	Stock    string  `json:"stock"`
	LTP      float64 `json:"ltp"`
	ChgPct   float64 `json:"chg_pct"`
	Side     string  `json:"side"`
	Agree    int     `json:"agree"`
	Checks   int     `json:"checks"`
	Strength float64 `json:"strength"`
	FlowCr   float64 `json:"flow_cr"`
	Detail   string  `json:"detail"` // each check: vwap↓ poc↓ buy%· …
	VWAP     float64 `json:"vwap"`
	POC      float64 `json:"poc"`
	BuyPct   float64 `json:"buy_pct"`
	Imb      float64 `json:"imb"`
}

const oflowRankedShown = 10

// oflowPass ranks and buys once 09:20 has passed, then steps every working
// spread. A failure never loses what is already done.
func oflowPass(ctx context.Context, cfg paper.OFlowConfig, st *oflowState, path string, now time.Time) error {
	now = now.In(market.IST)
	today, m := market.DateOf(now), minuteOfDay(now)
	if early := oflowFrom(st, cfg.Start); early > 0 { // a pass before the test began wrote a day
		if err := writeJSONFile(path, st); err != nil {
			return err
		}
	}
	if today.Before(cfg.Start) || !market.NSETradingDay(today) || m < cfg.Rank || m > cfg.ExitBy {
		return nil
	}
	var errs []error
	for _, d := range st.Days {
		for _, s := range d.Spreads {
			if s.Working() && d.Day.Before(today) {
				errs = append(errs, fmt.Errorf("%s %s spread was never closed on %s", d.Day, s.Stock, d.Day))
			}
		}
	}
	ranking := len(st.Days) == 0 || st.Days[len(st.Days)-1].Day.Before(today)
	if ranking && m >= cfg.Rank+cfg.RankWithin {
		st.Days = append(st.Days, &oflowDay{Day: today, Skipped: "Not ranked by 09:30"})
		return errors.Join(append(errs, writeJSONFile(path, st))...)
	}
	var day *oflowDay
	if !ranking {
		day = st.Days[len(st.Days)-1]
	}
	working := false
	if day != nil {
		for _, s := range day.Spreads {
			working = working || s.Working()
		}
	}
	if !ranking && !working {
		return errors.Join(errs...)
	}
	kc, err := kiteClient(ctx)
	if err != nil {
		return err
	}
	if ranking {
		d, err := oflowRankDay(ctx, kc, cfg, today, today.At(cfg.Rank/60, cfg.Rank%60), true)
		if err != nil {
			return errors.Join(append(errs, fmt.Errorf("ranking: %w", err))...)
		}
		st.Days = append(st.Days, d)
		day = d
		for _, s := range d.Spreads {
			fmt.Printf("picked %s (#%d, %+.2f%%, %d/%d bearish, strength %.1f): buy %s, sell %s\n",
				s.Stock, s.Rank, s.ChgPct, s.Agree, s.Checks, s.Strength, s.Long.Symbol, s.Short.Symbol)
		}
		if d.Skipped != "" {
			fmt.Println("skipped:", d.Skipped)
		}
		if err := writeJSONFile(path, st); err != nil {
			return err
		}
	}
	var keys []string
	for _, s := range day.Spreads {
		if s.Working() {
			keys = append(keys, "NFO:"+s.Long.Symbol, "NFO:"+s.Short.Symbol)
		}
	}
	if len(keys) == 0 {
		return errors.Join(errs...)
	}
	m = minuteOfDay(time.Now()) // ranking takes over a minute
	qs, err := kc.Quotes(ctx, keys)
	if err != nil {
		return errors.Join(append(errs, fmt.Errorf("put quotes: %w", err))...)
	}
	at := time.Now()
	q := func(sym string) paper.OFlowQuote {
		v := qs["NFO:"+sym]
		return paper.OFlowQuote{Bid: v.Bid(), Ask: v.Ask(), Last: v.Last}
	}
	for _, s := range day.Spreads {
		if !s.Working() {
			continue
		}
		if paper.StepOFlow(cfg, s, m, at, q(s.Long.Symbol), q(s.Short.Symbol)) {
			switch s.State {
			case paper.OFlowOpen:
				fmt.Printf("bought %s spread: %s at ₹%.2f, %s at ₹%.2f, debit ₹%.0f\n", s.Stock, s.Long.Symbol, s.Long.Entry, s.Short.Symbol, s.Short.Entry, s.Debit())
			case paper.OFlowClosed:
				fmt.Printf("closed %s spread: %s at ₹%.2f, %s at ₹%.2f, ₹%.0f before charges\n", s.Stock, s.Long.Symbol, s.Long.Exit, s.Short.Symbol, s.Short.Exit, s.Mark)
			default:
				fmt.Printf("%s spread %s: %s\n", s.Stock, s.State, s.Reason)
			}
		}
	}
	return errors.Join(append(errs, writeJSONFile(path, st))...)
}

// oflowFrom drops the days before start, returning how many.
func oflowFrom(st *oflowState, start market.Date) int {
	kept := st.Days[:0]
	for _, d := range st.Days {
		if !d.Day.Before(start) {
			kept = append(kept, d)
		}
	}
	n := len(st.Days) - len(kept)
	st.Days = kept
	return n
}

// oflowStock is an F&O stock: its NSE token and its puts.
type oflowStock struct {
	Name  string
	Token int64
	Puts  []kite.Instrument
}

// oflowUniverse is every stock with NFO futures and an NSE equity of the same
// name; indices have none and drop out.
func oflowUniverse(ctx context.Context, kc *kite.Client) ([]*oflowStock, error) {
	nfo, err := kc.Instruments(ctx, "NFO")
	if err != nil {
		return nil, fmt.Errorf("kite NFO instruments: %w", err)
	}
	nse, err := kc.Instruments(ctx, "NSE")
	if err != nil {
		return nil, fmt.Errorf("kite NSE instruments: %w", err)
	}
	eq := map[string]int64{}
	for _, i := range nse {
		if i.Type == "EQ" && i.Segment == "NSE" {
			eq[i.Symbol] = i.Token
		}
	}
	by := map[string]*oflowStock{}
	var out []*oflowStock
	for _, i := range nfo {
		if i.Type == "FUT" && by[i.Name] == nil && eq[i.Name] != 0 {
			by[i.Name] = &oflowStock{Name: i.Name, Token: eq[i.Name]}
			out = append(out, by[i.Name])
		}
	}
	for _, i := range nfo {
		if s := by[i.Name]; s != nil && i.Type == "PE" {
			s.Puts = append(s.Puts, i)
		}
	}
	if len(out) < 100 {
		return nil, fmt.Errorf("only %d F&O stocks in Kite's lists", len(out))
	}
	return out, nil
}

// oflowInputs builds each stock's flow inputs as of the minute at (its bar
// not yet in). live takes price, VWAP, volume and the book from Kite's quotes
// now; otherwise, for a past minute, from the bars alone, with no book.
func oflowInputs(ctx context.Context, kc *kite.Client, stocks []*oflowStock, at time.Time, live bool) ([]oflow.Stock, int, error) {
	day := market.DateOf(at)
	open := day.At(9, 15)
	var qs map[string]kite.Quote
	if live {
		var keys []string
		for _, s := range stocks {
			keys = append(keys, "NSE:"+s.Name)
		}
		var err error
		if qs, err = kc.Quotes(ctx, keys); err != nil {
			return nil, 0, fmt.Errorf("stock quotes: %w", err)
		}
	}
	var out []oflow.Stock
	taped := 0
	for _, s := range stocks {
		cs, err := kc.Candles(ctx, s.Token, "minute", open, at, false)
		if err != nil {
			return nil, 0, fmt.Errorf("%s bars: %w", s.Name, err)
		}
		var bars []oflow.Bar
		for _, c := range cs {
			if !c.Time.Before(open) && c.Time.Before(at) {
				bars = append(bars, oflow.Bar{Open: c.Open, High: c.High, Low: c.Low, Close: c.Close, Volume: float64(c.Volume)})
			}
		}
		in := oflow.Missing(s.Name)
		in.RangePct = oflow.RangePct(threeMinute(bars))
		tape, ok := oflow.TapeStats(bars)
		if ok {
			taped++
			in.POC, in.CVD, in.BuyPct, in.Volume = tape.POC, tape.CVD, tape.BuyPct, tape.Volume
		}
		if live {
			q, found := qs["NSE:"+s.Name]
			if !found || q.Last <= 0 {
				continue
			}
			in.LTP, in.Prev, in.VWAP = q.Last, q.OHLC.Close, q.AvgPrice
			if v := float64(q.Volume); v >= in.Volume {
				in.Volume = v
			}
			if t := q.BuyQty + q.SellQty; t > 0 {
				in.Imb = math.Round(float64(q.BuyQty-q.SellQty)/float64(t)*10000) / 100
			}
		} else {
			if len(bars) == 0 {
				continue
			}
			ds, err := kc.Candles(ctx, s.Token, "day", day.AddDays(-10).At(0, 0), day.AddDays(-1).At(23, 59), false)
			if err != nil {
				return nil, 0, fmt.Errorf("%s days: %w", s.Name, err)
			}
			if len(ds) == 0 {
				continue
			}
			in.LTP, in.Prev, in.VWAP = bars[len(bars)-1].Close, ds[len(ds)-1].Close, tape.VWAP
		}
		if in.Prev > 0 {
			in.ChgPct = math.Round((in.LTP-in.Prev)/in.Prev*10000) / 100
		}
		out = append(out, in)
	}
	return out, taped, nil
}

// threeMinute groups 1-minute bars from 09:15 into the terminal's 3-minute
// candles, the last one possibly short.
func threeMinute(bars []oflow.Bar) []oflow.Bar {
	var out []oflow.Bar
	for i, b := range bars {
		if i%3 == 0 {
			out = append(out, b)
			continue
		}
		c := &out[len(out)-1]
		c.High, c.Low, c.Close, c.Volume = math.Max(c.High, b.High), math.Min(c.Low, b.Low), b.Close, c.Volume+b.Volume
	}
	return out
}

// oflowRankDay ranks the stocks as of at and picks the day's spreads.
func oflowRankDay(ctx context.Context, kc *kite.Client, cfg paper.OFlowConfig, today market.Date, at time.Time, live bool) (*oflowDay, error) {
	stocks, err := oflowUniverse(ctx, kc)
	if err != nil {
		return nil, err
	}
	ins, taped, err := oflowInputs(ctx, kc, stocks, at, live)
	if err != nil {
		return nil, err
	}
	if taped < len(stocks)/2 {
		return nil, fmt.Errorf("only %d of %d stocks have 5 minutes of bars", taped, len(stocks))
	}
	bears := oflow.Bears(oflow.Rank(ins))
	d := &oflowDay{Day: today, RankedAt: time.Now(), Universe: len(ins), Taped: taped, Bears: len(bears)}
	for i, b := range bears[:min(oflowRankedShown, len(bears))] {
		d.Ranking = append(d.Ranking, oflowRanked{Rank: i + 1, Stock: b.Symbol, LTP: b.LTP, ChgPct: b.ChgPct, Side: b.Side, Agree: b.AgreeBear(),
			Checks: b.N, Strength: b.StrengthBear(), FlowCr: round2(b.RupeeFlowCr), Detail: checksText(b.Checks),
			VWAP: b.VWAP, POC: b.POC, BuyPct: nanZero(b.BuyPct), Imb: nanZero(b.Imb)})
	}
	byName := map[string]*oflowStock{}
	for _, s := range stocks {
		byName[s.Name] = s
	}
	for i, b := range bears {
		if len(d.Spreads) == cfg.Picks {
			break
		}
		if b.ChgPct <= cfg.EventPct {
			d.Passed = append(d.Passed, fmt.Sprintf("#%d %s: down %.2f%%, event risk", i+1, b.Symbol, b.ChgPct))
			continue
		}
		s, why := oflowSpread(byName[b.Symbol], b, today, cfg)
		if s == nil {
			d.Passed = append(d.Passed, fmt.Sprintf("#%d %s: %s", i+1, b.Symbol, why))
			continue
		}
		s.Rank = i + 1
		d.Spreads = append(d.Spreads, s)
	}
	if len(d.Spreads) == 0 {
		d.Skipped = "No bearish stock with puts to buy"
	}
	return d, nil
}

func oflowSpread(st *oflowStock, b oflow.Scored, today market.Date, cfg paper.OFlowConfig) (*paper.OFlowSpread, string) {
	if st == nil {
		return nil, "not in the F&O list"
	}
	var exps []market.Date
	for _, p := range st.Puts {
		exps = append(exps, p.Expiry)
	}
	exp, ok := paper.OFlowExpiry(exps, today)
	if !ok {
		return nil, "no puts listed after today"
	}
	var strikes []float64
	by := map[float64]kite.Instrument{}
	for _, p := range st.Puts {
		if p.Expiry == exp {
			strikes = append(strikes, p.Strike)
			by[p.Strike] = p
		}
	}
	long, short, ok := paper.OFlowStrikes(strikes, b.LTP)
	if !ok {
		return nil, fmt.Sprintf("no put strike below the one nearest ₹%.2f", b.LTP)
	}
	l, s := by[long], by[short]
	return &paper.OFlowSpread{Stock: b.Symbol, ChgPct: b.ChgPct, Agree: b.AgreeBear(), Checks: b.N, Strength: b.StrengthBear(),
		FlowCr: round2(b.RupeeFlowCr), Spot: b.LTP, Expiry: exp, Lot: l.LotSize, Lots: cfg.Lots,
		Long:  paper.OFlowLeg{Symbol: l.Symbol, Token: l.Token, Strike: long},
		Short: paper.OFlowLeg{Symbol: s.Symbol, Token: s.Token, Strike: short},
		State: paper.OFlowWaiting}, ""
}

// checksText is each check and its side: ↓ bearish, ↑ bullish, · neutral.
func checksText(cs []oflow.Check) string {
	var parts []string
	for _, c := range cs {
		mark := "·"
		if c.Dir > 0 {
			mark = "↑"
		} else if c.Dir < 0 {
			mark = "↓"
		}
		parts = append(parts, c.Key+mark)
	}
	return strings.Join(parts, " ")
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

func nanZero(v float64) float64 {
	if math.IsNaN(v) {
		return 0
	}
	return v
}

func oflowCheck(ctx context.Context, cfg paper.OFlowConfig, st *oflowState, atFlag string, top int) error {
	kc, err := kiteClient(ctx)
	if err != nil {
		return err
	}
	at, live := time.Now().In(market.IST).Truncate(time.Minute), true
	if atFlag != "" {
		if at, err = time.ParseInLocation("2006-01-02 15:04", atFlag, market.IST); err != nil {
			return fmt.Errorf("--at: %w", err)
		}
		live = false
	}
	day := market.DateOf(at)
	start := time.Now()
	d, err := oflowRankDay(ctx, kc, cfg, day, at, live)
	if err != nil {
		return err
	}
	src := "live quotes"
	if !live {
		src = "bars only, no book (Net Flow stands in)"
	}
	fmt.Printf("%s %s, %s: %d stocks, %d with 5+ bars, %d bearish, ranked in %s\n", day, at.Format("15:04"), src,
		d.Universe, d.Taped, d.Bears, time.Since(start).Round(time.Second))
	for _, r := range d.Ranking[:min(top, len(d.Ranking))] {
		fmt.Printf("  #%-2d %-12s %8.2f %+6.2f%%  %s %d/%d  strength %5.1f  flow ₹%.2f cr  %s\n",
			r.Rank, r.Stock, r.LTP, r.ChgPct, r.Side, r.Agree, r.Checks, r.Strength, r.FlowCr, r.Detail)
	}
	for _, p := range d.Passed {
		fmt.Println("  passed over", p)
	}
	var keys []string
	for _, s := range d.Spreads {
		keys = append(keys, "NFO:"+s.Long.Symbol, "NFO:"+s.Short.Symbol)
	}
	qs := map[string]kite.Quote{}
	if len(keys) > 0 {
		if qs, err = kc.Quotes(ctx, keys); err != nil {
			return err
		}
	}
	for _, s := range d.Spreads {
		l, sh := qs["NFO:"+s.Long.Symbol], qs["NFO:"+s.Short.Symbol]
		fmt.Printf("would buy %s %s (bid %.2f ask %.2f) and sell %s (bid %.2f ask %.2f), %d lot of %d; now: debit ₹%.0f\n",
			s.Stock, s.Long.Symbol, l.Bid(), l.Ask(), s.Short.Symbol, sh.Bid(), sh.Ask(), s.Lots, s.Lot, (l.Ask()-sh.Bid())*float64(s.Qty()))
	}
	for _, d := range st.Days {
		for _, s := range d.Spreads {
			if s.Working() {
				fmt.Printf("  %s %s: %s, marked ₹%.0f\n", d.Day, s.Stock, s.State, s.Mark)
			}
		}
	}
	return nil
}
