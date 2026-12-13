package usstocks

import (
	"bufio"
	"compress/gzip"
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"serene/internal/alpaca"
)

// BarCache keeps intraday bars on disk, one gzipped CSV per timeframe and
// symbol, so a build fetches only what is new: Alpaca pages intraday bars
// a few weeks of one symbol at a time, so a year of them for 250 symbols is
// thousands of calls, ~30 minutes on the free plan.
//
// Bars are adjusted for splits and dividends as of their fetch. Each update
// asks again for a symbol's newest cached bar; when Alpaca's copy of it
// differs, an adjustment has come since, and the symbol is fetched afresh.
type BarCache struct {
	AC   *alpaca.Client
	Dir  string                // data/us/bars
	Keep func(alpaca.Bar) bool // which bars to store, e.g. regular hours only
	Log  func(string, ...any)  // progress, may be nil
}

// Get returns each symbol's finished tf bars from start to end, oldest first,
// fetching what the cache lacks, saving the cache trimmed to start.
func (c *BarCache) Get(ctx context.Context, symbols []string, tf string, start, end time.Time) (map[string][]alpaca.Bar, error) {
	out := map[string][]alpaca.Bar{}
	var fresh []string
	byFrom := map[time.Time][]string{} // symbols by the time their update starts
	for _, s := range symbols {
		bs, err := c.load(tf, s)
		if err != nil {
			return nil, err
		}
		bs = trim(bs, start)
		if len(bs) == 0 || bs[0].T.After(start.Add(7*24*time.Hour)) {
			fresh = append(fresh, s)
			continue
		}
		out[s] = bs
		from := bs[len(bs)-1].T
		byFrom[from] = append(byFrom[from], s)
	}
	// Updates, from each symbol's newest bar (asked for again as the check).
	stale := 0
	for from, syms := range byFrom {
		if !from.Before(end) {
			continue
		}
		got, err := c.AC.Bars(ctx, alpaca.BarsRequest{Symbols: syms, Timeframe: tf, Start: from, End: end})
		if err != nil {
			return nil, err
		}
		for _, s := range syms {
			old, nb := out[s], c.keep(complete(got[s], tf, end))
			last := old[len(old)-1]
			switch {
			case len(nb) == 0: // nothing new
			case nb[0].T.Equal(last.T) && same(nb[0], last):
				out[s] = append(old[:len(old)-1], nb...)
			default:
				stale++
				fresh = append(fresh, s)
				delete(out, s)
			}
		}
	}
	if len(fresh) > 0 {
		if c.Log != nil {
			c.Log("%s: fetching %d symbols afresh (%d adjusted since)", tf, len(fresh), stale)
		}
		got, err := c.AC.Bars(ctx, alpaca.BarsRequest{Symbols: fresh, Timeframe: tf, Start: start, End: end})
		if err != nil {
			return nil, err
		}
		for _, s := range fresh {
			out[s] = c.keep(complete(got[s], tf, end))
		}
	}
	for _, s := range symbols {
		if err := c.save(tf, s, out[s]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// complete drops the bars still open at end, so the cache holds only
// finished ones.
func complete(bs []alpaca.Bar, tf string, end time.Time) []alpaca.Bar {
	d := tfDuration(tf)
	n := len(bs)
	for n > 0 && bs[n-1].T.Add(d).After(end) {
		n--
	}
	return bs[:n]
}

func tfDuration(tf string) time.Duration {
	for _, u := range []struct {
		suffix string
		d      time.Duration
	}{{"Min", time.Minute}, {"Hour", time.Hour}, {"Day", 24 * time.Hour}} {
		if n, err := strconv.Atoi(strings.TrimSuffix(tf, u.suffix)); err == nil && strings.HasSuffix(tf, u.suffix) {
			return time.Duration(n) * u.d
		}
	}
	return 0
}

func (c *BarCache) keep(bs []alpaca.Bar) []alpaca.Bar {
	if c.Keep == nil {
		return bs
	}
	out := bs[:0:0]
	for _, b := range bs {
		if c.Keep(b) {
			out = append(out, b)
		}
	}
	return out
}

// same reports whether two copies of a bar match to 0.01%.
func same(a, b alpaca.Bar) bool {
	near := func(x, y float64) bool { return math.Abs(x-y) <= 1e-4*math.Max(math.Abs(x), math.Abs(y)) }
	return near(a.Open, b.Open) && near(a.High, b.High) && near(a.Low, b.Low) && near(a.Close, b.Close)
}

func trim(bs []alpaca.Bar, start time.Time) []alpaca.Bar {
	i := 0
	for i < len(bs) && bs[i].T.Before(start) {
		i++
	}
	return bs[i:]
}

func (c *BarCache) path(tf, sym string) string {
	return filepath.Join(c.Dir, tf, sym+".csv.gz")
}

func (c *BarCache) load(tf, sym string) ([]alpaca.Bar, error) {
	f, err := os.Open(c.path(tf, sym))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, nil // a torn file: fetch afresh
	}
	var out []alpaca.Bar
	sc := bufio.NewScanner(zr)
	for sc.Scan() {
		p := strings.Split(sc.Text(), ",")
		if len(p) != 6 {
			return nil, nil
		}
		var v [6]float64
		for i, x := range p {
			if v[i], err = strconv.ParseFloat(x, 64); err != nil {
				return nil, nil
			}
		}
		out = append(out, alpaca.Bar{T: time.Unix(int64(v[0]), 0).UTC(), Open: v[1], High: v[2], Low: v[3], Close: v[4], Volume: v[5]})
	}
	if sc.Err() != nil {
		return nil, nil
	}
	return out, nil
}

func (c *BarCache) save(tf, sym string, bs []alpaca.Bar) error {
	path := c.path(tf, sym)
	if len(bs) == 0 {
		os.Remove(path)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".bars-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	zw := gzip.NewWriter(f)
	w := bufio.NewWriter(zw)
	g := func(x float64) string { return strconv.FormatFloat(x, 'g', -1, 64) }
	for _, b := range bs {
		fmt.Fprintf(w, "%d,%s,%s,%s,%s,%s\n", b.T.Unix(), g(b.Open), g(b.High), g(b.Low), g(b.Close), g(b.Volume))
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	if err := zw.Close(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
