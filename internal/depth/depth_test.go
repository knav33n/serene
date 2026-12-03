package depth

import "testing"

func bk(bids, asks [][2]int64) Book {
	var b Book
	for _, l := range bids {
		b.Bids = append(b.Bids, Level{Price: l[0], Qty: l[1]})
	}
	for _, l := range asks {
		b.Asks = append(b.Asks, Level{Price: l[0], Qty: l[1]})
	}
	return b
}

func TestOBI(t *testing.T) {
	b := bk([][2]int64{{100, 300}, {95, 100}}, [][2]int64{{105, 100}, {110, 100}})
	if got, want := b.OBI(0), 200.0/600.0; got != want {
		t.Fatalf("OBI all = %v, want %v", got, want)
	}
	if got, want := b.OBI(1), 200.0/400.0; got != want {
		t.Fatalf("OBI top1 = %v, want %v", got, want)
	}
	if b.Spread() != 5 || !b.Valid() {
		t.Fatalf("spread %d valid %v", b.Spread(), b.Valid())
	}
	if (Book{}).OBI(0) != 0 {
		t.Fatal("empty OBI")
	}
}

func TestOFI(t *testing.T) {
	prev := bk([][2]int64{{100, 50}}, [][2]int64{{105, 40}})
	cases := []struct {
		name string
		now  Book
		want int64
	}{
		// Same prices: Δbid qty − Δask qty.
		{"queues change", bk([][2]int64{{100, 70}}, [][2]int64{{105, 30}}), (70 - 50) - (30 - 40)},
		// Bid up: + new bid qty; ask unchanged.
		{"bid improves", bk([][2]int64{{101, 10}}, [][2]int64{{105, 40}}), 10},
		// Bid down: − old bid qty.
		{"bid drops", bk([][2]int64{{99, 10}}, [][2]int64{{105, 40}}), -50},
		// Ask down: − new ask qty.
		{"ask improves", bk([][2]int64{{100, 50}}, [][2]int64{{104, 20}}), -20},
		// Ask up: + old ask qty.
		{"ask lifted", bk([][2]int64{{100, 50}}, [][2]int64{{106, 20}}), 40},
		// Ask side emptied: + old ask qty.
		{"ask gone", bk([][2]int64{{100, 50}}, nil), 40},
	}
	for _, c := range cases {
		if got := OFI(prev, c.now, 1); got != c.want {
			t.Errorf("%s: OFI = %d, want %d", c.name, got, c.want)
		}
	}
	// Two levels add up.
	p2 := bk([][2]int64{{100, 50}, {99, 20}}, [][2]int64{{105, 40}, {106, 10}})
	n2 := bk([][2]int64{{100, 60}, {99, 25}}, [][2]int64{{105, 40}, {106, 10}})
	if got := OFI(p2, n2, 2); got != 15 {
		t.Errorf("two levels: %d, want 15", got)
	}
}
