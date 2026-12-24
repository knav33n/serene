package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"serene/internal/levels"
	"serene/internal/market"
)

func TestAlertContext(t *testing.T) {
	day := market.Date{Year: 2026, Month: 6, Day: 1}
	sym := func(name string, token int64, index bool, r float64) *levelSym {
		s := &levelSym{Name: name, Token: token, Index: index, ATR: 2}
		p := 100.0
		for i := 100; i > 0; i-- {
			s.In.D = append(s.In.D, levels.Bar{Time: day.AddDays(-i).At(0, 0), Open: p, High: p * 1.01, Low: p * 0.99, Close: p})
			p *= 1 + r
		}
		s.In.M15 = []levels.Bar{{Time: day.AddDays(-1).At(9, 15), Volume: 1000}}
		s.In.Last = s.In.D[99].Close
		return s
	}
	syms := []*levelSym{sym("NIFTY", 1, true, -0.004), sym("A", 2, false, 0.01), sym("B", 3, false, -0.01),
		sym("C", 4, false, -0.01), sym("D", 5, false, -0.01), sym("E", 6, false, 0.01)}
	zf := zonesFile{}
	for _, s := range syms {
		zf[s.Name] = zonesEntry{}
	}
	dir := t.TempDir()
	w := &levelsWatcher{sess: levels.NSE, index: "NIFTY", cfg: levels.Default(), dir: dir, day: day, byToken: map[int64]*liveSym{},
		sectors: map[string]string{"A": "Banks", "B": "Banks", "C": "Banks", "D": "Banks", "E": "Alone"}}
	if err := w.start(syms, zf, day.At(9, 10)); err != nil {
		t.Fatal(err)
	}
	now := day.At(9, 30)
	w.byToken[2].lastVol = 1500
	z := levels.Zone{ID: "z", Low: 99, High: 100, Score: 80, Members: []levels.Level{{Method: levels.MSwing, TF: levels.TFD, Source: "L", Price: 99.5}}}
	row := func(name string) map[string]string {
		w.alertCSV = nil
		w.emit([]levels.Alert{{Time: now, Symbol: name, Zone: z, Event: levels.Breakdown, Price: 98, Role: levels.Support}})
		h := alertsHeader("NIFTY")
		if len(w.alertCSV) != 1 || len(w.alertCSV[0]) != len(h) {
			t.Fatalf("%s: row %v for %d columns", name, w.alertCSV, len(h))
		}
		out := map[string]string{}
		for i, k := range h {
			out[k] = w.alertCSV[0][i]
		}
		return out
	}
	check := func(got, want map[string]string) {
		t.Helper()
		for k, v := range want {
			if got[k] != v {
				t.Errorf("%s %s = %q, want %q", got["symbol"], k, got[k], v)
			}
		}
	}
	// A rises alone in a falling sector: its own rise must not count.
	check(row("A"), map[string]string{"posted": "true", "conf_d": "1", "conf_w": "0", "swing_count": "1", "rel_volume": "1.50",
		"market_regime": "Trending", "nifty_trend": "Bearish", "sector": "Banks", "sector_trend": "Bearish",
		"sector_day_pct": "0.00", "members": "swing@D:99.50"})
	check(row("E"), map[string]string{"sector": "Alone", "sector_trend": "", "sector_day_pct": "", "rel_volume": ""})
	check(row("NIFTY"), map[string]string{"nifty_trend": "Bearish", "sector": "", "sector_trend": "", "rel_volume": ""})

	// A file begun before the new columns is widened, once.
	path := filepath.Join(dir, day.String()+"-alerts.csv")
	old := strings.Join(alertsHeader("NIFTY")[:11], ",") + "\n" + strings.Repeat("x,", 10) + "true\n"
	if err := os.WriteFile(path, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		row("A")
		w.flush(now.Add(time.Second))
	}
	b, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 4 {
		t.Fatalf("%d lines:\n%s", len(lines), b)
	}
	for _, l := range lines {
		if n := strings.Count(l, ",") + 1; n != len(alertsHeader("NIFTY")) {
			t.Errorf("%d columns in %q", n, l)
		}
	}
}
