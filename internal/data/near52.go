package data

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"serene/internal/market"
)

// Near52Row is a stock that closed near its 52-week high.
type Near52Row struct {
	Symbol, Series, ISIN string
	Close, High52        float64 // rupees, split/bonus adjusted
	MinVolume            int64   // the lowest daily volume this calendar year
	FirstDay             market.Date
}

// Near52 returns the stocks whose close on day is at least frac of their
// highest high over the 365 days to day, and whose volume was above minVolume
// on every day they traded in day's calendar year. Funds and ETFs (INF ISINs)
// are left out. Prices are adjusted with adjust/factors.parquet when it exists,
// so a split after its last run makes a stock look far below its high.
func (s *Store) Near52(ctx context.Context, day market.Date, frac float64, minVolume int64) ([]Near52Row, error) {
	glob, ok, err := s.equityGlob()
	if err != nil || !ok {
		return nil, err
	}
	src := `read_parquet(` + quote(glob) + `, hive_partitioning = false)`
	factors := `(SELECT NULL::VARCHAR symbol, NULL::DATE from_date, NULL::DATE to_date, NULL::DOUBLE factor WHERE false)`
	if p := filepath.Join(s.root, "adjust", "factors.parquet"); fileExists(p) {
		factors = `read_parquet(` + quote(p) + `)`
	}
	from := day.AddDays(-364)
	q := `WITH px AS (
		SELECT s.date, s.symbol, s.series, s.isin, s.high * coalesce(f.factor, 1) / 100.0 AS high,
			s.close * coalesce(f.factor, 1) / 100.0 AS close, s.volume
		FROM ` + src + ` s LEFT JOIN ` + factors + ` f
			ON f.symbol = s.symbol AND s.date BETWEEN f.from_date AND f.to_date
		WHERE s.series IN ` + EquitySeries + ` AND coalesce(s.isin, '') NOT LIKE 'INF%'
			AND s.date BETWEEN CAST($1 AS DATE) AND CAST($2 AS DATE)),
	hi AS (SELECT symbol, max(high) AS h52 FROM px GROUP BY symbol),
	ytd AS (SELECT symbol, min(volume) AS minvol, min(date) AS first FROM px
		WHERE date >= CAST($3 AS DATE) GROUP BY symbol)
	SELECT t.symbol, t.series, coalesce(t.isin, ''), t.close, hi.h52, ytd.minvol, ytd.first
	FROM px t JOIN hi USING (symbol) JOIN ytd USING (symbol)
	WHERE t.date = CAST($2 AS DATE) AND t.close >= $4 * hi.h52 AND ytd.minvol > $5
	ORDER BY t.close / hi.h52 DESC, t.symbol`
	jan1 := market.Date{Year: day.Year, Month: time.January, Day: 1}
	rows, err := s.db.QueryContext(ctx, q, from.String(), day.String(), jan1.String(), frac, minVolume)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Near52Row
	for rows.Next() {
		var (
			r     Near52Row
			first time.Time
		)
		if err := rows.Scan(&r.Symbol, &r.Series, &r.ISIN, &r.Close, &r.High52, &r.MinVolume, &first); err != nil {
			return nil, err
		}
		y, m, dd := first.Date()
		r.FirstDay = market.Date{Year: y, Month: m, Day: dd}
		out = append(out, r)
	}
	return out, rows.Err()
}

// EquityHasDay reports whether the store holds day's bhavcopy.
func (s *Store) EquityHasDay(ctx context.Context, day market.Date) (bool, error) {
	glob, ok, err := s.equityGlob()
	if err != nil || !ok {
		return false, err
	}
	var n int
	err = s.db.QueryRowContext(ctx, `SELECT count(*) FROM read_parquet(`+quote(glob)+`, hive_partitioning = false)
		WHERE date = CAST($1 AS DATE)`, day.String()).Scan(&n)
	return n > 0, err
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
