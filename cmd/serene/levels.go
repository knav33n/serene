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

	"serene/internal/data"
	"serene/internal/fyers"
	"serene/internal/kite"
	"serene/internal/levels"
	"serene/internal/market"
)

// Key levels (user, 2026-12-12): zones of support and resistance on the F&O
// stocks and the scan indices, scored 0–100, watched live with alerts to
// SLACK_LEVELS_CHANNEL. Signals only, never backtested (the user's choice).
//
//	levels build  (hearth, 15:45): the next session's zones → data/levels/<day>-zones.csv,
//	              zones-<day>.json, and a digest of new, changed and invalidated zones
//	levels watch  (hearth, long-running, 09:10–15:35): Kite ticks against the zones
//	levels pull   (here, 16:00): hearth's data/levels CSVs → ~/INSIGHTS/levels
//	levels show   a symbol's zones and how each scored

// levelSym is one watched symbol and its history.
type levelSym struct {
	Name  string
	Token int64
	Index bool
	In    levels.Input
	ATR   float64
	Zones []levels.Zone
}

// zonesFile is a build's zones, by symbol.
type zonesFile map[string]zonesEntry

type zonesEntry struct {
	ATR   float64       `json:"atr"`
	Last  float64       `json:"last"`
	Zones []levels.Zone `json:"zones"`
}

func runLevels(ctx context.Context, sub string, args []string) error {
	switch sub {
	case "build":
		return runLevelsBuild(ctx, args)
	case "watch":
		return runLevelsWatch(ctx, args)
	case "show":
		return runLevelsShow(ctx, args)
	case "pull":
		fs := flag.NewFlagSet("levels pull", flag.ContinueOnError)
		dest := fs.String("dest", "~/INSIGHTS/levels", "where the CSVs go")
		if err := fs.Parse(args); err != nil {
			return err
		}
		return pullHearthCSVs(ctx, "levels", expandHome(*dest))
	}
	return fmt.Errorf("unknown levels command %q", sub)
}

func loadLevelsConfig(path string) (levels.Config, error) {
	c, err := levels.Load(path)
	if errors.Is(err, os.ErrNotExist) {
		return levels.Default(), nil
	}
	return c, err
}

// nextSession is the session levels built at now are for: today before the
// close of a trading day, else the next trading day.
func nextSession(now time.Time) market.Date {
	d := market.DateOf(now)
	if market.NSETradingDay(d) && now.Before(d.At(15, 30)) {
		return d
	}
	for d = d.AddDays(1); !market.NSETradingDay(d); d = d.AddDays(1) {
	}
	return d
}

