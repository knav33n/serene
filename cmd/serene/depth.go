package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/csv"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"serene/internal/cost"
	"serene/internal/depth"
	"serene/internal/fyers"
	"serene/internal/market"
	"serene/internal/paper"
	"serene/internal/upstox"
)

// The order-book imbalance forward test (user, 2026-12-02: "forward test
// Order Book Imbalance (C0CPK28K5TJ) and Order Flow Imbalance (C0CNNN1BM2S)
// for the next 30 days. use fyers the depth is more there", then "also use
// upstox, so that we can compare the results"). A long-running service: on
// NSE trading days 09:14–15:31 it streams the NIFTY ATM CE and PE depth from
// Fyers' TBT socket (50 levels) and Upstox's feed (full_d30, 30 levels on
// Upstox Plus, else 5), records every frame to data/depth/<day>/, and paper
// trades OBI and OFI (internal/paper/imbalance.go) on each feed separately:
// four books. The combined setup's breakout (internal/paper/setup.go) joined
// on each feed on 2026-12-24. Each trade goes to the "Order Flow" Google Sheet as it opens and
// closes (depthsheet.go), a tab for each book, and nothing to Slack (user,
// 2026-12-18: "no more slack updates for it only google sheet updates"). At
// 15:20 the day's trades go to reports/paper_<strategy>.csv and a summary of
// each strategy to the journal. A restart replays the day's recorded
// frames first, so it picks up where it was.
const (
	depthStart   = 9*60 + 14
	depthEnd     = 15*60 + 31
	depthSummary = 15*60 + 20
)

var depthFeeds = []string{"fyers", "upstox"}

var depthTitles = map[string]string{paper.OBI: "Order Book Imbalance", paper.OFI: "Order Flow Imbalance", paper.Breakout: "Five-signal breakout"}

type depthOpts struct {
	dir, paperDir, costs, upMode, reports string
}

func runDepth(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("paper depth", flag.ContinueOnError)
	var o depthOpts
	fs.StringVar(&o.dir, "dir", "data/depth", "where each day's frames and contracts go")
	fs.StringVar(&o.paperDir, "paper", "data/paper", "the day files (contracts chosen at the 09:15 open, shared with paper ticks)")
	fs.StringVar(&o.costs, "costs", "configs/costs.yaml", "charges schedule")
	fs.StringVar(&o.upMode, "upstox-mode", upstox.ModeFullD30, "Upstox feed mode: full_d30 (30 levels, Upstox Plus) or full (5)")
	fs.StringVar(&o.reports, "reports", "reports", "where paper_obi.csv, paper_ofi.csv and paper_breakout.csv go")
	sheetID := fs.String("sheet", "", "Google Sheet to write every trade to; empty for none")
	sheetKey := fs.String("sheet-key", "secrets/google-sheets.json", "the service account's key file, when .env has no GOOGLE_SHEETS_KEY")
	until := fs.String("until", "2027-01-31", "last day of the forward test")
	replay := fs.String("replay", "", "re-run a recorded day (YYYY-MM-DD) and print its trades; read-only")
	compare := fs.String("compare", "", "re-run every recorded day and print what each version earned: filters (each entry filter alone and together) setup (the combined setup) or near (its breakout with one number moved at a time); read-only")
	probe := fs.Duration("probe", 0, "connect both feeds to the day's ATM CE/PE now, print what comes for this long, record nothing")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *probe > 0 {
		return probeDepth(ctx, *probe, o.paperDir, o.upMode)
	}
	costs, err := cost.Load(o.costs)
	if err != nil {
		return err
	}
	if *compare != "" {
		return compareDepth(o.dir, *compare, costs)
	}
	if *replay != "" {
		d, err := market.ParseDate(*replay)
		if err != nil {
			return err
		}
		run, err := replayDepthDay(o.dir, d)
		if err != nil {
			return err
		}
		for _, s := range paper.Strategies() {
			fmt.Println(depthSummaryText(run, s, costs, nil))
		}
		return nil
	}
	last, err := market.ParseDate(*until)
	if err != nil {
		return err
	}
	var sheet *depthSheet
	if *sheetID != "" {
		sheet = newDepthSheet(*sheetKey, *sheetID, o.dir)
		go sheet.run(ctx)
		sheet.update(o.reports, nil, costs)
	}
	for {
		now := time.Now().In(market.IST)
		d := market.DateOf(now)
		if last.Before(d) {
			fmt.Println("depth: the forward test ended on", last)
			<-ctx.Done()
			return ctx.Err()
		}
		if m := minuteOfDay(now); !market.NSETradingDay(d) || m < depthStart || m >= depthEnd {
			if err := sleepCtx(ctx, time.Minute); err != nil {
				return err
			}
			continue
		}
		err := depthDay(ctx, d, o, costs, sheet)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "depth:", err)
			if err := sleepCtx(ctx, 10*time.Second); err != nil {
				return err
			}
		}
	}
}

