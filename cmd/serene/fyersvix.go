package main

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	duckdb "github.com/duckdb/duckdb-go/v2"

	"serene/internal/fyers"
	"serene/internal/market"
)

// India VIX lives in ~/INSIGHTS/vix/{daily,minute}/key=India%20VIX; optbt and
// straddlebt read the minute one (vix_dir, --vix-dir). Fyers has daily VIX
// from 2008-04-17 and 1m from 2018-01-09.
const (
	vixDir    = "~/INSIGHTS/vix"
	vixSymbol = "NSE:INDIAVIX-INDEX"
	vixKey    = "India VIX"
)

var vixSeries = []struct {
	kind  string // data/indices/<kind>
	res   fyers.Resolution
	first market.Date
	inst  string // instrument_key
}{
	{"daily", fyers.Day, market.Date{Year: 2008, Month: time.January, Day: 1}, "DAY|NSE_INDEX|India VIX"},
	{"minute", fyers.Minute, market.Date{Year: 2018, Month: time.January, Day: 9}, "NSE_INDEX|India VIX"},
}

// syncFyersVIX brings India VIX up to date: each series is fetched again from
// its last stored day through today, and those days replaced, so a day stored
// mid-session is completed by the next run. `fyers sync` runs it on start and
// after each new login.
func syncFyersVIX(ctx context.Context, s *fyersSession) error {
	today := market.DateOf(time.Now().In(market.IST))
	var errs []error
	for _, v := range vixSeries {
		dir := filepath.Join(expandHome(vixDir), v.kind, "key="+strings.ReplaceAll(vixKey, " ", "%20"))
		from, err := vixLastDay(ctx, filepath.Join(dir, "bars.parquet"))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", v.kind, err))
			continue
		}
		if from.IsZero() {
			from = v.first
		}
		cs, err := s.client.History(ctx, vixSymbol, v.res, from, today, false)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", v.kind, err))
			continue
		}
		if len(cs) == 0 {
			stamp("India VIX %s: nothing new from %s", v.kind, from)
			continue
		}
		if err := writeVIX(ctx, dir, v.inst, v.res == fyers.Day, from, cs); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", v.kind, err))
			continue
		}
		stamp("India VIX %s: %d bars %s..%s", v.kind, len(cs), from, market.DateOf(cs[len(cs)-1].Time.In(market.IST)))
	}
	return errors.Join(errs...)
}

// vixLastDay is the last day in a VIX bars file, or zero when there is none.
func vixLastDay(ctx context.Context, path string) (market.Date, error) {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return market.Date{}, nil
	}
	db, err := sql.Open("duckdb", "")
	if err != nil {
		return market.Date{}, err
	}
	defer db.Close()
	var last string
	if err := db.QueryRowContext(ctx, `SELECT strftime(max(ts), '%Y-%m-%d') FROM read_parquet(`+sqlQuote(path)+`)`).Scan(&last); err != nil {
		return market.Date{}, err
	}
	return market.ParseDate(last)
}

// writeVIX replaces the days from `from` on in dir's bars.parquet with cs and
// rewrites days.parquet. Times are stored as naive IST, daily bars at midnight.
func writeVIX(ctx context.Context, dir, inst string, daily bool, from market.Date, cs []fyers.Candle) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	db, err := sql.Open("duckdb", "")
	if err != nil {
		return err
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `CREATE TEMP TABLE incoming (instrument_key VARCHAR, ts TIMESTAMP_NS,
		open DOUBLE, high DOUBLE, low DOUBLE, close DOUBLE, volume BIGINT, oi BIGINT, key VARCHAR)`); err != nil {
		return err
	}
	err = conn.Raw(func(dc any) error {
		a, err := duckdb.NewAppenderFromConn(dc.(driver.Conn), "", "incoming")
		if err != nil {
			return err
		}
		for _, c := range cs {
			t := c.Time.In(market.IST)
			if daily {
				t = time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
			} else {
				t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), 0, 0, time.UTC)
			}
			if err := a.AppendRow(inst, t, c.Open, c.High, c.Low, c.Close, int64(0), int64(0), vixKey); err != nil {
				a.Close()
				return err
			}
		}
		return a.Close()
	})
	if err != nil {
		return err
	}
	bars := filepath.Join(dir, "bars.parquet")
	source := `SELECT * FROM incoming`
	if _, err := os.Stat(bars); err == nil {
		source += ` UNION ALL SELECT * FROM read_parquet(` + sqlQuote(bars) + `) WHERE ts < DATE '` + from.String() + `'`
	}
	if _, err := conn.ExecContext(ctx, `CREATE TEMP TABLE merged AS SELECT * FROM (`+source+`) ORDER BY ts`); err != nil {
		return err
	}
	for name, q := range map[string]string{
		"bars.parquet": `SELECT * FROM merged`,
		"days.parquet": `SELECT DISTINCT CAST(ts AS DATE) AS day, key FROM merged ORDER BY day`,
	} {
		path := filepath.Join(dir, name)
		if _, err := conn.ExecContext(ctx, `COPY (`+q+`) TO `+sqlQuote(path+".tmp")+` (FORMAT parquet)`); err != nil {
			return err
		}
		if err := os.Rename(path+".tmp", path); err != nil {
			return err
		}
	}
	return nil
}

func sqlQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }
