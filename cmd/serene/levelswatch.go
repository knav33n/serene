package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"serene/internal/kite"
	"serene/internal/levels"
	"serene/internal/market"
	"serene/internal/slack"
)

// The watcher runs on trading days from 09:10, loading history and building
// zones before the open, until 15:35.
const (
	levelsStart = 9*60 + 10
	levelsEnd   = 15*60 + 35
)

// candleBuilder builds one timeframe's live candle from prices.
type candleBuilder struct {
	sess  levels.Session
	tf    levels.TF
	start time.Time
	end   time.Time
	bar   levels.Bar
	open  bool
}

// add takes a price and the volume traded since the last one; it returns the
// previous candle when t starts a new one.
func (cb *candleBuilder) add(t time.Time, p, vol float64) (done levels.Bar, ok bool) {
	if cb.open && !t.Before(cb.end) {
		done, ok = cb.bar, true
		cb.open = false
	}
	if !cb.open {
		cb.start, cb.end = cb.sess.Bucket(t, cb.tf.Duration())
		cb.bar = levels.Bar{Time: cb.start, Open: p, High: p, Low: p, Close: p, Volume: vol}
		cb.open = true
		return done, ok
	}
	cb.bar.High, cb.bar.Low, cb.bar.Close = max(cb.bar.High, p), min(cb.bar.Low, p), p
	cb.bar.Volume += vol
	return done, ok
}

// expire closes the candle once its end has passed by a little, for symbols
// that stop trading.
func (cb *candleBuilder) expire(now time.Time) (levels.Bar, bool) {
	if cb.open && !now.Before(cb.end.Add(2*time.Second)) {
		cb.open = false
		return cb.bar, true
	}
	return levels.Bar{}, false
}

type liveSym struct {
	*levelSym
	builders []*candleBuilder // confirm TF, 15m, 1h
	liveM15  []levels.Bar
	liveH1   []levels.Bar
	newH1    bool
	lastVol  int64
	ltp      float64
	ctx      symContext
}

type levelsWatcher struct {
	sess     levels.Session
	prefix   string            // file names: "" for NSE, "us-"
	tag      string            // before every Slack line: "" for NSE, ":us: "
	index    string            // the market index context is judged by: NIFTY, SPY
	indexSym *liveSym          // nil when it isn't watched
	sectors  map[string]string // by symbol
	cfg      levels.Config
	dir      string
	day      market.Date
	syms     []*liveSym
	byToken  map[int64]*liveSym
	byName   map[string]*liveSym
	tracker  *levels.Tracker
	quiet    bool // events go to the CSVs only, not to stdout too
	pending  []string
	alertCSV [][]string
	dirty    bool
	replay   bool
}

func runLevelsWatch(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("levels watch", flag.ContinueOnError)
	cfgPath := fs.String("config", "configs/levels.yaml", "weights and thresholds")
	dir := fs.String("dir", "data/levels", "zones, alerts and state")
	dataDir := fs.String("data", "data/equities", "equities data directory (bhavcopy store)")
	symbols := fs.String("symbols", "", "only these, comma-separated")
	useSlack := fs.Bool("slack", false, "post failures to SLACK_ALERT_CHANNEL; events go to the CSVs only, and are printed without this")
	replay := fs.String("replay", "", "replay a past DATE from Kite's minute candles instead of watching live; state is not saved")
	if err := fs.Parse(args); err != nil {
		return err
	}
	c, err := loadLevelsConfig(*cfgPath)
	if err != nil {
		return err
	}
	var client *slack.Client
	var channel string
	if *useSlack {
		if client, channel, err = openSlackChannel(ctx, "SLACK_LEVELS_CHANNEL"); err != nil {
			return err
		}
	}
	if *replay != "" {
		d, err := market.ParseDate(*replay)
		if err != nil {
			return err
		}
		return replayLevels(ctx, c, *dir, *dataDir, *symbols, d)
	}
	alerted := ""
	for {
		now := time.Now().In(market.IST)
		d := market.DateOf(now)
		if m := minuteOfDay(now); !market.NSETradingDay(d) || m < levelsStart || m >= levelsEnd {
			if err := sleepCtx(ctx, time.Minute); err != nil {
				return err
			}
			continue
		}
		err := watchLevelsDay(ctx, c, *dir, *dataDir, *symbols, d, client != nil)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "levels watch:", err)
			if client != nil && alerted != d.String() {
				alerted = d.String()
				postAlert(ctx, client, channel, fmt.Sprintf(":x: *serene levels watch:* %v\nIt retries every minute; this is said once a day.", err))
			}
			if err := sleepCtx(ctx, time.Minute); err != nil {
				return err
			}
		}
	}
}

// startWatcher loads history, builds the zones and seeds the alert state.
func startWatcher(ctx context.Context, kc marketData, c levels.Config, dir, dataDir, symbols string, d market.Date,
	now time.Time, quiet, replay bool) (*levelsWatcher, error) {
	syms, err := levelsUniverse(ctx, kc, symbolSet(symbols))
	if err != nil {
		return nil, err
	}
	if err := loadLevelHistory(ctx, kc, dataDir, syms, d, now); err != nil {
		return nil, err
	}
	var prev zonesFile
	if !replay {
		for _, name := range []string{"zones-live-" + d.String() + ".json", "zones-" + d.String() + ".json"} {
			if ok, err := readJSONFile(filepath.Join(dir, name), &prev); err == nil && ok {
				break
			}
		}
	}
	zf, _ := buildAll(syms, prev, c, now)
	sectors, err := loadSectors(ctx, dataDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, "levels: alerts go without sectors:", err)
	}
	w := &levelsWatcher{sess: levels.NSE, index: "NIFTY", sectors: sectors, cfg: c, dir: dir, day: d, byToken: map[int64]*liveSym{}, quiet: quiet, replay: replay}
	return w, w.start(syms, zf, now)
}

// start loads the day's saved alert state and seeds the symbols with zones.
func (w *levelsWatcher) start(syms []*levelSym, zf zonesFile, now time.Time) error {
	d, c := w.day, w.cfg
	w.tracker = levels.NewTracker(d.String())
	if !w.replay {
		var tr levels.Tracker
		if ok, err := readJSONFile(filepath.Join(w.dir, w.prefix+"state.json"), &tr); err == nil && ok && tr.Day == d.String() && tr.States != nil {
			w.tracker = &tr
		}
	}
	w.byName = map[string]*liveSym{}
	for _, s := range syms {
		if _, ok := zf[s.Name]; !ok {
			continue
		}
		ls := &liveSym{levelSym: s, ltp: s.In.Last, builders: []*candleBuilder{{sess: w.sess, tf: c.ConfirmTF}, {sess: w.sess, tf: levels.TF15m}, {sess: w.sess, tf: levels.TF1h}}}
		w.syms = append(w.syms, ls)
		w.byToken[s.Token], w.byName[s.Name] = ls, ls
		w.tracker.Seed(s.Name, s.Zones, s.ATR, s.In.Last, c)
	}
	if len(w.syms) == 0 {
		return errors.New("no symbol has zones")
	}
	w.startContext()
	if !w.replay {
		if err := w.saveZones(now, zf); err != nil {
			return err
		}
	}
	fmt.Printf("levels: watching %d %ssymbols for %s\n", len(w.syms), strings.ToUpper(strings.TrimSuffix(w.prefix, "-")+" "), d)
	return nil
}

func (w *levelsWatcher) saveZones(now time.Time, zf zonesFile) error {
	if zf == nil {
		zf = zonesFile{}
		for _, s := range w.syms {
			zf[s.Name] = zonesEntry{ATR: s.ATR, Last: s.ltp, Zones: s.Zones}
		}
	}
	if err := writeJSONFile(filepath.Join(w.dir, w.prefix+"zones-live-"+w.day.String()+".json"), zf); err != nil {
		return err
	}
	return writeZonesCSV(filepath.Join(w.dir, w.prefix+w.day.String()+"-zones-live.csv"), w.day, zf, now)
}

func watchLevelsDay(ctx context.Context, c levels.Config, dir, dataDir, symbols string, d market.Date, quiet bool) error {
	kc, err := dataClient(ctx)
	if err != nil {
		return err
	}
	w, err := startWatcher(ctx, kc, c, dir, dataDir, symbols, d, time.Now().In(market.IST), quiet, false)
	if err != nil {
		return err
	}
	tokens := make([]int64, 0, len(w.syms))
	for _, s := range w.syms {
		tokens = append(tokens, s.Token)
	}
	end := d.At(levelsEnd/60, levelsEnd%60)
	flushT := time.NewTicker(3 * time.Second)
	defer flushT.Stop()
	defer w.flush(time.Now().In(market.IST))
	for {
		if !time.Now().Before(end) {
			return nil
		}
		t, err := kc.Ticker(ctx)
		if err == nil {
			err = t.Subscribe(ctx, tokens)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "levels watch: ticker:", err)
			if t != nil {
				t.Close()
			}
			if err := sleepCtx(ctx, 5*time.Second); err != nil {
				return err
			}
			continue
		}
		rctx, cancel := context.WithCancel(ctx)
		ticks := make(chan []kite.Tick, 64)
		errc := make(chan error, 1)
		go func() {
			for {
				ts, err := t.Read(rctx)
				if err != nil {
					errc <- err
					return
				}
				select {
				case ticks <- ts:
				case <-rctx.Done():
					return
				}
			}
		}()
	loop:
		for {
			select {
			case ts := <-ticks:
				now := time.Now().In(market.IST)
				for _, tk := range ts {
					w.onTick(tk.Token, tk.LTP, tk.Volume, now)
				}
			case now := <-flushT.C:
				w.flush(now.In(market.IST))
				if !now.Before(end) {
					cancel()
					t.Close()
					return nil
				}
			case err := <-errc:
				fmt.Fprintln(os.Stderr, "levels watch: ticker:", err)
				break loop
			case <-ctx.Done():
				cancel()
				t.Close()
				return ctx.Err()
			}
		}
		cancel()
		t.Close()
		if err := sleepCtx(ctx, 3*time.Second); err != nil {
			return err
		}
	}
}

// onTick takes a price and the day's cumulative volume.
func (w *levelsWatcher) onTick(token int64, ltp float64, cumVol int64, now time.Time) {
	ls := w.byToken[token]
	if ls == nil || ltp <= 0 {
		return
	}
	d := w.sess.Date(now)
	if now.Before(w.sess.OpenAt(d)) || !now.Before(w.sess.CloseAt(d)) {
		return
	}
	vol := 0.0
	if cumVol > 0 {
		if ls.lastVol > 0 && cumVol > ls.lastVol {
			vol = float64(cumVol - ls.lastVol)
		}
		ls.lastVol = cumVol
	}
	for _, cb := range ls.builders {
		if bar, ok := cb.add(now, ltp, vol); ok {
			w.complete(ls, cb.tf, bar, now)
		}
	}
	if ltp != ls.ltp {
		ls.ltp = ltp
		w.emit(w.tracker.OnPrice(ls.Name, ls.Zones, ls.ATR, ltp, now, w.cfg))
	}
}

func (w *levelsWatcher) complete(ls *liveSym, tf levels.TF, bar levels.Bar, now time.Time) {
	if tf == w.cfg.ConfirmTF {
		w.emit(w.tracker.OnClose(ls.Name, ls.Zones, ls.ATR, bar.Close, now, w.cfg))
	}
	switch tf {
	case levels.TF15m:
		ls.liveM15 = append(ls.liveM15, bar)
	case levels.TF1h:
		ls.liveH1 = append(ls.liveH1, bar)
		ls.newH1 = true
	}
}

var eventText = map[levels.Event]string{
	levels.Approaching: ":eyes: %s approaching %s",
	levels.VeryNear:    ":dart: %s very near %s",
	levels.Entered:     ":inbox_tray: %s entered %s",
	levels.Rejection:   ":leftwards_arrow_with_hook: %s rejected at %s",
	levels.Breakout:    ":rocket: %s broke out above %s",
	levels.Breakdown:   ":chart_with_downwards_trend: %s broke down below %s",
}

func (w *levelsWatcher) emit(as []levels.Alert) {
	for _, a := range as {
		posted := a.Zone.Score >= w.cfg.AlertMinScore && w.cfg.Posts(a.Event)
		row := []string{a.Time.Format("2006-01-02 15:04:05"), a.Symbol, string(a.Event), a.Zone.ID,
			f2(a.Zone.Low), f2(a.Zone.High), string(a.Role), strconv.FormatFloat(a.Zone.Score, 'f', 1, 64), f2(a.Price),
			f3(a.DistATR), strconv.FormatBool(posted)}
		w.alertCSV = append(w.alertCSV, append(row, w.contextFields(w.byName[a.Symbol], a.Zone, a.Time)...))
		w.dirty = true
		if !posted {
			continue
		}
		role := string(a.Role)
		if a.Role == levels.Inside {
			role = "zone"
		}
		head := fmt.Sprintf(eventText[a.Event], "*"+a.Symbol+"*", role+" "+zoneRange(a.Zone))
		price := "LTP " + px(a.Price)
		switch a.Event {
		case levels.Breakout, levels.Breakdown:
			price = string(w.cfg.ConfirmTF) + " close " + px(a.Price)
		case levels.Approaching, levels.VeryNear, levels.Rejection:
			price += fmt.Sprintf(" (%.2f ATR away)", a.DistATR)
		}
		if w.replay {
			price = a.Time.Format("15:04") + " " + price
		}
		w.pending = append(w.pending, fmt.Sprintf("%s%s · %s · score %.0f · %s", w.tag, head, price, a.Zone.Score, zoneMethods(a.Zone, 4)))
	}
}

// flush closes expired candles, rebuilds zones after a completed hour, prints
// what's pending and saves the state.
func (w *levelsWatcher) flush(now time.Time) {
	for _, ls := range w.syms {
		for _, cb := range ls.builders {
			if bar, ok := cb.expire(now); ok {
				w.complete(ls, cb.tf, bar, now)
			}
		}
	}
	w.rebuild(now)
	if len(w.alertCSV) > 0 {
		name := w.prefix + w.day.String() + "-alerts.csv"
		if w.replay {
			name = "replay-" + name
		}
		path, header := filepath.Join(w.dir, name), alertsHeader(w.index)
		err := widenCSV(path, header)
		if err == nil {
			err = appendCSV(path, header, w.alertCSV)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "levels:", err)
		}
		w.alertCSV = nil
	}
	if len(w.pending) > 0 {
		if !w.quiet {
			fmt.Print(joinLines(w.pending))
		}
		w.pending = nil
	}
	if w.dirty && !w.replay {
		if err := writeJSONFile(filepath.Join(w.dir, w.prefix+"state.json"), w.tracker); err != nil {
			fmt.Fprintln(os.Stderr, "levels:", err)
		}
	}
	w.dirty = false
}

func joinLines(ls []string) string {
	out := ""
	for _, l := range ls {
		out += l + "\n"
	}
	return out
}

// rebuild rebuilds the zones of symbols with a newly completed hour, with
// the day's live bars added, and tells of the significant changes.
func (w *levelsWatcher) rebuild(now time.Time) {
	changes := map[string][]levels.Change{}
	n := 0
	for _, ls := range w.syms {
		if !ls.newH1 {
			continue
		}
		ls.newH1 = false
		in := ls.In
		in.M15 = slices.Concat(ls.In.M15, ls.liveM15)
		in.H1 = slices.Concat(ls.In.H1, ls.liveH1)
		in.Last = ls.ltp
		zs, atr, ok := levels.Build(in, w.cfg, now)
		if !ok {
			continue
		}
		n++
		if ch := levels.Match(ls.Zones, zs, atr, w.cfg); len(ch) > 0 {
			changes[ls.Name] = ch
			for _, x := range ch {
				if w.cfg.LiveChanges && x.Near(ls.ltp, atr, w.cfg) {
					w.pending = append(w.pending, w.tag+changeLine(ls.Name, x))
				}
			}
		}
		ls.Zones, ls.ATR = zs, atr
		w.tracker.Seed(ls.Name, zs, atr, ls.ltp, w.cfg)
		w.dirty = true
	}
	if n == 0 {
		return
	}
	name := w.prefix + w.day.String() + "-changes.csv"
	if w.replay {
		name = "replay-" + name
	}
	if err := appendChangesCSV(filepath.Join(w.dir, name), now, changes); err != nil {
		fmt.Fprintln(os.Stderr, "levels:", err)
	}
	if !w.replay {
		if err := w.saveZones(now, nil); err != nil {
			fmt.Fprintln(os.Stderr, "levels:", err)
		}
	}
}

// replayLevels runs a past day through the watcher from Kite's minute
// candles: each minute as open, the nearer extreme, the other, then close.
func replayLevels(ctx context.Context, c levels.Config, dir, dataDir, symbols string, d market.Date) error {
	kc, err := dataClient(ctx)
	if err != nil {
		return err
	}
	w, err := startWatcher(ctx, kc, c, dir, dataDir, symbols, d, d.At(9, 10), false, true)
	if err != nil {
		return err
	}
	os.Remove(filepath.Join(dir, "replay-"+d.String()+"-alerts.csv"))
	os.Remove(filepath.Join(dir, "replay-"+d.String()+"-changes.csv"))
	type tick struct {
		t     time.Time
		token int64
		p     float64
		vol   int64
	}
	var all []tick
	for _, s := range w.syms {
		cs, err := kc.Candles(ctx, s.Token, "minute", d.At(9, 15), d.At(15, 30), false)
		if err != nil {
			return fmt.Errorf("%s minute: %w", s.Name, err)
		}
		cum := int64(0)
		for _, m := range cs {
			t := m.Time.In(market.IST)
			first, second := m.Low, m.High
			if m.Close < m.Open {
				first, second = m.High, m.Low
			}
			all = append(all, tick{t, s.Token, m.Open, cum + 1})
			all = append(all, tick{t.Add(15 * time.Second), s.Token, first, cum + m.Volume/3 + 1})
			all = append(all, tick{t.Add(30 * time.Second), s.Token, second, cum + 2*m.Volume/3 + 1})
			cum += m.Volume
			all = append(all, tick{t.Add(59 * time.Second), s.Token, m.Close, cum + 1})
		}
	}
	slices.SortStableFunc(all, func(a, b tick) int { return a.t.Compare(b.t) })
	next := d.At(9, 15).Add(3 * time.Second)
	for _, tk := range all {
		for !next.After(tk.t) {
			w.flush(next)
			next = next.Add(3 * time.Second)
		}
		w.onTick(tk.token, tk.p, tk.vol, tk.t)
	}
	w.flush(d.At(15, 31))
	return nil
}
