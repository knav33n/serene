package market

import (
	"time"
	_ "time/tzdata" // America/New_York without the host's zone database
)

// ET is New York time, for US stocks. It observes daylight saving, so US
// sessions open at 09:30 ET all year.
var ET = mustLoad("America/New_York")

func mustLoad(name string) *time.Location {
	l, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return l
}

// DateIn returns the date of an instant in loc.
func DateIn(t time.Time, loc *time.Location) Date {
	y, m, d := t.In(loc).Date()
	return Date{y, m, d}
}

// AtIn returns hour:minute of d in loc.
func (d Date) AtIn(loc *time.Location, hour, minute int) time.Time {
	return time.Date(d.Year, d.Month, d.Day, hour, minute, 0, 0, loc)
}
