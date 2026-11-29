package mcx

// CloudMomentum (aggressive) is a port of backtest101's bt_futures engine
// (futures/src/bt_futures/{bars,indicators,structure,engine}.py) with the
// settings of configs/strategies/cloud_momentum_gold_silver_aggressive.yaml:
// 60-minute candles anchored at 09:00, a vote of five readings (Heikin Ashi,
// EMA clouds, RSI12 and its 4/12-bar SMAs), 3-bar fractal swings, entry on the
// first close beyond the current swing in the trend's direction, and exits by
// a 3×ATR14 trailing stop, a close beyond the opposite swing, an EMA7/21 flip
// or the held contract reaching 7 days to expiry. Prices are float rupees, as
// in the Python, so the two agree to the paisa.

import (
	"fmt"
	"math"
	"sort"
	"time"

	"serene/internal/market"
)

// CMParams are the strategy's settings.
type CMParams struct {
	Minutes          int // candle length, anchored at 09:00
	MinDTE, ExitDTE  int // signal contract: ≥ MinDTE days left; held one exits at ≤ ExitDTE
	MergeDays        int // Fyers lists some contracts twice, a few days apart
	EMAFast, EMASlow [2]int
	RSILen           int
	SMAB, SMAC       int
	MinAgree         int // readings of 5
	SwingN           int
	Long, Short      bool
	TrailMult        float64
	ATRLen           int
}

// CloudMomAggressive is cloud_momentum_gold_silver_aggressive.yaml.
var CloudMomAggressive = CMParams{Minutes: 60, MinDTE: 30, ExitDTE: 7, MergeDays: 3,
	EMAFast: [2]int{7, 21}, EMASlow: [2]int{30, 74}, RSILen: 12, SMAB: 4, SMAC: 12,
	MinAgree: 3, SwingN: 3, Long: true, Short: true, TrailMult: 3, ATRLen: 14}

// CMCandle is one contract's candle. T is its start in IST.
type CMCandle struct {
	Key        string
	Expiry     market.Date
	Day        market.Date
	T          time.Time
	O, H, L, C float64
	Vol        int64
}

// CMResample turns minute bars into per-contract candles of minutes each,
// anchored at 09:00 and never spanning two days. Bars without volume and
// non-futures are dropped. The result is sorted by key, then time.
func CMResample(bars []market.Bar, minutes int) []CMCandle {
	type slot struct {
		key  string
		day  market.Date
		slot int
	}
	ms := make([]market.Bar, 0, len(bars))
	for _, b := range bars {
		if b.Volume <= 0 {
			continue
		}
		in, err := market.ParseKey(b.Key)
		if err != nil || in.Kind != market.KindFuture {
			continue
		}
		ms = append(ms, b)
	}
	sort.SliceStable(ms, func(i, j int) bool {
		if ms[i].Key != ms[j].Key {
			return ms[i].Key < ms[j].Key
		}
		return ms[i].Time.Before(ms[j].Time)
	})
	var out []CMCandle
	idx := map[slot]int{}
	for _, b := range ms {
		t := b.Time.In(market.IST)
		mod := t.Hour()*60 + t.Minute() - 9*60
		if mod < 0 {
			continue
		}
		d := market.DateOf(t)
		s := slot{b.Key, d, mod / minutes}
		o, h, l, c := b.Open.Rupees(), b.High.Rupees(), b.Low.Rupees(), b.Close.Rupees()
		if i, ok := idx[s]; ok {
			x := &out[i]
			x.H, x.L, x.C = math.Max(x.H, h), math.Min(x.L, l), c
			x.Vol += b.Volume
			continue
		}
		in, _ := market.ParseKey(b.Key)
		idx[s] = len(out)
		out = append(out, CMCandle{Key: b.Key, Expiry: in.Expiry, Day: d, T: d.At(9, 0).Add(time.Duration(s.slot*minutes) * time.Minute),
			O: o, H: h, L: l, C: c, Vol: b.Volume})
	}
	return out
}

// CMContracts is one commodity's candles by contract and its signal schedule.
type CMContracts struct {
	ByKey    map[string][]CMCandle
	Expiry   map[string]market.Date
	Schedule []CMDayKey // the signal contract of each trading day
}

// CMDayKey is a day's contract.
type CMDayKey struct {
	Day market.Date
	Key string
}

