package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/gotd/td/tg"

	"serene/internal/gsheet"
	"serene/internal/market"
	"serene/internal/paper"
)

// The "We trade" Telegram channel's own trades. `serene telegram day` saves a
// day's posts and photos to ~/INSIGHTS/wetrade/<day>/. The trades are in the
// photos, so they are read by hand (in a Claude Code session, the user's
// choice over an API key) into that directory's trades.json. `serene telegram
// trades` works out the P&L from it, checks it against the realised total on
// the channel's screen and writes the sheet. It only records: no orders.
const wetradeSheet = "1dck-tOjTJOVQTo51pealuxhdoMilxGmrvgCPxQJZZMA"

// wetradeHeader is the sheet's Telegram tab, as scripts/sheet.py made it.
var wetradeHeader = []string{"ID", "Expiry", "Trade", "Lots", "In", "Out", "Sold at", "Hedge bought at",
	"Sold leg exit", "Hedge exit", "P&L ₹", "Day total ₹", "Note"}

type wetradeSpread struct {
	Expiry    string   `json:"expiry"`
	Sold      float64  `json:"sold_strike"`
	Hedge     *float64 `json:"hedge_strike"`
	Right     string   `json:"right"`
	Lots      int      `json:"lots"`
	In        string   `json:"in"`
	Out       *string  `json:"out"`
	SoldAt    *float64 `json:"sold_at"`
	HedgeAt   *float64 `json:"hedge_at"`
	SoldExit  *float64 `json:"sold_exit"`
	HedgeExit *float64 `json:"hedge_exit"`
	Note      string   `json:"note"`
}

// wetradeRead is a day's trades.json: what was read from its posts.
type wetradeRead struct {
	LotSize  int             `json:"lot_size"`
	Spreads  []wetradeSpread `json:"spreads"`
	Realised *float64        `json:"realised"`
	Other    []string        `json:"other"`
	Unsure   []string        `json:"unsure"`
}

var hhmm = regexp.MustCompile(`^([01]\d|2[0-3]):[0-5]\d$`)

func (r *wetradeRead) check(day market.Date) error {
	if len(r.Spreads) > 0 && r.LotSize <= 0 {
		return errors.New("no lot size")
	}
	for i, s := range r.Spreads {
		exp, err := market.ParseDate(s.Expiry)
		switch {
		case err != nil:
			return fmt.Errorf("spread %d: expiry %q", i+1, s.Expiry)
		case exp.Before(day) || day.AddDays(60).Before(exp):
			return fmt.Errorf("spread %d: expiry %s for a trade on %s", i+1, exp, day)
		case s.Right != "CE" && s.Right != "PE":
			return fmt.Errorf("spread %d: right %q", i+1, s.Right)
		case s.Sold <= 0 || s.Lots <= 0:
			return fmt.Errorf("spread %d: strike %.0f, %d lots", i+1, s.Sold, s.Lots)
		case s.Hedge != nil && (s.Right == "CE") != (*s.Hedge > s.Sold):
			return fmt.Errorf("spread %d: sold %.0f %s can't be hedged by %.0f", i+1, s.Sold, s.Right, *s.Hedge)
		case !hhmm.MatchString(s.In) || s.Out != nil && (!hhmm.MatchString(*s.Out) || *s.Out < s.In):
			return fmt.Errorf("spread %d: times aren't an entry and a later exit", i+1)
		}
		for _, p := range []*float64{s.SoldAt, s.HedgeAt, s.SoldExit, s.HedgeExit} {
			if p != nil && *p < 0 {
				return fmt.Errorf("spread %d: price %.2f", i+1, *p)
			}
		}
	}
	return nil
}

// pnl is a closed spread's rupees before charges; not ok while it's open or a
// price is missing.
func (s *wetradeSpread) pnl(lotSize int) (float64, bool) {
	if s.Out == nil || s.SoldAt == nil || s.SoldExit == nil {
		return 0, false
	}
	pts := *s.SoldAt - *s.SoldExit
	if s.Hedge != nil {
		if s.HedgeAt == nil || s.HedgeExit == nil {
			return 0, false
		}
		pts += *s.HedgeExit - *s.HedgeAt
	}
	return math.Round(pts*float64(s.Lots*lotSize)*100) / 100, true
}

