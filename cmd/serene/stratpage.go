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

// Hearth's strategy pages (POST /api/strategy {"name": …}): one page per
// strategy — the STBT straddles and CloudMomentum — with what it
// is doing now from its state files, its open positions marked at the
// last price, and every closed trade from its paper and live reports. Paper
// and real money are never added together.

const (
	stratPaper = "Paper"
	stratLive  = "Live"
)

// stratReports are a strategy's reports, <mode>_<name>.csv.
var stratReports = []struct{ mode, prefix string }{{stratPaper, "paper_"}, {stratLive, "live_"}}

type stratPageStatus struct {
	Label   string `json:"label"`
	Status  string `json:"status"`
	Halted  string `json:"halted,omitempty"`
	Working string `json:"working,omitempty"`
	Since   string `json:"since,omitempty"`
}

type stratPageOpen struct {
	Mode     string  `json:"mode"`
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
	Mode     string  `json:"mode"`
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
	Mode     string  `json:"mode"`
	Realised float64 `json:"realised"`
	Open     float64 `json:"open"`
	Net      float64 `json:"net"`
	Trades   int     `json:"trades"`
	Won      int     `json:"won"`
	Today    float64 `json:"today"` // closed today
}

type stratPage struct {
	Name  string `json:"name"`
	Title string `json:"title"`
	About string `json:"about"`
	// Summary has a total for each mode with trades or positions, paper first.
	Summary []stratPageSummary `json:"summary"`
	Status  []stratPageStatus  `json:"status"`
	Open    []stratPageOpen    `json:"open"`
	Trades  []stratPageTrade   `json:"trades"`
	Errors  []string           `json:"errors,omitempty"`
	At      string             `json:"at"`
}

var stratPageNames = []string{"stbt", "cloudmom"}

func stratPageData(ctx context.Context, kc func(context.Context) (marketData, error), name, liveDir, reportsDir string) (*stratPage, error) {
	now := time.Now().In(market.IST)
	p := &stratPage{Name: name, At: now.Format("2006-01-02 15:04:05")}
	quotes := map[string]float64{} // EXCH:SYMBOL → LTP
	var want []string
	var err error
	switch name {
	case "stbt":
		p.Title = "STBT"
		p.About = "NIFTY and SENSEX 1DTE ATM straddles sold the day before expiry, 1 lot, with per-leg stops; held to the expiry-day exit."
		want, err = stratSTBT(p, liveDir, reportsDir)
	case "cloudmom":
		p.Title = "Cloud Momentum"
		p.About = "CloudMomentum (aggressive) on GOLDM and SILVERM futures, 1h and 2h candles, 1 lot each, long and short with the chart's trailing stop."
		want, err = stratCloudMom(p, liveDir, reportsDir)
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
			p.Errors = append(p.Errors, "prices: "+err.Error())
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
	}
	p.Summary = stratSummaries(p, now.Format("2006-01-02"))
	sort.SliceStable(p.Trades, func(i, j int) bool {
		a, b := p.Trades[i], p.Trades[j]
		return a.Day+a.ExitAt > b.Day+b.ExitAt
	})
	return p, nil
}

func stratSummaries(p *stratPage, today string) []stratPageSummary {
	var out []stratPageSummary
	for _, r := range stratReports {
		s, any := stratPageSummary{Mode: r.mode}, false
		for _, o := range p.Open {
			if o.Mode == r.mode {
				any = true
				s.Open += o.PnL
			}
		}
		for _, t := range p.Trades {
			if t.Mode != r.mode {
				continue
			}
			any = true
			s.Realised += t.Net
			s.Trades++
			if t.Net > 0 {
				s.Won++
			}
			if t.Day == today {
				s.Today += t.Net
			}
		}
		if any {
			s.Net = s.Realised + s.Open
			out = append(out, s)
		}
	}
	return out
}

// stratReport reads a strategy's paper and live reports, telling each row's mode.
func stratReport(reportsDir, name string, row func(mode string, r map[string]string)) error {
	var errs []error
	for _, r := range stratReports {
		rows, err := readCSVMaps(filepath.Join(reportsDir, r.prefix+name+".csv"))
		errs = append(errs, err)
		for _, x := range rows {
			row(r.mode, x)
		}
	}
	return errors.Join(errs...)
}

// stratMode tells whether the paper account has traded sym.
func stratMode(b *live.PaperBook, sym string) string {
	if b != nil {
		for _, o := range b.Orders {
			if o.Symbol == sym && o.Filled > 0 {
				return stratPaper
			}
		}
	}
	return stratLive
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

// stratCostsFile is the charges schedule, relative to the app directory.
var stratCostsFile = "configs/costs.yaml"

func stratSTBT(p *stratPage, liveDir, reportsDir string) ([]string, error) {
	costs, cerr := cost.Load(stratCostsFile)
	err := stratReport(reportsDir, "stbt", func(mode string, r map[string]string) {
		if r["trades"] == "" {
			return // nothing was sold
		}
		p.Trades = append(p.Trades, stratPageTrade{Mode: mode, Day: r["expiry"], By: r["strategy"], Contract: "straddle sold " + r["entry_day"],
			Why: r["trades"], Gross: num(r["gross"]), Charges: num(r["charges"]), Priced: true, Net: num(r["net"])})
	})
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
					row := stratPageTrade{Mode: stratMode(st.Paper, l.Symbol), Day: t.ExitTime.In(market.IST).Format("2006-01-02"), By: r.Name, Contract: l.Symbol, Side: "short",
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
					p.Open = append(p.Open, stratPageOpen{Mode: stratMode(st.Paper, l.Symbol), By: r.Name, Contract: l.Symbol, Side: "short", Qty: st.Lot, Unit: "qty",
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

func stratCloudMom(p *stratPage, liveDir, reportsDir string) ([]string, error) {
	err := stratReport(reportsDir, "cloudmom", func(mode string, r map[string]string) {
		lots, _ := strconv.ParseInt(r["lots"], 10, 64)
		day, _, _ := strings.Cut(r["exit_time"], " ")
		p.Trades = append(p.Trades, stratPageTrade{Mode: mode, Day: day, By: r["strategy"], Contract: r["contract"], Side: r["side"], Qty: lots, Unit: "lots",
			Entry: num(r["entry"]), EntryAt: r["entry_time"], Exit: num(r["exit"]), ExitAt: r["exit_time"], Why: cmSheetReason(r["reason"]),
			Gross: num(r["gross"]), Charges: num(r["charges"]), Priced: true, Net: num(r["net"])})
	})
	var want []string
	var errs []error
	type cmBook struct {
		Name string
		cmFrame
	}
	var books []cmBook
	for _, c := range cmSheetTabs {
		for _, f := range cmFrames {
			books = append(books, cmBook{c.Name, f})
		}
	}
	for _, c := range books {
		base := filepath.Join(liveDir, "cloudmom-"+c.Name+c.Suffix)
		var st live.CMState
		ok, serr := readJSONFile(base+".json", &st)
		if serr != nil {
			errs = append(errs, serr)
			continue
		}
		strat := c.strategy(c.Name)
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
			var book live.PaperBook
			if _, berr := readJSONFile(base+"-paper.json", &book); berr != nil {
				errs = append(errs, berr)
			}
			mode := stratLive
			if book.Pos[sym] != 0 {
				mode = stratPaper
			}
			k := "MCX:" + sym
			want = append(want, k)
			p.Open = append(p.Open, stratPageOpen{Mode: mode, By: strat, Contract: sym, Side: sideWord(sign64(st.Qty)), Qty: abs64(st.Qty), Unit: "lots",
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