// NewCMContracts groups candles by contract, drops the lower-volume twin of
// a contract listed under two expiries within mergeDays, and builds the
// signal schedule.
func NewCMContracts(cs []CMCandle, p CMParams) *CMContracts {
	vol := map[string]int64{}
	exp := map[string]market.Date{}
	for _, c := range cs {
		vol[c.Key] += c.Vol
		exp[c.Key] = c.Expiry
	}
	keys := make([]string, 0, len(vol))
	for k := range vol {
		keys = append(keys, k)
	}
	sort.SliceStable(keys, func(i, j int) bool {
		if exp[keys[i]] != exp[keys[j]] {
			return exp[keys[i]].Before(exp[keys[j]])
		}
		return keys[i] < keys[j]
	})
	keep := map[string]bool{}
	var cluster []string
	flush := func() {
		best := cluster[0]
		for _, k := range cluster[1:] {
			if vol[k] > vol[best] {
				best = k
			}
		}
		keep[best] = true
		cluster = nil
	}
	for _, k := range keys {
		if len(cluster) > 0 && daysBetween(exp[k], exp[cluster[len(cluster)-1]]) > p.MergeDays {
			flush()
		}
		cluster = append(cluster, k)
	}
	if len(cluster) > 0 {
		flush()
	}
	out := &CMContracts{ByKey: map[string][]CMCandle{}, Expiry: map[string]market.Date{}}
	days := map[market.Date][]string{}
	for _, c := range cs {
		if !keep[c.Key] {
			continue
		}
		out.ByKey[c.Key] = append(out.ByKey[c.Key], c)
		out.Expiry[c.Key] = c.Expiry
		if l := days[c.Day]; !containsStr(l, c.Key) {
			days[c.Day] = append(l, c.Key)
		}
	}
	for k := range out.ByKey {
		sort.Slice(out.ByKey[k], func(i, j int) bool { return out.ByKey[k][i].T.Before(out.ByKey[k][j].T) })
	}
	dl := make([]market.Date, 0, len(days))
	for d := range days {
		dl = append(dl, d)
	}
	sort.Slice(dl, func(i, j int) bool { return dl[i].Before(dl[j]) })
	var floor market.Date
	for _, d := range dl {
		var best string
		for _, k := range days[d] {
			e := out.Expiry[k]
			if daysBetween(e, d) < p.MinDTE || e.Before(floor) {
				continue
			}
			if best == "" || e.Before(out.Expiry[best]) || (e == out.Expiry[best] && k < best) {
				best = k
			}
		}
		if best == "" {
			continue
		}
		floor = out.Expiry[best]
		out.Schedule = append(out.Schedule, CMDayKey{d, best})
	}
	return out
}

