package levels

import (
	"math"
	"slices"
	"sort"
	"time"
)

// Role is where a zone sits against price.
type Role string

const (
	Support    Role = "support"
	Resistance Role = "resistance"
	Inside     Role = "inside" // price is in the zone
)

// Zone is a group of nearby levels with its score.
type Zone struct {
	ID        string
	Low, High float64
	Members   []Level
	Role      Role

	Score float64 // 0–100
	// Components, each 0–1, before weighting.
	Touches, Volume, Swing, Recent, Confluence float64
	Stale                                      float64 // multiplier, StaleFloor–1

	Reactions    int
	LastReaction time.Time
	Broken       bool // the last visit closed through the zone and no reaction since
	BrokenAt     time.Time
	Independent  int  // distinct pieces of evidence
	TFs          []TF // timeframes among the members
}

// Mid is the zone's middle.
func (z Zone) Mid() float64 { return (z.Low + z.High) / 2 }

// Cluster groups levels whose neighbours are within ClusterATR, splitting a
// group wider than MaxWidthATR at its biggest gap, and pads each zone to at
// least MinWidthATR.
func Cluster(levels []Level, atr float64, c Config) []Zone {
	ls := slices.Clone(levels)
	sort.SliceStable(ls, func(i, j int) bool { return ls[i].Price < ls[j].Price })
	var groups [][]Level
	start := 0
	for i := 1; i <= len(ls); i++ {
		if i == len(ls) || ls[i].Price-ls[i-1].Price > c.ClusterATR*atr {
			if i > start {
				groups = append(groups, ls[start:i])
			}
			start = i
		}
	}
	var split func(g []Level) [][]Level
	split = func(g []Level) [][]Level {
		if len(g) < 2 || g[len(g)-1].Price-g[0].Price <= c.MaxWidthATR*atr {
			return [][]Level{g}
		}
		cut, gap := 1, -1.0
		for i := 1; i < len(g); i++ {
			if d := g[i].Price - g[i-1].Price; d > gap {
				cut, gap = i, d
			}
		}
		return append(split(g[:cut]), split(g[cut:])...)
	}
	var out []Zone
	for _, g := range groups {
		for _, s := range split(g) {
			z := Zone{Low: s[0].Price, High: s[len(s)-1].Price, Members: slices.Clone(s)}
			if w := c.MinWidthATR * atr; z.High-z.Low < w {
				m := z.Mid()
				z.Low, z.High = m-w/2, m+w/2
			}
			out = append(out, z)
		}
	}
	return out
}

// reactions walks bars past the zone. A visit starts when a bar's range
// touches it from one side and ends either as a reaction, a close at least
// move away on the side it came from, or as a break, a close beyond the far
// edge. However many bars a visit takes, it counts once.
func reactions(z Zone, bars []Bar, move float64) (times []time.Time, broken bool, brokenAt time.Time) {
	side, epSide := 0, 0
	for _, b := range bars {
		if epSide == 0 && side != 0 && b.Low <= z.High && b.High >= z.Low {
			epSide = side
		}
		switch {
		case epSide == 1 && b.Close < z.Low, epSide == -1 && b.Close > z.High:
			broken, brokenAt, epSide = true, b.Time, 0
		case epSide == 1 && b.Close >= z.High+move, epSide == -1 && b.Close <= z.Low-move:
			times = append(times, b.Time)
			broken, epSide = false, 0
		}
		if b.Close > z.High {
			side = 1
		} else if b.Close < z.Low {
			side = -1
		}
	}
	return times, broken, brokenAt
}

func days(d time.Duration) float64 { return d.Hours() / 24 }