// depthRun is a day's paper books, one for each strategy and feed, and what fed them.
type depthRun struct {
	day    market.Date
	legs   []depthLeg
	names  []string                  // the strategies
	imbs   map[string]*paper.Imb     // strategy/feed
	flows  map[string]*depth.Flow    // Upstox key → its trades, read by both feeds' books
	setups map[string][]*paper.Setup // feed → the combined setups
	tbt    map[string]*fyers.TBTBook
	keyTo  map[string]string // Fyers feed key → ticker
	frames map[string]int
	levels map[string]int // most levels seen on a side, per feed
	first  map[string]time.Time
	lastAt map[string]time.Time

	mu   sync.Mutex
	gaps map[string][]string // when each feed reconnected
}

func (r *depthRun) gap(feed string, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gaps[feed] = append(r.gaps[feed], at.In(market.IST).Format("15:04:05"))
}

func (r *depthRun) gapText(feed string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.gaps[feed]) == 0 {
		return ""
	}
	return ", reconnected at " + strings.Join(r.gaps[feed], " ")
}

func newDepthRun(d market.Date, legs []depthLeg) *depthRun {
	r := newDepthRunOf(d, legs, []paper.ImbConfig{paper.DefaultImb(paper.OBI), paper.DefaultImb(paper.OFI)})
	r.addSetups([]paper.SetupConfig{paper.BreakoutSetup()})
	return r
}

func newDepthRunOf(d market.Date, legs []depthLeg, cfgs []paper.ImbConfig) *depthRun {
	r := &depthRun{day: d, legs: legs, imbs: map[string]*paper.Imb{}, flows: map[string]*depth.Flow{}, tbt: map[string]*fyers.TBTBook{},
		keyTo: map[string]string{}, frames: map[string]int{}, levels: map[string]int{},
		first: map[string]time.Time{}, lastAt: map[string]time.Time{}, gaps: map[string][]string{}}
	for _, l := range legs {
		r.flows[l.UpstoxKey] = &depth.Flow{}
	}
	for _, c := range cfgs {
		r.names = append(r.names, c.Strategy)
		for _, f := range depthFeeds {
			imb := paper.NewImb(c, f)
			for _, l := range legs {
				key := l.Fyers
				if f == "upstox" {
					key = l.UpstoxKey
				}
				imb.AddLeg(key, depthLegName(l), l.Right, l.Lot)
				imb.SetFlow(key, r.flows[l.UpstoxKey])
			}
			r.imbs[c.Strategy+"/"+f] = imb
		}
	}
	return r
}

func depthLegName(l depthLeg) string {
	return fmt.Sprintf("NIFTY %v %s %s", l.Strike, l.Right, l.Expiry)
}

