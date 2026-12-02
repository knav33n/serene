package main

import (
	"context"
	"encoding/csv"
	"errors"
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
	"serene/internal/live"
	"serene/internal/market"
	"serene/internal/mcx"
)

// Hearth's strategy pages (POST /api/strategy {"name": …}): one page per live
// strategy — macd_cross, the STBT straddles and CloudMomentum — with what it
// is doing now from its state files, its open positions marked at Kite's
// last price, and every closed trade from its report.

type stratPageStatus struct {
	Label   string `json:"label"`
	Status  string `json:"status"`
	Halted  string `json:"halted,omitempty"`
	Working string `json:"working,omitempty"`
	Since   string `json:"since,omitempty"`
}

type stratPageOpen struct {
	By       string  `json:"by"` // the strategy cell or the broker
	Contract string  `json:"contract"`
	Side     string  `json:"side"` // long, short
	Qty      int64   `json:"qty"`
	Unit     string  `json:"unit"` // qty, lots
	Entry    float64 `json:"entry"`
	EntryAt  string  `json:"entry_at,omitempty"`
	LTP      float64 `json:"ltp"`
	PnL      float64 `json:"pnl"`
	Note     string  `json:"note,omitempty"`
}

type stratPageTrade struct {
	Day      string  `json:"day"`
	By       string  `json:"by"`
	Contract string  `json:"contract"`
	Side     string  `json:"side,omitempty"`
	Qty      int64   `json:"qty,omitempty"`
	Unit     string  `json:"unit,omitempty"`
	Entry    float64 `json:"entry,omitempty"`
	EntryAt  string  `json:"entry_at,omitempty"`
	Exit     float64 `json:"exit,omitempty"`
	ExitAt   string  `json:"exit_at,omitempty"`
	Why      string  `json:"why"`
	Gross    float64 `json:"gross"`
	Charges  float64 `json:"charges"`
	Priced   bool    `json:"priced"` // false: the broker has no charges API, net is before charges
	Net      float64 `json:"net"`
}

type stratPageSummary struct {
	Realised float64 `json:"realised"`
	Open     float64 `json:"open"`
	Net      float64 `json:"net"`
	Trades   int     `json:"trades"`
	Won      int     `json:"won"`
	Today    float64 `json:"today"` // closed today
}

type stratPage struct {
	Name    string            `json:"name"`
	Title   string            `json:"title"`
	About   string            `json:"about"`
	Summary stratPageSummary  `json:"summary"`
	Status  []stratPageStatus `json:"status"`
	Open    []stratPageOpen   `json:"open"`
	Trades  []stratPageTrade  `json:"trades"`
	Errors  []string          `json:"errors,omitempty"`
	At      string            `json:"at"`
}

var stratPageNames = []string{"macd", "stbt", "cloudmom"}

