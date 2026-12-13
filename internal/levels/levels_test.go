package levels

import (
	"encoding/json"
	"math"
	"math/rand"
	"testing"
	"time"

	"serene/internal/market"
)

var t0 = time.Date(2026, 1, 5, 9, 15, 0, 0, market.IST)

func bar(i int, o, h, l, c float64) Bar {
	return Bar{Time: t0.Add(time.Duration(i) * time.Hour), Open: o, High: h, Low: l, Close: c, Volume: 1000}
}

func TestClusterGroupsTheExample(t *testing.T) {
	c := Default()
	ls := []Level{
		{Price: 980, Method: MSwing, TF: TFD, Source: "a"},
		{Price: 985, Method: MFib, TF: TF1h, Source: "b"},
		{Price: 982, Method: MPOC, TF: TFD, Source: "c"},
		{Price: 978, Method: MPWL, TF: TFW, Source: "d"},
		{Price: 990, Method: MPsych, Source: "e"},
		{Price: 1040, Method: MSwing, TF: TFD, Source: "f"},
	}
	zs := Cluster(ls, 25, c)
	if len(zs) != 2 {
		t.Fatalf("zones = %d, want 2", len(zs))
	}
	if zs[0].Low != 978 || zs[0].High != 990 || len(zs[0].Members) != 5 {
		t.Fatalf("first zone %v–%v with %d members", zs[0].Low, zs[0].High, len(zs[0].Members))
	}
	if w := zs[1].High - zs[1].Low; math.Abs(w-2.5) > 1e-9 {
		t.Fatalf("lone level padded to %v, want 0.1 ATR = 2.5", w)
	}
}

func TestClusterSplitsWideGroups(t *testing.T) {
	c := Default()
	var ls []Level
	for _, p := range []float64{100, 105, 110, 115, 125, 130} { // gaps ≤ 6.25, width 30 > 15
		ls = append(ls, Level{Price: p, Source: "x"})
	}
	zs := Cluster(ls, 25, c)
	if len(zs) != 2 || zs[0].High != 115 || zs[1].Low != 125 {
		t.Fatalf("split = %+v", zs)
	}
}

func TestOneVisitCountsOnce(t *testing.T) {
	z := Zone{Low: 100, High: 102}
	bars := []Bar{
		bar(0, 110, 111, 109, 110),
		bar(1, 110, 110, 103, 104),
		bar(2, 104, 104, 100.5, 101), // in
		bar(3, 101, 102, 100, 101),   // still in
		bar(4, 101, 103, 100.2, 102.5),
		bar(5, 102.5, 106, 102, 105), // away by 3 ≥ 2: one reaction
		bar(6, 105, 108, 104, 107),
	}
	times, broken, _ := reactions(z, bars, 2)
	if len(times) != 1 || broken {
		t.Fatalf("reactions = %d, broken %v; want 1, false", len(times), broken)
	}
	// Then a visit that closes through the far edge is a break, not a reaction.
	bars = append(bars, bar(7, 107, 107, 101, 101.5), bar(8, 101.5, 102, 97, 98))
	times, broken, _ = reactions(z, bars, 2)
	if len(times) != 1 || !broken {
		t.Fatalf("after break: reactions = %d, broken %v; want 1, true", len(times), broken)
	}
	// A retest from below that turns down again is a reaction: the role flipped.
	bars = append(bars, bar(9, 98, 100.5, 97.5, 99), bar(10, 99, 99, 95, 96))
	times, broken, _ = reactions(z, bars, 2)
	if len(times) != 2 || broken {
		t.Fatalf("after retest: reactions = %d, broken %v; want 2, false", len(times), broken)
	}
}

func TestDuplicateEvidenceCountsOnce(t *testing.T) {
	c := Default()
	z := Zone{Low: 99, High: 101, Members: []Level{
		{Price: 100, Method: MSwing, TF: TFD, Source: "L2026-01-02#40", Weight: 3},
		{Price: 100, Method: MPWL, TF: TFW, Source: "L2026-01-02#40", Weight: 1},
		{Price: 100.5, Method: MSwing, TF: TF1h, Source: "L2026-01-02#40", Weight: 3},
	}}
	score(&z, nil, nil, nil, 25, t0, true, c)
	if z.Independent != 1 {
		t.Fatalf("independent = %d, want 1", z.Independent)
	}
	// One family, three timeframes.
	if want := 0.6 * 3 / 5; math.Abs(z.Confluence-want) > 1e-9 {
		t.Fatalf("confluence = %v, want %v", z.Confluence, want)
	}
	z.Members = append(z.Members, Level{Price: 100, Method: MFib, TF: TFD, Source: "fib"})
	score(&z, nil, nil, nil, 25, t0, true, c)
	if z.Independent != 2 {
		t.Fatalf("independent = %d, want 2", z.Independent)
	}
	if z.Score > c.UnprovenCap {
		t.Fatalf("no reactions and no volume node: score %v above the cap", z.Score)
	}
}

