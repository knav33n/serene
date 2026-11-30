package main

import (
	"context"
	"encoding/csv"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"serene/internal/auth"
	"serene/internal/market"
	"serene/internal/slack"
)

// The MACD drawdown report (user, 2026-11-30: "At 15:45 IST on every trading
// day, take the NIFTY ATM options tick data recorded that day, save it, and
// run a backtest on it. For each ATM contract (CE and PE), find the first MACD
// crossover after 10:00. Then report the maximum loss (max adverse excursion)
// we would have had if we had bought at that crossover with a 2% profit
// target. Send this to slack C0CGXMPGRL7").
//
// Rules (my reading): the day's NIFTY ATM CE and PE are the recorder's (09:15
// open rounded to 100, nearest expiry). Ticks become 1-minute bars by exchange
// time, close = the minute's last LTP; MACD 12/26/9 on those closes. The
// crossover is the first bar starting at or after 10:00 whose MACD line closes
// above its signal line after being at or below it on the bar before (a buy
// signal: we buy the option). Entry = that bar's close at its end. From the
// entry, each tick: the target is hit at LTP ≥ entry × 1.02; the max loss is
// the lowest LTP before that (or before 15:30 if the target never comes).
const (
	macdFast, macdSlow, macdSig = 12, 26, 9
	macdFrom                    = 10 * 60
	macdTarget                  = 0.02
	macdSessionEnd              = 15*60 + 30
)

type maeTick struct {
	t   time.Time
	ltp float64
}

type maeBar struct {
	t                  time.Time // minute start
	o, h, l, c         float64
	macd, signal, hist float64
}

// maeResult is one contract's day.
type maeResult struct {
	Symbol       string
	Right        market.Right
	Bars         []maeBar
	Ticks        int
	Cross        bool
	CrossBar     time.Time // start of the crossing bar
	Entry        float64
	EntryAt      time.Time
	Target       float64
	Hit          bool
	HitAt        time.Time
	Low          float64 // lowest LTP from entry to the target (or the close)
	LowAt        time.Time
	Last         float64 // last LTP of the session, when the target never came
	Lot          int64
	MACD, Signal float64 // at the crossing bar
}

func (r maeResult) maePts() float64 { return math.Max(0, r.Entry-r.Low) }
func (r maeResult) maePct() float64 { return r.maePts() / r.Entry * 100 }

func runMACDMAE(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("paper macdmae", flag.ContinueOnError)
	date := fs.String("date", "", "trading day YYYY-MM-DD (default today, IST)")
	useSlack := fs.Bool("slack", false, "post the report to --channel")
	channelS := fs.String("channel", "C0CGXMPGRL7", "Slack channel for the report")
	ticksDir := fs.String("ticks", "data/ticks", "the recorder's tick files")
	paperDir := fs.String("paper", "data/paper", "the recorder's day files (the day's contracts)")
	outDir := fs.String("out", "data/macdmae", "where the day's ATM ticks, 1m bars and results are saved")
	report := fs.String("report", "reports/macd_mae.csv", "one row per contract per day")
	if err := fs.Parse(args); err != nil {
		return err
	}
	d := market.DateOf(time.Now().In(market.IST))
	if *date != "" {
		var err error
		if d, err = market.ParseDate(*date); err != nil {
			return err
		}
	}
	if !market.NSETradingDay(d) {
		fmt.Println("macdmae:", d, "is not an NSE trading day")
		return nil
	}
	var client *slack.Client
	var channel string
	if *useSlack {
		if err := auth.LoadDotEnv(".env"); err != nil {
			return err
		}
		token := os.Getenv("SLACK_TOKEN")
		if token == "" {
			return errors.New("--slack needs SLACK_TOKEN in .env")
		}
		client = slack.New(token)
		var err error
		if channel, err = client.Resolve(ctx, *channelS); err != nil {
			return err
		}
	}
	text, rs, err := macdMAEDay(d, *ticksDir, *paperDir, *outDir)
	if err != nil {
		text = fmt.Sprintf("NIFTY ATM MACD %s: no report: %v", d, err)
	}
	fmt.Println(text)
	if err == nil {
		if werr := appendMAEReport(*report, d, rs); werr != nil {
			fmt.Fprintln(os.Stderr, "macdmae report:", werr)
		}
	}
	if client != nil {
		if perr := client.Post(ctx, channel, text); perr != nil {
			return perr
		}
	}
	return err
}

