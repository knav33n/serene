package main

import (
	"slices"
	"testing"

	"serene/internal/market"
)

func waTestDay(t *testing.T, s string) market.Date {
	t.Helper()
	d, err := market.ParseDate(s)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestWaDate(t *testing.T) {
	today := waTestDay(t, "2026-12-18") // a Friday
	for label, want := range map[string]string{"Today": "2026-12-18", "Yesterday": "2026-12-17", "Wednesday": "2026-12-16",
		"Friday": "2026-12-11", "07/12/2026": "2026-12-07", "": "", "Loading": ""} {
		d, ok := waDate(label, today)
		if ok != (want != "") || ok && d.String() != want {
			t.Errorf("%q: %v %v, want %s", label, d, ok, want)
		}
	}
}

func TestWaWhen(t *testing.T) {
	today := waTestDay(t, "2026-12-18")
	at, from, ok := waWhen(waRow{Pre: "[15:31, 17/12/2026] A: B: ", Day: "Today", Time: "15:32"}, today)
	if !ok || from != "A: B" || at.Format("2006-01-02 15:04") != "2026-12-17 15:31" {
		t.Error("with text:", at, from, ok)
	}
	at, from, ok = waWhen(waRow{Day: "Yesterday", Time: "20:44", From: "P"}, today)
	if !ok || from != "P" || at.Format("2006-01-02 15:04") != "2026-12-17 20:44" {
		t.Error("bare picture:", at, from, ok)
	}
	if _, _, ok = waWhen(waRow{Time: "20:44"}, today); ok {
		t.Error("a picture without a divider has a date")
	}
}

func TestWaSeen(t *testing.T) {
	var s waSeen
	s.add([]waRow{{ID: "c", Kind: "post", Text: "long", More: true}, {ID: "d", Kind: "blank"}})
	s.add([]waRow{{ID: "a", Kind: "post", Day: "Today"}, {ID: "b", Kind: "notice"}, {ID: "c", Kind: "post", Day: "Today", Text: "longer"}, {ID: "d", Kind: "post", Text: "x"}})
	s.add([]waRow{{ID: "c", Kind: "blank"}})
	if !slices.Equal(s.order, []string{"a", "b", "c", "d"}) {
		t.Error("order", s.order)
	}
	if c := s.row["c"]; c.Text != "longer" || c.More || c.Day != "Today" || c.Kind != "post" {
		t.Error("c", c)
	}
	if s.row["d"].Text != "x" {
		t.Error("a blank row wasn't replaced")
	}
}

func TestWaMerge(t *testing.T) {
	at := waTestDay(t, "2026-12-18").At(10, 0)
	have := []waPost{{ID: "gone", Time: at}, {ID: "x", Time: at, Text: "buy", Files: []string{"f.jpg"}}}
	out := waMerge(have, []waPost{{ID: "x", Time: at, Text: "This message was deleted"}, {ID: "new", Time: at}})
	if len(out) != 3 || out[0].Was[0] != "buy" || out[0].Files[0] != "f.jpg" || out[1].ID != "new" || out[2].ID != "gone" {
		t.Errorf("%+v", out)
	}
}
