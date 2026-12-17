package main

import (
	"strings"
	"testing"
	"time"

	"serene/internal/market"
)

// wetrade1215 is 2026-12-15 as logged by hand in ~/INSIGHTS/wetrade.
func wetrade1215() *wetradeRead {
	s := func(sold, hedge float64, right, in, out string, a, b, c, d float64) wetradeSpread {
		return wetradeSpread{Expiry: "2026-12-22", Sold: sold, Hedge: &hedge, Right: right, Lots: 10, In: in, Out: &out,
			SoldAt: &a, HedgeAt: &b, SoldExit: &c, HedgeExit: &d, Note: "x"}
	}
	return &wetradeRead{LotSize: 65, Realised: new(-11310.0), Spreads: []wetradeSpread{
		s(26050, 26450, "CE", "09:21", "09:50", 201.40, 58.45, 151.05, 42.80),
		s(26050, 25650, "PE", "09:21", "09:50", 199.20, 64.30, 278.90, 102.35),
		s(25900, 26300, "CE", "09:50", "12:33", 220.05, 70.85, 230.95, 72.20),
		s(25950, 25550, "PE", "12:33", "15:10", 192.50, 59.10, 187.20, 52.90),
	}}
}

func TestWetradeBooked(t *testing.T) {
	day := market.Date{Year: 2026, Month: 12, Day: 15}
	r := wetrade1215()
	if err := r.check(day); err != nil {
		t.Fatal(err)
	}
	if sum, problem := r.booked(); sum != -11310 || problem != "" {
		t.Errorf("booked %.2f, %q", sum, problem)
	}
	if text := wetradeText(day, r); !strings.Contains(text, "matches their screen") {
		t.Error(text)
	}
	rows := wetradeRows(day, r, 5)
	if len(rows) != 5 || rows[3][0] != "2026-12-15-4" || rows[3][11] != -11310.0 || rows[0][11] != "" || rows[4][2] != "" {
		t.Errorf("rows %v", rows)
	}
	for _, row := range rows {
		if len(row) != len(wetradeHeader) {
			t.Errorf("row of %d cells", len(row))
		}
	}

	// A misread digit shows up against their total.
	r.Spreads[2].SoldExit = new(280.95)
	if _, problem := r.booked(); !strings.Contains(problem, "their screen says") {
		t.Errorf("problem %q", problem)
	}
	if note := wetradeRows(day, r, 0)[3][12].(string); !strings.Contains(note, "CHECK") {
		t.Errorf("note %q", note)
	}
	r.Spreads[2].SoldExit = nil
	if _, problem := r.booked(); !strings.Contains(problem, "without every price") {
		t.Errorf("problem %q", problem)
	}
}

func TestWetradeCheck(t *testing.T) {
	day := market.Date{Year: 2026, Month: 12, Day: 15}
	for name, f := range map[string]func(*wetradeRead){
		"wrong side hedge": func(r *wetradeRead) { r.Spreads[0].Hedge = new(25650.0) },
		"past expiry":      func(r *wetradeRead) { r.Spreads[0].Expiry = "2026-12-08" },
		"exit first":       func(r *wetradeRead) { r.Spreads[0].Out = new("09:00") },
		"no lots":          func(r *wetradeRead) { r.Spreads[0].Lots = 0 },
		"no lot size":      func(r *wetradeRead) { r.LotSize = 0 },
	} {
		r := wetrade1215()
		if f(r); r.check(day) == nil {
			t.Errorf("%s passed", name)
		}
	}
}

func TestMergePosts(t *testing.T) {
	at := time.Date(2026, 12, 15, 9, 21, 0, 0, market.IST)
	first := []tgPost{{ID: 1, Time: at, Text: "First trade"}, {ID: 2, Time: at, File: "2.jpg"}}
	have, changed := mergePosts(nil, first)
	if !changed || len(have) != 2 {
		t.Fatal(have, changed)
	}
	if _, changed = mergePosts(have, first); changed {
		t.Error("the same posts changed")
	}
	have, changed = mergePosts(have, []tgPost{{ID: 1, Time: at, Text: "First trade 26050"}, {ID: 3, Time: at, Text: "Exited"}})
	if !changed || len(have) != 3 || have[0].Text != "First trade 26050" || len(have[0].Was) != 1 || !have[1].Deleted || have[1].File != "2.jpg" {
		t.Errorf("%+v", have)
	}
	if _, changed = mergePosts(have, []tgPost{{ID: 1, Text: "First trade 26050"}, {ID: 3, Text: "Exited"}}); changed {
		t.Error("a deleted post changes it every poll")
	}
}

func TestTgFind(t *testing.T) {
	chats := []tgChat{{ID: 1, Title: "We trade", Kind: "group"}, {ID: 2, Title: "We Trade ", Kind: "channel"}, {ID: 3, Title: "X", Kind: "group"}, {ID: 4, Title: "X", Kind: "group"}}
	if c, err := tgFind(chats, "We trade"); err != nil || c.ID != 2 {
		t.Error(c, err)
	}
	if c, err := tgFind(chats, "1"); err != nil || c.ID != 1 {
		t.Error(c, err)
	}
	for _, s := range []string{"X", "Y"} {
		if _, err := tgFind(chats, s); err == nil {
			t.Error(s, "found")
		}
	}
}
