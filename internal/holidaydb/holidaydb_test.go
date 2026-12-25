package holidaydb

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"

	"serene/internal/market"
)

// Runs only when SERENE_TEST_DATABASE_URL is set, in a temporary schema.
func TestHolidayTable(t *testing.T) {
	dsn := os.Getenv("SERENE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SERENE_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	b := make([]byte, 6)
	rand.Read(b)
	schema := "serene_test_" + hex.EncodeToString(b)
	db, err := Open(ctx, dsn, schema)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	defer db.conn.Exec(ctx, `DROP SCHEMA `+pgx.Identifier{schema}.Sanitize()+` CASCADE`)

	if _, err := db.Load(ctx); err == nil {
		t.Fatal("a missing table must be an error, not an empty list")
	}
	want := market.Holidays()
	if n, err := db.Seed(ctx, want); err != nil || n != len(want) {
		t.Fatal(n, err)
	}
	if got, err := db.Load(ctx); err != nil || !slices.Equal(got, want) {
		t.Fatalf("%v\n%v\n%v", err, got, want)
	}
	// A row deleted by hand stays deleted.
	if _, err := db.conn.Exec(ctx, `DELETE FROM `+db.table+` WHERE exchange = 'NSE' AND date = '2027-10-29'`); err != nil {
		t.Fatal(err)
	}
	if n, err := db.Seed(ctx, want); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}
