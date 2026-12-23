package depth

import (
	"testing"
	"time"
)

func TestFlowCVD(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	at := func(s int) time.Time { return t0.Add(time.Duration(s) * time.Second) }
	b := bk([][2]int64{{100, 50}}, [][2]int64{{110, 40}})
	var f Flow
	f.Update(b, 110, 1000, 105, at(0)) // the first volume has nothing to be compared with
	if got := f.CVD(at(0), time.Minute); got != 0 {
		t.Fatalf("first update: %d", got)
	}
	f.Update(b, 110, 1300, 105, at(1)) // +300 at the ask
	f.Update(b, 100, 1400, 105, at(2)) // −100 at the bid
	f.Update(b, 105, 1450, 105, at(3)) // −50 at the mid: the last side
	f.Update(b, 110, 1450, 106, at(4)) // no new volume
	if got := f.CVD(at(4), time.Minute); got != 150 {
		t.Fatalf("CVD %d, want 150", got)
	}
	if got := f.CVD(at(62), time.Minute); got != -150 {
		t.Fatalf("CVD after the buy left the window %d, want -150", got)
	}
	f.Update(b, 110, 9000, 107, at(30)) // a reconnect's lump isn't signed
	if got := f.CVD(at(30), time.Minute); got != 150 || f.VWAP != 107 {
		t.Fatalf("after a gap: CVD %d VWAP %v", got, f.VWAP)
	}
}

func TestMicroprice(t *testing.T) {
	b := bk([][2]int64{{100, 300}}, [][2]int64{{110, 100}})
	if b.Mid() != 105 || b.Microprice() != 107.5 {
		t.Fatalf("mid %v micro %v", b.Mid(), b.Microprice())
	}
	if (Book{}).Microprice() != 0 {
		t.Fatal("empty")
	}
}
