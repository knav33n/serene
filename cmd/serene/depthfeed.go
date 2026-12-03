package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"serene/internal/auth"
	"serene/internal/depth"
	"serene/internal/fyers"
	"serene/internal/ingest"
	"serene/internal/market"
	"serene/internal/upstox"
)

// depthLeg is one contract the depth test follows, with each feed's name.
type depthLeg struct {
	Right     market.Right `json:"right"`
	Strike    float64      `json:"strike"`
	Expiry    market.Date  `json:"expiry"`
	Lot       int64        `json:"lot"`
	Kite      string       `json:"kite"`
	Fyers     string       `json:"fyers"`
	UpstoxKey string       `json:"upstox"`
}

// depthLegs are the day's NIFTY ATM CE and PE (tickDay's choice: nearest
// expiry, the 09:15 open rounded to 100), named for Fyers and Upstox. It is
// nil, with no error, before Kite has the 09:15 bar.
func depthLegs(ctx context.Context, d market.Date, paperDir string) ([]depthLeg, error) {
	kc, err := kiteClient(ctx)
	if err != nil {
		return nil, err
	}
	st, err := tickDay(ctx, kc, tickIndices[0], d, time.Now().In(market.IST), paperDir)
	if err != nil || st == nil {
		return nil, err
	}
	type key struct {
		e      market.Date
		strike float64
		right  string
	}
	fys := map[key]string{}
	rows, err := fyers.New("", "", nil).SymbolMaster(ctx, "NSE_FO")
	if err != nil {
		return nil, fmt.Errorf("fyers symbol master: %w", err)
	}
	for _, r := range rows {
		if r.Underlying == "NIFTY" && (r.Right == "CE" || r.Right == "PE") && strings.HasPrefix(r.Ticker, "NSE:") {
			fys[key{r.Expiry, r.Strike, r.Right}] = r.Ticker
		}
	}
	ups := map[key]string{}
	uc, err := upstoxClient(ctx)
	if err != nil {
		return nil, err
	}
	cs, err := uc.LiveOptionContracts(ctx, ingest.IndexKeys["NIFTY"], st.Expiry)
	if err != nil {
		return nil, fmt.Errorf("upstox contracts: %w", err)
	}
	for _, c := range cs {
		if e, err := market.ParseDate(c.Expiry); err == nil {
			ups[key{e, c.Strike, c.Type}] = c.Key
		}
	}
	var out []depthLeg
	for _, l := range st.Legs {
		if l.Strike != st.Strike {
			continue
		}
		k := key{st.Expiry, l.Strike, string(l.Right)}
		dl := depthLeg{Right: l.Right, Strike: l.Strike, Expiry: st.Expiry, Lot: st.Lot, Kite: l.Symbol, Fyers: fys[k], UpstoxKey: ups[k]}
		if dl.Fyers == "" || dl.UpstoxKey == "" {
			return nil, fmt.Errorf("%s: no Fyers (%q) or Upstox (%q) name", l.Symbol, dl.Fyers, dl.UpstoxKey)
		}
		out = append(out, dl)
	}
	if len(out) != 2 {
		return nil, fmt.Errorf("found %d ATM legs, want CE and PE", len(out))
	}
	return out, nil
}

// fyersTBTLogin is the Fyers app ID and the day's token.
func fyersTBTLogin(ctx context.Context) (string, auth.Secret, error) {
	tokens, err := openTokens(ctx)
	if err != nil {
		return "", "", err
	}
	defer tokens.Close()
	t, err := auth.Load(ctx, tokens, "fyers")
	if err != nil {
		return "", "", err
	}
	appID := os.Getenv("FYERS_APP_ID")
	if appID == "" {
		return "", "", errors.New("FYERS_APP_ID is not set")
	}
	return appID, t.AccessToken, nil
}

// depthFrame is one frame as received: which feed, when, and its bytes.
type depthFrame struct {
	Feed string // fyers, upstox
	Recv time.Time
	Data []byte
}

