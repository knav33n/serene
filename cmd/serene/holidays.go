package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"serene/internal/auth"
	"serene/internal/holidaydb"
	"serene/internal/market"
)

// usesHolidays are the commands that ask whether a market is open today.
var usesHolidays = map[string]bool{"live": true, "paper": true, "scan": true, "levels": true, "market": true,
	"equities": true, "posts": true, "manual": true}

func openHolidays(ctx context.Context) (*holidaydb.DB, error) {
	if err := auth.LoadDotEnv(".env"); err != nil {
		return nil, err
	}
	return holidaydb.Open(ctx, os.Getenv("SERENE_DATABASE_URL"), "serene")
}

// applyHolidays takes the holidays from Postgres for this run. A long-running
// command reads them once, at its start. Trading must not hang on the
// database, so any failure leaves the built-in lists.
func applyHolidays(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	db, err := openHolidays(ctx)
	if err == nil {
		defer db.Close()
		var hs []market.Holiday
		if hs, err = db.Load(ctx); err == nil {
			market.SetHolidays(hs)
			return
		}
	}
	fmt.Fprintln(os.Stderr, "holidays: using the built-in lists:", err)
}

// runMarketHolidays shows the holiday table; --seed first adds the years it lacks.
func runMarketHolidays(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("market holidays", flag.ContinueOnError)
	year := fs.Int("year", 0, "one year (default all)")
	exchange := fs.String("exchange", "", "NSE, MCX or NYSE (default all)")
	seed := fs.Bool("seed", false, "create the table and add the exchange-years it lacks from the built-in lists")
	if err := fs.Parse(args); err != nil {
		return err
	}
	db, err := openHolidays(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	if *seed {
		n, err := db.Seed(ctx, market.Holidays())
		if err != nil {
			return err
		}
		fmt.Printf("%d added\n", n)
	}
	hs, err := db.Load(ctx)
	if err != nil {
		return err
	}
	for _, h := range hs {
		if *year != 0 && h.Date.Year != *year || *exchange != "" && !strings.EqualFold(h.Exchange, *exchange) {
			continue
		}
		open := "closed"
		if h.Morning {
			open = "morning only"
		} else if h.Evening {
			open = "evening only"
		}
		fmt.Printf("%-4s  %s %s  %-12s  %s\n", h.Exchange, h.Date, h.Date.Weekday().String()[:3], open, h.Name)
	}
	return nil
}