func containsStr(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// CMChain is a continuous, back-adjusted series: the newest contract keeps
// its real prices; Raw is the traded close of the contract in use.
type CMChain struct {
	T          []time.Time
	Day        []market.Date
	Key        []string
	Expiry     []market.Date
	O, H, L, C []float64
	Raw        []float64
}

func (c *CMChain) Len() int { return len(c.T) }

// Index is the candle starting at t, or -1.
func (c *CMChain) Index(t time.Time) int {
	i := sort.Search(len(c.T), func(i int) bool { return !c.T[i].Before(t) })
	if i < len(c.T) && c.T[i].Equal(t) {
		return i
	}
	return -1
}

// Chain follows the signal schedule. With hold set, it stays on that
// contract once the schedule reaches it, to the contract's last candle.
func (cs *CMContracts) Chain(hold string) *CMChain {
	sched := cs.Schedule
	if hold != "" {
		hx := cs.Expiry[hold]
		hb := cs.ByKey[hold]
		if len(hb) == 0 {
			return &CMChain{}
		}
		last := hb[len(hb)-1].Day
		var s2 []CMDayKey
		for _, dk := range sched {
			k := dk.Key
			if dateAfter(cs.Expiry[k], hx) {
				k = hold
			}
			if !dateAfter(dk.Day, last) {
				s2 = append(s2, CMDayKey{dk.Day, k})
			}
		}
		if len(s2) > 0 {
			have := map[market.Date]bool{}
			for _, dk := range s2 {
				have[dk.Day] = true
			}
			end := s2[len(s2)-1].Day
			for _, c := range hb {
				if !have[c.Day] && dateAfter(c.Day, end) {
					have[c.Day] = true
					s2 = append(s2, CMDayKey{c.Day, hold})
				}
			}
			sort.Slice(s2, func(i, j int) bool { return s2[i].Day.Before(s2[j].Day) })
		}
		sched = s2
	}
	ch := &CMChain{}
	for _, dk := range sched {
		bs := cs.ByKey[dk.Key]
		i := sort.Search(len(bs), func(i int) bool { return !bs[i].Day.Before(dk.Day) })
		for ; i < len(bs) && bs[i].Day == dk.Day; i++ {
			b := bs[i]
			ch.T = append(ch.T, b.T)
			ch.Day = append(ch.Day, b.Day)
			ch.Key = append(ch.Key, b.Key)
			ch.Expiry = append(ch.Expiry, b.Expiry)
			ch.O, ch.H, ch.L, ch.C, ch.Raw = append(ch.O, b.O), append(ch.H, b.H), append(ch.L, b.L), append(ch.C, b.C), append(ch.Raw, b.C)
		}
	}
	// Back-adjust: each roll's gap is added to every earlier candle.
	adj := make([]float64, len(ch.T))
	for j := 1; j < len(ch.T); j++ {
		if ch.Key[j] == ch.Key[j-1] {
			continue
		}
		gap := cs.rollGap(ch.Key[j-1], ch.Key[j], ch.T[j])
		for i := 0; i < j; i++ {
			adj[i] += gap
		}
	}
	for i := range adj {
		ch.O[i] += adj[i]
		ch.H[i] += adj[i]
		ch.L[i] += adj[i]
		ch.C[i] += adj[i]
	}
	return ch
}

// rollGap is new close − old close at their last common candle before the
// roll, else their first common candle after it.
func (cs *CMContracts) rollGap(old, new string, roll time.Time) float64 {
	a, b := cs.ByKey[old], cs.ByKey[new]
	bc := make(map[time.Time]float64, len(b))
	for _, x := range b {
		bc[x.T] = x.C
	}
	var before, after *float64
	for _, x := range a {
		c, ok := bc[x.T]
		if !ok {
			continue
		}
		g := c - x.C
		if x.T.Before(roll) {
			before = &g
		} else if after == nil {
			after = &g
		}
	}
	switch {
	case before != nil:
		return *before
	case after != nil:
		return *after
	}
	// No common candle: old's last close before the roll vs new's first at or after it.
	var la, fb float64
	for _, x := range a {
		if x.T.Before(roll) {
			la = x.C
		}
	}
	for _, x := range b {
		if !x.T.Before(roll) {
			fb = x.C
			break
		}
	}
	return fb - la
}

// CMFrame is a chain with everything a decision needs, per candle.
type CMFrame struct {
	Ch                 *CMChain
	HAOpen, HAClose    []float64
	E1, E2, E3, E4     []float64 // EMA 7, 21, 30, 74
	A, B, C            []float64 // RSI12 and its 4/12-bar SMAs
	ATR                []float64
	Reading            [][5]int8 // HA, clouds, A·B, A·C, B·C
	Trend              []int8
	SwHi, SwLo         []float64 // NaN when none yet
	BreakUp, BreakDown []bool
	p                  CMParams
}

// Analyse computes the indicators and structure on a chain.
func Analyse(ch *CMChain, p CMParams) *CMFrame {
	n := ch.Len()
	f := &CMFrame{Ch: ch, p: p}
	f.HAOpen, f.HAClose = make([]float64, n), make([]float64, n)
	hh, hl := make([]float64, n), make([]float64, n)
	for i := 0; i < n; i++ {
		f.HAClose[i] = (ch.O[i] + ch.H[i] + ch.L[i] + ch.C[i]) / 4
		if i == 0 {
			f.HAOpen[i] = (ch.O[i] + ch.C[i]) / 2
		} else {
			f.HAOpen[i] = (f.HAOpen[i-1] + f.HAClose[i-1]) / 2
		}
		hh[i] = math.Max(ch.H[i], math.Max(f.HAOpen[i], f.HAClose[i]))
		hl[i] = math.Min(ch.L[i], math.Min(f.HAOpen[i], f.HAClose[i]))
	}
	f.E1, f.E2 = cmEMA(ch.C, p.EMAFast[0]), cmEMA(ch.C, p.EMAFast[1])
	f.E3, f.E4 = cmEMA(ch.C, p.EMASlow[0]), cmEMA(ch.C, p.EMASlow[1])
	f.A = cmRSI(ch.C, p.RSILen)
	f.B, f.C = cmSMA(f.A, p.SMAB), cmSMA(f.A, p.SMAC)
	f.ATR = cmATR(ch.H, ch.L, ch.C, p.ATRLen)
	f.Reading = make([][5]int8, n)
	f.Trend = make([]int8, n)
	for i := 0; i < n; i++ {
		var r [5]int8
		switch {
		case f.HAClose[i] > f.HAOpen[i] && hl[i] >= f.HAOpen[i]:
			r[0] = 1
		case f.HAClose[i] < f.HAOpen[i] && hh[i] <= f.HAOpen[i]:
			r[0] = -1
		}
		fa, sl := cmSign(f.E1[i], f.E2[i]), cmSign(f.E3[i], f.E4[i])
		if fa == 1 && sl == 1 {
			r[1] = 1
		} else if fa == -1 && sl == -1 {
			r[1] = -1
		}
		r[2], r[3], r[4] = cmSign(f.A[i], f.B[i]), cmSign(f.A[i], f.C[i]), cmSign(f.B[i], f.C[i])
		f.Reading[i] = r
		bull, bear := 0, 0
		for _, v := range r {
			if v == 1 {
				bull++
			} else if v == -1 {
				bear++
			}
		}
		if bull >= p.MinAgree {
			f.Trend[i] = 1
		} else if bear >= p.MinAgree {
			f.Trend[i] = -1
		}
	}
	f.structure()
	return f
}

// structure is structure.build: fractal pivots processed in the order they
// become known (pivot i at candle i+n), same-side pivots collapsed into the
// more extreme one, and each swing broken at most once.
func (f *CMFrame) structure() {
	ch, n := f.Ch, f.p.SwingN
	m := ch.Len()
	type piv struct {
		i     int
		high  bool
		price float64
	}
	byCI := map[int][]piv{}
	for i := n; i < m-n; i++ {
		hi, lo := ch.H[i], ch.L[i]
		ph, pl := true, true
		for j := i - n; j < i; j++ {
			ph = ph && ch.H[j] < hi
			pl = pl && ch.L[j] > lo
		}
		for j := i + 1; j <= i+n; j++ {
			ph = ph && ch.H[j] <= hi
			pl = pl && ch.L[j] >= lo
		}
		if ph {
			byCI[i+n] = append(byCI[i+n], piv{i, true, hi})
		}
		if pl {
			byCI[i+n] = append(byCI[i+n], piv{i, false, lo})
		}
	}
	type swing struct {
		high  bool
		ci    int
		price float64
	}
	var kept []swing
	var curHi, curLo *swing
	hiBroken, loBroken := false, false
	f.SwHi, f.SwLo = make([]float64, m), make([]float64, m)
	f.BreakUp, f.BreakDown = make([]bool, m), make([]bool, m)
	for t := 0; t < m; t++ {
		for _, p := range byCI[t] {
			s := swing{p.high, t, p.price}
			if k := len(kept); k > 0 && kept[k-1].high == p.high {
				last := kept[k-1]
				more := p.price > last.price
				if !p.high {
					more = p.price < last.price
				}
				if !more {
					continue
				}
				kept[k-1] = s
			} else {
				kept = append(kept, s)
			}
			sc := s
			if p.high {
				curHi, hiBroken = &sc, false
			} else {
				curLo, loBroken = &sc, false
			}
		}
		f.SwHi[t], f.SwLo[t] = math.NaN(), math.NaN()
		if curHi != nil {
			f.SwHi[t] = curHi.price
			if !hiBroken && curHi.ci < t && ch.C[t] > curHi.price {
				hiBroken, f.BreakUp[t] = true, true
			}
		}
		if curLo != nil {
			f.SwLo[t] = curLo.price
			if !loBroken && curLo.ci < t && ch.C[t] < curLo.price {
				loBroken, f.BreakDown[t] = true, true
			}
		}
	}
}

// EntryAt is the entry candle j signals: +1 long, −1 short, 0 none.
func (f *CMFrame) EntryAt(j int) int {
	switch tr := f.Trend[j]; {
	case tr == 1 && f.p.Long && f.BreakUp[j]:
		return 1
	case tr == -1 && f.p.Short && f.BreakDown[j]:
		return -1
	}
	return 0
}

// ExitAt is the close-based exit on candle k of a position of side d held in
// a contract expiring exp, or "".
func (f *CMFrame) ExitAt(k, d int, exp market.Date) string {
	c := f.Ch.C[k]
	lvl := f.SwHi[k]
	if d > 0 {
		lvl = f.SwLo[k]
	}
	if !math.IsNaN(lvl) && (d > 0 && c < lvl || d < 0 && c > lvl) {
		return "structure"
	}
	if k > 0 {
		prev, now := sgn(f.E1[k-1]-f.E2[k-1]), sgn(f.E1[k]-f.E2[k])
		if d > 0 && prev > 0 && now < 0 || d < 0 && prev < 0 && now > 0 {
			return "cloud_flip"
		}
	}
	if daysBetween(exp, f.Ch.Day[k]) <= f.p.ExitDTE {
		return "roll"
	}
	return ""
}

// Stop is the trailing stop for candle k+1 of a side-d position entered at
// the close of candle k0, using candles through k: best − d × mult × ATR,
// tightening only. NaN while ATR is undefined.
func (f *CMFrame) Stop(k0, k, d int) float64 {
	ext, lvl := f.Ch.C[k0], math.NaN()
	upd := func(i int) {
		dist := f.p.TrailMult * f.ATR[i]
		if math.IsNaN(dist) {
			return
		}
		nv := ext - float64(d)*dist
		switch {
		case math.IsNaN(lvl):
			lvl = nv
		case d > 0:
			lvl = math.Max(lvl, nv)
		default:
			lvl = math.Min(lvl, nv)
		}
	}
	for i := k0 + 1; i <= k; i++ {
		upd(i - 1)
		if d > 0 {
			ext = math.Max(ext, f.Ch.H[i])
		} else {
			ext = math.Min(ext, f.Ch.L[i])
		}
	}
	upd(k)
	return lvl
}

func sgn(x float64) int {
	switch {
	case x > 0:
		return 1
	case x < 0:
		return -1
	}
	return 0 // also NaN
}

func cmSign(a, b float64) int8 { return int8(sgn(a - b)) }

func nanSlice(n int) []float64 {
	s := make([]float64, n)
	for i := range s {
		s[i] = math.NaN()
	}
	return s
}

func cmEMA(x []float64, n int) []float64 {
	out := nanSlice(len(x))
	if len(x) < n {
		return out
	}
	a := 2.0 / float64(n+1)
	v := 0.0
	for _, y := range x[:n] {
		v += y
	}
	v /= float64(n)
	out[n-1] = v
	for i := n; i < len(x); i++ {
		v = a*x[i] + (1-a)*v
		out[i] = v
	}
	return out
}

func firstDefined(x []float64) int {
	for i, v := range x {
		if !math.IsNaN(v) {
			return i
		}
	}
	return -1
}

func cmSMA(x []float64, n int) []float64 {
	out := nanSlice(len(x))
	s := firstDefined(x)
	if s < 0 || len(x)-s < n {
		return out
	}
	// cumulative sums as numpy does, so values match to the last bit
	c := make([]float64, len(x)-s+1)
	for i, v := range x[s:] {
		c[i+1] = c[i] + v
	}
	for i := n; i < len(c); i++ {
		out[s+i-1] = (c[i] - c[i-n]) / float64(n)
	}
	return out
}

func cmRMA(x []float64, n int) []float64 {
	out := nanSlice(len(x))
	s := firstDefined(x)
	if s < 0 || len(x)-s < n {
		return out
	}
	v := 0.0
	for _, y := range x[s : s+n] {
		v += y
	}
	v /= float64(n)
	out[s+n-1] = v
	for i := s + n; i < len(x); i++ {
		v = (v*float64(n-1) + x[i]) / float64(n)
		out[i] = v
	}
	return out
}

func cmRSI(c []float64, n int) []float64 {
	up, dn := nanSlice(len(c)), nanSlice(len(c))
	for i := 1; i < len(c); i++ {
		ch := c[i] - c[i-1]
		up[i], dn[i] = math.Max(ch, 0), math.Max(-ch, 0)
	}
	u, d := cmRMA(up, n), cmRMA(dn, n)
	out := nanSlice(len(c))
	for i := range c {
		switch {
		case math.IsNaN(u[i]) || math.IsNaN(d[i]):
		case d[i] == 0:
			out[i] = 100
		case u[i] == 0:
			out[i] = 0
		default:
			out[i] = 100 - 100/(1+u[i]/d[i])
		}
	}
	return out
}

func cmATR(h, l, c []float64, n int) []float64 {
	tr := make([]float64, len(h))
	for i := range h {
		if i == 0 {
			tr[i] = h[i] - l[i]
			continue
		}
		tr[i] = math.Max(h[i]-l[i], math.Max(math.Abs(h[i]-c[i-1]), math.Abs(l[i]-c[i-1])))
	}
	return cmRMA(tr, n)
}

// CMTrade is a simulated trade.
type CMTrade struct {
	Side          int
	Key           string
	Expiry        market.Date
	EntryT, ExitT time.Time // candle starts
	Entry, Exit   float64   // after slippage
	Reason        string    // trail, structure, cloud_flip, roll, end
	Bars          int
	Gross         float64 // per lot
	SwingAtEntry  float64
}

// SimulateCM is engine.run_symbol: trades whose entry day is in [from, to],
// slip rupees against every fill, mult rupees per rupee move for one lot.
func SimulateCM(cs *CMContracts, p CMParams, from, to market.Date, slip float64, mult int64) []CMTrade {
	sig := Analyse(cs.Chain(""), p)
	held := map[string]*CMFrame{}
	var out []CMTrade
	j := sort.Search(sig.Ch.Len(), func(i int) bool { return !sig.Ch.Day[i].Before(from) })
	for j < sig.Ch.Len() {
		if dateAfter(sig.Ch.Day[j], to) {
			break
		}
		d := sig.EntryAt(j)
		if d == 0 {
			j++
			continue
		}
		key := sig.Ch.Key[j]
		exp := sig.Ch.Expiry[j]
		f := held[key]
		if f == nil {
			f = Analyse(cs.Chain(key), p)
			held[key] = f
		}
		k := f.Ch.Index(sig.Ch.T[j])
		if k < 0 || f.Ch.Key[k] != key {
			panic(fmt.Sprintf("held chain %s lacks %s", key, sig.Ch.T[j]))
		}
		tr := CMTrade{Side: d, Key: key, Expiry: exp, EntryT: f.Ch.T[k], Entry: f.Ch.Raw[k] + float64(d)*slip}
		if d > 0 {
			tr.SwingAtEntry = f.SwLo[k]
		} else {
			tr.SwingAtEntry = f.SwHi[k]
		}
		ext, lvl := f.Ch.C[k], math.NaN()
		x, fill := -1, math.NaN()
		for k2 := k + 1; k2 < f.Ch.Len(); k2++ {
			if dateAfter(f.Ch.Day[k2], to) {
				tr.Reason, x = "end", k2-1
				break
			}
			if dist := p.TrailMult * f.ATR[k2-1]; !math.IsNaN(dist) {
				nv := ext - float64(d)*dist
				switch {
				case math.IsNaN(lvl):
					lvl = nv
				case d > 0:
					lvl = math.Max(lvl, nv)
				default:
					lvl = math.Min(lvl, nv)
				}
			}
			worst := f.Ch.L[k2]
			if d < 0 {
				worst = f.Ch.H[k2]
			}
			if !math.IsNaN(lvl) && (d > 0 && worst <= lvl || d < 0 && worst >= lvl) {
				o := f.Ch.O[k2]
				if d > 0 {
					fill = math.Min(o, lvl)
				} else {
					fill = math.Max(o, lvl)
				}
				tr.Reason, x = "trail", k2
				break
			}
			if r := f.ExitAt(k2, d, exp); r != "" {
				tr.Reason, x = r, k2
				break
			}
			if d > 0 {
				ext = math.Max(ext, f.Ch.H[k2])
			} else {
				ext = math.Min(ext, f.Ch.L[k2])
			}
		}
		if x < 0 {
			tr.Reason, x = "end", f.Ch.Len()-1
		}
		px := f.Ch.Raw[x]
		if !math.IsNaN(fill) {
			px = fill
		}
		tr.Exit = px - float64(d)*slip
		tr.ExitT = f.Ch.T[x]
		tr.Bars = x - k
		tr.Gross = (tr.Exit - tr.Entry) * float64(d) * float64(mult)
		out = append(out, tr)
		et := tr.ExitT
		j = sort.Search(sig.Ch.Len(), func(i int) bool { return sig.Ch.T[i].After(et) })
	}
	return out
}

// daysBetween is a − b in calendar days.
func daysBetween(a, b market.Date) int {
	return int(math.Round(a.At(12, 0).Sub(b.At(12, 0)).Hours() / 24))
}

func dateAfter(a, b market.Date) bool { return b.Before(a) }