// apply feeds one frame to the feed's two books.
func (r *depthRun) apply(f depthFrame) {
	r.frames[f.Feed]++
	if r.first[f.Feed].IsZero() {
		r.first[f.Feed] = f.Recv
	}
	r.lastAt[f.Feed] = f.Recv
	var books []depth.Book
	switch f.Feed {
	case "fyers":
		m, err := fyers.ParseTBT(f.Data)
		if err != nil || m.Error {
			return
		}
		for _, fd := range m.Feeds {
			if fd.Ticker != "" {
				r.keyTo[fd.Key] = fd.Ticker
			}
			name := r.keyTo[fd.Key]
			if name == "" {
				continue
			}
			bk := r.tbt[name]
			if bk == nil {
				bk = &fyers.TBTBook{}
				r.tbt[name] = bk
			}
			if !bk.Apply(fd) {
				continue
			}
			b := bk.Book()
			b.Feed, b.Symbol, b.Recv = "fyers", name, f.Recv
			b.Exch = fyers.FeedTime(fd.FeedTime)
			books = append(books, b)
		}
	case "upstox":
		m, err := upstox.ParseFeed(f.Data)
		if err != nil {
			return
		}
		for _, fd := range m.Feeds {
			if !fd.HasMarket || len(fd.Levels) == 0 {
				continue
			}
			b := fd.Book()
			b.Recv = f.Recv
			if fl := r.flows[fd.Key]; fl != nil {
				fl.Update(b, int64(math.Round(fd.LTP*100)), fd.VTT, fd.ATP*100, f.Recv)
			}
			books = append(books, b)
		}
	}
	for _, b := range books {
		r.levels[f.Feed] = max(r.levels[f.Feed], len(b.Bids), len(b.Asks))
		for _, s := range r.names {
			r.imbs[s+"/"+f.Feed].Update(b.Symbol, b, f.Recv)
		}
		for _, s := range r.setups[f.Feed] {
			s.Update(b.Symbol, b, f.Recv)
		}
	}
}

// tick runs the time exits of every book.
func (r *depthRun) tick(t time.Time) {
	for _, imb := range r.imbs {
		imb.Tick(t)
	}
}

// Frame files: each frame is its receive time (unix ns, int64), length
// (uint32) and bytes, big-endian.
func depthFramePath(dir string, d market.Date, feed string) string {
	return filepath.Join(dir, d.String(), feed+".bin")
}

func writeDepthFrame(w io.Writer, f depthFrame) error {
	var h [12]byte
	binary.BigEndian.PutUint64(h[:8], uint64(f.Recv.UnixNano()))
	binary.BigEndian.PutUint32(h[8:], uint32(len(f.Data)))
	if _, err := w.Write(h[:]); err != nil {
		return err
	}
	_, err := w.Write(f.Data)
	return err
}

// readDepthFrames reads a frame file; a frame cut short at the end (a crash
// mid-write) is dropped.
func readDepthFrames(path, feed string) ([]depthFrame, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	br := bufio.NewReaderSize(f, 1<<20)
	var out []depthFrame
	for {
		var h [12]byte
		if _, err := io.ReadFull(br, h[:]); err != nil {
			return out, nil
		}
		b := make([]byte, binary.BigEndian.Uint32(h[8:]))
		if _, err := io.ReadFull(br, b); err != nil {
			return out, nil
		}
		out = append(out, depthFrame{Feed: feed, Recv: time.Unix(0, int64(binary.BigEndian.Uint64(h[:8]))), Data: b})
	}
}

func depthLegsPath(dir string, d market.Date) string {
	return filepath.Join(dir, d.String(), "legs.json")
}

// replayDepthDay runs a recorded day through fresh books: both feeds' frames
// in receive order, with a time-exit tick each second between them.
func replayDepthDay(dir string, d market.Date) (*depthRun, error) {
	var legs []depthLeg
	ok, err := readJSONFile(depthLegsPath(dir, d), &legs)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("no recorded contracts for %s in %s", d, dir)
	}
	r := newDepthRun(d, legs)
	frames, err := recordedFrames(dir, d)
	if err != nil {
		return nil, err
	}
	replayFrames(r, frames)
	r.tick(d.At(15, 31))
	return r, nil
}

func recordedFrames(dir string, d market.Date) ([]depthFrame, error) {
	var all []depthFrame
	for _, f := range depthFeeds {
		fr, err := readDepthFrames(depthFramePath(dir, d, f), f)
		if err != nil {
			return nil, err
		}
		all = append(all, fr...)
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].Recv.Before(all[j].Recv) })
	return all, nil
}

// replayFrames applies frames in order, ticking each whole second between
// them as the live loop does.
func replayFrames(r *depthRun, frames []depthFrame) {
	var next time.Time
	for _, f := range frames {
		if next.IsZero() {
			next = f.Recv.Truncate(time.Second).Add(time.Second)
		}
		for !next.After(f.Recv) {
			r.tick(next)
			next = next.Add(time.Second)
		}
		r.apply(f)
	}
}