func stratPageData(ctx context.Context, kc func(context.Context) (*kite.Client, error), name, liveDir, reportsDir string) (*stratPage, error) {
	now := time.Now().In(market.IST)
	p := &stratPage{Name: name, At: now.Format("2006-01-02 15:04:05")}
	quotes := map[string]float64{} // EXCH:SYMBOL → LTP
	var want []string
	var err error
	switch name {
	case "macd":
		p.Title = "MACD Cross"
		p.About = "NIFTY ATM CE/PE (" + macdStartLabel + " open, round 100): buy the first 1m MACD(12,26,9) cross from " + macdStartLabel + ", one trade a day, on Zerodha, Upstox and Fyers, sized on each broker's margin: under ₹3L all of it on the ATM, ₹3L–₹5L ₹3L on the ATM and the rest one strike in the money, above ₹5L half ATM and half ITM, at most ₹8L in all; LIMIT sell at +2% net of charges once the LTP reaches it, else the intraday square-off."
		want, err = stratMACD(p, liveDir, filepath.Join(reportsDir, "live_macd.csv"), now)
	case "stbt":
		p.Title = "STBT"
		p.About = "NIFTY and SENSEX 1DTE ATM straddles sold the day before expiry, 1 lot NRML on Zerodha, with per-leg stops; held to the expiry-day exit."
		want, err = stratSTBT(p, liveDir, filepath.Join(reportsDir, "live_stbt.csv"), now)
	case "cloudmom":
		p.Title = "Cloud Momentum"
		p.About = "CloudMomentum (aggressive) on GOLDM and SILVERM futures, 1 lot each NRML on Zerodha, long and short with the chart's trailing stop."
		want, err = stratCloudMom(p, liveDir, filepath.Join(reportsDir, "live_cloudmom.csv"))
	default:
		return nil, fmt.Errorf("no strategy page %q", name)
	}
	if err != nil {
		p.Errors = append(p.Errors, err.Error())
	}
	if len(want) > 0 {
		c, err := kc(ctx)
		if err == nil {
			var qs map[string]kite.Quote
			if qs, err = c.Quotes(ctx, want); err == nil {
				for k, q := range qs {
					quotes[k] = q.Last
				}
			}
		}
		if err != nil {
			p.Errors = append(p.Errors, "Kite prices: "+err.Error())
		}
	}
	for i := range p.Open {
		o := &p.Open[i]
		k := o.Note // the quote key rides in Note until here
		o.Note = ""
		if l, ok := quotes[k]; ok && l > 0 {
			o.LTP = l
			mult := 1.0
			if o.Unit == "lots" { // MCX futures: lots × the contract's multiplier
				if in, ok := mcx.Specs[mcxSymbolName(o.Contract)]; ok {
					mult = float64(in.Multiplier)
				}
			}
			d := l - o.Entry
			if o.Side == "short" {
				d = -d
			}
			o.PnL = d * float64(o.Qty) * mult
		}
		p.Summary.Open += o.PnL
	}
	today := now.Format("2006-01-02")
	for _, t := range p.Trades {
		p.Summary.Realised += t.Net
		p.Summary.Trades++
		if t.Net > 0 {
			p.Summary.Won++
		}
		if t.Day == today {
			p.Summary.Today += t.Net
		}
	}
	p.Summary.Net = p.Summary.Realised + p.Summary.Open
	sort.SliceStable(p.Trades, func(i, j int) bool {
		a, b := p.Trades[i], p.Trades[j]
		return a.Day+a.ExitAt > b.Day+b.ExitAt
	})
	return p, nil
}

// readCSVMaps reads a report as rows keyed by header; a missing file is none.
func readCSVMaps(path string) ([]map[string]string, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	r := csv.NewReader(f)
	r.FieldsPerRecord = -1
	rows, err := r.ReadAll()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	var out []map[string]string
	for _, row := range rows[1:] {
		m := map[string]string{}
		for i, h := range rows[0] {
			if i < len(row) {
				m[h] = row[i]
			}
		}
		out = append(out, m)
	}
	return out, nil
}

func num(s string) float64 {
	v, _ := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return v
}

func stratMACD(p *stratPage, liveDir, report string, now time.Time) ([]string, error) {
	rows, err := readCSVMaps(report)
	for _, r := range rows {
		broker := r["broker"]
		if broker == "" {
			broker = "zerodha" // before Upstox and Fyers
		}
		priced := r["charges_priced"] != "false"
		qty, _ := strconv.ParseInt(r["qty"], 10, 64)
		p.Trades = append(p.Trades, stratPageTrade{Day: r["day"], By: brokerTitle(broker), Contract: r["trade_symbol"], Side: "long",
			Qty: qty, Unit: "qty", Entry: num(r["buy"]), EntryAt: r["buy_at"], Exit: num(r["sell"]), ExitAt: r["sell_at"],
			Why: map[string]string{"target": "+2% target", "squareoff": "square-off", "outside": "closed by hand"}[r["exit"]] +
				" · cross " + r["cross_bar"], Gross: num(r["gross"]), Charges: num(r["charges"]), Priced: priced, Net: num(r["net"])})
	}
	var st macdLiveState
	ok, serr := readJSONFile(filepath.Join(liveDir, "macd-"+market.DateOf(now).String()+".json"), &st)
	if serr != nil {
		return nil, errors.Join(err, serr)
	}
	if !ok || st.Strike == 0 {
		s := "waits for NIFTY's " + macdStartLabel + " bar"
		if !market.NSETradingDay(market.DateOf(now)) {
			s = "not a trading day"
		} else if minuteOfDay(now) >= macdLiveEnd {
			s = "no state today"
		}
		p.Status = append(p.Status, stratPageStatus{Label: "today", Status: s})
		return nil, err
	}
	p.Status = append(p.Status, stratPageStatus{Label: "today", Status: fmt.Sprintf("NIFTY %s open %.2f → ATM %.0f, expiry %s", macdStartLabel, st.Open, st.Strike, st.Expiry)})
	var want []string
	for _, l := range st.Legs {
		s := map[string]string{mlWatch: "watching for the first MACD buy cross", mlNone: "no trade: " + l.Note, mlMissed: "missed: " + l.Note}[l.Phase]
		if l.Phase == mlSignal {
			var parts []string
			for _, t := range l.Trades {
				x := strings.TrimSpace(brokerTitle(t.Broker)+" "+t.Kind+" "+t.Name) + " " + t.Phase
				switch t.Phase {
				case mtOpen, mtSelling:
					x += fmt.Sprintf(" %d @ ₹%.2f, target ₹%.2f", t.Qty, t.Buy, t.Target)
				case mtDone:
					x += fmt.Sprintf(" ₹%.2f→₹%.2f (%s)", t.Buy, t.Sell, t.Exit)
				case mtSkipped, mtFailed:
					x += ": " + t.Note
				}
				parts = append(parts, x)
			}
			s = fmt.Sprintf("crossed on the %s bar (close ₹%.2f) · %s", hhmm(l.Cross), l.CrossClose, strings.Join(parts, " · "))
		}
		p.Status = append(p.Status, stratPageStatus{Label: l.Symbol, Status: s})
		for _, t := range l.Trades {
			if t.Phase != mtOpen && t.Phase != mtSelling {
				continue
			}
			k := macdExchange + ":" + t.Name
			want = append(want, k)
			p.Open = append(p.Open, stratPageOpen{By: brokerTitle(t.Broker), Contract: t.Name, Side: "long", Qty: t.Qty, Unit: "qty",
				Entry: t.Buy, EntryAt: t.BuyAt.In(market.IST).Format("15:04:05"), Note: k})
		}
	}
	return want, err
}

