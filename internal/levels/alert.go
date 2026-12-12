package levels

import (
	"time"
)

// Event is a price event at a zone.
type Event string

const (
	Approaching Event = "approaching" // within ApproachATR
	VeryNear    Event = "very_near"   // within NearATR
	Entered     Event = "entered"     // inside the zone
	Rejection   Event = "rejection"   // was inside, left by RejectATR on the side it came from
	Breakout    Event = "breakout"    // a completed candle closed above, having closed below
	Breakdown   Event = "breakdown"   // a completed candle closed below, having closed above
)

// Alert is one event.
type Alert struct {
	Time    time.Time
	Symbol  string
	Zone    Zone
	Event   Event
	Price   float64
	DistATR float64 // from the zone's nearest edge, 0 inside
	Role    Role    // the role the zone is playing in the event
}

// zoneState is one zone's alert state. Done marks events already sent in
// the current visit; it clears when price moves RearmATR away.
type zoneState struct {
	Side      int                 `json:"side"`      // +1 price last outside above, -1 below
	ConfSide  int                 `json:"conf_side"` // the same by the last completed candle's close
	InZone    bool                `json:"in_zone"`
	EntrySide int                 `json:"entry_side"`
	Done      map[Event]bool      `json:"done,omitempty"`
	Last      map[Event]time.Time `json:"last,omitempty"` // last sent, for the cooldown
}

// Tracker turns prices into alerts, each at most once per visit to a zone
// and never twice within the cooldown. It is saved as JSON between runs.
type Tracker struct {
	Day    string                `json:"day"`
	States map[string]*zoneState `json:"states"` // by symbol + "|" + zone ID
}

// NewTracker is an empty tracker for day.
func NewTracker(day string) *Tracker {
	return &Tracker{Day: day, States: map[string]*zoneState{}}
}

func key(sym, id string) string { return sym + "|" + id }

func sideOf(z Zone, p float64) int {
	switch {
	case p > z.High:
		return 1
	case p < z.Low:
		return -1
	}
	return 0
}

func distATR(z Zone, p, atr float64) float64 {
	switch {
	case p > z.High:
		return (p - z.High) / atr
	case p < z.Low:
		return (z.Low - p) / atr
	}
	return 0
}

func roleOfSide(s int) Role {
	if s > 0 {
		return Support
	}
	if s < 0 {
		return Resistance
	}
	return Inside
}

// Seed starts the state of a symbol's zones that have none from price
// without alerting, and forgets the states of zones it no longer has. A zone
// price is already near or in counts as told: only a fresh move alerts.
func (t *Tracker) Seed(sym string, zones []Zone, atr, price float64, c Config) {
	keep := map[string]bool{}
	for _, z := range zones {
		k := key(sym, z.ID)
		keep[k] = true
		if _, ok := t.States[k]; !ok {
			s := sideOf(z, price)
			st := &zoneState{Side: s, ConfSide: s, InZone: s == 0, Done: map[Event]bool{}, Last: map[Event]time.Time{}}
			d := distATR(z, price, atr)
			st.Done[Entered] = s == 0
			st.Done[Approaching] = d <= c.ApproachATR
			st.Done[VeryNear] = d <= c.NearATR
			t.States[k] = st
		}
	}
	prefix := sym + "|"
	for k := range t.States {
		if len(k) > len(prefix) && k[:len(prefix)] == prefix && !keep[k] {
			delete(t.States, k)
		}
	}
}

func (t *Tracker) state(sym string, z Zone) *zoneState {
	k := key(sym, z.ID)
	st := t.States[k]
	if st == nil {
		st = &zoneState{}
		t.States[k] = st
	}
	if st.Done == nil {
		st.Done = map[Event]bool{}
	}
	if st.Last == nil {
		st.Last = map[Event]time.Time{}
	}
	return st
}

// fire returns an alert unless it was sent in this visit or within the
// cooldown.
func (st *zoneState) fire(e Event, now time.Time, c Config, a Alert) []Alert {
	if st.Done[e] {
		return nil
	}
	st.Done[e] = true
	if last, ok := st.Last[e]; ok && now.Sub(last) < c.Cooldown {
		return nil
	}
	st.Last[e] = now
	a.Event, a.Time = e, now
	return []Alert{a}
}

// OnPrice judges a live price against a symbol's zones: approaching, very
// near, entered and rejection.
func (t *Tracker) OnPrice(sym string, zones []Zone, atr, price float64, now time.Time, c Config) []Alert {
	var out []Alert
	for _, z := range zones {
		st := t.state(sym, z)
		side, d := sideOf(z, price), distATR(z, price, atr)
		a := Alert{Symbol: sym, Zone: z, Price: price, DistATR: d}
		if side == 0 {
			if !st.InZone {
				st.InZone, st.EntrySide = true, st.Side
				a.Role = roleOfSide(st.EntrySide)
				out = append(out, st.fire(Entered, now, c, a)...)
			}
			continue
		}
		if d >= c.RearmATR {
			clear(st.Done)
			st.InZone = false
		}
		if st.InZone && st.EntrySide != 0 && side == st.EntrySide && d >= c.RejectATR {
			st.InZone = false
			a.Role = roleOfSide(side)
			out = append(out, st.fire(Rejection, now, c, a)...)
		}
		a.Role = roleOfSide(side)
		switch {
		case d <= c.NearATR:
			st.Done[Approaching] = true // very near says it
			out = append(out, st.fire(VeryNear, now, c, a)...)
		case d <= c.ApproachATR:
			out = append(out, st.fire(Approaching, now, c, a)...)
		}
		st.Side = side
	}
	return out
}

// OnClose judges a completed confirmation candle's close: a close on the
// other side of a zone from the last close outside it is a breakout or a
// breakdown. A move through a zone inside the candle is not.
func (t *Tracker) OnClose(sym string, zones []Zone, atr, close float64, now time.Time, c Config) []Alert {
	var out []Alert
	for _, z := range zones {
		st := t.state(sym, z)
		cs := sideOf(z, close)
		if cs == 0 {
			continue
		}
		a := Alert{Symbol: sym, Zone: z, Price: close, DistATR: distATR(z, close, atr)}
		switch {
		case st.ConfSide == -1 && cs == 1:
			st.InZone = false
			a.Role = Resistance
			out = append(out, st.fireBreak(Breakout, now, c, a)...)
		case st.ConfSide == 1 && cs == -1:
			st.InZone = false
			a.Role = Support
			out = append(out, st.fireBreak(Breakdown, now, c, a)...)
		}
		st.ConfSide = cs
	}
	return out
}

// fireBreak sends a break, each flip being its own event, unless one of the
// same kind went within the cooldown.
func (st *zoneState) fireBreak(e Event, now time.Time, c Config, a Alert) []Alert {
	if last, ok := st.Last[e]; ok && now.Sub(last) < c.Cooldown {
		return nil
	}
	st.Last[e] = now
	a.Event, a.Time = e, now
	return []Alert{a}
}