// depthDay runs one session: contracts, frames, books, the 15:20 summary.
func depthDay(ctx context.Context, d market.Date, o depthOpts, costs *cost.Schedule, sheet *depthSheet) error {
	var legs []depthLeg
	ok, err := readJSONFile(depthLegsPath(o.dir, d), &legs)
	if err != nil {
		return err
	}
	for !ok {
		legs, err = depthLegs(ctx, d, o.paperDir)
		if err != nil {
			return err
		}
		if legs != nil {
			if err := writeJSONFile(depthLegsPath(o.dir, d), legs); err != nil {
				return err
			}
			break
		}
		if err := sleepCtx(ctx, 20*time.Second); err != nil {
			return err
		}
	}
	r := newDepthRun(d, legs)
	frames, err := recordedFrames(o.dir, d)
	if err != nil {
		return err
	}
	replayFrames(r, frames)
	if len(frames) > 0 {
		fmt.Printf("depth: replayed %d recorded frames of %s\n", len(frames), d)
	}

	end := d.At(depthEnd/60, depthEnd%60)
	ctx, cancel := context.WithDeadline(ctx, end)
	defer cancel()
	files := map[string]*bufio.Writer{}
	for _, f := range depthFeeds {
		path := depthFramePath(o.dir, d, f)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		fh, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		defer fh.Close()
		w := bufio.NewWriterSize(fh, 1<<20)
		defer w.Flush()
		files[f] = w
	}
	in := make(chan depthFrame, 4096)
	var fs, us []string
	for _, l := range legs {
		fs, us = append(fs, l.Fyers), append(us, l.UpstoxKey)
	}
	go keepStreaming(ctx, r, "fyers", func(ctx context.Context) error { return streamFyers(ctx, fs, in) })
	go keepStreaming(ctx, r, "upstox", func(ctx context.Context) error { return streamUpstox(ctx, us, o.upMode, in) })

	sheet.update(o.reports, r, costs)
	written := r.tradeCount()
	sec := time.NewTicker(time.Second)
	defer sec.Stop()
	flush := time.NewTicker(5 * time.Second)
	defer flush.Stop()
	for {
		select {
		case <-ctx.Done():
			r.tick(time.Now())
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return depthClose(r, o, costs)
			}
			return ctx.Err()
		case f := <-in:
			if err := writeDepthFrame(files[f.Feed], f); err != nil {
				return err
			}
			r.apply(f)
		case now := <-sec.C:
			r.tick(now)
			if n := r.tradeCount(); n != written {
				sheet.update(o.reports, r, costs)
				written = n
			}
			if minuteOfDay(now) >= depthSummary {
				if err := depthClose(r, o, costs); err != nil {
					fmt.Fprintln(os.Stderr, "depth: summary:", err)
				}
			}
		case <-flush.C:
			for _, w := range files {
				if err := w.Flush(); err != nil {
					return err
				}
			}
		}
	}
}

// keepStreaming reconnects a feed until ctx ends, noting the gaps.
func keepStreaming(ctx context.Context, r *depthRun, feed string, stream func(context.Context) error) {
	for ctx.Err() == nil {
		err := stream(ctx)
		if ctx.Err() != nil {
			return
		}
		fmt.Fprintf(os.Stderr, "depth: %s: %v\n", feed, err)
		r.gap(feed, time.Now())
		if sleepCtx(ctx, 10*time.Second) != nil {
			return
		}
	}
}

