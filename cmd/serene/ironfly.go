package main

import (
	"context"
	"encoding/csv"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"serene/internal/cost"
	"serene/internal/kite"
	"serene/internal/market"
	"serene/internal/paper"
	"serene/internal/slack"
)

// runIronFly paper trades the "We trade" NIFTY iron fly (internal/paper/ironfly.go):
// no orders, 2 lots, two books (Rules adjusts, Plain never does). A timer
// runs one pass a minute, 09:15–15:30. Everything goes to
// SLACK_IRONFLY_CHANNEL. State is data/live/ironfly-<day>.json, each pass's
// option chain is added to data/ironfly/<day>.csv, and each day's two results
// to reports/paper_ironfly.csv and, a row a spread, the "We Trade" Google
// Sheet (retried every pass until 15:59).
func runIronFly(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("paper ironfly", flag.ContinueOnError)
	useSlack := fs.Bool("slack", false, "post everything to SLACK_IRONFLY_CHANNEL")
	check := fs.Bool("check", false, "show today's contracts, prices and state; change nothing")
	replay := fs.String("replay", "", "run the rules on a saved <day>/chain.csv and print what they do; changes nothing")
	replayExp := fs.String("replay-expiry", "", "with --replay: use only options whose first column contains this")
	liveDir := fs.String("live-dir", "data/live", "state")
	dir := fs.String("dir", "data/ironfly", "chain snapshots")
	report := fs.String("report", "reports/paper_ironfly.csv", "daily results")
	costsFile := fs.String("costs", "configs/costs.yaml", "charges schedule")
	sheet := fs.String("sheet", "1dck-tOjTJOVQTo51pealuxhdoMilxGmrvgCPxQJZZMA", "Google Sheet for each finished day's trades; empty for none")
	key := fs.String("sheet-key", "secrets/google-sheets.json", "the service account's key file, when .env has no GOOGLE_SHEETS_KEY")
	syncSheet := fs.Bool("sync-sheet", false, "write every finished day to the sheet and stop")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *syncSheet {
		return flySheet(ctx, *key, *sheet, *liveDir)
	}
	costs, err := cost.Load(*costsFile)
	if err != nil {
		return err
	}
	if *replay != "" {
		return replayFly(*replay, *replayExp, costs)
	}
	var client *slack.Client
	var channel string
	if *useSlack && !*check {
		if client, channel, err = openSlackChannel(ctx, "SLACK_IRONFLY_CHANNEL"); err != nil {
			return err
		}
	}
	err = ironFlyPass(ctx, client, channel, *check, *liveDir, *dir, *report, costs)
	if err == nil && !*check && *sheet != "" {
		err = flySheetOnce(ctx, *key, *sheet, *liveDir)
	}
	if !*check {
		stbtAlertOnce(ctx, client, channel, filepath.Join(*liveDir, "ironfly_alert.json"), "iron fly (paper)", err)
	}
	return err
}

// flyDay is a day's state file.
type flyDay struct {
	paper.FlyState
	Day      market.Date       `json:"day"`
	Expiry   market.Date       `json:"expiry"`
	Symbols  map[string]string `json:"symbols"` // 26000CE → Kite symbol, every strike of the expiry near ATM
	FutToken int64             `json:"fut_token"`
	Reported bool              `json:"reported"`
	Sheeted  bool              `json:"sheeted,omitempty"` // in the Google Sheet
}

const flyTitle = "*PAPER iron fly*"

func flyPath(dir string, d market.Date) string {
	return filepath.Join(dir, "ironfly-"+d.String()+".json")
}

