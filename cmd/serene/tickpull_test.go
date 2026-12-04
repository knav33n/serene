package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"serene/internal/market"
)

func TestExpiredTickFiles(t *testing.T) {
	dir, paper := t.TempDir(), t.TempDir()
	date := func(m time.Month, d int) market.Date { return market.Date{Year: 2026, Month: m, Day: d} }
	put := func(path, body string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	day := func(x tickIndex, d, exp market.Date, syms ...string) {
		st := tickDayState{Day: d, Index: x.Name, Expiry: exp}
		for _, s := range syms {
			st.Legs = append(st.Legs, tickLeg{Symbol: s})
		}
		if err := writeJSONFile(tickDayPath(paper, x, d), st); err != nil {
			t.Fatal(err)
		}
	}
	nifty, sensex, bank := tickIndices[0], tickIndices[1], tickIndices[2]
	d1 := date(time.December, 1)
	day(nifty, d1, date(time.December, 1), "NIFTY26D0125800CE")
	day(sensex, d1, date(time.December, 3), "SENSEX26D0384000CE")
	day(bank, d1, date(time.December, 29), "BANKNIFTY26DEC64000CE")
	for _, f := range []string{"NFO_NIFTY26D0125800CE.csv", "BFO_SENSEX26D0384000CE.csv", "NFO_BANKNIFTY26DEC64000CE.csv",
		"NSE_NIFTY_50.csv", "NFO_NIFTY26DECFUT.csv"} {
		put(filepath.Join(dir, d1.String(), f), f)
	}
	// A day with no day files moves with itself.
	put(filepath.Join(dir, "2026-11-26", "trades", "x.csv"), "x")
	put(filepath.Join(dir, "notaday", "y.csv"), "y")

	paths := func(now time.Time) []string {
		es, err := expiredTickFiles(dir, paper, now)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, e := range es {
			s := e.Path
			if e.Keep {
				s += " keep"
			}
			out = append(out, s)
		}
		return out
	}
	check := func(now time.Time, want ...string) {
		t.Helper()
		if got := strings.Join(paths(now), "|"); got != strings.Join(want, "|") {
			t.Errorf("%s:\n got %s\nwant %s", now, got, strings.Join(want, "|"))
		}
	}
	check(d1.At(15, 34), "2026-11-26/trades/x.csv")
	niftyDay := []string{"2026-11-26/trades/x.csv", "2026-12-01/NFO_NIFTY26D0125800CE.csv", "2026-12-01/NFO_NIFTY26DECFUT.csv",
		"2026-12-01/NSE_NIFTY_50.csv", "2026-12-01/contracts-BANKNIFTY.json keep", "2026-12-01/contracts-NIFTY.json keep",
		"2026-12-01/contracts-SENSEX.json keep"}
	check(d1.At(16, 0), niftyDay...)
	check(date(time.December, 3).At(15, 0), niftyDay...)
	check(date(time.December, 3).At(16, 0), "2026-11-26/trades/x.csv", "2026-12-01/BFO_SENSEX26D0384000CE.csv",
		"2026-12-01/NFO_NIFTY26D0125800CE.csv", "2026-12-01/NFO_NIFTY26DECFUT.csv", "2026-12-01/NSE_NIFTY_50.csv",
		"2026-12-01/contracts-BANKNIFTY.json keep", "2026-12-01/contracts-NIFTY.json keep", "2026-12-01/contracts-SENSEX.json keep")
	if n := len(paths(date(time.December, 30).At(9, 0))); n != 9 {
		t.Errorf("after BANKNIFTY's expiry: %d entries, want 9", n)
	}
}

func TestTickPackRoundTrip(t *testing.T) {
	dir, paper, dest := t.TempDir(), t.TempDir(), t.TempDir()
	d := market.Date{Year: 2026, Month: time.November, Day: 27}
	if err := writeJSONFile(tickDayPath(paper, tickIndices[0], d), tickDayState{Day: d, Expiry: d, Legs: []tickLeg{{Symbol: "NIFTY26D0125800CE"}}}); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"NFO_NIFTY26D0125800CE.csv", "trades/a.csv"} {
		p := filepath.Join(dir, d.String(), f)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(strings.Repeat(f, 100)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	es, err := expiredTickFiles(dir, paper, d.At(16, 0))
	if err != nil || len(es) != 3 {
		t.Fatalf("%v %+v", err, es)
	}
	stage := filepath.Join(dir+"-out", "run")
	os.MkdirAll(stage, 0o755)
	sum, err := packTicks(filepath.Join(stage, tickPackName), es)
	if err != nil {
		t.Fatal(err)
	}
	got, n, err := unpackTicks(filepath.Join(stage, tickPackName), dest)
	if err != nil || got != sum || n != 3 {
		t.Fatalf("unpack: %v %s %s %d", err, got, sum, n)
	}
	b, err := os.ReadFile(filepath.Join(dest, d.String(), "trades", "a.csv"))
	if err != nil || string(b) != strings.Repeat("trades/a.csv", 100) {
		t.Fatalf("unpacked %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(dest, d.String(), "contracts-NIFTY.json")); err != nil {
		t.Fatal(err)
	}
	if err := deleteStagedTicks(dir, stage, strings.Repeat("0", 64)); err == nil {
		t.Fatal("deleted with the wrong hash")
	}
	if err := deleteStagedTicks(dir, stage, sum); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, d.String())); !os.IsNotExist(err) {
		t.Errorf("day folder left: %v", err)
	}
	if _, err := os.Stat(tickDayPath(paper, tickIndices[0], d)); err != nil {
		t.Errorf("day file deleted: %v", err)
	}
}

func TestPresignS3Put(t *testing.T) {
	u := presignS3Put("AKID", "secret", "tok/en+=", "ap-south-1", "serene-1", "tickpull/a b.tgz",
		time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC), time.Hour)
	for _, want := range []string{"https://serene-1.s3.ap-south-1.amazonaws.com/tickpull/a%20b.tgz?",
		"X-Amz-Credential=AKID%2F20261204%2Fap-south-1%2Fs3%2Faws4_request", "X-Amz-Expires=3600",
		"X-Amz-Security-Token=tok%2Fen%2B%3D", "&X-Amz-Signature="} {
		if !strings.Contains(u, want) {
			t.Errorf("%s lacks %s", u, want)
		}
	}
}
