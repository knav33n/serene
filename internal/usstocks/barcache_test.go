package usstocks

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"serene/internal/alpaca"
)

// fakeBars serves 30-minute bars of AAA and BBB every half hour from t0,
// their prices scaled by *scale (an adjustment), counting the bars served.
func fakeBars(t0 time.Time, scale *float64, served *int) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		start, _ := time.Parse(time.RFC3339, q.Get("start"))
		end, _ := time.Parse(time.RFC3339, q.Get("end"))
		out := map[string][]alpaca.Bar{}
		for _, s := range strings.Split(q.Get("symbols"), ",") {
			for k := 0; k < 100; k++ {
				ts := t0.Add(time.Duration(k) * 30 * time.Minute)
				if ts.Before(start) || ts.After(end) {
					continue
				}
				p := (100 + float64(k)) * *scale
				out[s] = append(out[s], alpaca.Bar{T: ts, Open: p, High: p + 1, Low: p - 1, Close: p, Volume: 10})
				*served++
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"bars": out, "next_page_token": nil})
	}))
}

func TestBarCache(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 14, 30, 0, 0, time.UTC)
	scale, served := 1.0, 0
	srv := fakeBars(t0, &scale, &served)
	defer srv.Close()
	c := &BarCache{AC: &alpaca.Client{DataURL: srv.URL, HTTP: srv.Client()}, Dir: t.TempDir()}
	ctx := context.Background()
	syms := []string{"AAA", "BBB"}

	// First: 10 bars finished by t0+5h (the 10th, from 4h30, ends at 5h).
	got, err := c.Get(ctx, syms, "30Min", t0, t0.Add(5*time.Hour+10*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(got["AAA"]) != 10 || len(got["BBB"]) != 10 {
		t.Fatalf("first: %d %d bars, want 10 (the open 11th left out)", len(got["AAA"]), len(got["BBB"]))
	}
	// Update: only the newest cached bar again and what's new.
	served = 0
	got, err = c.Get(ctx, syms, "30Min", t0, t0.Add(7*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(got["AAA"]) != 14 || got["AAA"][13].Close != 113 {
		t.Fatalf("update: %d bars", len(got["AAA"]))
	}
	// Per symbol: the newest cached bar again, 4 new, and the open one at 7h.
	if served != 2*6 {
		t.Errorf("update served %d bars, want 12", served)
	}
	// An adjustment: every past price halves; both symbols are fetched afresh.
	scale, served = 0.5, 0
	got, err = c.Get(ctx, syms, "30Min", t0, t0.Add(7*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if got["AAA"][0].Close != 50 || len(got["AAA"]) != 14 || served != 2*2+2*15 { // the check (2 a symbol), then 15 afresh
		t.Errorf("after the adjustment: first close %v, %d bars, %d served", got["AAA"][0].Close, len(got["AAA"]), served)
	}
	// Trimmed to a later start.
	got, _ = c.Get(ctx, syms, "30Min", t0.Add(2*time.Hour), t0.Add(7*time.Hour))
	if len(got["BBB"]) != 10 || !got["BBB"][0].T.Equal(t0.Add(2*time.Hour)) {
		t.Errorf("trimmed: %d bars from %v", len(got["BBB"]), got["BBB"][0].T)
	}
}