// depthClose writes the day's trades and prints the summaries, once a day
// (a marker file per strategy).
func depthClose(r *depthRun, o depthOpts, costs *cost.Schedule) error {
	for _, s := range paper.Strategies() {
		marker := filepath.Join(o.dir, r.day.String(), s+".done")
		if fileExists(marker) {
			continue
		}
		path := filepath.Join(o.reports, "paper_"+s+".csv")
		var trades []depthTradeRow
		for _, f := range depthFeeds {
			for _, t := range r.imbs[s+"/"+f].Trades {
				row, err := depthRow(t, r.legs, costs)
				if err != nil {
					return err
				}
				trades = append(trades, row)
			}
		}
		if err := appendDepthRows(path, trades); err != nil {
			return err
		}
		hist, err := readDepthRows(path)
		if err != nil {
			return err
		}
		text := depthSummaryText(r, s, costs, hist)
		fmt.Println(text)
		if err := os.WriteFile(marker, []byte(time.Now().Format(time.RFC3339)+"\n"), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// depthTradeRow is a closed trade with its charges.
type depthTradeRow struct {
	paper.ImbTrade
	Charges market.Paise
}

func (t depthTradeRow) Net() market.Paise { return t.Gross() - t.Charges }

var depthCSVHeader = []string{"day", "strategy", "feed", "leg", "entry", "exit", "buy", "sell", "lot", "signal", "spread", "why", "gross", "charges", "net"}

func depthRow(t paper.ImbTrade, legs []depthLeg, costs *cost.Schedule) (depthTradeRow, error) {
	row := depthTradeRow{ImbTrade: t}
	for _, l := range legs {
		if depthLegName(l) != t.Leg {
			continue
		}
		inst := market.Option(market.NFO, "NIFTY", l.Expiry, market.Rupees(l.Strike), l.Right, l.Lot)
		for _, x := range []struct {
			side  market.Side
			price market.Paise
			at    time.Time
		}{{market.Buy, t.Buy, t.Entry}, {market.Sell, t.Sell, t.Exit}} {
			c, err := costs.Charges(market.Fill{Instrument: inst, Side: x.side, Qty: t.Lot, Price: x.price, Time: x.at, Kind: market.Traded})
			if err != nil {
				return row, err
			}
			row.Charges += c
		}
	}
	return row, nil
}

func appendDepthRows(path string, rows []depthTradeRow) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	fresh := !fileExists(path)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	w := csv.NewWriter(f)
	if fresh {
		_ = w.Write(depthCSVHeader)
	}
	tf := "2006-01-02 15:04:05"
	for _, t := range rows {
		_ = w.Write([]string{market.DateOf(t.Entry.In(market.IST)).String(), t.Strategy, t.Feed, t.Leg,
			t.Entry.In(market.IST).Format(tf), t.Exit.In(market.IST).Format(tf),
			rs(t.Buy), rs(t.Sell), strconv.FormatInt(t.Lot, 10), strconv.FormatFloat(t.Signal, 'f', 3, 64), rs(t.Spread), t.Why,
			rs(t.Gross()), rs(t.Charges), rs(t.Net())})
	}
	w.Flush()
	return w.Error()
}

func rs(p market.Paise) string { return strconv.FormatFloat(p.Rupees(), 'f', 2, 64) }

// depthHist is a past trade row: enough for the running metrics.
type depthHist struct {
	day        market.Date
	feed       string
	net, value float64 // rupees; value is the buy's cash
}

func readDepthRows(path string) ([]depthHist, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	recs, err := csv.NewReader(f).ReadAll()
	if err != nil {
		return nil, err
	}
	var out []depthHist
	for _, r := range recs {
		if len(r) != len(depthCSVHeader) || r[0] == "day" {
			continue
		}
		d, err := market.ParseDate(r[0])
		if err != nil {
			return nil, err
		}
		net, _ := strconv.ParseFloat(r[14], 64)
		buy, _ := strconv.ParseFloat(r[6], 64)
		lot, _ := strconv.ParseFloat(r[8], 64)
		out = append(out, depthHist{day: d, feed: r[2], net: net, value: buy * lot})
	}
	return out, nil
}

// depthSummaryText is a strategy's day on both feeds, then the forward
// test so far (hist: every row of its report, today's included).
func depthSummaryText(r *depthRun, s string, costs *cost.Schedule, hist []depthHist) string {
	var b strings.Builder
	var strikes []string
	for _, l := range r.legs {
		strikes = append(strikes, fmt.Sprintf("%v %s", l.Strike, l.Right))
	}
	exp := ""
	if len(r.legs) > 0 {
		exp = r.legs[0].Expiry.String()
	}
	fmt.Fprintf(&b, "*%s* — %s · NIFTY %s exp %s · paper, 1 lot\n", depthTitles[s], r.day, strings.Join(strikes, " / "), exp)
	type entry struct {
		feed string
		t    depthTradeRow
	}
	var both []entry
	for _, f := range depthFeeds {
		imb := r.imbs[s+"/"+f]
		var rows []depthTradeRow
		for _, t := range imb.Trades {
			row, err := depthRow(t, r.legs, costs)
			if err != nil {
				fmt.Fprintf(&b, "charges: %v\n", err)
			}
			rows = append(rows, row)
			both = append(both, entry{f, row})
		}
		var net market.Paise
		wins := 0
		for _, t := range rows {
			net += t.Net()
			if t.Net() > 0 {
				wins++
			}
		}
		fmt.Fprintf(&b, "\n*%s* (%d levels, %d frames%s): %d trades, net %s",
			strings.ToUpper(f[:1])+f[1:], r.levels[f], r.frames[f], r.gapText(f), len(rows), inr(net.Rupees()))
		if len(rows) > 0 {
			fmt.Fprintf(&b, " · win %d%% · expectancy %s", 100*wins/len(rows), inr(net.Rupees()/float64(len(rows))))
		}
		b.WriteString("\n")
		for _, t := range rows {
			fmt.Fprintf(&b, "  %s–%s %s %.2f→%.2f %s %s (signal %.2f)\n", t.Entry.In(market.IST).Format("15:04:05"),
				t.Exit.In(market.IST).Format("15:04:05"), t.Right, t.Buy.Rupees(), t.Sell.Rupees(), t.Why, inr(t.Net().Rupees()), t.Signal)
		}
		if n := len(imb.Open()); n > 0 {
			fmt.Fprintf(&b, "  %d still open\n", n)
		}
	}
	// Signals on both feeds: same contract within 60 s.
	matched, lagSum, gapSum := 0, 0.0, 0.0
	used := map[int]bool{}
	for _, x := range both {
		if x.feed != "fyers" {
			continue
		}
		for j, y := range both {
			if y.feed != "upstox" || used[j] || y.t.Leg != x.t.Leg || math.Abs(y.t.Entry.Sub(x.t.Entry).Seconds()) > 60 {
				continue
			}
			used[j] = true
			matched++
			lagSum += y.t.Entry.Sub(x.t.Entry).Seconds()
			gapSum += y.t.Buy.Rupees() - x.t.Buy.Rupees()
			break
		}
	}
	if matched > 0 {
		fmt.Fprintf(&b, "\nBoth feeds entered %d time(s) on the same contract within 60 s: Upstox %.1f s after Fyers on average, buying ₹%.2f higher\n",
			matched, lagSum/float64(matched), gapSum/float64(matched))
	}
	if len(hist) > 0 {
		fmt.Fprintf(&b, "\n*So far* (from %s):\n", hist[0].day)
		for _, f := range depthFeeds {
			fmt.Fprintf(&b, "  %s\n", depthStatsText(f, hist))
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// depthStatsText is a feed's running metrics: net, MDD (₹ and % of the
// largest one-lot buy, the cash the test needs), expectancy and win%, days.
func depthStatsText(feed string, hist []depthHist) string {
	var net, peak, mdd, capital, winSum, lossSum float64
	n, wins := 0, 0
	days := map[market.Date]bool{}
	for _, h := range hist {
		if h.feed != feed {
			continue
		}
		n++
		days[h.day] = true
		net += h.net
		peak = max(peak, net)
		mdd = max(mdd, peak-net)
		capital = max(capital, h.value)
		if h.net > 0 {
			wins++
			winSum += h.net
		} else {
			lossSum -= h.net
		}
	}
	name := strings.ToUpper(feed[:1]) + feed[1:]
	if n == 0 {
		return name + ": no trades"
	}
	out := fmt.Sprintf("%s: %d trades over %d days, net %s · MDD %s", name, n, len(days), inr(net), plainINR(mdd))
	if capital > 0 {
		out += fmt.Sprintf(" (%.1f%% of %s)", 100*mdd/capital, plainINR(capital))
	}
	out += fmt.Sprintf(" · expectancy %s · win %d%%", inr(net/float64(n)), 100*wins/n)
	if wins > 0 && n > wins {
		out += fmt.Sprintf(" · avg win %s / avg loss %s", inr(winSum/float64(wins)), inr(lossSum/float64(n-wins)))
	}
	return out
}

func plainINR(v float64) string { return "₹" + strconv.FormatFloat(math.Round(v), 'f', 0, 64) }

func inr(v float64) string {
	sign := "+"
	if v < 0 {
		sign = "−"
	}
	return sign + "₹" + strconv.FormatFloat(math.Abs(math.Round(v)), 'f', 0, 64)
}
