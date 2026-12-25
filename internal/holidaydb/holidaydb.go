// Package holidaydb keeps exchange holidays in Postgres, in
// serene.market_holidays. The lists built into package market seed it and
// stand in when it can't be read.
package holidaydb

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"serene/internal/market"
)

// DB is one connection to the table.
type DB struct {
	conn  *pgx.Conn
	table string
	ddl   string
}

// Open connects; it creates nothing. The URL holds a password, so parse
// errors are not passed on.
func Open(ctx context.Context, url, schema string) (*DB, error) {
	if url == "" {
		return nil, errors.New("SERENE_DATABASE_URL is not set")
	}
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		return nil, errors.New("SERENE_DATABASE_URL is not a valid Postgres URL")
	}
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect to postgres: %w", err)
	}
	t := pgx.Identifier{schema, "market_holidays"}.Sanitize()
	return &DB{conn: conn, table: t, ddl: `CREATE SCHEMA IF NOT EXISTS ` + pgx.Identifier{schema}.Sanitize() + `;
		CREATE TABLE IF NOT EXISTS ` + t + ` (
			exchange     text NOT NULL CHECK (exchange IN ('NSE', 'MCX', 'NYSE')),
			date         date NOT NULL CHECK (extract(isodow FROM date) < 6),
			name         text NOT NULL,
			morning_open boolean NOT NULL DEFAULT false,
			evening_open boolean NOT NULL DEFAULT false,
			updated_at   timestamptz NOT NULL DEFAULT now(),
			PRIMARY KEY (exchange, date),
			CHECK (NOT (morning_open AND evening_open)),
			CHECK (exchange <> 'NSE' OR NOT (morning_open OR evening_open))
		)`}, nil
}

// Close ends the connection.
func (d *DB) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = d.conn.Close(ctx)
}

// Load returns every holiday, by exchange and date.
func (d *DB) Load(ctx context.Context) ([]market.Holiday, error) {
	rows, err := d.conn.Query(ctx, `SELECT exchange, date, name, morning_open, evening_open FROM `+d.table+` ORDER BY exchange, date`)
	if err != nil {
		return nil, fmt.Errorf("read holidays: %w", err)
	}
	hs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (market.Holiday, error) {
		var h market.Holiday
		var t time.Time
		err := r.Scan(&h.Exchange, &t, &h.Name, &h.Morning, &h.Evening)
		h.Date = market.Date{Year: t.Year(), Month: t.Month(), Day: t.Day()}
		return h, err
	})
	if err != nil {
		return nil, fmt.Errorf("read holidays: %w", err)
	}
	return hs, nil
}

// Seed creates the table and adds hs for each exchange and year it has nothing
// for, so rows changed or deleted by hand stay that way. It returns the rows added.
func (d *DB) Seed(ctx context.Context, hs []market.Holiday) (int, error) {
	if _, err := d.conn.Exec(ctx, d.ddl); err != nil {
		return 0, fmt.Errorf("prepare holiday table: %w", err)
	}
	have, err := d.Load(ctx)
	if err != nil {
		return 0, err
	}
	key := func(h market.Holiday) string { return fmt.Sprint(h.Exchange, h.Date.Year) }
	stored := map[string]bool{}
	for _, h := range have {
		stored[key(h)] = true
	}
	tx, err := d.conn.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	n := 0
	for _, h := range hs {
		if stored[key(h)] {
			continue
		}
		if _, err := tx.Exec(ctx, `INSERT INTO `+d.table+` (exchange, date, name, morning_open, evening_open) VALUES ($1, $2::text::date, $3, $4, $5)`,
			h.Exchange, h.Date.String(), h.Name, h.Morning, h.Evening); err != nil {
			return 0, fmt.Errorf("add %s %s: %w", h.Exchange, h.Date, err)
		}
		n++
	}
	return n, tx.Commit(ctx)
}
