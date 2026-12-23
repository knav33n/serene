package fyers

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"serene/internal/market"
)

// Limiters sharing a file stand in for processes: flock is per open file, so
// it holds between them here too.
func TestSharedBudgetHoldsAcrossLimiters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rate.json")
	var mu sync.Mutex
	clock := time.Date(2026, 12, 23, 9, 16, 0, 0, market.IST)
	var sent []time.Time
	own := Limits{Name: "job", PerSecond: 5, PerMinute: 20, PerDay: 1000}
	all := Limits{Name: "all", PerSecond: 5, PerMinute: 30}
	jobs := make([]*Limiter, 3)
	for i := range jobs {
		l, err := NewLimiter(own, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := l.ShareWith(path, all); err != nil {
			t.Fatal(err)
		}
		l.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
		l.sleep = func(_ context.Context, d time.Duration) error {
			mu.Lock()
			defer mu.Unlock()
			clock = clock.Add(d)
			return nil
		}
		jobs[i] = l
	}
	for range 30 { // the jobs take turns, as bursts that overlap do
		for _, l := range jobs {
			if err := l.Wait(context.Background(), false); err != nil {
				t.Fatal(err)
			}
			sent = append(sent, clock)
		}
	}
	for i := range sent {
		inSec, inMin := 0, 0
		for _, s := range sent[:i+1] {
			if sent[i].Sub(s) < time.Second {
				inSec++
			}
			if sent[i].Sub(s) < time.Minute {
				inMin++
			}
		}
		if inSec > all.PerSecond || inMin > all.PerMinute {
			t.Fatalf("request %d: %d in a second, %d in a minute", i, inSec, inMin)
		}
	}
}

func TestSharedBudgetConcurrent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rate.json")
	s := &share{path: path, limits: Limits{PerSecond: 7, PerMinute: 100}}
	at := time.Now()
	now := func() time.Time { return at }
	var wg sync.WaitGroup
	var mu sync.Mutex
	took := 0
	for range 40 {
		wg.Go(func() {
			w, err := s.take(now)
			if err != nil {
				t.Error(err)
			}
			if w == 0 {
				mu.Lock()
				took++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if took != 7 {
		t.Fatalf("%d taken in one instant, want 7", took)
	}
}

func TestSharedBudgetSurvivesABrokenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rate.json")
	if err := os.WriteFile(path, []byte(`["2026-12-`), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &share{path: path, limits: Limits{PerSecond: 1, PerMinute: 10}}
	at := time.Now()
	now := func() time.Time { return at }
	if w, err := s.take(now); w != 0 || err != nil {
		t.Fatalf("first: %v %v", w, err)
	}
	if w, err := s.take(now); w != time.Second || err != nil {
		t.Fatalf("second: %v %v", w, err)
	}
}