func ironFlyPass(ctx context.Context, client *slack.Client, channel string, check bool, liveDir, dir, report string, costs *cost.Schedule) error {
	now := time.Now().In(market.IST)
	today := market.DateOf(now)
	if m := minuteOfDay(now); !check && (!market.NSETradingDay(today) || m < 9*60+15 || m > 15*60+30) {
		return nil
	}
	cfg := paper.DefaultFly()
	path := flyPath(liveDir, today)
	var st flyDay
	ok, err := readJSONFile(path, &st)
	if err != nil {
		return err
	}
	if st.Reported || st.Skipped != "" {
		return nil
	}
	kc, err := kiteClient(ctx)
	if err != nil {
		return err
	}
	if !ok {
		if st, err = newFlyDay(ctx, kc, cfg, today); err != nil {
			return err
		}
	}
	t, err := flyMarket(ctx, kc, &st, now)
	if err != nil {
		return err
	}
	if check {
		k := math.Round(t.Spot/cfg.Step) * cfg.Step
		fmt.Printf("%s: NIFTY %.2f, expiry %s, %d units a leg, %d contracts, %d future bars\n", today, t.Spot, st.Expiry, st.Qty, len(st.Symbols), len(t.Bars))
		for _, key := range []string{paper.FlyKey(k, "CE"), paper.FlyKey(k+cfg.Wing, "CE"), paper.FlyKey(k, "PE"), paper.FlyKey(k-cfg.Wing, "PE")} {
			q := t.Quotes[key]
			fmt.Printf("  %s %s bid %.2f ask %.2f last %.2f OI %.0f\n", key, st.Symbols[key], q.Bid, q.Ask, q.Last, q.OI)
		}
		fmt.Printf("  entered %v, side %d, range %.1f–%.1f, rules net %.0f closed %q, plain net %.0f closed %q\n",
			st.Entered, st.Side, st.Low, st.High, st.Rules.Net(), st.Rules.Closed, st.Plain.Net(), st.Plain.Closed)
		return nil
	}
	if !ok {
		flyLeftOpen(ctx, client, channel, liveDir, today)
	}
	evs := paper.StepFly(cfg, &st.FlyState, t, flyCharges(costs, st.Expiry, st.Qty/cfg.Lots))
	done := st.Entered && st.Over()
	st.Reported = done
	if err := writeJSONFile(path, st); err != nil {
		return err
	}
	if err := saveFlyChain(filepath.Join(dir, today.String()+".csv"), st.Expiry, t); err != nil {
		fmt.Fprintln(os.Stderr, "iron fly chain:", err)
	}
	for _, e := range evs {
		post(ctx, client, channel, flyEventText(e, &st))
	}
	if done {
		return flyReport(ctx, client, channel, report, &st)
	}
	return nil
}

// newFlyDay picks the day's expiry, options and future from Kite's list.
func newFlyDay(ctx context.Context, kc *kite.Client, cfg paper.FlyConfig, today market.Date) (flyDay, error) {
	st := flyDay{Day: today, Symbols: map[string]string{}}
	ins, err := kc.Instruments(ctx, "NFO")
	if err != nil {
		return st, fmt.Errorf("kite NFO instruments: %w", err)
	}
	qs, err := kc.Quotes(ctx, []string{niftyIndexQuote})
	if err != nil {
		return st, err
	}
	spot := qs[niftyIndexQuote].Last
	if spot <= 0 {
		return st, errors.New("no NIFTY price")
	}
	var exps []market.Date
	var fut kite.Instrument
	for _, i := range ins {
		switch {
		case i.Name != "NIFTY":
		case i.Type == "CE":
			exps = append(exps, i.Expiry)
		case i.Type == "FUT" && !i.Expiry.Before(today) && (fut.Token == 0 || i.Expiry.Before(fut.Expiry)):
			fut = i
		}
	}
	sort.Slice(exps, func(a, b int) bool { return exps[a].Before(exps[b]) })
	st.Expiry, st.FutToken = paper.FlyExpiry(today, exps), fut.Token
	if st.Expiry.IsZero() || st.FutToken == 0 {
		return st, errors.New("kite lists no NIFTY options or future")
	}
	// room past the OI ratio's strikes for the day's move
	lo, hi := spot-cfg.Chain-600, spot+cfg.Chain+600
	for _, i := range ins {
		if i.Name == "NIFTY" && i.Expiry == st.Expiry && (i.Type == "CE" || i.Type == "PE") && i.Strike >= lo && i.Strike <= hi {
			st.Symbols[paper.FlyKey(i.Strike, i.Type)] = i.Symbol
			st.Qty = i.LotSize * cfg.Lots
		}
	}
	if st.Qty <= 0 {
		return st, fmt.Errorf("kite lists no NIFTY options near %.0f for %s", spot, st.Expiry)
	}
	return st, nil
}

