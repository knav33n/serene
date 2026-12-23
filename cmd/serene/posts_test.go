package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"serene/internal/market"
)

func TestPostsSession(t *testing.T) {
	at := func(d, h, m int) time.Time { return time.Date(2026, time.December, d, h, m, 0, 0, market.IST) }
	for _, c := range []struct {
		now  time.Time
		want int
	}{
		{at(23, 15, 45), 23},
		{at(23, 15, 44), 22},
		{at(24, 8, 0), 23},   // caught up the next morning
		{at(25, 15, 45), 24}, // Christmas, a Friday
		{at(27, 12, 0), 24},  // Sunday
	} {
		if got := postsSession(c.now); got != (market.Date{Year: 2026, Month: time.December, Day: c.want}) {
			t.Errorf("%s: %s, want the %d", c.now, got, c.want)
		}
	}
}

func TestPostsPullDoesOnlyWhatIsMissing(t *testing.T) {
	state := filepath.Join(t.TempDir(), "s", "state.json")
	day := market.Date{Year: 2026, Month: time.December, Day: 23}
	good, bad, broken := 0, 0, true
	src := []postsSource{
		{"bad", 3, func(context.Context, market.Date) error {
			bad++
			if broken {
				return errors.New("no")
			}
			return nil
		}},
		{"good", 1, func(context.Context, market.Date) error { good++; return nil }},
	}
	run := func(d market.Date, force bool) error {
		_, err := postsPull(context.Background(), src, state, d, force, 0)
		return err
	}
	if err := run(day, false); err == nil || bad != 3 || good != 1 {
		t.Fatalf("err %v, bad %d, good %d", err, bad, good)
	}
	broken = false
	if err := run(day, false); err != nil || bad != 4 || good != 1 {
		t.Fatalf("second run: err %v, bad %d, good %d", err, bad, good)
	}
	if err := run(day, false); err != nil || bad != 4 || good != 1 {
		t.Fatalf("nothing was missing: err %v, bad %d, good %d", err, bad, good)
	}
	if err := run(day.AddDays(1), false); err != nil || bad != 5 || good != 2 {
		t.Fatalf("next day: err %v, bad %d, good %d", err, bad, good)
	}
}

func TestPostsPullPassesAFewUnread(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state.json")
	day := market.Date{Year: 2026, Month: time.December, Day: 23}
	tries := 0
	src := []postsSource{{"wa", 3, func(context.Context, market.Date) error {
		tries++
		return errors.Join(fmt.Errorf("chat: %w", &waUnread{[]string{"x"}})) // as waFetch wraps it
	}}}
	warned, err := postsPull(context.Background(), src, state, day, false, 0)
	if err != nil || len(warned) != 1 || tries != 3 {
		t.Fatalf("err %v, warned %v, tries %d", err, warned, tries)
	}
	if warned, err = postsPull(context.Background(), src, state, day, false, 0); err != nil || len(warned) != 0 || tries != 3 {
		t.Fatalf("it wasn't marked pulled: err %v, warned %v, tries %d", err, warned, tries)
	}
}