// stratCostsFile is the charges schedule, relative to the app directory.
var stratCostsFile = "configs/costs.yaml"

func stratSTBT(p *stratPage, liveDir, report string, now time.Time) ([]string, error) {
	costs, cerr := cost.Load(stratCostsFile)
	rows, err := readCSVMaps(report)
	for _, r := range rows {
		p.Trades = append(p.Trades, stratPageTrade{Day: r["expiry"], By: r["strategy"], Contract: "straddle sold " + r["entry_day"],
			Why: r["trades"], Gross: num(r["gross"]), Charges: num(r["charges"]), Priced: true, Net: num(r["net"])})
	}
	var want []string
	var errs []error
	for _, r := range []live.STBTRules{live.NiftySTBT, live.SensexSTBT} {
		var st stbtState
		ok, serr := readJSONFile(filepath.Join(liveDir, "stbt-"+strings.ToLower(r.Index)+".json"), &st)
		if serr != nil {
			errs = append(errs, serr)
			continue
		}
		s := stratPageStatus{Label: r.Name, Halted: st.Halted}
		switch {
		case !ok:
			s.Status = "no state yet"
		case st.Active:
			var parts []string
			for _, l := range st.Legs {
				// the straddle's report row is written when it closes; until
				// then each finished sale and buy-back is a row of its own
				for i, t := range l.Trades {
					why := map[string]string{"sl": "stop", "exit": "exit"}[t.Reason]
					if why == "" {
						why = t.Reason
					}
					if i > 0 {
						why = fmt.Sprintf("re-entry %d · %s", i, why)
					}
					row := stratPageTrade{Day: t.ExitTime.In(market.IST).Format("2006-01-02"), By: r.Name, Contract: l.Symbol, Side: "short",
						Qty: st.Lot, Unit: "qty", Entry: t.Entry, EntryAt: t.EntryTime.In(market.IST).Format("02 Jan 15:04"),
						Exit: t.Exit, ExitAt: t.ExitTime.In(market.IST).Format("15:04:05"), Why: why + " · straddle still open",
						Gross: math.Round((t.Entry-t.Exit)*float64(st.Lot)*100) / 100}
					if cerr == nil {
						if c, err := stbtCharges(costs, r, &st.STBTState, l, t); err == nil {
							row.Charges, row.Priced = c.Rupees(), true
						}
					}
					row.Net = math.Round((row.Gross-row.Charges)*100) / 100
					p.Trades = append(p.Trades, row)
				}
				x := fmt.Sprintf("%.0f %s %s", l.Strike, l.Right, l.State)
				for _, t := range l.Trades {
					x += fmt.Sprintf(" · ₹%.2f→₹%.2f (%s)", t.Entry, t.Exit, t.Reason)
				}
				parts = append(parts, x)
				if l.State == live.LegOpen {
					k := r.Exchange + ":" + l.Symbol
					want = append(want, k)
					p.Open = append(p.Open, stratPageOpen{By: r.Name, Contract: l.Symbol, Side: "short", Qty: st.Lot, Unit: "qty",
						Entry: l.Entry, EntryAt: l.EntryT.In(market.IST).Format("02 Jan 15:04"), Note: k})
				}
				if l.Order != "" {
					s.Working = strings.TrimSpace(s.Working + fmt.Sprintf(" %s %s order", l.Right, l.Kind))
				}
			}
			s.Status = fmt.Sprintf("sold %s for the %s expiry (spot %.2f) · %s", st.EntryDay, st.Expiry, st.Spot, strings.Join(parts, " · "))
		default:
			s.Status = "flat: waits for the day before the next expiry"
		}
		p.Status = append(p.Status, s)
	}
	return want, errors.Join(append([]error{err}, errs...)...)
}