// flyMarket is the chain's quotes and the future's bars now.
func flyMarket(ctx context.Context, kc *kite.Client, st *flyDay, now time.Time) (paper.FlyTick, error) {
	t := paper.FlyTick{Now: now, Quotes: map[string]paper.FlyQuote{}}
	keys := []string{niftyIndexQuote}
	for _, s := range st.Symbols {
		keys = append(keys, "NFO:"+s)
	}
	qs, err := kc.Quotes(ctx, keys)
	if err != nil {
		return t, err
	}
	t.Spot = qs[niftyIndexQuote].Last
	for k, s := range st.Symbols {
		if q, ok := qs["NFO:"+s]; ok {
			t.Quotes[k] = paper.FlyQuote{Bid: q.Bid(), Ask: q.Ask(), Last: q.Last, OI: q.OI}
		}
	}
	cs, err := kc.Candles(ctx, st.FutToken, "minute", st.Day.At(9, 15), now, false)
	if err != nil {
		return t, fmt.Errorf("NIFTY future candles: %w", err)
	}
	for _, c := range cs {
		t.Bars = append(t.Bars, paper.FlyBar{Time: c.Time, Open: c.Open, High: c.High, Low: c.Low, Close: c.Close, Volume: c.Volume})
	}
	return t, nil
}

func flyCharges(costs *cost.Schedule, exp market.Date, lot int64) paper.FlyCharge {
	return func(strike float64, right, side string, qty int64, price float64, t time.Time) (float64, error) {
		s := market.Buy
		if side == "SELL" {
			s = market.Sell
		}
		c, err := costs.Charges(market.Fill{Instrument: market.Option(market.NFO, "NIFTY", exp, market.Rupees(strike), market.Right(right), lot),
			Side: s, Qty: qty, Price: market.Rupees(price), Time: t, Kind: market.Traded})
		return c.Rupees(), err
	}
}

// flyLeftOpen warns about an earlier day whose books never closed.
func flyLeftOpen(ctx context.Context, client *slack.Client, channel, liveDir string, today market.Date) {
	files, _ := filepath.Glob(filepath.Join(liveDir, "ironfly-*.json"))
	sort.Strings(files)
	if len(files) == 0 {
		return
	}
	var st flyDay
	if ok, err := readJSONFile(files[len(files)-1], &st); ok && err == nil && st.Day.Before(today) && st.Entered && !st.Reported {
		post(ctx, client, channel, fmt.Sprintf(":warning: %s: %s was never closed (no pass got through after 15:00), so it isn't in the results", flyTitle, st.Day))
	}
}

func saveFlyChain(path string, exp market.Date, t paper.FlyTick) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	isNew := !fileExists(path)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	w := csv.NewWriter(f)
	if isNew {
		_ = w.Write([]string{"time", "expiry", "option", "bid", "ask", "last", "oi"})
	}
	num := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
	at := t.Now.Format("15:04:05")
	_ = w.Write([]string{at, "", "NIFTY", "", "", num(t.Spot), ""})
	keys := make([]string, 0, len(t.Quotes))
	for k := range t.Quotes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		q := t.Quotes[k]
		_ = w.Write([]string{at, exp.String(), k, num(q.Bid), num(q.Ask), num(q.Last), num(q.OI)})
	}
	w.Flush()
	return errors.Join(w.Error(), f.Close())
}

