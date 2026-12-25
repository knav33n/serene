package market

import (
	"testing"
	"time"
)

func TestMCXSession(t *testing.T) {
	for _, c := range []struct {
		d           Date
		open, close string
		ok          bool
	}{
		{Date{2027, time.January, 1}, "09:00", "17:00", true},
		{Date{2027, time.January, 4}, "09:00", "23:55", true},
		{Date{2027, time.January, 26}, "09:00", "23:55", false},
		{Date{2027, time.March, 10}, "17:00", "23:55", true}, // before US DST
		{Date{2027, time.March, 22}, "17:00", "23:30", true},
		{Date{2027, time.March, 26}, "09:00", "23:30", false},
		{Date{2027, time.October, 29}, "09:00", "23:30", false},
		{Date{2027, time.May, 1}, "09:00", "23:30", false}, // Saturday
	} {
		o, cl, ok := MCXSession(c.d)
		if o.Format("15:04") != c.open || cl.Format("15:04") != c.close || ok != c.ok {
			t.Errorf("%s: %s %s %v", c.d, o.Format("15:04"), cl.Format("15:04"), ok)
		}
	}
}

// The exchanges close together: every NSE holiday shuts MCX's morning.
func TestHolidayListsAgree(t *testing.T) {
	for d := range nseHolidays {
		if h, ok := mcxHolidays[d]; d.Year == 2027 && (!ok || h.morning) {
			t.Errorf("%s is an NSE holiday but MCX's morning is open", d)
		}
	}
}