func TestProfile(t *testing.T) {
	bars := []Bar{
		{Low: 100, High: 101, Volume: 100},
		{Low: 100, High: 101, Volume: 100},
		{Low: 104, High: 105, Volume: 10},
		{Low: 101, High: 104, Volume: 40},
	}
	p := NewProfile(bars, 1)
	if poc := p.POC(); poc < 100 || poc > 102 {
		t.Fatalf("POC = %v", poc)
	}
	hi, lo := p.ValueArea(0.7)
	if lo > 101 || hi < lo {
		t.Fatalf("value area %v–%v", lo, hi)
	}
	if hi, lo := p.Density(p.POC(), p.POC()), p.Density(104, 105); hi != 1 || lo >= hi {
		t.Fatalf("density at the POC = %v, at the top %v", hi, lo)
	}
}

func TestBreakoutNeedsACandleClose(t *testing.T) {
	c := Default()
	z := Zone{ID: "z", Low: 100, High: 102, Score: 80}
	tr := NewTracker("2026-01-05")
	tr.Seed("X", []Zone{z}, 10, 98, c)
	now := t0
	// A poke above inside the candle: no break.
	if as := tr.OnPrice("X", []Zone{z}, 10, 103, now, c); hasEvent(as, Breakout) {
		t.Fatal("intrabar poke made a breakout")
	}
	if as := tr.OnClose("X", []Zone{z}, 10, 101.5, now.Add(15*time.Minute), c); len(as) != 0 {
		t.Fatalf("close inside: %v", as)
	}
	as := tr.OnClose("X", []Zone{z}, 10, 102.5, now.Add(30*time.Minute), c)
	if !hasEvent(as, Breakout) {
		t.Fatalf("close above: %v, want a breakout", as)
	}
	if as := tr.OnClose("X", []Zone{z}, 10, 103, now.Add(45*time.Minute), c); len(as) != 0 {
		t.Fatalf("second close above: %v", as)
	}
}

func TestOncePerVisitRearmAndCooldown(t *testing.T) {
	c := Default()
	c.Cooldown = 30 * time.Minute
	z := Zone{ID: "z", Low: 100, High: 102}
	tr := NewTracker("d")
	tr.Seed("X", []Zone{z}, 10, 120, c)
	now := t0
	step := func(p float64) []Alert {
		now = now.Add(time.Minute)
		return tr.OnPrice("X", []Zone{z}, 10, p, now, c)
	}
	if as := step(106); !hasEvent(as, Approaching) || hasEvent(as, VeryNear) {
		t.Fatalf("at 0.4 ATR: %v", as)
	}
	if as := step(105); len(as) != 0 {
		t.Fatalf("repeat approach: %v", as)
	}
	if as := step(103); !hasEvent(as, VeryNear) {
		t.Fatalf("at 0.1 ATR: %v", as)
	}
	if as := step(101); !hasEvent(as, Entered) || as[0].Role != Support {
		t.Fatalf("inside: %v", as)
	}
	if as := step(106); !hasEvent(as, Rejection) {
		t.Fatalf("back out above by 0.4 ATR: %v", as)
	}
	step(115) // 1.3 ATR away: re-armed
	if as := step(106); len(as) != 0 {
		t.Fatalf("within the cooldown: %v", as)
	}
	step(115)
	now = now.Add(time.Hour)
	if as := step(106); !hasEvent(as, Approaching) {
		t.Fatalf("after the cooldown: %v", as)
	}
}

func TestTrackerSurvivesReload(t *testing.T) {
	c := Default()
	z := Zone{ID: "z", Low: 100, High: 102}
	tr := NewTracker("d")
	tr.Seed("X", []Zone{z}, 10, 120, c)
	tr.OnPrice("X", []Zone{z}, 10, 106, t0, c)
	b, err := json.Marshal(tr)
	if err != nil {
		t.Fatal(err)
	}
	var back Tracker
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	back.Seed("X", []Zone{z}, 10, 106, c)
	if as := back.OnPrice("X", []Zone{z}, 10, 105.5, t0.Add(time.Minute), c); len(as) != 0 {
		t.Fatalf("approach re-sent after a restart: %v", as)
	}
}