func flyEventText(e paper.FlyEvent, st *flyDay) string {
	switch e.Kind {
	case "entry":
		return fmt.Sprintf(":dart: %s entered, %d lots, %s expiry. %s", flyTitle, paper.DefaultFly().Lots, st.Expiry, e.Text)
	case "skip":
		return fmt.Sprintf(":double_vertical_bar: %s skipped today: %s", flyTitle, e.Text)
	case "range":
		return fmt.Sprintf(":straight_ruler: %s opening range: %s", flyTitle, e.Text)
	case "poke", "held":
		return fmt.Sprintf(":eyes: %s %s", flyTitle, e.Text)
	case "adjust":
		return fmt.Sprintf(":arrows_counterclockwise: %s Rules adjusted, %s", flyTitle, e.Text)
	case "stop":
		return fmt.Sprintf(":octagonal_sign: %s %s", flyTitle, e.Text)
	case "wait":
		return fmt.Sprintf(":hourglass: %s %s", flyTitle, e.Text)
	case "exit":
		return fmt.Sprintf(":leftwards_arrow_with_hook: %s exit, %s", flyTitle, e.Text)
	}
	return flyTitle + " " + e.Text
}

const flyCapital = 240000 // their ₹12L for 10 lots, scaled to 2

var flyHeader = []string{"day", "book", "expiry", "strike", "adjusts", "at_extreme", "gross", "charges", "net", "worst", "closed"}

// flyReport records the day and posts both books' results and totals.
func flyReport(ctx context.Context, client *slack.Client, channel, report string, st *flyDay) error {
	var adj, ext []string
	for _, a := range st.Adjusts {
		adj = append(adj, fmt.Sprintf("%s %+d", a.Time.In(market.IST).Format("15:04"), a.Side))
		ext = append(ext, fmt.Sprint(a.AtExtreme))
	}
	for _, x := range []struct {
		name string
		b    *paper.FlyBook
		a, e string
	}{{"rules", &st.Rules, strings.Join(adj, " | "), strings.Join(ext, " | ")}, {"plain", &st.Plain, "", ""}} {
		if err := appendCSVRow(report, flyHeader, []string{st.Day.String(), x.name, st.Expiry.String(), fmt.Sprintf("%.0f", st.Strike), x.a, x.e,
			fmt.Sprintf("%.2f", x.b.Cash), fmt.Sprintf("%.2f", x.b.Charges), fmt.Sprintf("%.2f", x.b.Net()), fmt.Sprintf("%.2f", x.b.Low), x.b.Closed}); err != nil {
			return err
		}
	}
	text := fmt.Sprintf(":checkered_flag: %s %s, after charges (%d adjustments):", flyTitle, st.Day, len(st.Adjusts))
	tot, err := flyTotals(report)
	for _, x := range []struct {
		key, name string
		b         *paper.FlyBook
	}{{"rules", "Rules", &st.Rules}, {"plain", "Plain fly", &st.Plain}} {
		text += fmt.Sprintf("\n• %s *%s* (charges ₹%.0f, worst %s)", x.name, paper.FlyRupees(x.b.Net()), x.b.Charges, paper.FlyRupees(x.b.Low))
		if t := tot[x.key]; t.days > 0 {
			text += fmt.Sprintf(" · %d days: %s, won %d%%, max drawdown %.1f%%", t.days, paper.FlyRupees(t.net), t.won*100/t.days, t.mdd*100)
		}
	}
	post(ctx, client, channel, text)
	return err
}

type flyTotal struct {
	days, won int
	net, mdd  float64 // mdd is a fraction of the account's peak, from flyCapital
}

func flyTotals(report string) (map[string]flyTotal, error) {
	f, err := os.Open(report)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		return nil, err
	}
	out, peak := map[string]flyTotal{}, map[string]float64{}
	for _, r := range rows[1:] {
		net, err := strconv.ParseFloat(r[8], 64)
		if err != nil {
			return nil, err
		}
		t := out[r[1]]
		t.days++
		t.net += net
		if net > 0 {
			t.won++
		}
		eq := flyCapital + t.net
		peak[r[1]] = math.Max(math.Max(peak[r[1]], flyCapital), eq)
		t.mdd = math.Max(t.mdd, (peak[r[1]]-eq)/peak[r[1]])
		out[r[1]] = t
	}
	return out, nil
}