func (s *wetradeSpread) name() string {
	if s.Hedge == nil {
		return fmt.Sprintf("Sell %.0f %s, no hedge", s.Sold, s.Right)
	}
	return fmt.Sprintf("Sell %.0f %s, buy %.0f %s", s.Sold, s.Right, *s.Hedge, s.Right)
}

// booked is the closed spreads' total, and what is wrong with it, if anything.
func (r *wetradeRead) booked() (sum float64, problem string) {
	missing := 0
	for i := range r.Spreads {
		s := &r.Spreads[i]
		p, ok := s.pnl(r.LotSize)
		if !ok && s.Out != nil {
			missing++
		}
		sum += p
	}
	sum = math.Round(sum*100) / 100
	switch {
	case missing > 0:
		return sum, fmt.Sprintf("%d closed without every price", missing)
	case r.Realised != nil && math.Abs(*r.Realised-sum) > 1:
		return sum, "their screen says " + paper.FlyRupees(*r.Realised)
	}
	return sum, ""
}

// wetradeText is the day, for the terminal.
func wetradeText(day market.Date, r *wetradeRead) string {
	price := func(p *float64) string {
		if p == nil {
			return "?"
		}
		return fmt.Sprintf("%.2f", *p)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "We trade, %s", day.At(0, 0).Format("2 Jan"))
	for i := range r.Spreads {
		s := &r.Spreads[i]
		pair := func(a, h *float64) string {
			if s.Hedge == nil {
				return price(a)
			}
			return price(a) + " / " + price(h)
		}
		fmt.Fprintf(&b, "\n• %s %s, %s expiry, %d lots, at %s", s.In, s.name(), s.Expiry, s.Lots, pair(s.SoldAt, s.HedgeAt))
		if s.Out == nil {
			b.WriteString(", open")
			continue
		}
		fmt.Fprintf(&b, "; out %s at %s", *s.Out, pair(s.SoldExit, s.HedgeExit))
		if p, ok := s.pnl(r.LotSize); ok {
			fmt.Fprintf(&b, ", %s", paper.FlyRupees(p))
		}
	}
	for _, o := range r.Other {
		b.WriteString("\n• Other, not in the sheet: " + o)
	}
	sum, problem := r.booked()
	if slices.ContainsFunc(r.Spreads, func(s wetradeSpread) bool { return s.Out != nil }) {
		fmt.Fprintf(&b, "\nBooked %s before charges", paper.FlyRupees(sum))
		switch {
		case problem != "":
			b.WriteString(" CHECK: " + problem)
		case r.Realised != nil:
			b.WriteString(", matches their screen")
		}
	}
	for _, u := range r.Unsure {
		b.WriteString("\nUnsure: " + u)
	}
	return b.String()
}

// wetradeRows is the day's rows for the sheet. had is how many it already
// has: rows past the new ones are emptied but keep their ID.
func wetradeRows(day market.Date, r *wetradeRead, had int) [][]any {
	cell := func(p *float64) any {
		if p == nil {
			return ""
		}
		return *p
	}
	sum, problem := r.booked()
	var rows [][]any
	for i := range r.Spreads {
		s := &r.Spreads[i]
		var pnl, total any = "", ""
		if p, ok := s.pnl(r.LotSize); ok {
			pnl = p
		}
		out, note := "", s.Note
		if s.Out != nil {
			out = *s.Out
		}
		if i == len(r.Spreads)-1 {
			total = sum
			if problem != "" {
				note = strings.TrimPrefix(note+"; CHECK: "+problem, "; ")
			}
		}
		rows = append(rows, []any{fmt.Sprintf("%s-%d", day, i+1), s.Expiry, s.name(), s.Lots, s.In, out,
			cell(s.SoldAt), cell(s.HedgeAt), cell(s.SoldExit), cell(s.HedgeExit), pnl, total, note})
	}
	for i := len(rows); i < had; i++ {
		row := make([]any, len(wetradeHeader))
		for k := range row {
			row[k] = ""
		}
		row[0], row[len(row)-1] = fmt.Sprintf("%s-%d", day, i+1), "Not a trade after all"
		rows = append(rows, row)
	}
	return rows
}