// levelsUniverse is the scan indices and the NSE shares with an NFO future,
// optionally only the named ones.
func levelsUniverse(ctx context.Context, kc marketData, only map[string]bool) ([]*levelSym, error) {
	nse, err := kc.Instruments(ctx, "NSE")
	if err != nil {
		return nil, err
	}
	nfo, err := kc.Instruments(ctx, "NFO")
	if err != nil {
		return nil, err
	}
	bse, err := kc.Instruments(ctx, "BSE")
	if err != nil {
		return nil, err
	}
	fno := map[string]bool{}
	for _, in := range nfo {
		if in.Type == "FUT" {
			fno[in.Name] = true
		}
	}
	want := func(name string) bool { return len(only) == 0 || only[name] }
	idx := map[string]string{}
	for _, ix := range scanIndices {
		idx[ix.key] = ix.name
	}
	var out []*levelSym
	for _, list := range [][]kite.Instrument{nse, bse} {
		for _, in := range list {
			if name, ok := idx[in.Exchange+":"+in.Symbol]; ok && in.Segment == "INDICES" && want(name) {
				out = append(out, &levelSym{Name: name, Token: in.Token, Index: true})
				delete(idx, in.Exchange+":"+in.Symbol)
			}
		}
	}
	for _, in := range nse {
		if in.Segment == "NSE" && in.Type == "EQ" && fno[in.Symbol] && want(in.Symbol) {
			out = append(out, &levelSym{Name: in.Symbol, Token: in.Token})
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no symbols to watch")
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Index != out[j].Index {
			return out[i].Index
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func candleBars(cs []kite.Candle, tf time.Duration, now time.Time) []levels.Bar {
	out := make([]levels.Bar, 0, len(cs))
	for _, c := range cs {
		t := c.Time.In(market.IST)
		end := t.Add(tf)
		if tf < 24*time.Hour {
			end = minTime(end, market.DateOf(t).At(15, 30))
		}
		if end.After(now) || c.Low <= 0 {
			continue
		}
		out = append(out, levels.Bar{Time: t, Open: c.Open, High: c.High, Low: c.Low, Close: c.Close, Volume: float64(c.Volume)})
	}
	return out
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// levelCandles is kc.Candles, tried once more after a rate-limit refusal, two
// minutes on: failing instead would send the whole history's ~1,100 requests
// again. A second refusal is returned.
func levelCandles(ctx context.Context, kc marketData, token int64, interval string, from, to time.Time, continuous bool) ([]kite.Candle, error) {
	cs, err := kc.Candles(ctx, token, interval, from, to, continuous)
	if !errors.Is(err, fyers.ErrRateLimited) {
		return cs, err
	}
	fmt.Fprintln(os.Stderr, "levels: waiting 2 minutes:", err)
	if err := sleepCtx(ctx, 2*time.Minute); err != nil {
		return nil, err
	}
	return kc.Candles(ctx, token, interval, from, to, continuous)
}

// loadLevelHistory fills each symbol's input for the session forDay with
// bars completed by now: 15m (60 sessions) and 1h (a year) from Kite, daily
// from the adjusted bhavcopy store for shares and Kite for indices. Days the
// store doesn't have yet are built from the 15m bars. A share's intraday
// bars are scaled to the store's adjusted close where they differ by over
// 5%, a split or bonus Kite hasn't adjusted.
func loadLevelHistory(ctx context.Context, kc marketData, dataDir string, syms []*levelSym, forDay market.Date, now time.Time) error {
	store, err := data.Open(dataDir)
	if err != nil {
		return err
	}
	defer store.Close()
	var names []string
	for _, s := range syms {
		if !s.Index {
			names = append(names, s.Name)
		}
	}
	daily := map[string][]levels.Bar{}
	if len(names) > 0 {
		rows, err := store.EquityRecentBars(ctx, names, forDay.AddDays(-800), forDay.AddDays(-1))
		if err != nil {
			return err
		}
		for _, r := range rows {
			daily[r.Symbol] = append(daily[r.Symbol], levels.Bar{Time: r.Date.At(0, 0), Open: r.Open, High: r.High,
				Low: r.Low, Close: r.Close, Volume: r.Volume})
		}
	}
	for0 := forDay.At(0, 0)
	for i, s := range syms {
		m15c, err := levelCandles(ctx, kc, s.Token, "15minute", forDay.AddDays(-90).At(9, 0), now, false)
		if err != nil {
			return fmt.Errorf("%s 15m: %w", s.Name, err)
		}
		h1c, err := levelCandles(ctx, kc, s.Token, "60minute", forDay.AddDays(-365).At(9, 0), now, false)
		if err != nil {
			return fmt.Errorf("%s 1h: %w", s.Name, err)
		}
		in := levels.Input{Symbol: s.Name, For: forDay, NoVolume: s.Index,
			M15: candleBars(m15c, 15*time.Minute, now), H1: candleBars(h1c, time.Hour, now)}
		var d []levels.Bar
		if s.Index {
			dc, err := levelCandles(ctx, kc, s.Token, "day", forDay.AddDays(-800).At(0, 0), now, false)
			if err != nil {
				return fmt.Errorf("%s day: %w", s.Name, err)
			}
			for _, b := range candleBars(dc, 24*time.Hour, now.Add(48*time.Hour)) {
				if b.Time.Before(for0) {
					d = append(d, b)
				}
			}
		} else {
			d = daily[s.Name]
			adjustIntraday(&in, d)
		}
		var lastDay time.Time
		if len(d) > 0 {
			lastDay = d[len(d)-1].Time
		}
		for _, b := range levels.Daily(in.M15) {
			if b.Time.After(lastDay) && b.Time.Before(for0) {
				d = append(d, b)
			}
		}
		in.D = d
		switch {
		case len(in.M15) > 0:
			in.Last = in.M15[len(in.M15)-1].Close
		case len(d) > 0:
			in.Last = d[len(d)-1].Close
		}
		s.In = in
		if (i+1)%25 == 0 {
			fmt.Fprintf(os.Stderr, "levels: history of %d/%d symbols\n", i+1, len(syms))
		}
	}
	return nil
}

// adjustIntraday scales a share's intraday bars, day by day, to the adjusted
// daily close where they differ by more than 5%.
func adjustIntraday(in *levels.Input, d []levels.Bar) {
	closes := map[string]float64{}
	for _, b := range d {
		closes[b.Time.Format(time.DateOnly)] = b.Close
	}
	ratios := map[string]float64{}
	for _, b := range levels.Daily(in.M15) {
		k := b.Time.Format(time.DateOnly)
		if c, ok := closes[k]; ok && b.Close > 0 {
			if r := c / b.Close; math.Abs(r-1) > 0.05 {
				ratios[k] = r
			}
		}
	}
	if len(ratios) == 0 {
		return
	}
	// Days before the first 15m day: carry the earliest ratio back over the
	// 1h bars, which reach further.
	first := ""
	for k := range ratios {
		if first == "" || k < first {
			first = k
		}
	}
	scale := func(bars []levels.Bar) {
		for i := range bars {
			k := bars[i].Time.In(market.IST).Format(time.DateOnly)
			r, ok := ratios[k]
			if !ok && len(in.M15) > 0 && bars[i].Time.Before(in.M15[0].Time) {
				r, ok = ratios[first], true
			}
			if ok && r > 0 {
				b := &bars[i]
				b.Open, b.High, b.Low, b.Close, b.Volume = b.Open*r, b.High*r, b.Low*r, b.Close*r, b.Volume/r
			}
		}
	}
	scale(in.M15)
	scale(in.H1)
}

// buildAll builds every symbol's zones, IDs carried over from prev.
func buildAll(syms []*levelSym, prev zonesFile, c levels.Config, now time.Time) (zonesFile, map[string][]levels.Change) {
	out := zonesFile{}
	changes := map[string][]levels.Change{}
	for _, s := range syms {
		zs, atr, ok := levels.Build(s.In, c, now)
		if !ok {
			fmt.Fprintf(os.Stderr, "levels: %s: too little history (%d daily bars)\n", s.Name, len(s.In.D))
			continue
		}
		if ch := levels.Match(prev[s.Name].Zones, zs, atr, c); len(ch) > 0 {
			changes[s.Name] = ch
		}
		s.Zones, s.ATR = zs, atr
		out[s.Name] = zonesEntry{ATR: atr, Last: s.In.Last, Zones: zs}
	}
	return out, changes
}

// latestZones reads the newest <prefix>zones-<day>.json before forDay, or nil.
func latestZones(dir, prefix string, before market.Date) (zonesFile, string) {
	files, _ := filepath.Glob(filepath.Join(dir, prefix+"zones-????-??-??.json"))
	sort.Strings(files)
	for i := len(files) - 1; i >= 0; i-- {
		day := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(files[i]), prefix+"zones-"), ".json")
		if day >= before.String() {
			continue
		}
		var zf zonesFile
		if ok, err := readJSONFile(files[i], &zf); ok && err == nil {
			return zf, files[i]
		}
	}
	return nil, ""
}

func runLevelsBuild(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("levels build", flag.ContinueOnError)
	cfgPath := fs.String("config", "configs/levels.yaml", "weights and thresholds")
	dir := fs.String("dir", "data/levels", "zones, alerts and state")
	dataDir := fs.String("data", "data/equities", "equities data directory (bhavcopy store)")
	forFlag := fs.String("for", "", "the session the zones are for (default: today before 15:30 on a trading day, else the next)")
	symbols := fs.String("symbols", "", "only these, comma-separated (indices by scan name: NIFTY, BANKNIFTY, …)")
	useSlack := fs.Bool("slack", false, "post the digest to SLACK_LEVELS_CHANNEL, failures to SLACK_ALERT_CHANNEL")
	prune := fs.Bool("prune", false, "delete CSVs over 60 days old and JSON over 7")
	if err := fs.Parse(args); err != nil {
		return err
	}
	err := levelsBuild(ctx, *cfgPath, *dir, *dataDir, *forFlag, *symbols, *useSlack, *prune)
	if err != nil && *useSlack {
		if client, channel, serr := openSlackChannel(ctx, "SLACK_LEVELS_CHANNEL"); serr == nil {
			postAlert(ctx, client, channel, fmt.Sprintf(":x: *serene levels build failed:* %v", err))
		}
	}
	return err
}

func levelsBuild(ctx context.Context, cfgPath, dir, dataDir, forFlag, symbols string, useSlack, prune bool) error {
	c, err := loadLevelsConfig(cfgPath)
	if err != nil {
		return err
	}
	now := time.Now().In(market.IST)
	forDay := nextSession(now)
	if forFlag != "" {
		if forDay, err = market.ParseDate(forFlag); err != nil {
			return err
		}
		if t := forDay.At(9, 0); t.Before(now) {
			now = t
		}
	}
	kc, err := dataClient(ctx)
	if err != nil {
		return err
	}
	syms, err := levelsUniverse(ctx, kc, symbolSet(symbols))
	if err != nil {
		return err
	}
	if err := loadLevelHistory(ctx, kc, dataDir, syms, forDay, now); err != nil {
		return err
	}
	prev, prevPath := latestZones(dir, "", forDay)
	zf, changes := buildAll(syms, prev, c, now)
	if len(zf) == 0 {
		return errors.New("no symbol had enough history")
	}
	csvPath := filepath.Join(dir, forDay.String()+"-zones.csv")
	if err := writeZonesCSV(csvPath, forDay, zf, now); err != nil {
		return err
	}
	if symbols == "" {
		if err := writeJSONFile(filepath.Join(dir, "zones-"+forDay.String()+".json"), zf); err != nil {
			return err
		}
	}
	if err := appendChangesCSV(filepath.Join(dir, forDay.String()+"-changes.csv"), now, changes); err != nil {
		return err
	}
	text := buildDigest(forDay, zf, changes, prevPath != "", c, "", "")
	fmt.Println("wrote", csvPath)
	if prune {
		pruneLevels(dir, now)
	}
	if !useSlack {
		fmt.Print(text)
		return nil
	}
	client, channel, err := openSlackChannel(ctx, "SLACK_LEVELS_CHANNEL")
	if err != nil {
		return err
	}
	for _, chunk := range chunkLines(text, 40) {
		if err := client.Post(ctx, channel, chunk); err != nil {
			return err
		}
	}
	return nil
}

func symbolSet(s string) map[string]bool {
	if s == "" {
		return nil
	}
	out := map[string]bool{}
	for _, x := range strings.Split(s, ",") {
		if x = strings.ToUpper(strings.TrimSpace(x)); x != "" {
			out[x] = true
		}
	}
	return out
}

func pruneLevels(dir string, now time.Time) {
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		info, err := e.Info()
		if err != nil || e.IsDir() {
			continue
		}
		age := now.Sub(info.ModTime())
		name := e.Name()
		if (strings.HasSuffix(name, ".csv") && age > 60*24*time.Hour) ||
			((strings.HasPrefix(name, "zones-") || strings.HasPrefix(name, "us-zones-")) && strings.HasSuffix(name, ".json") && age > 7*24*time.Hour) {
			os.Remove(filepath.Join(dir, name))
		}
	}
}

// zoneMethods names a zone's evidence, strongest first, once each.
func zoneMethods(z levels.Zone, n int) string {
	ms := append([]levels.Level(nil), z.Members...)
	sort.SliceStable(ms, func(i, j int) bool { return tfRank(ms[i].TF) > tfRank(ms[j].TF) })
	seen := map[string]bool{}
	var out []string
	for _, m := range ms {
		k := string(m.Method)
		if m.TF != "" {
			k += "@" + string(m.TF)
		}
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	if len(out) > n {
		out = append(out[:n], fmt.Sprintf("+%d", len(out)-n))
	}
	return strings.Join(out, ", ")
}

func tfRank(tf levels.TF) int {
	for i, x := range levels.TFs {
		if x == tf {
			return i + 1
		}
	}
	return 0
}

func px(p float64) string {
	if p >= 1000 {
		return strconv.FormatFloat(p, 'f', 1, 64)
	}
	return strconv.FormatFloat(p, 'f', 2, 64)
}

func zoneRange(z levels.Zone) string { return px(z.Low) + "–" + px(z.High) }

func changeLine(sym string, ch levels.Change) string {
	switch ch.Kind {
	case levels.New:
		z := ch.Cur
		return fmt.Sprintf(":new: *%s* new %s %s · score %.0f · %s", sym, z.Role, zoneRange(*z), z.Score, zoneMethods(*z, 4))
	case levels.Changed:
		return fmt.Sprintf(":arrows_counterclockwise: *%s* %s %s → %s · score %.0f → %.0f", sym, ch.Cur.Role,
			zoneRange(*ch.Old), zoneRange(*ch.Cur), ch.Old.Score, ch.Cur.Score)
	case levels.Invalidated:
		return fmt.Sprintf(":x: *%s* %s %s invalidated: closed through it · score %.0f → %.0f", sym, ch.Old.Role,
			zoneRange(*ch.Old), ch.Old.Score, ch.Cur.Score)
	case levels.Dropped:
		return fmt.Sprintf(":wastebasket: *%s* %s %s (score %.0f) is no longer a key level", sym, ch.Old.Role,
			zoneRange(*ch.Old), ch.Old.Score)
	}
	return ""
}

// buildDigest is the build's Slack post; tag goes before its lines (":us: "),
// prefix before its file names ("us-").
func buildDigest(forDay market.Date, zf zonesFile, changes map[string][]levels.Change, hadPrev bool, c levels.Config, tag, prefix string) string {
	zones, strong := 0, 0
	for _, e := range zf {
		zones += len(e.Zones)
		for _, z := range e.Zones {
			if z.Score >= c.AlertMinScore {
				strong++
			}
		}
	}
	var b strings.Builder
	label := "Key levels"
	if tag != "" {
		label = "US key levels"
	}
	fmt.Fprintf(&b, "%s:straight_ruler: *%s for %s*: %d symbols, %d zones, %d scoring %.0f or more. All in %s%s-zones.csv (~/INSIGHTS/levels after 16:00 IST).\n",
		tag, label, forDay, len(zf), zones, strong, c.AlertMinScore, prefix, forDay)
	if !hadPrev {
		return b.String()
	}
	type line struct {
		score float64
		text  string
	}
	var lines []line
	for sym, chs := range changes {
		e := zf[sym]
		for _, ch := range chs {
			if !ch.Near(e.Last, e.ATR, c) {
				continue
			}
			s := 0.0
			if ch.Cur != nil {
				s = ch.Cur.Score
			}
			if ch.Old != nil {
				s = max(s, ch.Old.Score)
			}
			lines = append(lines, line{s, tag + changeLine(sym, ch)})
		}
	}
	sort.SliceStable(lines, func(i, j int) bool { return lines[i].score > lines[j].score })
	if len(lines) == 0 {
		b.WriteString("No significant zone near price changed since the last build.\n")
	}
	for i, l := range lines {
		if i == 40 {
			fmt.Fprintf(&b, "… and %d more in %s%s-changes.csv\n", len(lines)-40, prefix, forDay)
			break
		}
		b.WriteString(l.text + "\n")
	}
	return b.String()
}

func chunkLines(text string, n int) []string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	var out []string
	for len(lines) > 0 {
		k := min(n, len(lines))
		out = append(out, strings.Join(lines[:k], "\n"))
		lines = lines[k:]
	}
	return out
}

var zonesHeader = []string{"for", "symbol", "zone_id", "low", "high", "mid", "role", "score", "touches", "volume", "swing",
	"recent", "confluence", "stale", "reactions", "last_reaction", "broken", "independent", "tfs", "members", "atr", "last", "built_at"}

func f3(x float64) string { return strconv.FormatFloat(x, 'f', 3, 64) }

func zoneRow(forDay market.Date, sym string, e zonesEntry, z levels.Zone, now time.Time) []string {
	var tfs, ms []string
	for _, tf := range z.TFs {
		tfs = append(tfs, string(tf))
	}
	for _, m := range z.Members {
		ms = append(ms, m.String())
	}
	last := ""
	if !z.LastReaction.IsZero() {
		last = z.LastReaction.In(market.IST).Format("2006-01-02 15:04")
	}
	return []string{forDay.String(), sym, z.ID, f2(z.Low), f2(z.High), f2(z.Mid()), string(z.Role), strconv.FormatFloat(z.Score, 'f', 1, 64),
		f3(z.Touches), f3(z.Volume), f3(z.Swing), f3(z.Recent), f3(z.Confluence), f3(z.Stale),
		strconv.Itoa(z.Reactions), last, strconv.FormatBool(z.Broken), strconv.Itoa(z.Independent),
		strings.Join(tfs, "|"), strings.Join(ms, ";"), f2(e.ATR), f2(e.Last), now.Format("2006-01-02 15:04:05")}
}

// writeZonesCSV writes every zone, replacing the file.
func writeZonesCSV(path string, forDay market.Date, zf zonesFile, now time.Time) error {
	syms := make([]string, 0, len(zf))
	for s := range zf {
		syms = append(syms, s)
	}
	sort.Strings(syms)
	rows := [][]string{zonesHeader}
	for _, s := range syms {
		e := zf[s]
		for _, z := range e.Zones {
			rows = append(rows, zoneRow(forDay, s, e, z, now))
		}
	}
	return writeCSVAtomic(path, rows)
}

func writeCSVAtomic(path string, rows [][]string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".levels-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	w := csv.NewWriter(f)
	w.WriteAll(rows)
	if err := w.Error(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// appendCSV adds rows to path, writing header first if the file is new.
func appendCSV(path string, header []string, rows [][]string) error {
	if len(rows) == 0 {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	_, statErr := os.Stat(path)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	w := csv.NewWriter(f)
	if errors.Is(statErr, os.ErrNotExist) {
		w.Write(header)
	}
	w.WriteAll(rows)
	if err := w.Error(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

var changesHeader = []string{"time", "symbol", "change", "zone_id", "old_low", "old_high", "old_score", "low", "high", "score", "role"}

func appendChangesCSV(path string, now time.Time, changes map[string][]levels.Change) error {
	var rows [][]string
	syms := make([]string, 0, len(changes))
	for s := range changes {
		syms = append(syms, s)
	}
	sort.Strings(syms)
	for _, s := range syms {
		for _, ch := range changes[s] {
			r := []string{now.Format("2006-01-02 15:04:05"), s, string(ch.Kind), "", "", "", "", "", "", "", ""}
			if o := ch.Old; o != nil {
				r[3], r[4], r[5], r[6], r[10] = o.ID, f2(o.Low), f2(o.High), strconv.FormatFloat(o.Score, 'f', 1, 64), string(o.Role)
			}
			if z := ch.Cur; z != nil {
				r[3], r[7], r[8], r[9], r[10] = z.ID, f2(z.Low), f2(z.High), strconv.FormatFloat(z.Score, 'f', 1, 64), string(z.Role)
			}
			rows = append(rows, r)
		}
	}
	return appendCSV(path, changesHeader, rows)
}

func runLevelsShow(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("levels show", flag.ContinueOnError)
	cfgPath := fs.String("config", "configs/levels.yaml", "weights and thresholds")
	dir := fs.String("dir", "data/levels", "where builds are")
	dataDir := fs.String("data", "data/equities", "equities data directory (bhavcopy store)")
	minScore := fs.Float64("min", 0, "only zones scoring this or more")
	fresh := fs.Bool("fresh", false, "build now from Kite instead of reading the last build")
	if err := fs.Parse(reorderFlags(args)); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: serene levels show SYMBOL [--min 60] [--fresh]")
	}
	sym := strings.ToUpper(fs.Arg(0))
	now := time.Now().In(market.IST)
	forDay := nextSession(now)
	var e zonesEntry
	found := false
	if !*fresh {
		for _, name := range []string{"zones-live-" + market.DateOf(now).String() + ".json", "zones-" + forDay.String() + ".json"} {
			var zf zonesFile
			if ok, err := readJSONFile(filepath.Join(*dir, name), &zf); err == nil && ok {
				if e, found = zf[sym]; found {
					fmt.Println("from", name)
					break
				}
			}
		}
	}
	if !found {
		c, err := loadLevelsConfig(*cfgPath)
		if err != nil {
			return err
		}
		kc, err := dataClient(ctx)
		if err != nil {
			return err
		}
		syms, err := levelsUniverse(ctx, kc, map[string]bool{sym: true})
		if err != nil {
			return err
		}
		if err := loadLevelHistory(ctx, kc, *dataDir, syms, forDay, now); err != nil {
			return err
		}
		zf, _ := buildAll(syms, nil, c, now)
		if e, found = zf[sym]; !found {
			return fmt.Errorf("%s: too little history", sym)
		}
	}
	printZones(sym, e, *minScore)
	return nil
}

// printZones prints a symbol's zones, highest first.
func printZones(sym string, e zonesEntry, minScore float64) {
	fmt.Printf("%s  last %s  daily ATR %s\n", sym, px(e.Last), px(e.ATR))
	fmt.Printf("%-17s %-10s %5s  %4s %4s %4s %4s %4s %4s  %3s %-12s %s\n", "zone", "role", "score",
		"tch", "vol", "swg", "rec", "mtf", "stl", "rx", "tfs", "evidence")
	for i := len(e.Zones) - 1; i >= 0; i-- {
		z := e.Zones[i]
		if z.Score < minScore {
			continue
		}
		var tfs []string
		for _, tf := range z.TFs {
			tfs = append(tfs, string(tf))
		}
		role := string(z.Role)
		if z.Broken {
			role += "*"
		}
		fmt.Printf("%-17s %-10s %5.1f  %4.2f %4.2f %4.2f %4.2f %4.2f %4.2f  %3d %-12s %s\n", zoneRange(z), role, z.Score,
			z.Touches, z.Volume, z.Swing, z.Recent, z.Confluence, z.Stale, z.Reactions, strings.Join(tfs, ","), zoneMethods(z, 6))
	}
}

// reorderFlags moves flags ahead of positional arguments, so `show SYM
// --min 60` parses.
func reorderFlags(args []string) []string {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			flags = append(flags, a)
			if !strings.Contains(a, "=") && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") && a != "--fresh" && a != "-fresh" {
				flags = append(flags, args[i+1])
				i++
			}
			continue
		}
		pos = append(pos, a)
	}
	return append(flags, pos...)
}