// replayFly runs the rules over a day's saved 1m chain
// (~/INSIGHTS/wetrade/<day>/chain.csv: label, strike, right, time, OHLC,
// volume, OI; right XX is the future). Fills are the minute's close ± ₹0.50.
// It has no spot, so ATM is the strike's put-call parity.
func replayFly(path, expiry string, costs *cost.Schedule) error {
	day, err := market.ParseDate(filepath.Base(filepath.Dir(path)))
	if err != nil {
		return fmt.Errorf("--replay wants <day>/chain.csv: %w", err)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil {
		return err
	}
	var bars []paper.FlyBar
	opts := map[int]map[string]paper.FlyQuote{} // minute → closes
	seen := map[time.Time]bool{}
	for _, r := range rows[1:] {
		hm, err := time.Parse("15:04", r[3])
		if err != nil {
			return err
		}
		var v [6]float64
		for i := range v {
			if v[i], err = strconv.ParseFloat(r[4+i], 64); err != nil {
				return err
			}
		}
		at := day.At(hm.Hour(), hm.Minute())
		if r[2] == "XX" {
			if !seen[at] {
				seen[at] = true
				bars = append(bars, paper.FlyBar{Time: at, Open: v[0], High: v[1], Low: v[2], Close: v[3], Volume: int64(v[4])})
			}
			continue
		}
		if !strings.Contains(r[0], expiry) {
			continue
		}
		m := minuteOfDay(at)
		if opts[m] == nil {
			opts[m] = map[string]paper.FlyQuote{}
		}
		opts[m][r[1]+r[2]] = paper.FlyQuote{Bid: math.Max(v[3]-0.5, 0.05), Ask: v[3] + 0.5, Last: v[3], OI: v[5]}
	}
	sort.Slice(bars, func(a, b int) bool { return bars[a].Time.Before(bars[b].Time) })
	cfg := paper.DefaultFly()
	st := flyDay{Day: day, FlyState: paper.FlyState{Qty: 65 * cfg.Lots}}
	quotes := map[string]paper.FlyQuote{}
	for m := 9*60 + 15; m <= 15*60+30 && !st.Over(); m++ {
		for k, q := range opts[m-1] { // what was known when minute m began
			quotes[k] = q
		}
		t := paper.FlyTick{Now: day.At(m/60, m%60).Add(5 * time.Second), Quotes: quotes, Bars: bars, Spot: paritySpot(quotes)}
		for _, e := range paper.StepFly(cfg, &st.FlyState, t, flyCharges(costs, day, 65)) {
			fmt.Printf("%02d:%02d %s: %s\n", m/60, m%60, e.Kind, e.Text)
		}
	}
	fmt.Printf("%s rules net %.0f (charges %.0f, worst %.0f), plain net %.0f (charges %.0f, worst %.0f)\n", day,
		st.Rules.Net(), st.Rules.Charges, st.Rules.Low, st.Plain.Net(), st.Plain.Charges, st.Plain.Low)
	return nil
}

// paritySpot is K + C − P at the strike whose CE and PE are closest.
func paritySpot(q map[string]paper.FlyQuote) float64 {
	best, spot := math.Inf(1), 0.0
	for k, ce := range q {
		pe, ok := q[strings.TrimSuffix(k, "CE")+"PE"]
		if !strings.HasSuffix(k, "CE") || !ok || ce.Last <= 0 || pe.Last <= 0 {
			continue
		}
		strike, _ := strconv.ParseFloat(strings.TrimSuffix(k, "CE"), 64)
		if d := math.Abs(ce.Last - pe.Last); d < best {
			best, spot = d, strike+ce.Last-pe.Last
		}
	}
	return spot
}
