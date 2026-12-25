package market

import (
	"testing"
	"time"
)

func TestSetHolidays(t *testing.T) {
	n, m := nseHolidays, mcxHolidays
	defer func() { nseHolidays, mcxHolidays = n, m }()
	SetHolidays(Holidays()) // a round trip changes nothing
	if len(nseHolidays) != len(n) || len(mcxHolidays) != len(m) {
		t.Fatalf("%d NSE, %d MCX", len(nseHolidays), len(mcxHolidays))
	}
	feb := Date{2027, time.February, 3}
	SetHolidays([]Holiday{{Exchange: "NSE", Date: feb, Name: "Election"}, {Exchange: "MCX", Date: feb, Evening: true}})
	if NSETradingDay(feb) || !NSETradingDay(Date{2027, time.January, 26}) {
		t.Error("the given year's NSE list wasn't replaced")
	}
	if NSETradingDay(Date{2026, time.December, 25}) {
		t.Error("a year not given lost its list")
	}
	if o, _, ok := MCXSession(feb); !ok || o.Hour() != 17 {
		t.Error("MCX evening-only day", o, ok)
	}
}