// streamFyers connects to the TBT socket, subscribes to symbols and sends
// every binary frame to out until ctx ends or the connection fails.
func streamFyers(ctx context.Context, symbols []string, out chan<- depthFrame) error {
	appID, token, err := fyersTBTLogin(ctx)
	if err != nil {
		return err
	}
	t, err := fyers.DialTBT(ctx, appID, token)
	if err != nil {
		return err
	}
	defer t.Close()
	if err := t.Subscribe(ctx, symbols, "1"); err != nil {
		return err
	}
	for {
		b, text, err := t.Read(ctx)
		if err != nil {
			return err
		}
		if text {
			if s := string(b); s != "pong" {
				fmt.Fprintln(os.Stderr, "fyers tbt text:", s)
			}
			continue
		}
		select {
		case out <- depthFrame{Feed: "fyers", Recv: time.Now(), Data: b}:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// streamUpstox is streamFyers for Upstox's feed in mode.
func streamUpstox(ctx context.Context, keys []string, mode string, out chan<- depthFrame) error {
	uc, err := upstoxClient(ctx)
	if err != nil {
		return err
	}
	f, err := uc.DialFeed(ctx)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Subscribe(ctx, keys, mode); err != nil {
		return err
	}
	for {
		b, text, err := f.Read(ctx)
		if err != nil {
			return err
		}
		if text {
			fmt.Fprintln(os.Stderr, "upstox feed text:", string(b))
			continue
		}
		select {
		case out <- depthFrame{Feed: "upstox", Recv: time.Now(), Data: b}:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// probeDepth connects both feeds to the day's ATM CE/PE for wait and prints
// what comes: Fyers' snapshot/diff packets and sequence numbers, Upstox's
// message types and depth, and each feed's update rate.
func probeDepth(ctx context.Context, wait time.Duration, paperDir, upMode string) error {
	d := market.DateOf(time.Now().In(market.IST))
	legs, err := depthLegs(ctx, d, paperDir)
	if err != nil {
		return err
	}
	if legs == nil {
		return errors.New("no 09:15 bar yet")
	}
	var fs, us []string
	for _, l := range legs {
		fmt.Printf("%s %v %s  fyers %s  upstox %s  lot %d\n", l.Right, l.Strike, l.Expiry, l.Fyers, l.UpstoxKey, l.Lot)
		fs, us = append(fs, l.Fyers), append(us, l.UpstoxKey)
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	frames := make(chan depthFrame, 1024)
	go func() {
		if err := streamFyers(ctx, fs, frames); err != nil && ctx.Err() == nil {
			fmt.Println("FYERS ERROR:", err)
		}
	}()
	go func() {
		if err := streamUpstox(ctx, us, upMode, frames); err != nil && ctx.Err() == nil {
			fmt.Println("UPSTOX ERROR:", err)
		}
	}()
	books := map[string]*fyers.TBTBook{}
	count := map[string]int{}
	for {
		var f depthFrame
		select {
		case <-ctx.Done():
			fmt.Println("frames:", count)
			return nil
		case f = <-frames:
		}
		count[f.Feed]++
		n := count[f.Feed]
		switch f.Feed {
		case "fyers":
			m, err := fyers.ParseTBT(f.Data)
			if err != nil {
				fmt.Println("fyers parse:", err)
				continue
			}
			if m.Error {
				fmt.Println("fyers error message:", m.Msg)
				continue
			}
			for _, fd := range m.Feeds {
				name := fd.Ticker
				if name == "" {
					name = fd.Key
				}
				bk := books[name]
				if bk == nil {
					bk = &fyers.TBTBook{}
					books[name] = bk
				}
				ready := bk.Apply(fd)
				if n <= 6 || n%200 == 0 {
					fmt.Printf("fyers #%d type %d key %q ticker %q snap %v/%v seq %d feed_time %d send_time %d bids %d asks %d",
						n, m.Type, fd.Key, fd.Ticker, m.Snapshot, fd.Snapshot, fd.Seq, fd.FeedTime, fd.SendTime, len(fd.Bids), len(fd.Asks))
					for i, l := range fd.Bids {
						if i >= 3 {
							break
						}
						fmt.Printf(" b[%s %s %s]", ptr(l.Num), ptr(l.Price), ptr(l.Qty))
					}
					fmt.Println()
					if ready {
						printBook("  fyers", bk.Book())
					}
				}
			}
		case "upstox":
			m, err := upstox.ParseFeed(f.Data)
			if err != nil {
				fmt.Println("upstox parse:", err)
				continue
			}
			for _, fd := range m.Feeds {
				if n <= 6 || n%200 == 0 {
					fmt.Printf("upstox #%d type %d ts %d key %s mode %d levels %d ltp %.2f tbq %.0f tsq %.0f\n",
						n, m.Type, m.CurrentTS, fd.Key, fd.RequestMode, len(fd.Levels), fd.LTP, fd.TBQ, fd.TSQ)
					printBook("  upstox", fd.Book())
				}
			}
			if len(m.Feeds) == 0 && n <= 6 {
				fmt.Printf("upstox #%d type %d (no feeds, %d bytes)\n", n, m.Type, len(f.Data))
			}
		}
	}
}

func printBook(label string, b depth.Book) {
	fmt.Printf("%s levels %d/%d", label, len(b.Bids), len(b.Asks))
	for i := 0; i < 3 && i < len(b.Bids) && i < len(b.Asks); i++ {
		fmt.Printf("  %d@%.2f | %.2f@%d", b.Bids[i].Qty, float64(b.Bids[i].Price)/100, float64(b.Asks[i].Price)/100, b.Asks[i].Qty)
	}
	fmt.Printf("  OBI all %.3f top5 %.3f\n", b.OBI(0), b.OBI(5))
}

func ptr[T any](p *T) string {
	if p == nil {
		return "-"
	}
	return fmt.Sprint(*p)
}