func TestMatchKeepsIDs(t *testing.T) {
	c := Default()
	c.AlertMinScore = 60
	prev := []Zone{{ID: "a", Low: 100, High: 102, Score: 70}, {ID: "b", Low: 150, High: 152, Score: 80}}
	cur := []Zone{{Low: 100.5, High: 102.5, Score: 72, Broken: true}, {Low: 200, High: 201, Score: 65}}
	ch := Match(prev, cur, 10, c)
	if cur[0].ID != "a" || cur[1].ID == "" || cur[1].ID == "a" || cur[1].ID == "b" {
		t.Fatalf("ids %q %q", cur[0].ID, cur[1].ID)
	}
	kinds := map[ChangeKind]int{}
	for _, x := range ch {
		kinds[x.Kind]++
	}
	if kinds[Invalidated] != 1 || kinds[New] != 1 || kinds[Dropped] != 1 {
		t.Fatalf("changes %v", kinds)
	}
}

func TestBuildOnRandomWalk(t *testing.T) {
	c := Default()
	r := rand.New(rand.NewSource(1))
	var m15 []Bar
	p := 1000.0
	day := time.Date(2025, 9, 1, 0, 0, 0, 0, market.IST)
	var days []Bar
	for len(days) < 300 {
		if wd := day.Weekday(); wd != time.Saturday && wd != time.Sunday {
			start := day.Add(9*time.Hour + 15*time.Minute)
			for k := 0; k < 25; k++ {
				o := p
				p *= 1 + r.NormFloat64()*0.003
				m15 = append(m15, Bar{Time: start.Add(time.Duration(k) * 15 * time.Minute), Open: o,
					High: max(o, p) * 1.001, Low: min(o, p) * 0.999, Close: p, Volume: 1000 + r.Float64()*500})
			}
			days = append(days, Daily(m15[len(m15)-25:])...)
		}
		day = day.AddDate(0, 0, 1)
	}
	h1 := aggregate(m15, func(t time.Time) time.Time {
		t = t.In(market.IST)
		mins := t.Hour()*60 + t.Minute() - (9*60 + 15)
		return time.Date(t.Year(), t.Month(), t.Day(), 9, 15, 0, 0, market.IST).Add(time.Duration(mins/60) * time.Hour)
	})
	in := Input{Symbol: "X", For: market.DateOf(day), Last: p, M15: lastSessions(NSE, m15, 60), H1: h1, D: days}
	zs, atr, ok := Build(in, c, day)
	if !ok || atr <= 0 || len(zs) == 0 {
		t.Fatalf("ok %v atr %v zones %d", ok, atr, len(zs))
	}
	for i, z := range zs {
		if z.Score < 0 || z.Score > 100 || z.Low > z.High {
			t.Fatalf("zone %+v", z)
		}
		if i > 0 && z.Low < zs[i-1].Low {
			t.Fatal("zones not sorted")
		}
		if z.Role != z.RoleAt(p) {
			t.Fatal("role")
		}
	}
}

func hasEvent(as []Alert, e Event) bool {
	for _, a := range as {
		if a.Event == e {
			return true
		}
	}
	return false
}

func TestUSSession(t *testing.T) {
	et := US.Loc
	// 30m bars of 2026-07-06 (EDT) from 09:00 (pre-market) to 16:00 (after hours).
	var m30 []Bar
	for k := 0; k < 15; k++ {
		ts := time.Date(2026, 7, 6, 9, 0, 0, 0, et).Add(time.Duration(k) * 30 * time.Minute)
		m30 = append(m30, Bar{Time: ts, Open: 1, High: float64(k + 2), Low: 1, Close: float64(k + 1), Volume: 10})
	}
	h1 := US.Resample(m30, time.Hour)
	// 09:30, 10:30, …, 14:30 hourly, and 15:30–16:00.
	if len(h1) != 7 {
		t.Fatalf("got %d hourly bars, want 7", len(h1))
	}
	if h := h1[0].Time.In(et); h.Hour() != 9 || h.Minute() != 30 || h1[0].Volume != 20 {
		t.Errorf("first hour %v vol %v", h, h1[0].Volume)
	}
	if last := h1[6]; last.Volume != 10 || last.Time.In(et).Hour() != 15 {
		t.Errorf("last hour %v vol %v", last.Time.In(et), last.Volume)
	}
	h4 := US.FourHour(h1)
	if len(h4) != 2 || h4[0].Time.In(et).Hour() != 9 || h4[1].Time.In(et).Hour() != 13 {
		t.Fatalf("4h bars %v", h4)
	}
	// A US session runs past midnight IST; its day is still one ET day.
	if d := US.Daily(h1); len(d) != 1 || d[0].Time.In(et).Hour() != 0 {
		t.Fatalf("daily %v", d)
	}
	if NSE.Daily(h1)[0].Time.Equal(US.Daily(h1)[0].Time) {
		t.Error("NSE and US days should start at different instants")
	}
}