// macdMAEDay saves d's NIFTY ATM CE/PE ticks under outDir/<d>, runs the test
// and returns the Slack text.
func macdMAEDay(d market.Date, ticksDir, paperDir, outDir string) (string, []maeResult, error) {
	x := tickIndices[0] // NIFTY
	var st tickDayState
	ok, err := readJSONFile(tickDayPath(paperDir, x, d), &st)
	if err != nil {
		return "", nil, err
	}
	if !ok {
		return "", nil, fmt.Errorf("no recorded contracts for %s (%s)", d, tickDayPath(paperDir, x, d))
	}
	var rs []maeResult
	for _, right := range []market.Right{"CE", "PE"} {
		var leg *tickLeg
		for i, l := range st.Legs {
			if l.Right == right && (l.Strike == st.Strike || l.Strike == 0) {
				leg = &st.Legs[i]
			}
		}
		if leg == nil {
			return "", nil, fmt.Errorf("no ATM %s in the day file", right)
		}
		src := tickPath(ticksDir, d, string(x.Exchange)+":"+leg.Symbol)
		dst := filepath.Join(outDir, d.String(), filepath.Base(src))
		if err := copyFile(src, dst); err != nil {
			return "", nil, fmt.Errorf("save %s ticks: %w", leg.Symbol, err)
		}
		ticks, err := readMAETicks(dst, d)
		if err != nil {
			return "", nil, fmt.Errorf("%s: %w", leg.Symbol, err)
		}
		r := macdMAE(ticks)
		r.Symbol, r.Right, r.Lot = leg.Symbol, right, st.Lot
		if err := writeMAEBars(filepath.Join(outDir, d.String(), leg.Symbol+"_1m.csv"), r.Bars); err != nil {
			return "", nil, err
		}
		rs = append(rs, r)
	}
	return maeText(d, st, rs), rs, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// readMAETicks reads a recorder file's exchange time (receive time if blank)
// and LTP, keeping d's session ticks with a price.
func readMAETicks(path string, d market.Date) ([]maeTick, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	rd := csv.NewReader(f)
	rd.FieldsPerRecord = -1
	head, err := rd.Read()
	if err != nil {
		return nil, err
	}
	col := map[string]int{}
	for i, h := range head {
		col[h] = i
	}
	ie, ir, il := col["exch_time"], col["recv_time"], col["ltp"]
	var out []maeTick
	for {
		row, err := rd.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		s := row[ie]
		if s == "" {
			s = row[ir]
		}
		t, err := time.ParseInLocation(tickTimeFmt, s, market.IST)
		if err != nil {
			continue
		}
		p, err := strconv.ParseFloat(row[il], 64)
		if err != nil || p <= 0 || market.DateOf(t) != d {
			continue
		}
		if m := minuteOfDay(t); m < 9*60+15 || m >= macdSessionEnd {
			continue
		}
		if n := len(out); n > 0 && t.Before(out[n-1].t) {
			t = out[n-1].t // keep time order
		}
		out = append(out, maeTick{t, p})
	}
	if len(out) == 0 {
		return nil, errors.New("no ticks")
	}
	return out, nil
}

// macdMAE builds 1m bars, finds the first MACD buy cross from 10:00 and walks
// the ticks after it.
func macdMAE(ticks []maeTick) maeResult {
	r := maeResult{Ticks: len(ticks)}
	for _, tk := range ticks {
		m := tk.t.Truncate(time.Minute)
		if n := len(r.Bars); n > 0 && r.Bars[n-1].t.Equal(m) {
			b := &r.Bars[n-1]
			b.h, b.l, b.c = math.Max(b.h, tk.ltp), math.Min(b.l, tk.ltp), tk.ltp
			continue
		}
		r.Bars = append(r.Bars, maeBar{t: m, o: tk.ltp, h: tk.ltp, l: tk.ltp, c: tk.ltp})
	}
	closes := make([]float64, len(r.Bars))
	for i, b := range r.Bars {
		closes[i] = b.c
	}
	fast, slow := emaF(closes, macdFast), emaF(closes, macdSlow)
	line := make([]float64, len(closes))
	for i := range closes {
		line[i] = fast[i] - slow[i]
	}
	// The signal line starts once the MACD line has macdSig values.
	sig := make([]float64, len(closes))
	first := -1
	for i, v := range line {
		if !math.IsNaN(v) {
			first = i
			break
		}
	}
	for i := range sig {
		sig[i] = math.NaN()
	}
	if first >= 0 {
		s := emaF(line[first:], macdSig)
		copy(sig[first:], s)
	}
	for i := range r.Bars {
		r.Bars[i].macd, r.Bars[i].signal, r.Bars[i].hist = line[i], sig[i], line[i]-sig[i]
	}
	cross := -1
	for i := 1; i < len(r.Bars); i++ {
		if minuteOfDay(r.Bars[i].t) < macdFrom || math.IsNaN(sig[i-1]) {
			continue
		}
		if line[i] > sig[i] && line[i-1] <= sig[i-1] {
			cross = i
			break
		}
	}
	if cross < 0 {
		return r
	}
	b := r.Bars[cross]
	r.Cross, r.CrossBar, r.Entry, r.EntryAt = true, b.t, b.c, b.t.Add(time.Minute)
	r.MACD, r.Signal = line[cross], sig[cross]
	r.Target = r.Entry * (1 + macdTarget)
	r.Low, r.LowAt, r.Last = r.Entry, r.EntryAt, r.Entry
	for _, tk := range ticks {
		if tk.t.Before(r.EntryAt) {
			continue
		}
		if tk.ltp >= r.Target-1e-9 {
			r.Hit, r.HitAt = true, tk.t
			break
		}
		if tk.ltp < r.Low {
			r.Low, r.LowAt = tk.ltp, tk.t
		}
		r.Last = tk.ltp
	}
	return r
}

// emaF is the n-period EMA of v, seeded with the first n values' mean, NaN before.
func emaF(v []float64, n int) []float64 {
	out := make([]float64, len(v))
	alpha, sum := 2/float64(n+1), 0.0
	for i, x := range v {
		switch {
		case i < n-1:
			sum += x
			out[i] = math.NaN()
		case i == n-1:
			out[i] = (sum + x) / float64(n)
		default:
			out[i] = out[i-1] + alpha*(x-out[i-1])
		}
	}
	return out
}

func maeText(d market.Date, st tickDayState, rs []maeResult) string {
	hm := func(t time.Time) string { return t.In(market.IST).Format("15:04:05") }
	var b strings.Builder
	fmt.Fprintf(&b, "*NIFTY ATM MACD(12,26,9) 1m — %s* (strike %.0f, expiry %s, lot %d)\n", d, st.Strike, st.Expiry, st.Lot)
	b.WriteString("Buy at the first MACD cross above signal from 10:00 (bar close), target +2%. Max loss = lowest LTP from entry until the target.\n")
	for _, r := range rs {
		if !r.Cross {
			fmt.Fprintf(&b, "• %s: no MACD buy cross after 10:00 (%d ticks)\n", r.Symbol, r.Ticks)
			continue
		}
		fmt.Fprintf(&b, "• %s: cross %s bar → buy %.2f at %s, target %.2f\n", r.Symbol, r.CrossBar.In(market.IST).Format("15:04"), r.Entry, hm(r.EntryAt), r.Target)
		lot := float64(r.Lot)
		if r.Hit {
			fmt.Fprintf(&b, "    target hit %s (%s after entry); max loss before it −%.2f pts (−%.2f%%) at %s = −₹%.0f/lot\n",
				hm(r.HitAt), r.HitAt.Sub(r.EntryAt).Round(time.Second), r.maePts(), r.maePct(), hm(r.LowAt), r.maePts()*lot)
		} else {
			fmt.Fprintf(&b, "    target NOT hit by 15:30 (last %.2f, %+.2f%%); max loss −%.2f pts (−%.2f%%) at %s = −₹%.0f/lot\n",
				r.Last, (r.Last/r.Entry-1)*100, r.maePts(), r.maePct(), hm(r.LowAt), r.maePts()*lot)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func writeMAEBars(path string, bars []maeBar) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	w := csv.NewWriter(f)
	px := func(v float64) string {
		if math.IsNaN(v) {
			return ""
		}
		return strconv.FormatFloat(v, 'f', 4, 64)
	}
	w.Write([]string{"time", "open", "high", "low", "close", "macd", "signal", "hist"})
	for _, b := range bars {
		w.Write([]string{b.t.In(market.IST).Format("2006-01-02 15:04"), px(b.o), px(b.h), px(b.l), px(b.c), px(b.macd), px(b.signal), px(b.hist)})
	}
	w.Flush()
	if err := w.Error(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// appendMAEReport adds d's rows, replacing any earlier rows for d.
func appendMAEReport(path string, d market.Date, rs []maeResult) error {
	head := []string{"day", "symbol", "right", "cross_bar", "entry", "entry_at", "target", "hit", "hit_at", "low", "low_at", "mae_pts", "mae_pct", "mae_rs_lot", "last"}
	var rows [][]string
	if f, err := os.Open(path); err == nil {
		old, err := csv.NewReader(f).ReadAll()
		f.Close()
		if err != nil {
			return err
		}
		for i, row := range old {
			if i > 0 && len(row) > 0 && row[0] != d.String() {
				rows = append(rows, row)
			}
		}
	}
	ts := func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.In(market.IST).Format("15:04:05")
	}
	f2 := func(v float64) string { return strconv.FormatFloat(v, 'f', 2, 64) }
	for _, r := range rs {
		if !r.Cross {
			rows = append(rows, []string{d.String(), r.Symbol, string(r.Right), "", "", "", "", "", "", "", "", "", "", "", ""})
			continue
		}
		rows = append(rows, []string{d.String(), r.Symbol, string(r.Right), r.CrossBar.In(market.IST).Format("15:04"), f2(r.Entry), ts(r.EntryAt),
			f2(r.Target), strconv.FormatBool(r.Hit), ts(r.HitAt), f2(r.Low), ts(r.LowAt), f2(r.maePts()), f2(r.maePct()),
			f2(r.maePts() * float64(r.Lot)), f2(r.Last)})
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	w := csv.NewWriter(f)
	w.Write(head)
	w.WriteAll(rows)
	if err := w.Error(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