// score fills z's components and score. profiles judge volume concentration;
// bars (1h, else daily) give reactions, and daily closes whether the zone is
// broken: an hourly close through a zone is too common to retire it.
func score(z *Zone, bars, daily []Bar, profiles []*Profile, atr float64, now time.Time, noVolume bool, c Config) {
	times, _, _ := reactions(*z, bars, c.ReactionATR*atr)
	_, z.Broken, z.BrokenAt = reactions(*z, daily, c.ReactionATR*atr)
	z.Reactions = len(times)
	recent := 0.0
	for _, t := range times {
		recent += math.Pow(0.5, days(now.Sub(t))/c.RecentHalflifeDays)
	}
	if n := len(times); n > 0 {
		z.LastReaction = times[n-1]
	}
	z.Touches = float64(min(z.Reactions, c.TouchesCap)) / float64(max(c.TouchesCap, 1))
	z.Recent = min(recent, 2) / 2

	z.Volume = 0
	for _, p := range profiles {
		if p != nil {
			z.Volume = max(z.Volume, p.Density(z.Low, z.High))
		}
	}

	sources := map[string]bool{}
	families := map[string]bool{}
	tfs := map[TF]bool{}
	proven := false
	z.Swing = 0
	newest := time.Time{}
	for _, m := range z.Members {
		if !sources[m.Source] {
			sources[m.Source] = true
			families[m.Method.family()] = true
		}
		if m.TF != "" {
			tf := m.TF
			if tf == TFM {
				tf = TFW
			}
			tfs[tf] = true
		}
		if m.Method == MSwing {
			if r := c.SwingATR[m.TF]; r > 0 {
				z.Swing = max(z.Swing, min(m.Weight/(2*r), 1)*c.TFWeight[m.TF])
			}
		}
		if m.Method == MPOC || m.Method == MHVN {
			proven = true
		}
		if m.Time.After(newest) {
			newest = m.Time
		}
	}
	z.Independent = len(sources)
	z.TFs = z.TFs[:0]
	for _, tf := range TFs {
		if tfs[tf] {
			z.TFs = append(z.TFs, tf)
		}
	}
	z.Confluence = 0.6*float64(len(z.TFs))/float64(len(TFs)) + 0.4*float64(min(len(families)-1, 3))/3

	ref := z.LastReaction
	if ref.IsZero() {
		ref = newest
	}
	z.Stale = c.StaleFloor
	if !ref.IsZero() {
		z.Stale = max(c.StaleFloor, math.Pow(0.5, max(days(now.Sub(ref)), 0)/c.StaleHalflifeDays))
	}

	w := c.Weights
	if noVolume {
		w.Volume = 0
	}
	sum := w.Touches + w.Volume + w.Swing + w.Recent + w.Confluence
	if sum <= 0 {
		return
	}
	s := 100 * (w.Touches*z.Touches + w.Volume*z.Volume + w.Swing*z.Swing + w.Recent*z.Recent + w.Confluence*z.Confluence) / sum
	s *= z.Stale
	if z.Reactions == 0 && !proven {
		s = min(s, c.UnprovenCap)
	}
	if z.Broken {
		// A fresh break retires the zone's old role; an old one has
		// usually flipped it, so the penalty fades with recent_halflife_days.
		fade := math.Pow(0.5, max(days(now.Sub(z.BrokenAt)), 0)/c.RecentHalflifeDays)
		s *= 1 - (1-c.BrokenFactor)*fade
	}
	z.Score = math.Round(s*10) / 10
}

// RoleAt is a zone's role against price.
func (z Zone) RoleAt(price float64) Role {
	switch {
	case price > z.High:
		return Support
	case price < z.Low:
		return Resistance
	}
	return Inside
}

// Build detects, clusters and scores in's zones, lowest first. ok is false
// when there is too little history.
func Build(in Input, c Config, now time.Time) (zones []Zone, atr float64, ok bool) {
	levels, atr, ok := Detect(in, c)
	if !ok {
		return nil, 0, false
	}
	zones = Cluster(levels, atr, c)
	bars := in.H1
	if len(bars) < 50 {
		bars = in.D
	}
	var profiles []*Profile
	if !in.NoVolume {
		profiles = []*Profile{
			NewProfile(in.D[max(0, len(in.D)-c.VPLookback[TFD]):], c.VPBinATR*atr),
			NewProfile(lastSessions(in.sess(), in.M15, c.VPLookback[TF4h]), c.VPBinATR*atr),
		}
	}
	for i := range zones {
		score(&zones[i], bars, in.D, profiles, atr, now, in.NoVolume, c)
		zones[i].Role = zones[i].RoleAt(in.Last)
	}
	return zones, atr, true
}
