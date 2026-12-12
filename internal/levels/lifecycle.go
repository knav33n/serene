package levels

import (
	"fmt"
	"math"
	"sort"
)

// ChangeKind is what happened to a zone between two builds.
type ChangeKind string

const (
	New         ChangeKind = "new"         // a significant zone that wasn't there
	Changed     ChangeKind = "changed"     // its score or place moved a lot
	Invalidated ChangeKind = "invalidated" // price closed through it
	Dropped     ChangeKind = "dropped"     // a significant zone that is gone
)

// Change is one zone's change. Old is nil for New, Cur for Dropped.
type Change struct {
	Kind     ChangeKind
	Old, Cur *Zone
}

// Match carries IDs from prev to the cur zones that overlap them, or whose
// middles are within ChangeMoveATR, one to one, gives the rest new IDs, and
// lists the changes worth telling: those of zones scoring AlertMinScore or
// more, before or after.
func Match(prev, cur []Zone, atr float64, c Config) []Change {
	type pair struct {
		i, j int
		d    float64
	}
	var pairs []pair
	for i, p := range prev {
		for j, z := range cur {
			d := math.Abs(p.Mid() - z.Mid())
			if (p.Low <= z.High && z.Low <= p.High) || d <= c.ChangeMoveATR*atr {
				pairs = append(pairs, pair{i, j, d})
			}
		}
	}
	sort.SliceStable(pairs, func(a, b int) bool { return pairs[a].d < pairs[b].d })
	usedP, usedC := map[int]bool{}, map[int]bool{}
	ids := map[string]bool{}
	var changes []Change
	sig := func(z Zone) bool { return z.Score >= c.AlertMinScore }
	for _, p := range pairs {
		if usedP[p.i] || usedC[p.j] {
			continue
		}
		usedP[p.i], usedC[p.j] = true, true
		old, z := &prev[p.i], &cur[p.j]
		z.ID = old.ID
		ids[z.ID] = true
		switch {
		case z.Broken && !old.Broken && sig(*old):
			changes = append(changes, Change{Invalidated, old, z})
		case (sig(*old) || sig(*z)) &&
			(math.Abs(z.Score-old.Score) >= c.ChangeScore || p.d > c.ChangeMoveATR*atr):
			changes = append(changes, Change{Changed, old, z})
		}
	}
	for _, p := range prev {
		ids[p.ID] = true
	}
	for j := range cur {
		if usedC[j] {
			continue
		}
		z := &cur[j]
		z.ID = fmt.Sprintf("%.2f", z.Mid())
		for k := 2; ids[z.ID]; k++ {
			z.ID = fmt.Sprintf("%.2f-%d", z.Mid(), k)
		}
		ids[z.ID] = true
		if sig(*z) && len(prev) > 0 {
			changes = append(changes, Change{New, nil, z})
		}
	}
	for i := range prev {
		if !usedP[i] && sig(prev[i]) {
			changes = append(changes, Change{Dropped, &prev[i], nil})
		}
	}
	return changes
}

// Near reports whether a change's zone, before or after, is within
// ChangeRangeATR of price.
func (ch Change) Near(price, atr float64, c Config) bool {
	for _, z := range []*Zone{ch.Old, ch.Cur} {
		if z != nil && distATR(*z, price, atr) <= c.ChangeRangeATR {
			return true
		}
	}
	return false
}
