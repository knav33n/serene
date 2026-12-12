package data

import (
	"context"
	"path/filepath"
	"time"

	"serene/internal/market"
)

// RecentDay is one stock's daily close and volume, split/bonus adjusted.
type RecentDay struct {
	Symbol, Series string
	Date           market.Date
	Close          float64 // rupees
	Volume         float64
}

// EquityRecent returns every company share (EquitySeries, no funds or ETFs)
// traded between from and to, ordered by symbol and date. Prices are scaled
// by adjust/factors.parquet and volumes by its inverse, so a split inside the
// window neither breaks a price high nor fakes a volume spike.
func (s *Store) EquityRecent(ctx context.Context, from, to market.Date) ([]RecentDay, error) {
	glob, ok, err := s.equityGlob()
	if err != nil || !ok {
		return nil, err
	}
	src := `read_parquet(` + quote(glob) + `, hive_partitioning = false)`
	factors := `(SELECT NULL::VARCHAR symbol, NULL::DATE from_date, NULL::DATE to_date, NULL::DOUBLE factor WHERE false)`
	if p := filepath.Join(s.root, "adjust", "factors.parquet"); fileExists(p) {
		factors = `read_parquet(` + quote(p) + `)`
	}
	q := `SELECT s.symbol, s.series, s.date, s.close * coalesce(f.factor, 1) / 100.0,
			s.volume / coalesce(nullif(f.factor, 0), 1)
		FROM ` + src + ` s LEFT JOIN ` + factors + ` f
			ON f.symbol = s.symbol AND s.date BETWEEN f.from_date AND f.to_date
		WHERE s.series IN ` + EquitySeries + ` AND coalesce(s.isin, '') NOT LIKE 'INF%'
			AND s.date BETWEEN CAST($1 AS DATE) AND CAST($2 AS DATE) AND s.close > 0
		ORDER BY s.symbol, s.date`
	rows, err := s.db.QueryContext(ctx, q, from.String(), to.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RecentDay
	for rows.Next() {
		var (
			r RecentDay
			t time.Time
		)
		if err := rows.Scan(&r.Symbol, &r.Series, &t, &r.Close, &r.Volume); err != nil {
			return nil, err
		}
		y, m, d := t.Date()
		r.Date = market.Date{Year: y, Month: m, Day: d}
		out = append(out, r)
	}
	return out, rows.Err()
}
