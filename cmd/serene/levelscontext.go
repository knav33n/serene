package main

import (
	"encoding/csv"
	"errors"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"serene/internal/levels"
)

// Every alert's CSV row also carries what surrounded it (user, 2026-12-24),
// so breaks can later be compared by it. Unknown fields are left empty: an
// index has no sector or relative volume, and US prices come without volume.
//
//	conf_w … conf_1h      the zone's distinct evidence on each timeframe
//	swing/fib/vp_count    the same by method, over all timeframes
//	rel_volume            the day's volume so far over its 20-day mean by this time
//	adx                   the symbol's daily ADX(14), as of the last completed day
//	market_regime         by the index's daily ADX: Trending ≥ 25, Ranging < 20, else Transitional
//	nifty_trend           live price against the daily EMA 20 and 50 (spy_trend in the US files)
//	sector_trend          the same for the sector's other watched stocks, equally
//	                      weighted; the symbol itself is left out, so its own
//	                      move doesn't colour it
//	*_day_pct             the same two's move since the last close, %
//	members               the zone's levels at that moment (zones are rebuilt hourly)

// alertsHeader is the alerts CSV's columns; ix is the market index's name.
func alertsHeader(ix string) []string {
	ix = strings.ToLower(ix)
	return []string{"time", "symbol", "event", "zone_id", "low", "high", "role", "score", "price", "dist_atr", "posted",
		"conf_w", "conf_d", "conf_4h", "conf_1h", "swing_count", "fib_count", "vp_count", "rel_volume", "adx",
		"market_regime", ix + "_trend", "sector", "sector_trend", ix + "_adx", ix + "_day_pct", "sector_day_pct", "members"}
}

// symContext is what of a symbol's context holds all day.
type symContext struct {
	adx         float64
	prevClose   float64
	trend       levels.Trend // its own, read for the market index
	sector      string
	peers       []*liveSym
	sectorTrend levels.Trend
}

func lastClose(d []levels.Bar) float64 {
	if len(d) == 0 {
		return 0
	}
	return d[len(d)-1].Close
}

// startContext fills every symbol's context from its daily history, which
// ends before today.
func (w *levelsWatcher) startContext() {
	bySector := map[string][]*liveSym{}
	for _, s := range w.syms {
		closes := make([]float64, len(s.In.D))
		for i, b := range s.In.D {
			closes[i] = b.Close
		}
		s.ctx = symContext{adx: levels.ADX(s.In.D, levels.ContextADX), prevClose: lastClose(s.In.D), trend: levels.NewTrend(closes)}
		if s.Name == w.index {
			w.indexSym = s
		}
		if !s.Index {
			if s.ctx.sector = w.sectors[s.Name]; s.ctx.sector != "" {
				bySector[s.ctx.sector] = append(bySector[s.ctx.sector], s)
			}
		}
	}
	for _, s := range w.syms {
		var daily [][]levels.Bar
		for _, p := range bySector[s.ctx.sector] {
			if p != s && p.ctx.prevClose > 0 {
				s.ctx.peers = append(s.ctx.peers, p)
				daily = append(daily, p.In.D)
			}
		}
		s.ctx.sectorTrend = levels.BasketTrend(w.sess, daily)
	}
}

func (s *liveSym) dayReturn() float64 { return s.ltp/s.ctx.prevClose - 1 }

// contextFields are alertsHeader's columns after posted.
func (w *levelsWatcher) contextFields(ls *liveSym, z levels.Zone, now time.Time) []string {
	n := z.Counts()
	relVol := math.NaN()
	if !ls.Index {
		relVol = levels.RelVolume(w.sess, ls.In.M15, float64(ls.lastVol), now)
	}
	regime, ixTrend, ixADX, ixDay := "", "", math.NaN(), math.NaN()
	if ix := w.indexSym; ix != nil {
		ixADX, ixTrend = ix.ctx.adx, ix.ctx.trend.At(ix.ltp)
		regime = levels.Regime(ixADX)
		if ix.ctx.prevClose > 0 {
			ixDay = 100 * ix.dayReturn()
		}
	}
	secTrend, secDay := "", math.NaN()
	if len(ls.ctx.peers) > 0 {
		sum := 0.0
		for _, p := range ls.ctx.peers {
			sum += p.dayReturn()
		}
		r := sum / float64(len(ls.ctx.peers))
		if secTrend = ls.ctx.sectorTrend.AtReturn(r); secTrend != "" {
			secDay = 100 * r
		}
	}
	ms := make([]string, len(z.Members))
	for i, m := range z.Members {
		ms[i] = m.String()
	}
	return []string{strconv.Itoa(n.W), strconv.Itoa(n.D), strconv.Itoa(n.H4), strconv.Itoa(n.H1),
		strconv.Itoa(n.Swing), strconv.Itoa(n.Fib), strconv.Itoa(n.VolProfile), known(relVol, 2), known(ls.ctx.adx, 1),
		regime, ixTrend, ls.ctx.sector, secTrend, known(ixADX, 1), known(ixDay, 2), known(secDay, 2), strings.Join(ms, ";")}
}

// known formats x, or "" for NaN.
func known(x float64, prec int) string {
	if math.IsNaN(x) {
		return ""
	}
	return strconv.FormatFloat(x, 'f', prec, 64)
}

// widenCSV gives a file begun under an older header, whose columns start
// header, the new columns, empty in the rows it has: a deploy in the middle
// of a session must not mix two widths in one file.
func widenCSV(path string, header []string) error {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	r := csv.NewReader(f)
	old, err := r.Read()
	if err != nil {
		return err
	}
	if len(old) >= len(header) || !slices.Equal(old, header[:len(old)]) {
		return nil
	}
	rows, err := r.ReadAll()
	if err != nil {
		return err
	}
	out := [][]string{header}
	for _, rec := range rows {
		out = append(out, append(rec, make([]string, len(header)-len(rec))...))
	}
	return writeCSVAtomic(path, out)
}
