package main

import (
	"testing"
	"time"

	"serene/internal/levels"
	"serene/internal/market"
)

func TestUSCandles(t *testing.T) {
	et := market.ET
	cb := &candleBuilder{sess: levels.US, tf: levels.TF15m}
	at := func(h, m, s int) time.Time { return time.Date(2026, 12, 14, h, m, s, 0, et) }
	cb.add(at(9, 30, 5), 100, 0)
	cb.add(at(9, 44, 59), 101, 0)
	done, ok := cb.add(at(9, 45, 0), 102, 0)
	if !ok || !done.Time.Equal(at(9, 30, 0)) || done.Close != 101 || done.High != 101 {
		t.Fatalf("first 15m candle %+v %v", done, ok)
	}
	// The last hour of a US session is 15:30–16:00.
	if s, e := levels.US.Bucket(at(15, 40, 0), time.Hour); !s.Equal(at(15, 30, 0)) || !e.Equal(at(16, 0, 0)) {
		t.Errorf("last hour %v–%v", s, e)
	}
}

func TestCompleted(t *testing.T) {
	et := market.ET
	at := func(h, m int) time.Time { return time.Date(2026, 12, 14, h, m, 0, 0, et) }
	bars := []levels.Bar{{Time: at(9, 30)}, {Time: at(9, 45)}, {Time: at(10, 0)}}
	if got := completed(bars, 15*time.Minute, at(10, 10)); len(got) != 2 {
		t.Errorf("kept %d bars, want 2 (10:00 is still open at 10:10)", len(got))
	}
	if got := completed(bars, 15*time.Minute, at(10, 15)); len(got) != 3 {
		t.Errorf("kept %d bars, want 3", len(got))
	}
}

func TestUSSymsIndicesFirst(t *testing.T) {
	syms := usSyms([]string{"MSFT", "QQQ", "AAPL", "SPY"})
	want := []string{"QQQ", "SPY", "AAPL", "MSFT"}
	for i, s := range syms {
		if s.Name != want[i] || s.Token != int64(i+1) || s.Index != (i < 2) {
			t.Errorf("%d: %+v", i, s)
		}
	}
}
