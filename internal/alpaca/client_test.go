package alpaca

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestBarsPagesAndBatches(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("APCA-API-KEY-ID") != "id" || r.Header.Get("APCA-API-SECRET-KEY") != "secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		q := r.URL.Query()
		if q.Get("feed") != "sip" || q.Get("adjustment") != "all" || q.Get("timeframe") != "1Day" {
			t.Errorf("query %v", q)
		}
		syms := strings.Split(q.Get("symbols"), ",")
		if len(syms) > batch {
			t.Errorf("%d symbols in one call", len(syms))
		}
		// Two pages per batch: the first symbol's bars, then the rest's.
		if q.Get("page_token") == "" {
			fmt.Fprintf(w, `{"bars":{%q:[{"t":"2026-12-10T05:00:00Z","o":1,"h":2,"l":0.5,"c":1.5,"v":100}]},"next_page_token":"p2"}`, syms[0])
			return
		}
		fmt.Fprintf(w, `{"bars":{%q:[{"t":"2026-12-11T05:00:00Z","o":1.5,"h":2,"l":1,"c":1.8,"v":50}]},"next_page_token":null}`, syms[len(syms)-1])
	}))
	defer srv.Close()
	c := &Client{KeyID: "id", Secret: "secret", DataURL: srv.URL, HTTP: srv.Client()}
	syms := make([]string, 250)
	for i := range syms {
		syms[i] = fmt.Sprintf("S%d", i)
	}
	out, err := c.Bars(context.Background(), BarsRequest{Symbols: syms, Timeframe: "1Day", Start: time.Now().Add(-48 * time.Hour), End: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 4 {
		t.Errorf("%d calls, want 4 (2 batches × 2 pages)", calls)
	}
	if len(out["S0"]) != 1 || len(out["S199"]) != 1 || len(out["S200"]) != 1 || len(out["S249"]) != 1 {
		t.Errorf("bars %v", out)
	}
	if b := out["S0"][0]; b.Close != 1.5 || b.Volume != 100 || !b.T.Equal(time.Date(2026, 12, 10, 5, 0, 0, 0, time.UTC)) {
		t.Errorf("bar %+v", b)
	}
}

func TestRetriesRateLimit(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("X-RateLimit-Reset", fmt.Sprint(time.Now().Unix()))
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, `[{"date":"2026-12-14","open":"09:30","close":"16:00"}]`)
	}))
	defer srv.Close()
	c := &Client{KeyID: "id", Secret: "s", TradeURL: srv.URL, HTTP: srv.Client()}
	days, err := c.Calendar(context.Background(), "2026-12-14", "2026-12-14")
	if err != nil || len(days) != 1 || calls != 2 {
		t.Fatalf("days %v err %v calls %d", days, err, calls)
	}
}

func TestClientErrorNotRetried(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"message":"subscription does not permit querying recent SIP data"}`)
	}))
	defer srv.Close()
	c := &Client{KeyID: "id", Secret: "s", DataURL: srv.URL, HTTP: srv.Client()}
	_, err := c.Snapshots(context.Background(), []string{"AAPL"}, SIP)
	if err == nil || calls != 1 || !strings.Contains(err.Error(), "403") {
		t.Fatalf("err %v calls %d", err, calls)
	}
}