func wetradeFlags(name string) (fs *flag.FlagSet, dir *string) {
	home, _ := os.UserHomeDir()
	fs = flag.NewFlagSet(name, flag.ContinueOnError)
	return fs, fs.String("dir", filepath.Join(home, "INSIGHTS", "wetrade"), "each day's directory goes in here")
}

// wetradeDate is the command's one argument, or today.
func wetradeDate(fs *flag.FlagSet) (market.Date, error) {
	switch fs.NArg() {
	case 0:
		return market.DateOf(time.Now().In(market.IST)), nil
	case 1:
		return market.ParseDate(fs.Arg(0))
	}
	return market.Date{}, errors.New("give one date, after the flags")
}

// wetradeDayCmd saves a day's posts (posts.json) and photos.
func wetradeDayCmd(ctx context.Context, args []string) error {
	fs, dir := wetradeFlags("telegram day")
	chat := fs.String("chat", "We trade", "the channel's title or id")
	session := fs.String("session", tgSessionFile, "where the login is kept")
	if err := fs.Parse(args); err != nil {
		return err
	}
	day, err := wetradeDate(fs)
	if err != nil {
		return err
	}
	dd := filepath.Join(*dir, day.String())
	path := filepath.Join(dd, "posts.json")
	var posts []tgPost
	if _, err := readJSONFile(path, &posts); err != nil {
		return err
	}
	err = tgRun(ctx, *session, func(ctx context.Context, api *tg.Client) error {
		chats, err := tgChatList(ctx, api)
		if err != nil {
			return err
		}
		c, err := tgFind(chats, *chat)
		if err != nil {
			return err
		}
		got, err := tgDay(ctx, api, c, day, dd)
		posts, _ = mergePosts(posts, got)
		return err
	})
	if err != nil {
		return err
	}
	if len(posts) == 0 {
		fmt.Println("no posts on", day)
		return nil
	}
	for _, p := range posts {
		s := p.Time.In(market.IST).Format("15:04")
		for _, x := range []string{p.Text, p.File, p.Media} {
			if x != "" {
				s += "  " + x
			}
		}
		if p.Deleted {
			s += "  (deleted)"
		}
		fmt.Println(s)
	}
	fmt.Println("saved in", dd)
	return writeJSONFile(path, posts)
}

// wetradeTradesCmd checks a day's trades.json and, with --sheet, writes it.
func wetradeTradesCmd(ctx context.Context, args []string) error {
	fs, dir := wetradeFlags("telegram trades")
	toSheet := fs.Bool("sheet", false, "write the day to the sheet's Telegram tab")
	id := fs.String("sheet-id", wetradeSheet, "the Google Sheet")
	key := fs.String("sheet-key", "secrets/google-sheets.json", "the service account's key file, when .env has no GOOGLE_SHEETS_KEY")
	had := fs.Int("had", 0, "rows the sheet already has for the day, when there are fewer now: the extra ones are emptied")
	if err := fs.Parse(args); err != nil {
		return err
	}
	day, err := wetradeDate(fs)
	if err != nil {
		return err
	}
	path := filepath.Join(*dir, day.String(), "trades.json")
	var r wetradeRead
	if ok, err := readJSONFile(path, &r); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	} else if !ok {
		return fmt.Errorf("no %s", path)
	}
	if err := r.check(day); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	fmt.Println(wetradeText(day, &r))
	rows := wetradeRows(day, &r, *had)
	if !*toSheet || len(rows) == 0 {
		return nil
	}
	c, err := openSheet(ctx, *key, *id)
	if err != nil {
		return fmt.Errorf("We Trade sheet: %w", err)
	}
	if err := c.Upsert(ctx, []gsheet.Table{{Tab: "Telegram", Header: wetradeHeader, Rows: rows}}); err != nil {
		return fmt.Errorf("We Trade sheet: %w", err)
	}
	fmt.Printf("wrote %d rows to the sheet\n", len(rows))
	return nil
}
