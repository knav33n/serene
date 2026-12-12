package levels

import (
	"math"
	"slices"
)

// Profile is volume by price: each bar's volume spread evenly over the bins
// its range covers.
type Profile struct {
	Lo, Bin float64 // bin i covers [Lo+i·Bin, Lo+(i+1)·Bin)
	Vol     []float64
}

// NewProfile builds a profile of bars with bins of size bin; nil when there
// is no volume.
func NewProfile(bars []Bar, bin float64) *Profile {
	if len(bars) == 0 || bin <= 0 {
		return nil
	}
	lo, hi := math.Inf(1), math.Inf(-1)
	total := 0.0
	for _, b := range bars {
		lo, hi = min(lo, b.Low), max(hi, b.High)
		total += b.Volume
	}
	if total <= 0 || hi <= lo {
		return nil
	}
	p := &Profile{Lo: lo, Bin: bin, Vol: make([]float64, int((hi-lo)/bin)+1)}
	for _, b := range bars {
		if b.Volume <= 0 {
			continue
		}
		i, j := p.index(b.Low), p.index(b.High)
		per := b.Volume / float64(j-i+1)
		for k := i; k <= j; k++ {
			p.Vol[k] += per
		}
	}
	return p
}

func (p *Profile) index(price float64) int {
	return min(max(int((price-p.Lo)/p.Bin), 0), len(p.Vol)-1)
}

// Mid is bin i's middle price.
func (p *Profile) Mid(i int) float64 { return p.Lo + (float64(i)+0.5)*p.Bin }

func (p *Profile) poc() int {
	best := 0
	for i, v := range p.Vol {
		if v > p.Vol[best] {
			best = i
		}
	}
	return best
}

// POC is the price with the most volume.
func (p *Profile) POC() float64 { return p.Mid(p.poc()) }

// Share is the volume at price as a share of the POC's.
func (p *Profile) Share(price float64) float64 {
	if peak := p.Vol[p.poc()]; peak > 0 {
		return p.Vol[p.index(price)] / peak
	}
	return 0
}

// ValueArea grows out from the POC, a bin at a time towards the busier side,
// until it holds frac of the volume, and returns its high and low.
func (p *Profile) ValueArea(frac float64) (high, low float64) {
	total := 0.0
	for _, v := range p.Vol {
		total += v
	}
	i, j := p.poc(), p.poc()
	sum := p.Vol[i]
	for sum < frac*total && (i > 0 || j < len(p.Vol)-1) {
		up, down := -1.0, -1.0
		if j < len(p.Vol)-1 {
			up = p.Vol[j+1]
		}
		if i > 0 {
			down = p.Vol[i-1]
		}
		if up >= down {
			j++
			sum += up
		} else {
			i--
			sum += down
		}
	}
	return p.Mid(j), p.Mid(i)
}

// HVNs are the local peaks of the profile, smoothed over 3 bins, that beat
// the median non-empty bin by mult.
func (p *Profile) HVNs(mult float64) []float64 {
	n := len(p.Vol)
	s := make([]float64, n)
	var nz []float64
	for i := range p.Vol {
		a, b := max(i-1, 0), min(i+1, n-1)
		sum := 0.0
		for k := a; k <= b; k++ {
			sum += p.Vol[k]
		}
		s[i] = sum / float64(b-a+1)
		if p.Vol[i] > 0 {
			nz = append(nz, p.Vol[i])
		}
	}
	if len(nz) == 0 {
		return nil
	}
	slices.Sort(nz)
	med := nz[len(nz)/2]
	var out []float64
	for i := range s {
		if s[i] < mult*med {
			continue
		}
		if (i == 0 || s[i] > s[i-1]) && (i == n-1 || s[i] >= s[i+1]) {
			out = append(out, p.Mid(i))
		}
	}
	return out
}

// Density is the zone [lo, hi]'s average volume per bin as a percentile of
// all non-empty bins, 0–1.
func (p *Profile) Density(lo, hi float64) float64 {
	i, j := p.index(lo), p.index(hi)
	if hi < p.Lo || lo > p.Lo+float64(len(p.Vol))*p.Bin {
		return 0
	}
	sum := 0.0
	for k := i; k <= j; k++ {
		sum += p.Vol[k]
	}
	d := sum / float64(j-i+1)
	below, n := 0, 0
	for _, v := range p.Vol {
		if v <= 0 {
			continue
		}
		n++
		if v <= d {
			below++
		}
	}
	if n == 0 {
		return 0
	}
	return float64(below) / float64(n)
}