func stratCloudMom(p *stratPage, liveDir, report string) ([]string, error) {
	rows, err := readCSVMaps(report)
	for _, r := range rows {
		lots, _ := strconv.ParseInt(r["lots"], 10, 64)
		day, _, _ := strings.Cut(r["exit_time"], " ")
		p.Trades = append(p.Trades, stratPageTrade{Day: day, By: r["strategy"], Contract: r["contract"], Side: r["side"], Qty: lots, Unit: "lots",
			Entry: num(r["entry"]), EntryAt: r["entry_time"], Exit: num(r["exit"]), ExitAt: r["exit_time"], Why: r["reason"],
			Gross: num(r["gross"]), Charges: num(r["charges"]), Priced: true, Net: num(r["net"])})
	}
	var want []string
	var errs []error
	for _, name := range []string{"GOLDM", "SILVERM"} {
		var st live.CMState
		ok, serr := readJSONFile(filepath.Join(liveDir, "cloudmom-"+name+".json"), &st)
		if serr != nil {
			errs = append(errs, serr)
			continue
		}
		strat := "cloudmom_" + strings.ToLower(name)
		s := stratPageStatus{Label: strat, Halted: st.Halted}
		switch {
		case !ok:
			s.Status = "not started"
		case st.Qty != 0:
			sym := kiteSymbol(st.Key)
			s.Status = fmt.Sprintf("%s %d lot %s since %s", sideWord(sign64(st.Qty)), abs64(st.Qty), sym, st.EntryTime.In(market.IST).Format("02 Jan 15:04"))
			if st.Level != 0 {
				s.Status += fmt.Sprintf(" · stop level %.0f", st.Level)
			}
			k := "MCX:" + sym
			want = append(want, k)
			p.Open = append(p.Open, stratPageOpen{By: strat, Contract: sym, Side: sideWord(sign64(st.Qty)), Qty: abs64(st.Qty), Unit: "lots",
				Entry: st.Entry.Rupees(), EntryAt: st.EntryTime.In(market.IST).Format("02 Jan 15:04"), Note: k})
		default:
			s.Status = "flat: waiting for the next signal"
		}
		if ok {
			s.Since = st.Since.In(market.IST).Format("02 Jan 2006")
			if st.Reason != "" && st.Qty == 0 {
				s.Status += " · " + st.Reason
			}
			if o := st.Order; o != nil {
				s.Working = fmt.Sprintf("%s %d %s @ ₹%s (%s)", o.Side, o.Qty, kiteSymbol(o.Key), o.Price, o.Why)
			}
		}
		p.Status = append(p.Status, s)
	}
	return want, errors.Join(append([]error{err}, errs...)...)
}

// mcxSymbolName is the underlying of a Kite MCX future symbol: GOLDM27JANFUT → GOLDM.
func mcxSymbolName(sym string) string {
	i := strings.IndexFunc(sym, func(r rune) bool { return r >= '0' && r <= '9' })
	if i < 0 {
		return sym
	}
	return sym[:i]
}

// kiteSymbol is a serene MCX future key's Kite symbol: MCX:GOLDM:2027-01-05:FUT → GOLDM27JANFUT.
func kiteSymbol(key string) string {
	in, err := market.ParseKey(key)
	if err != nil {
		return key
	}
	t := time.Date(in.Expiry.Year, in.Expiry.Month, in.Expiry.Day, 0, 0, 0, 0, time.UTC)
	return in.Underlying + strings.ToUpper(t.Format("06Jan")) + "FUT"
}

func sign64(q int64) market.Side {
	switch {
	case q > 0:
		return market.Buy
	case q < 0:
		return market.Sell
	}
	return 0
}

func abs64(q int64) int64 {
	if q < 0 {
		return -q
	}
	return q
}
